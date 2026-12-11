// Package flow loads and validates the flow files in .runepost/flows/.
package flow

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/runepost/agent/internal/config"
)

const (
	DefaultMaxTurns = 5
	DefaultRetries  = 2
)

type Flow struct {
	Name        string            `yaml:"name"`
	Description string            `yaml:"description"`
	Worktree    string            `yaml:"worktree"` // default for all steps
	Done        map[string]string `yaml:"done"`     // source -> status meaning finished
	Steps       []Step            `yaml:"steps"`
}

type Step struct {
	ID       string            `yaml:"id"`
	Name     string            `yaml:"name"`
	Status   map[string]string `yaml:"status"`
	Approval string            `yaml:"approval"` // never | always
	Agent    []string          `yaml:"agent"`
	Worktree string            `yaml:"worktree"` // none | volatile | persistent
	Timeout  config.Duration   `yaml:"timeout"`
	MaxTurns int               `yaml:"max-turns"`
	OnError  string            `yaml:"on-error"` // retry | ask
	Retries  *int              `yaml:"retries"`
	Builtin  string            `yaml:"builtin"` // rebase | run
	Command  string            `yaml:"command"`
	OnFail   string            `yaml:"on-fail"`
	CanGoto  []string          `yaml:"can-goto"`
}

// Effective values with defaults applied.

func (s Step) Turns() int {
	if s.MaxTurns > 0 {
		return s.MaxTurns
	}
	return DefaultMaxTurns
}

func (s Step) RetryCount() int {
	if s.Retries != nil {
		return *s.Retries
	}
	return DefaultRetries
}

func (s Step) AskOnError() bool { return s.OnError == "ask" }

func (s Step) Always() bool { return s.Approval == "always" }

func (s Step) TimeoutOr(d time.Duration) time.Duration {
	if s.Timeout > 0 {
		return s.Timeout.D()
	}
	return d
}

// Index returns the position of a step id, or -1.
func (f *Flow) Index(id string) int {
	for i, s := range f.Steps {
		if s.ID == id {
			return i
		}
	}
	return -1
}

func (f *Flow) Step(id string) *Step {
	if i := f.Index(id); i >= 0 {
		return &f.Steps[i]
	}
	return nil
}

// Label is what the step indicator holds for a step in the given source:
// the source status in status mode, the step name in field mode.
func (f *Flow) Label(i int, source string, fieldMode bool) string {
	s := f.Steps[i]
	if fieldMode {
		if s.Name != "" {
			return s.Name
		}
		return s.ID
	}
	return s.Status[source]
}

// ByLabel finds the step an indicator value names.
func (f *Flow) ByLabel(label, source string, fieldMode bool) int {
	for i := range f.Steps {
		if l := f.Label(i, source, fieldMode); l != "" && strings.EqualFold(l, label) {
			return i
		}
	}
	return -1
}

// Allowed reports whether goto_step from step `from` to `to` is allowed:
// any earlier step, the next step, or a can-goto target.
func (f *Flow) Allowed(from, to string) bool {
	fi, ti := f.Index(from), f.Index(to)
	if fi < 0 || ti < 0 || fi == ti {
		return false
	}
	if ti < fi || ti == fi+1 {
		return true
	}
	for _, c := range f.Steps[fi].CanGoto {
		if c == to {
			return true
		}
	}
	return false
}

// WorktreeKind is the effective worktree kind of step i.
func (f *Flow) WorktreeKind(i int) string {
	if k := f.Steps[i].Worktree; k != "" {
		return k
	}
	if f.Worktree != "" {
		return f.Worktree
	}
	return "volatile"
}

// UsesWorktree reports whether any step needs git.
func (f *Flow) UsesWorktree() bool {
	for i := range f.Steps {
		if f.WorktreeKind(i) != "none" {
			return true
		}
	}
	return false
}

