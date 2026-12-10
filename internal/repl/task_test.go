package repl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// testHost is the share's side on fake volumes.
type testHost struct {
	vols *system.FakeVolumes
	vol  system.Volume
}

func (h *testHost) InspectFolder(context.Context, string) (system.Volume, error) { return h.vol, nil }
func (h *testHost) ListSnapshots(ctx context.Context, v system.Volume) ([]system.VolumeSnapshot, error) {
	return h.vols.Snapshots(ctx, v)
}
func (h *testHost) TakeSnapshot(ctx context.Context, v system.Volume, name string) error {
	return h.vols.Snapshot(ctx, v, name)
}
func (h *testHost) RemoveSnapshot(ctx context.Context, v system.Volume, name string) error {
	return h.vols.DeleteSnapshot(ctx, v, name)
}

type rig struct {
	t     *testing.T
	root  string
	vols  *system.FakeVolumes
	fake  *FakeExec
	keys  Keys
	host  *testHost
	task  *Task
	clock time.Time
}

func day(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }

func dname(d int) string { return model.SnapshotName(model.SnapDaily, day(d)) }

func newRig(t *testing.T, btrfs bool) *rig {
	t.Helper()
	oldFull, oldIncr, oldRate := fakeFullSize, fakeIncrSize, fakeRate
	fakeFullSize, fakeIncrSize, fakeRate = 96<<10, 32<<10, 64<<20
	t.Cleanup(func() { fakeFullSize, fakeIncrSize, fakeRate = oldFull, oldIncr, oldRate })
	root := t.TempDir()
	r := &rig{t: t, root: root, clock: day(5).Add(time.Hour)}
	r.vols = &system.FakeVolumes{File: filepath.Join(root, "volumes.json"), Root: root}
	data := system.FakeVolumeData{}
	tg := system.ReplicationTarget{Host: "backup.example.com", User: "diskyard", Dataset: "tank/copies/media"}
	server := FakeServer{Host: "backup.example.com", HostKey: FakeHostKey("backup"), Datasets: []FakeFarDataset{{Name: "tank/copies", Snapshots: []FakeFarSnap{}}}}
	if btrfs {
		_ = os.MkdirAll(filepath.Join(root, "srv/archive"), 0o755)
		data.Btrfs = []system.FakeBtrfs{{Mountpoint: "/srv"}}
		data.Subvolumes = []system.FakeSubvolume{{Path: "/srv/archive", ID: 256, Snapshots: []system.FakeSnapshot{{Name: dname(1), Created: day(1)}, {Name: dname(2), Created: day(2)}}}}
		r.host = &testHost{vols: r.vols, vol: system.Volume{Path: "/srv/archive", Kind: system.KindSubvolume, Filesystem: "btrfs"}}
		tg = system.ReplicationTarget{Host: "backup.example.com", User: "root", Path: "/srv/copies/archive"}
		server.Folders = []FakeFarFolder{{Path: "/srv/copies/archive", Subvolumes: []FakeFarSubvol{}}}
	} else {
		_ = os.MkdirAll(filepath.Join(root, "mnt/media"), 0o755)
		data.Datasets = []system.FakeDataset{{Name: "tank/media", Mountpoint: "/mnt/media", Snapshots: []system.FakeSnapshot{
			{Name: dname(1), Created: day(1)}, {Name: "before-upgrade", Created: day(1).Add(time.Hour)}, {Name: dname(2), Created: day(2)}}}}
		r.host = &testHost{vols: r.vols, vol: system.Volume{Path: "/mnt/media", Kind: system.KindDataset, Filesystem: "zfs", Dataset: "tank/media"}}
	}
	if err := system.WriteFakeVolumes(r.vols.File, data); err != nil {
		t.Fatal(err)
	}
	r.keys = Keys{Dir: filepath.Join(root, "secrets")}
	r.fake = &FakeExec{File: filepath.Join(root, "replication.json"), Volumes: r.vols, Keys: r.keys}
	if err := WriteFakeData(r.fake.File, FakeData{Servers: []FakeServer{server}}); err != nil {
		t.Fatal(err)
	}
	if _, made, err := EnsureKey(context.Background(), r.fake, r.keys); err != nil || !made {
		t.Fatalf("key: %v %v", made, err)
	}
	keys, err := Scan(context.Background(), r.fake, "backup.example.com", 0)
	if err != nil || len(keys) != 1 {
		t.Fatalf("scan: %v %v", keys, err)
	}
	if err := Trust(r.keys, "backup.example.com", 22, keys[0]); err != nil {
		t.Fatal(err)
	}
	r.task = &Task{Share: "media", Path: r.host.vol.Path, Scheduled: true, StateDir: filepath.Join(root, "state"),
		Entry: system.ReplicationConfig{Share: "media", Target: tg}, Host: r.host, Exec: r.fake, Keys: r.keys,
		Now: func() time.Time { return r.clock }, SaveEvery: time.Millisecond}
	return r
}

