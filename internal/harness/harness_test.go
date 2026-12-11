package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runepost/agent/internal/config"
)

func TestCommandPerHarnessWithPerRunMCP(t *testing.T) {
	dir := t.TempDir()
	mcp := &MCP{URL: "http://127.0.0.1:1/mcp", Token: "tok"}
	bin, args, env, err := Command(Request{Def: config.Def{Harness: "claude", Agent: "spec", Model: "opus"}, Prompt: "do it", ConfigDir: dir, MCP: mcp,
		Cfg: config.Harness{Args: []string{"--permission-mode", "acceptEdits"}}})
	if err != nil || bin != "claude" || len(env) != 0 {
		t.Fatal(bin, env, err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"-p do it", "--mcp-config " + filepath.Join(dir, "mcp.json"), "--model opus", "--agent spec", "--permission-mode acceptEdits"} {
		if !strings.Contains(joined, want) {
			t.Errorf("claude args lack %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "dangerously-skip-permissions") {
		t.Error("no skip-permissions flag by default")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "mcp.json"))
	if !strings.Contains(string(b), "Bearer tok") {
		t.Errorf("mcp.json = %s", b)
	}
	if st, _ := os.Stat(filepath.Join(dir, "mcp.json")); st.Mode().Perm() != 0o600 {
		t.Errorf("mcp.json holds a token, mode = %v", st.Mode())
	}

	_, args, env, _ = Command(Request{Def: config.Def{Harness: "opencode", Model: "qwen"}, Prompt: "p", MCP: mcp, ConfigDir: dir})
	if args[0] != "run" || args[len(args)-1] != "p" || len(env) != 1 || !strings.HasPrefix(env[0], "OPENCODE_CONFIG_CONTENT=") {
		t.Errorf("opencode: %v %v", args, env)
	}
	_, args, _, _ = Command(Request{Def: config.Def{Harness: "copilot"}, Prompt: "p", MCP: mcp, ConfigDir: dir})
	if !strings.Contains(strings.Join(args, " "), "--additional-mcp-config @"+filepath.Join(dir, "mcp.json")) {
		t.Errorf("copilot: %v", args)
	}
	// no MCP: no config
	_, args, _, _ = Command(Request{Def: config.Def{Harness: "claude"}, Prompt: "p"})
	if strings.Contains(strings.Join(args, " "), "mcp") {
		t.Errorf("no mcp expected: %v", args)
	}
}

func TestLargePromptTravelsAsFile(t *testing.T) {
	_, args, _, _ := Command(Request{Def: config.Def{Harness: "claude"}, Prompt: strings.Repeat("x", MaxArgvPrompt+1), PromptFile: "/p.md"})
	if !strings.Contains(args[1], "/p.md") {
		t.Fatal(args[1])
	}
}

func TestScrubEnv(t *testing.T) {
	got := ScrubEnv([]string{"A=1", "CLICKUP_TOKEN=secret", "CLICKUP_TOKEN_X=keep", "B=2"}, "CLICKUP_TOKEN")
	if strings.Join(got, ",") != "A=1,CLICKUP_TOKEN_X=keep,B=2" {
		t.Fatal(got)
	}
}

func TestRunMissingBinaryIsUnavailableAndOutputIsCaptured(t *testing.T) {
	dir := t.TempDir()
	r := Exec{}.Run(t.Context(), Request{Def: config.Def{Harness: "claude"}, Cfg: config.Harness{Command: "/nonexistent/claude"}, ResponseFile: filepath.Join(dir, "r.md")})
	if r.Outcome != Unavailable {
		t.Fatalf("%+v", r)
	}
	script := filepath.Join(dir, "fake.sh")
	os.WriteFile(script, []byte("#!/bin/sh\necho hello $1\n"), 0o755)
	r = Exec{}.Run(t.Context(), Request{Def: config.Def{Harness: "claude"}, Cfg: config.Harness{Command: script}, Prompt: "p", Dir: dir,
		ResponseFile: filepath.Join(dir, "r.md"), Timeout: 5 * time.Second})
	if r.Outcome != OK {
		t.Fatalf("%+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "r.md")); !strings.Contains(string(b), "hello -p") {
		t.Fatalf("response = %q", b)
	}
}

func TestDetectRateLimit(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	if ok, _ := DetectRateLimit("claude", "Claude AI usage limit reached|1796900000", 1, now); !ok {
		t.Fatal("claude limit not detected")
	}
	if ok, _ := DetectRateLimit("claude", "usage limit reached", 0, now); ok {
		t.Fatal("exit 0 is never a limit")
	}
	ok, at := DetectRateLimit("opencode", "429 too many requests, retry-after: 30", 1, now)
	if !ok || !at.Equal(now.Add(30*time.Second)) {
		t.Fatal(ok, at)
	}
	if ok, _ := DetectRateLimit("copilot", "syntax error", 1, now); ok {
		t.Fatal("false positive")
	}
}
