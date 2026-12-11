// Package clickup is the ClickUp source (API v2).
//
// Conventions: a ClickUp tag named machine-tag claims a task for this machine;
// the list status (status mode) or a dropdown custom field (field mode) is the
// step indicator; the turn marker is a dropdown custom field (turn.id, with
// the option named turn.value meaning "needs attention").
package clickup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runepost/agent/internal/config"
	"github.com/runepost/agent/internal/source"
)

type Options struct {
	Cfg     config.ClickUp
	Token   string
	BaseURL string // default https://api.clickup.com/api/v2
	HTTP    *http.Client
	Now     func() time.Time
}

type Source struct {
	o       Options
	mu      sync.Mutex
	blocked time.Time
	fields  []cuField // cache of the list's custom fields
}

type RateLimitError struct{ Until time.Time }

func (e *RateLimitError) Error() string {
	return "clickup rate limited until " + e.Until.Format(time.RFC3339)
}

func New(o Options) *Source {
	if o.BaseURL == "" {
		o.BaseURL = "https://api.clickup.com/api/v2"
	}
	o.BaseURL = strings.TrimRight(o.BaseURL, "/")
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Source{o: o}
}

func (s *Source) Name() string                { return "clickup" }
func (s *Source) Prefix() string              { return s.o.Cfg.Prefix }
func (s *Source) FieldMode() bool             { return s.o.Cfg.StepTracking == "field" }
func (s *Source) Inbox() string               { return s.o.Cfg.Inbox }
func (s *Source) PollInterval() time.Duration { return s.o.Cfg.PollInterval.D() }

func (s *Source) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	s.mu.Lock()
	until := s.blocked
	s.mu.Unlock()
	if s.o.Now().Before(until) {
		return nil, &RateLimitError{Until: until}
	}
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.o.BaseURL+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", s.o.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.o.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		until := s.o.Now().Add(time.Minute)
		if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			until = time.Unix(n, 0)
		}
		s.mu.Lock()
		s.blocked = until
		s.mu.Unlock()
		return nil, &RateLimitError{Until: until}
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("clickup %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	return b, nil
}

type cuOption struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	OrderIndex int    `json:"orderindex"`
}

type cuField struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	TypeConfig struct {
		Options []cuOption `json:"options"`
	} `json:"type_config"`
	Value any `json:"value"` // present on task custom_fields
}

type cuTask struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Markdown    string `json:"markdown_description"`
	URL         string `json:"url"`
	Status      struct {
		Status string `json:"status"`
	} `json:"status"`
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
	Assignees []struct {
		Username string `json:"username"`
		Email    string `json:"email"`
	} `json:"assignees"`
	Attachments []struct {
		Title string `json:"title"`
		URL   string `json:"url"`
	} `json:"attachments"`
	CustomFields []cuField `json:"custom_fields"`
}

