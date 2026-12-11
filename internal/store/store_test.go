package store

import (
	"os"
	"strings"
	"testing"
)

func TestTaskFileFrontmatterRewriteKeepsTheLog(t *testing.T) {
	s := New(t.TempDir())
	st := &State{ID: "86abc", Prefix: "CU", Title: "Add login throttle", Source: "clickup", Flow: "feature", Step: "spec", State: Queued}
	steps := []string{"spec", "plan"}
	if err := s.Create(st, steps); err != nil {
		t.Fatal(err)
	}
	s.Log("CU-86abc", "", 0, "picked-up", "source=clickup")
	s.Log("CU-86abc", "spec", 1, "step-start", "worktree=vol-1", "agent=claude/spec")
	st.Step, st.Turn, st.State = "plan", 2, Running
	st.Artifacts = map[string]int{"spec": 1}
	if err := s.Save(st, steps); err != nil {
		t.Fatal(err)
	}
	s.Log("CU-86abc", "plan", 2, "tool", "reject")

	b, _ := os.ReadFile(s.TaskFile("CU-86abc"))
	text := string(b)
	for _, want := range []string{
		"step: plan", "state: running", "# CU-86abc: Add login throttle",
		"- spec: [[CU-86abc/history/spec.1|spec.1]] (latest)", "- plan: no accepted artifact yet",
		"| - | picked-up | source=clickup", "| spec.1 | step-start | worktree=vol-1 agent=claude/spec", "| plan.2 | tool | reject",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("task file lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "## Log") != 1 || !strings.HasSuffix(strings.TrimSpace(text), "| plan.2 | tool | reject") {
		t.Fatalf("log must be the last section, once:\n%s", text)
	}
	got, err := s.Load("CU-86abc")
	if err != nil || got.Step != "plan" || got.Artifacts["spec"] != 1 || got.Turn != 2 {
		t.Fatalf("load: %+v %v", got, err)
	}
}

func TestLastTurnArchiveAndList(t *testing.T) {
	s := New(t.TempDir())
	st := &State{ID: "1", Prefix: "CU", Title: "t", State: Queued}
	s.Create(st, nil)
	for _, f := range []string{"spec.1.p.md", "spec.2.p.md", "plan.1.p.md", "spec.2.md"} {
		os.WriteFile(s.HistoryDir("CU-1")+"/"+f, nil, 0o644)
	}
	if s.LastTurn("CU-1", "spec") != 2 || s.LastTurn("CU-1", "plan") != 1 || s.LastTurn("CU-1", "x") != 0 {
		t.Fatal("last turn")
	}
	if refs, _ := s.List(); len(refs) != 1 || refs[0] != "CU-1" {
		t.Fatalf("list = %v", refs)
	}
	if err := s.Archive("CU-1"); err != nil {
		t.Fatal(err)
	}
	if refs, _ := s.List(); len(refs) != 0 || !s.Exists("CU-1") {
		t.Fatal("archived task must leave the list but still exist")
	}
	if _, err := os.Stat(s.ArchiveDir() + "/CU-1/history/spec.2.p.md"); err != nil {
		t.Fatal("folder not archived")
	}
}
