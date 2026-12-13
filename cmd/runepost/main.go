// Command runepost pulls ready tasks from a task source, runs coding-agent
// harnesses against them in git worktrees and walks each task through a
// user-defined flow. See SPEC.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/engine"
	"github.com/runepost/agent/internal/flow"
	"github.com/runepost/agent/internal/gitx"
	"github.com/runepost/agent/internal/harness"
	"github.com/runepost/agent/internal/lock"
	"github.com/runepost/agent/internal/mcp"
	"github.com/runepost/agent/internal/source"
	"github.com/runepost/agent/internal/source/clickup"
	"github.com/runepost/agent/internal/source/github"
	"github.com/runepost/agent/internal/state"
	"github.com/runepost/agent/internal/store"
)

const usage = `usage: runepost [--workdir <path>] <command>

commands:
  init                       create .runepost/ with a sample config and flows
  validate [--fix]           check config, flows, source, MCP wiring and the git exclude
  run [--watch]              one pass, or loop every poll-interval
  status                     tasks, steps, worktrees, locks, harness usage state
  unlock <task-or-worktree>  clear a stale lock by hand
  probe [--timeout 3m] <harness/agent/model>
                             run that agent the way a step does and check it can
                             call runepost's MCP server (posts nothing)
  version                    print the build version
`

// version is set at release time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	gfs := flag.NewFlagSet("runepost", flag.ContinueOnError)
	gfs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	workdir := gfs.String("workdir", ".", "root of the git repo")
	if err := gfs.Parse(args); err != nil {
		return 2
	}
	rest := gfs.Args()
	if len(rest) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	wd, err := filepath.Abs(*workdir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cmd, cargs := rest[0], rest[1:]
	switch cmd {
	case "init":
		err = cmdInit(wd)
	case "validate":
		fs := flag.NewFlagSet("validate", flag.ContinueOnError)
		fix := fs.Bool("fix", false, "repair the git exclude")
		if err = fs.Parse(cargs); err == nil {
			err = cmdValidate(wd, *fix)
		} else {
			return 2
		}
	case "run":
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		watch := fs.Bool("watch", false, "keep polling every poll-interval")
		if err = fs.Parse(cargs); err == nil {
			err = cmdRun(wd, *watch)
		} else {
			return 2
		}
	case "status":
		err = cmdStatus(wd)
	case "unlock":
		if len(cargs) != 1 {
			fmt.Fprintln(os.Stderr, "usage: runepost unlock <task-or-worktree>")
			return 2
		}
		err = cmdUnlock(wd, cargs[0])
	case "probe":
		fs := flag.NewFlagSet("probe", flag.ContinueOnError)
		timeout := fs.Duration("timeout", 3*time.Minute, "give up after this long")
		if err = fs.Parse(cargs); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: runepost probe [--timeout 3m] <harness/agent/model>")
			return 2
		}
		err = cmdProbe(wd, fs.Arg(0), *timeout)
	case "version", "--version":
		fmt.Println("runepost", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "runepost:", err)
		return 1
	}
	return 0
}

// migrate moves the runtime folders of an older layout into .runepost/run/.
func migrate(st *store.Store) error {
	moved, err := st.Migrate()
	if err != nil {
		return fmt.Errorf("move runtime files into %s: %w", st.RunDir(), err)
	}
	if len(moved) > 0 {
		fmt.Fprintf(os.Stderr, "runepost: moved %s into %s\n", strings.Join(moved, ", "), st.RunDir())
	}
	return nil
}

func loadAll(wd string) (*store.Store, *config.Config, []*flow.Flow, error) {
	st := store.New(wd)
	if _, err := os.Stat(st.Root); err != nil {
		return st, nil, nil, fmt.Errorf("%s not found: run `runepost init` first", st.Root)
	}
	if err := migrate(st); err != nil {
		return st, nil, nil, err
	}
	cfg, err := config.Load(wd, st.Root)
	if err != nil {
		return st, nil, nil, err
	}
	flows, err := flow.LoadDir(st.FlowsDir())
	return st, cfg, flows, err
}

