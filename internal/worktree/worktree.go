// Package worktree hands out git worktrees: persistent ones that stay around
// and park on parking/<name>, and volatile ones that live for one step.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/runepost/agent/internal/gitx"
	"github.com/runepost/agent/internal/lock"
)

var ErrNoneFree = errors.New("no free worktree")

type Pool struct {
	Workdir       string
	Dir           string // repo.worktrees-dir, resolved
	Base          string
	ParkingPrefix string
	Persistent    []string
	Volatile      int
	LocksDir      string
	TTL           time.Duration
	SetupScript   string // optional, .runepost/worktree-setup.sh
}

type WT struct {
	Name       string
	Path       string
	Persistent bool
	Cleared    bool // a stale lock was cleared to get it
	lock       *lock.Lock
	pool       *Pool
}

func lockName(name string) string { return "worktree-" + name }

// Claim locks a free worktree of the kind and checks out branch in it,
// creating the branch from the base branch when it does not exist yet.
func (p *Pool) Claim(ctx context.Context, persistent bool, taskID, branch string) (*WT, error) {
	var names []string
	if persistent {
		names = p.Persistent
	} else {
		for i := 1; i <= p.Volatile; i++ {
			names = append(names, "vol-"+strconv.Itoa(i))
		}
	}
	var lastErr error
	for i, name := range names {
		l, cleared, err := lock.Acquire(p.LocksDir, lockName(name), p.TTL)
		if err != nil {
			continue // held
		}
		wt := &WT{Name: name, Path: filepath.Join(p.Dir, name), Persistent: persistent, Cleared: cleared, lock: l, pool: p}
		slot := i
		if !persistent {
			slot += len(p.Persistent)
		}
		if err := p.prepare(ctx, wt, taskID, branch, 3000+slot); err != nil {
			l.Release()
			lastErr = err
			continue
		}
		return wt, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNoneFree
}

func (p *Pool) prepare(ctx context.Context, wt *WT, taskID, branch string, port int) error {
	repo := p.Workdir
	base := gitx.BaseRef(ctx, repo, p.Base)
	exists := false
	if _, err := os.Stat(filepath.Join(wt.Path, ".git")); err == nil {
		exists = true
	}
	if err := os.MkdirAll(p.Dir, 0o755); err != nil {
		return err
	}
	created := false
	if wt.Persistent {
		park := p.ParkingPrefix + wt.Name
		if !exists {
			if gitx.BranchExists(ctx, repo, park) {
				if _, err := gitx.Run(ctx, repo, "worktree", "add", wt.Path, park); err != nil {
					return err
				}
			} else if _, err := gitx.Run(ctx, repo, "worktree", "add", "-b", park, wt.Path, base); err != nil {
				return err
			}
			created = true
		}
		if dirty, err := gitx.Dirty(ctx, wt.Path); err != nil || dirty {
			return fmt.Errorf("worktree %s is dirty, clean it up first", wt.Name)
		}
		if gitx.BranchExists(ctx, repo, branch) {
			if _, err := gitx.Run(ctx, wt.Path, "switch", branch); err != nil {
				return err
			}
		} else if _, err := gitx.Run(ctx, wt.Path, "switch", "-c", branch, base); err != nil {
			return err
		}
	} else {
		if exists {
			// leftover of a crash: reuse only if clean
			if _, err := gitx.Run(ctx, repo, "worktree", "remove", wt.Path); err != nil {
				return fmt.Errorf("leftover worktree %s: %w", wt.Name, err)
			}
		}
		if gitx.BranchExists(ctx, repo, branch) {
			if _, err := gitx.Run(ctx, repo, "worktree", "add", wt.Path, branch); err != nil {
				return err
			}
		} else if _, err := gitx.Run(ctx, repo, "worktree", "add", "-b", branch, wt.Path, base); err != nil {
			return err
		}
		created = true
	}
	if created {
		return p.setup(ctx, wt, taskID, branch, port)
	}
	return nil
}

// setup runs worktree-setup.sh: for every fresh volatile worktree, once for
// a persistent one.
func (p *Pool) setup(ctx context.Context, wt *WT, taskID, branch string, port int) error {
	if p.SetupScript == "" {
		return nil
	}
	if _, err := os.Stat(p.SetupScript); err != nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, "sh", p.SetupScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // see gitx.Run
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = wt.Path
	cmd.Env = append(os.Environ(), "WORKTREE_PATH="+wt.Path, "TASK_BRANCH="+branch, "TASK_ID="+taskID, "PORT="+strconv.Itoa(port))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("worktree-setup.sh: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ErrDirty means the worktree could not be released cleanly. It is kept
// (and its lock released) so the user can look at it.
var ErrDirty = errors.New("worktree is dirty")

// Release parks a persistent worktree or removes a volatile one, then frees
// its lock. The branch and its commits stay.
func (wt *WT) Release(ctx context.Context) error {
	defer wt.lock.Release()
	p := wt.pool
	if dirty, err := gitx.Dirty(ctx, wt.Path); err == nil && dirty {
		return fmt.Errorf("%w: %s", ErrDirty, wt.Path)
	}
	if wt.Persistent {
		_, err := gitx.Run(ctx, wt.Path, "switch", p.ParkingPrefix+wt.Name)
		return err
	}
	_, err := gitx.Run(ctx, p.Workdir, "worktree", "remove", wt.Path)
	return err
}
