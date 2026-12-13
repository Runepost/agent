package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repo(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, c := range [][]string{{"init", "-b", "main"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}, {"commit", "--allow-empty", "-m", "i"}} {
		if out, err := exec.Command("git", append([]string{"-C", d}, c...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	return d
}

func TestExcludeCheckAndFix(t *testing.T) {
	ctx := context.Background()
	d := repo(t)
	if err := CheckExclude(ctx, d); err == nil || !strings.Contains(err.Error(), "--fix") {
		t.Fatalf("want a missing-exclude error, got %v", err)
	}
	if err := FixExclude(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := FixExclude(ctx, d); err != nil { // idempotent
		t.Fatal(err)
	}
	if err := CheckExclude(ctx, d); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(d, ".git", "info", "exclude"))
	for _, l := range ExcludeLines {
		if strings.Count(string(b), l+"\n") != 1 {
			t.Fatalf("exclude = %q", b)
		}
	}
	if strings.Contains(string(b), "\n/.runepost/\n") || strings.HasPrefix(string(b), "/.runepost/\n") {
		t.Fatalf("the whole folder must not be excluded: %q", b)
	}
}

func TestTrackedRuntimeStateFailsTheCheck(t *testing.T) {
	ctx := context.Background()
	for _, path := range []string{".runepost/run/x", ".runepost/config.local.yaml"} {
		d := repo(t)
		FixExclude(ctx, d)
		os.MkdirAll(filepath.Dir(filepath.Join(d, path)), 0o755)
		os.WriteFile(filepath.Join(d, path), []byte("x"), 0o644)
		Run(ctx, d, "add", "-f", path)
		if err := CheckExclude(ctx, d); err == nil || !strings.Contains(err.Error(), "tracked") {
			t.Fatalf("%s: got %v", path, err)
		}
	}
}

// The point of the narrow rule: config, flows and prompts can be committed.
func TestConfigFlowsAndPromptsMayBeTracked(t *testing.T) {
	ctx := context.Background()
	d := repo(t)
	FixExclude(ctx, d)
	for _, f := range []string{"config.yaml", "flows/a.yaml", "prompts/a.md", "worktree-setup.sh"} {
		p := filepath.Join(d, ".runepost", f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o644)
	}
	if _, err := Run(ctx, d, "add", ".runepost"); err != nil { // no -f: they are not ignored
		t.Fatalf("config files must be addable: %v", err)
	}
	if err := CheckExclude(ctx, d); err != nil {
		t.Fatalf("tracked config/flows/prompts must pass: %v", err)
	}
	// ...while runtime state stays ignored.
	os.MkdirAll(filepath.Join(d, ".runepost", "run", "tasks"), 0o755)
	os.WriteFile(filepath.Join(d, ".runepost", "run", "tasks", "T.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(d, ".runepost", "config.local.yaml"), []byte("x"), 0o644)
	Run(ctx, d, "add", ".runepost")
	out, _ := Run(ctx, d, "ls-files", ".runepost")
	if strings.Contains(out, "run/") || strings.Contains(out, "config.local.yaml") {
		t.Fatalf("runtime state/local config must stay untracked, tracked: %s", out)
	}
}

func TestLegacyExcludeLineIsAcceptedAndFixReplacesIt(t *testing.T) {
	ctx := context.Background()
	d := repo(t)
	ex := filepath.Join(d, ".git", "info", "exclude")
	os.MkdirAll(filepath.Dir(ex), 0o755)
	os.WriteFile(ex, []byte("*.swp\n/.runepost/\n"), 0o644)
	if err := CheckExclude(ctx, d); err != nil {
		t.Fatalf("an existing setup must keep working: %v", err)
	}
	if err := FixExclude(ctx, d); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(ex)
	if strings.Contains(string(b), "\n/.runepost/\n") || !strings.Contains(string(b), "*.swp") ||
		!strings.Contains(string(b), "/.runepost/run/") || !strings.Contains(string(b), "/.runepost/config.local.yaml") {
		t.Fatalf("exclude = %q", b)
	}
}

func TestExcludeUsesTheCommonDirInAWorktree(t *testing.T) {
	ctx := context.Background()
	d := repo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	if _, err := Run(ctx, d, "worktree", "add", "-b", "b", wt); err != nil {
		t.Fatal(err)
	}
	if err := FixExclude(ctx, wt); err != nil { // .git is a file here
		t.Fatal(err)
	}
	if err := CheckExclude(ctx, d); err != nil {
		t.Fatalf("exclude written through the worktree must apply to the main repo: %v", err)
	}
}

func TestNotARepoSkipsTheCheck(t *testing.T) {
	if err := CheckExclude(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
}
