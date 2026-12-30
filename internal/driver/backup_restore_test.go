package driver

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// fakeResticRepo installs a restic stand-in whose repository is a plain folder:
// the snapshot holds whatever is under repo (repo+"/srv/docs/a.txt" is the
// backed-up /srv/docs/a.txt). `ls` and `restore --include` behave like
// restic's: ls prints the folder's own node, then its children; restore
// recreates the included path, with its parent folders, under --target.
// A file repo+".fail" makes restore write part of the data and fail; a
// file repo+".slow" makes it write part and then hang until killed. A
// folder with a file .unrecorded is listed without a time, as the folder a
// Rustic backup was made of.
func fakeResticRepo(t *testing.T) (repo string) {
	t.Helper()
	bin := t.TempDir()
	saved := toolDirs
	toolDirs = []string{bin}
	t.Cleanup(func() { toolDirs = saved })
	script := `#!/bin/sh
fx="$RESTIC_REPOSITORY"
node() { # name type path size
  m=2026-01-02T03:04:05.123456789Z
  [ ! -f "$fx$3/.unrecorded" ] || m=0001-01-01T00:00:00Z
  printf '{"name":"%s","type":"%s","path":"%s","size":%s,"mtime":"%s","struct_type":"node"}\n' "$1" "$2" "$3" "$4" "$m"
}
case "$1" in
ls)
  dir="$4"
  echo '{"struct_type":"snapshot","id":"a1b2c3d4"}'
  if [ "$dir" != / ]; then
    [ -e "$fx$dir" ] || exit 0
    if [ -d "$fx$dir" ]; then node "$(basename "$dir")" dir "$dir" 0; else node "$(basename "$dir")" file "$dir" 1; exit 0; fi
  fi
  for f in "$fx${dir%/}"/*; do
    [ -e "$f" ] || continue
    n=$(basename "$f"); p="${dir%/}/$n"
    if [ -d "$f" ]; then node "$n" dir "$p" 0; else node "$n" file "$p" "$(wc -c <"$f")"; fi
  done ;;
restore)
  t="$4"; inc="$6"
  if [ -f "$fx.fail" ]; then echo partial >"$t/partial"; echo "Fatal: pack is damaged" >&2; exit 1; fi
  if [ -f "$fx.slow" ]; then echo partial >"$t/partial"; exec sleep 30; fi
  if [ -z "$inc" ]; then cp -a "$fx/." "$t/"; exit 0; fi
  p=$(printf '%s' "$inc" | sed 's/\\\(.\)/\1/g')
  mkdir -p "$t$(dirname "$p")" && cp -a "$fx$p" "$t$p" && echo "Summary: Restored 1 files/dirs" ;;
*) echo "unexpected restic $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "restic"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(t.TempDir(), "repo")
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

var testCreds = domain.RepoCredentials{Password: "pw"}

func TestBackupFilesListsOneFolderFoldersFirst(t *testing.T) {
	repo := fakeResticRepo(t)
	put(t, repo+"/srv/docs/b.txt", "bee")
	put(t, repo+"/srv/docs/a.txt", "a")
	put(t, repo+"/srv/docs/zz/c.txt", "c")
	h := NewLinux()
	ctx := context.Background()

	res, err := h.ListBackupFiles(ctx, repo, testCreds, "", "a1b2c3d4", "/srv/docs")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range res.Files {
		got = append(got, fmt.Sprintf("%s:%t:%d", f.Path, f.IsDir, f.SizeBytes))
	}
	if want := "/srv/docs/zz:true:0 /srv/docs/a.txt:false:1 /srv/docs/b.txt:false:3"; strings.Join(got, " ") != want {
		t.Fatalf("listing = %v, want %s (folders first, the folder itself left out)", got, want)
	}
	if res.Files[1].ModTime != "2026-01-02T03:04:05Z" || res.Truncated {
		t.Fatalf("mod time / truncated: %+v", res)
	}
	if res, err := h.ListBackupFiles(ctx, repo, testCreds, "", "a1b2c3d4", "/"); err != nil || len(res.Files) != 1 || res.Files[0].Path != "/srv" {
		t.Fatalf("root listing: %+v %v", res, err)
	}
	if _, err := h.ListBackupFiles(ctx, repo, testCreds, "", "a1b2c3d4", "/srv/nope"); err == nil || !strings.Contains(err.Error(), "not in snapshot") {
		t.Fatalf("missing folder: %v", err)
	}
	if _, err := h.ListBackupFiles(ctx, repo, testCreds, "", "a1b2c3d4", "/srv/docs/a.txt"); err == nil || !strings.Contains(err.Error(), "is a file") {
		t.Fatalf("file as folder: %v", err)
	}
	for _, bad := range []struct{ snap, dir string }{{"latest", "/"}, {"a1b2c3d4", "srv"}, {"a1b2c3d4", "/srv/../etc"}, {"--x", "/"}} {
		if _, err := h.ListBackupFiles(ctx, repo, testCreds, "", bad.snap, bad.dir); err == nil {
			t.Errorf("ListBackupFiles(%q, %q) was not refused", bad.snap, bad.dir)
		}
	}
}

func TestBackupFilesStopsAtTheLimit(t *testing.T) {
	fakeTools(t, map[string]string{"restic": `[ "$1" = ls ] || exit 2
exec awk -v n=` + fmt.Sprint(domain.MaxBackupFiles+3) + ` 'BEGIN {
  print "{\"struct_type\":\"snapshot\",\"id\":\"a1b2c3d4\"}"
  print "{\"name\":\"big\",\"type\":\"dir\",\"path\":\"/big\",\"struct_type\":\"node\"}"
  for (i = 0; i < n; i++) printf "{\"name\":\"f%05d\",\"type\":\"file\",\"path\":\"/big/f%05d\",\"size\":0,\"mtime\":\"2026-01-02T03:04:05Z\",\"struct_type\":\"node\"}\n", i, i
}'
`})
	res, err := NewLinux().ListBackupFiles(context.Background(), "/srv/backups/repo", testCreds, "", "a1b2c3d4", "/big")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != domain.MaxBackupFiles || !res.Truncated {
		t.Fatalf("got %d files, truncated=%t; want %d and truncated", len(res.Files), res.Truncated, domain.MaxBackupFiles)
	}
}

func TestRestoreBesideTheOriginalLandsInANewFolder(t *testing.T) {
	repo := fakeResticRepo(t)
	put(t, repo+"/srv/docs/sub/report.txt", "from the backup")
	dest := t.TempDir()
	put(t, dest+"/report.txt", "live data")

	sum, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
		Repo: repo, SnapshotID: "a1b2c3d4", Path: "/srv/docs/sub/report.txt", TargetDir: dest,
	}, testCreds, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := readText(t, dest+"/report.txt"); got != "live data" {
		t.Fatalf("live file changed: %q", got)
	}
	matches, _ := filepath.Glob(dest + "/diskyard-restore-*")
	if len(matches) != 1 {
		t.Fatalf("want one restore folder, got %v", matches)
	}
	if got := entries(t, matches[0]); strings.Join(got, ",") != "report.txt" {
		t.Fatalf("restore folder holds %v, want just report.txt (no /srv/docs/sub chain)", got)
	}
	if got := readText(t, matches[0]+"/report.txt"); got != "from the backup" {
		t.Fatalf("restored %q", got)
	}
	if !strings.Contains(sum, matches[0]+"/report.txt") {
		t.Fatalf("summary %q does not say where", sum)
	}
	fi, _ := os.Stat(matches[0])
	di, _ := os.Stat(dest)
	if fi.Mode().Perm() != di.Mode().Perm() {
		t.Fatalf("restore folder mode %v, want the destination's %v", fi.Mode().Perm(), di.Mode().Perm())
	}
}

func TestRestoreFolderAndWholeSnapshot(t *testing.T) {
	repo := fakeResticRepo(t)
	put(t, repo+"/srv/docs/sub/a.txt", "a")
	dest := t.TempDir()
	h := NewLinux()
	if _, err := h.RestoreBackup(context.Background(), domain.BackupRestoreRequest{Repo: repo, SnapshotID: "a1b2c3d4", Path: "/srv/docs", TargetDir: dest}, testCreds, io.Discard); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(dest + "/diskyard-restore-*/docs/sub/a.txt")
	if len(matches) != 1 {
		t.Fatalf("folder restore: %v", matches)
	}
	whole := t.TempDir()
	if _, err := h.RestoreBackup(context.Background(), domain.BackupRestoreRequest{Repo: repo, SnapshotID: "a1b2c3d4", TargetDir: whole}, testCreds, io.Discard); err != nil {
		t.Fatal(err)
	}
	if matches, _ := filepath.Glob(whole + "/diskyard-restore-*/srv/docs/sub/a.txt"); len(matches) != 1 {
		t.Fatalf("whole-snapshot restore keeps full paths: %v", matches)
	}
}

// The folder a Rustic backup was made of is stored as 0755; a private one
// must not come back open.
func TestRestoreKeepsAFolderWithoutStoredPermissionsPrivate(t *testing.T) {
	repo := fakeResticRepo(t)
	share := t.TempDir()
	priv := share + "/private"
	put(t, priv+"/now.txt", "now")
	put(t, repo+priv+"/a.txt", "a")
	put(t, repo+priv+"/sub/b.txt", "b")
	put(t, repo+priv+"/.unrecorded", "")
	if err := os.Chmod(priv, 0o710|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	mode := func(p string) os.FileMode {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode() &^ os.ModeDir
	}
	restore := func(p string, inPlace bool) string {
		t.Helper()
		var log strings.Builder
		if _, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
			Repo: repo, SnapshotID: "a1b2c3d4", Path: p, TargetDir: share, InPlace: inPlace,
		}, testCreds, &log); err != nil {
			t.Fatal(err)
		}
		return log.String()
	}
	log := restore(priv, true)
	if got := mode(priv); got != 0o710|os.ModeSetgid {
		t.Errorf("restored over the original with mode %v", got)
	}
	if got := mode(priv + "/sub"); got != 0o755 {
		t.Errorf("a folder the snapshot describes got mode %v", got)
	}
	if !strings.Contains(log, "those of the current one") {
		t.Errorf("the log does not say it: %s", log)
	}

	// Nothing to copy from: closed.
	if err := os.RemoveAll(priv); err != nil {
		t.Fatal(err)
	}
	log = restore(priv, false)
	found, _ := filepath.Glob(share + "/diskyard-restore-*/private")
	if len(found) != 1 || mode(found[0]) != 0o700 {
		t.Errorf("restored beside: %v", found)
	}
	if !strings.Contains(log, "only root can open") {
		t.Errorf("the log does not say it: %s", log)
	}
	// Without a stored folder above it, restic's snapshots change nothing.
	if err := os.Remove(repo + priv + "/.unrecorded"); err != nil {
		t.Fatal(err)
	}
	restore(priv, true)
	if got := mode(priv); got != 0o755 {
		t.Errorf("a folder the snapshot describes got mode %v", got)
	}
}

func TestRestoreInPlaceKeepsTheCurrentVersion(t *testing.T) {
	eachRestoreMove(t, restoreInPlaceKeepsTheCurrentVersion)
}

func restoreInPlaceKeepsTheCurrentVersion(t *testing.T) {
	repo := fakeResticRepo(t)
	live := t.TempDir()
	put(t, repo+live+"/doc.txt", "old good version")
	put(t, live+"/doc.txt", "ransomware")
	put(t, live+"/other.txt", "untouched")

	sum, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
		Repo: repo, SnapshotID: "a1b2c3d4", Path: live + "/doc.txt", TargetDir: live, InPlace: true,
	}, testCreds, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := readText(t, live+"/doc.txt"); got != "old good version" {
		t.Fatalf("in place: %q", got)
	}
	kept, _ := filepath.Glob(live + "/doc.txt.before-restore-*")
	if len(kept) != 1 || readText(t, kept[0]) != "ransomware" {
		t.Fatalf("previous version not kept: %v", kept)
	}
	if got := entries(t, live); len(got) != 3 {
		t.Fatalf("leftovers in %s: %v", live, got)
	}
	if !strings.Contains(sum, kept[0]) {
		t.Fatalf("summary %q does not name the kept version", sum)
	}

	// A file deleted since the backup comes back with nothing to keep.
	put(t, repo+live+"/gone.txt", "back")
	if _, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
		Repo: repo, SnapshotID: "a1b2c3d4", Path: live + "/gone.txt", TargetDir: live, InPlace: true,
	}, testCreds, io.Discard); err != nil || readText(t, live+"/gone.txt") != "back" {
		t.Fatalf("restore of a deleted file: %v", err)
	}
}

type restoreLogFunc func(string)

func (f restoreLogFunc) Write(p []byte) (int, error) {
	f(string(p))
	return len(p), nil
}

func TestRestoreInPlacePreservesConcurrentWrite(t *testing.T) {
	eachRestoreMove(t, restoreInPlacePreservesConcurrentWrite)
}

func restoreInPlacePreservesConcurrentWrite(t *testing.T) {
	repo := fakeResticRepo(t)
	live := t.TempDir()
	doc := live + "/doc.txt"
	put(t, repo+doc, "snapshot")
	put(t, doc, "original")
	// A client saves a new copy after the original moves aside.
	log := restoreLogFunc(func(line string) {
		if strings.Contains(line, "Moved the current") {
			put(t, doc, "new save")
		}
	})
	_, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
		Repo: repo, SnapshotID: "a1b2c3d4", Path: doc, TargetDir: live, InPlace: true,
	}, testCreds, log)
	if got := readText(t, doc); got != "new save" {
		t.Fatalf("lost concurrent write, found %q", got)
	}
	kept, _ := filepath.Glob(doc + ".before-restore-*")
	if len(kept) != 1 || readText(t, kept[0]) != "original" || err == nil || !strings.Contains(err.Error(), kept[0]) {
		t.Fatalf("previous copy %v, error %v", kept, err)
	}
	if files := entries(t, live); len(files) != 2 {
		t.Fatalf("unfinished restore left behind: %v", files)
	}
}

func TestFailedOrCanceledRestoreLeavesNothingBehind(t *testing.T) {
	for _, mode := range []string{".fail", ".slow"} {
		t.Run(mode, func(t *testing.T) {
			repo := fakeResticRepo(t)
			put(t, repo+"/srv/a.txt", "a")
			put(t, repo+mode, "")
			dest := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == ".slow" {
				go func() {
					for {
						if m, _ := filepath.Glob(dest + "/diskyard-restore-*/partial"); len(m) > 0 {
							cancel()
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			var log strings.Builder
			_, err := NewLinux().RestoreBackup(ctx, domain.BackupRestoreRequest{Repo: repo, SnapshotID: "a1b2c3d4", Path: "/srv/a.txt", TargetDir: dest}, testCreds, &log)
			if err == nil {
				t.Fatal("restore did not fail")
			}
			if got := entries(t, dest); len(got) != 0 {
				t.Fatalf("left behind %v; log:\n%s", got, log.String())
			}
			if !strings.Contains(log.String(), "Removed the unfinished restore folder") {
				t.Fatalf("log does not say the partial restore was removed:\n%s", log.String())
			}
		})
	}
}

func TestRestoreRefusesBadDestinationsAndMissingItems(t *testing.T) {
	repo := fakeResticRepo(t)
	put(t, repo+"/srv/a.txt", "a")
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(base, "file"), "")
	h := NewLinux()
	for _, c := range []struct {
		name string
		req  domain.BackupRestoreRequest
		want string
	}{
		{"symlink destination", domain.BackupRestoreRequest{Path: "/srv/a.txt", TargetDir: filepath.Join(base, "link")}, "symlink"},
		{"missing destination", domain.BackupRestoreRequest{Path: "/srv/a.txt", TargetDir: filepath.Join(base, "nope")}, "does not exist"},
		{"file destination", domain.BackupRestoreRequest{Path: "/srv/a.txt", TargetDir: filepath.Join(base, "file")}, "not a folder"},
		{"not in the snapshot", domain.BackupRestoreRequest{Path: "/srv/missing.txt", TargetDir: real}, "not in snapshot"},
		{"in place elsewhere", domain.BackupRestoreRequest{Path: "/srv/a.txt", TargetDir: real, InPlace: true}, "in-place"},
		{"snapshot alias", domain.BackupRestoreRequest{SnapshotID: "latest", Path: "/srv/a.txt", TargetDir: real}, "invalid backup snapshot id"},
	} {
		req := c.req
		req.Repo = repo
		if req.SnapshotID == "" {
			req.SnapshotID = "a1b2c3d4"
		}
		if _, err := h.RestoreBackup(context.Background(), req, testCreds, io.Discard); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error about %q", c.name, err, c.want)
		}
	}
	if got := entries(t, real); len(got) != 0 {
		t.Fatalf("a refused restore wrote %v", got)
	}
}

// The mock checks what the real driver checks.
func TestMockBackupBrowseAndRestoreMatchTheRealChecks(t *testing.T) {
	m := NewMock()
	ctx := context.Background()
	res, err := m.ListBackupFiles(ctx, "/srv/backups/repo", testCreds, "", "a1b2c3d4", "/srv/documents")
	if err != nil || len(res.Files) == 0 || !res.Files[0].IsDir {
		t.Fatalf("mock listing: %+v %v", res, err)
	}
	if res, err := m.ListBackupFiles(ctx, "/srv/backups/repo", testCreds, "", "a1b2c3d4", "/"); err != nil || len(res.Files) != 1 || res.Files[0].Path != "/srv" {
		t.Fatalf("mock root: %+v %v", res, err)
	}
	if _, err := m.ListBackupFiles(ctx, "/srv/backups/repo", testCreds, "", "a1b2c3d4", "/srv/documents/notes.txt"); err == nil || !strings.Contains(err.Error(), "is a file") {
		t.Fatalf("mock file as folder: %v", err)
	}
	if _, err := m.ListBackupFiles(ctx, "/srv/backups/repo", testCreds, "", "ffffffff", "/"); err == nil {
		t.Fatal("mock listed an unknown snapshot")
	}
	if _, err := m.RestoreBackup(ctx, domain.BackupRestoreRequest{Repo: "/srv/backups/repo", SnapshotID: "a1b2c3d4", Path: "/srv/documents/nope.txt", TargetDir: "/srv/documents"}, testCreds, io.Discard); err == nil {
		t.Fatal("mock restored a path that is not in the snapshot")
	}
	if _, err := m.RestoreBackup(ctx, domain.BackupRestoreRequest{Repo: "/srv/backups/repo", SnapshotID: "a1b2c3d4", Path: "/srv/documents/notes.txt", TargetDir: "/srv", InPlace: true}, testCreds, io.Discard); err == nil {
		t.Fatal("mock accepted an in-place restore into another folder")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.RestoreBackup(cctx, domain.BackupRestoreRequest{Repo: "/srv/backups/repo", SnapshotID: "a1b2c3d4", Path: "/srv/documents/notes.txt", TargetDir: "/srv/documents"}, testCreds, io.Discard); err == nil {
		t.Fatal("mock restore ignored cancel")
	}
}

// A listing stopped early (the item was found, the folder is too big) is
// interrupted, not killed: restic then removes its lock from the
// repository, which would otherwise make the next check fail.
func TestStoppedListingLetsResticRemoveItsLock(t *testing.T) {
	dir := fakeTools(t, map[string]string{"restic": `trap 'touch "@DIR@/interrupted"; exit 130' INT
echo '{"struct_type":"node","type":"file","path":"/srv/f","size":1}'
while :; do sleep 0.05; done
`})
	done := make(chan error, 1)
	go func() {
		_, err := NewLinux().ListBackupFiles(context.Background(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, "", "a1b2c3d4", "/srv/f")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "is a file") {
			t.Fatalf("want a not-a-folder error, got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped listing did not end")
	}
	if _, err := os.Stat(filepath.Join(dir, "interrupted")); err != nil {
		t.Fatal("restic was killed, not interrupted")
	}
}

// A line too long to read ends the listing with an error: restic, still
// writing the rest of it, is stopped instead of waited for.
func TestListingWithAnUnreadableLineEnds(t *testing.T) {
	fakeTools(t, map[string]string{"restic": `exec head -c 8000000 /dev/zero
`})
	done := make(chan error, 1)
	go func() {
		_, err := NewLinux().ListBackupFiles(context.Background(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, "", "a1b2c3d4", "/srv")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "token too long") {
			t.Fatalf("want the read error, got %v", err)
		}
	case <-time.After(40 * time.Second):
		t.Fatal("the listing did not end")
	}
}
