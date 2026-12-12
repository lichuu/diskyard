package alerts_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// statusHost lets a test set what the root agent reports about Samba, NFS,
// generated files and mounts.
type statusHost struct {
	*driver.MockHost
	mu      sync.Mutex
	status  domain.HostStatus
	err     error
	mounted map[string]bool
	report  domain.StorageReport
}

func (h *statusHost) InspectStorage(_ context.Context) (domain.StorageReport, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.report, nil
}

func (h *statusHost) Status(_ context.Context, _ domain.SystemConfig, _ []domain.Share) (domain.HostStatus, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status, h.err
}

func (h *statusHost) IsMounted(_ context.Context, mp string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mounted[mp]
}

func (h *statusHost) set(f func(*statusHost)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f(h)
}

func TestServiceAndFileConditions(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	on, off := true, false
	healthy := domain.HostStatus{
		SMB:           domain.ServiceStatus{Name: "smbd", Installed: true, Active: true, BootEnabled: &on},
		NFS:           domain.ServiceStatus{Name: "nfs-server", Installed: true, Active: true, BootEnabled: &on},
		IncludeActive: true, InSync: true,
	}
	m := driver.NewMock()
	host := &statusHost{MockHost: m, status: healthy, mounted: map[string]bool{"/mnt/media": true}, report: healthyMockReport(m)}
	eng := alerts.NewEngine(st, host, nil)
	wh := newCaptureServer(t, http.StatusOK)
	_ = st.UpsertAlertRoute(ctx, domain.AlertRoute{ID: "w", Name: "w", Kind: "webhook", Enabled: true, Endpoint: wh.srv.URL, MinLevel: "warning"}, "")
	if _, err := st.UpsertShareDirect(ctx, domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: "public"}, NFS: domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "192.168.1.0/24", Squash: "root"}}}}); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertRemoteMount(ctx, domain.RemoteMount{ID: "m1", Name: "media", Protocol: "nfs", Source: "nas2:/media", Mountpoint: "/mnt/media"})

	keysAfterTwo := func() map[string]string {
		t.Helper()
		_, _ = eng.Evaluate(ctx)
		active, err := evalFlush(ctx, eng)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, a := range active {
			out[a.Key] = a.Level
		}
		return out
	}
	if got := keysAfterTwo(); len(got) != 0 {
		t.Fatalf("healthy host raised %v", got)
	}

	host.set(func(h *statusHost) {
		h.status.SMB.Active = false
		h.status.NFS.BootEnabled = &off
		h.status.IncludeActive = false
		h.status.InSync = false
		h.mounted["/mnt/media"] = false
	})
	got := keysAfterTwo()
	for k, lvl := range map[string]string{
		"service:samba:stopped": "critical", "service:nfs:disabled": "warning",
		"samba:include-missing": "critical", "files:drift": "warning", "remote:m1:down": "warning",
	} {
		if got[k] != lvl {
			t.Fatalf("want %s=%s, got %v", k, lvl, got)
		}
	}
	sent := 0
	for _, r := range wh.snapshot() {
		if strings.Contains(r.Body, "Samba") && strings.Contains(r.Body, "stopped") {
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("samba stopped delivered %d times: %+v", sent, wh.snapshot())
	}

	// The agent cannot be asked: nothing it reported is resolved.
	host.set(func(h *statusHost) { h.err = errors.New("agent socket: connection refused") })
	wh.reset()
	if got := keysAfterTwo(); len(got) != 5 {
		t.Fatalf("agent failure resolved alerts: %v", got)
	}
	for _, r := range wh.snapshot() {
		if strings.Contains(r.Body, "RESOLVED") {
			t.Fatalf("false resolve while the agent was down: %s", r.Body)
		}
	}

	host.set(func(h *statusHost) { h.err = nil; h.status = healthy; h.mounted["/mnt/media"] = true })
	wh.reset()
	if got := keysAfterTwo(); len(got) != 0 {
		t.Fatalf("not resolved after recovery: %v", got)
	}
	if n := len(wh.snapshot()); n != 5 {
		t.Fatalf("want 5 resolved notifications, got %d", n)
	}
}
