package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Folder sizes are measured in the background: asking never waits, and the last known size stays while it's measured
// again.
func TestFolderSizeDoesntWait(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a"), make([]byte, 1<<20), 0o600)
	measureSlots <- struct{}{} // both slots busy: a big library is being measured
	measureSlots <- struct{}{}
	start := time.Now()
	if _, known := folderSize(dir); known {
		t.Error("known before it was measured")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("asking waited %s", took)
	}
	<-measureSlots
	<-measureSlots
	var n int64
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		var known bool
		if n, known = folderSize(dir); known {
			break
		}
	}
	if n < 1<<20 {
		t.Fatalf("size = %d", n)
	}
	forgetSizes()
	if again, known := folderSize(dir); !known || again != n {
		t.Errorf("while measuring again: %d %v, want the last size %d", again, known, n)
	}
}

// Moves get their own time limit (they were cut off after half an hour, like other jobs).
func TestJobLimits(t *testing.T) {
	var js jobs
	left := func(start func(func(context.Context, *job) error)) time.Duration {
		c := make(chan time.Duration, 1)
		start(func(ctx context.Context, _ *job) error { end, _ := ctx.Deadline(); c <- time.Until(end); return nil })
		return <-c
	}
	if d := left(func(f func(context.Context, *job) error) { js.start("install", f) }); d > 30*time.Minute {
		t.Errorf("an ordinary job may take %s", d)
	}
	if d := left(func(f func(context.Context, *job) error) { js.startFor("move", moveLimit, f) }); d < 24*time.Hour {
		t.Errorf("a move may only take %s", d)
	}
}

// The Storage page finds the move that's under way, whichever window started it.
func TestRunningMove(t *testing.T) {
	var js jobs
	hold := make(chan struct{})
	wait := func(context.Context, *job) error { <-hold; return nil }
	move := js.start("move Kiwix", wait)
	js.start("update cove", wait)
	if got := js.runningID("move "); got != move.id {
		t.Errorf("runningID = %q, want the move's %q", got, move.id)
	}
	close(hold)
	js.running.Wait()
	if got := js.runningID("move "); got != "" {
		t.Errorf("runningID = %q after it was done", got)
	}
}
