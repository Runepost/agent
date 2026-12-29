package lock

import (
	"os"
	"testing"
	"time"
)

func TestLeftoverLockWithOurOwnPIDIsStale(t *testing.T) {
	host, _ := os.Hostname()
	i := Info{PID: os.Getpid(), Host: host, Started: processStart.Add(-time.Second), Heartbeat: time.Now()}
	if !Stale(i, time.Hour, time.Now()) {
		t.Fatal("a lock from before this process must be stale")
	}
	i.Started = time.Now()
	if Stale(i, time.Hour, time.Now()) {
		t.Fatal("our own lock must be live")
	}
}
