package github

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runepost/agent/internal/config"
)

type srv struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []string
	body map[string]string
}

func (s *srv) log() string { s.mu.Lock(); defer s.mu.Unlock(); return strings.Join(s.reqs, "\n") }

func newServer(t *testing.T) (*srv, *Source) {
	t.Helper()
	s := &srv{body: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Method+" "+r.URL.Path)
		s.body[r.Method+" "+r.URL.Path] = string(b)
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no auth", 401)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues":
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			fmt.Fprint(w, `[
			 {"number":7,"title":"Mine","body":"do it","state":"open","html_url":"https://gh/7",
			  "labels":[{"name":"macbook"},{"name":"status:Spec"},{"name":"needs-user"},{"name":"flow:feature"}],
			  "assignees":[{"login":"Chris"}]},
			 {"number":8,"title":"A pull request","pull_request":{},"labels":[],"assignees":[{"login":"chris"}]},
			 {"number":9,"title":"Not mine","labels":[],"assignees":[{"login":"dana"}]}]`)
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues/7":
			fmt.Fprint(w, `{"number":7,"title":"Mine","state":"open","labels":[{"name":"status:Spec"},{"name":"macbook"}],"assignees":[{"login":"chris"}]}`)
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/issues/7/comments":
			fmt.Fprintf(w, `[
			 {"id":1,"body":"old","created_at":"2001-01-01T00:00:00Z","user":{"login":"chris"}},
			 {"id":2,"body":"from us\n\n— runepost","created_at":"%[1]s","user":{"login":"bot"}},
			 {"id":3,"body":"newest","created_at":"%[1]s","user":{"login":"chris"}}]`, time.Now().UTC().Format(time.RFC3339))
		case r.Method == "GET" && r.URL.Path == "/repos/o/r":
			fmt.Fprint(w, `{"has_issues":true,"permissions":{"push":false,"triage":false}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	cfg := config.GitHub{Prefix: "GH", Repo: "o/r", Assignee: "chris", MachineTag: "macbook",
		StatusPrefix: "status:", TurnLabel: "needs-user"}
	return s, New(Options{Cfg: cfg, Token: "tok", BaseURL: s.URL})
}

func TestCandidatesReadLabelsAndSkipPullRequestsAndOthers(t *testing.T) {
	_, c := newServer(t)
	ts, err := c.Candidates(context.Background())
	if err != nil || len(ts) != 1 {
		t.Fatalf("%+v %v", ts, err)
	}
	g := ts[0]
	if g.ID != "7" || g.Status != "Spec" || g.Step != "Spec" || !g.Marker || !g.HasTag("flow:feature") || !g.HasTag("macbook") || g.HasTag("status:Spec") {
		t.Fatalf("%+v", g)
	}
}

func TestCandidatesUseETags(t *testing.T) {
	_, c := newServer(t)
	for i := 0; i < 2; i++ {
		if ts, err := c.Candidates(context.Background()); err != nil || len(ts) != 1 {
			t.Fatalf("round %d: %+v %v", i, ts, err)
		}
	}
}

func TestWritesLabelsCommentsAndCloses(t *testing.T) {
	s, c := newServer(t)
	ctx := context.Background()
	for _, err := range []error{
		c.SetStep(ctx, "7", "Plan"),
		c.SetMarker(ctx, "7", true),
		c.SetMarker(ctx, "7", false),
		c.PostComment(ctx, "7", "hello"),
		c.RemoveMachineTag(ctx, "7"),
		c.SetDone(ctx, "7", "Done"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	log := s.log()
	for _, want := range []string{
		"DELETE /repos/o/r/issues/7/labels/status:Spec",
		"POST /repos/o/r/issues/7/labels",
		"DELETE /repos/o/r/issues/7/labels/needs-user",
		"DELETE /repos/o/r/issues/7/labels/macbook",
		"POST /repos/o/r/issues/7/comments",
		"PATCH /repos/o/r/issues/7",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing %q in\n%s", want, log)
		}
	}
	if b := s.body["POST /repos/o/r/issues/7/comments"]; !strings.Contains(b, "hello") || !strings.Contains(b, "runepost") {
		t.Fatalf("comment %q", b)
	}
	if b := s.body["PATCH /repos/o/r/issues/7"]; !strings.Contains(b, `"closed"`) {
		t.Fatalf("patch %q", b)
	}
}

func TestSetStepKeepsAnExistingLabel(t *testing.T) {
	s, c := newServer(t)
	if err := c.SetStep(context.Background(), "7", "spec"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.log(), "DELETE") || strings.Contains(s.log(), "POST") {
		t.Fatalf("label rewritten:\n%s", s.log())
	}
}

func TestCommentsSkipOwnAndOld(t *testing.T) {
	_, c := newServer(t)
	cs, err := c.Comments(context.Background(), "7", time.Now().Add(-time.Hour))
	if err != nil || len(cs) != 1 || cs[0].Body != "newest" || cs[0].Author != "chris" {
		t.Fatalf("%+v %v", cs, err)
	}
}

func TestRateLimitBlocksFurtherCalls(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		http.Error(w, "slow down", 429)
	}))
	defer hs.Close()
	c := New(Options{Cfg: config.GitHub{Repo: "o/r", Assignee: "chris"}, Token: "tok", BaseURL: hs.URL})
	if _, err := c.Candidates(context.Background()); err == nil {
		t.Fatal("no error")
	}
	_, err := c.Get(context.Background(), "7")
	if _, ok := err.(*RateLimitError); !ok {
		t.Fatalf("%T %v", err, err)
	}
}

func TestCheckNeedsWriteAccess(t *testing.T) {
	_, c := newServer(t)
	errs := c.Check(context.Background(), nil, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "triage or write") {
		t.Fatalf("%v", errs)
	}
}
