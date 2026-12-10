package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/system"
)

// A snapshot schedule set on the page: the scheduler picks it up at its
// next look and drops it when it is turned off, with no restart; it follows
// a renamed share and goes with a deleted one; the config's schedule wins.
func TestPageSnapshotSchedule(t *testing.T) {
	f := volumeFixture(t)
	for _, n := range []string{"films", "music"} {
		if err := f.app.CreateFolderAs(ctx, NewFolder{Path: filepath.Join(f.dir, "mnt", n), Kind: system.KindDataset}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.CreateShareLatest(ctx, f.share(n, n)); err != nil {
			t.Fatal(err)
		}
	}
	f.runner.Units = map[string]string{"diskyard-snapshot@films.service": "inactive", "diskyard-snapshot@reels.service": "inactive"}
	now := time.Date(2026, 3, 10, 9, 30, 0, 0, time.Local)
	f.app.health.clock = func() time.Time { return now }

	f.app.scheduleSnapshots(ctx)
	v, err := f.app.SetSnapshotSchedule(ctx, "films", SnapshotScheduleInput{Keep: system.SnapshotKeep{Hourly: 24, Daily: 7}})
	if err != nil {
		t.Fatal(err)
	}
	if v.Snapshots.Schedule == nil || v.Snapshots.ScheduleSource != SourcePage || v.Snapshots.NextRun == nil {
		t.Fatalf("view %+v", v.Snapshots)
	}
	if !f.app.HasSnapshotSchedules() {
		t.Fatal("HasSnapshotSchedules does not see it")
	}
	f.app.scheduleSnapshots(ctx)
	if s := starts(f); len(s) != 0 {
		t.Fatalf("a new schedule started at once: %v", s)
	}
	now = now.Add(31 * time.Minute) // 10:01
	f.app.scheduleSnapshots(ctx)
	if s := starts(f); len(s) != 1 || s[0] != "systemctl start --no-block diskyard-snapshot@films.service" {
		t.Fatalf("starts %v", s)
	}
	// What the unit runs finds it.
	if _, err := f.app.SnapshotTask(ctx, "films"); err != nil {
		t.Fatal(err)
	}
	// A change, then the config's rules: at least one kept.
	if _, err := f.app.SetSnapshotSchedule(ctx, "films", SnapshotScheduleInput{Keep: system.SnapshotKeep{Daily: 7}, At: "03:00"}); err != nil {
		t.Fatal(err)
	}
	_, err = f.app.SetSnapshotSchedule(ctx, "films", SnapshotScheduleInput{})
	wantCode(t, err, CodeInvalid)
	_, err = f.app.SetSnapshotSchedule(ctx, "films", SnapshotScheduleInput{Keep: system.SnapshotKeep{Daily: 7}, At: "3am"})
	wantCode(t, err, CodeInvalid)

	// A renamed share takes its schedule along.
	sh := f.share("reels", "films")
	if _, err := f.app.UpdateShareLatest(ctx, "films", sh); err != nil {
		t.Fatal(err)
	}
	if e, src, ok := f.app.snapshotEntry("reels"); !ok || src != SourcePage || e.Keep.Daily != 7 {
		t.Fatalf("after rename: %+v %s %v", e, src, ok)
	}
	if _, _, ok := f.app.snapshotEntry("films"); ok {
		t.Fatal("the old name still has a schedule")
	}

	// Turned off: no more runs.
	if err := f.app.RemoveSnapshotSchedule(ctx, "reels"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	before := len(starts(f))
	f.app.scheduleSnapshots(ctx)
	if s := starts(f); len(s) != before {
		t.Fatalf("a schedule turned off started: %v", s)
	}
	wantCode(t, f.app.RemoveSnapshotSchedule(ctx, "reels"), CodeNotFound)

	// A deleted share's schedule goes with it.
	if _, err := f.app.SetSnapshotSchedule(ctx, "music", SnapshotScheduleInput{Keep: system.SnapshotKeep{Daily: 3}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.DeleteShareLatest(ctx, "music"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := f.app.snapshotEntry("music"); ok {
		t.Fatal("the deleted share's schedule is still in force")
	}

	// The config's schedule wins and cannot be changed here.
	f.app.Sys.Cfg.Snapshots = []system.SnapshotConfig{{Share: "reels", Keep: system.SnapshotKeep{Hourly: 2}}}
	_, err = f.app.SetSnapshotSchedule(ctx, "REELS", SnapshotScheduleInput{Keep: system.SnapshotKeep{Daily: 1}})
	wantCode(t, err, CodeInvalid, "set in the config file", "restart diskyard")
	wantCode(t, f.app.RemoveSnapshotSchedule(ctx, "reels"), CodeInvalid, "set in the config file")
	if v, _ := f.app.ShareVolume(ctx, "reels"); v.Snapshots.ScheduleSource != SourceConfig {
		t.Errorf("source %q", v.Snapshots.ScheduleSource)
	}

	audit := fileOrEmpty(f.app.AuditPath())
	for _, want := range []string{`"action":"snapshot.schedule.set"`, `"action":"snapshot.schedule.rename"`, `"action":"snapshot.schedule.remove"`} {
		if !strings.Contains(audit, want) {
			t.Errorf("audit has no %s", want)
		}
	}
}

// A folder that cannot have snapshots says why; the demo changes nothing;
// a page schedule whose share is gone is a problem that names the fix.
func TestPageSnapshotScheduleRefused(t *testing.T) {
	f := volumeFixture(t)
	if err := os.MkdirAll(filepath.Join(f.dir, "mnt", "btr", "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 0, f.share("plain", "btr/plain")); err != nil {
		t.Fatal(err)
	}
	_, err := f.app.SetSnapshotSchedule(ctx, "plain", SnapshotScheduleInput{Keep: system.SnapshotKeep{Daily: 1}})
	wantCode(t, err, CodeInvalid, "Snapshots of plain can't be scheduled:", "subvolume")
	_, err = f.app.SetSnapshotSchedule(ctx, "nope", SnapshotScheduleInput{Keep: system.SnapshotKeep{Daily: 1}})
	wantCode(t, err, CodeNotFound)

	// Written by hand (or left by an older diskyard): a share that is gone.
	if err := os.WriteFile(f.app.SettingsPath(), []byte(`{"version":1,"snapshots":[{"share":"gone","keep":{"daily":1}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	probs, err := f.app.snapshotProblems()
	if err != nil || len(probs) != 1 || probs[0].Key != "snapshot:gone:missing" || !strings.Contains(probs[0].Message, "diskyard snapshot unschedule gone") {
		t.Fatalf("problems %+v %v", probs, err)
	}
	// A damaged section is a problem too, and the config's still run.
	if err := os.WriteFile(f.app.SettingsPath(), []byte(`{"version":1,"snapshots":[{"share":"gone"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	probs, _ = f.app.snapshotProblems()
	if len(probs) != 1 || probs[0].Key != "snapshot:settings" {
		t.Fatalf("problems %+v", probs)
	}

	f.app.NoOutbound = true
	_, err = f.app.SetSnapshotSchedule(ctx, "plain", SnapshotScheduleInput{Keep: system.SnapshotKeep{Daily: 1}})
	wantCode(t, err, CodeInvalid, "in the demo")
}
