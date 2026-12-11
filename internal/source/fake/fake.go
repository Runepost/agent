// Package fake is an in-memory source for tests.
package fake

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/runepost/agent/internal/source"
)

type Source struct {
	mu        sync.Mutex
	Field     bool
	InboxName string
	Tasks     map[string]*source.Task
	Comms     map[string][]source.Comment
	Posted    map[string][]string
	Calls     []string // "SetStep id label" etc., for assertions
	Files     map[string]string
}

func New() *Source {
	return &Source{Tasks: map[string]*source.Task{}, Comms: map[string][]source.Comment{}, Posted: map[string][]string{}, Files: map[string]string{}}
}

// Add registers a task that qualifies as a candidate (tagged "m1").
func (s *Source) Add(id, title, status string, tags ...string) *source.Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := &source.Task{ID: id, Title: title, Body: "body of " + title, Status: status, Step: status,
		Tags: append([]string{"m1"}, tags...), Assignees: []string{"chris"}, URL: "https://example.test/" + id}
	s.Tasks[id] = t
	return t
}

func (s *Source) Name() string                { return "clickup" }
func (s *Source) Prefix() string              { return "CU" }
func (s *Source) FieldMode() bool             { return s.Field }
func (s *Source) Inbox() string               { return s.InboxName }
func (s *Source) PollInterval() time.Duration { return time.Millisecond }

func (s *Source) Candidates(ctx context.Context) ([]source.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []source.Task
	for _, t := range s.Tasks {
		if t.HasTag("m1") {
			out = append(out, *t)
		}
	}
	return out, nil
}

func (s *Source) Get(ctx context.Context, id string) (source.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.Tasks[id]
	if !ok {
		return source.Task{}, fmt.Errorf("no task %s", id)
	}
	return *t, nil
}

func (s *Source) Comments(ctx context.Context, id string, since time.Time) ([]source.Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []source.Comment
	for _, c := range s.Comms[id] {
		if c.At.After(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *Source) call(f string, a ...any) {
	s.Calls = append(s.Calls, fmt.Sprintf(f, a...))
}

func (s *Source) SetStep(ctx context.Context, id, label string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call("SetStep %s %s", id, label)
	s.Tasks[id].Step = label
	if !s.Field {
		s.Tasks[id].Status = label
	}
	return nil
}

func (s *Source) SetWorking(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call("SetWorking %s", id)
	if s.Field {
		s.Tasks[id].Status = "In progress"
	}
	return nil
}

func (s *Source) SetDone(ctx context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call("SetDone %s %s", id, status)
	s.Tasks[id].Status = status
	if !s.Field {
		s.Tasks[id].Step = status
	}
	return nil
}

func (s *Source) SetMarker(ctx context.Context, id string, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call("SetMarker %s %v", id, on)
	s.Tasks[id].Marker = on
	return nil
}

func (s *Source) PostComment(ctx context.Context, id, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call("PostComment %s", id)
	s.Posted[id] = append(s.Posted[id], text)
	return nil
}

func (s *Source) RemoveMachineTag(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call("RemoveMachineTag %s", id)
	t := s.Tasks[id]
	var tags []string
	for _, x := range t.Tags {
		if !strings.EqualFold(x, "m1") {
			tags = append(tags, x)
		}
	}
	t.Tags = tags
	return nil
}

func (s *Source) Download(ctx context.Context, id, dir string, max int64) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for n, c := range s.Files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, nil
}

func (s *Source) Check(ctx context.Context, statuses, stepLabels []string) []error { return nil }

// Has reports whether a call with the given prefix was made.
func (s *Source) Has(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.Calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}
