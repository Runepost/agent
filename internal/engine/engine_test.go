package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/flow"
	"github.com/runepost/agent/internal/harness"
	"github.com/runepost/agent/internal/mcp"
	"github.com/runepost/agent/internal/source/fake"
	"github.com/runepost/agent/internal/store"
)

var artifactRe = regexp.MustCompile("Write this step's artifact to `([^`]+)`")

// fakeRunner plays the agent: fn gets the step id, turn and a function that
// calls runepost's MCP tools over HTTP, like a real harness would.
type fakeRunner struct {
	mu      sync.Mutex
	prompts map[string]string
	dirs    map[string]string
	fn      func(step string, turn int, call func(tool string, args map[string]any) (string, bool)) harness.Result
	turns   map[string]int
	// hook, if set, runs first; a non-nil result ends the run with it
	hook func(context.Context) *harness.Result
}

func (r *fakeRunner) Run(ctx context.Context, req harness.Request) harness.Result {
	r.mu.Lock()
	if r.prompts == nil {
		r.prompts, r.dirs, r.turns = map[string]string{}, map[string]string{}, map[string]int{}
	}
	m := artifactRe.FindStringSubmatch(req.Prompt)
	path := m[1]
	base := strings.TrimSuffix(filepath.Base(path), ".md") // spec.2
	step := base[:strings.LastIndex(base, ".")]
	var turn int
	fmt.Sscan(base[strings.LastIndex(base, ".")+1:], &turn)
	r.prompts[base] = req.Prompt
	r.dirs[base] = req.Dir
	r.mu.Unlock()
	if r.hook != nil {
		if res := r.hook(ctx); res != nil {
			return *res
		}
	}
	call := func(tool string, args map[string]any) (string, bool) {
		text, isErr, err := mcp.CallTool(ctx, req.MCP.URL, req.MCP.Token, tool, args)
		if err != nil {
			return err.Error(), true
		}
		return text, isErr
	}
	res := r.fn(step, turn, call)
	if res.Outcome == "" {
		res.Outcome = harness.OK
	}
	os.WriteFile(req.ResponseFile, []byte("raw"), 0o644)
	return res
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

type env struct {
	wd   string
	st   *store.Store
	src  *fake.Source
	eng  *Engine
	run  *fakeRunner
	cfg  *config.Config
	flow *flow.Flow
}

func artifactPath(prompt string) string { return artifactRe.FindStringSubmatch(prompt)[1] }

func newEnv(t *testing.T, flowYAML string, git bool) *env {
	t.Helper()
	wd := t.TempDir()
	if git {
		for _, c := range [][]string{{"init", "-b", "main"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"},
			{"commit", "--allow-empty", "-m", "init"}} {
			if out, err := exec.Command("git", append([]string{"-C", wd}, c...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", c, err, out)
			}
		}
	}
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
machine-name: m1
sources:
  clickup:
    list-id: "1"
    token-env: X
    assignee: chris
    turn: {id: "9", value: Needs attention}
repo:
  worktrees-dir: %s
worktrees: {volatile: 2}
harness: {claude: {parallel: 2}}
`, filepath.Join(t.TempDir(), "wts"))), wd)
	if err != nil {
		t.Fatal(err)
	}
	f, err := flow.Parse([]byte(flowYAML))
	if err != nil {
		t.Fatal(err)
	}
	if errs := flow.Validate([]*flow.Flow{f}, "clickup", false); len(errs) > 0 {
		t.Fatal(errs)
	}
	src := fake.New()
	r := &fakeRunner{}
	eng, err := New(Deps{Workdir: wd, Cfg: cfg, Flows: []*flow.Flow{f}, Sources: []sourceT{src}, Runner: r, RetryBackoff: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Close)
	st := store.New(wd)
	for _, d := range []string{st.Root, st.LocksDir(), st.TasksDir()} {
		os.MkdirAll(d, 0o755)
	}
	return &env{wd: wd, st: st, src: src, eng: eng, run: r, cfg: cfg, flow: f}
}

func (e *env) pass(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.eng.Run(ctx, false); err != nil {
		t.Fatal(err)
	}
}

func (e *env) logText(t *testing.T, ref string) string {
	t.Helper()
	for _, p := range []string{e.st.TaskFile(ref), filepath.Join(e.st.ArchiveDir(), ref+".md")} {
		if b, err := os.ReadFile(p); err == nil {
			return string(b)
		}
	}
	t.Fatalf("no task file for %s", ref)
	return ""
}

const noGitFlow = `
name: feature
worktree: none
done: {clickup: Done}
steps:
  - {id: spec, name: Spec, status: {clickup: Spec}, agent: [claude/spec]}
  - {id: plan, name: Plan, status: {clickup: Plan}, agent: [claude/plan]}
`

// The walkthrough of spec 6.7: spec -> plan, plan rejects, spec asks the
// user, the user answers, spec advances, plan finishes the flow.
func TestWalkthroughSpecPlanAndBack(t *testing.T) {
	e := newEnv(t, noGitFlow, false)
	e.src.Add("86abc", "Add login throttle", "")
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		art := func() string {
			e.run.mu.Lock()
			defer e.run.mu.Unlock()
			return artifactPath(e.run.prompts[fmt.Sprintf("%s.%d", step, turn)])
		}()
		switch fmt.Sprintf("%s.%d", step, turn) {
		case "spec.1":
			write(t, art, "spec v1")
		case "plan.1":
			if _, isErr := call("reject", map[string]any{"feedback": "spec lacks error cases"}); isErr {
				t.Error("reject failed")
			}
		case "spec.2":
			write(t, art, "spec v2 ```question\nwhich limit?\n```")
			call("request_user", map[string]any{"message": "which limit?"})
		case "spec.3":
			write(t, art, "spec v3")
		case "plan.2":
			write(t, art, "plan v1")
		}
		return harness.Result{}
	}

	e.e1(t)
	task, _ := e.src.Get(context.Background(), "86abc")
	if !task.Marker || task.Step != "Spec" {
		t.Fatalf("after first pass want marker on spec, got marker=%v step=%q", task.Marker, task.Step)
	}
	if got := e.src.Posted["86abc"]; len(got) != 1 || got[0] != "which limit?" {
		t.Fatalf("posted = %q", got)
	}
	if b := store.ReadFile(e.st.HistoryFile("CU-86abc", "plan", 1, ".f.md")); !strings.Contains(b, "error cases") {
		t.Fatalf("feedback file = %q", b)
	}
	spec2 := e.run.prompts["spec.2"]
	if !strings.Contains(spec2, "spec v1") || !strings.Contains(spec2, "spec lacks error cases") {
		t.Fatalf("spec.2 prompt lacks own artifact or feedback:\n%s", spec2)
	}
	if !strings.Contains(e.logText(t, "CU-86abc"), "| plan.1 | reject | to=spec") {
		t.Fatalf("log lacks reject line:\n%s", e.logText(t, "CU-86abc"))
	}

	// while the marker is on, runepost does nothing
	e.pass(t)
	if _, ok := e.run.prompts["spec.3"]; ok {
		t.Fatal("ran a task that carries the marker")
	}

	// you answer in a comment and hand the turn back
	e.src.Comms["86abc"] = append(e.src.Comms["86abc"], sourceComment("chris", "limit is 5 per minute", time.Now().Add(time.Hour)))
	e.src.Tasks["86abc"].Marker = false
	e.pass(t)
	if !strings.Contains(e.run.prompts["spec.3"], "limit is 5 per minute") || !strings.Contains(e.run.prompts["spec.3"], "spec v2") {
		t.Fatalf("spec.3 prompt lacks the comment or the own artifact:\n%s", e.run.prompts["spec.3"])
	}
	if !strings.Contains(e.run.prompts["plan.2"], "spec v3") {
		t.Fatalf("plan.2 prompt lacks the spec artifact:\n%s", e.run.prompts["plan.2"])
	}
	// the flow is finished: done status set, tag removed, task archived
	if !e.src.Has("SetDone 86abc Done") || !e.src.Has("RemoveMachineTag 86abc") {
		t.Fatalf("calls: %v", e.src.Calls)
	}
	if _, err := os.Stat(filepath.Join(e.st.ArchiveDir(), "CU-86abc.md")); err != nil {
		t.Fatal("task file not archived")
	}
	if _, err := os.Stat(e.st.TaskFile("CU-86abc")); err == nil {
		t.Fatal("task file still active")
	}
	if !strings.Contains(e.logText(t, "CU-86abc"), "| done |") {
		t.Fatal("no done line")
	}
}

func (e *env) e1(t *testing.T) { e.pass(t) }

func TestYouMovingTheStatusDuringARunWins(t *testing.T) {
	e := newEnv(t, noGitFlow, false)
	e.src.Add("1", "T", "")
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		if step == "spec" && turn == 1 {
			e.src.SetStep(context.Background(), "1", "Plan") // you jump ahead
			call("request_user", map[string]any{"message": "dropped"})
			e.src.SetMarker(context.Background(), "1", true) // keeps the pass from running plan
		}
		return harness.Result{}
	}
	e.pass(t)
	if len(e.src.Posted["1"]) != 0 {
		t.Fatalf("intent was applied: %v", e.src.Posted["1"])
	}
	if got := e.src.Tasks["1"].Step; got != "Plan" {
		t.Fatalf("step = %q, want your move to stick", got)
	}
	if !strings.Contains(e.logText(t, "CU-1"), "intents-dropped") {
		t.Fatal("drop not logged")
	}
}

func TestMissingArtifactIsAnErrorAfterRetries(t *testing.T) {
	e := newEnv(t, noGitFlow, false)
	e.src.Add("1", "T", "")
	var runs int
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		runs++
		return harness.Result{}
	}
	e.pass(t)
	if runs != 3 { // 1 run + 2 retries
		t.Fatalf("runs = %d, want 3", runs)
	}
	if !e.src.Tasks["1"].Marker || e.src.Tasks["1"].Step != "Spec" {
		t.Fatalf("task should be parked on spec: %+v", e.src.Tasks["1"])
	}
	if !strings.Contains(e.logText(t, "CU-1"), "| retry |") {
		t.Fatal("retries not logged")
	}
}

func TestMaxTurnsParksTheTask(t *testing.T) {
	e := newEnv(t, `
name: feature
worktree: none
done: {clickup: Done}
steps:
  - {id: spec, status: {clickup: Spec}, agent: [claude/spec], max-turns: 2}
  - {id: plan, status: {clickup: Plan}, agent: [claude/plan]}
`, false)
	e.src.Add("1", "T", "")
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		e.run.mu.Lock()
		art := artifactPath(e.run.prompts[fmt.Sprintf("%s.%d", step, turn)])
		e.run.mu.Unlock()
		if step == "spec" {
			write(t, art, "x")
		} else {
			call("reject", map[string]any{"feedback": "again"})
		}
		return harness.Result{}
	}
	e.pass(t)
	if !e.src.Tasks["1"].Marker {
		t.Fatal("expected the marker after max-turns")
	}
	if !strings.Contains(strings.Join(e.src.Posted["1"], "\n"), "max-turns") {
		t.Fatalf("comment = %v", e.src.Posted["1"])
	}
}

func TestIntentsAreMutuallyExclusiveAndValidated(t *testing.T) {
	e := newEnv(t, noGitFlow, false)
	e.src.Add("1", "T", "")
	var results []string
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		e.run.mu.Lock()
		art := artifactPath(e.run.prompts[fmt.Sprintf("%s.%d", step, turn)])
		e.run.mu.Unlock()
		if step == "spec" {
			text, isErr := call("reject", map[string]any{"feedback": "x"})
			results = append(results, fmt.Sprintf("reject err=%v %s", isErr, text))
			text, isErr = call("goto_step", map[string]any{"id": "plan"})
			results = append(results, fmt.Sprintf("goto err=%v", isErr))
			write(t, art, "ok")
			e.src.SetMarker(context.Background(), "1", true)
			return harness.Result{}
		}
		return harness.Result{}
	}
	e.pass(t)
	if !strings.Contains(results[0], "err=true") { // spec is the first step
		t.Fatalf("reject on the first step must error: %v", results)
	}
	if !strings.Contains(results[1], "err=false") {
		t.Fatalf("goto next must work: %v", results)
	}
}

func TestBranchNameIsMadeByTheBinary(t *testing.T) {
	got := BranchName("CU", "86ABC", "Add login throttle!! (v2)")
	if got != "cu-86abc-add-login-throttle-v2" {
		t.Fatalf("got %q", got)
	}
	if long := BranchName("CU", "1", strings.Repeat("word ", 40)); len(long) > 60 {
		t.Fatalf("len = %d", len(long))
	}
}
