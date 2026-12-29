package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runepost/agent/internal/gitx"
	"github.com/runepost/agent/internal/harness"
	"github.com/runepost/agent/internal/store"
)

// stopDuringStep cancels Run while the spec step is in flight. The step blocks
// until release is closed or its own context is cancelled.
func stopDuringStep(t *testing.T, abortStep bool) (*env, *store.State) {
	t.Helper()
	e := newEnv(t, noGitFlow, false)
	e.src.Add("1", "Task", "")
	abortCtx, abort := context.WithCancel(context.Background())
	t.Cleanup(abort)
	e.eng.d.Abort = abortCtx
	started, release := make(chan struct{}), make(chan struct{})
	e.run.hook = func(ctx context.Context) *harness.Result {
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return &harness.Result{Outcome: harness.Cancelled}
		}
	}
	e.run.fn = func(step string, turn int, _ func(string, map[string]any) (string, bool)) harness.Result {
		if step != "spec" {
			t.Errorf("step %s started after the stop", step)
		}
		e.run.mu.Lock()
		path := artifactPath(e.run.prompts["spec.1"])
		e.run.mu.Unlock()
		write(t, path, "spec v1")
		return harness.Result{}
	}

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.eng.Run(ctx, true) }()
	<-started
	stop()
	select {
	case <-done:
		t.Fatal("Run returned while a step was still running")
	case <-time.After(200 * time.Millisecond):
	}
	if abortStep {
		abort()
	} else {
		close(release)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	st, err := e.st.Load("CU-1")
	if err != nil {
		t.Fatal(err)
	}
	return e, st
}

func TestStopLetsTheRunningStepFinish(t *testing.T) {
	e, st := stopDuringStep(t, false)
	if log := e.logText(t, "CU-1"); !strings.Contains(log, "exit=0") || strings.Contains(log, "queued=shutdown") {
		t.Fatalf("step did not finish:\n%s", log)
	}
	if task, _ := e.src.Get(context.Background(), "1"); task.Step != "Plan" {
		t.Fatalf("step = %q, state %s", task.Step, st.State)
	}
}

func TestAbortQueuesTheRunningStepAgain(t *testing.T) {
	e, st := stopDuringStep(t, true)
	if st.State != store.Queued || !strings.Contains(e.logText(t, "CU-1"), "queued=shutdown") {
		t.Fatalf("state %s:\n%s", st.State, e.logText(t, "CU-1"))
	}
}

func TestAbortCommitsPartialWorkToTheBranch(t *testing.T) {
	e := newEnv(t, `
name: feature
done: {clickup: Done}
steps:
  - {id: implement, status: {clickup: Implement}, agent: [claude/implement]}
`, true)
	e.src.Add("1", "Task", "")
	abortCtx, abort := context.WithCancel(context.Background())
	e.eng.d.Abort = abortCtx
	var branch string
	e.run.hook = func(ctx context.Context) *harness.Result {
		e.run.mu.Lock()
		dir := e.run.dirs["implement.1"]
		e.run.mu.Unlock()
		branch = gitOut(t, dir, "rev-parse", "--abbrev-ref", "HEAD")
		// the agent is stopped with a conflicting rebase and a new file
		write(t, filepath.Join(dir, "a.txt"), "task\n")
		gitOut(t, dir, "add", "-A")
		gitOut(t, dir, "commit", "-m", "task")
		write(t, filepath.Join(e.wd, "a.txt"), "main\n")
		gitOut(t, e.wd, "add", "a.txt")
		gitOut(t, e.wd, "commit", "-m", "main")
		if _, err := gitx.Run(context.Background(), dir, "rebase", "main"); err == nil {
			t.Error("want a rebase conflict")
		}
		write(t, filepath.Join(dir, "partial.txt"), "half done\n")
		abort()
		<-ctx.Done()
		return &harness.Result{Outcome: harness.Cancelled}
	}
	ctx, stop := context.WithCancel(context.Background())
	e.run.fn = nil
	done := make(chan error, 1)
	go func() { done <- e.eng.Run(ctx, true) }()
	<-abortCtx.Done()
	stop()
	<-done

	if got := gitOut(t, e.wd, "show", branch+":partial.txt"); got != "half done" {
		t.Fatalf("partial.txt = %q", got)
	}
	if got := gitOut(t, e.wd, "show", branch+":a.txt"); got != "task" {
		t.Fatalf("a.txt = %q", got)
	}

	// the next run checks the branch out again and finds the work
	e.eng.d.Abort = context.Background()
	found := false
	e.run.hook = func(context.Context) *harness.Result {
		e.run.mu.Lock()
		dir := e.run.dirs["implement.1"]
		e.run.mu.Unlock()
		_, err := os.Stat(filepath.Join(dir, "partial.txt"))
		found = err == nil
		return &harness.Result{Outcome: harness.Failed}
	}
	e.pass(t)
	if !found {
		t.Fatalf("the next run did not get the partial work:\n%s", e.logText(t, "CU-1"))
	}
}
