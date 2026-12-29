package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/flow"
	"github.com/runepost/agent/internal/gitx"
	"github.com/runepost/agent/internal/harness"
	"github.com/runepost/agent/internal/lock"
	"github.com/runepost/agent/internal/mcp"
	"github.com/runepost/agent/internal/prompt"
	"github.com/runepost/agent/internal/source"
	"github.com/runepost/agent/internal/store"
	"github.com/runepost/agent/internal/worktree"
)

// runCtx is one step run of one task.
type runCtx struct {
	src  source.Source
	f    *flow.Flow
	idx  int
	step flow.Step
	st   *store.State
	ref  string
	turn int
	t    source.Task // the task when the run started
	lk   *lock.Lock
	wt   *worktree.WT
	held map[string]bool // harnesses counted against their parallel cap
}

func (rc *runCtx) artifactFile(e *Engine) string {
	return e.st.HistoryFile(rc.ref, rc.step.ID, rc.turn, ".md")
}

// consider decides what to do with one known task and starts its step when it
// is the agent's turn and resources are free. It reports whether a step started.
func (e *Engine) consider(ctx context.Context, ref string) bool {
	e.mu.Lock()
	busy := e.running[ref]
	e.mu.Unlock()
	if busy {
		return false
	}
	lk, cleared, err := lock.Acquire(e.st.LocksDir(), "task-"+ref, e.d.Cfg.LockTTL.D())
	if err != nil {
		return false
	}
	started := false
	defer func() {
		if !started {
			lk.Release()
		}
	}()
	st, err := e.st.Load(ref)
	if err != nil {
		e.note(ref, slog.LevelError, "cannot load task file", "err", err)
		return false
	}
	if st.State == store.Done {
		return false
	}
	src, f := e.source(st.Source), e.flowByName(st.Flow)
	if src == nil || f == nil {
		e.log.Error("task refers to unknown source or flow", "task", ref, "source", st.Source, "flow", st.Flow)
		return false
	}
	if cleared || st.State == store.Running {
		e.st.Log(ref, "", 0, "lock-cleared", store.KV("task", ref))
		st.State = store.Queued
		e.save(st)
	}
	t, err := src.Get(ctx, st.ID)
	if err != nil {
		e.log.Error("get task", "task", ref, "err", err)
		return false
	}
	// whose turn: the marker is the only thing that says it
	if t.Marker {
		if st.State != store.WaitingUser && st.State != store.Failed {
			st.State = store.WaitingUser
			e.save(st)
		}
		e.note(ref, slog.LevelInfo, "waiting for you", "step", st.Step, "marker", e.d.Cfg.TurnValue())
		return false
	}
	if st.State == store.WaitingUser || st.State == store.Failed {
		e.st.Log(ref, st.Step, e.st.LastTurn(ref, st.Step), "resumed", "marker=removed")
		st.State = store.Queued
		e.save(st)
	}
	fm := e.fieldMode(src)
	if d := f.Done[src.Name()]; d != "" && strings.EqualFold(t.Status, d) {
		if err := e.finish(ctx, src, st, f); err != nil {
			e.log.Error("finish", "task", ref, "err", err)
		}
		return false
	}
	idx := f.ByLabel(t.Step, src.Name(), fm)
	if idx < 0 {
		e.note(ref, slog.LevelWarn, "status label is not a step of the flow, leaving the task alone",
			"flow", f.Name, "status", t.Step, "steps", strings.Join(e.stepIDs(f), ","))
		return false // a status outside the flow: the user's
	}
	rc := &runCtx{src: src, f: f, idx: idx, step: f.Steps[idx], st: st, ref: ref, t: t, lk: lk, held: map[string]bool{}}
	if st.Step != rc.step.ID {
		st.Step = rc.step.ID // you moved it
	}
	last := e.st.LastTurn(ref, rc.step.ID)
	rc.turn = last + 1
	if last-st.TurnFloor[rc.step.ID] >= rc.step.Turns() {
		e.parkMaxTurns(ctx, rc, last)
		return false
	}
	if rc.step.Builtin == "" {
		if !e.reserveHarness(rc) {
			e.note(ref, slog.LevelInfo, "queued: every harness of the step is busy or in a usage-limit window",
				"step", rc.step.ID, "agents", strings.Join(rc.step.Agent, ","))
			return false // all harnesses limited or busy: stays queued
		}
	}
	if kind := f.WorktreeKind(idx); kind != "none" {
		if !st.BranchCreated && gitx.BranchExists(e.d.Abort, e.d.Workdir, st.Branch) {
			e.dropAll(rc)
			e.failTask(ctx, rc, fmt.Sprintf("branch %s already exists, so runepost will not create it", st.Branch))
			return false
		}
		if kind == "persistent" && len(e.pool.Persistent) == 0 || kind == "volatile" && e.pool.Volatile == 0 {
			e.dropAll(rc)
			e.failTask(ctx, rc, fmt.Sprintf("step %s needs a %s worktree but worktrees.%s is empty in the config", rc.step.ID, kind, kind))
			return false
		}
		wt, err := e.pool.Claim(e.d.Abort, kind == "persistent", st.ID, st.Branch)
		if err != nil {
			e.dropAll(rc)
			if e.d.Abort.Err() != nil {
				return false // aborted, not broken: stays queued
			}
			if errors.Is(err, worktree.ErrNoneFree) {
				e.note(ref, slog.LevelInfo, "queued: every "+kind+" worktree is in use", "step", rc.step.ID)
			} else {
				e.log.Error("claim worktree", "task", ref, "err", err)
				e.failTask(ctx, rc, "could not claim a worktree: "+err.Error())
			}
			return false
		}
		rc.wt = wt
		st.BranchCreated = true
	}
	started = true
	e.settled(ref)
	e.mu.Lock()
	e.running[ref] = true
	e.mu.Unlock()
	e.wg.Add(1)
	// a started step outlives ctx: only Abort interrupts it
	go e.execute(e.d.Abort, rc)
	return true
}

