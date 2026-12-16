//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// Backups and windows exclude each other.
func TestGateAndBulkReadersExcludeEachOther(t *testing.T) {
	g, host, _ := newTestGate(t)
	done, err := placementBulk.read(context.Background(), nil, "backup")
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.acquire(context.Background(), gateTarget(), gateApproval())
	var r *PlacementGateRefusal
	if !errors.As(err, &r) || !r.Busy || r.Changed || len(host.calls) != 0 || !strings.Contains(err.Error(), "backup") {
		t.Fatalf("got %v with steps %v", err, host.calls)
	}
	done()
	done() // twice is harmless

	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var log bytes.Buffer
	if _, err := placementBulk.read(ctx, &log, "backup"); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(log.String(), "Waiting") {
		t.Fatalf("a backup during a window: %v, log %q", err, log.String())
	}

	started := make(chan error, 1)
	go func() {
		done, err := placementBulk.read(context.Background(), io.Discard, "backup")
		if err == nil {
			done()
		}
		started <- err
	}()
	select {
	case err := <-started:
		t.Fatalf("the backup started while the window was held: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if err := held.release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the backup did not start after the window ended")
	}
}

// A window whose access could not be put back keeps backups waiting.
func TestFailedRestoreKeepsBackupsWaiting(t *testing.T) {
	g, host, _ := newTestGate(t)
	host.fail["syncfs"] = errors.New("I/O error")
	host.fail["set-open"] = errors.New("control file busy")
	if _, err := g.acquire(context.Background(), gateTarget(), gateApproval()); err == nil {
		t.Fatal("want a refusal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := placementBulk.read(ctx, nil, "backup"); err == nil {
		t.Fatal("a backup started while the folder was still closed")
	}
	delete(host.fail, "set-open")
	placementGateMu.Lock()
	err := g.reconcile(context.Background())
	placementGateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	done, err := placementBulk.read(context.Background(), nil, "backup")
	if err != nil {
		t.Fatal(err)
	}
	done()
}
