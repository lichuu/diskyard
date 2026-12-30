package driver

// Backups, copies and parity runs against maintenance windows. While a
// window is held a placement folder is closed: empty and read-only through
// the rule's view, and through any pool over the disks it is on. A backup
// reading meanwhile would record the folder as empty, and a mirror in sync
// mode would delete it from the copy. So in diskyardd the two exclude each
// other: a window is not opened while such a run goes on (it is refused as
// busy, so a scheduled move is skipped and tries again next time), and such
// a run waits while a window is held. When a folder could not be opened again
// the run fails and says so, after one more try to open it: nothing says when
// the wait would end.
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
	// left says, by state directory, why the folder of a window that ended
	// is still closed.
	left map[string]error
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

// closeWindow ends a window openWindow counted. err is why its folder, closed
// for the agent whose state directory is dir, could not be opened again.
func (b *bulkReadGate) closeWindow(dir string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.windows--
	if err != nil {
		b.leave(dir, err)
	}
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
}

// setLeft says whether the window whose record is in dir, which no process
// holds, could be put back; nil also when there is none.
func (b *bulkReadGate) setLeft(dir string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.leave(dir, err)
}

func (b *bulkReadGate) leave(dir string, err error) {
	if err == nil {
		delete(b.left, dir)
		return
	}
	if b.left == nil {
		b.left = map[string]error{}
	}
	b.left[dir] = err
}

// stillClosed is why a folder is closed that no window holds, or nil.
func (b *bulkReadGate) stillClosed() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, err := range b.left {
		return err
	}
	return nil
}

// read waits while a window is held, saying so in log once, then counts a
// reader until done is called. Cancelling ctx stops the wait. It fails when a
// folder stayed closed.
func (b *bulkReadGate) read(ctx context.Context, log io.Writer, what string) (done func(), err error) {
	said := false
	for {
		if err := b.stillClosed(); err != nil {
			return nil, fmt.Errorf("a placement folder is still closed, and the %s would find it empty: %w", what, err)
		}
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
