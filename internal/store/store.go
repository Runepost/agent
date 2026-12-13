// Package store owns the files in .runepost/: the task file (frontmatter
// rewritten atomically, Log append-only), history, locks and archive.
package store

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	Queued      = "queued"
	Running     = "running"
	WaitingUser = "waiting-user"
	Failed      = "failed"
	Done        = "done"
)

const logHeader = "## Log\n"

// State is the task file frontmatter. Only the binary writes it.
type State struct {
	ID             string         `yaml:"id"`
	Prefix         string         `yaml:"prefix"`
	Title          string         `yaml:"title"`
	Source         string         `yaml:"source"`
	SourceURL      string         `yaml:"source-url"`
	Branch         string         `yaml:"branch"`
	BranchCreated  bool           `yaml:"branch-created"`
	Flow           string         `yaml:"flow"`
	Step           string         `yaml:"step"`
	Turn           int            `yaml:"turn"`
	State          string         `yaml:"state"`
	Worktree       string         `yaml:"worktree"`
	CommentsCursor string         `yaml:"comments-cursor"`
	Created        string         `yaml:"created"`
	Artifacts      map[string]int `yaml:"artifacts,omitempty"`  // step -> turn of its latest accepted artifact
	Feedback       string         `yaml:"feedback,omitempty"`   // history file that sent the task to this step
	TurnFloor      map[string]int `yaml:"turn-floor,omitempty"` // step -> turns already escalated by max-turns
}

func (s State) Ref() string { return s.Prefix + "-" + s.ID }

type Store struct {
	Root string // the .runepost directory
	// OnLog sees every line written to a task's Log section (the daemon
	// mirrors them to its own log); OnLogError sees a line that could not be written.
	OnLog      func(ref, step string, turn int, event string, kv []string)
	OnLogError func(ref string, err error)
}

func New(workdir string) *Store { return &Store{Root: filepath.Join(workdir, ".runepost")} }

func (s *Store) Config() string     { return filepath.Join(s.Root, "config.yaml") }
func (s *Store) FlowsDir() string   { return filepath.Join(s.Root, "flows") }
func (s *Store) PromptsDir() string { return filepath.Join(s.Root, "prompts") }

// RunDir holds everything runepost writes while it works: state, locks, tasks,
// the archive and the controller's scratch files. It is the only part of
// .runepost/ that is excluded from git and never tracked; config.yaml, flows/,
// prompts/ and worktree-setup.sh can be committed.
func (s *Store) RunDir() string               { return filepath.Join(s.Root, "run") }
func (s *Store) StateDir() string             { return filepath.Join(s.RunDir(), "state") }
func (s *Store) LocksDir() string             { return filepath.Join(s.RunDir(), "locks") }
func (s *Store) TasksDir() string             { return filepath.Join(s.RunDir(), "tasks") }
func (s *Store) ArchiveDir() string           { return filepath.Join(s.RunDir(), "archive") }
func (s *Store) ControllerDir() string        { return filepath.Join(s.RunDir(), "controller") }
func (s *Store) TaskFile(ref string) string   { return filepath.Join(s.TasksDir(), ref+".md") }
func (s *Store) TaskDir(ref string) string    { return filepath.Join(s.TasksDir(), ref) }
func (s *Store) HistoryDir(ref string) string { return filepath.Join(s.TaskDir(ref), "history") }
func (s *Store) AttachmentsDir(ref string) string {
	return filepath.Join(s.TaskDir(ref), "attachments")
}
func (s *Store) WorkDir(ref string) string { return filepath.Join(s.TaskDir(ref), "work") }

// legacyRunDirs are the folders older versions kept directly in .runepost/.
var legacyRunDirs = []string{"state", "locks", "tasks", "archive", "controller"}

// Migrate moves the runtime folders of an older layout (.runepost/tasks, ...)
// into .runepost/run/. It never overwrites anything already in run/ and does
// nothing when there is nothing to move. It returns what it moved.
func (s *Store) Migrate() ([]string, error) {
	var moved []string
	for _, d := range legacyRunDirs {
		old := filepath.Join(s.Root, d)
		if _, err := os.Stat(old); err != nil {
			continue
		}
		dst := filepath.Join(s.RunDir(), d)
		if _, err := os.Stat(dst); err == nil {
			continue // both exist: keep the new one, leave the old for the user
		}
		if err := os.MkdirAll(s.RunDir(), 0o755); err != nil {
			return moved, err
		}
		if err := os.Rename(old, dst); err != nil {
			return moved, err
		}
		moved = append(moved, d)
	}
	return moved, nil
}

// History file name: {step}.{turn}{suffix}, suffix like ".md", ".p.md".
func (s *Store) HistoryFile(ref, step string, turn int, suffix string) string {
	return filepath.Join(s.HistoryDir(ref), fmt.Sprintf("%s.%d%s", step, turn, suffix))
}

// Exists reports whether a task file exists (active or archived).
func (s *Store) Exists(ref string) bool {
	for _, p := range []string{s.TaskFile(ref), filepath.Join(s.ArchiveDir(), ref+".md")} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// List returns the refs of all active tasks.
func (s *Store) List() ([]string, error) {
	ents, err := os.ReadDir(s.TasksDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var refs []string
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			refs = append(refs, strings.TrimSuffix(e.Name(), ".md"))
		}
	}
	sort.Strings(refs)
	return refs, nil
}

