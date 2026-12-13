package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/mcp"
)

// With FAKE_HARNESS set, the test binary plays a claude harness: it reads the
// per-run --mcp-config and, for "call", posts the probe word through it.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_HARNESS"); mode != "" {
		os.Exit(fakeHarness(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeHarness(mode string, args []string) int {
	switch mode {
	case "fail":
		fmt.Println("Error: not logged in")
		return 1
	case "silent":
		fmt.Println("done")
		return 0
	}
	for i, a := range args {
		if a != "--mcp-config" || i+1 >= len(args) {
			continue
		}
		b, err := os.ReadFile(args[i+1])
		if err != nil {
			fmt.Println(err)
			return 1
		}
		var cfg struct {
			MCPServers map[string]struct {
				URL     string            `json:"url"`
				Headers map[string]string `json:"headers"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			fmt.Println(err)
			return 1
		}
		s := cfg.MCPServers["runepost"]
		text := probeWord
		if mode == "wrong" {
			text = "something else"
		}
		_, _, err = mcp.CallTool(context.Background(), s.URL, strings.TrimPrefix(s.Headers["Authorization"], "Bearer "),
			"post_comment", map[string]any{"text": text})
		if err != nil {
			fmt.Println(err)
			return 1
		}
	}
	fmt.Println("done")
	return 0
}

func TestProbe(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Harness: map[string]config.Harness{"claude": {Command: self}}}
	cfg.MCP.Bind = "127.0.0.1"
	for _, tc := range []struct {
		mode, want string
	}{
		{"call", ""},
		{"silent", "never called post_comment"},
		{"wrong", "did not post"},
		{"fail", "harness did not finish"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("FAKE_HARNESS", tc.mode)
			dir := t.TempDir()
			err := probe(cfg, dir+"/run", dir, "claude/implement", 30*time.Second)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}
