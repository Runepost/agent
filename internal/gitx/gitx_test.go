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
	if strings.Count(string(b), ExcludeLine) != 1 {
		t.Fatalf("exclude = %q", b)
	}
}

func TestTrackedRunepostFailsTheCheck(t *testing.T) {
	ctx := context.Background()
	d := repo(t)
	FixExclude(ctx, d)
	os.MkdirAll(filepath.Join(d, ".runepost"), 0o755)
	os.WriteFile(filepath.Join(d, ".runepost", "x"), []byte("x"), 0o644)
	Run(ctx, d, "add", "-f", ".runepost/x")
	if err := CheckExclude(ctx, d); err == nil || !strings.Contains(err.Error(), "tracked") {
		t.Fatalf("got %v", err)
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
