package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/harness"
	"github.com/runepost/agent/internal/mcp"
	"github.com/runepost/agent/internal/store"
)

const probeWord = "runepost-probe-ok"

// cmdProbe starts a harness definition exactly the way a step does, with
// runepost's MCP server attached, and asks the agent to call post_comment.
// It passes only when the call reaches the server: that proves the harness
// was given the server, connected to it and may use its tools. Nothing is
// posted to the task source.
func cmdProbe(wd, defStr string, timeout time.Duration) error {
	st, cfg, _, err := loadAll(wd)
	if err != nil {
		return err
	}
	return probe(cfg, st.RunDir(), wd, defStr, timeout)
}

func probe(cfg *config.Config, runDir, wd, defStr string, timeout time.Duration) error {
	def, err := config.ParseDef(defStr)
	if err != nil {
		return err
	}
	srv, err := mcp.Listen(cfg.MCP.Bind)
	if err != nil {
		return fmt.Errorf("mcp server: %w", err)
	}
	defer srv.Close()

	var mu sync.Mutex
	var posted []string
	var tools []string
	run := &mcp.Run{Ref: "PROBE", Step: "probe",
		Info: func() map[string]any { return map[string]any{"id": "PROBE", "title": "runepost MCP probe"} },
		Post: func(_ context.Context, text string) error {
			mu.Lock()
			posted = append(posted, text)
			mu.Unlock()
			return nil
		},
		OnTool: func(name, _ string) {
			mu.Lock()
			tools = append(tools, name)
			mu.Unlock()
		},
	}
	token := srv.Register(run)
	defer srv.Unregister(token)

	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(runDir, "probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	prompt := "This is a connectivity check from runepost. Call the `post_comment` tool of the MCP server named " +
		"`runepost` exactly once, with the text `" + probeWord + "`. Do not read or change any files. " +
		"After the call, reply with the single word: done."
	req := harness.Request{Def: def, Cfg: cfg.Harness[def.Harness], Dir: wd, Prompt: prompt,
		ResponseFile: filepath.Join(dir, "response.txt"), ConfigDir: filepath.Join(dir, "mcp"),
		Timeout: timeout, Env: harness.ScrubEnv(os.Environ(), cfg.TokenEnv()),
		MCP: &harness.MCP{URL: srv.URL(), Token: token}}
	res := harness.Exec{}.Run(context.Background(), req)

	mu.Lock()
	defer mu.Unlock()
	for _, p := range posted {
		if strings.Contains(p, probeWord) {
			fmt.Printf("ok: %s called runepost's MCP server (post_comment)\n", defStr)
			return nil
		}
	}
	out := strings.TrimSpace(store.ReadFile(req.ResponseFile))
	if len(out) > 1500 {
		out = "..." + out[len(out)-1500:]
	}
	why := "the agent ran but never called post_comment"
	switch {
	case res.Outcome != harness.OK:
		why = fmt.Sprintf("the harness did not finish: %s %s", res.Outcome, res.Err)
	case len(tools) > 0:
		why = "the agent reached the server (" + strings.Join(tools, ",") + ") but did not post " + probeWord
	}
	return fmt.Errorf("%s: %s\n--- harness output ---\n%s", defStr, why, out)
}