func newLogger(cfg *config.Config, alsoStderr bool) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Log.File != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.Log.File), 0o755); err == nil {
			if f, err := os.OpenFile(cfg.Log.File, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				return slog.New(slog.NewTextHandler(f, opts))
			}
		}
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

func newSource(cfg *config.Config) (source.Source, error) {
	name := cfg.SourceName()
	tok := os.Getenv(cfg.TokenEnv())
	if tok == "" {
		return nil, fmt.Errorf("environment variable %s (sources.%s.token-env) is empty", cfg.TokenEnv(), name)
	}
	if gh := cfg.Sources.GitHub; gh != nil {
		return github.New(github.Options{Cfg: *gh, Token: tok}), nil
	}
	return clickup.New(clickup.Options{Cfg: *cfg.Sources.ClickUp, Token: tok}), nil
}

func cmdRun(wd string, watch bool) error {
	st, cfg, flows, err := loadAll(wd)
	if err != nil {
		return err
	}
	if errs := flow.Validate(flows, cfg.SourceName(), cfg.FieldMode()); len(errs) > 0 {
		return errs[0]
	}
	if cfg.MCP.Transport != "http" {
		return fmt.Errorf("mcp.transport %q is not implemented yet, use http", cfg.MCP.Transport)
	}
	if err := gitx.CheckExclude(context.Background(), wd); err != nil {
		return err
	}
	src, err := newSource(cfg)
	if err != nil {
		return err
	}
	log := newLogger(cfg, true)
	rl, _, err := lock.Acquire(st.LocksDir(), "run", cfg.LockTTL.D())
	if err != nil {
		return errors.New("another runepost runs in this workdir (run/locks/run.lock)")
	}
	defer rl.Release()
	eng, err := engine.New(engine.Deps{Workdir: wd, Cfg: cfg, Flows: flows, Sources: []source.Source{src},
		Runner: harness.Exec{}, Log: log, SecretEnv: []string{cfg.TokenEnv()}})
	if err != nil {
		return err
	}
	defer eng.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("startup", "workdir", wd, "watch", watch, "machine", cfg.MachineName)
	err = eng.Run(ctx, watch)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func cmdValidate(wd string, fix bool) error {
	ctx := context.Background()
	var problems []string
	bad := func(f string, a ...any) { problems = append(problems, fmt.Sprintf(f, a...)) }
	ok := func(f string, a ...any) { fmt.Printf("ok   "+f+"\n", a...) }

	if fix {
		if err := gitx.FixExclude(ctx, wd); err != nil {
			bad("fix exclude: %v", err)
		}
	}
	if err := gitx.CheckExclude(ctx, wd); err != nil {
		bad("git exclude: %v", err)
	} else {
		ok("git exclude")
	}
	st, cfg, flows, err := loadAll(wd)
	if err != nil {
		bad("%v", err)
		return finish(problems)
	}
	ok("config (%s)", filepath.Join(st.Root, "config.yaml"))
	srcName := cfg.SourceName()
	fieldMode := cfg.FieldMode()
	for _, e := range flow.Validate(flows, srcName, fieldMode) {
		bad("%v", e)
	}
	ok("%d flow(s)", len(flows))
	if len(flows) > 1 && cfg.Orchestrator.Flow == "" {
		bad("orchestrator.flow is needed when there are several flows (tags flow:<name> decide only where present)")
	}
	usesGit := false
	for _, f := range flows {
		if f.UsesWorktree() {
			usesGit = true
		}
	}
	if usesGit && !gitx.IsRepo(wd) {
		bad("%s is not a git repo but a flow uses worktrees", wd)
	}
	if cfg.MCP.Transport != "http" {
		bad("mcp.transport %q is not implemented yet, use http", cfg.MCP.Transport)
	} else if srv, err := mcp.Listen(cfg.MCP.Bind); err != nil {
		bad("mcp server cannot listen on %s: %v", cfg.MCP.Bind, err)
	} else {
		ok("mcp server can listen on %s", cfg.MCP.Bind)
		srv.Close()
	}
	used := map[string]bool{}
	addDef := func(s string) {
		if d, err := config.ParseDef(s); err == nil {
			used[d.Harness] = true
		}
	}
	if cfg.Orchestrator.Flow != "" {
		addDef(cfg.Orchestrator.Flow)
	}
	for _, f := range flows {
		for _, s := range f.Steps {
			for _, a := range s.Agent {
				addDef(a)
			}
		}
	}
	for h := range used {
		bin := h
		if c := cfg.Harness[h].Command; c != "" {
			bin = c
		}
		if _, err := exec.LookPath(bin); err != nil {
			bad("harness binary %q not found on PATH", bin)
		}
	}
	if src, err := newSource(cfg); err != nil {
		bad("%v", err)
	} else {
		var statuses, labels []string
		for _, f := range flows {
			if d := f.Done[srcName]; d != "" {
				statuses = append(statuses, d)
			}
			for i, s := range f.Steps {
				labels = append(labels, f.Label(i, srcName, fieldMode))
				if !fieldMode && s.Status[srcName] != "" {
					statuses = append(statuses, s.Status[srcName])
				}
			}
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		for _, e := range src.Check(cctx, statuses, labels) {
			bad("%v", e)
		}
		cancel()
		ok("source checked")
	}
	return finish(problems)
}

func finish(problems []string) error {
	if len(problems) == 0 {
		fmt.Println("valid")
		return nil
	}
	for _, p := range problems {
		fmt.Println("FAIL", p)
	}
	return fmt.Errorf("%d problem(s)", len(problems))
}

func cmdStatus(wd string) error {
	st := store.New(wd)
	if _, err := os.Stat(st.Root); err != nil {
		return fmt.Errorf("%s not found: run `runepost init` first", st.Root)
	}
	if err := migrate(st); err != nil {
		return err
	}
	tasks, err := engine.Tasks(st)
	if err != nil {
		return err
	}
	fmt.Println("TASKS")
	if len(tasks) == 0 {
		fmt.Println("  none")
	}
	for _, t := range tasks {
		wt := t.Worktree
		if wt == "" {
			wt = "-"
		}
		fmt.Printf("  %-14s %-13s flow=%-10s step=%-10s turn=%d worktree=%s  %s\n", t.Ref, t.State, t.Flow, t.Step, t.Turn, wt, t.Title)
	}
	fmt.Println("LOCKS")
	ttl := 15 * time.Minute
	if cfg, err := config.Load(wd, st.Root); err == nil {
		ttl = cfg.LockTTL.D()
	}
	locks, _ := filepath.Glob(filepath.Join(st.LocksDir(), "*.lock"))
	if len(locks) == 0 {
		fmt.Println("  none")
	}
	for _, p := range locks {
		name := strings.TrimSuffix(filepath.Base(p), ".lock")
		info, err := lock.Read(p)
		if err != nil {
			fmt.Printf("  %-22s unreadable\n", name)
			continue
		}
		stale := ""
		if lock.Stale(info, ttl, time.Now()) {
			stale = " STALE"
		}
		fmt.Printf("  %-22s pid=%d host=%s heartbeat=%s%s\n", name, info.PID, info.Host, info.Heartbeat.Format("15:04:05"), stale)
	}
	fmt.Println("HARNESS USAGE")
	snap := state.Open(filepath.Join(st.StateDir(), "harness.json")).Snapshot()
	var names []string
	for n := range snap {
		names = append(names, n)
	}
	sort.Strings(names)
	any := false
	for _, n := range names {
		if until := snap[n].BlockedUntil; until.After(time.Now()) {
			fmt.Printf("  %-10s blocked until %s\n", n, until.Format(time.RFC3339))
			any = true
		}
	}
	if !any {
		fmt.Println("  no harness is in a usage-limit window")
	}
	return nil
}

func cmdUnlock(wd, name string) error {
	st := store.New(wd)
	if err := migrate(st); err != nil {
		return err
	}
	for _, n := range []string{name, "task-" + name, "worktree-" + name} {
		if err := lock.Clear(st.LocksDir(), n); err == nil {
			fmt.Println("cleared", n)
			return nil
		}
	}
	return fmt.Errorf("no lock for %q (try a task id like CU-86abc or a worktree name)", name)
}
