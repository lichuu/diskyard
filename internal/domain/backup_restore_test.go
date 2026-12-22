package domain

import (
	"errors"
	"strings"
	"testing"
)

func TestResolveBackupRestore(t *testing.T) {
	one := []string{"/srv/docs"}
	for _, c := range []struct {
		name  string
		paths []string
		opt   BackupRestoreOptions
		want  BackupRestoreRequest
		err   string
	}{
		{name: "confirmed overwrite preserves exact filename", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/notes ", InPlace: true, ConfirmOverwrite: true},
			want: BackupRestoreRequest{Path: "/srv/docs/notes ", TargetDir: "/srv/docs", InPlace: true}},
		{name: "trailing spaces in destination", paths: one, opt: BackupRestoreOptions{TargetDir: "/srv/restored "},
			want: BackupRestoreRequest{Path: "/srv/docs", TargetDir: "/srv/restored "}},
		{name: "whitespace is not a whole snapshot", paths: one, opt: BackupRestoreOptions{Path: "  ", InPlace: true, ConfirmOverwrite: true}, err: "clean absolute"},
		{name: "trailing control in filename", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/notes\n"}, err: "control"},
		{name: "a file beside the original", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/a/b.txt"},
			want: BackupRestoreRequest{Path: "/srv/docs/a/b.txt", TargetDir: "/srv/docs/a"}},
		{name: "the whole snapshot of one folder is that folder", paths: one,
			want: BackupRestoreRequest{Path: "/srv/docs", TargetDir: "/srv"}},
		{name: "a chosen folder", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/a", TargetDir: "/srv/restored"},
			want: BackupRestoreRequest{Path: "/srv/docs/a", TargetDir: "/srv/restored"}},
		{name: "several folders need a destination", paths: []string{"/srv/a", "/srv/b"}, err: "choose a folder"},
		{name: "several folders into a folder", paths: []string{"/srv/a", "/srv/b"}, opt: BackupRestoreOptions{TargetDir: "/srv/x"},
			want: BackupRestoreRequest{TargetDir: "/srv/x"}},
		{name: "in place needs confirming", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/a.txt", InPlace: true}, err: "confirm the overwrite"},
		{name: "in place, confirmed", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/a.txt", InPlace: true, ConfirmOverwrite: true},
			want: BackupRestoreRequest{Path: "/srv/docs/a.txt", TargetDir: "/srv/docs", InPlace: true}},
		{name: "in place goes where it was", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/a.txt", TargetDir: "/srv", InPlace: true, ConfirmOverwrite: true}, err: "goes back to where"},
		{name: "in place, several folders", paths: []string{"/srv/a", "/srv/b"}, opt: BackupRestoreOptions{InPlace: true, ConfirmOverwrite: true}, err: "one at a time"},
		{name: "outside the snapshot", paths: one, opt: BackupRestoreOptions{Path: "/etc/shadow"}, err: "not in this backup"},
		{name: "a sibling with the same prefix", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs2/a"}, err: "not in this backup"},
		{name: "dot-dot", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/../../etc"}, err: "clean absolute"},
		{name: "relative destination", paths: one, opt: BackupRestoreOptions{Path: "/srv/docs/a", TargetDir: "srv"}, err: "clean absolute"},
	} {
		got, err := ResolveBackupRestore("/repo", "a1b2c3d4", c.paths, c.opt)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: got %v, want error %q", c.name, err, c.err)
			}
			continue
		}
		c.want.Repo, c.want.SnapshotID = "/repo", "a1b2c3d4"
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}
	if _, err := ResolveBackupRestore("/repo", "latest", one, BackupRestoreOptions{}); err == nil {
		t.Error("snapshot alias accepted")
	}
	if _, err := ResolveBackupRestore("/repo", "a1b2c3d4", one, BackupRestoreOptions{Path: "/srv/docs", InPlace: true}); !errors.Is(err, ErrOverwriteNotConfirmed) {
		t.Errorf("unconfirmed in-place: %v", err)
	}
}

func TestBackupRestoreRequestValidate(t *testing.T) {
	ok := BackupRestoreRequest{Repo: "/repo", SnapshotID: "a1b2c3d4", Path: "/srv/a", TargetDir: "/srv"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*BackupRestoreRequest){
		"no repo":           func(r *BackupRestoreRequest) { r.Repo = "" },
		"root path":         func(r *BackupRestoreRequest) { r.Path = "/" },
		"control character": func(r *BackupRestoreRequest) { r.Path = "/srv/a\nb" },
		"in place elsewhere": func(r *BackupRestoreRequest) {
			r.InPlace, r.TargetDir = true, "/tmp"
		},
		"in place whole snapshot": func(r *BackupRestoreRequest) { r.InPlace, r.Path = true, "" },
	} {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted %+v", name, r)
		}
	}
}
