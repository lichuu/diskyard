package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// shareRecorder is the mock host plus a record of the share list it was last
// left serving. It can die right after an apply, the way the process does
// when it is killed between the host apply and the database commit, and it
// can be unreachable for its first applies, like an agent that is not up yet.
type shareRecorder struct {
	*driver.MockHost
	mu         sync.Mutex
	serving    string
	applies    int
	refused    int
	dieAfter   bool
	refuseNext int
}

var errKilled = errors.New("killed after the host apply, before the commit")

func (h *shareRecorder) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refuseNext > 0 {
		h.refuseNext--
		h.refused++
		return domain.ApplyResult{}, errors.New("dial unix /run/diskyard/agent.sock: connect: no such file or directory")
	}
	res, err := h.MockHost.ApplyShares(ctx, cfg, shares)
	if err != nil {
		return res, err
	}
	h.serving = sharesJSON(shares)
	h.applies++
	if h.dieAfter {
		h.dieAfter = false
		panic(errKilled)
	}
	return res, nil
}

func (h *shareRecorder) state() (serving string, applies, refused int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.serving, h.applies, h.refused
}

func sharesJSON(shares []domain.Share) string {
	if shares == nil {
		shares = []domain.Share{}
	}
	raw, _ := json.Marshal(shares)
	return string(raw)
}

func openTestStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return st
}

func databaseShares(t *testing.T, st *store.Store) string {
	t.Helper()
	shares, err := st.ListShares(context.Background())
	if err != nil {
		t.Fatalf("list shares: %v", err)
	}
	return sharesJSON(shares)
}

// serveUntil starts the web server the way `diskyard serve` does, waits until
// the server is listening and done reports true, and stops the server again.
func serveUntil(t *testing.T, st *store.Store, host driver.Host, what string, done func() bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate listen address: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan error, 1)
	go func() { exited <- runServer(ctx, st, host, serveSettings{ListenAddr: addr}, "mock", nil) }()

	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()

	client := http.Client{Timeout: time.Second}
	listening := false
	ok := false
wait:
	for {
		if !listening {
			if resp, err := client.Get("http://" + addr + "/api/health"); err == nil {
				_ = resp.Body.Close()
				listening = resp.StatusCode == http.StatusOK
			}
		}
		ok = done()
		if listening && ok {
			break
		}
		select {
		case err := <-exited:
			if err != nil {
				t.Fatalf("server exited early with: %v", err)
			}
			t.Fatal("server exited early")
		case <-deadline.C:
			break wait
		case <-tick.C:
		}
	}
	cancel()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("server exited with: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("server did not stop")
	}
	if !listening {
		t.Fatalf("10s after the server started: server did not start listening on %s", addr)
	}
	if !ok {
		t.Fatalf("10s after the server started: %s", what)
	}
}

var privateDocs = domain.Share{
	Name: "documents", Path: "/srv/documents",
	SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}},
}

// crashedEdit leaves the host serving "documents" to guests while the
// database still says it is private: the share edit was applied to the host
// and the process died before the commit. It returns the store as the next
// process finds it.
func crashedEdit(t *testing.T, dir string, host *shareRecorder) *store.Store {
	t.Helper()
	ctx := context.Background()
	st := openTestStore(t, dir)
	saved, _, err := st.SaveShare(ctx, host, privateDocs, true)
	if err != nil {
		t.Fatalf("create share: %v", err)
	}
	public := saved
	public.SMB = domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}
	host.mu.Lock()
	host.dieAfter = true
	host.mu.Unlock()
	func() {
		defer func() {
			if r := recover(); r != errKilled {
				t.Fatalf("expected the edit to die after the host apply, got %v", r)
			}
		}()
		_, _, _ = st.SaveShare(ctx, host, public, false)
	}()
	_ = st.Close()

	st = openTestStore(t, dir)
	t.Cleanup(func() { _ = st.Close() })
	db := databaseShares(t, st)
	serving, _, _ := host.state()
	if db == serving {
		t.Fatalf("the crash should have left the host and the database apart, both have %s", db)
	}
	var onHost []domain.Share
	_ = json.Unmarshal([]byte(serving), &onHost)
	if len(onHost) != 1 || onHost[0].SMB.Access != domain.AccessPublic {
		t.Fatalf("expected the host to be left serving documents to guests, it serves %s", serving)
	}
	if shares, _ := st.ListShares(ctx); len(shares) != 1 || shares[0].SMB.Access != domain.AccessPrivate {
		t.Fatalf("expected the database to still say documents is private, it says %s", db)
	}
	return st
}

func TestServeBringsTheHostBackInLineWithTheDatabaseAfterACrash(t *testing.T) {
	host := &shareRecorder{MockHost: driver.NewMock()}
	st := crashedEdit(t, t.TempDir(), host)
	want := databaseShares(t, st)

	serveUntil(t, st, host, "the host still serves a share list the database never recorded", func() bool {
		serving, _, _ := host.state()
		return serving == want
	})
	if got := databaseShares(t, st); got != want {
		t.Fatalf("reconciling changed the database:\n was %s\n now %s", want, got)
	}
}

// The web unit can start before the agent's socket is there. The first try
// fails; the host must still end up in line with the database.
func TestServeKeepsTryingWhileTheAgentIsNotUpYet(t *testing.T) {
	host := &shareRecorder{MockHost: driver.NewMock()}
	st := crashedEdit(t, t.TempDir(), host)
	want := databaseShares(t, st)
	host.mu.Lock()
	host.refuseNext = 2
	host.mu.Unlock()

	serveUntil(t, st, host, "the host was never brought in line after the agent came up", func() bool {
		serving, _, _ := host.state()
		return serving == want
	})
	if _, _, refused := host.state(); refused != 2 {
		t.Fatalf("expected 2 refused attempts before the one that worked, got %d", refused)
	}
}

// A first start has no shares: one apply of an empty list, which on Linux
// writes nothing (see TestApplySharesWithNoSharesWritesNothing in driver).
func TestServeOnAFirstStartAppliesAnEmptyShareList(t *testing.T) {
	host := &shareRecorder{MockHost: driver.NewMock()}
	st := openTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = st.Close() })

	serveUntil(t, st, host, "the empty share list was never applied", func() bool {
		_, applies, _ := host.state()
		return applies > 0
	})
	time.Sleep(50 * time.Millisecond)
	if serving, applies, _ := host.state(); applies != 1 || serving != "[]" {
		t.Fatalf("expected exactly one apply of no shares, got %d applies, serving %s", applies, serving)
	}
}
