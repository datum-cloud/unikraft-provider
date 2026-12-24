package stateprojector

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A second projector waits until the first releases the lock. flock locks
// belong to an open file, so two opens in one process conflict the same way
// two processes do.
func TestLockKeepsSecondProjectorWaiting(t *testing.T) {
	lockPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { lockPollInterval = time.Second })
	path := filepath.Join(t.TempDir(), "vm-state.events.lock")

	release, err := acquireLock(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	acquired := make(chan func())
	go func() {
		r, err := acquireLock(context.Background(), path)
		if err != nil {
			t.Error(err)
			close(acquired)
			return
		}
		acquired <- r
	}()

	select {
	case <-acquired:
		t.Fatal("second projector took the lock while the first held it")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case r := <-acquired:
		if r != nil {
			r()
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second projector did not get the lock after the first released it")
	}
}

func TestLockWaitStopsWithContext(t *testing.T) {
	lockPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { lockPollInterval = time.Second })
	path := filepath.Join(t.TempDir(), "vm-state.events.lock")

	release, err := acquireLock(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := acquireLock(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting acquireLock returned %v, want the context's error", err)
	}
}
