package jobs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func reportStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestPostReport(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r }))
	defer srv.Close()
	ctx := context.Background()

	if err := postReport(ctx, jobReport{Type: reportGatus, URL: srv.URL + "/api/x/external"}, "tok", false, "disk & pool gone", 90*time.Second); err != nil {
		t.Fatal(err)
	}
	q := got.URL.Query()
	if got.Method != "POST" || got.URL.Path != "/api/x/external" || q.Get("success") != "false" || q.Get("duration") != "90s" ||
		q.Get("error") != "disk & pool gone" || got.Header.Get("Authorization") != "Bearer tok" {
		t.Fatalf("gatus report: %s %v", got.URL, got.Header)
	}
	if err := postReport(ctx, jobReport{Type: reportHealthchecks, URL: srv.URL + "/uuid"}, "", false, "x", 0); err != nil || got.URL.Path != "/uuid/fail" {
		t.Fatalf("healthchecks failure: %v %s", err, got.URL)
	}
	if err := postReport(ctx, jobReport{Type: reportHealthchecks, URL: srv.URL + "/uuid"}, "", true, "x", 0); err != nil || got.URL.Path != "/uuid" {
		t.Fatalf("healthchecks success: %v %s", err, got.URL)
	}
	srv.Close()
	if err := postReport(ctx, jobReport{Type: reportHealthchecks, URL: srv.URL + "/secret-uuid"}, "", true, "x", 0); err == nil || strings.Contains(err.Error(), "secret-uuid") {
		t.Fatalf("error must not name the address: %v", err)
	}
}

// A stored token is sent only to the address it was typed for.
func TestReportTokenStaysWithItsAddress(t *testing.T) {
	st := reportStore(t)
	ctx := context.Background()
	spec := func(url string) json.RawMessage {
		return json.RawMessage(`{"report":{"type":"gatus","url":"` + url + `"}}`)
	}
	has := func() bool {
		b, err := st.GetSecret(ctx, ReportTokenName("j"))
		return err == nil && string(b) == "tok"
	}

	a, err := saveReportToken(ctx, st, "j", nil, spec("https://a.example/x"), "tok")
	if err != nil || !has() {
		t.Fatalf("token not stored: %v", err)
	}
	b, err := saveReportToken(ctx, st, "j", a, spec("https://a.example/x"), "")
	if err != nil || !has() {
		t.Fatalf("token not kept: %v", err)
	}
	if r, _ := specReport(b); r == nil || !r.HasToken {
		t.Fatalf("spec lost hasToken: %s", b)
	}
	c, err := saveReportToken(ctx, st, "j", b, json.RawMessage(`{"report":{"type":"gatus","url":"https://b.example/x","hasToken":true}}`), "")
	if err != nil || has() {
		t.Fatalf("token followed a new address: %v", err)
	}
	if r, _ := specReport(c); r.HasToken {
		t.Fatalf("spec claims a token: %s", c)
	}
}

func TestPruneDue(t *testing.T) {
	st := reportStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	weekly := backupSpec{PruneEvery: "week"}
	if !weekly.pruneDue(ctx, st, "j", now) || !(backupSpec{}).pruneDue(ctx, st, "j", now) {
		t.Fatal("the first run prunes, and so does every run without pruneEvery")
	}
	for age, want := range map[time.Duration]bool{24 * time.Hour: false, 6 * 24 * time.Hour: false, 7*24*time.Hour - time.Minute: true, 9 * 24 * time.Hour: true} {
		if err := st.SetMetaFlag(ctx, prunedKeyPrefix+"j", now.Add(-age).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if got := weekly.pruneDue(ctx, st, "j", now); got != want {
			t.Errorf("pruned %s ago: due=%v, want %v", age, got, want)
		}
	}
}

type recordingBackup struct {
	*driver.MockHost
	req domain.BackupRequest
}

func (h *recordingBackup) RunBackup(ctx context.Context, req domain.BackupRequest, _ io.Writer) (domain.BackupResult, error) {
	h.req = req
	return domain.BackupResult{Summary: "ok", Engine: "restic", Pruned: !req.SkipPrune}, nil
}

func TestBackupSettingsAndRetentionReachTheHost(t *testing.T) {
	st := reportStore(t)
	host := &recordingBackup{MockHost: driver.NewMock()}
	d := &backupDriver{store: st, host: host}
	spec := json.RawMessage(`{"repo":"/srv/repo","settings":true,"exclude":["/srv/a/thumbs","*.log"],"keepDaily":7,"keepMonthly":6,"pruneEvery":"week"}`)
	if err := d.Validate(spec); err != nil {
		t.Fatal(err)
	}
	for i, skip := range []bool{false, true} {
		if _, err := d.Run(context.Background(), "j", spec, &strings.Builder{}); err != nil {
			t.Fatal(err)
		}
		r := host.req
		if r.SkipPrune != skip || r.KeepMonthly != 6 || len(r.Exclude) != 2 || len(r.Paths) != 1 || r.Paths[0] != st.SettingsBackupDir() {
			t.Fatalf("run %d: %+v", i, r)
		}
	}
	// The copy opens as a store of its own, with its secrets readable.
	if err := st.PutSecret(context.Background(), "s", []byte("v")); err != nil {
		t.Fatal(err)
	}
	dir, err := st.SnapshotSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cp, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cp.Close() }()
	if b, err := cp.GetSecret(context.Background(), "s"); err != nil || string(b) != "v" {
		t.Fatalf("copy: %q %v", b, err)
	}
}

