package main

import (
	"syscall"
	"testing"
	"time"
)

func TestRunWithoutSetupFails(t *testing.T) {
	if err := cmdRun(t.TempDir(), false); err == nil {
		t.Fatal("want an error")
	}
}

func TestWatchWithoutSetupKeepsRunningUntilStopped(t *testing.T) {
	old := setupRetry
	setupRetry = 10 * time.Millisecond
	t.Cleanup(func() { setupRetry = old })
	done := make(chan error, 1)
	dir := t.TempDir()
	go func() { done <- cmdRun(dir, true) }()
	select {
	case err := <-done:
		t.Fatalf("run --watch exited: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop on SIGTERM")
	}
}
