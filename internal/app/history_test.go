package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"diskyard/internal/history"
	"diskyard/internal/storage"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

func historyApp(t *testing.T, dir string) *App {
	t.Helper()
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
	now := time.Date(2026, 3, 1, 12, 0, 3, 0, time.UTC)
	a.health.clock = func() time.Time { return now }
	a.hist.tick = func(time.Duration) <-chan time.Time { return nil }
	return a
}

// runOnce runs RunHistory with ctx already done: it loads, samples once,
// saves and returns.
func runOnce(t *testing.T, a *App, fake *HistoryFake) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.RunHistory(ctx, fake); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryRange(t *testing.T) {
	a := historyApp(t, t.TempDir())
	for _, bad := range []string{"week", "", "HOUR"} {
		if _, err := a.History(context.Background(), bad); err == nil || err.(*Error).Code != CodeInvalid {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// A process that does not serve reads the saved file; without one it says
// so, and a damaged one is an error that leaves the file as it is.
func TestHistoryFromTheFile(t *testing.T) {
	dir := t.TempDir()
	a := historyApp(t, dir)
	v, err := a.History(context.Background(), "hour")
	if err != nil || len(v.Series) != 0 || v.Since != nil || !strings.Contains(strings.Join(v.Notes, " "), "No history has been saved yet") {
		t.Fatalf("%+v %v", v, err)
	}

	runOnce(t, a, &HistoryFake{Model: history.DemoModel(), SeedDays: 3})
	info, err := os.Stat(a.HistoryPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved file: %v %v", info, err)
	}
	b := historyApp(t, dir)
	v, err = b.History(context.Background(), "day")
	if err != nil || len(v.Series) == 0 || v.Since == nil || !strings.Contains(strings.Join(v.Notes, " "), "Read from the file") {
		t.Fatalf("%d series, %v, %v", len(v.Series), v.Notes, err)
	}

	if err := os.WriteFile(a.HistoryPath(), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.History(context.Background(), "hour"); err == nil || err.(*Error).Code != CodeInternal || strings.Contains(err.Error(), dir) {
		t.Fatalf("damaged: %v", err)
	}
	if data, _ := os.ReadFile(a.HistoryPath()); string(data) != "damaged" {
		t.Fatal("a reader changed the damaged file")
	}
}

// The server moves a file it cannot read aside, says so, and records
// afresh: it never saves over it.
func TestHistorySetAside(t *testing.T) {
	newer := func() []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, _ = w.Write([]byte(`{"version":2,"since":"2026-01-01T00:00:00Z","series":[]}`))
		_ = w.Close()
		return buf.Bytes()
	}()
	for name, content := range map[string][]byte{"damaged": []byte("not a history"), "newer": newer} {
		dir := t.TempDir()
		a := historyApp(t, dir)
		if err := os.WriteFile(a.HistoryPath(), content, 0o600); err != nil {
			t.Fatal(err)
		}
		runOnce(t, a, nil)
		aside, err := os.ReadFile(a.HistoryPath() + ".unreadable")
		if err != nil || !bytes.Equal(aside, content) {
			t.Fatalf("%s: set aside %q %v", name, aside, err)
		}
		v, err := a.History(context.Background(), "hour")
		notes := strings.Join(v.Notes, " ")
		if err != nil || !strings.Contains(notes, "was moved to /history.json.gz.unreadable and recording started afresh") || strings.Contains(notes, dir) {
			t.Fatalf("%s: %q %v", name, notes, err)
		}
		if name == "newer" && !strings.Contains(notes, "newer diskyard") {
			t.Errorf("newer: %q", notes)
		}
		// What was recorded since is saved in a new file.
		if _, err := historyApp(t, dir).History(context.Background(), "hour"); err != nil {
			t.Fatalf("%s: the new file: %v", name, err)
		}
	}
}

// Space used comes from the storage report diskyard already holds, and only
// while it is fresh: the history never probes.
func TestHistoryReadings(t *testing.T) {
	a := historyApp(t, t.TempDir())
	if got := a.historyReadings(); len(got) != 0 {
		t.Fatalf("readings before any storage read: %v", got)
	}
	size, used := int64(8e12), int64(3e12)
	probes := 0
	a.health.probe = func(context.Context) storage.Report {
		probes++
		return storage.Report{Pools: []storage.Pool{
			{Name: "tank", Kind: "zfs", SizeBytes: &size, UsedBytes: &used},
			{Name: "md0", Kind: "mdadm", SizeBytes: &size},
		}}
	}
	if _, err := a.Storage(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	got := a.historyReadings()
	if len(got) != 1 || got[0].Key.Subject != "tank" || got[0].Value != 3e12 || got[0].Capacity != 8e12 {
		t.Fatalf("%+v", got)
	}
	later := a.now().Add(historyFreshFor + time.Minute)
	a.health.clock = func() time.Time { return later }
	if got := a.historyReadings(); len(got) != 0 || probes != 1 {
		t.Fatalf("stale report gave %v (probes %d)", got, probes)
	}
}
