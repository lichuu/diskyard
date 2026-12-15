package jobs

import (
	"context"
	"fmt"
	"io"
	"sync"
)

// storageLocks makes the storage jobs that work on the same pool or array
// take turns. The agent refuses a second operation on a busy pool, so a
// scrub whose time comes during a long parity sync would otherwise fail
// instead of running after it.
type storageLocks struct {
	mu   sync.Mutex
	held map[string]*storageHold
}

type storageHold struct {
	what string
	done chan struct{}
}

// storageKey names what a job works on. There is one SnapRAID array, whatever
// its jobs call it.
func storageKey(kind, pool string) string {
	if kind == "snapraid" {
		return kind
	}
	return kind + ":" + pool
}

// take waits until no other job works on key, then holds it until release
// is called.
func (l *storageLocks) take(ctx context.Context, key, what string, logOut io.Writer) (release func(), err error) {
	for {
		l.mu.Lock()
		h, busy := l.held[key]
		if !busy {
			if l.held == nil {
				l.held = map[string]*storageHold{}
			}
			h = &storageHold{what: what, done: make(chan struct{})}
			l.held[key] = h
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.held, key)
				l.mu.Unlock()
				close(h.done)
			}, nil
		}
		l.mu.Unlock()
		_, _ = fmt.Fprintf(logOut, "Waiting for the %s in progress to finish\n", h.what)
		select {
		case <-h.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
