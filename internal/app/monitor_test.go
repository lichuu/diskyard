package app

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/clients"
	"diskyard/internal/heartbeat"
	"diskyard/internal/job"
	"diskyard/internal/maint"
	"diskyard/internal/storage"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata")

// advance moves the fixture's clock past the storage and health caches.
func (f *alertFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *alertFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

var hotDisk = storage.Alert{Key: "disk:WD-TEST02:hot", Text: "Disk sdb (WD-TEST02) is at 61 °C; check the cooling."}

func health(t *testing.T, f *alertFixture) HealthView {
	t.Helper()
	v, err := f.app.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// The status is the worst level among the problems: ok with none, degraded
// for a problem that needs attention, failed for one that needs action now.
// Failed problems come first; since is kept from the first look.
func TestHealthLevels(t *testing.T) {
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Alerts = nil

	f.set(healthy)
	v := health(t, f)
	if v.Status != HealthOK || len(v.Problems) != 0 || len(v.Notes) != 0 || v.Problems == nil || v.Notes == nil || !v.CheckedAt.Equal(f.clock()) {
		t.Fatalf("healthy: %+v", v)
	}

	f.set(storage.Report{Sources: healthy.Sources, Alerts: []storage.Alert{hotDisk}})
	f.advance(61 * time.Second)
	v = health(t, f)
	if v.Status != HealthDegraded || len(v.Problems) != 1 || v.Problems[0].Level != HealthDegraded || v.Problems[0].Source != "storage" {
		t.Fatalf("hot disk: %+v", v)
	}
	firstSeen := f.clock()

	f.set(storage.Report{Sources: healthy.Sources, Alerts: []storage.Alert{hotDisk, failingDisk.Alerts[0]}})
	f.advance(61 * time.Second)
	v = health(t, f)
	if v.Status != HealthFailed || len(v.Problems) != 2 {
		t.Fatalf("failing disk: %+v", v)
	}
	p := v.Problems[0]
	if p.Key != "disk:WD-TEST01:failing" || p.Level != HealthFailed || p.Since == nil || !p.Since.Equal(f.clock()) {
		t.Fatalf("failed first: %+v", p)
	}
	if q := v.Problems[1]; q.Key != hotDisk.Key || q.Since == nil || !q.Since.Equal(firstSeen) {
		t.Fatalf("since moved: %+v, want %v", q, firstSeen)
	}

	// Within 15 seconds the same look is reused.
	f.set(healthy)
	f.advance(10 * time.Second)
	if v := health(t, f); v.Status != HealthFailed {
		t.Fatalf("not reused: %+v", v)
	}
}

func TestProblemLevel(t *testing.T) {
	for key, want := range map[string]string{
		"disk:WD-1:failing":           HealthFailed,
		"disk:WD-1:hot":               HealthDegraded,
		"pool:tank:degraded":          HealthFailed,
		"pool:tank:failed":            HealthFailed,
		"pool:md0:inactive":           HealthFailed,
		"pool:tank:failed-member":     HealthFailed,
		"pool:tank:data-errors":       HealthFailed,
		"pool:tank:scrub-overdue":     HealthDegraded,
		"pool:tank:full":              HealthDegraded,
		"service:smbd:stopped":        HealthFailed,
		"samba:include-missing":       HealthFailed,
		"backup:offsite:stale":        HealthDegraded,
		"backup:offsite:failed":       HealthDegraded,
		"job:offsite:failed":          HealthDegraded,
		"files:exports:drift":         HealthDegraded,
		"storage:unreadable":          HealthDegraded,
		"diskyard:too-many-problems":  HealthDegraded,
		"something-new-nobody-mapped": HealthDegraded,
	} {
		if got := problemLevel(key); got != want {
			t.Errorf("%s: %s, want %s", key, got, want)
		}
	}
}

// A source that cannot be read keeps its earlier problems and adds one of
// its own; a source not read yet adds a note and leaves the status alone.
func TestHealthUnreadableAndPending(t *testing.T) {
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Alerts = nil
	f.set(failingDisk)
	health(t, f)

	f.set(unreadable)
	f.advance(61 * time.Second)
	v := health(t, f)
	if v.Status != HealthFailed || len(v.Problems) != 2 {
		t.Fatalf("unreadable: %+v", v)
	}
	if v.Problems[0].Key != "disk:WD-TEST01:failing" {
		t.Errorf("earlier problem not kept: %+v", v.Problems)
	}
	u := v.Problems[1]
	if u.Key != "storage:unreadable" || u.Level != HealthDegraded || u.Source != "storage" ||
		!strings.Contains(u.Message, "diskyard could not read the disks and pools: smartctl") || !strings.Contains(u.Message, "Problems seen there before are kept") {
		t.Errorf("unreadable problem: %+v", u)
	}

	// With the monitor running, nothing is probed: before the first storage
	// report there is a note, not a problem.
	g := newAlertFixture(t)
	g.app.Sys.Cfg.Alerts = nil
	g.app.health.probe = func(context.Context) storage.Report {
		t.Error("probed storage while the monitor runs")
		return healthy
	}
	g.app.monitor.running = true
	v = health(t, g)
	if v.Status != HealthOK || len(v.Problems) != 0 || len(v.Notes) != 1 || !strings.Contains(v.Notes[0], "have not been read yet") {
		t.Fatalf("pending: %+v", v)
	}

	// A failing heartbeat is a note too.
	g.app.monitor.hbFailing, g.app.monitor.hbError = true, "heartbeat to https://status.example.com: it answered 404 Not Found"
	if v := health(t, g); len(v.Notes) != 2 || v.Notes[1] != "The heartbeat could not be sent: heartbeat to https://status.example.com: it answered 404 Not Found" || v.Status != HealthOK {
		t.Fatalf("heartbeat note: %+v", v)
	}
}

// With alerts configured, since is the alert state's first sight, which
// survives a restart.
func TestHealthSinceFromAlerts(t *testing.T) {
	f := newAlertFixture(t)
	f.set(failingDisk)
	f.cycle()
	first := f.clock()
	f.cycle()
	f.advance(time.Hour)
	v := health(t, f)
	if len(v.Problems) != 1 || v.Problems[0].Since == nil || !v.Problems[0].Since.Equal(first) {
		t.Fatalf("since %+v, want %v", v.Problems, first)
	}
}

func TestUnreadableKey(t *testing.T) {
	want := map[string]string{"storage": "storage:unreadable", "backups": "backup:unreadable", "jobs": "job:unreadable",
		"maintenance": "maintenance:unreadable", "mirrors": "mirror:unreadable", "snapshots": "snapshot:unreadable", "remotes": "remote:unreadable", "replication": "replication:unreadable", "services": "service:unreadable", "files": "files:unreadable"}
	for _, src := range healthSources {
		if got := unreadableKey(src); got != want[src] || sourceOf(got) != src {
			t.Errorf("%s: %s (source %q)", src, got, sourceOf(got))
		}
	}
}

func TestHealthText(t *testing.T) {
	v := HealthView{Status: HealthDegraded, Problems: []HealthProblem{{Message: "One."}, {Message: "Two."}, {Message: "Three."}, {Message: "Four."}}}
	if got := healthText(v); got != "degraded: One; Two; and 2 more" {
		t.Fatal(got)
	}
	if got := healthText(HealthView{Status: HealthOK}); got != "ok" {
		t.Fatal(got)
	}
}

// waitCall is one call of the heartbeat's wait seam.
type waitCall struct {
	d    time.Duration
	fire chan time.Time
}

// kuma is a fake Uptime Kuma push endpoint.
type kuma struct {
	mu     sync.Mutex
	status int
	got    []url.Values
}

func (k *kuma) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.got = append(k.got, r.URL.Query())
	w.WriteHeader(k.status)
}

func (k *kuma) set(status int) { k.mu.Lock(); k.status = status; k.mu.Unlock() }
func (k *kuma) last() url.Values {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.got[len(k.got)-1]
}
func (k *kuma) count() int { k.mu.Lock(); defer k.mu.Unlock(); return len(k.got) }

// The heartbeat goes a minute after start and then every interval; a
// degraded status is a success unless fail_on_degraded; a failure is logged
// once when it starts and once when it ends, and shows in the health notes.
func TestHeartbeatLoop(t *testing.T) {
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Alerts = nil
	f.set(healthy)
	k := &kuma{status: http.StatusOK}
	srv := httptest.NewServer(k)
	defer srv.Close()
	urlFile := filepath.Join(f.dir, "heartbeat.url")
	if err := os.WriteFile(urlFile, []byte(srv.URL+"/api/push/SECRETPUSH\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &heartbeat.Config{Kind: heartbeat.KindUptimeKuma, URLFile: urlFile, IntervalMinutes: 7}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	f.app.Sys.Cfg.Heartbeat = cfg
	calls := make(chan waitCall)
	f.app.monitor.wait = func(d time.Duration) <-chan time.Time {
		c := waitCall{d, make(chan time.Time, 1)}
		calls <- c
		return c.fire
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.app.RunHeartbeat(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	next := func() waitCall {
		t.Helper()
		select {
		case c := <-calls:
			return c
		case <-time.After(10 * time.Second):
			t.Fatal("the heartbeat loop did not wait again")
		}
		return waitCall{}
	}
	// push fires the pending wait and returns the next one, which comes
	// once the push is done.
	c := next()
	if c.d != heartbeatFirst {
		t.Fatalf("first wait %v, want %v", c.d, heartbeatFirst)
	}
	push := func() {
		t.Helper()
		f.advance(61 * time.Second)
		c.fire <- time.Time{}
		c = next()
		if c.d != 7*time.Minute {
			t.Fatalf("interval %v, want 7m", c.d)
		}
	}
	lines := func(s string) int { return strings.Count(f.logs.String(), s) }

	push()
	if k.count() != 1 || k.last().Get("status") != "up" || k.last().Get("msg") != "OK" {
		t.Fatalf("first push: %v", k.got)
	}
	if lines("heartbeat: pushed to "+srv.URL+"; later pushes are logged only if they fail") != 1 {
		t.Fatalf("log:\n%s", f.logs)
	}

	// Degraded: up, with the problem as the message.
	f.set(storage.Report{Sources: healthy.Sources, Alerts: []storage.Alert{hotDisk}})
	push()
	if q := k.last(); q.Get("status") != "up" || !strings.HasPrefix(q.Get("msg"), "degraded: Disk sdb (WD-TEST02) is at 61 °C") {
		t.Fatalf("degraded push: %v", q)
	}
	cfg.FailOnDegraded = true
	push()
	if q := k.last(); q.Get("status") != "down" || !strings.HasPrefix(q.Get("msg"), "degraded: ") {
		t.Fatalf("degraded push with fail_on_degraded: %v", q)
	}
	cfg.FailOnDegraded = false

	// The monitor refuses twice: one log line, and a note in the health.
	k.set(http.StatusNotFound)
	push()
	push()
	if n := lines("could not push to " + srv.URL); n != 1 {
		t.Fatalf("%d failure lines:\n%s", n, f.logs)
	}
	f.advance(16 * time.Second)
	v := health(t, f)
	if len(v.Notes) != 1 || !strings.Contains(v.Notes[0], "The heartbeat could not be sent: heartbeat to "+srv.URL+": it answered 404") {
		t.Fatalf("notes %v", v.Notes)
	}
	k.set(http.StatusOK)
	push()
	push()
	if lines("heartbeat: pushing to "+srv.URL+" works again") != 1 || lines("heartbeat: pushed to") != 1 {
		t.Fatalf("log:\n%s", f.logs)
	}
	f.advance(16 * time.Second)
	if v := health(t, f); len(v.Notes) != 0 {
		t.Fatalf("notes after recovery %v", v.Notes)
	}
	if strings.Contains(f.logs.String(), "SECRETPUSH") {
		t.Fatalf("logged the push URL:\n%s", f.logs)
	}
	if k.count() != 7 {
		t.Fatalf("%d pushes, want 7", k.count())
	}
}

// Without a heartbeat block the loop returns at once.
// Without a heartbeat block or one set on the page, the loop pushes nothing
// and looks again every minute; where nothing may be sent (the demo) it
// returns at once.
func TestHeartbeatUnconfigured(t *testing.T) {
	f := newFixture(t)
	f.app.Sys.Cfg.Heartbeat = nil
	waits := make(chan time.Duration, 4)
	n := 0 // only the loop's goroutine calls wait
	f.app.monitor.wait = func(d time.Duration) <-chan time.Time {
		n++
		waits <- d
		c := make(chan time.Time, 1)
		if n <= 2 {
			c <- time.Time{}
		}
		return c
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.app.RunHeartbeat(ctx); close(done) }()
	for range 3 {
		select {
		case d := <-waits:
			if d != heartbeatFirst {
				t.Errorf("waited %v without a heartbeat, want %v", d, heartbeatFirst)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the loop did not look again")
		}
	}
	cancel()
	<-done
	if f.app.monitor.hbTried {
		t.Error("pushed without a heartbeat")
	}

	g := newFixture(t)
	g.app.NoOutbound = true
	g.app.monitor.wait = func(time.Duration) <-chan time.Time {
		t.Error("the demo's loop waited")
		return nil
	}
	g.app.RunHeartbeat(context.Background())
}

func i64(v int64) *int64 { return &v }

type snapRec = snapshotRecord

func metricsFixture() metricsInput {
	at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	snap := at.Add(-6 * time.Hour)
	fin := at.Add(-5*time.Hour - 50*time.Minute)
	next := at.Add(18 * time.Hour)
	scrub := "2026-02-22T03:10:00Z"
	return metricsInput{
		version: "1.4.0",
		health: HealthView{Status: HealthFailed, Problems: []HealthProblem{
			{Key: "disk:WD-TEST01:failing", Source: "storage", Level: HealthFailed},
			{Key: "backup:cloud:stale", Source: "backups", Level: HealthDegraded},
		}},
		storage: &StorageView{Report: storage.Report{
			Pools: []storage.Pool{
				{Name: "tank", Kind: "zfs", State: "healthy", SizeBytes: i64(8e12), UsedBytes: i64(3e12),
					LastCheck: &storage.Check{Kind: "scrub", FinishedAt: &scrub}},
				{Name: "md0", Kind: "mdadm", State: "degraded", SizeBytes: i64(4e12)},
				{Name: "media", Kind: "mergerfs", State: "unknown"},
			},
			Disks: []storage.Disk{
				{Name: "sda", Serial: "WD-TEST01", Health: &storage.Health{Status: "failing", TemperatureC: i64(41), PowerOnHours: i64(30123)}},
				{Name: "sdb", Serial: `odd "serial" \ x`, Health: &storage.Health{Status: "ok", TemperatureC: i64(35)}},
				{Name: "sdc", Serial: "ASLEEP1", Health: &storage.Health{Status: "asleep"}},
				{Name: "vda", Health: &storage.Health{Status: "unsupported"}},
				{Name: "sdd", Serial: "NOSMART"},
			},
		}},
		backups: []backup.Status{
			{Name: "offsite", Kind: "restic", State: backup.StateOK, LastSnapshot: &backup.Snapshot{Time: snap}, SnapshotCount: 42, CheckedAt: &at},
			{Name: "cloud", Kind: "borg", State: backup.StateStale, LastSnapshot: &backup.Snapshot{Time: snap.Add(-72 * time.Hour)}, SnapshotCount: 9, CheckedAt: &at},
			{Name: "usb", Kind: "kopia", State: backup.StateFailed, CheckedAt: &at},
			{Name: "new", Kind: "restic", State: backup.StateUnknown},
		},
		jobs: []jobMetrics{
			{name: "offsite", kind: job.KindBackup, next: &next, last: &job.Record{Kind: job.KindBackup, Started: snap, Finished: &fin, State: job.StateWarning,
				DurationSeconds: 600, Summary: &job.Summary{DataAdded: 123456789}}},
			{name: "offsite", kind: job.KindVerify, running: true},
		},
		maint: []maintMetrics{
			{pool: "tank", kind: "zfs", op: "scrub", next: &next, last: &maint.Record{Operation: "scrub", Started: snap, Finished: &fin,
				Outcome: maint.OutcomeOK, DurationSeconds: 600}},
			{pool: "md0", kind: "mdadm", op: "check", running: true, last: &maint.Record{Operation: "check", Started: snap, Finished: &fin,
				Outcome: maint.OutcomeErrors, DurationSeconds: 3600}},
		},
		snaps: []snapshotMetrics{
			{share: "media", used: i64(2e12), limit: i64(4e12), newest: &fin, count: 31, scheduled: true, snapshotOK: true,
				lastRun: &snapRec{Started: fin, Finished: &fin, Outcome: "ok"}},
			{share: "archive", used: nil, count: 3, snapshotOK: true, scheduled: true, running: true,
				lastRun: &snapRec{Started: snap, Finished: &fin, Outcome: "warning"}},
			{share: "broken"},
		},
		shares: map[string]int{"smb": 3, "nfs": 1},
		clients: &clients.Report{
			SMB:     []clients.SMBSession{{}, {}},
			Sources: []clients.Source{{Name: "smb", Available: true}, {Name: "nfs", Available: false}},
		},
	}
}

func TestMetricsGolden(t *testing.T) {
	got := writeMetrics(metricsFixture())
	checkExposition(t, string(got))
	golden := filepath.Join("testdata", "metrics.golden")
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/app -run TestMetricsGolden -update)", err)
	}
	if string(got) != string(want) {
		t.Fatalf("exposition differs from %s (rerun with -update if intended):\n%s", golden, got)
	}
}

// What the app writes from a live fixture passes the same checks.
func TestMetricsFromApp(t *testing.T) {
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Alerts = nil
	f.set(failingDisk)
	b, err := f.app.Metrics(context.Background(), "dev")
	if err != nil {
		t.Fatal(err)
	}
	checkExposition(t, string(b))
	for _, want := range []string{"diskyard_up 1\n", `diskyard_build_info{version="dev"} 1`, "diskyard_health_status 2\n", `diskyard_problems{source="storage"} 1`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in:\n%s", want, b)
		}
	}
}

var (
	metricNameRe = regexp.MustCompile(`^diskyard_[a-z0-9_]+$`)
	labelNameRe  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// checkExposition parses text as the Prometheus text format 0.0.4 and fails
// on anything a scraper would refuse or a reader would trip on: a sample
// without a TYPE before it, a bad name, a bad escape, a value that is not a
// number, a series twice.
func checkExposition(t *testing.T, text string) {
	t.Helper()
	if !strings.HasSuffix(text, "\n") {
		t.Fatal("does not end in a newline")
	}
	typed := map[string]bool{}
	helped := map[string]bool{}
	series := map[string]bool{}
	for n, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		where := fmt.Sprintf("line %d %q", n+1, line)
		if strings.HasPrefix(line, "# ") {
			f := strings.SplitN(line, " ", 4)
			if len(f) < 4 || !metricNameRe.MatchString(f[2]) {
				t.Fatalf("%s: bad comment", where)
			}
			switch f[1] {
			case "HELP":
				if helped[f[2]] || typed[f[2]] {
					t.Fatalf("%s: HELP twice or after TYPE", where)
				}
				helped[f[2]] = true
			case "TYPE":
				if typed[f[2]] || (f[3] != "gauge" && f[3] != "counter") {
					t.Fatalf("%s: TYPE twice or unknown", where)
				}
				typed[f[2]] = true
			default:
				t.Fatalf("%s: unknown comment", where)
			}
			continue
		}
		name, rest := line, ""
		if i := strings.IndexAny(line, "{ "); i >= 0 {
			name, rest = line[:i], line[i:]
		}
		if !metricNameRe.MatchString(name) || !typed[name] {
			t.Fatalf("%s: name %q bad or without a TYPE before it", where, name)
		}
		var key strings.Builder
		key.WriteString(name)
		if strings.HasPrefix(rest, "{") {
			rest = rest[1:]
			for {
				eq := strings.Index(rest, `="`)
				if eq < 0 || !labelNameRe.MatchString(rest[:eq]) {
					t.Fatalf("%s: bad label name", where)
				}
				key.WriteString("," + rest[:eq] + "=")
				rest = rest[eq+2:]
				i := 0
				for ; i < len(rest) && rest[i] != '"'; i++ {
					if rest[i] == '\\' {
						if i+1 >= len(rest) || !strings.ContainsRune(`\"n`, rune(rest[i+1])) {
							t.Fatalf("%s: bad escape", where)
						}
						i++
					}
				}
				if i >= len(rest) {
					t.Fatalf("%s: unterminated label value", where)
				}
				key.WriteString(rest[:i])
				rest = rest[i+1:]
				if strings.HasPrefix(rest, ",") {
					rest = rest[1:]
					continue
				}
				if !strings.HasPrefix(rest, "}") {
					t.Fatalf("%s: labels not closed", where)
				}
				rest = rest[1:]
				break
			}
		}
		if !strings.HasPrefix(rest, " ") || strings.Count(rest, " ") != 1 {
			t.Fatalf("%s: want one space before the value and no timestamp", where)
		}
		if _, err := strconv.ParseFloat(rest[1:], 64); err != nil {
			t.Fatalf("%s: value: %v", where, err)
		}
		if series[key.String()] {
			t.Fatalf("%s: series twice", where)
		}
		series[key.String()] = true
	}
}

func TestEscapeLabel(t *testing.T) {
	if got := escapeLabel("a\\b\"c\nd\xff"); got != `a\\b\"c\nd?` {
		t.Fatal(got)
	}
}
