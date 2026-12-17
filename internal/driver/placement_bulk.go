package driver

// Backups, copies and parity runs against maintenance windows. While a
// window is held a placement folder is closed: empty and read-only through
// the rule's view, and through any pool over the disks it is on. A backup
// reading meanwhile would record the folder as empty, and a mirror in sync
// mode would delete it from the copy. So in diskyardd the two exclude each
// other: a window is not opened while such a run goes on (it is refused as
// busy, so a scheduled move is skipped and tries again next time), and such
// a run waits while a window is held.
//
// It works in this process only. Tools outside Diskyard (a backup or
// snapraid from cron) are not seen and see the folder empty meanwhile.

import (
	"context"
	"fmt"
	"io"
	"sync"
)

// bulkReadGate counts the bulk readers running and the windows held.
type bulkReadGate struct {
	mu      sync.Mutex
	readers int
	windows int
	// changed is closed, and forgotten, when a window ends.
	changed chan struct{}
}

var placementBulk = &bulkReadGate{}

// openWindow counts a window, or says false while a reader runs.
func (b *bulkReadGate) openWindow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.readers > 0 {
		return false
	}
	b.windows++
	return true
}

// closeWindow ends a window. One left by a crash of an earlier process was
// never counted here, so the count does not go below zero.
func (b *bulkReadGate) closeWindow() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.windows = max(0, b.windows-1)
	if b.windows == 0 && b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
}

// read waits while a window is held, saying so in log once, then counts a
// reader until done is called. Cancelling ctx stops the wait.
func (b *bulkReadGate) read(ctx context.Context, log io.Writer, what string) (done func(), err error) {
	said := false
	for {
		b.mu.Lock()
		if b.windows == 0 {
			b.readers++
			b.mu.Unlock()
			if said && log != nil {
				_, _ = fmt.Fprintf(log, "The folder is open again: the %s starts.\n", what)
			}
			var once sync.Once
			return func() {
				once.Do(func() {
					b.mu.Lock()
					b.readers--
					b.mu.Unlock()
				})
			}, nil
		}
		if b.changed == nil {
			b.changed = make(chan struct{})
		}
		changed := b.changed
		b.mu.Unlock()
		if !said && log != nil {
			_, _ = fmt.Fprintf(log, "Waiting: files are being moved in a placement folder, which is closed until they are, and the %s would find it empty.\n", what)
			said = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}
