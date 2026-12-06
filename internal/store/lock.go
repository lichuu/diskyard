package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ErrBusy means another process held the lock for the whole wait.
var ErrBusy = errors.New("the state file is locked by another diskyard process")

// LockWait is how long Lock keeps trying before it gives up. A change runs a
// few commands, each with a 30-second ceiling, but normally finishes in well
// under a second; ten seconds covers that without leaving a person staring at
// a command that seems to hang.
var LockWait = 10 * time.Second

// lockRetry is the pause between attempts.
const lockRetry = 50 * time.Millisecond

// LockPath is the file Lock takes. It sits beside the state file so that every
// process using the same state file, the web server and any command line
// alike, agrees on it without configuration.
func (s *Store) LockPath() string { return s.Path + ".lock" }

// Lock takes an exclusive advisory lock that serialises changes between
// processes. Readers do not take it: Save replaces the file atomically, so a
// reader sees the old state or the new one.
//
// It tries without blocking and retries until ctx is done or LockWait has
// passed, then returns ErrBusy. Blocking in flock itself could not honour ctx.
// The lock file is never deleted: removing it while another process waits on
// the old inode would let two processes each believe they hold the lock.
func (s *Store) Lock(ctx context.Context) (unlock func(), err error) {
	path := s.LockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, LockWait)
	defer cancel()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Closing the descriptor releases the lock, even if the process
			// dies, so there is never a stale lock to clean up by hand.
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ErrBusy
		case <-time.After(lockRetry):
		}
	}
}

// TryLock takes the same lock as Lock without waiting: ok is false when
// another holder has it. The audit log uses it to rotate only when no change
// is running.
func (s *Store) TryLock() (unlock func(), ok bool, err error) {
	path := s.LockPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { _ = f.Close() }, true, nil
}
