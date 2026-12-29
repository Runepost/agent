// Package engine is the orchestrator: it picks up tasks, schedules steps and
// applies their outcomes (spec sections 5, 6.3, 8 and 9).
package engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/flow"
	"github.com/runepost/agent/internal/harness"
	"github.com/runepost/agent/internal/lock"
	"github.com/runepost/agent/internal/mcp"
	"github.com/runepost/agent/internal/source"
	"github.com/runepost/agent/internal/state"
	"github.com/runepost/agent/internal/store"
	"github.com/runepost/agent/internal/worktree"
)

const (
	MaxAttachmentBytes = 25 << 20
	DefaultTimeout     = 45 * time.Minute
	DefaultRateSleep   = time.Hour
	MaxFailureTail     = 20 << 10
)

type Deps struct {
	Workdir string
	Cfg     *config.Config
	Flows   []*flow.Flow
	Sources []source.Source
	Runner  harness.Runner
	Log     *slog.Logger

	// SecretEnv names environment variables that hold source tokens; they are
	// removed from the harness environment.
	SecretEnv    []string
	RetryBackoff time.Duration // base of the exponential backoff, default 10s
	Now          func() time.Time

	// Abort, once cancelled, kills the steps in flight; they are queued again.
	// Cancelling the context of Run only stops new steps. nil: never abort.
	Abort context.Context
}

type Engine struct {
	d    Deps
	st   *store.Store
	pool *worktree.Pool
	mcp  *mcp.Server
	hs   *state.Harness
	log  *slog.Logger

	mu      sync.Mutex
	running map[string]bool   // task refs with a step in flight
	use     map[string]int    // harness -> runs in flight
	noted   map[string]string // task -> last waiting note logged
	wake    chan struct{}
	wg      sync.WaitGroup
}

