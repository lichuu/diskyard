package web

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

type countingHost struct {
	driver.Host
	calls atomic.Int64
}

func (h *countingHost) InspectStorage(context.Context) (domain.StorageReport, error) {
	n := h.calls.Add(1)
	return domain.StorageReport{Problems: []string{time.Duration(n).String()}}, nil
}

// A page asks for the storage report several times over; only the first
// waits for the disks, and a storage change makes the next one look again.
func TestStorageReportIsRememberedUntilStorageChanges(t *testing.T) {
	inner := &countingHost{}
	events := NewEventBroker()
	host := CacheStorageReports(t.Context(), inner, events).(*storageCachingHost)
	var clock atomic.Int64
	clock.Store(1000)
	host.now = func() time.Time { return time.Unix(clock.Load(), 0) }
	ctx := context.Background()

	for range 3 {
		if _, err := host.InspectStorage(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := inner.calls.Load(); n != 1 {
		t.Fatalf("three requests looked at the disks %d times, want 1", n)
	}

	events.Publish("shares")
	host.InspectStorage(ctx)
	if n := inner.calls.Load(); n != 1 {
		t.Fatalf("an unrelated event made it look again (%d)", n)
	}
	events.Publish("storage")
	rep, _ := host.InspectStorage(ctx)
	if n := inner.calls.Load(); n != 2 || rep.Problems[0] != "2ns" {
		t.Fatalf("after a storage change: %d looks, report %v; want a second, fresh look", n, rep.Problems)
	}

	// Older than fresh: the old report is handed out at once and a new one
	// is read behind it.
	clock.Add(int64((storageFreshFor + time.Second) / time.Second))
	rep, _ = host.InspectStorage(ctx)
	if rep.Problems[0] != "2ns" {
		t.Fatalf("a stale report must be served without waiting, got %v", rep.Problems)
	}
	deadline := time.Now().Add(2 * time.Second)
	for inner.calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if inner.calls.Load() != 3 {
		t.Fatal("no fresh report was read behind the stale one")
	}

	// Too old to show at all: wait for a fresh one.
	clock.Add(int64((storageStaleFor + time.Minute) / time.Second))
	before := inner.calls.Load()
	rep, _ = host.InspectStorage(ctx)
	if inner.calls.Load() != before+1 || rep.Problems[0] != time.Duration(before+1).String() {
		t.Fatalf("a report past its keep time was served: %v", rep.Problems)
	}
}

type pendingRefreshHost struct {
	driver.Host
	started chan context.Context
	release chan struct{}
}

func (h pendingRefreshHost) InspectStorage(ctx context.Context) (domain.StorageReport, error) {
	h.started <- ctx
	select {
	case <-ctx.Done():
	case <-h.release:
	}
	return domain.StorageReport{}, ctx.Err()
}

func TestStorageRefreshEndsWithServer(t *testing.T) {
	lifetime, stop := context.WithCancel(t.Context())
	defer stop()
	inner := pendingRefreshHost{started: make(chan context.Context, 1), release: make(chan struct{})}
	defer close(inner.release)
	host := CacheStorageReports(lifetime, inner, nil).(*storageCachingHost)
	host.at = time.Now().Add(-storageFreshFor - time.Second)
	request, finish := context.WithCancel(lifetime)
	defer finish()
	if _, err := host.InspectStorage(request); err != nil {
		t.Fatal(err)
	}
	select {
	case refresh := <-inner.started:
		finish()
		if refresh.Err() != nil {
			t.Fatal("request ending canceled shared refresh")
		}
		stop()
		select {
		case <-refresh.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("storage refresh outlived the server")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not start")
	}
}
