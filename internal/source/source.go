// Package source defines what the binary needs from a task source. ClickUp is
// the first implementation. Only the binary talks to a source: agents go
// through runepost's MCP server.
package source

import (
	"context"
	"time"
)

type Attachment struct{ Name, URL string }

// Task is a source task as the binary sees it.
type Task struct {
	ID          string
	Title       string
	Body        string
	URL         string
	Status      string // raw source status
	Step        string // step indicator: the status, or the step field value
	Tags        []string
	Assignees   []string
	Marker      bool // the turn marker is present: the user's turn
	Attachments []Attachment
}

func (t Task) HasTag(tag string) bool {
	for _, x := range t.Tags {
		if equalFold(x, tag) {
			return true
		}
	}
	return false
}

type Comment struct {
	ID     string
	Author string
	Body   string
	At     time.Time
}

// OwnSuffix marks comments written by runepost, so they are never fed back.
const OwnSuffix = "\n\n— runepost"

type Source interface {
	Name() string   // "clickup": key in config and in flow status maps
	Prefix() string // task id prefix, e.g. CU
	FieldMode() bool
	Inbox() string
	PollInterval() time.Duration

	// Candidates lists open tasks assigned to the configured assignee that
	// carry the machine tag.
	Candidates(ctx context.Context) ([]Task, error)
	Get(ctx context.Context, id string) (Task, error)
	// Comments returns comments newer than since, oldest first, without
	// runepost's own.
	Comments(ctx context.Context, id string, since time.Time) ([]Comment, error)

	// SetStep moves the step indicator (status or step field).
	SetStep(ctx context.Context, id, label string) error
	// SetWorking sets the working status (field mode; no-op in status mode).
	SetWorking(ctx context.Context, id string) error
	// SetDone sets the flow's done status.
	SetDone(ctx context.Context, id, status string) error
	SetMarker(ctx context.Context, id string, on bool) error
	// PostComment posts a comment marked as written by runepost.
	PostComment(ctx context.Context, id, text string) error
	// RemoveMachineTag releases the task when it is finished.
	RemoveMachineTag(ctx context.Context, id string) error
	// Download saves attachments to dir, skipping files over max bytes. It
	// returns the file names written.
	Download(ctx context.Context, id, dir string, max int64) ([]string, error)

	// Check verifies connectivity and that the statuses and step-field
	// options exist. Problems are returned, not fatal.
	Check(ctx context.Context, statuses, stepLabels []string) []error
}

func equalFold(a, b string) bool {
	return len(a) == len(b) && lower(a) == lower(b)
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}