func (e *Engine) parkMaxTurns(ctx context.Context, rc *runCtx, last int) {
	var bounce []string
	for _, s := range rc.f.Steps {
		if n := e.st.LastTurn(rc.ref, s.ID) - rc.st.TurnFloor[s.ID]; n > 1 {
			bounce = append(bounce, fmt.Sprintf("%s (%d runs)", s.ID, n))
		}
	}
	msg := fmt.Sprintf("Step %s reached max-turns (%d). Steps bouncing: %s. Remove the marker to let it run again.",
		rc.step.ID, rc.step.Turns(), strings.Join(bounce, ", "))
	if rc.st.TurnFloor == nil {
		rc.st.TurnFloor = map[string]int{}
	}
	rc.st.TurnFloor[rc.step.ID] = last
	e.park(ctx, rc.src, rc.st.ID, msg)
	rc.st.State = store.WaitingUser
	e.save(rc.st)
	e.st.Log(rc.ref, rc.step.ID, last, "parked", "reason=max-turns", store.KV("marker", e.d.Cfg.TurnValue()))
}

// failTask parks a task that cannot run (branch exists, no worktree possible).
func (e *Engine) failTask(ctx context.Context, rc *runCtx, reason string) {
	e.park(ctx, rc.src, rc.st.ID, "runepost: "+reason)
	rc.st.State = store.Failed
	e.save(rc.st)
	e.st.Log(rc.ref, rc.step.ID, e.st.LastTurn(rc.ref, rc.step.ID), "parked", "reason="+oneLine(reason))
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (e *Engine) tryHold(rc *runCtx, name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rc.held[name] {
		return true
	}
	if e.use[name] >= e.d.Cfg.Parallel(name) {
		return false
	}
	e.use[name]++
	rc.held[name] = true
	return true
}

func (e *Engine) drop(rc *runCtx, name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rc.held[name] {
		rc.held[name] = false
		e.use[name]--
	}
}

func (e *Engine) dropAll(rc *runCtx) {
	for n := range rc.held {
		e.drop(rc, n)
	}
}

// reserveHarness holds the first harness of the chain that is neither in a
// usage-limit window nor at its parallel cap.
func (e *Engine) reserveHarness(rc *runCtx) bool {
	for _, a := range rc.step.Agent {
		def, err := config.ParseDef(a)
		if err != nil {
			e.note(rc.ref, slog.LevelError, "bad agent definition", "agent", a, "err", err)
			continue
		}
		if _, blocked := e.hs.BlockedUntil(def.Harness, e.d.Now()); blocked {
			continue
		}
		if e.tryHold(rc, def.Harness) {
			return true
		}
	}
	return false
}

type stepResult struct {
	err      error
	queued   bool // nothing could run: no turn consumed
	failed   bool // builtin run exited non-zero
	failTail string
	agent    string
	exit     int
	intent   *mcp.Intent
}

func (e *Engine) execute(ctx context.Context, rc *runCtx) {
	ref, st, step := rc.ref, rc.st, rc.step
	defer func() {
		if r := recover(); r != nil {
			e.log.Error("panic in step", "task", ref, "step", step.ID, "panic", r)
		}
		e.dropAll(rc)
		rc.lk.Release()
		e.mu.Lock()
		delete(e.running, ref)
		e.mu.Unlock()
		e.wg.Done()
		e.poke()
	}()
	cctx := context.WithoutCancel(ctx) // cleanup must survive shutdown

	st.State, st.Turn = store.Running, rc.turn
	if rc.wt != nil {
		st.Worktree = rc.wt.Name
		if rc.wt.Cleared {
			e.st.Log(ref, "", 0, "lock-cleared", "worktree="+rc.wt.Name)
		}
	}
	e.save(st)
	agentDesc := "builtin=" + step.Builtin
	if step.Builtin == "" {
		agentDesc = "agent=" + step.Agent[0]
	}
	e.st.Log(ref, step.ID, rc.turn, "step-start", "worktree="+orNone(st.Worktree), agentDesc)

	in, cursor := e.buildPrompt(ctx, rc)
	text := prompt.Build(in)
	os.MkdirAll(e.st.HistoryDir(ref), 0o755)
	pfile := e.st.HistoryFile(ref, step.ID, rc.turn, ".p.md")
	os.WriteFile(pfile, []byte(text), 0o644)

	started := time.Now()
	var res stepResult
	for attempt := 0; ; attempt++ {
		os.Remove(rc.artifactFile(e))
		res = e.runStep(ctx, rc, in, text)
		if res.err == nil || res.queued || ctx.Err() != nil || step.AskOnError() || attempt >= step.RetryCount() {
			break
		}
		wait := e.d.RetryBackoff << attempt
		e.st.Log(ref, step.ID, rc.turn, "retry", store.KV("attempt", attempt+1), "error="+oneLine(res.err.Error()), store.KV("wait", wait))
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	dur := time.Since(started).Round(time.Second)

	if res.queued || ctx.Err() != nil {
		// nothing ran (limits, shutdown): the turn is not consumed
		for _, suf := range []string{".p.md", ".r.md", ".md", ".f.md"} {
			os.Remove(e.st.HistoryFile(ref, step.ID, rc.turn, suf))
		}
		st.State, st.Worktree = store.Queued, ""
		if err := e.keepPartialWork(cctx, rc); err != nil {
			e.log.Error("keep partial work: the worktree was kept", "task", ref, "step", step.ID, "err", err)
		}
		e.save(st)
		reason := "usage-limit"
		if ctx.Err() != nil {
			reason = "shutdown"
		}
		e.st.Log(ref, step.ID, rc.turn, "step-end", "queued="+reason)
		return
	}

	d := e.decide(cctx, rc, res)
	e.st.Log(ref, step.ID, rc.turn, "step-end", store.KV("exit", res.exit), store.KV("duration", dur), "artifact="+artifactNote(rc, e))

	// commit, never push; then release the worktree
	var gitErr error
	if rc.wt != nil {
		if _, err := gitx.CommitAll(cctx, rc.wt.Path, fmt.Sprintf("runepost(%s): %s turn %d", ref, step.ID, rc.turn)); err != nil {
			gitErr = err
		}
		if err := e.releaseWorktree(cctx, rc); err != nil && gitErr == nil {
			gitErr = err
		}
	}
	if gitErr != nil {
		e.log.Error("commit or worktree release failed", "task", ref, "step", step.ID, "err", gitErr)
		d = decision{kind: "park", state: store.Failed, reason: "git",
			comment: fmt.Sprintf("Step %s could not be committed or its worktree released cleanly: %v. The worktree was kept.", step.ID, gitErr)}
	}
	st.Worktree = ""
	if cursor != "" && d.kind != "dropped" {
		st.CommentsCursor = cursor
	}
	canFinish := e.apply(cctx, rc, d)
	e.save(st)
	if d.finish && canFinish {
		if err := e.finish(cctx, rc.src, st, rc.f); err != nil {
			e.log.Error("finish", "task", ref, "err", err)
		}
	}
}

// keepPartialWork commits what an interrupted step left in its worktree to the
// task branch and releases the worktree, so the next run can check it out.
func (e *Engine) keepPartialWork(ctx context.Context, rc *runCtx) error {
	if rc.wt == nil {
		return nil
	}
	gitx.AbortRebase(ctx, rc.wt.Path) // never commit a half-done rebase
	_, err := gitx.CommitAll(ctx, rc.wt.Path, fmt.Sprintf("runepost(%s): %s turn %d (interrupted)", rc.ref, rc.step.ID, rc.turn))
	if rerr := e.releaseWorktree(ctx, rc); err == nil {
		err = rerr
	}
	return err
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func artifactNote(rc *runCtx, e *Engine) string {
	if hasArtifact(rc.artifactFile(e)) {
		return filepath.Base(rc.artifactFile(e))
	}
	return "none"
}

func hasArtifact(path string) bool {
	return strings.TrimSpace(store.ReadFile(path)) != ""
}

func (e *Engine) releaseWorktree(ctx context.Context, rc *runCtx) error {
	if rc.wt == nil {
		return nil
	}
	err := rc.wt.Release(ctx)
	rc.wt = nil
	return err
}

func (e *Engine) buildPrompt(ctx context.Context, rc *runCtx) (prompt.Input, string) {
	ref, f, st := rc.ref, rc.f, rc.st
	in := prompt.Input{Ref: ref, Title: rc.t.Title, Body: rc.t.Body, Flow: f.Name,
		StepID: rc.step.ID, StepName: rc.step.Name, Position: rc.idx + 1, Total: len(f.Steps), Turn: rc.turn,
		ArtifactPath: rc.artifactFile(e),
		StepPrompt:   store.ReadFile(filepath.Join(e.st.PromptsDir(), rc.step.ID+".md"))}
	if rc.idx > 0 {
		in.Prev = f.Steps[rc.idx-1].Name
	}
	if rc.idx+1 < len(f.Steps) {
		in.Next = f.Steps[rc.idx+1].Name
	}
	for j := rc.idx - 1; j >= 0; j-- {
		id := f.Steps[j].ID
		if t, ok := st.Artifacts[id]; ok {
			if text := store.ReadFile(e.st.HistoryFile(ref, id, t, ".md")); text != "" {
				in.PrevArtifact = &prompt.Artifact{Step: id, Text: text}
				break
			}
		}
	}
	if t, ok := st.Artifacts[rc.step.ID]; ok {
		in.OwnArtifact = store.ReadFile(e.st.HistoryFile(ref, rc.step.ID, t, ".md")) // fresh from disk
	}
	if st.Feedback != "" {
		in.Feedback = store.ReadFile(filepath.Join(e.st.HistoryDir(ref), st.Feedback))
	}
	since, _ := time.Parse(time.RFC3339Nano, st.CommentsCursor)
	cursor := ""
	if cs, err := rc.src.Comments(ctx, st.ID, since); err != nil {
		e.log.Error("comments", "task", ref, "err", err)
	} else {
		for _, c := range cs {
			in.Comments = append(in.Comments, prompt.Comment{Author: c.Author, At: c.At, Body: c.Body})
			cursor = c.At.Format(time.RFC3339Nano)
		}
	}
	if ents, err := os.ReadDir(e.st.AttachmentsDir(ref)); err == nil {
		for _, a := range ents {
			p, _ := filepath.Abs(filepath.Join(e.st.AttachmentsDir(ref), a.Name()))
			in.Attachments = append(in.Attachments, p)
		}
	}
	in.ArtifactPath, _ = filepath.Abs(in.ArtifactPath)
	return in, cursor
}

func (e *Engine) stepDir(rc *runCtx) string {
	if rc.wt != nil {
		return rc.wt.Path
	}
	d, _ := filepath.Abs(e.st.WorkDir(rc.ref))
	os.MkdirAll(d, 0o755)
	return d
}

// runStep runs the step once: a builtin, or the agent chain.
func (e *Engine) runStep(ctx context.Context, rc *runCtx, in prompt.Input, text string) stepResult {
	switch rc.step.Builtin {
	case "run":
		return e.runCommand(ctx, rc)
	case "rebase":
		conflicts, err := gitx.Rebase(ctx, rc.wt.Path, e.d.Cfg.Repo.BaseBranch)
		if err == nil {
			e.writeArtifact(rc, fmt.Sprintf("# Rebase\n\nBranch `%s` rebased onto `%s` without conflicts.\n", rc.st.Branch, e.d.Cfg.Repo.BaseBranch))
			return stepResult{}
		}
		if len(conflicts) == 0 {
			return stepResult{err: err}
		}
		if len(rc.step.Agent) == 0 {
			return stepResult{err: fmt.Errorf("rebase conflicts in %s and the step has no agent", strings.Join(conflicts, ", "))}
		}
		in.Extra = fmt.Sprintf("## Rebase conflict\n\nThe binary tried `git rebase %s` in this worktree and it conflicts in: %s.\nThe rebase was aborted. Run the rebase yourself and resolve the conflicts. Do not push.",
			e.d.Cfg.Repo.BaseBranch, strings.Join(conflicts, ", "))
		text = prompt.Build(in)
		os.WriteFile(e.st.HistoryFile(rc.ref, rc.step.ID, rc.turn, ".p.md"), []byte(text), 0o644)
		fallthrough
	default:
		return e.runAgents(ctx, rc, text)
	}
}

func (e *Engine) writeArtifact(rc *runCtx, text string) {
	os.WriteFile(rc.artifactFile(e), []byte(text), 0o644)
}

func (e *Engine) runAgents(ctx context.Context, rc *runCtx, text string) stepResult {
	ref, step := rc.ref, rc.step
	run := &mcp.Run{Ref: ref, Step: step.ID, Flow: rc.f,
		Info: func() map[string]any {
			var steps []map[string]any
			for i, s := range rc.f.Steps {
				steps = append(steps, map[string]any{"id": s.ID, "name": s.Name, "position": i + 1})
			}
			return map[string]any{"id": ref, "title": rc.t.Title, "description": rc.t.Body, "flow": rc.f.Name,
				"step": step.ID, "turn": rc.turn, "branch": rc.st.Branch, "steps": steps}
		},
		Post: func(ctx context.Context, t string) error { return rc.src.PostComment(ctx, rc.st.ID, t) },
		OnTool: func(name, detail string) {
			kv := []string{name}
			if detail != "" {
				kv = append(kv, detail)
			}
			e.st.Log(ref, step.ID, rc.turn, "tool", kv...)
		},
	}
	token := e.mcp.Register(run)
	defer e.mcp.Unregister(token)
	cfgDir, _ := filepath.Abs(filepath.Join(e.st.TaskDir(ref), "mcp", fmt.Sprintf("%s.%d", step.ID, rc.turn)))
	defer os.RemoveAll(filepath.Dir(cfgDir))

	limited := false
	for _, a := range step.Agent {
		def, err := config.ParseDef(a)
		if err != nil {
			return stepResult{err: err}
		}
		if until, blocked := e.hs.BlockedUntil(def.Harness, e.d.Now()); blocked {
			e.log.Info("harness in usage-limit window", "harness", def.Harness, "until", until)
			limited = true
			continue
		}
		if !e.tryHold(rc, def.Harness) {
			limited = true
			continue
		}
		req := harness.Request{Def: def, Cfg: e.d.Cfg.Harness[def.Harness], Dir: e.stepDir(rc), Prompt: text,
			PromptFile: e.absHistory(rc, ".p.md"), ResponseFile: e.absHistory(rc, ".r.md"), ConfigDir: cfgDir,
			Timeout: step.TimeoutOr(DefaultTimeout), Env: e.env(), MCP: &harness.MCP{URL: e.mcp.URL(), Token: token}}
		r := e.d.Runner.Run(ctx, req)
		switch r.Outcome {
		case harness.OK:
			res := stepResult{agent: a, intent: run.Intent()}
			if res.intent == nil && !hasArtifact(rc.artifactFile(e)) {
				res.err = fmt.Errorf("agent finished without writing the artifact %s", filepath.Base(rc.artifactFile(e)))
			}
			return res
		case harness.RateLimited:
			until := r.ResetAt
			if until.IsZero() {
				until = e.d.Now().Add(DefaultRateSleep)
			}
			e.hs.Block(def.Harness, until)
			e.log.Warn("usage limit", "harness", def.Harness, "until", until)
			e.st.Log(ref, step.ID, rc.turn, "error", "usage-limit="+def.Harness, "until="+until.Format(time.RFC3339))
			e.drop(rc, def.Harness)
			limited = true
		case harness.Unavailable:
			e.log.Warn("harness unavailable", "harness", def.Harness, "err", r.Err)
			e.st.Log(ref, step.ID, rc.turn, "error", "unavailable="+def.Harness)
			e.drop(rc, def.Harness)
		case harness.Cancelled:
			return stepResult{queued: true}
		default:
			return stepResult{err: fmt.Errorf("%s: %s %s", a, r.Outcome, r.Err), exit: r.ExitCode, agent: a}
		}
	}
	if limited {
		return stepResult{queued: true}
	}
	return stepResult{err: fmt.Errorf("no harness of %v is available", step.Agent)}
}

func (e *Engine) absHistory(rc *runCtx, suffix string) string {
	p, _ := filepath.Abs(e.st.HistoryFile(rc.ref, rc.step.ID, rc.turn, suffix))
	return p
}
