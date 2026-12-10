package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/repl"
	"diskyard/internal/snap"
	"diskyard/internal/system"
)

// replFixture is a share "films" on a ZFS dataset, with the fake far
// servers answering the replication's commands.
func replFixture(t *testing.T) (*fixture, *repl.FakeExec, *time.Time) {
	t.Helper()
	f := volumeFixture(t)
	if err := f.app.CreateFolderAs(ctx, NewFolder{Path: filepath.Join(f.dir, "mnt", "films"), Kind: system.KindDataset}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShareLatest(ctx, f.share("films", "films")); err != nil {
		t.Fatal(err)
	}
	x := &repl.FakeExec{File: filepath.Join(f.dir, "replication.json"), Volumes: f.app.Sys.Volumes.(*system.FakeVolumes), Keys: f.app.ReplKeys()}
	f.app.repl.exec = x
	now := time.Date(2026, 3, 10, 9, 30, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }
	return f, x, &now
}

var farTarget = system.ReplicationTarget{Host: "backup.example.com", User: "diskyard", Dataset: "tank/copies/films"}

// Setting a replication up from the page: the far server's key is looked
// at and trusted only by its fingerprint, the set-up steps are the
// minimal ones, the connection test says what is missing, and the
// replication is saved, changed and removed; the config's entry wins.
func TestReplicationSetUp(t *testing.T) {
	f, x, _ := replFixture(t)
	in := ReplicationInput{Share: "films", Target: farTarget}

	scan, err := f.app.ScanHost(ctx, "backup.example.com", 0)
	if err != nil || len(scan.Keys) != 1 || scan.Trusted || scan.Changed || scan.Port != 22 {
		t.Fatalf("scan %+v %v", scan, err)
	}
	_, err = f.app.TrustHost(ctx, "backup.example.com", 22, "SHA256:not-it")
	wantCode(t, err, CodeInvalid, "doesn't offer")
	if test, err := f.app.TestReplication(ctx, in); err != nil || test.OK || !strings.Contains(test.Message, "No SSH key") {
		t.Fatalf("test before the key %+v %v", test, err)
	}

	setup, err := f.app.ReplicationSetup(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(setup.PublicKey, "ssh-ed25519 ") || setup.Kind != "zfs" || setup.Allow != "create,mount,receive" {
		t.Fatalf("setup %+v", setup)
	}
	cmds := ""
	for _, s := range setup.Steps {
		cmds += s.Command + "\n"
	}
	for _, want := range []string{"useradd --system --create-home --shell /bin/sh --password '*' diskyard", "'restrict ssh-ed25519 ",
		"zfs create -p tank/copies", "zfs allow -u diskyard create,mount,receive tank/copies"} {
		if !strings.Contains(cmds, want) {
			t.Errorf("steps lack %q:\n%s", want, cmds)
		}
	}
	if fi, err := os.Stat(f.app.ReplKeys().Private()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("private key %v %v", fi, err)
	}

	if test, _ := f.app.TestReplication(ctx, in); test.OK || !strings.Contains(test.Message, "isn't trusted yet") {
		t.Fatalf("test before trust %+v", test)
	}
	scan, err = f.app.TrustHost(ctx, "backup.example.com", 22, scan.Keys[0].Fingerprint)
	if err != nil || !scan.Trusted || len(scan.TrustedKeys) != 1 {
		t.Fatalf("trust %+v %v", scan, err)
	}
	if test, _ := f.app.TestReplication(ctx, in); test.OK || !strings.Contains(test.Message, "couldn't read the dataset tank/copies") {
		t.Fatalf("test without the parent %+v", test)
	}
	d, err := repl.ReadFakeData(x.File)
	if err != nil {
		t.Fatal(err)
	}
	d.Servers[0].Datasets = []repl.FakeFarDataset{{Name: "tank/copies", Snapshots: []repl.FakeFarSnap{}}}
	if err := repl.WriteFakeData(x.File, d); err != nil {
		t.Fatal(err)
	}
	if test, _ := f.app.TestReplication(ctx, in); !test.OK {
		t.Fatalf("test %+v", test)
	}

	// A copy that does not suit the share is refused.
	bad := in
	bad.Target = system.ReplicationTarget{Dataset: "tank/films/copy"}
	_, err = f.app.SaveReplication(ctx, "", bad)
	wantCode(t, err, CodeInvalid, "overlaps the share's dataset")
	bad.Target = system.ReplicationTarget{Host: "backup.example.com", User: "diskyard", Path: "/srv/copies"}
	_, err = f.app.SaveReplication(ctx, "", bad)
	wantCode(t, err, CodeInvalid, "ZFS dataset")
	bad.Target = system.ReplicationTarget{Host: "backup.example.com;reboot", User: "diskyard", Dataset: "tank/copies/films"}
	_, err = f.app.SaveReplication(ctx, "", bad)
	wantCode(t, err, CodeInvalid)

	v, err := f.app.SaveReplication(ctx, "", in)
	if err != nil {
		t.Fatal(err)
	}
	if v.Source != SourcePage || v.Kind != "zfs" || !v.Trusted || v.Schedule.AfterSnapshots || !v.Schedule.TakesSnapshot || v.NextRun == nil || v.Reason != "" {
		t.Fatalf("view %+v", v)
	}
	_, err = f.app.SaveReplication(ctx, "", in)
	wantCode(t, err, CodeInvalid, "already has a replication")
	in.LimitKiB = 1024
	in.Keep = &system.SnapshotKeep{Daily: 7}
	if v, err = f.app.SaveReplication(ctx, "films", in); err != nil || v.LimitKiB != 1024 || v.Keep == nil {
		t.Fatalf("change %+v %v", v, err)
	}
	if !f.app.HasReplications() {
		t.Fatal("HasReplications does not see it")
	}

	// The config's entry wins and cannot be changed here.
	f.app.Sys.Cfg.Replications = []system.ReplicationConfig{{Share: "films", Target: system.ReplicationTarget{Dataset: "tank2/copies/films"}}}
	if e, src, _ := f.app.replicationEntry("films"); src != SourceConfig || e.Target.Dataset != "tank2/copies/films" {
		t.Fatalf("config entry %+v %s", e, src)
	}
	_, err = f.app.SaveReplication(ctx, "films", in)
	wantCode(t, err, CodeInvalid, "config file")
	f.app.Sys.Cfg.Replications = nil

	// Renamed, the share takes its replication along; removed, it goes.
	if _, err := f.app.UpdateShareLatest(ctx, "films", f.share("reels", "films")); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := f.app.replicationEntry("reels"); !ok {
		t.Fatal("the replication did not follow the rename")
	}
	if err := f.app.RemoveReplication(ctx, "reels"); err != nil {
		t.Fatal(err)
	}
	if f.app.HasReplications() {
		t.Fatal("still replicated")
	}
	wantCode(t, f.app.RemoveReplication(ctx, "reels"), CodeNotFound)
}

// The scheduler runs a replication after each scheduled snapshot of the
// share, once per snapshot, and a timed one at its time; a failed run and
// a copy far behind are problems, a stopped run is not.
func TestReplicationScheduler(t *testing.T) {
	f, _, now := replFixture(t)
	f.runner.Units = map[string]string{"diskyard-replicate@films.service": "inactive"}
	if _, err := f.app.SetSnapshotSchedule(ctx, "films", SnapshotScheduleInput{Keep: system.SnapshotKeep{Hourly: 24}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.SaveReplication(ctx, "", ReplicationInput{Share: "films", Target: system.ReplicationTarget{Dataset: "tank/copies/films"}}); err != nil {
		t.Fatal(err)
	}
	v, err := f.app.Replication(ctx, "films")
	if err != nil || !v.Schedule.AfterSnapshots || v.Schedule.TakesSnapshot {
		t.Fatalf("view %+v %v", v, err)
	}
	f.app.scheduleReplications(ctx)
	if s := starts(f); len(s) != 0 {
		t.Fatalf("started at once: %v", s)
	}
	// A scheduled snapshot finishes: one run.
	*now = now.Add(31 * time.Minute)
	fin := now.UTC()
	snapRec := snap.Record{Trigger: "schedule", Started: fin.Add(-time.Second), Finished: &fin, Outcome: snap.OutcomeOK, Snapshot: "diskyard-hourly_2026-03-10_10.00.04Z"}
	if err := snap.WriteRecord(f.app.snapDir("films"), snapRec); err != nil {
		t.Fatal(err)
	}
	f.app.scheduleReplications(ctx)
	f.app.scheduleReplications(ctx)
	if s := starts(f); len(s) != 1 || s[0] != "systemctl start --no-block diskyard-replicate@films.service" {
		t.Fatalf("starts %v", s)
	}
	data, _ := os.ReadFile(filepath.Join(f.app.replDir("films"), "request-run.json"))
	if !strings.Contains(string(data), `"after-snapshot"`) {
		t.Errorf("request %s", data)
	}

	// Run now goes through the unit too.
	res, err := f.app.RunReplication(ctx, "films")
	if err != nil || res.Unit != "diskyard-replicate@films.service" {
		t.Fatalf("run now %+v %v", res, err)
	}
	wantCode(t, f.app.StopReplication(ctx, "films"), CodeInvalid, "not running")

	// A failed run is a problem; a stopped one is not.
	dir := f.app.replDir("films")
	end := now.UTC()
	rec := repl.Record{Trigger: "manual", Started: end, Finished: &end, Outcome: repl.OutcomeFailed, Result: "The copy has changed.", Sent: []string{}, Removed: []string{}}
	if err := repl.WriteRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	probs, err := f.app.replicationProblems(ctx)
	if err != nil || len(probs) != 1 || probs[0].Key != "replication:films:failed" || !strings.Contains(probs[0].Message, "The copy has changed.") {
		t.Fatalf("problems %+v %v", probs, err)
	}
	rec.Outcome = repl.OutcomeStopped
	if err := repl.WriteRecord(dir, rec); err != nil {
		t.Fatal(err)
	}
	if probs, _ := f.app.replicationProblems(ctx); len(probs) != 0 {
		t.Fatalf("a stopped run is a problem: %+v", probs)
	}

	// Hourly snapshots: a copy three hours behind is a problem.
	vol, err := f.app.Sys.InspectFolder(ctx, filepath.Join(f.dir, "mnt", "films"))
	if err != nil {
		t.Fatal(err)
	}
	taken := now.Add(-time.Minute)
	if err := f.app.Sys.TakeSnapshot(ctx, vol, "diskyard-hourly_"+taken.UTC().Format("2006-01-02_15.04.05")+"Z"); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-3 * time.Hour).UTC()
	if err := repl.WriteCopy(dir, repl.Copy{Target: "tank/copies/films", Newest: "diskyard-hourly_old", NewestTime: &old}); err != nil {
		t.Fatal(err)
	}
	probs, _ = f.app.replicationProblems(ctx)
	if len(probs) != 1 || probs[0].Key != "replication:films:behind" {
		t.Fatalf("behind %+v", probs)
	}

	// A timed replication runs at its time.
	if _, err := f.app.SaveReplication(ctx, "films", ReplicationInput{Share: "films", Target: system.ReplicationTarget{Dataset: "tank/copies/films"}, Schedule: &ScheduleInput{At: "23:00"}}); err != nil {
		t.Fatal(err)
	}
	before := len(starts(f))
	f.app.scheduleReplications(ctx)
	if len(starts(f)) != before {
		t.Fatal("a timed replication started before its time")
	}
	*now = time.Date(2026, 3, 10, 23, 0, 30, 0, time.Local)
	f.app.scheduleReplications(ctx)
	if len(starts(f)) != before+1 {
		t.Fatalf("starts %v", starts(f))
	}
}