func (r *rig) run(ctx context.Context) Record {
	r.t.Helper()
	rec, err := r.task.Run(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	return rec
}

func (r *rig) server(do func(s *FakeServer)) {
	r.t.Helper()
	if err := r.fake.change(func(d *FakeData) error {
		do(&d.Servers[0])
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) far() FakeServer {
	d, err := ReadFakeData(r.fake.File)
	if err != nil {
		r.t.Fatal(err)
	}
	return d.Servers[0]
}

func (r *rig) farNames() string {
	srv := r.far()
	s := &srv
	var out []string
	if ds := s.dataset("tank/copies/media"); ds != nil {
		for _, sn := range ds.Snapshots {
			out = append(out, sn.Name)
		}
	}
	for _, fo := range s.Folders {
		for _, sv := range fo.Subvolumes {
			if sv.ReadOnly {
				out = append(out, sv.Name)
			}
		}
	}
	return strings.Join(out, " ")
}

func (r *rig) take(d int) {
	r.t.Helper()
	if err := r.vols.Snapshot(context.Background(), r.host.vol, dname(d)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) drop(name string) {
	r.t.Helper()
	if err := r.vols.DeleteSnapshot(context.Background(), r.host.vol, name); err != nil {
		r.t.Fatal(err)
	}
}

func TestZFSFirstRunIncrementalAndBookmark(t *testing.T) {
	r := newRig(t, false)
	rec := r.run(context.Background())
	if rec.Outcome != OutcomeOK || strings.Join(rec.Sent, " ") != dname(1)+" "+dname(2) || rec.BytesSent < fakeFullSize+fakeIncrSize {
		t.Fatalf("first run %+v", rec)
	}
	if r.farNames() != dname(1)+" "+dname(2) {
		t.Errorf("copy has %s; another tool's snapshot must not be sent", r.farNames())
	}
	if rec.Snapshot != dname(2) || rec.SnapshotTime == nil || !rec.SnapshotTime.Equal(day(2)) || rec.Kind != "zfs" {
		t.Errorf("record %+v", rec)
	}
	d, _ := ReadFakeData(r.fake.File)
	if len(d.Bookmarks) != 1 || d.Bookmarks[0].Name != dname(2) {
		t.Errorf("bookmarks %+v", d.Bookmarks)
	}
	// Nothing new.
	if rec := r.run(context.Background()); rec.Outcome != OutcomeOK || len(rec.Sent) != 0 || !strings.Contains(rec.Result, "up to date") {
		t.Errorf("second run %+v", rec)
	}
	// The pruner deletes what was sent; the bookmark carries the next one.
	r.take(3)
	r.drop(dname(2))
	r.drop(dname(1))
	rec = r.run(context.Background())
	if rec.Outcome != OutcomeOK || strings.Join(rec.Sent, " ") != dname(3) || rec.BytesSent < fakeIncrSize || rec.BytesSent > fakeIncrSize+1024 {
		t.Fatalf("from the bookmark %+v", rec)
	}
	if !strings.Contains(readLog(t, r), "-i 'tank/media#"+dname(2)) {
		t.Errorf("not sent from the bookmark:\n%s", readLog(t, r))
	}
	d, _ = ReadFakeData(r.fake.File)
	if len(d.Bookmarks) != 1 || d.Bookmarks[0].Name != dname(3) {
		t.Errorf("old bookmark kept: %+v", d.Bookmarks)
	}
	hist, err := ReadHistory(r.task.Dir())
	if err != nil || len(hist) != 3 {
		t.Errorf("history %d %v", len(hist), err)
	}
}

func readLog(t *testing.T, r *rig) string {
	data, err := os.ReadFile(filepath.Join(r.task.Dir(), LogFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestZFSStopAndResume(t *testing.T) {
	r := newRig(t, false)
	r.server(func(s *FakeServer) { s.Rate = 64 << 10 }) // 1.5 s for the first stream
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	rec := r.run(ctx)
	if rec.Outcome != OutcomeStopped || rec.Sending != dname(1) || !strings.Contains(rec.Result, "resumes where it stopped") {
		t.Fatalf("stopped run %+v", rec)
	}
	far := r.far()
	ds := far.dataset("tank/copies/media")
	if ds == nil || ds.ResumeToken == "" || len(ds.Snapshots) != 0 {
		t.Fatalf("partial state %+v", ds)
	}
	r.server(func(s *FakeServer) { s.Rate = 0 })
	rec = r.run(context.Background())
	if rec.Outcome != OutcomeOK || !rec.Resumed || strings.Join(rec.Sent, " ") != dname(1)+" "+dname(2) {
		t.Fatalf("resumed run %+v", rec)
	}
	if rec.BytesSent >= fakeFullSize+fakeIncrSize {
		t.Errorf("the resume sent everything again: %d", rec.BytesSent)
	}
	if r.farNames() != dname(1)+" "+dname(2) {
		t.Errorf("copy %s", r.farNames())
	}
	if c, _ := ReadCopy(r.task.Dir(), r.task.Entry.Target.String()); c.InFlight != "" || len(c.Sent) != 2 {
		t.Errorf("copy.json %+v", c)
	}
}

func TestZFSDivergedChangesNothing(t *testing.T) {
	r := newRig(t, false)
	r.run(context.Background())
	r.take(3)
	r.server(func(s *FakeServer) { s.dataset("tank/copies/media").Modified = true })
	rec := r.run(context.Background())
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "was changed") || !strings.Contains(rec.Result, "Roll the copy back") {
		t.Fatalf("%+v", rec)
	}
	if r.farNames() != dname(1)+" "+dname(2) {
		t.Errorf("copy changed: %s", r.farNames())
	}
	// A snapshot made there.
	r.server(func(s *FakeServer) {
		ds := s.dataset("tank/copies/media")
		ds.Modified = false
		ds.Snapshots = append(ds.Snapshots, FakeFarSnap{Name: "made-there", GUID: "12345", TXG: 1 << 40, Created: day(4)})
	})
	rec = r.run(context.Background())
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "made-there") {
		t.Fatalf("%+v", rec)
	}
}

func TestSSHFailures(t *testing.T) {
	r := newRig(t, false)
	r.server(func(s *FakeServer) { s.HostKey = FakeHostKey("someone else") })
	if rec := r.run(context.Background()); rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "host key of backup.example.com has changed") {
		t.Errorf("changed key %+v", rec)
	}
	if keys, _ := Trusted(r.keys, "backup.example.com", 22); len(keys) != 1 || keys[0].Type+" "+keys[0].Key != FakeHostKey("backup") {
		t.Errorf("the changed key was accepted: %+v", keys)
	}
	r.server(func(s *FakeServer) { s.HostKey, s.Unreachable = FakeHostKey("backup"), true })
	if rec := r.run(context.Background()); rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "is unreachable") {
		t.Errorf("unreachable %+v", rec)
	}
	r.server(func(s *FakeServer) { s.Unreachable = false })
	if err := Forget(r.keys, "backup.example.com", 22); err != nil {
		t.Fatal(err)
	}
	if rec := r.run(context.Background()); rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "is not trusted yet") {
		t.Errorf("unknown key %+v", rec)
	}
	if r.farNames() != "" {
		t.Errorf("copy %s", r.farNames())
	}
}

func TestNoScheduleTakesOwnSnapshot(t *testing.T) {
	r := newRig(t, false)
	r.task.Scheduled = false
	rec := r.run(context.Background())
	own := model.SnapshotName(model.SnapDaily, r.clock)
	if rec.Outcome != OutcomeOK || rec.Taken != own || rec.Sent[len(rec.Sent)-1] != own {
		t.Fatalf("%+v", rec)
	}
	// Run now again in the same second: no second snapshot of that name.
	if rec = r.run(context.Background()); rec.Outcome != OutcomeOK || rec.Taken != own {
		t.Fatalf("same second %+v", rec)
	}
	r.clock = r.clock.Add(24 * time.Hour)
	rec = r.run(context.Background())
	if rec.Outcome != OutcomeOK || len(rec.Sent) != 1 {
		t.Fatalf("%+v", rec)
	}
	list, _ := r.vols.Snapshots(context.Background(), r.host.vol)
	var names []string
	for _, s := range list {
		names = append(names, s.Name)
	}
	got := strings.Join(names, " ")
	if strings.Contains(got, own) || !strings.Contains(got, rec.Taken) || !strings.Contains(got, "before-upgrade") || !strings.Contains(got, dname(1)) {
		t.Errorf("the run's earlier snapshot is not the only one removed: %s", got)
	}
}

func TestPruneTheCopy(t *testing.T) {
	r := newRig(t, false)
	r.take(3)
	r.take(4)
	keep := system.SnapshotKeep{Daily: 2}
	r.task.Entry.Keep = &keep
	rec := r.run(context.Background())
	if rec.Outcome != OutcomeOK || strings.Join(rec.Removed, " ") != dname(1)+" "+dname(2) {
		t.Fatalf("%+v", rec)
	}
	if r.farNames() != dname(3)+" "+dname(4) {
		t.Errorf("copy %s", r.farNames())
	}
}

func TestBtrfsRunStopAndDiverged(t *testing.T) {
	r := newRig(t, true)
	rec := r.run(context.Background())
	if rec.Outcome != OutcomeOK || rec.Kind != "btrfs" || strings.Join(rec.Sent, " ") != dname(1)+" "+dname(2) {
		t.Fatalf("first %+v", rec)
	}
	if !strings.Contains(readLog(t, r), "btrfs send -q -p /srv/archive/.snapshots/"+dname(1)+" /srv/archive/.snapshots/"+dname(2)) {
		t.Errorf("the second was not incremental:\n%s", readLog(t, r))
	}
	r.take(3)
	r.server(func(s *FakeServer) { s.Rate = 16 << 10 })
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	if rec := r.run(ctx); rec.Outcome != OutcomeStopped {
		t.Fatalf("stopped %+v", rec)
	}
	r.server(func(s *FakeServer) { s.Rate = 0 })
	rec = r.run(context.Background())
	if rec.Outcome != OutcomeOK || strings.Join(rec.Sent, " ") != dname(3) || !strings.Contains(readLog(t, r), "deleting it to send it again") {
		t.Fatalf("after the stop %+v\n%s", rec, readLog(t, r))
	}
	// A subvolume of that name that did not come from here.
	r.take(4)
	r.server(func(s *FakeServer) {
		s.Folders[0].Subvolumes = append(s.Folders[0].Subvolumes, FakeFarSubvol{Name: dname(4), UUID: "x", ReceivedUUID: "other", ReadOnly: true})
	})
	rec = r.run(context.Background())
	if rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "didn't come from this share") {
		t.Fatalf("diverged %+v", rec)
	}
}

func TestBusyAndInterrupted(t *testing.T) {
	r := newRig(t, false)
	rec := Record{Outcome: OutcomeRunning}
	if e := Effective(&rec, false); e.Outcome != OutcomeFailed || e.Result != Interrupted {
		t.Errorf("%+v", e)
	}
	if e := Effective(&rec, true); e.Outcome != OutcomeRunning {
		t.Errorf("%+v", e)
	}
	r.task.Path = ""
	if rec := r.run(context.Background()); rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "no longer exists") {
		t.Errorf("%+v", rec)
	}
	r.task.Path = "/mnt/media"
	r.host.vol.Kind = system.KindDirectory
	if rec := r.run(context.Background()); rec.Outcome != OutcomeFailed || !strings.Contains(rec.Result, "Use a backup for a plain folder") {
		t.Errorf("%+v", rec)
	}
}
