package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/model"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// countingProbe stands in for storage.Probe, counting runs and holding each
// until release is closed when it is set.
type countingProbe struct {
	runs    atomic.Int32
	release chan struct{}
	sawCtx  chan context.Context
}

func (c *countingProbe) probe(ctx context.Context) storage.Report {
	n := c.runs.Add(1)
	if c.sawCtx != nil {
		c.sawCtx <- ctx
	}
	if c.release != nil {
		<-c.release
	}
	return storage.Report{Pools: []storage.Pool{}, Problems: []string{string(rune('a' + n - 1))}}
}

func TestStorageCache(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	f.app.health.clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	p := &countingProbe{}
	f.app.health.probe = p.probe
	ctx := context.Background()

	get := func(refresh bool) string {
		t.Helper()
		v, err := f.app.Storage(ctx, refresh)
		if err != nil {
			t.Fatal(err)
		}
		return v.Problems[0]
	}
	if got := get(false); got != "a" || p.runs.Load() != 1 {
		t.Fatalf("first: %s, %d runs", got, p.runs.Load())
	}
	advance(5 * time.Second)
	if get(true) != "a" {
		t.Error("refresh within 10 seconds probed again")
	}
	advance(10 * time.Second)
	if get(false) != "a" {
		t.Error("probed again within 60 seconds")
	}
	if get(true) != "b" {
		t.Error("refresh after 10 seconds did not probe")
	}
	advance(59 * time.Second)
	if get(false) != "b" {
		t.Error("probed again at 59 seconds")
	}
	advance(time.Second)
	if get(false) != "c" {
		t.Error("did not probe again at 60 seconds")
	}
	v, _ := f.app.Storage(ctx, false)
	if !v.CheckedAt.Equal(now) {
		t.Errorf("checkedAt %v, want %v", v.CheckedAt, now)
	}
}

// Concurrent callers share one probe; one that gives up does not stop it,
// and the probe has its own deadline.
func TestStorageSharedProbe(t *testing.T) {
	f := newFixture(t)
	p := &countingProbe{release: make(chan struct{}), sawCtx: make(chan context.Context, 1)}
	f.app.health.probe = p.probe

	gone, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := f.app.Storage(gone, false); errc <- err }()
	pctx := <-p.sawCtx
	if dl, ok := pctx.Deadline(); !ok || time.Until(dl) > storageDeadline || time.Until(dl) < storageDeadline-5*time.Second {
		t.Errorf("probe deadline %v", dl)
	}
	var wg sync.WaitGroup
	results := make([]string, 5)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, err := f.app.Storage(context.Background(), i%2 == 0)
			if err == nil {
				results[i] = v.Problems[0]
			}
		}(i)
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("caller that gave up: %v", err)
	}
	if pctx.Err() != nil {
		t.Error("the shared probe was cancelled with its first caller")
	}
	time.Sleep(20 * time.Millisecond) // let the others start waiting
	close(p.release)
	wg.Wait()
	for i, r := range results {
		if r != "a" {
			t.Errorf("caller %d got %q", i, r)
		}
	}
	if n := p.runs.Load(); n != 1 {
		t.Errorf("%d probes", n)
	}
}

// The real probe reads its files through the host root, and messages never
// show the root.
func TestStorageThroughHostRoot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mdstat := "Personalities : [raid1]\nmd0 : active raid1 sdb1[1] sda1[0]\n      976630464 blocks super 1.2 [2/2] [UU]\n\nunused devices: <none>\n"
	if err := system.WriteAtomic(filepath.Join(dir, "proc/mdstat"), []byte(mdstat), 0o644); err != nil {
		t.Fatal(err)
	}
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := New(sys, nil)
	v, err := a.Storage(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Pools) != 1 || v.Pools[0].Name != "md0" || v.Pools[0].State != "healthy" {
		t.Errorf("pools: %+v", v.Pools)
	}
	for _, s := range v.Sources {
		if s.Name == "mergerfs" && s.Error != "could not read the mount table: open /proc/mounts: no such file or directory" {
			t.Errorf("mergerfs source: %q", s.Error)
		}
	}
}

