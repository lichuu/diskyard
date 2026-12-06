package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/alert"
	"diskyard/internal/clients"
	"diskyard/internal/storage"
)

// webhookSink is a local webhook that keeps every body it is sent.
type webhookSink struct {
	mu     sync.Mutex
	bodies []string
}

func (w *webhookSink) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	w.mu.Lock()
	w.bodies = append(w.bodies, string(b))
	w.mu.Unlock()
	rw.WriteHeader(http.StatusNoContent)
}

func (w *webhookSink) got() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.bodies...)
}

// alertFixture is a fixture with alerts going to a local webhook, a storage
// probe the test controls and a clock that moves past the storage cache on
// every cycle.
type alertFixture struct {
	*fixture
	sink   *webhookSink
	logs   *bytes.Buffer
	report storage.Report
	now    time.Time
	mu     sync.Mutex
}

func newAlertFixture(t *testing.T) *alertFixture {
	t.Helper()
	f := &alertFixture{fixture: newFixture(t), sink: &webhookSink{}, logs: &bytes.Buffer{},
		now: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(f.sink)
	t.Cleanup(srv.Close)
	urlFile := filepath.Join(f.dir, "webhook.url")
	if err := os.WriteFile(urlFile, []byte(srv.URL+"/hook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.app.Sys.Cfg.Alerts = &alert.Config{Webhooks: []alert.Webhook{{Name: "phone", URLFile: urlFile, Format: alert.FormatJSON}}}
	if err := f.app.Sys.Cfg.Alerts.Validate(); err != nil {
		t.Fatal(err)
	}
	f.app.Log = newTestLogger(f.logs)
	f.app.health.clock = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
	f.app.health.probe = func(context.Context) storage.Report {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.report
	}
	return f
}

func (f *alertFixture) set(r storage.Report) {
	f.mu.Lock()
	f.report = r
	f.mu.Unlock()
}

// cycle runs one alert check, a little over a minute after the last.
func (f *alertFixture) cycle(n *alert.Notifier) {
	f.mu.Lock()
	f.now = f.now.Add(61 * time.Second)
	f.mu.Unlock()
	f.app.alertCycle(context.Background(), n)
}

var (
	failingDisk = storage.Report{
		Sources: []storage.Source{{Name: "smartctl", Available: true}},
		Alerts:  []storage.Alert{{Key: "disk:WD-TEST01:failing", Text: "Disk sda (WD-TEST01) reports that it is failing; replace it."}},
	}
	unreadable = storage.Report{
		Sources: []storage.Source{{Name: "smartctl", Available: true, Error: "smartctl timed out"}},
	}
	healthy = storage.Report{Sources: []storage.Source{{Name: "smartctl", Available: true}}}
)

// One problem is raised on the second check and sent to the webhook; the
// state is saved 0600 beside the state file every cycle; a storage probe
// that fails resolves nothing, however often it fails; a healthy read
// resolves it.
func TestAlertCycle(t *testing.T) {
	f := newAlertFixture(t)
	n := f.app.newNotifier()

	f.set(failingDisk)
	f.cycle(n)
	if got := f.sink.got(); len(got) != 0 {
		t.Fatalf("sent on the first sighting: %v", got)
	}
	fi, err := os.Stat(f.app.AlertsPath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 || filepath.Dir(f.app.AlertsPath()) != filepath.Dir(f.app.Sys.Cfg.StateFile) {
		t.Errorf("state file %s mode %v", f.app.AlertsPath(), fi.Mode().Perm())
	}
	f.cycle(n)
	got := f.sink.got()
	if len(got) != 1 || !strings.Contains(got[0], "disk:WD-TEST01:failing") {
		t.Fatalf("raise: %v", got)
	}
	t.Logf("webhook received: %s", got[0])

	// The disk can no longer be read: the alert stays open.
	f.set(unreadable)
	for range 4 {
		f.cycle(n)
	}
	if got := f.sink.got(); len(got) != 1 {
		t.Fatalf("a failed storage read sent something: %v", got[1:])
	}
	v, err := f.app.Alerts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Current) != 1 || v.Current[0].Key != "disk:WD-TEST01:failing" || !v.Current[0].Announced || v.Current[0].Since == nil {
		t.Fatalf("after failed reads: %+v", v.Current)
	}
	if !strings.Contains(f.logs.String(), "alerts: storage could not be read (smartctl: smartctl timed out); its earlier problems are kept as they were") {
		t.Errorf("log does not say the source was carried forward:\n%s", f.logs)
	}

	// A good read without the problem resolves it after two checks.
	f.set(healthy)
	f.cycle(n)
	f.cycle(n)
	got = f.sink.got()
	if len(got) != 2 || !strings.Contains(got[1], "disk:WD-TEST01:failing") || !strings.Contains(strings.ToLower(got[1]), "resolved") {
		t.Fatalf("resolve: %v", got)
	}
	v, _ = f.app.Alerts(context.Background())
	if !v.Configured || len(v.Current) != 0 || v.LastError != "" || v.LastCheck == nil {
		t.Errorf("view after resolve: %+v", v)
	}
	if len(v.Destinations) != 1 || v.Destinations[0].Name != "phone" || v.Destinations[0].Kind != "json" || v.Destinations[0].To != nil {
		t.Errorf("destinations %+v", v.Destinations)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "127.0.0.1") || strings.Contains(string(b), "/hook") {
		t.Errorf("the view shows the webhook URL: %s", b)
	}
	for _, line := range strings.Split(strings.TrimSpace(f.logs.String()), "\n") {
		t.Logf("server log: %s", line)
	}
	if data, err := os.ReadFile(f.app.AuditPath()); err == nil && len(data) > 0 {
		t.Errorf("the alert loop wrote the audit log: %s", data)
	}
}

// A storage probe that fails before the alert was ever raised does not
// throw away the first sighting either.
func TestAlertFailedReadKeepsPending(t *testing.T) {
	f := newAlertFixture(t)
	n := f.app.newNotifier()
	f.set(failingDisk)
	f.cycle(n)
	f.set(unreadable)
	f.cycle(n)
	f.set(failingDisk)
	f.cycle(n)
	if got := f.sink.got(); len(got) != 1 {
		t.Fatalf("sent %d messages, want the raise: %v", len(got), got)
	}
}

// A webhook that does not answer is reported in lastError and the alert
// waits in the outbox.
func TestAlertDeliveryFailure(t *testing.T) {
	f := newAlertFixture(t)
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer dead.Close()
	if err := os.WriteFile(f.app.Sys.Cfg.Alerts.Webhooks[0].URLFile, []byte(dead.URL+"/secret-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	n := f.app.newNotifier()
	f.set(failingDisk)
	f.cycle(n)
	f.cycle(n)
	v, _ := f.app.Alerts(context.Background())
	if v.LastError == "" || v.Pending != 1 {
		t.Fatalf("lastError %q, pending %d", v.LastError, v.Pending)
	}
	if strings.Contains(v.LastError, "secret-token") {
		t.Errorf("lastError shows the webhook path: %s", v.LastError)
	}
}

// Without an alerts block the view lists what the sources report now.
func TestAlertsUnconfigured(t *testing.T) {
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Alerts = nil
	f.set(failingDisk)
	v, err := f.app.Alerts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v.Configured || len(v.Destinations) != 0 || len(v.Current) != 1 || v.Current[0].Since != nil {
		t.Fatalf("%+v", v)
	}
	if _, err := f.app.TestAlerts(context.Background()); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("test without alerts: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := NotifiersMade()
	f.app.RunAlerts(ctx)
	if NotifiersMade() != before {
		t.Error("RunAlerts without an alerts block built a Notifier")
	}
	if _, err := os.Stat(f.app.AlertsPath()); !os.IsNotExist(err) {
		t.Errorf("alerts.json written without alerts: %v", err)
	}
}

// The test message goes to every destination and is in the audit log.
func TestTestAlerts(t *testing.T) {
	f := newAlertFixture(t)
	res, err := f.app.TestAlerts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || !res[0].OK || res[0].Destination != "webhook:phone" || len(f.sink.got()) != 1 {
		t.Fatalf("%+v, %d sent", res, len(f.sink.got()))
	}
	data, err := os.ReadFile(f.app.AuditPath())
	if err != nil || !strings.Contains(string(data), `"action":"alerts.test"`) || !strings.Contains(string(data), `"outcome":"ok"`) {
		t.Errorf("audit: %s %v", data, err)
	}
}

// Clients are read at most once every 10 seconds, on a 15-second deadline.
func TestClientsCache(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	f.app.health.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	runs := 0
	f.app.health.clientsProbe = func(ctx context.Context) clients.Report {
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > clientsDeadline {
			t.Errorf("deadline %v", dl)
		}
		runs++
		return clients.Report{SMB: []clients.SMBSession{}, NFS: []clients.NFSClient{}, Sources: []clients.Source{}, Notes: []string{}}
	}
	ctx := context.Background()
	for _, step := range []struct {
		advance time.Duration
		runs    int
	}{{0, 1}, {9 * time.Second, 1}, {time.Second, 2}, {5 * time.Second, 2}} {
		mu.Lock()
		now = now.Add(step.advance)
		mu.Unlock()
		v, err := f.app.Clients(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if runs != step.runs {
			t.Errorf("after %v: %d probes, want %d", step.advance, runs, step.runs)
		}
		if v.SMB == nil {
			t.Error("null smb list")
		}
	}
}
