package helpers

import (
	"os"
	"syscall"
	"testing"
	"time"
)

func TestAGYContextSnapshotPriority(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	const id, staged = "agy-priority", "agy-official"
	official := ContextUsage{Percent: 42, UsedTokens: 42000, WindowSize: 100000, Official: true}
	estimate := ContextUsage{Percent: 17.7, UsedTokens: 17700, WindowSize: 100000}
	since := time.Now()
	if err := WriteContextSnapshot(staged, "agy", official); err != nil {
		t.Fatal(err)
	}
	path, _ := contextSnapshotPath(id)
	stagedPath, _ := contextSnapshotPath(staged)
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	estimateDone := make(chan error, 1)
	go func() { estimateDone <- WriteAGYContextEstimate(id, estimate, since) }()
	select {
	case err := <-estimateDone:
		t.Fatalf("estimate completed while the official writer held the lock: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	// Publish the staged official snapshot before releasing the writer's lock.
	if err := os.Rename(stagedPath, path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := <-estimateDone; err != nil {
		t.Fatal(err)
	}
	if got, ok := ReadContextSnapshot(id); !ok || got != official {
		t.Fatalf("snapshot after competing writers = %+v, %v; want %+v", got, ok, official)
	}
}
