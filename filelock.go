package main

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// withFileLock acquires an exclusive advisory lock at lockPath, retrying every
// 50ms until acquired or ctx is cancelled, then runs fn while holding the lock.
func withFileLock(ctx context.Context, lockPath string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(lockPath), privateDirMode); err != nil {
		return err
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, privateFileMode)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		if err = lockFile(lock); err == nil {
			break
		}
		if !isLockHeld(err) {
			return err
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	defer unlockFile(lock)
	return fn()
}
