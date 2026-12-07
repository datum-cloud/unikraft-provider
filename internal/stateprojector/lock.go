// This file makes sure only one projector on a node reads the events file
// and writes the checkpoint and the usage output. A rollout can start a new
// projector before the old one has stopped, for example when the projector
// moves between pods, and two of them would bill the same events twice.

package stateprojector

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"syscall"
	"time"
)

// lockPollInterval is how often a waiting projector retries the lock.
var lockPollInterval = time.Second

// acquireLock takes an exclusive flock on path, waiting for as long as
// another process holds it or until ctx is done. The lock is released when
// the returned func is called or the process exits, however it exits, so a
// crashed projector never leaves it held. Both projectors mount the same
// hostPath, so they lock the same file.
func acquireLock(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	start := time.Now()
	var lastLog time.Time
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			log.Printf("lock acquired path=%s waited=%s", path, time.Since(start).Round(time.Second))
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if time.Since(lastLog) >= 30*time.Second {
			log.Printf("lock waiting path=%s waited=%s (another state-projector on this node holds it)",
				path, time.Since(start).Round(time.Second))
			lastLog = time.Now()
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(lockPollInterval):
		}
	}
}
