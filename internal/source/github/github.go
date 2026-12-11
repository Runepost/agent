// Package github is the GitHub Issues source (REST API).
//
// Conventions, all carried by labels: machine-tag claims an issue for this
// machine, <status-prefix><status> (default "status:") is the step indicator,
// and turn-label (default "needs-user") is the turn marker. Closing an issue
// is the done state. GitHub has no custom fields here, so only status mode
// exists. Polling uses ETags, so an unchanged list costs no rate limit.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/source"
)

type Options struct {
	Cfg     config.GitHub
	Token   string
	BaseURL string // default https://api.github.com (Cfg.BaseURL wins when set)
	HTTP    *http.Client
	Now     func() time.Time
}

type Source struct {
	o       Options
	mu      sync.Mutex
	etags   map[string]string
	cached  map[string][]byte
	blocked time.Time
}

// RateLimitError says when requests may resume.
type RateLimitError struct{ Until time.Time }

func (e *RateLimitError) Error() string {
	return "github rate limited until " + e.Until.Format(time.RFC3339)
}

func New(o Options) *Source {
	if o.Cfg.BaseURL != "" {
		o.BaseURL = o.Cfg.BaseURL
	}
	if o.BaseURL == "" {
		o.BaseURL = "https://api.github.com"
	}
	o.BaseURL = strings.TrimRight(o.BaseURL, "/")
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Source{o: o, etags: map[string]string{}, cached: map[string][]byte{}}
}

func (s *Source) Name() string                { return "github" }
func (s *Source) Prefix() string              { return s.o.Cfg.Prefix }
func (s *Source) FieldMode() bool             { return false }
func (s *Source) Inbox() string               { return s.o.Cfg.Inbox }
func (s *Source) PollInterval() time.Duration { return s.o.Cfg.PollInterval.D() }

// do performs one request. GETs with etag=true send If-None-Match and serve a
// 304 from the cache. A primary or secondary rate limit blocks further calls
// until its reset.
func (s *Source) do(ctx context.Context, method, path string, body any, etag bool) ([]byte, http.Header, error) {
	s.mu.Lock()
	until := s.blocked
	s.mu.Unlock()
	if s.o.Now().Before(until) {
		return nil, nil, &RateLimitError{Until: until}
	}
	full := path
	if !strings.HasPrefix(path, "http") {
		full = s.o.BaseURL + path
	}
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, full, rdr)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.o.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if etag {
		s.mu.Lock()
		if e := s.etags[full]; e != "" {
			req.Header.Set("If-None-Match", e)
		}
		s.mu.Unlock()
	}
	resp, err := s.o.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case resp.StatusCode == http.StatusNotModified && etag:
		s.mu.Lock()
		c, ok := s.cached[full]
		s.mu.Unlock()
		if !ok {
			return nil, nil, fmt.Errorf("github: 304 without a cached body for %s", full)
		}
		return c, resp.Header, nil
	case resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && limited(resp)):
		until := s.resetOf(resp)
		s.mu.Lock()
		s.blocked = until
		s.mu.Unlock()
		return nil, nil, &RateLimitError{Until: until}
	case resp.StatusCode >= 300:
		return nil, nil, fmt.Errorf("github %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if etag {
		if e := resp.Header.Get("ETag"); e != "" {
			s.mu.Lock()
			s.etags[full], s.cached[full] = e, b
			s.mu.Unlock()
		}
	}
	return b, resp.Header, nil
}

func limited(resp *http.Response) bool {
	return resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0"
}

func (s *Source) resetOf(resp *http.Response) time.Time {
	now := s.o.Now()
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if n, err := strconv.Atoi(ra); err == nil {
			return now.Add(time.Duration(n) * time.Second)
		}
	}
	if r := resp.Header.Get("X-RateLimit-Reset"); r != "" {
		if n, err := strconv.ParseInt(r, 10, 64); err == nil {
			return time.Unix(n, 0)
		}
	}
	return now.Add(time.Minute)
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	PullRequest *struct{} `json:"pull_request"`
	Labels      []ghLabel `json:"labels"`
	Assignees   []struct {
		Login string `json:"login"`
	} `json:"assignees"`
}

