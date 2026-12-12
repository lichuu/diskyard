package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func TestParseTrustedProxies(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    []netip.Prefix
		wantErr string
	}{
		{
			name: "empty",
			raw:  "",
			want: nil,
		},
		{
			name: "whitespace_only",
			raw:  "   \t  ",
			want: nil,
		},
		{
			name: "single_ipv4",
			raw:  "127.0.0.1",
			want: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		},
		{
			name: "single_ipv6",
			raw:  "::1",
			want: []netip.Prefix{netip.MustParsePrefix("::1/128")},
		},
		{
			name: "ipv4_mapped_ipv6",
			raw:  "::ffff:127.0.0.1",
			want: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		},
		{
			name: "single_cidr_ipv4",
			raw:  "10.0.0.0/8",
			want: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
		},
		{
			name: "cidr_masked_canonical",
			raw:  "10.1.2.3/8",
			want: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
		},
		{
			name: "single_cidr_ipv6",
			raw:  "fd00::/8",
			want: []netip.Prefix{netip.MustParsePrefix("fd00::/8")},
		},
		{
			name: "mixed_list_with_whitespace",
			raw:  " 127.0.0.1, ::1/128 , 10.0.0.0/8, 2001:db8::1 , fc00::/7 ",
			want: []netip.Prefix{
				netip.MustParsePrefix("127.0.0.1/32"),
				netip.MustParsePrefix("::1/128"),
				netip.MustParsePrefix("10.0.0.0/8"),
				netip.MustParsePrefix("2001:db8::1/128"),
				netip.MustParsePrefix("fc00::/7"),
			},
		},
		{
			name:    "invalid_entry",
			raw:     "not-an-ip",
			wantErr: "invalid trusted proxy",
		},
		{
			name:    "invalid_cidr_mask",
			raw:     "10.0.0.0/33",
			wantErr: "invalid trusted proxy",
		},
		{
			name:    "invalid_entry_in_list",
			raw:     "127.0.0.1, 999.999.999.999, 10.0.0.0/8",
			wantErr: "invalid trusted proxy",
		},
		{
			name:    "invalid_host_port",
			raw:     "127.0.0.1:8080",
			wantErr: "invalid trusted proxy",
		},
		{
			name:    "invalid_ipv6_zone",
			raw:     "fe80::1%eth0",
			wantErr: "IPv6 zone",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTrustedProxies(tc.raw)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil (prefixes=%v)", tc.wantErr, got)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

type recordedMountCall struct {
	mount    domain.RemoteMount
	password string
}

// recordingMockHost is the mock host plus a record of the mounts it was asked
// for. A mount can fail every time (failIDs), fail its first few tries like a
// server that is down for a while (failFirst), or never answer (hangIDs).
type recordingMockHost struct {
	*driver.MockHost
	mu        sync.Mutex
	calls     []recordedMountCall
	failIDs   map[string]error
	failFirst map[string]int
	hangIDs   map[string]bool
}

func (h *recordingMockHost) MountRemote(ctx context.Context, m domain.RemoteMount, password string) error {
	h.mu.Lock()
	h.calls = append(h.calls, recordedMountCall{mount: m, password: password})
	failErr := h.failIDs[m.ID]
	if failErr == nil && h.failFirst[m.ID] > 0 {
		h.failFirst[m.ID]--
		failErr = errors.New("mount failed: mount.nfs: Connection refused")
	}
	hang := h.hangIDs[m.ID]
	h.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	if failErr != nil {
		return failErr
	}
	return h.MockHost.MountRemote(ctx, m, password)
}

func (h *recordingMockHost) mountCallsFor(id string) int {
	n := 0
	for _, c := range h.mountCalls() {
		if c.mount.ID == id {
			n++
		}
	}
	return n
}

// captureLog collects what the server logs until the test ends.
func captureLog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	saved := log.Writer()
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(saved) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func linesWith(text string, words ...string) int {
	n := 0
	for _, line := range strings.Split(text, "\n") {
		all := true
		for _, w := range words {
			all = all && strings.Contains(line, w)
		}
		if all {
			n++
		}
	}
	return n
}

func storeWithRemoteMounts(t *testing.T, mounts ...domain.RemoteMount) *store.Store {
	t.Helper()
	st := openTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = st.Close() })
	for _, m := range mounts {
		if err := st.UpsertRemoteMount(context.Background(), m); err != nil {
			t.Fatalf("upsert %s: %v", m.ID, err)
		}
	}
	return st
}

