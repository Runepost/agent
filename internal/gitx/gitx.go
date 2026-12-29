// Package gitx wraps the git commands runepost needs.
package gitx

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Run executes git in dir and returns trimmed combined output.
func Run(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	// its own process group: Ctrl-C on runepost must not interrupt a commit
	// of a step that is still finishing
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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

// ExcludeLines are what runepost keeps out of git: its runtime folder and the
// machine-local config. Everything else in .runepost/ (config.yaml, flows/,
// prompts/, worktree-setup.sh) can be committed.
var ExcludeLines = []string{"/.runepost/run/", "/.runepost/config.local.yaml"}

// legacyExcludeLine is what older versions wrote. It hides the whole folder,
// so the config and flows could not be committed. CheckExclude still accepts
// it (nothing breaks on upgrade); FixExclude replaces it.
const legacyExcludeLine = "/.runepost/"

func excludeLines(common string) (set map[string]bool, path string) {
	path = filepath.Join(common, "info", "exclude")
	set = map[string]bool{}
	b, _ := os.ReadFile(path)
	for _, l := range strings.Split(string(b), "\n") {
		set[strings.TrimSpace(l)] = true
	}
	return set, path
}

// CheckExclude verifies the runtime files are excluded and untracked. A
// workdir that is not a git repo passes.
func CheckExclude(ctx context.Context, workdir string) error {
	if !IsRepo(workdir) {
		return nil
	}
	common, err := CommonDir(ctx, workdir)
	if err != nil {
		return err
	}
	set, path := excludeLines(common)
	if !set[legacyExcludeLine] {
		for _, l := range ExcludeLines {
			if !set[l] {
				return fmt.Errorf("%s is missing %s (run `runepost validate --fix`)", path, l)
			}
		}
	}
	if out, _ := Run(ctx, workdir, "ls-files", ".runepost/run", ".runepost/config.local.yaml"); out != "" {
		return fmt.Errorf("%s is tracked by git, but it is runtime state or local config; untrack it with `git rm -r --cached .runepost/run .runepost/config.local.yaml`", firstLine(out))
	}
	return nil
}

// FixExclude makes the exclude file list ExcludeLines, replacing the legacy
// whole-folder line. It leaves all other lines alone.
func FixExclude(ctx context.Context, workdir string) error {
	if !IsRepo(workdir) {
		return nil
	}
	common, err := CommonDir(ctx, workdir)
	if err != nil {
		return err
	}
	set, p := excludeLines(common)
	b, _ := os.ReadFile(p)
	var keep []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.TrimSpace(l) != legacyExcludeLine {
			keep = append(keep, l)
		}
	}
	if len(b) == 0 {
		keep = nil
	}
	changed := set[legacyExcludeLine]
	for _, l := range ExcludeLines {
		if !set[l] {
			keep = append(keep, l)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(strings.Join(keep, "\n")+"\n"), 0o644)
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

// AbortRebase undoes a rebase in progress; without one it does nothing.
func AbortRebase(ctx context.Context, dir string) {
	Run(ctx, dir, "rebase", "--abort")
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
	AbortRebase(context.WithoutCancel(ctx), dir)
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