func (s *Source) path(format string, a ...any) string {
	return "/repos/" + s.o.Cfg.Repo + fmt.Sprintf(format, a...)
}

func (s *Source) toTask(i ghIssue) source.Task {
	t := source.Task{ID: strconv.Itoa(i.Number), Title: i.Title, Body: i.Body, URL: i.HTMLURL}
	for _, a := range i.Assignees {
		t.Assignees = append(t.Assignees, a.Login)
	}
	pfx := strings.ToLower(s.o.Cfg.StatusPrefix)
	for _, l := range i.Labels {
		low := strings.ToLower(l.Name)
		switch {
		case strings.HasPrefix(low, pfx):
			if t.Status == "" {
				t.Status = l.Name[len(pfx):]
			}
		case low == strings.ToLower(s.o.Cfg.TurnLabel):
			t.Marker = true
		default:
			t.Tags = append(t.Tags, l.Name)
		}
	}
	t.Step = t.Status
	return t
}

func (s *Source) assigned(i ghIssue) bool {
	for _, a := range i.Assignees {
		if strings.EqualFold(a.Login, s.o.Cfg.Assignee) {
			return true
		}
	}
	return false
}

func nextLink(link string) string {
	for _, part := range strings.Split(link, ",") {
		if strings.Contains(part, `rel="next"`) {
			if a, b := strings.Index(part, "<"), strings.Index(part, ">"); a >= 0 && b > a {
				return part[a+1 : b]
			}
		}
	}
	return ""
}

func (s *Source) Candidates(ctx context.Context) ([]source.Task, error) {
	q := url.Values{"labels": {s.o.Cfg.MachineTag}, "state": {"open"}, "assignee": {s.o.Cfg.Assignee}, "per_page": {"100"}}
	next := s.path("/issues?%s", q.Encode())
	var out []source.Task
	for next != "" {
		b, h, err := s.do(ctx, "GET", next, nil, true)
		if err != nil {
			return nil, err
		}
		var page []ghIssue
		if err := json.Unmarshal(b, &page); err != nil {
			return nil, err
		}
		for _, i := range page {
			if i.PullRequest != nil || !s.assigned(i) {
				continue
			}
			out = append(out, s.toTask(i))
		}
		next = nextLink(h.Get("Link"))
	}
	return out, nil
}

func (s *Source) issue(ctx context.Context, id string) (ghIssue, error) {
	b, _, err := s.do(ctx, "GET", s.path("/issues/%s", url.PathEscape(id)), nil, false)
	if err != nil {
		return ghIssue{}, err
	}
	var i ghIssue
	return i, json.Unmarshal(b, &i)
}

func (s *Source) Get(ctx context.Context, id string) (source.Task, error) {
	i, err := s.issue(ctx, id)
	if err != nil {
		return source.Task{}, err
	}
	return s.toTask(i), nil
}

type ghComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
}

