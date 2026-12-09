package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// hookPerms runs a hook before each mode change, and can fail it.
type hookPerms struct {
	system.PermOps
	before func(path string)
	fail   string
}

func (h *hookPerms) Chmod(fd int, path string, mode uint32) error {
	if h.before != nil {
		h.before(path)
	}
	if path == h.fail {
		return syscall.EIO
	}
	return h.PermOps.Chmod(fd, path, mode)
}

func hooked(f *fixture) *hookPerms {
	h := &hookPerms{PermOps: f.app.Sys.Owners.(system.PermOps)}
	f.app.Sys.Perms = h
	return h
}

// The slot for a change to everything inside is taken before the folder
// itself changes: a second request while the first changes its folder is
// refused before it changes anything.
func TestPermRunSlotTakenFirst(t *testing.T) {
	f, top := permsFixture(t)
	a, b := filepath.Join(top, "a"), filepath.Join(top, "a", "b")
	h := hooked(f)
	var second error
	h.before = func(path string) {
		if path == a && second == nil {
			h.before = nil
			_, second = f.app.ChangeFolderPermissions(ctx, PermRequest{Path: b, Change: model.PermChange{Owner: "alice"}, Recursive: true}, nil)
		}
	}
	if _, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: a, Change: model.PermChange{Owner: "bob"}, Recursive: true}, nil); err != nil {
		t.Fatal(err)
	}
	wantCode(t, second, CodeRunning)
	entries, _ := f.app.AuditEntries(10)
	for _, e := range entries {
		if e.Target == b && e.Outcome == "ok" {
			t.Errorf("the second folder was changed: %+v", e)
		}
	}
	// The slot is free again, also after a request that failed early.
	_, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: b, Change: model.PermChange{Owner: "root"}, Recursive: true}, nil)
	wantCode(t, err, CodeInvalid)
	if _, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: b, Change: model.PermChange{Owner: "alice"}, Recursive: true}, nil); err != nil {
		t.Fatal(err)
	}
}

// A run saves its record as time passes, not only every so many entries,
// so another process does not read a slow, healthy run as cut off.
func TestPermRunRecordKeptFresh(t *testing.T) {
	f, top := permsFixture(t)
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	f.app.health.clock = func() time.Time { return now }
	calls := 0
	_, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: filepath.Join(top, "a"), Change: model.PermChange{Owner: "bob"}, Recursive: true},
		func(system.InsideProgress) {
			calls++
			if calls == 2 {
				data, err := os.ReadFile(f.app.permRunPath())
				if err != nil {
					t.Fatal(err)
				}
				var r PermRun
				if err := json.Unmarshal(data, &r); err != nil {
					t.Fatal(err)
				}
				if now.Sub(r.Updated) > permRunStale || r.Progress.Done != 2 {
					t.Errorf("record %s old, done %d", now.Sub(r.Updated), r.Progress.Done)
				}
			}
			now = now.Add(3 * time.Minute)
		})
	if err != nil {
		t.Fatal(err)
	}
}

// A damaged record of the last run is said on the folder's view, not
// shown as no run.
func TestFolderPermissionsSaysTheRunRecordIsDamaged(t *testing.T) {
	f, top := permsFixture(t)
	if err := os.WriteFile(f.app.permRunPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := f.app.FolderPermissions(ctx, top)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(v.RunError, "damaged") || v.Run != nil {
		t.Errorf("%q %+v", v.RunError, v.Run)
	}
}

// When a change to one folder fails and cannot be put back, the audit line
// keeps what the folder had.
func TestFailedFolderChangeAuditsWhatItHad(t *testing.T) {
	f, top := permsFixture(t)
	hooked(f).fail = top
	_, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: top, Change: model.PermChange{Owner: "alice"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "putting the folder back also failed") {
		t.Fatalf("%v", err)
	}
	entries, _ := f.app.AuditEntries(1)
	if entries[0].Outcome == "ok" || !strings.Contains(entries[0].Detail, "before: owner root (read and write)") {
		t.Errorf("%+v", entries[0])
	}
}

// Hard links: the preview says how many and what happens to them; a run
// leaves them unless asked; names are kept for admins and hidden from
// everyone else, in the run, the view and the audit log.
func TestHardLinksAndHiddenNames(t *testing.T) {
	f, top := permsFixture(t)
	a := filepath.Join(top, "a")
	if err := os.Link(filepath.Join(a, "one.txt"), filepath.Join(top, "elsewhere.txt")); err != nil {
		t.Fatal(err)
	}
	c := model.PermChange{Owner: "bob"}
	p, err := f.app.PreviewFolderPermissions(ctx, a, c, true, false)
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Join(p.Changes, " ")
	if p.Inside.HardLinks != 1 || !strings.Contains(words, "1 file has another name somewhere else on this disk (hard links) and is left as it is.") {
		t.Errorf("%q", p.Changes)
	}
	if p, err = f.app.PreviewFolderPermissions(ctx, a, c, true, true); err != nil || !strings.Contains(strings.Join(p.Changes, " "), "changed under every name, also where that is outside this folder") {
		t.Errorf("%q %v", p.Changes, err)
	}
	res, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: a, Change: c, Recursive: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(a, "one.txt")
	if res.Run.Progress.Changed != 2 || len(res.Run.Progress.HardLinkNames) != 1 || res.Run.Progress.HardLinkNames[0] != link ||
		!strings.Contains(res.Run.Message, "1 file has another name elsewhere on the disk (hard links) and was left as it was") {
		t.Errorf("%+v", res.Run)
	}
	v, err := f.app.FolderPermissions(ctx, a)
	if err != nil || v.Run == nil {
		t.Fatal(err)
	}
	v.HideNames()
	if raw, _ := json.Marshal(v); strings.Contains(string(raw), "one.txt") || v.Run.Progress.HardLinks != 1 {
		t.Errorf("a viewer sees file names: %s", raw)
	}
	run, _ := f.app.LatestPermRun()
	if run.Progress.HardLinkNames[0] != link {
		t.Error("hiding names from one reader hid them from the record")
	}
	entries, _ := f.app.AuditEntries(1)
	if !strings.Contains(entries[0].Detail, link) {
		t.Errorf("admins do not see the names: %s", entries[0].Detail)
	}
	hidden := HideAuditNames(entries)
	if strings.Contains(hidden[0].Detail, "one.txt") || !strings.Contains(hidden[0].Detail, "named to admins") || !strings.HasPrefix(hidden[0].Detail, "Done") {
		t.Errorf("hidden: %s", hidden[0].Detail)
	}
}