var (
	downMount = domain.RemoteMount{ID: "rm-a-down", Name: "alpha-down", Protocol: "nfs", Source: "192.0.2.99:/srv/down", Mountpoint: "/mnt/remote/down"}
	upMount   = domain.RemoteMount{ID: "rm-b-up", Name: "beta-up", Protocol: "nfs", Source: "192.0.2.20:/srv/data", Mountpoint: "/mnt/remote/up"}
)

// A remote server that is down when the web service starts is tried again
// until it answers. The failure is logged once, not at every try.
func TestServeMountsARemoteFolderOnceItsServerIsBack(t *testing.T) {
	logged := captureLog(t)
	st := storeWithRemoteMounts(t, downMount, upMount)
	host := &recordingMockHost{MockHost: driver.NewMock(), failFirst: map[string]int{downMount.ID: 2}}
	ctx := context.Background()

	serveUntil(t, st, host, "the folder was never mounted after its server came back", func() bool {
		return host.IsMounted(ctx, downMount.Mountpoint) && host.IsMounted(ctx, upMount.Mountpoint)
	})
	if n := host.mountCallsFor(downMount.ID); n != 3 {
		t.Fatalf("expected 2 failed tries and the one that worked, got %d tries", n)
	}
	if n := host.mountCallsFor(upMount.ID); n != 1 {
		t.Fatalf("the folder whose server was up should be mounted once, got %d tries", n)
	}
	out := logged()
	if n := linesWith(out, "warn:", downMount.Name); n != 1 {
		t.Fatalf("expected the failure to be logged once for 2 failed tries, got %d lines:\n%s", n, out)
	}
	if linesWith(out, "mounted", downMount.Name)-linesWith(out, "warn:", downMount.Name) != 1 {
		t.Fatalf("expected one line saying the folder was mounted in the end:\n%s", out)
	}
}

// A server that never answers holds up neither the other mounts nor the web
// console, and stopping the server ends the wait.
func TestServeDoesNotWaitForARemoteServerThatNeverAnswers(t *testing.T) {
	captureLog(t)
	st := storeWithRemoteMounts(t, downMount, upMount)
	host := &recordingMockHost{MockHost: driver.NewMock(), hangIDs: map[string]bool{downMount.ID: true}}
	ctx := context.Background()

	serveUntil(t, st, host, "a remote server that never answers held up the other mount", func() bool {
		return host.IsMounted(ctx, upMount.Mountpoint)
	})
	if host.IsMounted(ctx, downMount.Mountpoint) {
		t.Fatal("the folder whose server never answers can't be mounted")
	}
}

func (h *recordingMockHost) mountCalls() []recordedMountCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedMountCall, len(h.calls))
	copy(out, h.calls)
	return out
}

