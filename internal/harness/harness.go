// Package harness starts a coding-agent harness (claude, opencode, copilot)
// with a per-run MCP config and reduces what happened to one outcome.
package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/runepost/agent/internal/config"
)

type Outcome string

const (
	OK          Outcome = "ok"
	Failed      Outcome = "failed"
	RateLimited Outcome = "rate_limited"
	TimedOut    Outcome = "timed_out"
	Cancelled   Outcome = "cancelled"
	Unavailable Outcome = "unavailable" // binary missing
)

// MCP tells the harness where runepost's MCP server is for this run.
type MCP struct {
	URL   string
	Token string
}

type Request struct {
	Def          config.Def
	Cfg          config.Harness // command and extra args
	Dir          string         // working directory
	Prompt       string
	PromptFile   string // when the prompt is large, the harness is told to read this
	ResponseFile string // raw output (stdout+stderr)
	ConfigDir    string // where per-run config files are written
	Timeout      time.Duration
	Env          []string // base environment (scrubbed by the caller)
	MCP          *MCP     // nil: no MCP server for this run
}

type Result struct {
	Outcome  Outcome
	ResetAt  time.Time
	ExitCode int
	Err      string
}

type Runner interface {
	Run(ctx context.Context, req Request) Result
}

// MaxArgvPrompt is the prompt size above which the prompt travels as a file.
const MaxArgvPrompt = 64 << 10

// Exec runs the real harness binaries.
type Exec struct{ Now func() time.Time }

func (e Exec) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

const serverName = "runepost"

// Command builds the binary, arguments and extra environment of a run, and
// writes the per-run MCP config file where the harness takes one.
//
// ASSUMPTION: how each harness takes a per-run MCP config (flag or env) was
// written from its documentation and must be verified per harness version.
func Command(req Request) (bin string, args []string, env []string, err error) {
	prompt := req.Prompt
	if req.PromptFile != "" && len(prompt) > MaxArgvPrompt {
		prompt = "Read the file " + req.PromptFile + " and carry out the instructions in it exactly."
	}
	bin = req.Cfg.Command
	d := req.Def
	var mcpFile string
	if req.MCP != nil && d.Harness != "opencode" {
		mcpFile = filepath.Join(req.ConfigDir, "mcp.json")
		cfg := map[string]any{"mcpServers": map[string]any{serverName: map[string]any{
			"type": "http", "url": req.MCP.URL,
			"headers": map[string]string{"Authorization": "Bearer " + req.MCP.Token},
		}}}
		if d.Harness == "copilot" {
			cfg["mcpServers"].(map[string]any)[serverName].(map[string]any)["tools"] = []string{"*"}
		}
		if err := writeJSON(mcpFile, cfg); err != nil {
			return "", nil, nil, err
		}
	}
	switch d.Harness {
	case "claude":
		if bin == "" {
			bin = "claude"
		}
		args = []string{"-p", prompt}
		if mcpFile != "" {
			args = append(args, "--mcp-config", mcpFile)
		}
		if d.Model != "" {
			args = append(args, "--model", d.Model)
		}
		if d.Agent != "" {
			args = append(args, "--agent", d.Agent)
		}
	case "opencode":
		if bin == "" {
			bin = "opencode"
		}
		args = []string{"run"}
		if d.Model != "" {
			args = append(args, "--model", d.Model)
		}
		if d.Agent != "" {
			args = append(args, "--agent", d.Agent)
		}
		args = append(args, prompt)
		if req.MCP != nil {
			b, _ := json.Marshal(map[string]any{"mcp": map[string]any{serverName: map[string]any{
				"type": "remote", "url": req.MCP.URL, "enabled": true,
				"headers": map[string]string{"Authorization": "Bearer " + req.MCP.Token},
			}}})
			env = append(env, "OPENCODE_CONFIG_CONTENT="+string(b))
		}
	case "copilot":
		if bin == "" {
			bin = "copilot"
		}
		args = []string{"-p", prompt}
		if mcpFile != "" {
			args = append(args, "--additional-mcp-config", "@"+mcpFile)
		}
		if d.Model != "" {
			args = append(args, "--model", d.Model)
		}
		if d.Agent != "" {
			args = append(args, "--agent", d.Agent)
		}
	default:
		return "", nil, nil, fmt.Errorf("unknown harness %q", d.Harness)
	}
	return bin, append(args, req.Cfg.Args...), env, nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return os.WriteFile(path, b, 0o600) // holds the per-run token
}

func (e Exec) Run(ctx context.Context, req Request) Result {
	bin, args, extra, err := Command(req)
	if err != nil {
		return Result{Outcome: Failed, Err: err.Error()}
	}
	if _, err := exec.LookPath(bin); err != nil {
		return Result{Outcome: Unavailable, Err: err.Error()}
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	if err := os.MkdirAll(filepath.Dir(req.ResponseFile), 0o755); err != nil {
		return Result{Outcome: Failed, Err: err.Error()}
	}
	rf, err := os.Create(req.ResponseFile)
	if err != nil {
		return Result{Outcome: Failed, Err: err.Error()}
	}
	defer rf.Close()
	var buf bytes.Buffer
	out := io.MultiWriter(rf, &tail{buf: &buf, max: 64 << 10})

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = req.Dir
	cmd.Env = append(append([]string{}, req.Env...), extra...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	runErr := cmd.Run()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return Result{Outcome: TimedOut, ExitCode: -1, Err: "timed out after " + req.Timeout.String()}
	case ctx.Err() != nil:
		return Result{Outcome: Cancelled, ExitCode: -1, Err: "cancelled"}
	case runErr == nil:
		return Result{Outcome: OK}
	}
	code := -1
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		code = ee.ExitCode()
	}
	if limited, reset := DetectRateLimit(req.Def.Harness, buf.String(), code, e.now()); limited {
		return Result{Outcome: RateLimited, ResetAt: reset, ExitCode: code, Err: "usage limit"}
	}
	return Result{Outcome: Failed, ExitCode: code, Err: runErr.Error()}
}

// tail keeps the last max bytes written, which is where limit messages are.
type tail struct {
	buf *bytes.Buffer
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf.Write(p)
	if over := t.buf.Len() - t.max; over > 0 {
		t.buf.Next(over)
	}
	return len(p), nil
}

// ScrubEnv removes the named variables (source tokens) from env, so harnesses
// never hold source credentials.
func ScrubEnv(env []string, names ...string) []string {
	var out []string
outer:
	for _, kv := range env {
		for _, n := range names {
			if n != "" && strings.HasPrefix(kv, n+"=") {
				continue outer
			}
		}
		out = append(out, kv)
	}
	return out
}