func New(d Deps) (*Engine, error) {
	if d.Log == nil {
		d.Log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Abort == nil {
		d.Abort = context.Background()
	}
	if d.RetryBackoff == 0 {
		d.RetryBackoff = 10 * time.Second
	}
	st := store.New(d.Workdir)
	srv, err := mcp.Listen(d.Cfg.MCP.Bind)
	if err != nil {
		return nil, fmt.Errorf("mcp server: %w", err)
	}
	e := &Engine{d: d, st: st, mcp: srv, log: d.Log,
		hs:      state.Open(filepath.Join(st.StateDir(), "harness.json")),
		running: map[string]bool{}, use: map[string]int{}, noted: map[string]string{}, wake: make(chan struct{}, 1)}
	e.st.OnLog = e.mirror
	e.st.OnLogError = func(ref string, err error) { e.log.Error("write task log", "task", ref, "err", err) }
	e.pool = &worktree.Pool{
		Workdir: d.Workdir, Dir: d.Cfg.WorktreesPath(d.Workdir), Base: d.Cfg.Repo.BaseBranch,
		ParkingPrefix: d.Cfg.Repo.ParkingPrefix, Persistent: d.Cfg.Worktrees.Persistent,
		Volatile: d.Cfg.Worktrees.Volatile, LocksDir: st.LocksDir(), TTL: d.Cfg.LockTTL.D(),
		SetupScript: filepath.Join(st.Root, "worktree-setup.sh"),
	}
	return e, nil
}

func (e *Engine) Close() { e.mcp.Close() }

// mirror copies a task-log line to the daemon log, so `docker logs` shows what
// happened to every task, failures at warn or error level.
func (e *Engine) mirror(ref, step string, turn int, event string, kv []string) {
	level := slog.LevelInfo
	switch event {
	case "error":
		level = slog.LevelError
	case "retry", "lock-cleared":
		level = slog.LevelWarn
	case "parked":
		level = slog.LevelWarn
		for _, p := range kv {
			if p == "reason=approval" || p == "reason=request_user" {
				level = slog.LevelInfo
			}
		}
	case "step-end":
		for _, p := range kv {
			if v, ok := strings.CutPrefix(p, "exit="); ok && v != "0" {
				level = slog.LevelWarn
			}
		}
	}
	args := []any{"task", ref}
	if step != "" {
		args = append(args, "step", fmt.Sprintf("%s.%d", step, turn))
	}
	for _, p := range kv {
		if k, v, ok := strings.Cut(p, "="); ok && !strings.ContainsAny(k, " \t") {
			args = append(args, k, v)
		} else {
			args = append(args, "detail", p)
		}
	}
	e.log.Log(context.Background(), level, event, args...)
}

// note logs a waiting or skipped state once per change, not on every poll.
func (e *Engine) note(ref string, level slog.Level, msg string, args ...any) {
	key := msg + fmt.Sprint(args...)
	e.mu.Lock()
	same := e.noted[ref] == key
	e.noted[ref] = key
	e.mu.Unlock()
	if !same {
		e.log.Log(context.Background(), level, msg, append([]any{"task", ref}, args...)...)
	}
}

// settled forgets the last note of a task that moves on.
func (e *Engine) settled(ref string) {
	e.mu.Lock()
	delete(e.noted, ref)
	e.mu.Unlock()
}

func (e *Engine) fieldMode(src source.Source) bool { return src.FieldMode() }

func (e *Engine) source(name string) source.Source {
	for _, s := range e.d.Sources {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func (e *Engine) flowByName(name string) *flow.Flow {
	for _, f := range e.d.Flows {
		if f.Name == name {
			return f
		}
	}
	return nil
}

func (e *Engine) stepIDs(f *flow.Flow) []string {
	ids := make([]string, len(f.Steps))
	for i, s := range f.Steps {
		ids[i] = s.ID
	}
	return ids
}

func (e *Engine) save(st *store.State) {
	var ids []string
	if f := e.flowByName(st.Flow); f != nil {
		ids = e.stepIDs(f)
	}
	if err := e.st.Save(st, ids); err != nil {
		e.log.Error("save task file", "task", st.Ref(), "err", err)
	}
}

func (e *Engine) poke() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Run does one pass (watch=false): pick up ready work, process until nothing
// is runnable, return. With watch it keeps polling. Cancelling ctx starts no
// more steps and returns once the running ones have finished (see Deps.Abort).
func (e *Engine) Run(ctx context.Context, watch bool) error {
	defer e.wg.Wait()
	for {
		started := e.cycle(ctx)
		e.mu.Lock()
		busy := len(e.running)
		e.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if started == 0 && busy == 0 {
			if !watch {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(e.pollInterval()):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.wake:
		case <-time.After(e.pollInterval()):
		}
	}
}

func (e *Engine) pollInterval() time.Duration {
	d := time.Minute
	for _, s := range e.d.Sources {
		if p := s.PollInterval(); p > 0 && p < d {
			d = p
		}
	}
	return d
}

// cycle picks up new tasks and starts every ready one it has room for.
func (e *Engine) cycle(ctx context.Context) int {
	for _, src := range e.d.Sources {
		if err := e.pickup(ctx, src); err != nil {
			e.log.Error("pickup", "source", src.Name(), "err", err)
		}
	}
	refs, err := e.st.List()
	if err != nil {
		e.log.Error("list tasks", "err", err)
		return 0
	}
	started := 0
	for _, ref := range refs {
		if ctx.Err() != nil {
			break
		}
		if e.consider(ctx, ref) {
			started++
		}
	}
	return started
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// BranchName is made by the binary: {prefix}-{id}-{slug}, max 60 chars.
func BranchName(prefix, id, title string) string {
	slug := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(title), "-"), "-")
	name := strings.ToLower(prefix) + "-" + slugRe.ReplaceAllString(strings.ToLower(id), "-")
	if slug != "" {
		name += "-" + slug
	}
	if len(name) > 60 {
		name = strings.Trim(name[:60], "-")
	}
	return name
}

func (e *Engine) inAnyFlow(src source.Source, status string) bool {
	for _, f := range e.d.Flows {
		if f.ByLabel(status, src.Name(), false) >= 0 || strings.EqualFold(f.Done[src.Name()], status) {
			return true
		}
	}
	return false
}

// pickup finds new tasks and starts them in their flow (spec 5, picking up work).
func (e *Engine) pickup(ctx context.Context, src source.Source) error {
	cands, err := src.Candidates(ctx)
	if err != nil {
		return err
	}
	for _, t := range cands {
		ref := src.Prefix() + "-" + t.ID
		if e.st.Exists(ref) || t.Marker {
			continue
		}
		if !e.fieldMode(src) {
			inbox := src.Inbox() != "" && strings.EqualFold(src.Inbox(), t.Status)
			if !inbox && e.inAnyFlow(src, t.Status) {
				continue
			}
		}
		if err := e.startTask(ctx, src, t); err != nil {
			e.log.Error("start task", "task", ref, "err", err)
		}
	}
	return nil
}

var flowJSON = regexp.MustCompile(`\{[^{}]*"flow"\s*:\s*"[^"]*"[^{}]*\}`)

func (e *Engine) chooseFlow(ctx context.Context, src source.Source, t source.Task) (*flow.Flow, string, error) {
	for _, tag := range t.Tags {
		if n, ok := strings.CutPrefix(strings.ToLower(tag), "flow:"); ok {
			if f := e.flowByName(strings.TrimSpace(n)); f != nil {
				return f, "tag " + tag, nil
			}
			return nil, "", fmt.Errorf("tag %q names no flow", tag)
		}
	}
	if len(e.d.Flows) == 1 {
		return e.d.Flows[0], "only flow", nil
	}
	def, err := config.ParseDef(e.d.Cfg.Orchestrator.Flow)
	if err != nil {
		return nil, "", fmt.Errorf("several flows and no usable orchestrator.flow: %v", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Pick the flow for this task. Answer with strict JSON only: {\"flow\": \"<name>\", \"reason\": \"...\"}\n\n# %s\n\n%s\n\n## Flows\n\n", t.Title, t.Body)
	for _, f := range e.d.Flows {
		fmt.Fprintf(&b, "- %s: %s\n", f.Name, f.Description)
	}
	dir := e.st.ControllerDir()
	os.MkdirAll(dir, 0o755)
	name := src.Prefix() + "-" + t.ID
	resp := filepath.Join(dir, name+".r.md")
	os.WriteFile(filepath.Join(dir, name+".p.md"), []byte(b.String()), 0o644)
	res := e.d.Runner.Run(ctx, harness.Request{Def: def, Cfg: e.d.Cfg.Harness[def.Harness], Dir: dir,
		Prompt: b.String(), ResponseFile: resp, Timeout: DefaultTimeout, Env: e.env()})
	if res.Outcome != harness.OK {
		return nil, "", fmt.Errorf("flow-controller: %s %s", res.Outcome, res.Err)
	}
	m := flowJSON.FindAllString(store.ReadFile(resp), -1)
	if len(m) == 0 {
		return nil, "", fmt.Errorf("flow-controller returned no JSON choice")
	}
	var pick struct{ Flow, Reason string }
	if err := jsonUnmarshal(m[len(m)-1], &pick); err != nil {
		return nil, "", err
	}
	f := e.flowByName(pick.Flow)
	if f == nil {
		return nil, "", fmt.Errorf("flow-controller chose unknown flow %q", pick.Flow)
	}
	return f, pick.Reason, nil
}

func (e *Engine) startTask(ctx context.Context, src source.Source, t source.Task) error {
	ref := src.Prefix() + "-" + t.ID
	f, reason, err := e.chooseFlow(ctx, src, t)
	if err != nil {
		// the flow-controller failed: marker on the task, retried when removed
		e.park(ctx, src, t.ID, "runepost could not pick a flow for this task: "+err.Error())
		return err
	}
	if len(f.Steps) == 0 {
		return fmt.Errorf("flow %s has no steps", f.Name)
	}
	st := &store.State{ID: t.ID, Prefix: src.Prefix(), Title: t.Title, Source: src.Name(), SourceURL: t.URL,
		Branch: "", Flow: f.Name, Step: f.Steps[0].ID, State: store.Queued,
		Created: e.d.Now().Format(time.RFC3339), CommentsCursor: e.d.Now().Format(time.RFC3339)}
	if f.UsesWorktree() {
		st.Branch = BranchName(src.Prefix(), t.ID, t.Title)
	}
	if err := e.st.Create(st, e.stepIDs(f)); err != nil {
		return err
	}
	l, _, err := lock.Acquire(e.st.LocksDir(), "task-"+ref, e.d.Cfg.LockTTL.D())
	if err != nil {
		return nil
	}
	defer l.Release()
	e.st.Log(ref, "", 0, "picked-up", store.KV("source", src.Name()), store.KV("assignee", e.d.Cfg.Assignee()))
	e.st.Log(ref, "", 0, "flow-selected", store.KV("flow", f.Name), store.KV("branch", st.Branch), store.KV("reason", reason))
	if names, err := src.Download(ctx, t.ID, e.st.AttachmentsDir(ref), MaxAttachmentBytes); err != nil {
		e.st.Log(ref, "", 0, "error", "attachments="+strings.ReplaceAll(err.Error(), "\n", " "))
	} else if len(names) > 0 {
		e.st.Log(ref, "", 0, "attachments", store.KV("count", len(names)))
	}
	if err := src.SetWorking(ctx, t.ID); err != nil {
		return err
	}
	if err := src.SetStep(ctx, t.ID, f.Label(0, src.Name(), e.fieldMode(src))); err != nil {
		return err
	}
	e.save(st)
	return nil
}

// park puts the turn marker on a task and posts why.
func (e *Engine) park(ctx context.Context, src source.Source, id, msg string) {
	if err := src.PostComment(ctx, id, msg); err != nil {
		e.log.Error("post comment", "task", id, "err", err)
	}
	if err := src.SetMarker(ctx, id, true); err != nil {
		e.log.Error("set marker", "task", id, "err", err)
	}
}

func (e *Engine) env() []string { return harness.ScrubEnv(os.Environ(), e.d.SecretEnv...) }

// Status is what the status command shows.
type TaskInfo struct {
	Ref, Title, Flow, Step, State, Worktree string
	Turn                                    int
}

func Tasks(st *store.Store) ([]TaskInfo, error) {
	refs, err := st.List()
	if err != nil {
		return nil, err
	}
	var out []TaskInfo
	for _, r := range refs {
		s, err := st.Load(r)
		if err != nil {
			out = append(out, TaskInfo{Ref: r, State: "unreadable: " + err.Error()})
			continue
		}
		out = append(out, TaskInfo{Ref: r, Title: s.Title, Flow: s.Flow, Step: s.Step, State: s.State, Worktree: s.Worktree, Turn: s.Turn})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}
