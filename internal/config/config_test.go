package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const base = `
machine-name: macbook
sources:
  clickup:
    list-id: "42"
    token-env: CLICKUP_TOKEN
    assignee: Chris
    machine-tag: ${machine-name}
    turn: {id: 9863268, value: Needs attention}
worktrees:
  persistent: [alpha, bravo]
  volatile: 2
harness:
  claude: {parallel: 2}
`

func load(t *testing.T, local string) *Config {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(base), 0o644)
	if local != "" {
		os.WriteFile(filepath.Join(dir, "config.local.yaml"), []byte(local), 0o644)
	}
	c, err := Load("/work/repo", dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDefaultsAndMachineTagExpansion(t *testing.T) {
	c := load(t, "")
	cu := c.Sources.ClickUp
	if cu.MachineTag != "macbook" || cu.Prefix != "CU" || cu.StepTracking != "status" || cu.Turn.ID != "9863268" {
		t.Fatalf("%+v", cu)
	}
	if c.Repo.BaseBranch != "main" || c.Repo.ParkingPrefix != "parking/" || c.LockTTL.D().Minutes() != 15 {
		t.Fatalf("%+v", c)
	}
	if c.Parallel("claude") != 2 || c.Parallel("opencode") != 1 {
		t.Fatal("parallel caps")
	}
	if got := c.WorktreesPath("/work/repo"); got != "/work/repo-worktrees" {
		t.Fatalf("worktrees path = %q", got)
	}
}

func TestLocalOverridesMapsMergeAndListsReplace(t *testing.T) {
	c := load(t, `
sources:
  clickup:
    assignee: Dana
worktrees:
  persistent: [charlie]
`)
	cu := c.Sources.ClickUp
	if cu.Assignee != "Dana" || cu.ListID != "42" { // merged key by key
		t.Fatalf("%+v", cu)
	}
	if len(c.Worktrees.Persistent) != 1 || c.Worktrees.Persistent[0] != "charlie" || c.Worktrees.Volatile != 2 { // list replaced
		t.Fatalf("%+v", c.Worktrees)
	}
}

func TestStrictAndValidation(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown key":   {base + "\nbogus: 1\n", "bogus"},
		"no list":       {strings.Replace(base, `list-id: "42"`, `list-id: ""`, 1), "list-id"},
		"field mode":    {strings.Replace(base, "assignee: Chris", "assignee: Chris\n    step-tracking: field", 1), "step-field"},
		"bad transport": {base + "\nmcp: {transport: carrier-pigeon}\n", "transport"},
		"bad harness":   {strings.Replace(base, "claude:", "Claude:", 1), "lowercase"},
	} {
		if _, err := Parse([]byte(tc.yaml), "/w"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestParseDef(t *testing.T) {
	for in, want := range map[string]Def{
		"claude/reviewer":         {"claude", "reviewer", ""},
		"opencode//qwen3.8-fast":  {"opencode", "", "qwen3.8-fast"},
		"copilot/ask/opus-4.6":    {"copilot", "ask", "opus-4.6"},
		"claude":                  {"claude", "", ""},
		"opencode/a/vendor/model": {"opencode", "a", "vendor/model"},
	} {
		got, err := ParseDef(in)
		if err != nil || got != want {
			t.Errorf("%q = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "/agent", "Claude/x", "gemini/x"} {
		if _, err := ParseDef(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestGitHubSource(t *testing.T) {
	c, err := Parse([]byte(`
sources:
  github:
    token-env: GITHUB_TOKEN
    repo: acme/app
    assignee: chris
`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	g := c.Sources.GitHub
	if c.SourceName() != "github" || g.Prefix != "GH" || g.StatusPrefix != "status:" || g.TurnLabel != "needs-user" || g.MachineTag != c.MachineName || c.TurnValue() != "needs-user" || c.FieldMode() {
		t.Fatalf("%+v", g)
	}
}

func TestOneSourceOnlyAndGitHubNeedsARepo(t *testing.T) {
	_, err := Parse([]byte(`
sources:
  clickup: {token-env: A, list-id: L, assignee: c, turn: {id: T, value: V}}
  github: {token-env: B, repo: nope, assignee: c}
`), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "not both") || !strings.Contains(err.Error(), "owner/name") {
		t.Fatalf("%v", err)
	}
}
