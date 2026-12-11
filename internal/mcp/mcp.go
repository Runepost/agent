// Package mcp is runepost's one MCP server (JSON-RPC over HTTP POST). Agents
// use only these tools to touch the task source. Each harness run gets a
// per-run token bound to its task and step; every call is validated against
// the run's flow.
package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/runepost/agent/internal/flow"
)

// Intent is a routing request, applied by the binary after the harness exits.
type Intent struct {
	Kind     string // reject | goto | request_user
	Target   string // step id, for reject and goto
	Feedback string
	Message  string // request_user
}

// Run is the state of one harness run.
type Run struct {
	Ref    string
	Step   string
	Flow   *flow.Flow
	Info   func() map[string]any                        // payload of get_task
	Post   func(ctx context.Context, text string) error // post_comment
	OnTool func(name, detail string)                    // log hook

	mu     sync.Mutex
	intent *Intent
}

func (r *Run) Intent() *Intent {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.intent == nil {
		return nil
	}
	c := *r.intent
	return &c
}

func (r *Run) setIntent(i Intent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.intent != nil {
		return fmt.Errorf("a routing intent (%s) was already given in this run; reject, goto_step and request_user are mutually exclusive", r.intent.Kind)
	}
	r.intent = &i
	return nil
}

type Server struct {
	ln   net.Listener
	srv  *http.Server
	mu   sync.Mutex
	runs map[string]*Run
}

// Listen starts the server on bind:0 (a free port).
func Listen(bind string) (*Server, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, "0"))
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, runs: map[string]*Run{}}
	s.srv = &http.Server{Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: 10 * time.Second}
	go s.srv.Serve(ln)
	return s, nil
}

func (s *Server) URL() string { return "http://" + s.ln.Addr().String() + "/mcp" }

func (s *Server) Close() { s.srv.Close() }

// Register binds a new per-run token to r.
func (s *Server) Register(r *Run) string {
	b := make([]byte, 24)
	rand.Read(b)
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.runs[tok] = r
	s.mu.Unlock()
	return tok
}

func (s *Server) Unregister(tok string) {
	s.mu.Lock()
	delete(s.runs, tok)
	s.mu.Unlock()
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *Server) handle(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	run := s.runs[tok]
	s.mu.Unlock()
	if run == nil || tok == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var rq rpcReq
	if err := json.Unmarshal(body, &rq); err != nil {
		write(w, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32700, "parse error"}})
		return
	}
	if len(rq.ID) == 0 { // notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp := rpcResp{JSONRPC: "2.0", ID: rq.ID}
	switch rq.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(rq.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-03-26"
		}
		resp.Result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "runepost", "version": "1"},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": toolDefs()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rq.Params, &p); err != nil {
			resp.Error = &rpcErr{-32602, "invalid params"}
			break
		}
		text, cerr := run.call(req.Context(), p.Name, p.Arguments)
		if cerr != nil {
			text = cerr.Error()
		}
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": cerr != nil,
		}
	default:
		resp.Error = &rpcErr{-32601, "method not found: " + rq.Method}
	}
	write(w, resp)
}

func write(w http.ResponseWriter, r rpcResp) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(r)
}

func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func toolDefs() []map[string]any {
	return []map[string]any{
		{"name": "get_task", "description": "Fallback only: title, description, current step and turn, the flow's steps and branch. The prompt already contains this.",
			"inputSchema": obj(map[string]any{})},
		{"name": "post_comment", "description": "Post a comment on the task in the task source, marked as written by runepost. Immediate.",
			"inputSchema": obj(map[string]any{"text": str("comment text")}, "text")},
		{"name": "reject", "description": "Routing intent: send the task back one step (the previous step of the flow), with feedback for that step. Errors on the first step. Applied when this run ends.",
			"inputSchema": obj(map[string]any{"feedback": str("what is wrong and what the previous step must change")}, "feedback")},
		{"name": "goto_step", "description": "Routing intent: send the task to another step: any earlier step, the next step, or a step this step lists in can-goto. Applied when this run ends.",
			"inputSchema": obj(map[string]any{"id": str("target step id"), "feedback": str("handed to the target step; expected for backward jumps")}, "id")},
		{"name": "request_user", "description": "Routing intent: ask for the user. Puts the turn marker on the task and posts the message. The step stays the same. Applied when this run ends.",
			"inputSchema": obj(map[string]any{"message": str("what you need from the user; optional, the comment then points to the artifact")})},
	}
}

func (r *Run) call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	var a struct {
		Text     string `json:"text"`
		Feedback string `json:"feedback"`
		ID       string `json:"id"`
		Message  string `json:"message"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %v", err)
		}
	}
	log := func(detail string) {
		if r.OnTool != nil {
			r.OnTool(name, detail)
		}
	}
	switch name {
	case "get_task":
		log("")
		b, _ := json.MarshalIndent(r.Info(), "", "  ")
		return string(b), nil
	case "post_comment":
		if strings.TrimSpace(a.Text) == "" {
			return "", fmt.Errorf("text is empty")
		}
		if err := r.Post(ctx, a.Text); err != nil {
			return "", fmt.Errorf("posting failed: %v", err)
		}
		log("comment-posted")
		return "comment posted", nil
	case "reject":
		i := r.Flow.Index(r.Step)
		if i <= 0 {
			return "", fmt.Errorf("step %q is the first step of the flow, there is nothing to reject to", r.Step)
		}
		if strings.TrimSpace(a.Feedback) == "" {
			return "", fmt.Errorf("feedback is required")
		}
		target := r.Flow.Steps[i-1].ID
		if err := r.setIntent(Intent{Kind: "reject", Target: target, Feedback: a.Feedback}); err != nil {
			return "", err
		}
		log("to=" + target)
		return "rejected: the task goes back to step " + target + " when this run ends", nil
	case "goto_step":
		if !r.Flow.Allowed(r.Step, a.ID) {
			return "", fmt.Errorf("step %q cannot go to %q: allowed are any earlier step, the next step, and the can-goto targets of this step", r.Step, a.ID)
		}
		if err := r.setIntent(Intent{Kind: "goto", Target: a.ID, Feedback: a.Feedback}); err != nil {
			return "", err
		}
		log("to=" + a.ID)
		return "the task goes to step " + a.ID + " when this run ends", nil
	case "request_user":
		if err := r.setIntent(Intent{Kind: "request_user", Message: a.Message}); err != nil {
			return "", err
		}
		log("")
		return "the user will be asked when this run ends", nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// CallTool is a minimal client, used by tests and `runepost validate`.
func CallTool(ctx context.Context, url, token, name string, args map[string]any) (text string, isErr bool, err error) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	rq, _ := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
	rq.Header.Set("Authorization", "Bearer "+token)
	rq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", false, fmt.Errorf("mcp: %s", resp.Status)
	}
	var r struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *rpcErr `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", false, err
	}
	if r.Error != nil {
		return "", false, fmt.Errorf("mcp: %s", r.Error.Message)
	}
	if len(r.Result.Content) > 0 {
		text = r.Result.Content[0].Text
	}
	return text, r.Result.IsError, nil
}
