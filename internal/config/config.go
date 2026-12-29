// Package config loads .runepost/config.yaml deep-merged with
// config.local.yaml. Maps merge key by key, lists are replaced.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration reads "90s", "2h" from YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q", s)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) D() time.Duration { return time.Duration(d) }

type Config struct {
	MachineName  string             `yaml:"machine-name"`
	Sources      Sources            `yaml:"sources"`
	Repo         Repo               `yaml:"repo"`
	Worktrees    Worktrees          `yaml:"worktrees"`
	Orchestrator Orchestrator       `yaml:"orchestrator"`
	Harness      map[string]Harness `yaml:"harness"`
	MCP          MCP                `yaml:"mcp"`
	LockTTL      Duration           `yaml:"lock-ttl"`
	Log          Log                `yaml:"log"`
}

type Sources struct {
	ClickUp *ClickUp `yaml:"clickup"`
	GitHub  *GitHub  `yaml:"github"`
}

// GitHub is the GitHub Issues source. Labels carry the state: machine-tag
// claims an issue, status-prefix+<status> is the step indicator, turn-label is
// the turn marker. Step tracking is always by status (no field mode).
type GitHub struct {
	Prefix       string   `yaml:"prefix"`
	TokenEnv     string   `yaml:"token-env"`
	Repo         string   `yaml:"repo"` // owner/name
	Inbox        string   `yaml:"inbox"`
	PollInterval Duration `yaml:"poll-interval"`
	Assignee     string   `yaml:"assignee"`
	MachineTag   string   `yaml:"machine-tag"`
	StatusPrefix string   `yaml:"status-prefix"`
	TurnLabel    string   `yaml:"turn-label"`
	BaseURL      string   `yaml:"base-url"` // GitHub Enterprise; default https://api.github.com
}

// SourceName is the configured source: "clickup" or "github".
func (c *Config) SourceName() string {
	if c.Sources.GitHub != nil {
		return "github"
	}
	return "clickup"
}

func (c *Config) TokenEnv() string {
	if g := c.Sources.GitHub; g != nil {
		return g.TokenEnv
	}
	if cu := c.Sources.ClickUp; cu != nil {
		return cu.TokenEnv
	}
	return ""
}

func (c *Config) Assignee() string {
	if g := c.Sources.GitHub; g != nil {
		return g.Assignee
	}
	if cu := c.Sources.ClickUp; cu != nil {
		return cu.Assignee
	}
	return ""
}

// TurnValue names the turn marker for logs and comments.
func (c *Config) TurnValue() string {
	if g := c.Sources.GitHub; g != nil {
		return g.TurnLabel
	}
	if cu := c.Sources.ClickUp; cu != nil {
		return cu.Turn.Value
	}
	return ""
}

func (c *Config) FieldMode() bool {
	cu := c.Sources.ClickUp
	return cu != nil && c.Sources.GitHub == nil && cu.StepTracking == "field"
}

type ClickUp struct {
	Prefix        string   `yaml:"prefix"`
	TokenEnv      string   `yaml:"token-env"`
	ListID        string   `yaml:"list-id"`
	Inbox         string   `yaml:"inbox"`
	PollInterval  Duration `yaml:"poll-interval"`
	StepTracking  string   `yaml:"step-tracking"` // status | field
	StepField     string   `yaml:"step-field"`
	WorkingStatus string   `yaml:"working-status"`
	Assignee      string   `yaml:"assignee"`
	MachineTag    string   `yaml:"machine-tag"`
	Turn          Turn     `yaml:"turn"`
}

// Turn is the marker that means "this task needs the user".
type Turn struct {
	ID    string `yaml:"id"`
	Value string `yaml:"value"`
}

type Repo struct {
	WorktreesDir  string `yaml:"worktrees-dir"`
	BaseBranch    string `yaml:"base-branch"`
	ParkingPrefix string `yaml:"parking-prefix"`
}

type Worktrees struct {
	Persistent []string `yaml:"persistent"`
	Volatile   int      `yaml:"volatile"`
}

type Orchestrator struct {
	Flow string `yaml:"flow"` // harness definition string
}

type Harness struct {
	Parallel int      `yaml:"parallel"`
	Command  string   `yaml:"command"` // binary, defaults to the harness name
	Args     []string `yaml:"args"`    // extra arguments, e.g. permission flags
}

