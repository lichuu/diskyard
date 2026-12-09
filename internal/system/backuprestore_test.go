package system

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testResticID = "4f1c2b7d9e0a3c5b6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e"

func TestCheckBackupPath(t *testing.T) {
	for _, p := range []string{"/", "/mnt", "/mnt/documents/report.docx", "/mnt/new\nline", "/mnt/-dash", "/mnt/a*b?[c]\\d", "/mnt/\xff\xfe"} {
		if err := CheckBackupPath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "mnt/x", "/mnt//x", "/mnt/x/", "/mnt/./x", "/mnt/../etc", "/..", "/mnt/\x00", "/" + strings.Repeat("a", 256), strings.Repeat("/a", 2049)} {
		var in *InputError
		if err := CheckBackupPath(p); !errors.As(err, &in) {
			t.Errorf("%q: %v", p, err)
		}
	}
}

func TestResticIncludePattern(t *testing.T) {
	for in, want := range map[string]string{
		"/mnt/plain":      "/mnt/plain",
		"/mnt/a*b?[c]\\d": `/mnt/a\*b\?\[c\]\\d`,
		"/mnt/\xff":       "/mnt/\xff",
	} {
		if got := ResticIncludePattern(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
		if back := unescapeInclude(want); back != in {
			t.Errorf("unescape %q: %q", want, back)
		}
	}
}

func TestCheckResticFilesArgs(t *testing.T) {
	ok := [][]string{
		ResticSnapshotsArgs("/srv/repo"),
		ResticSnapshotsArgs("s3:https://s3.example.com/bucket"),
		ResticLsArgs("/srv/repo", testResticID, "/", false),
		ResticLsArgs("/srv/repo", testResticID[:8], "/mnt/new\nline", true),
		ResticRestoreArgs("/srv/repo", testResticID, "/mnt/a*b"),
		ResticRestoreArgs("/srv/repo", testResticID, "/mnt/-dash"),
	}
	for _, a := range ok {
		if err := CheckResticFilesArgs(a); err != nil {
			t.Errorf("%q: %v", a, err)
		}
	}
	bad := [][]string{
		nil,
		{"--repo", "/srv/repo", "--no-lock", "--json", "forget"},
		ResticSnapshotsArgs("--password-command=sh"),
		ResticSnapshotsArgs(""),
		ResticSnapshotsArgs("/srv/repo\nx"),
		append(ResticSnapshotsArgs("/srv/repo"), "--host"),
		ResticLsArgs("/srv/repo", "latest", "/", false),
		ResticLsArgs("/srv/repo", "--target", "/", false),
		ResticLsArgs("/srv/repo", testResticID, "../etc", false),
		ResticLsArgs("/srv/repo", testResticID, "relative", true),
		ResticRestoreArgs("/srv/repo", testResticID, "/"),
		ResticRestoreArgs("/srv/repo", testResticID, "/mnt/../etc"),
		ResticRestoreArgs("/srv/repo", "ABCDEF12", "/mnt/x"),
		{"--repo", "/srv/repo", "--no-lock", "--json", "restore", "--target", "/", "--include=/mnt/x", "--", testResticID},
		{"--repo", "/srv/repo", "--no-lock", "--json", "restore", "--target", ResticRestoreTarget, "--include=/mnt/*", "--", testResticID},
		{"--repo", "/srv/repo", "--no-lock", "--json", "ls", "--long", "--", testResticID, "/"},
	}
	for _, a := range bad {
		if err := CheckResticFilesArgs(a); err == nil {
			t.Errorf("%q was allowed", a)
		} else if len(a) > 1 && strings.Contains(err.Error(), a[1]) && a[1] != "" {
			t.Errorf("the refusal repeats the repository: %v", err)
		}
	}
}

// fakeResticHost is a fake host with backup offsite (restic) whose
// repository holds /mnt/media/report.docx, /mnt/media/Projects/plan.txt,
// a name with a newline, and a link to /etc/shadow.
func fakeResticHost(t *testing.T) (*System, *DevRunner) {
	t.Helper()
	sys, _, _ := restoreHost(t, 0)
	r := sys.Runner.(*DevRunner)
	r.RepoNames = map[string]string{"restic /srv/repo": "offsite"}
	snaps := `[{"time":"2026-03-01T02:00:00Z","hostname":"nas","paths":["/mnt/media"],"id":"` + testResticID + `","short_id":"4f1c2b7d"}]`
	if err := os.MkdirAll(r.FakeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.FakeDir, "restic-offsite.json"), []byte(snaps), 0o644); err != nil {
		t.Fatal(err)
	}
	top := filepath.Join(r.FakeDir, "restic-offsite.files", "mnt", "media")
	for p, data := range map[string]string{"report.docx": "then", "Projects/plan.txt": "plan", "new\nline.txt": "nl"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(top, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(top, p), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/shadow", filepath.Join(top, "shadow")); err != nil {
		t.Fatal(err)
	}
	return sys, r
}

func TestFakeResticLs(t *testing.T) {
	sys, _ := fakeResticHost(t)
	res, err := sys.ResticRead(context.Background(), ResticLsArgs("/srv/repo", testResticID[:8], "/mnt/media", false), nil)
	if err != nil || res.Code != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	// The snapshot, the folder, then four entries; the newline is escaped.
	if len(lines) != 6 || !strings.Contains(lines[0], `"struct_type":"snapshot"`) || !strings.Contains(res.Stdout, `new\nline.txt`) {
		t.Fatalf("%q", lines)
	}
	var n struct{ Path, Type string }
	if err := json.Unmarshal([]byte(lines[1]), &n); err != nil || n.Path != "/mnt/media" || n.Type != "dir" {
		t.Errorf("%s %v", lines[1], err)
	}
	res, _ = sys.ResticRead(context.Background(), ResticLsArgs("/srv/repo", "deadbeef", "/", false), nil)
	if res.Code == 0 || !strings.Contains(res.Stderr, "no matching ID") {
		t.Errorf("%+v", res)
	}
	if _, err := sys.ResticRead(context.Background(), []string{"--repo", "/srv/repo", "forget"}, nil); err == nil {
		t.Error("forget ran")
	}
}

// extractWith is a BackupRestoreSpec's Extract through the fake restic.
func extractWith(sys *System, p string) func(context.Context, *os.File) error {
	return func(ctx context.Context, stage *os.File) error {
		code, err := sys.ResticStream(ctx, ResticRestoreArgs("/srv/repo", testResticID, p), nil, []*os.File{stage}, nil, nil)
		if err == nil && code != 0 {
			err = errors.New("restic failed")
		}
		return err
	}
}

func noStagingIn(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), RestoreStagingPrefix) {
			t.Errorf("%s left in %s", e.Name(), dir)
		}
	}
}