func (s *Source) Comments(ctx context.Context, id string, since time.Time) ([]source.Comment, error) {
	q := url.Values{"per_page": {"100"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	next := s.path("/issues/%s/comments?%s", url.PathEscape(id), q.Encode())
	var out []source.Comment
	for next != "" {
		b, h, err := s.do(ctx, "GET", next, nil, false)
		if err != nil {
			return nil, err
		}
		var page []ghComment
		if err := json.Unmarshal(b, &page); err != nil {
			return nil, err
		}
		for _, c := range page {
			if strings.HasSuffix(strings.TrimSpace(c.Body), strings.TrimSpace(source.OwnSuffix)) || !c.CreatedAt.After(since) {
				continue
			}
			out = append(out, source.Comment{ID: strconv.FormatInt(c.ID, 10), Author: c.User.Login, Body: c.Body, At: c.CreatedAt})
		}
		next = nextLink(h.Get("Link"))
	}
	return out, nil // GitHub lists oldest first
}

func (s *Source) addLabel(ctx context.Context, id, label string) error {
	_, _, err := s.do(ctx, "POST", s.path("/issues/%s/labels", url.PathEscape(id)), map[string][]string{"labels": {label}}, false)
	return err
}

func (s *Source) removeLabel(ctx context.Context, id, label string) error {
	_, _, err := s.do(ctx, "DELETE", s.path("/issues/%s/labels/%s", url.PathEscape(id), url.PathEscape(label)), nil, false)
	if err != nil && strings.Contains(err.Error(), "404") {
		return nil // already gone
	}
	return err
}

// setStatus makes want the only status label on the issue.
func (s *Source) setStatus(ctx context.Context, id, want string) error {
	i, err := s.issue(ctx, id)
	if err != nil {
		return err
	}
	wl := s.o.Cfg.StatusPrefix + want
	have := false
	pfx := strings.ToLower(s.o.Cfg.StatusPrefix)
	for _, l := range i.Labels {
		if !strings.HasPrefix(strings.ToLower(l.Name), pfx) {
			continue
		}
		if strings.EqualFold(l.Name, wl) {
			have = true
			continue
		}
		if err := s.removeLabel(ctx, id, l.Name); err != nil {
			return err
		}
	}
	if !have {
		return s.addLabel(ctx, id, wl)
	}
	return nil
}

func (s *Source) SetStep(ctx context.Context, id, label string) error {
	return s.setStatus(ctx, id, label)
}

// SetWorking is a no-op: there is no field mode on GitHub.
func (s *Source) SetWorking(context.Context, string) error { return nil }

// SetDone sets the done status label and closes the issue.
func (s *Source) SetDone(ctx context.Context, id, status string) error {
	if err := s.setStatus(ctx, id, status); err != nil {
		return err
	}
	_, _, err := s.do(ctx, "PATCH", s.path("/issues/%s", url.PathEscape(id)),
		map[string]string{"state": "closed", "state_reason": "completed"}, false)
	return err
}

func (s *Source) SetMarker(ctx context.Context, id string, on bool) error {
	if on {
		return s.addLabel(ctx, id, s.o.Cfg.TurnLabel)
	}
	return s.removeLabel(ctx, id, s.o.Cfg.TurnLabel)
}

func (s *Source) PostComment(ctx context.Context, id, text string) error {
	_, _, err := s.do(ctx, "POST", s.path("/issues/%s/comments", url.PathEscape(id)),
		map[string]string{"body": strings.TrimSpace(text) + source.OwnSuffix}, false)
	return err
}

func (s *Source) RemoveMachineTag(ctx context.Context, id string) error {
	return s.removeLabel(ctx, id, s.o.Cfg.MachineTag)
}

// Download: GitHub has no attachments, only links in the body and comments,
// so there is nothing to place.
func (s *Source) Download(context.Context, string, string, int64) ([]string, error) {
	return nil, nil
}

// Check verifies the token reaches the repo with enough rights to label,
// comment and close. Missing labels are not a problem: GitHub creates a label
// the first time it is added to an issue.
func (s *Source) Check(ctx context.Context, statuses, stepLabels []string) []error {
	b, _, err := s.do(ctx, "GET", s.path(""), nil, false)
	if err != nil {
		return []error{fmt.Errorf("github connectivity: %w", err)}
	}
	var r struct {
		HasIssues   bool `json:"has_issues"`
		Permissions struct {
			Push   bool `json:"push"`
			Triage bool `json:"triage"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return []error{err}
	}
	var errs []error
	if !r.HasIssues {
		errs = append(errs, fmt.Errorf("github repo %s has issues disabled", s.o.Cfg.Repo))
	}
	if !r.Permissions.Push && !r.Permissions.Triage {
		errs = append(errs, fmt.Errorf("github token needs triage or write access to %s", s.o.Cfg.Repo))
	}
	return errs
}
