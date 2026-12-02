//go:build !windows

package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrUpdateLocked is returned when another process already holds update.lock.
var ErrUpdateLocked = errors.New("update lock already held by another process")

// UpdateLock represents an acquired exclusive file lock in the state directory.
type UpdateLock struct {
	file *os.File
}

// AcquireUpdateLock attempts a non-blocking exclusive lock on <stateDir>/update.lock.
func AcquireUpdateLock(stateDir string) (*UpdateLock, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir for lock: %w", err)
	}
	lockPath := filepath.Join(stateDir, "update.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrUpdateLocked
		}
		return nil, fmt.Errorf("flock %s: %w", lockPath, err)
	}
	return &UpdateLock{file: f}, nil
}

// Release unlocks and closes the lock file.
func (l *UpdateLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}