func TestReconcileRemoteMounts(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "diskyard.db"), filepath.Join(tmp, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	smbMount := domain.RemoteMount{
		ID:         "rm-smb-1",
		Name:       "nas-smb",
		Protocol:   "smb",
		Source:     "//192.0.2.10/archive",
		Mountpoint: "/mnt/remote/nas-smb",
		Username:   "backup",
	}
	nfsMount := domain.RemoteMount{
		ID:         "rm-nfs-1",
		Name:       "nas-nfs",
		Protocol:   "nfs",
		Source:     "192.0.2.11:/srv/exports/media",
		Mountpoint: "/mnt/remote/nas-nfs",
	}
	alreadyMounted := domain.RemoteMount{
		ID:         "rm-mounted-1",
		Name:       "already-up",
		Protocol:   "smb",
		Source:     "//192.0.2.12/live",
		Mountpoint: "/mnt/remote/already-up",
		Username:   "alice",
	}

	for _, m := range []domain.RemoteMount{smbMount, nfsMount, alreadyMounted} {
		if err := st.UpsertRemoteMount(ctx, m); err != nil {
			t.Fatalf("upsert remote mount %s: %v", m.ID, err)
		}
	}
	if err := st.PutSecret(ctx, "remote_mount:"+smbMount.ID, []byte("s3cr3t-smb-pass")); err != nil {
		t.Fatalf("put secret: %v", err)
	}
	if err := st.PutSecret(ctx, "remote_mount:"+alreadyMounted.ID, []byte("unused-pass")); err != nil {
		t.Fatalf("put secret for already mounted: %v", err)
	}

	mock := driver.NewMock()
	// Pre-mount alreadyMounted directly on MockHost before startup reconciliation.
	if err := mock.MountRemote(ctx, alreadyMounted, "unused-pass"); err != nil {
		t.Fatalf("pre-mount: %v", err)
	}
	host := &recordingMockHost{MockHost: mock}

	if host.IsMounted(ctx, smbMount.Mountpoint) {
		t.Fatalf("expected %s to start unmounted", smbMount.Mountpoint)
	}
	if host.IsMounted(ctx, nfsMount.Mountpoint) {
		t.Fatalf("expected %s to start unmounted", nfsMount.Mountpoint)
	}
	if !host.IsMounted(ctx, alreadyMounted.Mountpoint) {
		t.Fatalf("expected %s to start mounted", alreadyMounted.Mountpoint)
	}

	reconcileRemoteMounts(ctx, st, host)

	if !host.IsMounted(ctx, smbMount.Mountpoint) {
		t.Fatalf("expected %s to be mounted after reconcile", smbMount.Mountpoint)
	}
	if !host.IsMounted(ctx, nfsMount.Mountpoint) {
		t.Fatalf("expected %s to be mounted after reconcile", nfsMount.Mountpoint)
	}
	if !host.IsMounted(ctx, alreadyMounted.Mountpoint) {
		t.Fatalf("expected %s to remain mounted after reconcile", alreadyMounted.Mountpoint)
	}

	calls := host.mountCalls()
	if len(calls) != 2 {
		t.Fatalf("expected exactly 2 MountRemote calls (skipping already-mounted), got %d: %+v", len(calls), calls)
	}
	byID := make(map[string]recordedMountCall, len(calls))
	for _, c := range calls {
		byID[c.mount.ID] = c
	}
	if c, ok := byID[smbMount.ID]; !ok {
		t.Fatalf("expected MountRemote call for %s", smbMount.ID)
	} else if c.password != "s3cr3t-smb-pass" {
		t.Fatalf("expected decrypted password %q for %s, got %q", "s3cr3t-smb-pass", smbMount.ID, c.password)
	}
	if c, ok := byID[nfsMount.ID]; !ok {
		t.Fatalf("expected MountRemote call for %s", nfsMount.ID)
	} else if c.password != "" {
		t.Fatalf("expected empty password for %s, got %q", nfsMount.ID, c.password)
	}
	if _, called := byID[alreadyMounted.ID]; called {
		t.Fatalf("already-mounted remote %s should not have been remounted", alreadyMounted.ID)
	}
}

func TestReconcileRemoteMountsContinuesAfterFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "diskyard.db"), filepath.Join(tmp, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	failingMount := domain.RemoteMount{
		ID:         "rm-a-fail",
		Name:       "alpha-offline",
		Protocol:   "smb",
		Source:     "//192.0.2.99/offline",
		Mountpoint: "/mnt/remote/offline",
	}
	healthyMount := domain.RemoteMount{
		ID:         "rm-b-ok",
		Name:       "beta-online",
		Protocol:   "nfs",
		Source:     "192.0.2.20:/srv/data",
		Mountpoint: "/mnt/remote/online",
	}
	for _, m := range []domain.RemoteMount{failingMount, healthyMount} {
		if err := st.UpsertRemoteMount(ctx, m); err != nil {
			t.Fatalf("upsert %s: %v", m.ID, err)
		}
	}

	host := &recordingMockHost{
		MockHost: driver.NewMock(),
		failIDs:  map[string]error{failingMount.ID: errors.New("host unreachable")},
	}

	// The failing mount is tried again until the server stops.
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		reconcileRemoteMounts(ctx, st, host)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !host.IsMounted(ctx, healthyMount.Mountpoint) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	mounted := host.IsMounted(ctx, healthyMount.Mountpoint)
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("reconciling did not stop with the server")
	}

	if host.IsMounted(ctx, failingMount.Mountpoint) {
		t.Fatalf("failing mount should remain unmounted")
	}
	if !mounted {
		t.Fatalf("healthy mount should still be mounted despite earlier failure")
	}
}