type MCP struct {
	Bind      string `yaml:"bind"`
	Transport string `yaml:"transport"`
}

type Log struct {
	File  string `yaml:"file"`
	Level string `yaml:"level"`
}

// Load reads <runepostDir>/config.yaml and config.local.yaml. workdir is the
// repo root and is used to resolve defaults.
func Load(workdir, runepostDir string) (*Config, error) {
	base, err := readMap(filepath.Join(runepostDir, "config.yaml"), true)
	if err != nil {
		return nil, err
	}
	local, err := readMap(filepath.Join(runepostDir, "config.local.yaml"), false)
	if err != nil {
		return nil, err
	}
	merged := merge(base, local)
	machine, _ := merged["machine-name"].(string)
	// older sample configs set ${HOSTNAME}, which was never expanded
	if machine == "" || machine == "${HOSTNAME}" {
		h, _ := os.Hostname()
		machine = strings.ToLower(strings.TrimSuffix(h, ".local"))
	}
	expand(merged, machine)
	merged["machine-name"] = machine
	raw, err := yaml.Marshal(merged)
	if err != nil {
		return nil, err
	}
	return Parse(raw, workdir)
}

// Parse decodes strictly (unknown keys are errors), applies defaults and
// validates.
func Parse(raw []byte, workdir string) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.defaults(workdir)
	return &c, c.Validate()
}

func (c *Config) defaults(workdir string) {
	if c.MachineName == "" {
		h, _ := os.Hostname()
		c.MachineName = strings.ToLower(h)
	}
	if cu := c.Sources.ClickUp; cu != nil {
		if cu.Prefix == "" {
			cu.Prefix = "CU"
		}
		if cu.PollInterval == 0 {
			cu.PollInterval = Duration(60 * time.Second)
		}
		if cu.StepTracking == "" {
			cu.StepTracking = "status"
		}
		if cu.MachineTag == "" {
			cu.MachineTag = c.MachineName
		}
	}
	if g := c.Sources.GitHub; g != nil {
		if g.Prefix == "" {
			g.Prefix = "GH"
		}
		if g.PollInterval == 0 {
			g.PollInterval = Duration(60 * time.Second)
		}
		if g.MachineTag == "" {
			g.MachineTag = c.MachineName
		}
		if g.StatusPrefix == "" {
			g.StatusPrefix = "status:"
		}
		if g.TurnLabel == "" {
			g.TurnLabel = "needs-user"
		}
	}
	if c.Repo.BaseBranch == "" {
		c.Repo.BaseBranch = "main"
	}
	if c.Repo.ParkingPrefix == "" {
		c.Repo.ParkingPrefix = "parking/"
	}
	if c.Repo.WorktreesDir == "" {
		c.Repo.WorktreesDir = "../{repo}-worktrees"
	}
	if c.Worktrees.Volatile == 0 && len(c.Worktrees.Persistent) == 0 {
		c.Worktrees.Volatile = 1
	}
	if c.MCP.Bind == "" {
		c.MCP.Bind = "127.0.0.1"
	}
	if c.MCP.Transport == "" {
		c.MCP.Transport = "http"
	}
	if c.LockTTL == 0 {
		c.LockTTL = Duration(15 * time.Minute)
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.File == "" {
		c.Log.File = DefaultLogFile()
	}
	for name, h := range c.Harness {
		if h.Parallel <= 0 {
			h.Parallel = 1
			c.Harness[name] = h
		}
	}
}

// Parallel is the per-harness cap; a harness without an entry gets 1.
func (c *Config) Parallel(harness string) int {
	if h, ok := c.Harness[harness]; ok && h.Parallel > 0 {
		return h.Parallel
	}
	return 1
}

// WorktreesPath resolves repo.worktrees-dir against the workdir.
func (c *Config) WorktreesPath(workdir string) string {
	d := strings.ReplaceAll(c.Repo.WorktreesDir, "{repo}", filepath.Base(workdir))
	if !filepath.IsAbs(d) {
		d = filepath.Join(workdir, d)
	}
	return filepath.Clean(d)
}

func (c *Config) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	cu := c.Sources.ClickUp
	if gh := c.Sources.GitHub; gh != nil {
		if cu != nil {
			add("configure one source: sources.clickup or sources.github, not both")
		}
		if gh.TokenEnv == "" {
			add("sources.github.token-env is empty")
		}
		if n := strings.Count(gh.Repo, "/"); n != 1 || strings.HasPrefix(gh.Repo, "/") || strings.HasSuffix(gh.Repo, "/") {
			add("sources.github.repo must be owner/name, got %q", gh.Repo)
		}
		if gh.Assignee == "" {
			add("sources.github.assignee is required to pick up a task")
		}
		cu = nil
	} else if cu == nil {
		add("a source is required: sources.clickup or sources.github")
	} else {
		if cu.ListID == "" {
			add("sources.clickup.list-id is empty")
		}
		if cu.TokenEnv == "" {
			add("sources.clickup.token-env is empty")
		}
		if cu.Assignee == "" {
			add("sources.clickup.assignee is required to pick up a task")
		}
		if cu.Turn.ID == "" || cu.Turn.Value == "" {
			add("sources.clickup.turn needs id and value")
		}
		switch cu.StepTracking {
		case "status":
		case "field":
			if cu.StepField == "" {
				add("sources.clickup.step-field is required with step-tracking: field")
			}
			if cu.WorkingStatus == "" {
				add("sources.clickup.working-status is required with step-tracking: field")
			}
		default:
			add("sources.clickup.step-tracking must be status or field, got %q", cu.StepTracking)
		}
	}
	if c.MCP.Transport != "http" && c.MCP.Transport != "stdio" {
		add("mcp.transport must be http or stdio")
	}
	if c.Orchestrator.Flow != "" {
		if _, err := ParseDef(c.Orchestrator.Flow); err != nil {
			add("orchestrator.flow: %v", err)
		}
	}
	for name := range c.Harness {
		if name != strings.ToLower(name) {
			add("harness names are lowercase, got %q", name)
		}
		if !KnownHarness(name) {
			add("unknown harness %q", name)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("config: %s", strings.Join(errs, "; "))
	}
	return nil
}

// DefaultLogFile is the per-OS global log path.
func DefaultLogFile() string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Logs", "runepost.log")
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "runepost", "runepost.log")
}

