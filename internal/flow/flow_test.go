package flow

import (
	"strings"
	"testing"
)

func mustParse(t *testing.T, y string) *Flow {
	t.Helper()
	f, err := Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

const feature = `
name: feature
done: {clickup: Done}
steps:
  - {id: spec, status: {clickup: Spec}, agent: [claude/spec]}
  - {id: plan, status: {clickup: Plan}, agent: [claude/plan]}
  - {id: implement, status: {clickup: Implement}, agent: [claude/implement], can-goto: [finalize]}
  - id: test
    status: {clickup: Test}
    builtin: run
    command: make test
    on-fail: implement
  - {id: finalize, status: {clickup: Finalize}, builtin: rebase}
`

func TestGotoRules(t *testing.T) {
	f := mustParse(t, feature)
	for _, c := range []struct {
		from, to string
		ok       bool
	}{
		{"plan", "spec", true},          // earlier
		{"spec", "plan", true},          // next
		{"spec", "implement", false},    // skipping forward
		{"implement", "finalize", true}, // can-goto
		{"implement", "implement", false},
		{"test", "spec", true},
		{"spec", "nope", false},
	} {
		if got := f.Allowed(c.from, c.to); got != c.ok {
			t.Errorf("%s -> %s = %v, want %v", c.from, c.to, got, c.ok)
		}
	}
}

func TestValid(t *testing.T) {
	if errs := Validate([]*Flow{mustParse(t, feature)}, "clickup", false); len(errs) > 0 {
		t.Fatal(errs)
	}
}

func TestValidationFindsProblems(t *testing.T) {
	bad := func(y, want string) {
		t.Helper()
		errs := Validate([]*Flow{mustParse(t, y)}, "clickup", false)
		var all []string
		for _, e := range errs {
			all = append(all, e.Error())
		}
		if !strings.Contains(strings.Join(all, "\n"), want) {
			t.Errorf("want %q in %v", want, all)
		}
	}
	bad(strings.Replace(feature, "done: {clickup: Done}", "", 1), "done.clickup")
	bad(strings.Replace(feature, "id: plan, status: {clickup: Plan}", "id: plan, status: {clickup: Spec}", 1), "unique")
	bad(strings.Replace(feature, "on-fail: implement", "on-fail: ghost", 1), "ghost")
	bad(strings.Replace(feature, "{id: finalize, status: {clickup: Finalize}, builtin: rebase}", "{id: finalize, status: {clickup: Finalize}}", 1), "agent or a builtin")
	bad(strings.Replace(feature, "command: make test", "", 1), "needs a command")
	bad("name: r\nworktree: none\ndone: {clickup: D}\nsteps:\n  - {id: a, status: {clickup: A}, builtin: rebase}\n", "needs a worktree")
	bad(strings.Replace(feature, "id: spec", "id: Spec", 1), "lowercase")
}

func TestFieldModeNeedsNoStatuses(t *testing.T) {
	y := "name: f\ndone: {clickup: Done}\nsteps:\n  - {id: a, name: Alpha, agent: [claude]}\n  - {id: b, name: Beta, agent: [claude]}\n"
	f := mustParse(t, y)
	if errs := Validate([]*Flow{f}, "clickup", true); len(errs) > 0 {
		t.Fatal(errs)
	}
	if f.ByLabel("beta", "clickup", true) != 1 {
		t.Fatal("labels are step names in field mode")
	}
}

func TestWorktreeKindDefaults(t *testing.T) {
	f := mustParse(t, "name: r\nworktree: none\nsteps:\n  - {id: a}\n  - {id: b, worktree: persistent}\n")
	if f.WorktreeKind(0) != "none" || f.WorktreeKind(1) != "persistent" || !f.UsesWorktree() {
		t.Fatal("worktree kinds")
	}
	f2 := mustParse(t, "name: r\nsteps:\n  - {id: a}\n")
	if f2.WorktreeKind(0) != "volatile" {
		t.Fatal("default is volatile")
	}
}
