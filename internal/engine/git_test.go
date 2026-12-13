package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runepost/agent/internal/gitx"
	"github.com/runepost/agent/internal/harness"
)

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// implement (volatile worktree, agent) -> test (builtin run, on-fail
// implement) -> finalize (builtin rebase). The failing test sends its output
// back to implement; commits are made by the binary; nothing is pushed.
func TestGitFlowRunFailureRebaseAndFinish(t *testing.T) {
	e := newEnv(t, `
name: feature
done: {clickup: Done}
steps:
  - {id: implement, status: {clickup: Implement}, agent: [claude/implement]}
  - id: test
    status: {clickup: Test}
    builtin: run
    command: "grep -q v2 feature.txt || { echo 'want v2'; exit 3; }"
    on-fail: implement
  - id: finalize
    status: {clickup: Finalize}
    builtin: rebase
    agent: [claude/rebase]
`, true)
	e.src.Add("86abc", "Add feature", "")
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		key := fmt.Sprintf("%s.%d", step, turn)
		e.run.mu.Lock()
		art := artifactPath(e.run.prompts[key])
		dir := e.run.dirs[key]
		e.run.mu.Unlock()
		content := "v1\n"
		if turn >= 2 {
			content = "v2\n"
		}
		write(t, filepath.Join(dir, "feature.txt"), content)
		write(t, art, "implemented "+content)
		return harness.Result{}
	}
	// main moves on meanwhile, so the final rebase has work to do
	e.pass(t)

	ref := "CU-86abc"
	branch := "cu-86abc-add-feature"
	if !strings.Contains(e.run.prompts["implement.2"], "want v2") {
		t.Fatalf("implement.2 lacks the failing test output:\n%s", e.run.prompts["implement.2"])
	}
	if b := archivedFeedback(e, ref, "test", 1); !strings.Contains(b, "want v2") {
		t.Fatalf("test.1.f.md = %q", b)
	}
	log := gitOut(t, e.wd, "log", "--format=%s", branch)
	for _, want := range []string{"runepost(CU-86abc): implement turn 1", "runepost(CU-86abc): implement turn 2"} {
		if !strings.Contains(log, want) {
			t.Fatalf("branch log lacks %q:\n%s", want, log)
		}
	}
	if got := gitOut(t, e.wd, "show", branch+":feature.txt"); got != "v2" {
		t.Fatalf("feature.txt on branch = %q", got)
	}
	// volatile worktrees are removed after every step
	wts, _ := os.ReadDir(e.cfg.WorktreesPath(e.wd))
	for _, w := range wts {
		t.Fatalf("worktree left behind: %s", w.Name())
	}
	if !e.src.Has("SetDone 86abc Done") {
		t.Fatalf("calls: %v", e.src.Calls)
	}
	if _, err := os.Stat(filepath.Join(e.st.ArchiveDir(), ref+".md")); err != nil {
		t.Fatal("not archived")
	}
	for _, line := range []string{"| test.1 | advance | to=implement on-fail=true", "| finalize.1 | advance | to=done"} {
		if !strings.Contains(e.logText(t, ref), line) {
			t.Fatalf("log lacks %q:\n%s", line, e.logText(t, ref))
		}
	}
}

func archivedFeedback(e *env, ref, step string, turn int) string {
	b, _ := os.ReadFile(filepath.Join(e.st.ArchiveDir(), ref, "history", fmt.Sprintf("%s.%d.f.md", step, turn)))
	return string(b)
}