func readMap(path string, required bool) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	m := map[string]any{}
	if err := yaml.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// merge deep-merges b over a. Maps merge key by key; anything else
// (including lists) in b replaces a.
func merge(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		if bm, ok := v.(map[string]any); ok {
			if am, ok := out[k].(map[string]any); ok {
				out[k] = merge(am, bm)
				continue
			}
		}
		out[k] = v
	}
	return out
}

// expand replaces ${machine-name}, the only templating in config.
func expand(v any, machine string) {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if s, ok := e.(string); ok {
				t[k] = strings.ReplaceAll(s, "${machine-name}", machine)
			} else {
				expand(e, machine)
			}
		}
	case []any:
		for i, e := range t {
			if s, ok := e.(string); ok {
				t[i] = strings.ReplaceAll(s, "${machine-name}", machine)
			} else {
				expand(e, machine)
			}
		}
	}
}

// Def is a harness definition string: harness/agent/model.
type Def struct{ Harness, Agent, Model string }

func (d Def) String() string {
	if d.Agent == "" && d.Model == "" {
		return d.Harness
	}
	return d.Harness + "/" + d.Agent + "/" + d.Model
}

func KnownHarness(n string) bool { return n == "claude" || n == "opencode" || n == "copilot" }

// ParseDef parses "claude/reviewer", "opencode//qwen3.8-fast",
// "copilot/ask/opus-4.6". Any part after the harness may be empty.
func ParseDef(s string) (Def, error) {
	parts := strings.SplitN(strings.TrimSpace(s), "/", 3)
	d := Def{Harness: parts[0]}
	if len(parts) > 1 {
		d.Agent = parts[1]
	}
	if len(parts) > 2 {
		d.Model = parts[2]
	}
	if d.Harness == "" {
		return d, fmt.Errorf("harness definition %q has no harness", s)
	}
	if d.Harness != strings.ToLower(d.Harness) {
		return d, fmt.Errorf("harness names are lowercase: %q", d.Harness)
	}
	if !KnownHarness(d.Harness) {
		return d, fmt.Errorf("unknown harness %q (claude, opencode, copilot)", d.Harness)
	}
	return d, nil
}