func TestOutsideSourcesNeedAnAdmin(t *testing.T) {
	st := reportStore(t)
	ctx := context.Background()
	const k = "backup.restic"
	in := json.RawMessage(`{"repo":"a","paths":["/srv/media"]}`)
	out := json.RawMessage(`{"repo":"a","paths":["/etc/pve"]}`)
	for _, tc := range []struct {
		name      string
		cur, next json.RawMessage
		admin, ok bool
	}{
		{"share folder", nil, in, false, true},
		{"outside", nil, out, false, false},
		{"outside as admin", nil, out, true, true},
		{"outside kept", out, json.RawMessage(`{"repo":"a","paths":["/etc/pve"],"keepDaily":3}`), false, true},
		{"outside to another repository", out, json.RawMessage(`{"repo":"b","paths":["/etc/pve"]}`), false, false},
		{"settings", in, json.RawMessage(`{"repo":"a","paths":["/srv/media"],"settings":true}`), false, false},
		{"plain to another repository", in, json.RawMessage(`{"repo":"b","paths":["/srv/media"]}`), false, true},
	} {
		if err := CheckOutsideSources(ctx, st, k, tc.cur, tc.next, tc.admin); (err == nil) != tc.ok || err != nil && !IsAdminOnly(err) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// A watch job's paths make Protection count a share as backed up, so they
// follow a backup's rule: outside the share folders only an admin sets them.
func TestWatchedOutsideFoldersNeedAnAdmin(t *testing.T) {
	st := reportStore(t)
	ctx := context.Background()
	const k = "backup.watch"
	in := json.RawMessage(`{"tool":"borg","repo":"/b","paths":["/srv/media"]}`)
	out := json.RawMessage(`{"tool":"borg","repo":"/b","paths":["/etc/pve"]}`)
	for _, tc := range []struct {
		name      string
		cur, next json.RawMessage
		admin, ok bool
	}{
		{"no paths", nil, json.RawMessage(`{"tool":"borg","repo":"/b"}`), false, true},
		{"share folder", nil, in, false, true},
		{"outside", nil, out, false, false},
		{"outside added", in, json.RawMessage(`{"tool":"borg","repo":"/b","paths":["/srv/media","/etc/pve"]}`), false, false},
		{"outside as admin", nil, out, true, true},
		{"outside kept", out, json.RawMessage(`{"tool":"borg","repo":"/c","paths":["/etc/pve"]}`), false, true},
	} {
		if err := CheckOutsideSources(ctx, st, k, tc.cur, tc.next, tc.admin); (err == nil) != tc.ok || err != nil && !IsAdminOnly(err) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestReportEditsPreserveSpecNumbers(t *testing.T) {
	st := reportStore(t)
	raw := json.RawMessage(`{"limit":9007199254740993,"report":{"type":"gatus","url":"https://example.invalid/ping"}}`)
	updated, err := saveReportToken(t.Context(), st, "id", nil, raw, "fixture")
	if err != nil || !strings.Contains(string(updated), `"limit":9007199254740993`) {
		t.Errorf("changed an unrelated number while saving report settings: %s (%v)", updated, err)
	}
}

func TestReportPreservesEscapedAddress(t *testing.T) {
	target := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target <- r.URL.RequestURI()
	}))
	defer srv.Close()
	if err := postReport(t.Context(), jobReport{Type: reportHealthchecks, URL: srv.URL + "/key%2Fpart/?tag=A"}, "", false, "problem", 0); err != nil {
		t.Fatal(err)
	}
	if got := <-target; got != "/key%2Fpart/fail?tag=A" {
		t.Errorf("failure report changed the configured path: %s", got)
	}
}

func TestReportFailureAddress(t *testing.T) {
	target := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		target <- r.URL.RequestURI()
	}))
	defer srv.Close()
	for path, want := range map[string]string{
		"":             "/fail",
		"/key///":      "/key/fail",
		"/a//b/":       "/a//b/fail",
		"/key%2F/":     "/key%2F/fail",
		"/a%20b%2Fc//": "/a%20b%2Fc/fail",
	} {
		if err := postReport(t.Context(), jobReport{Type: reportHealthchecks, URL: srv.URL + path}, "", false, "problem", 0); err != nil {
			t.Fatal(err)
		}
		if got := <-target; got != want {
			t.Errorf("%q reported to %s, want %s", path, got, want)
		}
		if err := (&backupVerifyDriver{}).sendVerifyPing(t.Context(), srv.URL+path, false, "problem"); err != nil {
			t.Fatal(err)
		}
		if got := <-target; got != want {
			t.Errorf("a verify job reported %q to %s, want %s", path, got, want)
		}
	}
}

func TestReportAfterIdleConnectionClosed(t *testing.T) {
	var seen sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, reused := seen.LoadOrStore(r.RemoteAddr, true); reused {
			// The idle connection closes just as the next POST arrives.
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	r := jobReport{Type: reportHealthchecks, URL: srv.URL}
	for range 2 {
		if err := postReport(t.Context(), r, "", true, "ok", 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMonitorAddressesNeedAHost(t *testing.T) {
	for _, address := range []string{"http://:", "https://:443/ping"} {
		spec := json.RawMessage(`{"report":{"type":"healthchecks","url":"` + address + `"}}`)
		if validateReport(spec) == nil {
			t.Errorf("accepted report address %q", address)
		}
		if validatePingURL(address) == nil {
			t.Errorf("accepted ping address %q", address)
		}
	}
}