// listFields returns the list's custom fields, cached; refresh forces a reload.
func (s *Source) listFields(ctx context.Context, refresh bool) ([]cuField, error) {
	s.mu.Lock()
	cached := s.fields
	s.mu.Unlock()
	if cached != nil && !refresh {
		return cached, nil
	}
	b, err := s.do(ctx, "GET", "/list/"+url.PathEscape(s.o.Cfg.ListID)+"/field", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Fields []cuField `json:"fields"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.fields = r.Fields
	s.mu.Unlock()
	return r.Fields, nil
}

func (s *Source) findField(ctx context.Context, match func(cuField) bool) (cuField, error) {
	for _, refresh := range []bool{false, true} {
		fs, err := s.listFields(ctx, refresh)
		if err != nil {
			return cuField{}, err
		}
		for _, f := range fs {
			if match(f) {
				return f, nil
			}
		}
	}
	return cuField{}, fmt.Errorf("custom field not found in list %s", s.o.Cfg.ListID)
}

func (s *Source) turnField(ctx context.Context) (cuField, error) {
	return s.findField(ctx, func(f cuField) bool { return f.ID == s.o.Cfg.Turn.ID })
}

func (s *Source) stepField(ctx context.Context) (cuField, error) {
	return s.findField(ctx, func(f cuField) bool {
		return strings.EqualFold(f.Name, s.o.Cfg.StepField) || f.ID == s.o.Cfg.StepField
	})
}

func (f cuField) optionByName(name string) (cuOption, bool) {
	for _, o := range f.TypeConfig.Options {
		if strings.EqualFold(o.Name, name) {
			return o, true
		}
	}
	return cuOption{}, false
}

func (f cuField) optionByValue(v any) (cuOption, bool) {
	var idx int
	switch t := v.(type) {
	case float64:
		idx = int(t)
	case string:
		for _, o := range f.TypeConfig.Options {
			if o.ID == t {
				return o, true
			}
		}
		n, err := strconv.Atoi(t)
		if err != nil {
			return cuOption{}, false
		}
		idx = n
	default:
		return cuOption{}, false
	}
	for _, o := range f.TypeConfig.Options {
		if o.OrderIndex == idx {
			return o, true
		}
	}
	return cuOption{}, false
}

func (s *Source) toTask(ctx context.Context, c cuTask) (source.Task, error) {
	body := c.Markdown
	if body == "" {
		body = c.Description
	}
	t := source.Task{ID: c.ID, Title: c.Name, Body: body, URL: c.URL,
		Status: strings.TrimSpace(c.Status.Status)}
	t.Step = t.Status
	for _, tg := range c.Tags {
		t.Tags = append(t.Tags, tg.Name)
	}
	for _, a := range c.Assignees {
		t.Assignees = append(t.Assignees, a.Username, a.Email)
	}
	for _, a := range c.Attachments {
		t.Attachments = append(t.Attachments, source.Attachment{Name: a.Title, URL: a.URL})
	}
	needTurn := s.o.Cfg.Turn.ID != ""
	s.mu.Lock()
	defs := s.fields
	s.mu.Unlock()
	for _, cf := range c.CustomFields {
		// a task carries values only; the options come from the list's field
		for _, d := range defs {
			if d.ID == cf.ID {
				v := cf.Value
				cf = d
				cf.Value = v
				break
			}
		}
		switch {
		case needTurn && cf.ID == s.o.Cfg.Turn.ID:
			t.Marker = markerSet(cf, s.o.Cfg.Turn.Value)
		case s.FieldMode() && (strings.EqualFold(cf.Name, s.o.Cfg.StepField) || cf.ID == s.o.Cfg.StepField):
			t.Step = ""
			if cf.Value != nil {
				if o, ok := cf.optionByValue(cf.Value); ok {
					t.Step = o.Name
				}
			}
		}
	}
	return t, nil
}

func markerSet(cf cuField, want string) bool {
	if cf.Value == nil {
		return false
	}
	if o, ok := cf.optionByValue(cf.Value); ok {
		return want == "" || strings.EqualFold(o.Name, want)
	}
	return true // a non-dropdown field with any value counts as set
}

func (s *Source) assigned(c cuTask) bool {
	a := s.o.Cfg.Assignee
	if a == "" {
		return false
	}
	for _, x := range c.Assignees {
		if strings.EqualFold(x.Username, a) || strings.EqualFold(x.Email, a) {
			return true
		}
	}
	return false
}

func (s *Source) Candidates(ctx context.Context) ([]source.Task, error) {
	var out []source.Task
	for page := 0; ; page++ {
		q := url.Values{"include_closed": {"false"}, "include_markdown_description": {"true"},
			"subtasks": {"true"}, "page": {strconv.Itoa(page)}}
		q.Add("tags[]", s.o.Cfg.MachineTag)
		b, err := s.do(ctx, "GET", "/list/"+url.PathEscape(s.o.Cfg.ListID)+"/task?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var r struct {
			Tasks    []cuTask `json:"tasks"`
			LastPage bool     `json:"last_page"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		for _, c := range r.Tasks {
			if !s.assigned(c) {
				continue
			}
			if _, err := s.listFields(ctx, false); err != nil && (s.FieldMode() || s.o.Cfg.Turn.ID != "") {
				return nil, err
			}
			t, err := s.toTask(ctx, c)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		if r.LastPage || len(r.Tasks) == 0 {
			return out, nil
		}
	}
}

func (s *Source) fetch(ctx context.Context, id string) (cuTask, error) {
	b, err := s.do(ctx, "GET", "/task/"+url.PathEscape(id)+"?include_markdown_description=true", nil)
	if err != nil {
		return cuTask{}, err
	}
	var c cuTask
	return c, json.Unmarshal(b, &c)
}

func (s *Source) Get(ctx context.Context, id string) (source.Task, error) {
	c, err := s.fetch(ctx, id)
	if err != nil {
		return source.Task{}, err
	}
	if _, err := s.listFields(ctx, false); err != nil && (s.FieldMode() || s.o.Cfg.Turn.ID != "") {
		return source.Task{}, err
	}
	return s.toTask(ctx, c)
}

type cuComment struct {
	ID   string `json:"id"`
	Text string `json:"comment_text"`
	Date string `json:"date"` // unix milliseconds
	User struct {
		Username string `json:"username"`
	} `json:"user"`
}

func (s *Source) Comments(ctx context.Context, id string, since time.Time) ([]source.Comment, error) {
	b, err := s.do(ctx, "GET", "/task/"+url.PathEscape(id)+"/comment", nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Comments []cuComment `json:"comments"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	var out []source.Comment
	// ClickUp returns newest first; the prompt wants oldest first.
	for i := len(r.Comments) - 1; i >= 0; i-- {
		c := r.Comments[i]
		if strings.HasSuffix(strings.TrimSpace(c.Text), strings.TrimSpace(source.OwnSuffix)) {
			continue
		}
		var at time.Time
		if ms, err := strconv.ParseInt(c.Date, 10, 64); err == nil {
			at = time.UnixMilli(ms)
		}
		if !at.After(since) {
			continue
		}
		out = append(out, source.Comment{ID: c.ID, Author: c.User.Username, Body: c.Text, At: at})
	}
	return out, nil
}

func (s *Source) setField(ctx context.Context, id string, f cuField, label string) error {
	o, ok := f.optionByName(label)
	if !ok {
		return fmt.Errorf("field %q has no option %q", f.Name, label)
	}
	_, err := s.do(ctx, "POST", "/task/"+url.PathEscape(id)+"/field/"+url.PathEscape(f.ID), map[string]any{"value": o.ID})
	return err
}

func (s *Source) SetStep(ctx context.Context, id, label string) error {
	if s.FieldMode() {
		f, err := s.stepField(ctx)
		if err != nil {
			return err
		}
		return s.setField(ctx, id, f, label)
	}
	return s.setStatus(ctx, id, label)
}

func (s *Source) setStatus(ctx context.Context, id, status string) error {
	_, err := s.do(ctx, "PUT", "/task/"+url.PathEscape(id), map[string]string{"status": status})
	return err
}

func (s *Source) SetWorking(ctx context.Context, id string) error {
	if !s.FieldMode() {
		return nil
	}
	return s.setStatus(ctx, id, s.o.Cfg.WorkingStatus)
}

func (s *Source) SetDone(ctx context.Context, id, status string) error {
	return s.setStatus(ctx, id, status)
}

func (s *Source) SetMarker(ctx context.Context, id string, on bool) error {
	f, err := s.turnField(ctx)
	if err != nil {
		return err
	}
	if on {
		return s.setField(ctx, id, f, s.o.Cfg.Turn.Value)
	}
	_, err = s.do(ctx, "DELETE", "/task/"+url.PathEscape(id)+"/field/"+url.PathEscape(f.ID), nil)
	if err != nil && strings.Contains(err.Error(), "404") {
		return nil
	}
	return err
}

func (s *Source) PostComment(ctx context.Context, id, text string) error {
	_, err := s.do(ctx, "POST", "/task/"+url.PathEscape(id)+"/comment",
		map[string]any{"comment_text": strings.TrimSpace(text) + source.OwnSuffix, "notify_all": false})
	return err
}

func (s *Source) RemoveMachineTag(ctx context.Context, id string) error {
	_, err := s.do(ctx, "DELETE", "/task/"+url.PathEscape(id)+"/tag/"+url.PathEscape(s.o.Cfg.MachineTag), nil)
	if err != nil && strings.Contains(err.Error(), "404") {
		return nil
	}
	return err
}

// Download saves attachments below max bytes. ClickUp attachment URLs are
// signed, so no credentials are sent to them. Files are never executed.
func (s *Source) Download(ctx context.Context, id, dir string, max int64) ([]string, error) {
	c, err := s.fetch(ctx, id)
	if err != nil {
		return nil, err
	}
	var names []string
	for i, a := range c.Attachments {
		if a.URL == "" {
			continue
		}
		name := filepath.Base(strings.ReplaceAll(a.Title, "\\", "/"))
		if name == "." || name == "/" || name == "" {
			name = "attachment-" + strconv.Itoa(i+1)
		}
		req, err := http.NewRequestWithContext(ctx, "GET", a.URL, nil)
		if err != nil {
			return names, err
		}
		resp, err := s.o.HTTP.Do(req)
		if err != nil {
			return names, err
		}
		if resp.StatusCode >= 300 {
			resp.Body.Close()
			return names, fmt.Errorf("clickup attachment %s: %s", name, resp.Status)
		}
		if max > 0 && resp.ContentLength > max {
			resp.Body.Close()
			continue
		}
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			resp.Body.Close()
			return names, err
		}
		n, err := io.Copy(f, io.LimitReader(resp.Body, max+1))
		resp.Body.Close()
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return names, err
		}
		if max > 0 && n > max {
			os.Remove(filepath.Join(dir, name))
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

func (s *Source) Check(ctx context.Context, statuses, stepLabels []string) []error {
	var errs []error
	add := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	b, err := s.do(ctx, "GET", "/list/"+url.PathEscape(s.o.Cfg.ListID), nil)
	if err != nil {
		return []error{fmt.Errorf("clickup connectivity: %w", err)}
	}
	var r struct {
		Statuses []struct {
			Status string `json:"status"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return []error{err}
	}
	have := map[string]bool{}
	for _, st := range r.Statuses {
		have[strings.ToLower(st.Status)] = true
	}
	want := append([]string{}, statuses...)
	if s.o.Cfg.Inbox != "" {
		want = append(want, s.o.Cfg.Inbox)
	}
	if s.FieldMode() {
		want = append(want, s.o.Cfg.WorkingStatus)
	}
	for _, st := range want {
		if !have[strings.ToLower(st)] {
			add("clickup list %s has no status %q", s.o.Cfg.ListID, st)
		}
	}
	fs, err := s.listFields(ctx, true)
	if err != nil {
		return append(errs, fmt.Errorf("clickup custom fields: %w", err))
	}
	if f, err := s.turnField(ctx); err != nil {
		add("turn marker: no custom field with id %s in the list", s.o.Cfg.Turn.ID)
	} else if len(f.TypeConfig.Options) > 0 {
		if _, ok := f.optionByName(s.o.Cfg.Turn.Value); !ok {
			add("turn marker field %q has no option %q", f.Name, s.o.Cfg.Turn.Value)
		}
	}
	if s.FieldMode() {
		f, err := s.stepField(ctx)
		if err != nil {
			add("step field %q does not exist in the list", s.o.Cfg.StepField)
		} else {
			for _, l := range stepLabels {
				if _, ok := f.optionByName(l); !ok {
					add("step field %q has no option %q", f.Name, l)
				}
			}
		}
	}
	_ = fs
	return errs
}