func TestRebaseConflictRunsTheAgent(t *testing.T) {
	e := newEnv(t, `
name: feature
done: {clickup: Done}
steps:
  - {id: implement, status: {clickup: Implement}, agent: [claude/implement]}
  - id: finalize
    status: {clickup: Finalize}
    builtin: rebase
    agent: [claude/rebase]
`, true)
	write(t, filepath.Join(e.wd, "f.txt"), "base\n")
	gitOut(t, e.wd, "add", "-A")
	gitOut(t, e.wd, "commit", "-m", "base file")
	e.src.Add("1", "Conflict", "")
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		key := fmt.Sprintf("%s.%d", step, turn)
		e.run.mu.Lock()
		art := artifactPath(e.run.prompts[key])
		dir := e.run.dirs[key]
		e.run.mu.Unlock()
		switch step {
		case "implement":
			write(t, filepath.Join(dir, "f.txt"), "branch\n")
			// main changes the same line after the branch was cut
			write(t, filepath.Join(e.wd, "g.txt"), "x")
			exec.Command("git", "-C", e.wd, "add", "-A").Run()
			os.WriteFile(filepath.Join(e.wd, "f.txt"), []byte("main\n"), 0o644)
			exec.Command("git", "-C", e.wd, "commit", "-am", "main moves").Run()
		case "finalize":
			if !strings.Contains(e.run.prompts[key], "f.txt") || !strings.Contains(e.run.prompts[key], "Rebase conflict") {
				t.Errorf("finalize prompt lacks the conflict files:\n%s", e.run.prompts[key])
			}
			exec.Command("git", "-C", dir, "rebase", "main").Run()
			write(t, filepath.Join(dir, "f.txt"), "resolved\n")
			exec.Command("git", "-C", dir, "add", "-A").Run()
			exec.Command("git", "-C", dir, "-c", "core.editor=true", "rebase", "--continue").Run()
		}
		write(t, art, "done")
		return harness.Result{}
	}
	e.pass(t)
	if !e.src.Has("SetDone 1 Done") {
		t.Fatalf("not finished, calls: %v\nlog:\n%s", e.src.Calls, e.logText(t, "CU-1"))
	}
	if got := gitOut(t, e.wd, "show", "cu-1-conflict:f.txt"); got != "resolved" {
		t.Fatalf("f.txt = %q", got)
	}
}

func TestExistingBranchStopsTheTask(t *testing.T) {
	e := newEnv(t, `
name: feature
done: {clickup: Done}
steps:
  - {id: implement, status: {clickup: Implement}, agent: [claude/implement]}
`, true)
	gitOut(t, e.wd, "branch", "cu-1-clash")
	e.src.Add("1", "Clash", "")
	e.run.fn = func(string, int, func(string, map[string]any) (string, bool)) harness.Result {
		t.Error("agent must not run")
		return harness.Result{}
	}
	e.pass(t)
	if !e.src.Tasks["1"].Marker || !strings.Contains(strings.Join(e.src.Posted["1"], ""), "already exists") {
		t.Fatalf("want marker + reason, got marker=%v posted=%v", e.src.Tasks["1"].Marker, e.src.Posted["1"])
	}
}

func TestPersistentWorktreeParksAfterTheStep(t *testing.T) {
	e := newEnv(t, `
name: feature
done: {clickup: Done}
steps:
  - {id: implement, status: {clickup: Implement}, agent: [claude/implement], worktree: persistent}
`, true)
	e.eng.pool.Persistent = []string{"alpha"}
	e.src.Add("1", "Persist", "")
	e.run.fn = func(step string, turn int, call func(string, map[string]any) (string, bool)) harness.Result {
		key := fmt.Sprintf("%s.%d", step, turn)
		e.run.mu.Lock()
		art, dir := artifactPath(e.run.prompts[key]), e.run.dirs[key]
		e.run.mu.Unlock()
		if got := gitx.CurrentBranch(context.Background(), dir); got != "cu-1-persist" {
			t.Errorf("worktree is on %q", got)
		}
		write(t, filepath.Join(dir, "a.txt"), "a")
		write(t, art, "ok")
		return harness.Result{}
	}
	e.pass(t)
	wt := filepath.Join(e.cfg.WorktreesPath(e.wd), "alpha")
	if got := gitx.CurrentBranch(context.Background(), wt); got != "parking/alpha" {
		t.Fatalf("persistent worktree parked on %q", got)
	}
	if got := gitOut(t, e.wd, "show", "cu-1-persist:a.txt"); got != "a" {
		t.Fatalf("a.txt = %q", got)
	}
}

func TestPersistentStepWithoutPersistentWorktreesIsAnError(t *testing.T) {
	e := newEnv(t, `
name: feature
done: {clickup: Done}
steps:
  - {id: implement, status: {clickup: Implement}, agent: [claude/implement], worktree: persistent}
`, true)
	e.eng.pool.Persistent = nil
	e.src.Add("1", "Nowhere", "")
	e.run.fn = func(string, int, func(string, map[string]any) (string, bool)) harness.Result {
		t.Error("agent must not run")
		return harness.Result{}
	}
	e.pass(t)
	if !e.src.Tasks["1"].Marker || !strings.Contains(strings.Join(e.src.Posted["1"], ""), "worktrees.persistent is empty") {
		t.Fatalf("want marker + reason, got marker=%v posted=%v", e.src.Tasks["1"].Marker, e.src.Posted["1"])
	}
}
