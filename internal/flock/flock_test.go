package flock

import (
	"path/filepath"
	"testing"
	"time"
)

func TestWaitExclusiveGivesUpAtTheDeadlineAndTakesTheLockOnceFreed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	held, acquired, err := TryExclusive(path)
	if err != nil || !acquired {
		t.Fatalf("held acquired=%v err=%v", acquired, err)
	}
	started := time.Now()
	lock, acquired, err := WaitExclusive(path, started.Add(30*time.Millisecond), 5*time.Millisecond)
	if err != nil || acquired || lock != nil {
		t.Fatalf("contended wait: lock=%v acquired=%v err=%v", lock, acquired, err)
	}
	if waited := time.Since(started); waited < 30*time.Millisecond {
		t.Fatalf("returned after %s, before the deadline", waited)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	lock, acquired, err = WaitExclusive(path, time.Now().Add(time.Second), 5*time.Millisecond)
	if err != nil || !acquired {
		t.Fatalf("free wait: acquired=%v err=%v", acquired, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTryExclusiveIsProcessShared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "lock")
	first, acquired, err := TryExclusive(path)
	if err != nil || !acquired {
		t.Fatalf("first acquired=%v err=%v", acquired, err)
	}
	defer first.Close()

	second, acquired, err := TryExclusive(path)
	if err != nil || acquired || second != nil {
		t.Fatalf("second=%v acquired=%v err=%v", second, acquired, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, acquired, err := TryExclusive(path)
	if err != nil || !acquired {
		t.Fatalf("third acquired=%v err=%v", acquired, err)
	}
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
}
