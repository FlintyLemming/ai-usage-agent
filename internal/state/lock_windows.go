//go:build windows

package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// ErrUpdateLocked is returned when another process already holds update.lock.
var ErrUpdateLocked = errors.New("update lock already held by another process")

var (
	modkernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modkernel32.NewProc("LockFileEx")
	procUnlockFileEx = modkernel32.NewProc("UnlockFileEx")
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
)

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
	var ol syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		uintptr(f.Fd()),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		_ = f.Close()
		// ERROR_LOCK_VIOLATION (33) or ERROR_SHARING_VIOLATION (32)
		if errno, ok := callErr.(syscall.Errno); ok && (errno == 33 || errno == 32) {
			return nil, ErrUpdateLocked
		}
		return nil, fmt.Errorf("lock %s: %w", lockPath, callErr)
	}
	return &UpdateLock{file: f}, nil
}

// Release unlocks and closes the lock file.
func (l *UpdateLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	var ol syscall.Overlapped
	_, _, _ = procUnlockFileEx.Call(
		uintptr(l.file.Fd()),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	err := l.file.Close()
	l.file = nil
	return err
}
