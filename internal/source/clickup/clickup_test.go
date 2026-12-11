package clickup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/source"
)

type srv struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []string
	body map[string]string
}

func (s *srv) log() string { s.mu.Lock(); defer s.mu.Unlock(); return strings.Join(s.reqs, "\n") }

func newServer(t *testing.T, fieldMode bool) (*srv, *Source) {
	t.Helper()
	s := &srv{body: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Method+" "+r.URL.Path)
		s.body[r.Method+" "+r.URL.Path] = string(b)
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "tok" && !strings.HasPrefix(r.URL.Path, "/files/") {
			http.Error(w, "no auth", 401)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/list/L/task":
			fmt.Fprint(w, `{"last_page":true,"tasks":[
			 {"id":"a1","name":"Mine","status":{"status":"spec"},"assignees":[{"username":"Chris"}],"tags":[{"name":"macbook"}],
			  "custom_fields":[{"id":"T","name":"Turn","value":0},{"id":"F","name":"Step","value":1}]},
			 {"id":"b2","name":"Not mine","status":{"status":"spec"},"assignees":[{"username":"Dana"}]}]}`)
		case r.Method == "GET" && r.URL.Path == "/list/L/field":
			fmt.Fprint(w, `{"fields":[
			 {"id":"T","name":"Turn","type":"drop_down","type_config":{"options":[{"id":"o-na","name":"Needs attention","orderindex":0}]}},
			 {"id":"F","name":"Step","type":"drop_down","type_config":{"options":[{"id":"o-spec","name":"Spec","orderindex":0},{"id":"o-plan","name":"Plan","orderindex":1}]}}]}`)
		case r.Method == "GET" && r.URL.Path == "/list/L":
			fmt.Fprint(w, `{"statuses":[{"status":"spec"},{"status":"Done"},{"status":"In progress"}]}`)
		case r.Method == "GET" && r.URL.Path == "/task/a1/comment":
			fmt.Fprintf(w, `{"comments":[
			 {"id":"3","comment_text":"newest","date":"%d","user":{"username":"Chris"}},
			 {"id":"2","comment_text":"from us\n\n— runepost","date":"%d","user":{"username":"bot"}},
			 {"id":"1","comment_text":"old","date":"1000","user":{"username":"Chris"}}]}`, time.Now().UnixMilli(), time.Now().UnixMilli()-1000)
		case r.Method == "GET" && r.URL.Path == "/task/a1":
			fmt.Fprint(w, fmt.Sprintf(`{"id":"a1","name":"Mine","status":{"status":"spec"},"attachments":[
			 {"title":"a.txt","url":"%s/files/a.txt"},{"title":"big.bin","url":"%s/files/big.bin"}]}`, s.URL, s.URL))
		case strings.HasPrefix(r.URL.Path, "/files/a.txt"):
			fmt.Fprint(w, "small")
		case strings.HasPrefix(r.URL.Path, "/files/big.bin"):
			w.Write([]byte(strings.Repeat("x", 100)))
		default:
			fmt.Fprint(w, `{}`)
		}
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	cfg := config.ClickUp{Prefix: "CU", ListID: "L", Assignee: "chris", MachineTag: "macbook", StepTracking: "status",
		Turn: config.Turn{ID: "T", Value: "Needs attention"}, WorkingStatus: "In progress", StepField: "Step"}
	if fieldMode {
		cfg.StepTracking = "field"
	}
	return s, New(Options{Cfg: cfg, Token: "tok", BaseURL: s.URL})
}

func TestCandidatesFilterByAssigneeAndReadMarker(t *testing.T) {
	_, c := newServer(t, false)
	ts, err := c.Candidates(context.Background())
	if err != nil || len(ts) != 1 {
		t.Fatal(ts, err)
	}
	if ts[0].ID != "a1" || ts[0].Status != "spec" || ts[0].Step != "spec" || !ts[0].Marker {
		t.Fatalf("%+v", ts[0])
	}
}

func TestFieldModeReadsStepFromTheField(t *testing.T) {
	_, c := newServer(t, true)
	ts, _ := c.Candidates(context.Background())
	if ts[0].Step != "Plan" || ts[0].Status != "spec" {
		t.Fatalf("step=%q status=%q", ts[0].Step, ts[0].Status)
	}
}

func TestWritesStatusFieldsMarkerCommentsAndTag(t *testing.T) {
	s, c := newServer(t, false)
	ctx := context.Background()
	if err := c.SetStep(ctx, "a1", "plan"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.body["PUT /task/a1"], `"status":"plan"`) {
		t.Fatalf("body = %q", s.body["PUT /task/a1"])
	}
	c.SetMarker(ctx, "a1", true)
	if !strings.Contains(s.body["POST /task/a1/field/T"], `"o-na"`) {
		t.Fatalf("marker body = %q", s.body["POST /task/a1/field/T"])
	}
	c.SetMarker(ctx, "a1", false)
	c.PostComment(ctx, "a1", "hello")
	var cm map[string]any
	json.Unmarshal([]byte(s.body["POST /task/a1/comment"]), &cm)
	if !strings.HasSuffix(cm["comment_text"].(string), source.OwnSuffix) {
		t.Fatalf("comment not marked: %v", cm)
	}
	c.RemoveMachineTag(ctx, "a1")
	log := s.log()
	for _, want := range []string{"DELETE /task/a1/field/T", "DELETE /task/a1/tag/macbook"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in\n%s", want, log)
		}
	}
	// field mode writes the dropdown option, working status stays separate
	s2, f := newServer(t, true)
	f.SetStep(ctx, "a1", "Plan")
	f.SetWorking(ctx, "a1")
	if !strings.Contains(s2.body["POST /task/a1/field/F"], `"o-plan"`) || !strings.Contains(s2.body["PUT /task/a1"], "In progress") {
		t.Fatalf("%v", s2.body)
	}
}

func TestCommentsSkipOwnAndOld(t *testing.T) {
	_, c := newServer(t, false)
	cs, err := c.Comments(context.Background(), "a1", time.Now().Add(-time.Hour))
	if err != nil || len(cs) != 1 || cs[0].Body != "newest" {
		t.Fatalf("%+v %v", cs, err)
	}
}

func TestDownloadHonoursTheSizeLimit(t *testing.T) {
	_, c := newServer(t, false)
	dir := t.TempDir()
	names, err := c.Download(context.Background(), "a1", dir, 50)
	if err != nil || len(names) != 1 || names[0] != "a.txt" {
		t.Fatal(names, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "big.bin")); err == nil {
		t.Fatal("oversized attachment kept")
	}
}

func TestCheckFindsMissingStatusesAndOptions(t *testing.T) {
	_, c := newServer(t, true)
	errs := c.Check(context.Background(), []string{"Done", "Review"}, []string{"Spec", "Plan", "Ship"})
	var all []string
	for _, e := range errs {
		all = append(all, e.Error())
	}
	text := strings.Join(all, "\n")
	if !strings.Contains(text, `no status "Review"`) || !strings.Contains(text, `no option "Ship"`) || strings.Contains(text, "Done") {
		t.Fatalf("errs:\n%s", text)
	}
}
