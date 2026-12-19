// Package lockfile keeps a second copy of a Diskyard process from running
// beside the first.
package lockfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// ErrHeld means another process holds the lock.
var ErrHeld = errors.New("already running")

// Acquire takes the lock at path and holds it until release is called or the
// process ends, however it ends: the kernel drops it, so a file left behind
// by a crash never blocks the next start. what names the process in the
// error. The file stays; removing it would let two processes lock two
// different files of the same name.
func Acquire(path, what string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	// The PID write truncates this inode. A second name would let that
	// overwrite another file, and reading a FIFO for the PID could hang.
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		f.Close()
		return nil, fmt.Errorf("stat lock %s: %w", path, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("lock %s must be a regular file with a single link", path)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		b, _ := io.ReadAll(io.LimitReader(f, 32))
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil {
			return nil, fmt.Errorf("%s is %w (pid %d, lock %s)", what, ErrHeld, pid, path)
		}
		return nil, fmt.Errorf("%s is %w (lock %s)", what, ErrHeld, path)
	}
	// The pid is only for the message above.
	if f.Truncate(0) == nil {
		_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	}
	return func() { _ = f.Close() }, nil
}
