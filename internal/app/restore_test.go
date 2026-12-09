package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/sched"
	"diskyard/internal/system"
)

// restoreFixture has share films on dataset tank/films with report.docx
// and Projects/plan.txt, and one snapshot of it, whose name it returns.
func restoreFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := volumeFixture(t)
	p := filepath.Join(f.dir, "mnt", "films")
	if err := f.app.CreateFolderAs(ctx, NewFolder{Path: p, Kind: system.KindDataset}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.CreateShare(ctx, 0, f.share("films", "films")); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"report.docx": "march", "Projects/plan.txt": "plan"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(p, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	made, err := f.app.CreateSnapshot(ctx, "films")
	if err != nil {
		t.Fatal(err)
	}
	return f, made.Snapshot
}

func TestRestoreFlow(t *testing.T) {
	f, snap := restoreFixture(t)
	live := filepath.Join(f.dir, "mnt", "films")
	actx := WithActor(ctx, Actor{Name: "alice", Via: "web"})

	files, err := f.app.SnapshotFiles(ctx, "FILMS", snap, "")
	if err != nil || files.Share != "films" || len(files.Entries) != 2 || files.Entries[0].Name != "Projects" || files.Taken == nil || files.Restore != nil {
		t.Fatalf("%+v %v", files, err)
	}
	if err := os.WriteFile(filepath.Join(live, "report.docx"), []byte("april"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The command line: the copy is made before it returns.
	rec, err := f.app.StartRestore(actx, "films", snap, "report.docx")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Outcome != RestoreOK || rec.Name == "report.docx" || !strings.HasPrefix(rec.Name, "report (from ") || rec.Into != "" || rec.Kind != "file" ||
		rec.By != "alice" || rec.Bytes == nil || !strings.Contains(rec.Result, "beside the one there now") || rec.Staging != "" {
		t.Errorf("%+v", rec)
	}
	if b, _ := os.ReadFile(filepath.Join(live, "report.docx")); string(b) != "april" {
		t.Error("the file there now was changed")
	}
	if b, _ := os.ReadFile(filepath.Join(live, rec.Name)); string(b) != "march" {
		t.Error("the copy")
	}
	latest, err := f.app.LatestRestore(ctx, "films")
	if err != nil || latest == nil || latest.Name != rec.Name || latest.Outcome != RestoreOK {
		t.Errorf("%+v %v", latest, err)
	}
	// Gone from the share: back under its own name.
	if err := os.Remove(filepath.Join(live, "Projects", "plan.txt")); err != nil {
		t.Fatal(err)
	}
	if rec, err := f.app.StartRestore(actx, "films", snap, "Projects/plan.txt"); err != nil || rec.Name != "plan.txt" || rec.Into != "Projects" || rec.Result != "Put plan.txt back in Projects." {
		t.Errorf("%+v %v", rec, err)
	}
	// Refusals: not in the snapshot, no snapshot, no share, a hostile
	// path, the whole share.
	_, err = f.app.StartRestore(actx, "films", snap, "nothing")
	wantCode(t, err, CodeNotFound, "is not in the snapshot")
	_, err = f.app.StartRestore(actx, "films", "nosuch", "report.docx")
	wantCode(t, err, CodeNotFound, "no snapshot called")
	_, err = f.app.StartRestore(actx, "nosuch", snap, "report.docx")
	wantCode(t, err, CodeNotFound, "no share named")
	_, err = f.app.StartRestore(actx, "films", snap, "../../etc/passwd")
	wantCode(t, err, CodeInvalid, "without . or ..")
	_, err = f.app.StartRestore(actx, "films", snap, "")
	wantCode(t, err, CodeInvalid, "does not roll a whole share back")

	var got []string
	for _, e := range auditLines(t, f.app) {
		if e.Action == "snapshot.restore" {
			got = append(got, e.Actor+" "+e.Outcome+" "+e.Target)
		}
	}
	want := []string{
		"alice ok films@" + snap + ":report.docx -> " + rec.Name,
		"alice ok films@" + snap + ":Projects/plan.txt -> Projects/plan.txt",
		"alice not_found films@" + snap + ":nothing",
		"alice not_found films@nosuch:report.docx",
		"alice not_found nosuch@" + snap + ":report.docx",
		"alice invalid films@" + snap + ":../../etc/passwd",
		"alice invalid films@" + snap + ":",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRestoreOneAtATime(t *testing.T) {
	f, snap := restoreFixture(t)
	dir := f.app.restoreDir("films")
	// A restore holds the lock: another is refused, and the snapshot it
	// copies from cannot be deleted.
	unlock, err := sched.Lock(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRestore(dir, RestoreRecord{Share: "films", Snapshot: snap, Path: "report.docx", Started: time.Now().UTC(), Outcome: RestoreRunning}); err != nil {
		t.Fatal(err)
	}
	_, err = f.app.StartRestore(ctx, "films", snap, "report.docx")
	wantCode(t, err, CodeRunning, "is going on")
	err = f.app.DeleteSnapshot(ctx, "films", snap)
	wantCode(t, err, CodeRunning, "A restore from")
	unlock()
	// Killed: nobody holds the lock, so it reads as failed after a while,
	// and its private folder is removed by the next restore.
	staging := system.RestoreStagingPrefix + "abcdefghijkl"
	live := filepath.Join(f.dir, "mnt", "films")
	if err := os.MkdirAll(filepath.Join(live, staging, "report.docx"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeRestore(dir, RestoreRecord{Share: "films", Snapshot: snap, Path: "report.docx", Started: time.Now().Add(-time.Hour).UTC(), Outcome: RestoreRunning, Staging: staging}); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.app.LatestRestore(ctx, "films"); r.Outcome != RestoreFailed || !strings.Contains(r.Result, "ended without finishing") || r.Staging != "" {
		t.Errorf("%+v", r)
	}
	if rec, err := f.app.StartRestore(ctx, "films", snap, "report.docx"); err != nil || rec.Outcome != RestoreOK {
		t.Fatalf("%+v %v", rec, err)
	}
	if _, err := os.Stat(filepath.Join(live, staging)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("leftover not removed: %v", err)
	}
}

func TestRestoreDemoLimitAndBackground(t *testing.T) {
	f, snap := restoreFixture(t)
	f.app.Limits.Restores = 2
	f.app.Serving = true
	for i := 0; i < 2; i++ {
		rec, err := f.app.StartRestore(ctx, "films", snap, "report.docx")
		if err != nil || rec.Outcome != RestoreRunning {
			t.Fatalf("%+v %v", rec, err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			r, _ := f.app.LatestRestore(ctx, "films")
			if r.Outcome == RestoreOK {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("still %+v", r)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	_, err := f.app.StartRestore(ctx, "films", snap, "report.docx")
	wantCode(t, err, CodeInvalid, "allows 2 restores")
}
