// Package gitx wraps the git commands runepost needs.
package gitx

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Run executes git in dir and returns trimmed combined output.
func Run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, s)
	}
	return s, nil
}

func IsRepo(dir string) bool {
	_, err := Run(context.Background(), dir, "rev-parse", "--git-dir")
	return err == nil
}

// CommonDir is the git dir shared by all worktrees.
func CommonDir(ctx context.Context, dir string) (string, error) {
	out, err := Run(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(dir, out)
	}
	return filepath.Clean(out), nil
}

const ExcludeLine = "/.runepost/"

// CheckExclude verifies .runepost/ is excluded and untracked. A workdir that
// is not a git repo passes.
func CheckExclude(ctx context.Context, workdir string) error {
	if !IsRepo(workdir) {
		return nil
	}
	common, err := CommonDir(ctx, workdir)
	if err != nil {
		return err
	}
	b, _ := os.ReadFile(filepath.Join(common, "info", "exclude"))
	found := false
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == ExcludeLine {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("%s is missing %s (run `runepost validate --fix`)", filepath.Join(common, "info", "exclude"), ExcludeLine)
	}
	if out, _ := Run(ctx, workdir, "ls-files", ".runepost"); out != "" {
		return fmt.Errorf(".runepost is tracked by git (%s); untrack it with `git rm -r --cached .runepost`", firstLine(out))
	}
	return nil
}

// FixExclude appends the exclude line when missing.
func FixExclude(ctx context.Context, workdir string) error {
	if !IsRepo(workdir) {
		return nil
	}
	common, err := CommonDir(ctx, workdir)
	if err != nil {
		return err
	}
	p := filepath.Join(common, "info", "exclude")
	b, _ := os.ReadFile(p)
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == ExcludeLine {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if len(b) > 0 && !strings.HasSuffix(string(b), "\n") {
		b = append(b, '\n')
	}
	return os.WriteFile(p, append(b, []byte(ExcludeLine+"\n")...), 0o644)
}

func BranchExists(ctx context.Context, dir, branch string) bool {
	_, err := Run(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// BaseRef returns the ref to branch from: the local base branch, else origin's.
func BaseRef(ctx context.Context, dir, base string) string {
	if BranchExists(ctx, dir, base) {
		return base
	}
	if _, err := Run(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base); err == nil {
		return "origin/" + base
	}
	return base
}

func Dirty(ctx context.Context, dir string) (bool, error) {
	out, err := Run(ctx, dir, "status", "--porcelain")
	return out != "", err
}

func CurrentBranch(ctx context.Context, dir string) string {
	out, _ := Run(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	return out
}

// CommitAll commits uncommitted changes. It reports whether a commit was made.
func CommitAll(ctx context.Context, dir, msg string) (bool, error) {
	dirty, err := Dirty(ctx, dir)
	if err != nil || !dirty {
		return false, err
	}
	if _, err := Run(ctx, dir, "add", "-A"); err != nil {
		return false, err
	}
	if _, err := Run(ctx, dir, "commit", "-m", msg); err != nil {
		return false, err
	}
	return true, nil
}

// Rebase runs git rebase onto base. On conflict it returns the conflicting
// files and aborts the rebase, leaving the branch as it was.
func Rebase(ctx context.Context, dir, base string) (conflicts []string, err error) {
	_, err = Run(ctx, dir, "rebase", BaseRef(ctx, dir, base))
	if err == nil {
		return nil, nil
	}
	out, _ := Run(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			conflicts = append(conflicts, l)
		}
	}
	Run(ctx, dir, "rebase", "--abort")
	if len(conflicts) == 0 {
		return nil, err
	}
	return conflicts, err
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
