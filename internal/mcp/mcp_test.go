package mcp

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/runepost/agent/internal/flow"
)

func newRun(t *testing.T, step string) (*Server, *Run, string) {
	t.Helper()
	f, err := flow.Parse([]byte("name: f\nsteps:\n  - {id: spec}\n  - {id: plan, can-goto: [ship]}\n  - {id: code}\n  - {id: ship}\n"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Listen("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	var posted []string
	r := &Run{Ref: "CU-1", Step: step, Flow: f,
		Info: func() map[string]any { return map[string]any{"title": "T"} },
		Post: func(_ context.Context, s string) error { posted = append(posted, s); return nil }}
	return srv, r, srv.Register(r)
}

func call(t *testing.T, srv *Server, tok, tool string, args map[string]any) (string, bool) {
	t.Helper()
	text, isErr, err := CallTool(context.Background(), srv.URL(), tok, tool, args)
	if err != nil {
		t.Fatal(err)
	}
	return text, isErr
}

func TestRejectGoesToThePreviousStep(t *testing.T) {
	srv, r, tok := newRun(t, "plan")
	if _, isErr := call(t, srv, tok, "reject", map[string]any{"feedback": "no"}); isErr {
		t.Fatal("reject failed")
	}
	if i := r.Intent(); i == nil || i.Kind != "reject" || i.Target != "spec" || i.Feedback != "no" {
		t.Fatalf("intent = %+v", i)
	}
}

func TestRejectOnTheFirstStepErrors(t *testing.T) {
	srv, r, tok := newRun(t, "spec")
	if _, isErr := call(t, srv, tok, "reject", map[string]any{"feedback": "x"}); !isErr || r.Intent() != nil {
		t.Fatal("must error and record nothing")
	}
}

func TestGotoRulesAndMutualExclusion(t *testing.T) {
	srv, r, tok := newRun(t, "plan")
	if _, isErr := call(t, srv, tok, "goto_step", map[string]any{"id": "code"}); isErr {
		t.Fatal("next step is allowed")
	}
	if _, isErr := call(t, srv, tok, "request_user", map[string]any{"message": "hi"}); !isErr {
		t.Fatal("a second intent must error")
	}
	if r.Intent().Kind != "goto" {
		t.Fatalf("first intent must stand: %+v", r.Intent())
	}
	srv2, r2, tok2 := newRun(t, "spec")
	if _, isErr := call(t, srv2, tok2, "goto_step", map[string]any{"id": "ship"}); !isErr || r2.Intent() != nil {
		t.Fatal("forward jump without can-goto must error")
	}
}

func TestCommentGetTaskAndAuth(t *testing.T) {
	srv, _, tok := newRun(t, "spec")
	if text, isErr := call(t, srv, tok, "post_comment", map[string]any{"text": "hello"}); isErr || !strings.Contains(text, "posted") {
		t.Fatal(text)
	}
	if text, isErr := call(t, srv, tok, "get_task", nil); isErr || !strings.Contains(text, `"title": "T"`) {
		t.Fatal(text)
	}
	if _, isErr := call(t, srv, tok, "set_status", map[string]any{"status": "Done"}); !isErr {
		t.Fatal("there is no generic set_status")
	}
	if _, _, err := CallTool(context.Background(), srv.URL(), "wrong", "get_task", nil); err == nil {
		t.Fatal("bad token must be rejected")
	}
	srv.Unregister(tok)
	if _, _, err := CallTool(context.Background(), srv.URL(), tok, "get_task", nil); err == nil {
		t.Fatal("a finished run's token must stop working")
	}
	resp, _ := http.Get(srv.URL())
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", resp.StatusCode)
	}
}
