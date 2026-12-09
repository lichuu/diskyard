package maint

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

func fixture(t testing.TB, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return string(data)
}

// feed gives text to fn line by line, ending lines at \r too, as JobExec
// does with SplitCR.
func feed(text string, fn func(string)) {
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n") {
		if l != "" && fn != nil {
			fn(l)
		}
	}
}

func TestParseDiff(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		complete, diff, all         bool
		removed, updated, added, eq int64
	}{
		{"diff-differences", true, true, false, 1, 1, 2, 18341},
		{"diff-none", true, false, false, 0, 0, 0, 18341},
		{"diff-removed", true, true, false, 212, 0, 0, 18129},
		{"diff-allmissing", true, true, true, 9221, 0, 0, 9120},
		{"diff-spoof", true, true, false, 0, 0, 1, 10},
	} {
		var d DiffSummary
		feed(fixture(t, tc.name+".stdout"), d.Line)
		feed(fixture(t, tc.name+".stderr"), d.Line)
		if d.Complete() != tc.complete || d.Differences != tc.diff || d.AllMissing != tc.all {
			t.Errorf("%s: %+v", tc.name, d)
		}
		if d.Counts["removed"] != tc.removed || d.Counts["updated"] != tc.updated || d.Counts["added"] != tc.added || d.Counts["equal"] != tc.eq {
			t.Errorf("%s: counts %v", tc.name, d.Counts)
		}
	}
	var d DiffSummary
	feed(fixture(t, "diff-allmissing.stderr"), d.Line)
	if !strings.Contains(d.Warning, "disk 'd2' at dir '/mnt/disk2/'") {
		t.Errorf("warning %q", d.Warning)
	}
}

func TestParseRun(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ok, stopped  bool
		errs         int64
		known        bool
		finalPercent float64
	}{
		{"sync-ok", true, false, 0, false, 100},
		{"sync-errors", false, false, 1, true, 100},
		{"sync-interrupted", false, true, 0, false, 37},
		{"scrub-ok", true, false, 0, false, 100},
		{"scrub-errors", false, false, 3, true, 100},
	} {
		var s RunSummary
		var steps []string
		fn := func(l string) {
			if s.Line(l) && (len(steps) == 0 || steps[len(steps)-1] != s.Step) {
				steps = append(steps, s.Step)
			}
		}
		feed(fixture(t, tc.name+".stdout"), fn)
		feed(fixture(t, tc.name+".stderr"), fn)
		n, known := s.ErrorCount()
		if s.EverythingOK != tc.ok || s.Interrupted != tc.stopped || n != tc.errs || known != tc.known {
			t.Errorf("%s: %+v n=%d", tc.name, s, n)
		}
		if s.Percent == nil || *s.Percent != tc.finalPercent {
			t.Errorf("%s: percent %v", tc.name, s.Percent)
		}
		if len(steps) == 0 {
			t.Errorf("%s: no steps", tc.name)
		}
	}
}

// A diff cut anywhere before its last line is never complete, and no
// prefix of any fixture makes a parser panic.
func TestTruncated(t *testing.T) {
	for _, name := range []string{"diff-differences.stdout", "diff-none.stdout", "diff-removed.stdout", "sync-ok.stdout", "scrub-errors.stdout"} {
		text := fixture(t, name)
		for i := 0; i < len(text); i++ {
			var d DiffSummary
			var s RunSummary
			feed(text[:i], func(l string) { d.Line(l); s.Line(l) })
			if strings.HasPrefix(name, "diff") && d.Complete() && i < len(text)-1 {
				t.Fatalf("%s cut at %d is complete", name, i)
			}
		}
	}
}

func FuzzParsers(f *testing.F) {
	for _, n := range []string{"diff-differences.stdout", "sync-ok.stdout", "scrub-errors.stdout", "diff-allmissing.stderr"} {
		f.Add(fixture(f, n))
	}
	f.Add("  99999999999999999999 removed")
	f.Add("101%, 5 MB")
	f.Fuzz(func(t *testing.T, s string) {
		var d DiffSummary
		var r RunSummary
		feed(s, func(l string) { d.Line(l); r.Line(l) })
		if r.Percent != nil && (*r.Percent < 0 || *r.Percent > 100) {
			t.Fatalf("percent %v", *r.Percent)
		}
		for k, v := range d.Counts {
			if v < 0 {
				t.Fatalf("%s %d", k, v)
			}
		}
		_, _ = parseSyncCompleted(s)
		_ = parseSnapraidConf(s)
	})
}

