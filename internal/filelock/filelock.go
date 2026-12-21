// Package filelock provides locks between processes, and between goroutines
// of one process, as flock(2) locks on small files. The kernel drops a lock
// when its holder exits, however it exits, so a crash never leaves one stuck.
package filelock

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	pollInterval = 50 * time.Millisecond
	// quietWait is how long to wait before mentioning it.
	quietWait = time.Second
)

// BusyError is returned when a lock wasn't released in time.
type BusyError struct {
	Holder string // who has it, as given to their Acquire, with their PID
}

func (e *BusyError) Error() string { return "locked by " + e.Holder }

// Acquire takes the lock at path, waiting up to timeout for another holder.
// holder says what the lock is taken for, for others to report. onWait, if
// not nil, is called once with the current holder if the wait isn't brief.
//
// The lock file exists only while the lock is held (or after a crash, when it
// is reused), so callers needn't clean up. Locks aren't reentrant: acquiring
// one twice waits for itself.
func Acquire(path, holder string, timeout time.Duration, onWait func(holder string)) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("failed to create lock directory: %w", err)
	}
	began := time.Now()
	for {
		f, current, err := try(path)
		if err != nil {
			return nil, fmt.Errorf("failed to lock %s: %w", path, err)
		}
		if f != nil {
			// Only informative, so a failure doesn't matter
			_ = f.Truncate(0)
			_, _ = f.WriteAt(fmt.Appendf(nil, "%s (PID %d)", holder, os.Getpid()), 0)
			return func() {
				// Removed while still locked, so nobody can have locked
				// this file since; waiters notice it has gone (see try)
				_ = os.Remove(path)
				_ = f.Close()
			}, nil
		}
		waited := time.Since(began)
		if waited >= timeout {
			return nil, &BusyError{Holder: current}
		}
		if onWait != nil && waited >= quietWait {
			onWait(current)
			onWait = nil
		}
		time.Sleep(pollInterval)
	}
}

// try makes one attempt, returning the locked file, or who has it.
func try(path string) (f *os.File, holder string, err error) {
	for {
		// Go opens files close-on-exec, so a hypervisor started while a lock
		// is held doesn't inherit it and keep it locked
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, "", err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			data, _ := io.ReadAll(io.LimitReader(f, 256))
			_ = f.Close()
			if holder = strings.TrimSpace(string(data)); holder == "" {
				holder = "another vmm process"
			}
			return nil, holder, nil
		}
		if err != nil {
			_ = f.Close()
			return nil, "", err
		}
		// The last holder may have removed the file between the open and the
		// lock, in which case someone else can lock a new one at this path
		mine, err1 := f.Stat()
		there, err2 := os.Lstat(path)
		if err1 == nil && err2 == nil && os.SameFile(mine, there) {
			return f, "", nil
		}
		_ = f.Close()
		if err1 != nil {
			return nil, "", err1
		}
		if err2 != nil && !errors.Is(err2, os.ErrNotExist) {
			return nil, "", err2
		}
	}
}
