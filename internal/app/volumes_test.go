package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/sched"
	"diskyard/internal/snap"
	"diskyard/internal/system"
)

// volumeFixture is a fixture whose mnt is ZFS pool tank, with Btrfs
// (without quotas) at mnt/btr.
func volumeFixture(t *testing.T) *fixture {
	t.Helper()
	f := folderFixture(t)
	mnt := filepath.Join(f.dir, "mnt")
	if err := os.MkdirAll(filepath.Join(mnt, "btr"), 0o755); err != nil {
		t.Fatal(err)
	}
	fv := &system.FakeVolumes{File: filepath.Join(f.dir, "volumes.json")}
	err := system.WriteFakeVolumes(fv.File, system.FakeVolumeData{
		Datasets: []system.FakeDataset{{Name: "tank", Mountpoint: mnt}},
		Btrfs:    []system.FakeBtrfs{{Mountpoint: filepath.Join(mnt, "btr")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.app.Sys.Volumes = fv
	return f
}

func TestDatasetShareFlow(t *testing.T) {
	f := volumeFixture(t)
	p := filepath.Join(f.dir, "mnt", "films")
	limit := int64(1 << 30)
	if err := f.app.CreateFolderAs(ctx, NewFolder{Path: p, Kind: system.KindDataset, LimitBytes: &limit}); err != nil {
		t.Fatal(err)
	}
	sh := f.share("films", "films")
	sh.SMB.PreviousVersions = true
	sh.SMB.PreviousVersionsFrom = "btrfs" // a client's value is replaced
	sh.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.0/24", Squash: model.SquashRoot}}, BrowseSnapshots: true}
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	st := f.state(t).Shares[0]
	if st.SMB.PreviousVersionsFrom != model.VersionsZFS || st.NFS.SnapshotsFrom != model.VersionsZFS {
		t.Errorf("sources %+v %+v", st.SMB, st.NFS)
	}
	if exp := fileOrEmpty(f.app.Sys.Cfg.NFSExports); !strings.Contains(exp, "root_squash,crossmnt)") {
		t.Errorf("exports:\n%s", exp)
	}
	if conf := fileOrEmpty(f.app.Sys.Cfg.SambaInclude); !strings.Contains(conf, "shadow:snapdir = .zfs/snapshot") {
		t.Errorf("samba:\n%s", conf)
	}

	v, err := f.app.ShareVolume(ctx, "films")
	if err != nil {
		t.Fatal(err)
	}
	if v.Kind != system.KindDataset || v.Dataset != "tank/films" || *v.LimitBytes != limit || !v.CanSetLimit ||
		v.SnapshotDir != ".zfs/snapshot" || !v.PreviousVersions.CanEnable || !v.NFSSnapshots.Enabled ||
		v.NFSSnapshots.Path != ".zfs/snapshot" || v.NFSSnapshots.Listed || v.NFSSnapshots.AlwaysVisible ||
		!strings.Contains(v.NFSSnapshots.Where, "snapdir=hidden") {
		t.Errorf("view %+v", v)
	}

	if _, err := f.app.SetShareLimit(ctx, "films", nil); err != nil {
		t.Fatal(err)
	}
	if v, _ := f.app.ShareVolume(ctx, "films"); v.LimitBytes != nil {
		t.Errorf("limit not cleared: %+v", v.LimitBytes)
	}

	made, err := f.app.CreateSnapshot(ctx, "FILMS")
	if err != nil {
		t.Fatal(err)
	}
	if kind, _, ok := model.ParseSnapshotName(made.Snapshot); !ok || kind != model.SnapManual || made.Share != "films" {
		t.Errorf("made %+v", made)
	}
	list, err := f.app.ShareSnapshots(ctx, "films")
	if err != nil || len(list.Snapshots) != 1 || list.Snapshots[0].Origin != OriginManual || !list.Snapshots[0].CanDelete {
		t.Fatalf("list %+v %v", list, err)
	}
	wantCode(t, f.app.DeleteSnapshot(ctx, "films", "nothing-here"), CodeNotFound)
	if err := f.app.DeleteSnapshot(ctx, "films", made.Snapshot); err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.app.DeleteSnapshot(ctx, "films", made.Snapshot), CodeNotFound)

	// Held by a run: a change is refused as running.
	unlock, err := sched.Lock(ctx, f.app.snapDir("films"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.app.CreateSnapshot(ctx, "films")
	unlock()
	wantCode(t, err, CodeRunning)

	entries, _ := f.app.AuditEntries(20)
	var got []string
	for _, e := range entries {
		got = append(got, e.Action+" "+e.Outcome)
	}
	want := "snapshot.create running, snapshot.delete not_found, snapshot.delete ok, snapshot.delete not_found, snapshot.create ok, share.limit ok"
	if !strings.HasPrefix(strings.Join(got, ", "), want) {
		t.Errorf("audit: %v", got)
	}
}

func TestOtherToolsSnapshotsAreNotDeleted(t *testing.T) {
	f := volumeFixture(t)
	p := filepath.Join(f.dir, "mnt", "films")
	if err := f.app.CreateFolderAs(ctx, NewFolder{Path: p, Kind: system.KindDataset}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 0, f.share("films", "films")); err != nil {
		t.Fatal(err)
	}
	fv := f.app.Sys.Volumes.(*system.FakeVolumes)
	v, _ := fv.Inspect(ctx, p)
	if err := fv.Snapshot(ctx, v, "autosnap_2026-07-01_00:00:00_daily"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, f.app.DeleteSnapshot(ctx, "films", "autosnap_2026-07-01_00:00:00_daily"), CodeInvalid, "wasn't made by diskyard")
	list, _ := f.app.ShareSnapshots(ctx, "films")
	if len(list.Snapshots) != 1 || list.Snapshots[0].Origin != OriginOther || list.Snapshots[0].CanDelete {
		t.Errorf("%+v", list.Snapshots)
	}
}

func TestSnapshotSwitchesNeedAVolume(t *testing.T) {
	f := volumeFixture(t)
	if err := os.MkdirAll(filepath.Join(f.dir, "mnt", "btr", "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	sh := f.share("media", "media")
	sh.SMB.PreviousVersions = true
	_, err := f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, "can't use Previous Versions", "not a dataset of its own")

	sh = f.share("plain", "btr/plain")
	sh.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.0/24", Squash: model.SquashRoot}}, BrowseSnapshots: true}
	_, err = f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, "can't use NFS snapshot browsing", "not a subvolume of its own")
	if _, err := f.app.Preview(ctx, sh, ""); err == nil {
		t.Error("preview accepted it")
	}

	// A subvolume: Btrfs snapshots are in the folder, so always visible.
	if err := f.app.CreateFolderAs(ctx, NewFolder{Path: filepath.Join(f.dir, "mnt", "btr", "data"), Kind: system.KindSubvolume}); err != nil {
		t.Fatal(err)
	}
	sh = f.share("data", "btr/data")
	sh.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.0/24", Squash: model.SquashRoot}}}
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	v, _ := f.app.ShareVolume(ctx, "data")
	if v.Kind != system.KindSubvolume || v.CanSetLimit || !strings.Contains(v.LimitReason, "To set limits, turn them on") ||
		v.NFSSnapshots.Enabled || !v.NFSSnapshots.AlwaysVisible || v.NFSSnapshots.Path != ".snapshots" || !v.NFSSnapshots.CanEnable {
		t.Errorf("subvolume view %+v", v)
	}
	if exp := fileOrEmpty(f.app.Sys.Cfg.NFSExports); strings.Contains(exp, "crossmnt") {
		t.Errorf("crossmnt on Btrfs:\n%s", exp)
	}
	wantCode(t, f.app.CreateFolderAs(ctx, NewFolder{Path: filepath.Join(f.dir, "mnt", "btr", "x"), Kind: system.KindSubvolume, LimitBytes: new(int64)}),
		CodeInvalid, "after it's shared")
}

func TestSnapshotSchedule(t *testing.T) {
	f := volumeFixture(t)
	if err := f.app.CreateFolderAs(ctx, NewFolder{Path: filepath.Join(f.dir, "mnt", "films"), Kind: system.KindDataset}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 0, f.share("films", "films")); err != nil {
		t.Fatal(err)
	}
	f.app.Sys.Cfg.Snapshots = []system.SnapshotConfig{{Share: "films", Keep: system.SnapshotKeep{Hourly: 2, Daily: 1}}}
	f.runner.Units = map[string]string{"diskyard-snapshot@films.service": "inactive"}
	now := time.Date(2026, 3, 10, 9, 30, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }

	f.app.scheduleSnapshots(ctx)
	if s := starts(f); len(s) != 0 {
		t.Fatalf("a new schedule started at once: %v", s)
	}
	now = now.Add(31 * time.Minute) // 10:01
	f.app.scheduleSnapshots(ctx)
	f.app.scheduleSnapshots(ctx)
	if s := starts(f); len(s) != 1 || s[0] != "systemctl start --no-block diskyard-snapshot@films.service" {
		t.Fatalf("starts %v", s)
	}

	// What the unit runs: the task takes the hourly snapshot.
	task, err := f.app.SnapshotTask(ctx, "films")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := task.Run(ctx)
	if err != nil || rec.Outcome != snap.OutcomeOK || rec.Period != model.SnapHourly || rec.Trigger != sched.TriggerSchedule {
		t.Fatalf("%+v %v", rec, err)
	}
	f.app.forgetVolumes()
	v, _ := f.app.ShareVolume(ctx, "films")
	if v.Snapshots.Count != 1 || v.Snapshots.LastRun == nil || v.Snapshots.Schedule == nil || v.Snapshots.NextRun == nil {
		t.Errorf("summary %+v", v.Snapshots)
	}

	// A failed run is an alert; three hours without a run is overdue.
	if err := snap.WriteRecord(f.app.snapDir("films"), snap.Record{Outcome: snap.OutcomeFailed, Result: "Could not take it.", Started: now.UTC()}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Hour)
	probs, err := f.app.snapshotProblems()
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, p := range probs {
		keys = append(keys, p.Key)
	}
	if strings.Join(keys, " ") != "snapshot:films:failed snapshot:films:overdue" {
		t.Errorf("problems %v", keys)
	}

	f.app.Sys.Cfg.Snapshots = append(f.app.Sys.Cfg.Snapshots, system.SnapshotConfig{Share: "gone", Keep: system.SnapshotKeep{Daily: 1}})
	probs, _ = f.app.snapshotProblems()
	if len(probs) != 3 || probs[2].Key != "snapshot:gone:missing" {
		t.Errorf("missing share: %+v", probs)
	}
}

func TestVolumeHelperRun(t *testing.T) {
	f := volumeFixture(t)
	if err := f.app.CreateFolderAs(ctx, NewFolder{Path: filepath.Join(f.dir, "mnt", "films"), Kind: system.KindDataset}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 0, f.share("films", "films")); err != nil {
		t.Fatal(err)
	}
	dir := f.app.volumeReqDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	id := "abcdefghijklmnop"
	if err := sched.WriteJSON(filepath.Join(dir, id+".json"), volumeRequest{Op: opSnapshotCreate, Share: "films"}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.VolumeHelperRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	var res volumeResult
	data, _ := os.ReadFile(filepath.Join(dir, id+".result.json"))
	if err := sched.StrictJSON(data, &res); err != nil || !res.OK || res.Share != "films" || res.Snapshot == "" {
		t.Errorf("%+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".json")); !os.IsNotExist(err) {
		t.Error("the request was left behind")
	}
	if err := f.app.VolumeHelperRun(ctx, "../../etc/passwd"); err == nil {
		t.Error("a path as the id")
	}
	if err := sched.WriteJSON(filepath.Join(dir, id+".json"), volumeRequest{Op: "zfs.destroy", Share: "films"}); err != nil {
		t.Fatal(err)
	}
	_ = f.app.VolumeHelperRun(ctx, id)
	data, _ = os.ReadFile(filepath.Join(dir, id+".result.json"))
	if err := sched.StrictJSON(data, &res); err != nil || res.OK || res.Code != CodeInvalid {
		t.Errorf("unknown op: %+v %v", res, err)
	}
}
