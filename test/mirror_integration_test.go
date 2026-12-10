//go:build integration

package integration

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/app"
	"diskyard/internal/mirror"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

// Cloud mirrors with the distribution's own rclone, as root. The far side is
// a local-type remote defined only by RCLONE_CONFIG_FAR_TYPE=local in a
// mirror's env file, as a remote set on the page is defined by its
// variables. Its paths are relative, so rclone runs from /, as the unit does.
func TestMirrorWithRclone(t *testing.T) {
	if system.RclonePath() == "" {
		t.Fatal("rclone is not installed; this test needs the distribution's rclone")
	}
	wd, err := os.Getwd()
	must(t, err)
	must(t, os.Chdir("/"))
	t.Cleanup(func() { _ = os.Chdir(wd) })
	ctx := app.WithActor(context.Background(), app.Actor{Name: "integration", Via: "cli"})
	dir := t.TempDir()
	cfg := system.DevConfig(dir)
	src := filepath.Join(dir, "mnt", "photos")
	empty := filepath.Join(dir, "mnt", "empty")
	must(t, os.MkdirAll(filepath.Join(src, "2026 trip"), 0o755))
	must(t, os.MkdirAll(empty, 0o755))
	for _, n := range []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg", "2026 trip/e.jpg", "skip.tmp"} {
		must(t, os.WriteFile(filepath.Join(src, n), []byte("pretend photo "+n), 0o644))
	}
	far := filepath.Join(dir, "far")
	rel := strings.TrimPrefix(far, "/")
	envFile := filepath.Join(dir, "far.env")
	must(t, os.WriteFile(envFile, []byte("RCLONE_CONFIG_FAR_TYPE=local\n"), 0o600))
	two := 2
	daily := system.JobSchedule{At: "03:00"}
	cfg.Mirrors = []system.MirrorConfig{
		{Name: "copy", Source: src, Destination: "far:" + rel + "/copy", Mode: system.MirrorCopy, Schedule: daily, Excludes: []string{"*.tmp"}, EnvFile: envFile},
		{Name: "sync", Source: src, Destination: "far:" + rel + "/sync", Mode: system.MirrorMirror, MaxDelete: &two, Schedule: daily, Excludes: []string{"*.tmp"}, EnvFile: envFile},
		{Name: "empty", Source: empty, Destination: "far:" + rel + "/empty", Mode: system.MirrorMirror, Schedule: daily, EnvFile: envFile},
	}
	must(t, system.ValidateMirrors(cfg.Mirrors))
	sys := &system.System{Cfg: cfg, Runner: runner}
	a := app.New(sys, &store.Store{Path: cfg.StateFile})

	do := func(name, kind string, allow int, asMirror bool) mirror.Record {
		t.Helper()
		task, err := a.MirrorTask(name, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		task.Kind, task.AllowDeletes = kind, allow
		if asMirror {
			task.Mode = system.MirrorMirror
		}
		rec, err := task.Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	there := func(sub string) []string {
		t.Helper()
		var names []string
		_ = filepath.WalkDir(filepath.Join(far, sub), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				r, _ := filepath.Rel(filepath.Join(far, sub), p)
				names = append(names, r)
			}
			return nil
		})
		return names
	}
	want := func(sub string, names ...string) {
		t.Helper()
		if got := strings.Join(there(sub), ","); got != strings.Join(names, ",") {
			t.Fatalf("%s holds %q, want %q", sub, got, strings.Join(names, ","))
		}
	}

	// A dry run changes nothing, and says what a run would copy.
	rec := do("sync", mirror.KindCheck, 0, false)
	if rec.Outcome != mirror.OutcomeOK || rec.Counts == nil || rec.Counts.New != 5 || len(rec.Items) != 5 {
		t.Fatalf("first check: %+v %+v", rec, rec.Counts)
	}
	want("sync")

	// Copy copies, leaving the excluded file out; and never deletes.
	rec = do("copy", mirror.KindRun, 0, false)
	if rec.Outcome != mirror.OutcomeOK || rec.Counts.New != 5 {
		t.Fatalf("copy: %+v %+v", rec, rec.Counts)
	}
	want("copy", "2026 trip/e.jpg", "a.jpg", "b.jpg", "c.jpg", "d.jpg")
	rec = do("sync", mirror.KindRun, 0, false)
	if rec.Outcome != mirror.OutcomeOK || rec.Counts.New != 5 {
		t.Fatalf("sync: %+v %+v", rec, rec.Counts)
	}
	for _, n := range []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg"} {
		must(t, os.Remove(filepath.Join(src, n)))
	}
	rec = do("copy", mirror.KindRun, 0, false)
	if rec.Outcome != mirror.OutcomeOK || rec.Counts.Deleted != 0 {
		t.Fatalf("copy after deletions: %+v %+v", rec, rec.Counts)
	}
	want("copy", "2026 trip/e.jpg", "a.jpg", "b.jpg", "c.jpg", "d.jpg")

	// A check of the mirror lists all four deletions (past its limit of
	// two) and deletes nothing.
	rec = do("sync", mirror.KindCheck, 0, false)
	if rec.Outcome != mirror.OutcomeOK || rec.Counts.Deleted != 4 {
		t.Fatalf("check of deletions: %+v %+v", rec, rec.Counts)
	}
	want("sync", "2026 trip/e.jpg", "a.jpg", "b.jpg", "c.jpg", "d.jpg")

	// The limit stops the wipe: at most two go, the run fails, and it
	// says how to allow all four once.
	rec = do("sync", mirror.KindRun, 0, false)
	if rec.Outcome != mirror.OutcomeFailed || rec.Counts.Deleted > 2 || rec.Counts.Deleted+rec.Counts.DeletesRefused != 4 ||
		!strings.Contains(rec.Result, "--allow-deletes 4") {
		t.Fatalf("limit: %+v %+v", rec, rec.Counts)
	}
	if n := len(there("sync")); n < 3 {
		t.Fatalf("the limit let %d of 5 files go", 5-n)
	}
	// Allowed once, mirror mode deletes the rest.
	rec = do("sync", mirror.KindRun, 4, false)
	if rec.Outcome != mirror.OutcomeOK {
		t.Fatalf("allowed: %+v %+v", rec, rec.Counts)
	}
	want("sync", "2026 trip/e.jpg")

	// An empty folder is refused before rclone runs: the far side keeps
	// what it has.
	must(t, os.MkdirAll(filepath.Join(far, "empty"), 0o755))
	must(t, os.WriteFile(filepath.Join(far, "empty", "kept.jpg"), []byte("kept"), 0o644))
	rec = do("empty", mirror.KindRun, 0, false)
	if rec.Outcome != mirror.OutcomeRefused || !strings.Contains(rec.Result, "is empty") {
		t.Fatalf("empty: %+v", rec)
	}
	want("empty", "kept.jpg")
}
