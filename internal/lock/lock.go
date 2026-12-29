// Package lock implements the file locks in .runepost/locks/.
package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var ErrHeld = errors.New("lock is held")

type Info struct {
	PID       int       `json:"pid"`
	Host      string    `json:"host"`
	Started   time.Time `json:"started"`
	Heartbeat time.Time `json:"heartbeat"`
}

type Lock struct {
	path string
	stop chan struct{}
	done chan struct{}
	info Info
}

// Read returns the content of a lock file.
func Read(path string) (Info, error) {
	var i Info
	b, err := os.ReadFile(path)
	if err != nil {
		return i, err
	}
	return i, json.Unmarshal(b, &i)
}

var processStart = time.Now()

// Stale: no heartbeat for ttl, its pid is dead on this host, or it carries our
// own pid but predates this process. The last happens in a container, where a
// restarted runepost gets the same pid as the one that was killed.
func Stale(i Info, ttl time.Duration, now time.Time) bool {
	if now.Sub(i.Heartbeat) > ttl {
		return true
	}
	host, _ := os.Hostname()
	if i.Host == host && i.PID == os.Getpid() && i.Started.Before(processStart) {
		return true
	}
	if i.Host == host && i.PID > 0 && !alive(i.PID) {
		return true
	}
	return false
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Acquire creates dir/name.lock. A stale lock is cleared first; cleared
// reports that. A live lock returns ErrHeld. A heartbeat is written every
// ttl/3 until Release.
func Acquire(dir, name string, ttl time.Duration) (l *Lock, cleared bool, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false, err
	}
	path := filepath.Join(dir, name+".lock")
	for attempt := 0; attempt < 3; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			host, _ := os.Hostname()
			now := time.Now()
			l = &Lock{path: path, stop: make(chan struct{}), done: make(chan struct{}),
				info: Info{PID: os.Getpid(), Host: host, Started: now, Heartbeat: now}}
			b, _ := json.Marshal(l.info)
			_, werr := f.Write(b)
			f.Close()
			if werr != nil {
				os.Remove(path)
				return nil, cleared, werr
			}
			go l.beat(ttl / 3)
			return l, cleared, nil
		}
		if !os.IsExist(err) {
			return nil, cleared, err
		}
		info, rerr := Read(path)
		if rerr != nil && !os.IsNotExist(rerr) {
			// unreadable (half-written by another process): treat as held
			// unless the file is old
			if st, serr := os.Stat(path); serr == nil && time.Since(st.ModTime()) > ttl {
				os.Remove(path)
				cleared = true
				continue
			}
			return nil, cleared, ErrHeld
		}
		if os.IsNotExist(rerr) {
			continue
		}
		if !Stale(info, ttl, time.Now()) {
			return nil, cleared, ErrHeld
		}
		os.Remove(path)
		cleared = true
	}
	return nil, cleared, ErrHeld
}

func (l *Lock) beat(every time.Duration) {
	defer close(l.done)
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case now := <-t.C:
			l.info.Heartbeat = now
			b, _ := json.Marshal(l.info)
			tmp := l.path + ".tmp"
			if os.WriteFile(tmp, b, 0o644) == nil {
				os.Rename(tmp, l.path)
			}
		}
	}
}

// Release stops the heartbeat and removes the file.
func (l *Lock) Release() {
	if l == nil {
		return
	}
	select {
	case <-l.stop:
		return
	default:
	}
	close(l.stop)
	<-l.done
	os.Remove(l.path)
}

// Clear removes a lock file by hand (the unlock command).
func Clear(dir, name string) error {
	path := filepath.Join(dir, name+".lock")
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("no lock %s", name)
		}
		return err
	}
	return nil
}