func TestRestoreFromBackup(t *testing.T) {
	sys, _ := fakeResticHost(t)
	ctx := context.Background()
	live := sys.HostPath("/mnt/media")
	taken := time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC)
	restore := func(p, folder string) (RestoreDone, error) {
		return sys.RestoreFromBackup(ctx, BackupRestoreSpec{Folder: folder, Path: p, Need: 4, Taken: &taken, Extract: extractWith(sys, p)})
	}
	// report.docx is there: the restored one goes beside it.
	done, err := restore("/mnt/media/report.docx", "/mnt/media")
	if err != nil || done.Kind != EntryFile || done.Final != RestoredNameFrom("report.docx", "backup", &taken, 1) || !strings.Contains(done.Final, "(from backup 2026-03-01") {
		t.Fatalf("%+v %v", done, err)
	}
	if b, _ := os.ReadFile(filepath.Join(live, "report.docx")); string(b) != "march" {
		t.Error("the file there now was changed")
	}
	if b, _ := os.ReadFile(filepath.Join(live, done.Final)); string(b) != "then" {
		t.Error("the restored file")
	}
	// And again: a second name.
	if done, err := restore("/mnt/media/report.docx", "/mnt/media"); err != nil || done.Final != RestoredNameFrom("report.docx", "backup", &taken, 2) {
		t.Errorf("%+v %v", done, err)
	}
	// A folder into another folder, under its own name.
	if done, err := restore("/mnt/media/Projects", "/mnt/media/Projects/2026"); err != nil || done.Final != "Projects" || done.Kind != EntryFolder {
		t.Errorf("%+v %v", done, err)
	}
	// A link is placed as a link, never followed. shadow is taken.
	done, err = restore("/mnt/media/shadow", "/mnt/media/Projects")
	if err != nil || done.Kind != EntryLink || done.Final != "shadow" {
		t.Fatalf("%+v %v", done, err)
	}
	if target, err := os.Readlink(filepath.Join(live, "Projects", "shadow")); err != nil || target != "/etc/shadow" {
		t.Errorf("%q %v", target, err)
	}
	// A name with a newline.
	if done, err := restore("/mnt/media/new\nline.txt", "/mnt/media"); err != nil || done.Final != "new\nline.txt" {
		t.Errorf("%+v %v", done, err)
	}
	noStagingIn(t, live)
	noStagingIn(t, filepath.Join(live, "Projects"))
}

