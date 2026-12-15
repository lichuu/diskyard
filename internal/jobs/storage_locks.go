package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"diskyard/internal/domain"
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

// storageBusyRetry is how often a storage job whose pool or array is busy
// looks again.
var storageBusyRetry = 30 * time.Second

// whenFree runs attempt, which plans and carries out a job's storage work,
// and while the agent refuses it because the storage is busy, waits and runs
// it again. storageLocks only knows the jobs; this covers work started by
// hand, from the command line, by another tool, or kept running by the agent
// across a restart. Each attempt makes a fresh plan: one made before the
// wait may no longer fit the machine. Any other refusal ends the run at once.
func whenFree(ctx context.Context, logOut io.Writer, attempt func(logOut io.Writer) error) error {
	told := false
	for {
		// An attempt's output is held until it is known not to be a busy
		// refusal, so the log says once what the job waits for.
		var out bytes.Buffer
		err := attempt(&out)
		if !errors.Is(err, domain.ErrStorageBusy) || ctx.Err() != nil {
			_, _ = out.WriteTo(logOut)
			return err
		}
		if !told {
			_, _ = fmt.Fprintf(logOut, "Waiting until it is free: %v\n", err)
			told = true
		}
		t := time.NewTimer(storageBusyRetry)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}