func TestBackupsCoverage(t *testing.T) {
	f := newFixture(t)
	for _, sub := range []string{"documents", "scans"} {
		if err := os.MkdirAll(filepath.Join(f.dir, "mnt", sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, sh := range []model.Share{f.share("media", "media"), f.share("documents", "documents"), f.share("scans", "scans")} {
		if _, err := f.app.CreateShareLatest(ctx, sh); err != nil {
			t.Fatal(err)
		}
	}
	snap := func(paths ...string) *backup.Snapshot { return &backup.Snapshot{Paths: paths} }
	media := filepath.Join(f.dir, "mnt", "media")
	docs := filepath.Join(f.dir, "mnt", "documents")
	known := backup.Report{Backups: []backup.Status{
		{Name: "offsite", State: "ok", CoverageKnown: true, LastSnapshot: snap(media, docs)},
	}}
	v, err := f.app.backupsView(known)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]any{"media": {"offsite", true}, "documents": {"offsite", true}, "scans": {"", true}}
	checkCover(t, v, want)
	if v.Problems == nil || len(v.Problems) != 0 {
		t.Errorf("problems: %#v", v.Problems)
	}

	// A borg backup could hold scans: not known. Covered shares stay known.
	known.Backups = append(known.Backups, backup.Status{Name: "local", State: "stale", Summary: "Last backup 4 days ago; expected within 36 hours."})
	v, err = f.app.backupsView(known)
	if err != nil {
		t.Fatal(err)
	}
	want["scans"] = [2]any{"", false}
	checkCover(t, v, want)
	if len(v.Problems) != 1 || v.Problems[0].Key != "backup:local:stale" {
		t.Errorf("problems: %#v", v.Problems)
	}

	// No backups: nothing is covered, and that is known.
	v, err = f.app.backupsView(backup.Report{Backups: []backup.Status{}})
	if err != nil {
		t.Fatal(err)
	}
	checkCover(t, v, map[string][2]any{"media": {"", true}, "documents": {"", true}, "scans": {"", true}})
}

func checkCover(t *testing.T, v BackupsView, want map[string][2]any) {
	t.Helper()
	if len(v.Shares) != len(want) {
		t.Fatalf("shares: %+v", v.Shares)
	}
	for _, s := range v.Shares {
		by := ""
		if len(s.Backups) > 0 {
			by = s.Backups[0]
		}
		if s.Backups == nil || want[s.Name] != [2]any{by, s.CoverageKnown} {
			t.Errorf("%s: %+v, want %v", s.Name, s, want[s.Name])
		}
	}
}

// A one-shot process checks once and makes restic's cache directory and
// borg's home 0700 next to the state file.
func TestBackupsOneShot(t *testing.T) {
	f := newFixture(t)
	f.app.Sys.Cfg.Backups = []system.BackupConfig{
		{Name: "offsite", Kind: "restic", Repository: "/r", MaxAgeHours: 36},
		{Name: "local", Kind: "borg", Repository: "/b", MaxAgeHours: 36},
	}
	v, err := f.app.Backups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The dev runner has no fake files: both tools are missing.
	if len(v.Problems) != 2 || v.Problems[0].Key != "backup:offsite:unchecked" || v.Problems[1].Key != "backup:local:unchecked" {
		t.Errorf("problems: %+v", v.Problems)
	}
	for _, d := range []string{"cache/restic", "borg"} {
		fi, err := os.Stat(filepath.Join(filepath.Dir(f.app.Sys.Cfg.StateFile), d))
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi, err)
		}
	}
	f.app.RecheckBackups() // no background check: nothing happens
}

// Summary is the quick answer: it never probes disks or checks backups.
func TestSummaryProbesNothing(t *testing.T) {
	f := newFixture(t)
	p := &countingProbe{}
	f.app.health.probe = p.probe
	f.app.Sys.Cfg.Backups = []system.BackupConfig{{Name: "offsite", Kind: "restic", Repository: "/r", MaxAgeHours: 36}}
	if _, err := f.app.Summary(ctx); err != nil {
		t.Fatal(err)
	}
	if p.runs.Load() != 0 || f.app.health.checker != nil {
		t.Errorf("summary probed storage (%d) or made a backup checker", p.runs.Load())
	}
	for _, c := range f.runner.Calls {
		if tool, _, _ := strings.Cut(c, " "); tool != "systemctl" && tool != "pdbedit" && tool != "getent" {
			t.Errorf("summary ran %q", c)
		}
	}
}

func TestRedactURLPassword(t *testing.T) {
	for in, want := range map[string]string{
		"rest:https://user:s3cret@backup.example.com:8000/repo": "rest:https://user:***@backup.example.com:8000/repo",
		"rest:https://user@backup.example.com/repo":             "rest:https://user@backup.example.com/repo",
		"s3:https://s3.example.com/bucket":                      "s3:https://s3.example.com/bucket",
		"ssh://borg@backup.example.com/./repo":                  "ssh://borg@backup.example.com/./repo",
		"/srv/restic":                                           "/srv/restic",
		"backup@pbs!diskyard@pbs.example.com:store":             "backup@pbs!diskyard@pbs.example.com:store",
		"rest:https://u:p@ss@h.example.com/x":                   "rest:https://u:***@h.example.com/x",
	} {
		if got := redactURLPassword(in); got != want {
			t.Errorf("%s: got %s", in, got)
		}
	}
	r := backup.Report{Backups: []backup.Status{{Name: "x", Repository: "rest:https://u:pw@h.example.com/r", Summary: "Could not open rest:https://u:pw@h.example.com/r"}}}
	f := newFixture(t)
	v, err := f.app.backupsView(r)
	if err != nil {
		t.Fatal(err)
	}
	if v.Backups[0].Repository != "rest:https://u:***@h.example.com/r" || strings.Contains(v.Backups[0].Summary, ":pw@") {
		t.Errorf("%+v", v.Backups[0])
	}
}