func TestRestoreFromBackupRefuses(t *testing.T) {
	sys, r := fakeResticHost(t)
	ctx := context.Background()
	live := sys.HostPath("/mnt/media")
	ran := false
	spec := func(p, folder string, need int64) BackupRestoreSpec {
		return BackupRestoreSpec{Folder: folder, Path: p, Need: need, Extract: func(context.Context, *os.File) error { ran = true; return nil }}
	}
	for _, s := range []BackupRestoreSpec{
		spec("/", "/mnt/media", 1),
		spec("/mnt/../etc", "/mnt/media", 1),
		spec("/mnt/media/x", "/mnt/media/linkdir", 1),   // a link on the way
		spec("/mnt/media/x", "/mnt/media/nothing", 1),   // not there
		spec("/mnt/media/x", "/mnt/media", 1<<62),       // no room
		spec("/mnt/media/x", "/mnt/media/.zfs/snap", 1), // a snapshot folder
	} {
		if _, err := sys.RestoreFromBackup(ctx, s); err == nil {
			t.Errorf("%+v was allowed", s)
		}
	}
	if ran {
		t.Error("restic ran before a refusal")
	}
	// restic fails half way, or restores nothing: nothing is left.
	s := spec("/mnt/media/report.docx", "/mnt/media", 1)
	s.Extract = func(_ context.Context, stage *os.File) error {
		if err := os.WriteFile(fdPath(int(stage.Fd()))+"/partial", []byte("x"), 0o644); err != nil {
			return err
		}
		return errors.New("restic failed")
	}
	if _, err := sys.RestoreFromBackup(ctx, s); err == nil || err.Error() != "restic failed" {
		t.Errorf("%v", err)
	}
	s.Extract = func(context.Context, *os.File) error { return nil }
	if _, err := sys.RestoreFromBackup(ctx, s); err == nil || !strings.Contains(err.Error(), "did not restore") {
		t.Errorf("%v", err)
	}
	// Stopped while restic runs.
	r.SetResticPace(time.Hour)
	sctx, cancel := context.WithCancel(ctx)
	s = spec("/mnt/media/Projects", "/mnt/media", 1)
	s.OnStaging = func(string) { cancel() }
	s.Extract = extractWith(sys, "/mnt/media/Projects")
	if _, err := sys.RestoreFromBackup(sctx, s); err == nil {
		t.Error("a stopped restore succeeded")
	}
	noStagingIn(t, live)
	if _, err := os.Lstat(filepath.Join(live, "Projects", "plan.txt")); err != nil {
		t.Error("the folder there now was touched")
	}
}

func TestRestoredNameFrom(t *testing.T) {
	taken := time.Date(2026, 3, 1, 2, 0, 0, 0, time.Local)
	for _, tt := range []struct {
		source string
		taken  *time.Time
		n      int
		want   string
	}{
		{"", &taken, 1, "report (from 2026-03-01 02-00).docx"},
		{"backup", &taken, 1, "report (from backup 2026-03-01 02-00).docx"},
		{"backup", &taken, 2, "report (from backup 2026-03-01 02-00, 2).docx"},
		{"backup", nil, 1, "report (from backup).docx"},
	} {
		if got := RestoredNameFrom("report.docx", tt.source, tt.taken, tt.n); got != tt.want {
			t.Errorf("%+v: %q", tt, got)
		}
	}
}