func TestSyncCompleted(t *testing.T) {
	if p, ok := parseSyncCompleted("2097152 / 8388608"); !ok || p != 25 {
		t.Errorf("%v %v", p, ok)
	}
	for _, s := range []string{"none", "delayed", "5 / 0", "9 / 5", "-1 / 5", ""} {
		if _, ok := parseSyncCompleted(s); ok {
			t.Errorf("%q", s)
		}
	}
}

func TestParseSnapraidConf(t *testing.T) {
	c := parseSnapraidConf(fixture(t, "snapraid.conf"))
	if len(c.content) != 3 || len(c.parity) != 1 || len(c.data) != 2 || c.data[1].name != "d2" || c.data[1].dir != "/mnt/disk2/" {
		t.Errorf("%+v", c)
	}
}

// fakeExec answers the programs a task runs.
type fakeExec struct {
	mu    sync.Mutex
	calls []string
	// answer returns stdout, stderr and the exit status; block makes the
	// command wait for ctx (a long sync), then print stop.
	answer func(line string) (stdout, stderr string, code int, block bool)
	stop   [2]string
}

func (f *fakeExec) Path(tool string) string { return "/usr/sbin/" + tool }

func (f *fakeExec) Run(ctx context.Context, c system.JobCommand) (int, error) {
	if err := system.CheckMaintCommand(c.Program, c.Args); err != nil {
		return -1, err
	}
	line := filepath.Base(c.Program) + " " + strings.Join(c.Args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	f.mu.Unlock()
	out, errs, code, block := f.answer(line)
	feed(out, c.Stdout)
	feed(errs, c.Stderr)
	if block {
		<-ctx.Done()
		feed(f.stop[0], c.Stdout)
		feed(f.stop[1], c.Stderr)
		return -1, context.Canceled
	}
	return code, nil
}

func (f *fakeExec) called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// snapraidHost makes a host root with the example configuration, its data
// disks and content files.
func snapraidHost(t *testing.T) string {
	root := t.TempDir()
	for _, d := range []string{"etc", "var/snapraid", "mnt/disk1", "mnt/disk2", "mnt/parity1"} {
		_ = os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	_ = os.WriteFile(filepath.Join(root, "etc/snapraid.conf"), []byte(fixture(t, "snapraid.conf")), 0o644)
	for _, c := range []string{"var/snapraid/snapraid.content", "mnt/disk1/snapraid.content", "mnt/disk2/snapraid.content"} {
		_ = os.WriteFile(filepath.Join(root, c), []byte("x"), 0o600)
	}
	return root
}

// mounted treats /mnt/diskN as mount points and everything else as one
// filesystem.
func mounted(unmounted ...string) func(a, b string) (bool, error) {
	return func(a, b string) (bool, error) {
		base := filepath.Base(a)
		for _, u := range unmounted {
			if base == u {
				return true, nil
			}
		}
		return !strings.HasPrefix(base, "disk"), nil
	}
}

func snapraidTask(t *testing.T, root, op string, fx *fakeExec) *Task {
	return &Task{Kind: system.PoolSnapRAID, Name: "snapraid", Op: op, StateDir: t.TempDir(), Root: root, Exec: fx, SameDevice: mounted()}
}

func snapraidAnswers(diff string, diffCode int, run string) func(string) (string, string, int, bool) {
	return func(line string) (string, string, int, bool) {
		switch {
		case strings.HasSuffix(line, " diff"):
			return fixtureText(diff + ".stdout"), fixtureText(diff + ".stderr"), diffCode, false
		case strings.Contains(line, " sync") || strings.Contains(line, " scrub"):
			code := 0
			if strings.Contains(run, "errors") {
				code = 1
			}
			return fixtureText(run + ".stdout"), fixtureText(run + ".stderr"), code, false
		}
		return "", "unexpected", 1, false
	}
}

func fixtureText(name string) string {
	data, _ := os.ReadFile(filepath.Join("testdata", name))
	return string(data)
}

func TestSnapraidSync(t *testing.T) {
	for _, tc := range []struct {
		name, diff string
		code       int
		run        string
		force      bool
		outcome    string
		result     string
		synced     bool
	}{
		{"ok", "diff-differences", 2, "sync-ok", false, OutcomeOK, "Sync finished: no errors.", true},
		{"nothing", "diff-none", 0, "sync-ok", false, OutcomeOK, "nothing changed", false},
		{"too many removed", "diff-removed", 2, "sync-ok", false, OutcomeRefused,
			"Sync refused: 212 files would be removed from parity, more than the 50 allowed. If that is expected, start the sync by hand and choose to sync anyway.", false},
		{"sync anyway", "diff-removed", 2, "sync-ok", true, OutcomeOK, "Sync finished: no errors.", true},
		{"all missing even with force", "diff-allmissing", 2, "sync-ok", true, OutcomeRefused, "disk 'd2' at dir '/mnt/disk2/' are now missing", false},
		{"errors", "diff-differences", 2, "sync-errors", false, OutcomeErrors, "1 file error, 0 I/O errors and 0 data errors", true},
		{"diff failed", "diff-none", 1, "sync-ok", false, OutcomeFailed, "exited with status 1", false},
		{"diff cut short", "diff-cut", 2, "sync-ok", false, OutcomeFailed, "did not print its summary", false},
	} {
		fx := &fakeExec{answer: snapraidAnswers(tc.diff, tc.code, tc.run)}
		task := snapraidTask(t, snapraidHost(t), system.OpSync, fx)
		task.Force = tc.force
		rec, err := task.Run(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if rec.Outcome != tc.outcome || !strings.Contains(rec.Result, tc.result) {
			t.Errorf("%s: %s %q", tc.name, rec.Outcome, rec.Result)
		}
		if got := fx.called("snapraid -c /etc/snapraid.conf sync") == 1; got != tc.synced {
			t.Errorf("%s: synced %v, calls %v", tc.name, got, fx.calls)
		}
		if rec.Finished == nil || rec.Trigger != sched.TriggerManual || rec.Force != tc.force {
			t.Errorf("%s: %+v", tc.name, rec)
		}
		hist, _ := ReadHistory(task.Dir())
		if len(hist) != 1 || hist[0].Outcome != tc.outcome {
			t.Errorf("%s: history %+v", tc.name, hist)
		}
		if tc.name == "too many removed" && (rec.Numbers == nil || *rec.Numbers.Removed != 212) {
			t.Errorf("numbers %+v", rec.Numbers)
		}
	}
}

func TestSnapraidGuards(t *testing.T) {
	fx := &fakeExec{answer: snapraidAnswers("diff-none", 0, "sync-ok")}
	run := func(root string, same func(a, b string) (bool, error)) Record {
		task := snapraidTask(t, root, system.OpSync, fx)
		if same != nil {
			task.SameDevice = same
		}
		rec, err := task.Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	// A data disk that is not mounted.
	rec := run(snapraidHost(t), mounted("disk2"))
	if rec.Outcome != OutcomeRefused || !strings.Contains(rec.Result, "data disk d2 (/mnt/disk2) is not mounted") {
		t.Errorf("unmounted: %+v", rec)
	}
	// A data disk's directory missing.
	root := snapraidHost(t)
	_ = os.RemoveAll(filepath.Join(root, "mnt/disk1"))
	if rec := run(root, nil); rec.Outcome != OutcomeRefused || !strings.Contains(rec.Result, "data disk d1 (/mnt/disk1) is not there") {
		t.Errorf("missing dir: %+v", rec)
	}
	// One content file missing while the others are there.
	root = snapraidHost(t)
	_ = os.Remove(filepath.Join(root, "mnt/disk2/snapraid.content"))
	if rec := run(root, nil); rec.Outcome != OutcomeRefused || !strings.Contains(rec.Result, "content file /mnt/disk2/snapraid.content is missing") {
		t.Errorf("content: %+v", rec)
	}
	// No content file at all: the first sync goes ahead.
	root = snapraidHost(t)
	for _, c := range []string{"var/snapraid/snapraid.content", "mnt/disk1/snapraid.content", "mnt/disk2/snapraid.content"} {
		_ = os.Remove(filepath.Join(root, c))
	}
	if rec := run(root, nil); rec.Outcome != OutcomeOK {
		t.Errorf("first sync: %+v", rec)
	}
	// ...but a scrub needs one.
	task := snapraidTask(t, root, system.OpScrub, fx)
	if rec, _ := task.Run(context.Background()); rec.Outcome != OutcomeRefused || !strings.Contains(rec.Result, "run a sync first") {
		t.Errorf("scrub first: %+v", rec)
	}
	// No configuration.
	root = snapraidHost(t)
	_ = os.Remove(filepath.Join(root, "etc/snapraid.conf"))
	if rec := run(root, nil); rec.Outcome != OutcomeRefused || strings.Contains(rec.Result, root) {
		t.Errorf("no conf: %+v", rec)
	}
	// diff never ran in any refused case.
	if n := fx.called("snapraid -c /etc/snapraid.conf diff"); n != 1 {
		t.Errorf("diff ran %d times", n)
	}
}

func TestSnapraidScrubAndStop(t *testing.T) {
	fx := &fakeExec{answer: snapraidAnswers("", 0, "scrub-errors")}
	task := snapraidTask(t, snapraidHost(t), system.OpScrub, fx)
	pct, older := 12, 30
	task.Entry = system.MaintenanceConfig{ScrubPercent: &pct, ScrubOlderThanDays: &older}
	rec, _ := task.Run(context.Background())
	if rec.Outcome != OutcomeErrors || *rec.Numbers.DataErrors != 3 || fx.called("snapraid -c /etc/snapraid.conf scrub -p 12 -o 30") != 1 {
		t.Errorf("%+v %v", rec, fx.calls)
	}
	// A sync stopped part way.
	fx = &fakeExec{answer: func(line string) (string, string, int, bool) {
		if strings.HasSuffix(line, " diff") {
			return fixtureText("diff-differences.stdout"), "", 2, false
		}
		return "Syncing...\n0%, 0 MB\r37%, 820 MB, 1 MB/s\r", "", 0, true
	}, stop: [2]string{"Saving state to /var/snapraid/snapraid.content...\n", "\nStopping for interruption at block 1913\n"}}
	task = snapraidTask(t, snapraidHost(t), system.OpSync, fx)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for i := 0; i < 500; i++ {
			if r, _ := ReadRecord(task.Dir(), system.OpSync); r != nil && r.Step == "syncing" && r.Percent != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	rec, _ = task.Run(ctx)
	if rec.Outcome != OutcomeStopped || !strings.Contains(rec.Result, "Sync stopped") {
		t.Errorf("stop: %+v", rec)
	}
}

func zpoolDone(errors int) string {
	at := time.Now().Add(time.Second).Format("Mon Jan _2 15:04:05 2006")
	return strings.Replace(fixtureText("zpool-idle.txt"), "with 0 errors on Sun Nov  1 04:02:03 2026", "with "+strconv.Itoa(errors)+" errors on "+at, 1)
}

func zfsTask(t *testing.T, fx *fakeExec) *Task {
	return &Task{Kind: system.PoolZFS, Name: "tank", Op: system.OpScrub, StateDir: t.TempDir(), Exec: fx, Poll: 30 * time.Millisecond}
}

// zfsHost answers zpool status with each of statuses in turn, the last
// repeated.
func zfsHost(statuses ...string) *fakeExec {
	i := 0
	var mu sync.Mutex
	return &fakeExec{answer: func(line string) (string, string, int, bool) {
		switch line {
		case "zpool scrub tank", "zpool scrub -s tank":
			return "", "", 0, false
		case "zpool status -p tank":
			mu.Lock()
			defer mu.Unlock()
			s := statuses[min(i, len(statuses)-1)]
			i++
			return s, "", 0, false
		}
		return "", "unexpected " + line, 2, false
	}}
}

func TestZFSScrub(t *testing.T) {
	fx := zfsHost(fixtureText("zpool-idle.txt"), fixtureText("zpool-running.txt"), zpoolDone(0))
	rec, err := zfsTask(t, fx).Run(context.Background())
	if err != nil || rec.Outcome != OutcomeOK || rec.Result != "Scrub finished: no errors." || fx.called("zpool scrub tank") != 1 {
		t.Errorf("%v %+v %v", err, rec, fx.calls)
	}
	fx = zfsHost(fixtureText("zpool-idle.txt"), zpoolDone(3))
	rec, _ = zfsTask(t, fx).Run(context.Background())
	if rec.Outcome != OutcomeErrors || !strings.Contains(rec.Result, "3 errors found. zpool status -v tank") || *rec.Numbers.Errors != 3 {
		t.Errorf("errors: %+v", rec)
	}
	// Damage repaired from the mirror: no "errors", but not ok either.
	// zpool status -p prints exact bytes; without -p, a size.
	for _, repaired := range []string{"41943040", "40.0M"} {
		fx = zfsHost(fixtureText("zpool-idle.txt"), strings.Replace(zpoolDone(0), "repaired 0B", "repaired "+repaired, 1))
		rec, _ = zfsTask(t, fx).Run(context.Background())
		if rec.Outcome != OutcomeErrors || !strings.Contains(rec.Result, "repaired 40.0 MiB of it") || *rec.Numbers.RepairedBytes != 41943040 || *rec.Numbers.Errors != 0 {
			t.Errorf("repaired %s: %+v", repaired, rec)
		}
	}
	// Refused while resilvering, and zpool scrub never runs.
	fx = zfsHost(fixtureText("zpool-resilver.txt"))
	rec, _ = zfsTask(t, fx).Run(context.Background())
	if rec.Outcome != OutcomeRefused || !strings.Contains(rec.Result, "resilvering") || fx.called("zpool scrub") != 0 {
		t.Errorf("resilver: %+v %v", rec, fx.calls)
	}
	// Refused when a scrub is already running.
	fx = zfsHost(fixtureText("zpool-running.txt"))
	if rec, _ = zfsTask(t, fx).Run(context.Background()); rec.Outcome != OutcomeRefused || fx.called("zpool scrub") != 0 {
		t.Errorf("running: %+v", rec)
	}
	// Unknown pool.
	fx = &fakeExec{answer: func(string) (string, string, int, bool) { return "", "cannot open 'tank': no such pool", 1, false }}
	if rec, _ = zfsTask(t, fx).Run(context.Background()); rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "does not know a pool named tank") {
		t.Errorf("no pool: %+v", rec)
	}
	// Stopped: zpool scrub -s runs.
	fx = zfsHost(fixtureText("zpool-idle.txt"), fixtureText("zpool-running.txt"))
	task := zfsTask(t, fx)
	// Stopped once the record shows the scrub's progress, however long the
	// machine takes to get there: a fixed delay stopped it before the first
	// look on a slow one.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if r, _ := ReadRecord(task.Dir(), system.OpScrub); r != nil && r.Percent != nil {
				break
			}
		}
		cancel()
	}()
	rec, _ = task.Run(ctx)
	if rec.Outcome != OutcomeStopped || rec.Result != "Scrub stopped at 25%; start it again to check the whole pool." || fx.called("zpool scrub -s tank") != 1 {
		t.Errorf("stop: %+v %v", rec, fx.calls)
	}
}

// mdHost makes /sys for one array under a temporary root.
func mdHost(t *testing.T, level string, attrs map[string]string) string {
	root := t.TempDir()
	dev := filepath.Join(root, "sys/devices/virtual/block/md0/md")
	_ = os.MkdirAll(dev, 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys/block"), 0o755)
	_ = os.Symlink("../devices/virtual/block/md0", filepath.Join(root, "sys/block/md0"))
	base := map[string]string{"level": level, "sync_action": "idle", "sync_completed": "none", "mismatch_cnt": "0", "degraded": "0", "array_state": "clean"}
	for k, v := range attrs {
		base[k] = v
	}
	for k, v := range base {
		if v != "-" {
			_ = os.WriteFile(filepath.Join(dev, k), []byte(v+"\n"), 0o644)
		}
	}
	return root
}

// setAttr replaces an attribute in one step, as sysfs does: a reader never
// sees the file empty between the truncation and the write.
func setAttr(root, attr, v string) {
	p := filepath.Join(root, "sys/devices/virtual/block/md0/md", attr)
	_ = os.WriteFile(p+".new", []byte(v+"\n"), 0o644)
	_ = os.Rename(p+".new", p)
}

func mdTask(t *testing.T, root string) *Task {
	return &Task{Kind: system.PoolMD, Name: "md0", Op: system.OpCheck, StateDir: t.TempDir(), Root: root, Exec: &fakeExec{}, Poll: 60 * time.Millisecond}
}

// kernel plays the md driver: once check is written, it reports progress,
// then finishes with the mismatch count.
func kernel(root, mismatches string) {
	attr := func() string {
		d, _ := os.ReadFile(filepath.Join(root, "sys/devices/virtual/block/md0/md/sync_action"))
		return strings.TrimSpace(string(d))
	}
	for i := 0; i < 400 && attr() != "check"; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	setAttr(root, "sync_completed", "50 / 100")
	time.Sleep(100 * time.Millisecond)
	setAttr(root, "mismatch_cnt", mismatches)
	setAttr(root, "sync_completed", "none")
	setAttr(root, "sync_action", "idle")
}

func TestMDCheck(t *testing.T) {
	root := mdHost(t, "raid1", nil)
	go kernel(root, "0")
	task := mdTask(t, root)
	rec, err := task.Run(context.Background())
	if err != nil || rec.Outcome != OutcomeOK || rec.Result != "Check finished: no mismatched sectors." {
		t.Errorf("%v %+v", err, rec)
	}
	root = mdHost(t, "raid1", nil)
	go kernel(root, "128")
	rec, _ = mdTask(t, root).Run(context.Background())
	if rec.Outcome != OutcomeErrors || !strings.HasPrefix(rec.Result, "Check finished: 128 mismatched sectors; on raid1 this can be harmless") || *rec.Numbers.MismatchCount != 128 {
		t.Errorf("mismatch: %+v", rec)
	}
	for _, tc := range []struct {
		level string
		attrs map[string]string
		want  string
	}{
		{"raid1", map[string]string{"degraded": "1"}, "degraded (1 member missing)"},
		{"raid5", map[string]string{"sync_action": "recover"}, "busy with a recover"},
		{"raid5", map[string]string{"sync_action": "resync"}, "busy with a resync"},
		{"raid1", map[string]string{"sync_action": "check"}, "already running"},
		{"raid0", map[string]string{"sync_action": "-"}, "no redundancy"},
		{"raid1", map[string]string{"array_state": "inactive"}, "not running"},
	} {
		root := mdHost(t, tc.level, tc.attrs)
		rec, _ := mdTask(t, root).Run(context.Background())
		if rec.Outcome != OutcomeRefused || !strings.Contains(rec.Result, tc.want) {
			t.Errorf("%v: %+v", tc.attrs, rec)
		}
		if got, _ := system.ReadMDAttr(root, "md0", "sync_action"); tc.attrs["sync_action"] == "" && got != "idle" {
			t.Errorf("%v: wrote %q", tc.attrs, got)
		}
	}
	// Stopped: idle is written.
	root = mdHost(t, "raid6", nil)
	task = mdTask(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	rec, _ = task.Run(ctx)
	if got, _ := system.ReadMDAttr(root, "md0", "sync_action"); rec.Outcome != OutcomeStopped || got != "idle" {
		t.Errorf("stop: %+v %q", rec, got)
	}
}

// The percent of a running check comes from /proc/mdstat, which moves with
// every block; sync_completed moves only in sixteenths, so a small array
// sat at 0% for its whole check before. The first percent is in the record
// at once, and a stop says where it stopped.
func TestMDCheckPercent(t *testing.T) {
	mdstat := "Personalities : [raid1]\n" +
		"md1 : active raid1 sdd[1] sdc[0]\n      1000 blocks super 1.2 [2/2] [UU]\n      [=>...]  check = 9.0% (90/1000)\n\n" +
		"md0 : active raid1 loop1[1] loop0[0]\n      262080 blocks super 1.2 [2/2] [UU]\n" +
		"      [=======>.............]  check = 37.4% (98112/262080) finish=1.3min speed=2000K/sec\n\nunused devices: <none>\n"
	if p, ok := mdstatPercent(mdstat, "md0"); !ok || p != 37.4 {
		t.Errorf("md0 %v %v", p, ok)
	}
	if p, ok := mdstatPercent(mdstat, "md1"); !ok || p != 9 {
		t.Errorf("md1 %v %v", p, ok)
	}
	if _, ok := mdstatPercent(mdstat, "md2"); ok {
		t.Error("md2 found")
	}
	if _, ok := mdstatPercent("md0 : active raid1 a[0] b[1]\n      resync = 12.0% (1/8)\n", "md0"); ok {
		t.Error("a resync read as a check")
	}

	root := mdHost(t, "raid1", map[string]string{"sync_completed": "0 / 524160"})
	_ = os.MkdirAll(filepath.Join(root, "proc"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "proc/mdstat"), []byte(mdstat), 0o644)
	task := mdTask(t, root)
	task.Poll = 600 * time.Millisecond // first look after 100 ms
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Record)
	go func() {
		rec, _ := task.Run(ctx)
		done <- rec
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if r, err := ReadRecord(task.Dir(), system.OpCheck); err == nil && r != nil && r.Percent != nil {
			if *r.Percent != 37.4 {
				t.Errorf("percent %v", *r.Percent)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no percent in the record")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if rec := <-done; rec.Outcome != OutcomeStopped || rec.Result != "Check stopped at 37%; start it again to check the whole array." {
		t.Errorf("stop: %+v", rec)
	}
}

// The record is the only state: a run that keeps going while another
// process (the daemon, restarted) reads it is running; a run whose process
// died is interrupted; a second run on the same pool cannot start.
func TestStateAcrossRestart(t *testing.T) {
	old := sched.LockWait
	sched.LockWait = 20 * time.Millisecond
	defer func() { sched.LockWait = old }()
	root := mdHost(t, "raid1", nil)
	task := mdTask(t, root)
	done := make(chan Record)
	go func() {
		rec, _ := task.Run(context.Background())
		done <- rec
	}()
	var seen *Record
	for i := 0; i < 400; i++ {
		r, _ := ReadRecord(task.Dir(), system.OpCheck)
		if r != nil && r.Outcome == OutcomeRunning && r.Step == "checking" {
			seen = Effective(r, sched.Held(task.Dir()))
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if seen == nil || seen.Outcome != OutcomeRunning {
		t.Fatalf("running record: %+v", seen)
	}
	other := &Task{Kind: system.PoolMD, Name: "md0", Op: system.OpCheck, StateDir: task.StateDir, Root: root, Exec: &fakeExec{}}
	if _, err := other.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "another operation on md0 is running") {
		t.Errorf("second run: %v", err)
	}
	go kernel(root, "0")
	rec := <-done
	if rec.Outcome != OutcomeOK {
		t.Errorf("%+v", rec)
	}
	r, _ := ReadRecord(task.Dir(), system.OpCheck)
	if e := Effective(r, sched.Held(task.Dir())); e.Outcome != OutcomeOK {
		t.Errorf("after: %+v", e)
	}
	// A record left running by a killed process.
	r.Outcome = OutcomeRunning
	r.Finished = nil
	_ = WriteRecord(task.Dir(), *r)
	if e := Effective(r, sched.Held(task.Dir())); e.Outcome != OutcomeFailed || e.Result != Interrupted {
		t.Errorf("killed: %+v", e)
	}
}

func TestRequestReachesRecord(t *testing.T) {
	root := snapraidHost(t)
	fx := &fakeExec{answer: snapraidAnswers("diff-removed", 2, "sync-ok")}
	task := snapraidTask(t, root, system.OpSync, fx)
	_ = sched.WriteRequest(task.Dir(), system.OpSync, sched.Request{Trigger: sched.TriggerManual, At: time.Now(), By: "alice", Force: true})
	task.Unit = "diskyard-maintenance@snapraid-sync-snapraid.service"
	rec, _ := task.Run(context.Background())
	if rec.By != "alice" || !rec.Force || rec.Outcome != OutcomeOK || rec.Unit != task.Unit {
		t.Errorf("%+v", rec)
	}
	// A scheduled run never forces.
	_ = sched.WriteRequest(task.Dir(), system.OpSync, sched.Request{Trigger: sched.TriggerSchedule, At: time.Now(), Force: true})
	rec, _ = task.Run(context.Background())
	if rec.Force || rec.Outcome != OutcomeRefused || rec.Trigger != sched.TriggerSchedule {
		t.Errorf("schedule: %+v", rec)
	}
	log, _, _ := sched.ReadLogTail(filepath.Join(task.Dir(), LogFile(system.OpSync)), 1<<20)
	if !strings.Contains(log, "sync of snapraid started (schedule)") {
		t.Errorf("log %q", log)
	}
}