// Create writes a new task file with an empty log.
func (s *Store) Create(st *State, steps []string) error {
	if err := os.MkdirAll(s.HistoryDir(st.Ref()), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(s.AttachmentsDir(st.Ref()), 0o755); err != nil {
		return err
	}
	return s.write(st, steps, []byte(logHeader))
}

// Load reads the frontmatter.
func (s *Store) Load(ref string) (*State, error) {
	b, err := os.ReadFile(s.TaskFile(ref))
	if err != nil {
		return nil, err
	}
	fm, _, err := split(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.TaskFile(ref), err)
	}
	var st State
	if err := yaml.Unmarshal(fm, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", s.TaskFile(ref), err)
	}
	return &st, nil
}

// Save rewrites the frontmatter and body sections atomically and keeps the
// Log section byte for byte. Callers hold the task lock.
func (s *Store) Save(st *State, steps []string) error {
	b, err := os.ReadFile(s.TaskFile(st.Ref()))
	if err != nil {
		return err
	}
	_, logPart := splitLog(b)
	return s.write(st, steps, logPart)
}

func (s *Store) write(st *State, steps []string, logPart []byte) error {
	ref := st.Ref()
	fm, err := yaml.Marshal(st)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("---\n")
	buf.Write(fm)
	buf.WriteString("---\n\n")
	fmt.Fprintf(&buf, "# %s: %s\n\n## Step artifacts\n", ref, st.Title)
	for _, step := range steps {
		if t, ok := st.Artifacts[step]; ok {
			fmt.Fprintf(&buf, "- %s: [[%s/history/%s.%d|%s.%d]] (latest)\n", step, ref, step, t, step, t)
		} else {
			fmt.Fprintf(&buf, "- %s: no accepted artifact yet\n", step)
		}
	}
	buf.WriteString("\n## Attachments\n")
	if ents, err := os.ReadDir(s.AttachmentsDir(ref)); err == nil {
		for _, e := range ents {
			fmt.Fprintf(&buf, "- [[%s/attachments/%s]]\n", ref, e.Name())
		}
	}
	buf.WriteString("\n")
	buf.Write(logPart)
	return atomicWrite(s.TaskFile(ref), buf.Bytes())
}

// Log appends one line to the task's Log section. step is "" for task-level
// events; turn is ignored then.
func (s *Store) Log(ref, step string, turn int, event string, kv ...string) {
	where := "-"
	if step != "" {
		where = fmt.Sprintf("%s.%d", step, turn)
	}
	line := fmt.Sprintf("- %s | %s | %s", time.Now().Format("2006-01-02 15:04:05"), where, event)
	if len(kv) > 0 {
		line += " | " + strings.Join(kv, " ")
	}
	line = strings.NewReplacer("\n", " ", "\r", " ").Replace(line) + "\n"
	if s.OnLog != nil {
		s.OnLog(ref, step, turn, event, kv)
	}
	f, err := os.OpenFile(s.TaskFile(ref), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		if s.OnLogError != nil {
			s.OnLogError(ref, err)
		}
		return
	}
	defer f.Close()
	if _, err := f.WriteString(line); err != nil && s.OnLogError != nil {
		s.OnLogError(ref, err)
	}
}

// KV formats a log detail.
func KV(k string, v any) string { return fmt.Sprintf("%s=%v", k, v) }

var turnRe = regexp.MustCompile(`^(.+)\.(\d+)\.p\.md$`)

// LastTurn returns the highest turn of a step that has a prompt file.
func (s *Store) LastTurn(ref, step string) int {
	ents, err := os.ReadDir(s.HistoryDir(ref))
	if err != nil {
		return 0
	}
	last := 0
	for _, e := range ents {
		if m := turnRe.FindStringSubmatch(e.Name()); m != nil && m[1] == step {
			if n, _ := strconv.Atoi(m[2]); n > last {
				last = n
			}
		}
	}
	return last
}

// Archive moves the task file and its folder to archive/.
func (s *Store) Archive(ref string) error {
	if err := os.MkdirAll(s.ArchiveDir(), 0o755); err != nil {
		return err
	}
	if err := os.Rename(s.TaskFile(ref), filepath.Join(s.ArchiveDir(), ref+".md")); err != nil {
		return err
	}
	if _, err := os.Stat(s.TaskDir(ref)); err == nil {
		return os.Rename(s.TaskDir(ref), filepath.Join(s.ArchiveDir(), ref))
	}
	return nil
}

// ReadFile returns a file's text, "" if it is missing.
func ReadFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func split(b []byte) (fm, body []byte, err error) {
	if !bytes.HasPrefix(b, []byte("---\n")) {
		return nil, nil, fmt.Errorf("no frontmatter")
	}
	rest := b[4:]
	i := bytes.Index(rest, []byte("\n---\n"))
	if i < 0 {
		return nil, nil, fmt.Errorf("unterminated frontmatter")
	}
	return rest[:i+1], rest[i+5:], nil
}

// splitLog returns everything from the last "## Log" header on.
func splitLog(b []byte) (head, logPart []byte) {
	i := bytes.LastIndex(b, []byte("\n"+logHeader))
	if i < 0 {
		if bytes.HasPrefix(b, []byte(logHeader)) {
			return nil, b
		}
		return b, []byte(logHeader)
	}
	return b[:i+1], b[i+1:]
}

func atomicWrite(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// AtomicWrite is exported for other writers of state files.
func AtomicWrite(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicWrite(path, data)
}
