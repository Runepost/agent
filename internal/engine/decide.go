package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/runepost/agent/internal/store"
)

// runCommand is `builtin: run`: the binary runs a shell string from the flow
// file in the step's worktree. No agent, no tokens.
func (e *Engine) runCommand(ctx context.Context, rc *runCtx) stepResult {
	step := rc.step
	tctx, cancel := context.WithTimeout(ctx, step.TimeoutOr(DefaultTimeout))
	defer cancel()
	rf, err := os.Create(e.absHistory(rc, ".r.md"))
	if err != nil {
		return stepResult{err: err}
	}
	defer rf.Close()
	cmd := exec.CommandContext(tctx, "sh", "-c", step.Command)
	cmd.Dir = rc.wt.Path
	cmd.Env = e.env()
	cmd.Stdout, cmd.Stderr = rf, rf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	runErr := cmd.Run()
	dur := time.Since(start).Round(time.Millisecond)
	if ctx.Err() != nil {
		return stepResult{queued: true}
	}
	if tctx.Err() != nil {
		return stepResult{err: fmt.Errorf("command timed out after %s", step.TimeoutOr(DefaultTimeout)), exit: -1}
	}
	code := 0
	if runErr != nil {
		ee, ok := runErr.(*exec.ExitError)
		if !ok {
			return stepResult{err: runErr, exit: -1} // spawn error
		}
		code = ee.ExitCode()
	}
	e.writeArtifact(rc, fmt.Sprintf("# Run\n\nCommand: `%s`\n\nExit code: %d\n\nDuration: %s\n\nFull output: `%s`\n",
		step.Command, code, dur, e.absHistory(rc, ".r.md")))
	if code == 0 {
		return stepResult{}
	}
	e.log.Warn("command failed", "task", rc.ref, "step", step.ID, "command", step.Command, "exit", code, "output", e.absHistory(rc, ".r.md"))
	return stepResult{failed: true, exit: code, failTail: tailOf(e.absHistory(rc, ".r.md"), MaxFailureTail)}
}

func tailOf(path string, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, _ := f.Stat()
	if st.Size() > int64(max) {
		f.Seek(st.Size()-int64(max), io.SeekStart)
	}
	b, _ := io.ReadAll(f)
	return string(bytes.ToValidUTF8(b, nil))
}

// decision is the outcome of a step, decided by the binary (spec 6.3).
type decision struct {
	kind     string // advance | goto | park | dropped
	to       int    // goto: step index
	feedback string
	comment  string
	state    string // park: waiting-user | failed
	reason   string
	accept   bool // the artifact counts as the step's accepted artifact
	finish   bool // the flow is complete
	skipped  []string
}

func (e *Engine) decide(ctx context.Context, rc *runCtx, res stepResult) decision {
	step, f := rc.step, rc.f
	// 1. you moved the step indicator during the run: your change wins
	if after, err := rc.src.Get(ctx, rc.st.ID); err == nil && !strings.EqualFold(after.Step, rc.t.Step) {
		return decision{kind: "dropped", reason: "step-indicator-changed"}
	}
	// 2. the run errored or timed out (retries are used up)
	if res.err != nil {
		return decision{kind: "park", state: store.Failed, reason: "error",
			comment: fmt.Sprintf("Step %s failed on turn %d: %v. See %s.", step.ID, rc.turn, res.err, e.absHistory(rc, ".r.md"))}
	}
	// a failing builtin run goes back to on-fail with its output as feedback
	if res.failed {
		if step.OnFail == "" {
			return decision{kind: "park", state: store.WaitingUser, reason: "run-failed",
				comment: fmt.Sprintf("Step %s: `%s` exited with %d. See %s.", step.ID, step.Command, res.exit, e.absHistory(rc, ".r.md"))}
		}
		return decision{kind: "goto", to: f.Index(step.OnFail), feedback: "`" + step.Command + "` failed (exit " + fmt.Sprint(res.exit) + "). Output tail:\n\n" + res.failTail, reason: "run-failed"}
	}
	hasArt := hasArtifact(rc.artifactFile(e))
	if in := res.intent; in != nil {
		switch in.Kind {
		case "reject", "goto":
			to := f.Index(in.Target)
			d := decision{kind: "goto", to: to, feedback: in.Feedback, reason: in.Kind}
			for i := rc.idx + 1; i < to; i++ {
				d.skipped = append(d.skipped, f.Steps[i].ID)
			}
			return d
		case "request_user":
			msg := strings.TrimSpace(in.Message)
			if msg == "" {
				msg = fmt.Sprintf("Step %s needs your attention.", step.ID)
				if hasArt {
					msg += " See the artifact: " + e.absHistory(rc, ".md")
				}
			}
			return decision{kind: "park", state: store.WaitingUser, reason: "request_user", comment: msg, accept: hasArt}
		}
	}
	if step.Always() {
		return decision{kind: "park", state: store.WaitingUser, reason: "approval", accept: hasArt,
			comment: fmt.Sprintf("Step %s done, awaiting approval. Artifact: %s", step.ID, e.absHistory(rc, ".md"))}
	}
	d := decision{kind: "advance", to: rc.idx + 1, accept: hasArt}
	d.finish = d.to >= len(f.Steps)
	return d
}

