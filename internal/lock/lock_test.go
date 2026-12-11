package lock

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireReleaseAndHeld(t *testing.T) {
	dir := t.TempDir()
	l, cleared, err := Acquire(dir, "task-CU-1", time.Minute)
	if err != nil || cleared {
		t.Fatal(err, cleared)
	}
	if _, _, err := Acquire(dir, "task-CU-1", time.Minute); err != ErrHeld {
		t.Fatalf("second acquire = %v", err)
	}
	l.Release()
	l.Release() // idempotent
	l2, _, err := Acquire(dir, "task-CU-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	l2.Release()
}

func TestStaleLocksAreCleared(t *testing.T) {
	dir := t.TempDir()
	host, _ := os.Hostname()
	// old heartbeat
	old := Info{PID: os.Getpid(), Host: host, Heartbeat: time.Now().Add(-time.Hour)}
	b, _ := json.Marshal(old)
	os.WriteFile(filepath.Join(dir, "a.lock"), b, 0o644)
	l, cleared, err := Acquire(dir, "a", time.Minute)
	if err != nil || !cleared {
		t.Fatalf("old heartbeat: %v %v", err, cleared)
	}
	l.Release()
	// dead pid on this host, fresh heartbeat
	dead := Info{PID: 2147483646, Host: host, Heartbeat: time.Now()}
	b, _ = json.Marshal(dead)
	os.WriteFile(filepath.Join(dir, "b.lock"), b, 0o644)
	l, cleared, err = Acquire(dir, "b", time.Hour)
	if err != nil || !cleared {
		t.Fatalf("dead pid: %v %v", err, cleared)
	}
	l.Release()
	// another host with a fresh heartbeat is not stale
	other := Info{PID: 1, Host: "elsewhere", Heartbeat: time.Now()}
	b, _ = json.Marshal(other)
	os.WriteFile(filepath.Join(dir, "c.lock"), b, 0o644)
	if _, _, err := Acquire(dir, "c", time.Hour); err != ErrHeld {
		t.Fatalf("live remote lock: %v", err)
	}
}

func TestHeartbeatAdvances(t *testing.T) {
	dir := t.TempDir()
	l, _, _ := Acquire(dir, "h", 90*time.Millisecond)
	defer l.Release()
	first, _ := Read(filepath.Join(dir, "h.lock"))
	time.Sleep(150 * time.Millisecond)
	next, err := Read(filepath.Join(dir, "h.lock"))
	if err != nil || !next.Heartbeat.After(first.Heartbeat) {
		t.Fatalf("heartbeat did not advance: %v %v", first.Heartbeat, next.Heartbeat)
	}
}

func TestClear(t *testing.T) {
	dir := t.TempDir()
	l, _, _ := Acquire(dir, "x", time.Minute)
	defer l.Release()
	if err := Clear(dir, "x"); err != nil {
		t.Fatal(err)
	}
	if err := Clear(dir, "x"); err == nil {
		t.Fatal("clearing a missing lock should fail")
	}
}