// LoadDir reads every *.yaml in dir, sorted by file name.
func LoadDir(dir string) ([]*Flow, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("flows: %w", err)
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && (strings.HasSuffix(e.Name(), ".yaml") || strings.HasSuffix(e.Name(), ".yml")) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var out []*Flow
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return nil, err
		}
		f, err := Parse(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		out = append(out, f)
	}
	return out, nil
}

func Parse(b []byte) (*Flow, error) {
	var f Flow
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	return &f, nil
}

// Validate checks the flows against each other and the source setup.
// source is the source name ("clickup"); fieldMode relaxes the status rules.
func Validate(flows []*Flow, source string, fieldMode bool) []error {
	var errs []error
	add := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	if len(flows) == 0 {
		add("no flows found")
	}
	names := map[string]bool{}
	statuses := map[string]string{} // lowercased status -> where
	for _, f := range flows {
		p := "flow " + f.Name
		if f.Name == "" {
			add("a flow has no name")
			continue
		}
		if names[f.Name] {
			add("%s: duplicate flow name", p)
		}
		names[f.Name] = true
		if len(f.Steps) == 0 {
			add("%s: no steps", p)
		}
		if f.Done[source] == "" {
			add("%s: done.%s is required to finish a flow", p, source)
		}
		if !oneOf(f.Worktree, "", "none", "volatile", "persistent") {
			add("%s: worktree must be none, volatile or persistent", p)
		}
		if !fieldMode {
			if d := f.Done[source]; d != "" {
				claim(statuses, d, p+" done", add)
			}
		}
		ids := map[string]bool{}
		for _, s := range f.Steps {
			ids[s.ID] = true
		}
		seen := map[string]bool{}
		for i, s := range f.Steps {
			sp := p + " step " + s.ID
			switch {
			case s.ID == "":
				add("%s: step %d has no id", p, i+1)
				continue
			case s.ID != strings.ToLower(s.ID):
				add("%s: step ids are lowercase", sp)
			case seen[s.ID]:
				add("%s: duplicate step id", sp)
			}
			seen[s.ID] = true
			if !fieldMode {
				if st := s.Status[source]; st == "" {
					add("%s: status.%s is required", sp, source)
				} else {
					claim(statuses, st, sp, add)
				}
			}
			if !oneOf(s.Approval, "", "never", "always") {
				add("%s: approval must be never or always", sp)
			}
			if !oneOf(s.OnError, "", "retry", "ask") {
				add("%s: on-error must be retry or ask", sp)
			}
			if !oneOf(s.Worktree, "", "none", "volatile", "persistent") {
				add("%s: worktree must be none, volatile or persistent", sp)
			}
			if s.Builtin == "" && len(s.Agent) == 0 {
				add("%s: needs an agent or a builtin", sp)
			}
			for _, a := range s.Agent {
				if _, err := config.ParseDef(a); err != nil {
					add("%s: agent: %v", sp, err)
				}
			}
			switch s.Builtin {
			case "":
			case "rebase", "run":
				if f.WorktreeKind(i) == "none" {
					add("%s: builtin %s needs a worktree", sp, s.Builtin)
				}
				if s.Builtin == "run" && strings.TrimSpace(s.Command) == "" {
					add("%s: builtin run needs a command", sp)
				}
			default:
				add("%s: unknown builtin %q", sp, s.Builtin)
			}
			if s.OnFail != "" && !ids[s.OnFail] {
				add("%s: on-fail names unknown step %q", sp, s.OnFail)
			}
			for _, c := range s.CanGoto {
				if !ids[c] {
					add("%s: can-goto names unknown step %q", sp, c)
				}
			}
		}
	}
	return errs
}

func claim(m map[string]string, status, where string, add func(string, ...any)) {
	k := strings.ToLower(status)
	if prev, ok := m[k]; ok {
		add("status %q used twice (%s and %s): statuses must be unique across flows", status, prev, where)
		return
	}
	m[k] = where
}

func oneOf(v string, ok ...string) bool {
	for _, o := range ok {
		if v == o {
			return true
		}
	}
	return false
}