// apply writes the decision to the task state and the source. It reports
// whether a finished flow may be closed.
func (e *Engine) apply(ctx context.Context, rc *runCtx, d decision) (canFinish bool) {
	st, step, src, ref := rc.st, rc.step, rc.src, rc.ref
	logf := func(ev string, kv ...string) { e.st.Log(ref, step.ID, rc.turn, ev, kv...) }
	failed := false
	warn := func(what string, err error) {
		if err != nil {
			failed = true
			logf("error", "source="+what, "err="+oneLine(err.Error()))
		}
	}
	st.Feedback = ""
	if d.accept {
		if st.Artifacts == nil {
			st.Artifacts = map[string]int{}
		}
		st.Artifacts[step.ID] = rc.turn
		if b, err := os.ReadFile(rc.artifactFile(e)); err == nil {
			os.WriteFile(e.st.TaskDir(ref)+"/"+step.ID+".md", b, 0o644)
		}
	}
	switch d.kind {
	case "dropped":
		st.State = store.Queued
		logf("tool", "intents-dropped", "reason="+d.reason)
	case "goto":
		target := rc.f.Steps[d.to]
		if d.feedback == "" {
			d.feedback = "(no feedback given)"
		}
		fname := fmt.Sprintf("%s.%d.f.md", step.ID, rc.turn)
		os.WriteFile(e.st.HistoryDir(ref)+"/"+fname, []byte(d.feedback+"\n"), 0o644)
		st.Feedback, st.Step, st.State = fname, target.ID, store.Queued
		warn("set-step", src.SetStep(ctx, st.ID, rc.f.Label(d.to, src.Name(), e.fieldMode(src))))
		kv := []string{"to=" + target.ID}
		if len(d.skipped) > 0 {
			kv = append(kv, "skipped="+strings.Join(d.skipped, ","))
		}
		ev := "reject"
		if d.reason == "goto" {
			ev = "goto"
		}
		if d.reason == "run-failed" {
			ev = "advance"
			kv = append(kv, "on-fail=true")
		}
		logf(ev, kv...)
	case "park":
		st.State = d.state
		warn("comment", src.PostComment(ctx, st.ID, d.comment))
		warn("marker", src.SetMarker(ctx, st.ID, true))
		if d.reason == "error" {
			logf("error", "err="+oneLine(d.comment))
		}
		logf("parked", "reason="+d.reason, "marker="+e.d.Cfg.TurnValue())
	case "advance":
		if d.to >= len(rc.f.Steps) {
			warn("done", src.SetDone(ctx, st.ID, rc.f.Done[src.Name()]))
			logf("advance", "to=done")
			break
		}
		next := rc.f.Steps[d.to]
		st.Step, st.State = next.ID, store.Queued
		warn("set-step", src.SetStep(ctx, st.ID, rc.f.Label(d.to, src.Name(), e.fieldMode(src))))
		logf("advance", "to="+next.ID)
	}
	return !failed
}

// finish ends a task whose status is the flow's done status and that has no
// marker (spec 8). It does not push or open a PR.
func (e *Engine) finish(ctx context.Context, src sourceT, st *store.State, f flowT) error {
	ref := st.Ref()
	// everything is committed: worktrees were released clean after every step
	if err := src.RemoveMachineTag(ctx, st.ID); err != nil {
		return fmt.Errorf("remove machine tag: %w", err)
	}
	st.State, st.Worktree = store.Done, ""
	e.save(st)
	e.st.Log(ref, "", 0, "done", "branch="+orNone(st.Branch))
	return e.st.Archive(ref)
}
