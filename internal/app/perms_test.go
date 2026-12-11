package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// permsFixture has share users alice and bob, a private share docs at
// mnt/media (alice rw, bob ro) also exported over NFS, and inside it
// a/b with a file in each.
func permsFixture(t *testing.T) (*fixture, string) {
	f := folderFixture(t)
	f.addUser(t, "alice")
	f.addUser(t, "bob")
	sh := f.share("docs", "media")
	sh.SMB.Access = model.AccessPrivate
	sh.SMB.Users = map[string]string{"alice": model.PermRW, "bob": model.PermRO}
	sh.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.0/24", Squash: model.SquashRoot}}}
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	top := filepath.Join(f.dir, "mnt", "media")
	for _, d := range []string{"a/b"} {
		if err := os.MkdirAll(filepath.Join(top, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"a/one.txt", "a/b/two.txt"} {
		if err := os.WriteFile(filepath.Join(top, p), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f, top
}

func TestFolderPermissionsView(t *testing.T) {
	f, top := permsFixture(t)
	v, err := f.app.FolderPermissions(ctx, top)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(v.Shares, ",") != "docs" || !v.CanChange || v.Limit != system.PermLimit {
		t.Errorf("%+v", v)
	}
	if len(v.Notes) != 1 || !strings.Contains(v.Notes[0], "is also on NFS") {
		t.Errorf("notes %q", v.Notes)
	}
	if strings.Join(v.Warnings, "|") != "alice may write in share docs, but this folder does not let alice write." {
		t.Errorf("warnings %q", v.Warnings)
	}
	if strings.Join(v.Choices.Users, ",") != "alice,bob" || strings.Join(v.Choices.Groups, ",") != "family,users" {
		t.Errorf("choices %+v", v.Choices)
	}
	// A forced user, Windows permissions: a sentence each, and no guess
	// about who can reach the folder.
	if _, err := f.app.EditShare(ctx, "docs", func(sh model.Share) (model.Share, error) {
		sh.SMB.ForceUser, sh.SMB.WindowsACLs = "alice", true
		return sh, nil
	}); err != nil {
		t.Fatal(err)
	}
	v, err = f.app.FolderPermissions(ctx, filepath.Join(top, "a"))
	if err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(v.Notes, "\n")
	for _, want := range []string{"Share docs connects everyone as alice", "Share docs uses Windows permissions"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q: %s", want, notes)
		}
	}
	if len(v.Warnings) != 0 {
		t.Errorf("warnings with a forced user: %q", v.Warnings)
	}
}

func TestChangeFolderPermissionsAudited(t *testing.T) {
	f, top := permsFixture(t)
	v, err := f.app.FolderPermissions(ctx, top)
	if err != nil {
		t.Fatal(err)
	}
	c := model.PermChange{Grant: []model.PermEntry{{Kind: model.PermUser, Name: "alice", Can: model.CanReadWrite}}, OthersCan: model.CanNothing}
	p, err := f.app.PreviewFolderPermissions(ctx, top, c, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(p.Changes, " "); !strings.Contains(got, "alice will be able to read and write here.") || !strings.Contains(got, "Everyone else loses access.") {
		t.Errorf("preview %q", p.Changes)
	}
	if strings.Join(p.Warn, "|") != "bob is allowed into share docs, but this folder does not let bob in." {
		t.Errorf("preview warnings %q", p.Warn)
	}
	res, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: top, Version: v.Version, Change: c}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Run != nil || len(res.After.Entries) != 1 {
		t.Errorf("%+v", res)
	}
	// The page's reading is old now.
	_, err = f.app.ChangeFolderPermissions(ctx, PermRequest{Path: top, Version: v.Version, Change: c}, nil)
	wantCode(t, err, CodeStale, "changed since you opened them")
	_, err = f.app.ChangeFolderPermissions(ctx, PermRequest{Path: top, Change: model.PermChange{Owner: "root"}}, nil)
	wantCode(t, err, CodeInvalid, "root")
	entries, err := f.app.AuditEntries(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 3 || entries[2].Action != "folder.perms" || entries[2].Outcome != "ok" {
		t.Fatalf("%+v", entries)
	}
	d := entries[2].Detail
	if !strings.Contains(d, "before: owner root (read and write), group root (read-only), everyone else read-only; mode 0755") ||
		!strings.Contains(d, "after: owner root (read and write), group root (read-only), everyone else no access; alice read and write; mode 0770") {
		t.Errorf("detail %s", d)
	}
	if entries[1].Outcome != CodeStale || entries[0].Outcome != CodeInvalid || entries[0].Detail != "" {
		t.Errorf("%+v", entries[:2])
	}
}

func TestChangeEverythingInside(t *testing.T) {
	f, top := permsFixture(t)
	a := filepath.Join(top, "a")
	c := model.PermChange{Owner: "bob"}
	p, err := f.app.PreviewFolderPermissions(ctx, a, c, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if p.Inside == nil || p.Inside.Folders != 1 || p.Inside.Files != 2 || !strings.Contains(p.Undo, "can't be undone in one step") ||
		!strings.Contains(strings.Join(p.Changes, " "), "the 1 folder and 2 files inside") {
		t.Errorf("%+v", p)
	}
	res, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: a, Change: c, Recursive: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Run == nil || res.Run.Outcome != PermDone || res.Run.Progress.Changed != 3 || res.Run.Total != 3 || !strings.Contains(res.Run.Message, "3 of 3") {
		t.Fatalf("%+v", res.Run)
	}
	run, err := f.app.LatestPermRun()
	if err != nil || run == nil || run.Outcome != PermDone || !strings.Contains(run.Before, "owner root") {
		t.Fatalf("%+v %v", run, err)
	}
	entries, _ := f.app.AuditEntries(2)
	if entries[0].Action != "folder.perms.inside" || entries[0].Outcome != "ok" || !strings.HasPrefix(entries[0].Detail, "Done: 3 of 3") ||
		entries[1].Action != "folder.perms" || !strings.Contains(entries[1].Detail, "then everything inside (3 files and folders)") {
		t.Errorf("%+v", entries)
	}
}

func TestStopEverythingInside(t *testing.T) {
	f, top := permsFixture(t)
	stopped := false
	res, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: filepath.Join(top, "a"), Change: model.PermChange{Owner: "bob"}, Recursive: true},
		func(system.InsideProgress) {
			if !stopped {
				stopped = true
				if err := f.app.StopPermRun(ctx); err != nil {
					t.Error(err)
				}
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.Outcome != PermStopped || res.Run.Progress.Done != 1 || !strings.Contains(res.Run.Message, "1 of 3 files and folders checked, 1 changed") {
		t.Errorf("%+v", res.Run)
	}
	wantCode(t, f.app.StopPermRun(ctx), CodeNotFound)
	entries, _ := f.app.AuditEntries(3)
	if entries[1].Action != "folder.perms.inside" || entries[1].Outcome != "stopped" || entries[2].Action != "folder.perms.stop" {
		t.Errorf("%+v", entries)
	}
}

func TestEverythingInsideInTheBackground(t *testing.T) {
	f, top := permsFixture(t)
	f.app.Serving = true
	res, err := f.app.ChangeFolderPermissions(ctx, PermRequest{Path: filepath.Join(top, "a"), Change: model.PermChange{GroupCan: "rw"}, Recursive: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Run == nil || res.Run.Total != 3 {
		t.Fatalf("%+v", res.Run)
	}
	if err := f.app.WaitPermRun(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := f.app.LatestPermRun()
	if err != nil || run.Outcome != PermDone || run.Progress.Changed != 3 {
		t.Fatalf("%+v %v", run, err)
	}
	// The record shows on the folder it was for.
	v, err := f.app.FolderPermissions(ctx, filepath.Join(top, "a"))
	if err != nil || v.Run == nil || v.Run.Outcome != PermDone {
		t.Errorf("%+v %v", v.Run, err)
	}
}

func TestInterruptedPermRun(t *testing.T) {
	f := newFixture(t)
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	f.app.health.clock = func() time.Time { return at.Add(permRunStale + time.Second) }
	rec := PermRun{Path: "/mnt/x", Started: at, Updated: at, Outcome: PermRunning, Total: 10, Progress: system.InsideProgress{Done: 4, Changed: 4}}
	data, _ := json.Marshal(rec)
	if err := os.WriteFile(f.app.permRunPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := f.app.LatestPermRun()
	if err != nil || run.Outcome != PermInterrupted || !strings.Contains(run.Message, "4 of 10") {
		t.Errorf("%+v %v", run, err)
	}
	if err := os.WriteFile(f.app.permRunPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.LatestPermRun(); err == nil {
		t.Error("a damaged record read as none")
	}
}
