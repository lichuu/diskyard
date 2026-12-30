package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

const rusticTestID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeRustic answers as Rustic 0.12 does for a snapshot of /srv holding
// "a[1]*.txt" (12 bytes), a name that leads out of the snapshot and a file
// too big to sample. Each run records its arguments, one per line and
// a line after each run, its environment and its folder, and checks that the
// profile it was given is an empty file in that folder.
const fakeRustic = `for a in "$@"; do printf '%s\n' "$a" >> "@DIR@/args"; done
echo "=== end of run" >> "@DIR@/args"
env >> "@DIR@/env"
pwd >> "@DIR@/cwd"
[ "$1" = -P ] && [ -f "$2.toml" ] && ! grep -q . "$2.toml" || { echo "error: no private profile" >&2; exit 9; }
shift 4
last=""; for a in "$@"; do last=$a; done
case "$1" in
snapshots)
  echo '[{"group_key":{"hostname":"nas","label":"","paths":["/srv"]},"snapshots":[{"id":"` + rusticTestID + `","time":"2026-12-01T03:00:00.5+01:00","hostname":"nas","paths":["/srv"],"tags":[]}]}]'
  ;;
check) echo "[INFO] repository local:/srv/backups/repo: password is correct." >&2 ;;
list)
  [ "$2" = indexpacks ] || { echo "error: unexpected list $2" >&2; exit 2; }
  echo "[INFO] repository local:/srv/backups/repo: password is correct." >&2
  for i in 01 02 03 04 05 06 07 08 09 0a; do
    echo "Data PackId(${i}00000000000000000000000000000000000000000000000000000000000000) 1048576 "
  done ;;
ls)
  case "$last" in
  *:/) echo '[{"path":"srv","type":"dir","mode":2147484141}]' ;;
  *:/srv) echo '[{"path":"a[1]*.txt","type":"file","size":12,"mtime":"2026-12-01T02:00:00+01:00"},{"path":"../etc","type":"dir"},{"path":"huge.bin","type":"file","size":999999999}]' ;;
  *:/srv/*)
    echo 'error: ` + "`rustic_core`" + ` experienced an error related to ` + "`internal operations`" + `.' >&2
    printf '\nMessage:\nNode %s not found in tree.\n\nWe believe this is a bug\n' "x" >&2
    exit 1 ;;
  *) echo '[{"path":"srv","type":"dir"},{"path":"srv/a[1]*.txt","type":"file","size":12},{"path":"srv/../etc/shadow","type":"file","size":5},{"path":"srv/huge.bin","type":"file","size":999999999}]' ;;
  esac ;;
restore)
  printf 'hello world\n' > "$last/a[1]*.txt"
  (cd "$last" && pwd -P) > "@DIR@/target"
  ;;
dump) printf 'hello world\n' ;;
*) echo "error: unexpected $1" >&2; exit 2 ;;
esac
`

// runs splits the recorded arguments into one list per run.
func runs(t *testing.T, dir string) [][]string {
	t.Helper()
	var out [][]string
	var cur []string
	for _, l := range readLines(t, filepath.Join(dir, "args")) {
		if l == "=== end of run" {
			out, cur = append(out, cur), nil
			continue
		}
		cur = append(cur, l)
	}
	return out
}

func TestRusticInterruptedReadsDoNotReportSuccess(t *testing.T) {
	// Rustic 0.12 exits successfully on SIGINT, even mid-restore.
	fakeTools(t, map[string]string{"rustic": `shift 4
case "$1" in
  check|restore) printf '[INFO] Ctrl-C received, shutting down...' >&2 ;;
  list|snapshots|dump)
    if [ "$1" = snapshots ]; then echo '[]'; fi
    printf '[INFO] Ctrl-C received, shutting down...' >&2 ;;
  ls) exit 0 ;;
  *) exit 1 ;;
esac`})
	ctx := context.Background()
	var log bytes.Buffer
	h := NewLinux()
	repo := t.TempDir()
	if sum, err := h.VerifyBackup(ctx, repo, testCreds, "rustic", "", false, 0, &log); err == nil || !strings.Contains(err.Error(), "stopped") || strings.Contains(log.String(), "found no errors") {
		t.Errorf("interrupted check: %q, %v, log %q", sum, err, log.String())
	}
	dir := t.TempDir()
	req := domain.BackupRestoreRequest{Repo: repo, SnapshotID: rusticTestID, TargetDir: dir, Engine: "rustic"}
	if sum, err := h.RestoreBackup(ctx, req, testCreds, &log); err == nil || !strings.Contains(err.Error(), "stopped") || len(entries(t, dir)) != 0 {
		t.Errorf("interrupted restore: %q, %v, files %v", sum, err, entries(t, dir))
	}
	if _, err := h.ListBackupFiles(ctx, repo, testCreds, "rustic", rusticTestID, "/"); err == nil {
		t.Error("accepted an empty response as a listing")
	}
	r, err := rusticEngine{}.Open(repo, testCreds)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Snapshots(ctx); err == nil {
		t.Error("accepted an interrupted snapshot list")
	}
	if _, err := r.(*rusticRepo).indexPacks(ctx); err == nil {
		t.Error("accepted an interrupted pack count")
	}
	empty := filepath.Join(dir, "empty")
	put(t, empty, "")
	if err := r.(*rusticRepo).compareRestored(ctx, rusticTestID, "/empty", empty); err == nil {
		t.Error("accepted an interrupted dump as an empty file")
	}
}

func TestRusticVerifyChecksRestoresAndCompares(t *testing.T) {
	dir := fakeTools(t, map[string]string{"rustic": fakeRustic})
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	savedRand := verifyRandIntn
	verifyRandIntn = func(int) int { return 0 }
	t.Cleanup(func() { verifyRandIntn = savedRand })
	savedRoot := checkCacheRoot
	checkCacheRoot = t.TempDir()
	t.Cleanup(func() { checkCacheRoot = savedRoot })

	const pw = "s3cr3t-pw"
	var logBuf bytes.Buffer
	sum, err := NewLinux().VerifyBackup(context.Background(), "/srv/backups/repo", domain.RepoCredentials{Password: pw}, "rustic", "10%", true, 1, &logBuf)
	if err != nil {
		t.Fatalf("VerifyBackup: %v\n%s", err, logBuf.String())
	}
	digest := sha256.Sum256([]byte("hello world\n"))
	want := "Verified repo integrity + test-restored /srv/a[1]*.txt (12 bytes, sha256:" + hex.EncodeToString(digest[:])[:12] + ")"
	if sum != want {
		t.Fatalf("summary = %q, want %q", sum, want)
	}
	if !strings.Contains(logBuf.String(), "Subset 10%: Rustic reads group 1/10, 1 of 10 packs (1 of 10 with file data, 1.0 MB of 10.5 MB)") ||
		!strings.Contains(logBuf.String(), "rustic check found no errors") || !strings.Contains(logBuf.String(), "Compared 1 restored file(s) with the snapshot") {
		t.Fatalf("log:\n%s", logBuf.String())
	}

	all := runs(t, dir)
	var cmds []string
	for _, r := range all {
		if len(r) < 5 || r[0] != "-P" || r[2] != "--no-progress" || r[3] != "--show-time-offset" {
			t.Fatalf("run without Diskyard's global flags: %q", r)
		}
		cmds = append(cmds, strings.Join(r[4:], " "))
	}
	profile := all[0][1]
	target := strings.TrimSpace(readLines(t, filepath.Join(dir, "target"))[0])
	// The check has a cache of its own: neither Rustic's usual one, which
	// hides damage, nor none, which reads every folder record on its own.
	cache := ""
	if len(all) > 1 && len(all[1]) > 6 && all[1][5] == "--cache-dir" {
		cache = all[1][6]
	}
	if !strings.HasPrefix(cache, checkCacheRoot+"/diskyard-check-") {
		t.Fatalf("the check's cache is %q: %q", cache, cmds)
	}
	if left := entries(t, checkCacheRoot); len(left) != 0 {
		t.Fatalf("the check left its cache behind: %v", left)
	}
	wantCmds := []string{
		"list indexpacks",
		"check --cache-dir " + cache + " --read-data --read-data-subset=1/10",
		"ls --json --long --recursive -- latest",
		"snapshots --json",
		"ls --json --long -- " + rusticTestID + ":/srv",
		"restore --numeric-id -- " + rusticTestID + ":/srv/a[1]*.txt /proc/self/fd/3",
		"dump -- " + rusticTestID + ":/srv/a[1]*.txt",
	}
	if !slices.Equal(cmds, wantCmds) {
		t.Fatalf("rustic runs:\n%s\nwant:\n%s", strings.Join(cmds, "\n"), strings.Join(wantCmds, "\n"))
	}
	if !strings.HasPrefix(target, tmp+"/diskyard-verify-") || !strings.HasSuffix(target, "/srv") {
		t.Fatalf("restore target %q", target)
	}
	// One private folder for the whole session: the profile's folder,
	// Rustic's current folder, gone afterwards.
	priv := filepath.Dir(profile)
	if !strings.HasPrefix(priv, tmp+"/diskyard-cred-") || filepath.Base(profile) != "diskyard" {
		t.Fatalf("profile %q is not in a private folder", profile)
	}
	for _, r := range all {
		if r[1] != profile {
			t.Fatalf("runs use different profiles: %q, %q", r[1], profile)
		}
	}
	for _, cwd := range readLines(t, filepath.Join(dir, "cwd")) {
		if cwd != priv {
			t.Fatalf("rustic ran in %q, not in its private folder %q", cwd, priv)
		}
	}
	if _, err := os.Stat(priv); !os.IsNotExist(err) {
		t.Fatalf("private folder %s left behind (err=%v)", priv, err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("temp restore dir %s not removed (err=%v)", target, err)
	}

	// Nothing but the variables Diskyard sets; the password only in its own.
	allowed := map[string]bool{"LC_ALL": true, "PATH": true, "HOME": true, "PWD": true, "RUSTIC_PASSWORD": true, "RUSTIC_REPOSITORY": true}
	for _, line := range readLines(t, filepath.Join(dir, "env")) {
		k, v, _ := strings.Cut(line, "=")
		if !allowed[k] {
			t.Fatalf("rustic got variable %s", k)
		}
		if k == "RUSTIC_PASSWORD" && v != pw || k == "RUSTIC_REPOSITORY" && v != "local:/srv/backups/repo" {
			t.Fatalf("rustic got %s", line)
		}
	}
	for _, text := range append(cmds, logBuf.String()) {
		if strings.Contains(text, pw) {
			t.Fatalf("password leaked into arguments or log: %q", text)
		}
	}
}

func TestRusticVerifyRefusesIdlePipe(t *testing.T) {
	local := filepath.Join(t.TempDir(), "file")
	checkIdlePipe(t, local, func() error {
		return (&rusticRepo{}).compareRestored(context.Background(), rusticTestID, "/file", local)
	})
}

func TestRusticVerifyFindsADifferentRestore(t *testing.T) {
	fakeTools(t, map[string]string{"rustic": strings.Replace(fakeRustic, "dump) printf 'hello world\\n'", "dump) printf 'hello wOrld\\n'", 1)})
	t.Setenv("TMPDIR", t.TempDir())
	savedRand := verifyRandIntn
	verifyRandIntn = func(int) int { return 0 }
	t.Cleanup(func() { verifyRandIntn = savedRand })
	_, err := NewLinux().VerifyBackup(context.Background(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, "rustic", "", true, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "differs from the snapshot") {
		t.Fatalf("want a difference, got %v", err)
	}
}

func TestSameContent(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789"), 100_000)
	for _, c := range []struct {
		a, b []byte
		same bool
	}{
		{nil, nil, true},
		{[]byte("x"), nil, false},
		{nil, []byte("x"), false},
		{big, big, true},
		{big, big[:len(big)-1], false},
		{big[:len(big)-1], big, false},
		{big, append(append([]byte{}, big[:500_000]...), append([]byte("X"), big[500_001:]...)...), false},
	} {
		same, err := sameContent(bytes.NewReader(c.a), bytes.NewReader(c.b))
		if err != nil || same != c.same {
			t.Errorf("%d vs %d bytes: %v, %v", len(c.a), len(c.b), same, err)
		}
	}
}

func TestRusticListsAFolderAsResticDoes(t *testing.T) {
	fakeTools(t, map[string]string{"rustic": fakeRustic})
	t.Setenv("TMPDIR", t.TempDir())
	r, err := rusticEngine{}.Open("/srv/repo", domain.RepoCredentials{Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	var got []snapshotEntry
	if err := r.List(ctx, rusticTestID[:8], "/srv", func(e snapshotEntry) bool { got = append(got, e); return true }); err != nil {
		t.Fatal(err)
	}
	want := []snapshotEntry{
		{Path: "/srv", Kind: entryDir},
		{Path: "/srv/a[1]*.txt", Kind: entryFile, Size: 12, ModTime: "2026-12-01T01:00:00Z"},
		{Path: "/srv/huge.bin", Kind: entryFile, Size: 999999999},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("list /srv:\n%+v\nwant\n%+v", got, want)
	}
	// A path the snapshot does not hold: no entries and no error.
	got = nil
	if err := r.List(ctx, rusticTestID[:8], "/srv/missing/deeper", func(e snapshotEntry) bool { got = append(got, e); return true }); err != nil || got != nil {
		t.Fatalf("a missing folder: %+v, %v", got, err)
	}
	// visit returning false stops the listing.
	n := 0
	if err := r.Walk(ctx, latestSnapshot, func(snapshotEntry) bool { n++; return false }); err != nil || n != 1 {
		t.Fatalf("stopped walk: %d entries, %v", n, err)
	}
	snaps, err := r.Snapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantSnap := domain.BackupSnapshot{ID: rusticTestID[:8], Time: "2026-12-01T03:00:00.5+01:00", Hostname: "nas", Paths: []string{"/srv"}}
	if len(snaps) != 1 || snaps[0].ID != wantSnap.ID || snaps[0].Time != wantSnap.Time || snaps[0].Tags != nil || !slices.Equal(snaps[0].Paths, wantSnap.Paths) {
		t.Fatalf("snapshots %+v", snaps)
	}
}

// Each run opens the repository again, which takes seconds on a remote one:
// a folder takes one, unless what Rustic lists may be a file.
func TestRusticBrowsesAFolderInOneRun(t *testing.T) {
	// Answers as Rustic 0.12 does, see TestRealRusticBrowse.
	dir := fakeTools(t, map[string]string{"rustic": `for a in "$@"; do last=$a; done
echo "${last#*:}" >> "@DIR@/args"
fail() { printf 'Message:\n%s\n\n' "$1" >&2; exit 1; }
case "${last#*:}" in
/) echo '[{"path":"srv","type":"dir"}]' ;;
/srv) echo '[{"path":"docs","type":"dir"},{"path":"empty","type":"dir"},{"path":"f","type":"file","size":3},{"path":"link","type":"symlink"},{"path":"same","type":"dir"},{"path":"nest","type":"dir"},{"path":"first","type":"dir"},{"path":"cut","type":"dir"},{"path":"torn","type":"dir"},{"path":"gone","type":"dir"},{"path":"big","type":"dir"}]' ;;
/srv/docs) echo '[{"path":"b.txt","type":"file","size":3},{"path":"zz","type":"dir"},{"path":"a.txt","type":"file","size":1}]' ;;
/srv/empty) echo '[]' ;;
/srv/f) echo '[{"path":"f","type":"file","size":3}]' ;;
/srv/link) echo '[{"path":"link","type":"symlink"}]' ;;
/srv/same|/srv/same/same) echo '[{"path":"same","type":"file","size":4}]' ;;
/srv/nest) echo '[{"path":"nest","type":"dir"}]' ;;
/srv/first) echo '[{"path":"first","type":"file","size":5},{"path":"second","type":"file","size":6}]' ;;
/srv/cut) echo '[{"path":"x","type":"file","size":7},'; fail 'pack is damaged' ;;
/srv/torn) echo '[{"path":"torn","type":"file","size":8},'; fail 'pack is damaged' ;;
/srv/gone) fail 'tree is damaged' ;;
/srv/big) awk 'BEGIN { printf "["; for (i = 0; i < ` + fmt.Sprint(domain.MaxBackupFiles+3) + `; i++) printf "%s{\"path\":\"f%05d\",\"type\":\"file\"}", i ? "," : "", i; print "]" }' ;;
/srv/f/*|/srv/same/same/*) fail 'f is not a directory.' ;;
/offline*) fail 'no connection' ;;
*) fail 'Node x not found in tree.' ;;
esac
`})
	t.Setenv("TMPDIR", t.TempDir())
	notIn := func(p string) string { return p + " is not in snapshot " + rusticTestID }
	for _, c := range []struct {
		path string
		want string // the names listed, or the error
		runs []string
	}{
		{"/", "srv/", []string{"/"}},
		{"/srv/docs", "zz/ a.txt:1 b.txt:3", []string{"/srv/docs"}},
		{"/srv/empty", "", []string{"/srv/empty"}},
		{"/srv/nest", "nest/", []string{"/srv/nest"}},
		{"/srv/first", "first:5 second:6", []string{"/srv/first"}},
		// A file, and a folder that Rustic lists as it lists a file.
		{"/srv/f", "/srv/f is a file, not a folder", []string{"/srv/f", "/srv"}},
		{"/srv/link", "/srv/link is a file, not a folder", []string{"/srv/link", "/srv"}},
		{"/srv/same", "same:4", []string{"/srv/same", "/srv"}},
		{"/srv/same/same", "/srv/same/same is a file, not a folder", []string{"/srv/same/same", "/srv/same"}},
		// Nothing there.
		{"/srv/nope", notIn("/srv/nope"), []string{"/srv/nope", "/srv"}},
		{"/nope/deeper", notIn("/nope/deeper"), []string{"/nope/deeper", "/nope"}},
		{"/srv/f/x", notIn("/srv/f/x"), []string{"/srv/f/x", "/srv/f"}},
		// Damage, or no connection: said at once, not after another try.
		{"/srv/cut", "rustic ls failed: exit status 1: pack is damaged", []string{"/srv/cut"}},
		{"/srv/torn", "rustic ls failed: exit status 1: pack is damaged", []string{"/srv/torn"}},
		{"/srv/gone", "rustic ls failed: exit status 1: tree is damaged", []string{"/srv/gone"}},
		{"/offline/x", "rustic ls failed: exit status 1: no connection", []string{"/offline/x"}},
	} {
		if err := os.RemoveAll(filepath.Join(dir, "args")); err != nil {
			t.Fatal(err)
		}
		res, err := NewLinux().ListBackupFiles(context.Background(), "/srv/repo", testCreds, "rustic", rusticTestID, c.path)
		var names []string
		for _, f := range res.Files {
			if path.Dir(f.Path) != c.path {
				t.Errorf("%s lists %s", c.path, f.Path)
			}
			if f.IsDir {
				names = append(names, path.Base(f.Path)+"/")
			} else {
				names = append(names, fmt.Sprintf("%s:%d", path.Base(f.Path), f.SizeBytes))
			}
		}
		got := strings.Join(names, " ")
		if err != nil {
			got = err.Error()
		}
		if got != c.want || res.Truncated {
			t.Errorf("%s: %q, truncated %v, want %q", c.path, got, res.Truncated, c.want)
		}
		if runs := readLines(t, filepath.Join(dir, "args")); !slices.Equal(runs, c.runs) {
			t.Errorf("%s: Rustic listed %q, want %q", c.path, runs, c.runs)
		}
	}

	if err := os.RemoveAll(filepath.Join(dir, "args")); err != nil {
		t.Fatal(err)
	}
	res, err := NewLinux().ListBackupFiles(context.Background(), "/srv/repo", testCreds, "rustic", rusticTestID, "/srv/big")
	if err != nil || len(res.Files) != domain.MaxBackupFiles || !res.Truncated {
		t.Errorf("a large folder: %d files, truncated %v, %v", len(res.Files), res.Truncated, err)
	}
	if runs := readLines(t, filepath.Join(dir, "args")); !slices.Equal(runs, []string{"/srv/big"}) {
		t.Errorf("a large folder: Rustic listed %q", runs)
	}
}

// Each run opens the repository again, which takes seconds on a remote one.
func TestRusticRestoreListsTheParentOnce(t *testing.T) {
	for _, c := range []struct {
		path string
		want []string // without the restore's destination
	}{
		{"/srv/a[1]*.txt", []string{
			"ls --json --long -- " + rusticTestID + ":/srv",
			"restore --numeric-id -- " + rusticTestID + ":/srv/a[1]*.txt",
		}},
		{"/srv", []string{
			"ls --json --long -- " + rusticTestID + ":/",
			"restore --numeric-id -- " + rusticTestID + ":/srv",
		}},
	} {
		// A folder with its times, as in any backup of a folder above it.
		dir := fakeTools(t, map[string]string{"rustic": strings.Replace(fakeRustic, `"mode":2147484141}`, `"mode":2147484141,"mtime":"2026-12-01T02:00:00+01:00"}`, 1)})
		t.Setenv("TMPDIR", t.TempDir())
		if _, err := NewLinux().RestoreBackup(context.Background(), domain.BackupRestoreRequest{
			Repo: "/srv/repo", SnapshotID: rusticTestID, Path: c.path, TargetDir: t.TempDir(), Engine: "rustic",
		}, testCreds, nil); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range runs(t, dir) {
			if r[4] == "restore" {
				r = r[:len(r)-1]
			}
			got = append(got, strings.Join(r[4:], " "))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("rustic runs to restore %s:\n%s\nwant:\n%s", c.path, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
	}
}

func TestRusticRemembersOnlyWhatItFound(t *testing.T) {
	// The first run fails, the second finds an empty folder, the rest a file.
	dir := fakeTools(t, map[string]string{"rustic": `echo run >> "@DIR@/count"
case $(wc -l < "@DIR@/count") in
1) echo "error: no connection" >&2; exit 1 ;;
2) echo '[]' ;;
*) echo '[{"path":"a.txt","type":"file","size":12}]' ;;
esac`})
	t.Setenv("TMPDIR", t.TempDir())
	repo, err := rusticEngine{}.Open("/srv/repo", testCreds)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	r := repo.(*rusticRepo)
	for i, c := range []struct {
		snapshot, path string
		ok, fails      bool
		runs           int
	}{
		{rusticTestID, "/srv/a.txt", false, true, 1},
		{rusticTestID, "/srv/a.txt", false, false, 2},
		{rusticTestID, "/srv/a.txt", true, false, 3},
		{rusticTestID, "/srv/a.txt", true, false, 3},
		{rusticTestID, "/other/a.txt", true, false, 4},
		{rusticTestID[:8], "/srv/a.txt", true, false, 5},
		{latestSnapshot, "/srv/a.txt", true, false, 6},
		{latestSnapshot, "/srv/a.txt", true, false, 7},
	} {
		n, ok, err := r.node(context.Background(), c.snapshot, c.path)
		if ok != c.ok || (err != nil) != c.fails || ok && n.Size != 12 {
			t.Errorf("call %d: %+v, %v, %v", i+1, n, ok, err)
		}
		if got := len(readLines(t, filepath.Join(dir, "count"))); got != c.runs {
			t.Errorf("call %d: %d runs, want %d", i+1, got, c.runs)
		}
	}
}

func TestParseRusticSnapshots(t *testing.T) {
	out := []byte(`[
	 {"group_key":{"hostname":"b"},"snapshots":[
	  {"id":"bbbbbbbb11111111","time":"2026-12-02T00:00:00+00:00","hostname":"b","paths":["/b"],"tags":["diskyard-job:j"],"summary":{"total_bytes_processed":42}}]},
	 {"group_key":{"hostname":"a"},"snapshots":[
	  {"id":"aaaaaaaa22222222","time":"2026-12-01T00:00:00.123456789+00:00","hostname":"a","paths":["/a"],"tags":[]},
	  {"id":"cccccccc33333333","time":"2026-12-03T01:00:00+01:00","hostname":"a","paths":["/a"]}]}]`)
	snaps, err := parseRusticSnapshots(out)
	if err != nil {
		t.Fatal(err)
	}
	var ids, times []string
	for _, s := range snaps {
		ids, times = append(ids, s.ID), append(times, s.Time)
	}
	if !slices.Equal(ids, []string{"aaaaaaaa", "bbbbbbbb", "cccccccc"}) {
		t.Fatalf("not oldest first: %v", ids)
	}
	if !slices.Equal(times, []string{"2026-12-01T00:00:00.123456789Z", "2026-12-02T00:00:00Z", "2026-12-03T01:00:00+01:00"}) {
		t.Fatalf("times not written as restic writes them: %v", times)
	}
	if snaps[1].SizeBytes != 42 || !slices.Equal(snaps[1].Tags, []string{"diskyard-job:j"}) || snaps[0].Tags != nil {
		t.Fatalf("%+v", snaps)
	}
	if _, err := parseRusticSnapshots([]byte(`[{"snapshots":[{"id":"abc"}]}]`)); err == nil {
		t.Fatal("a short ID was accepted")
	}
}

func TestEngineNamed(t *testing.T) {
	if _, err := engineNamed("borg"); err == nil {
		t.Fatal("an unknown engine was accepted")
	}
	for name, want := range map[string]string{"": "restic", "restic": "restic", "rustic": "rustic"} {
		if e, err := engineNamed(name); err != nil || e.Program() != want {
			t.Fatalf("engine %q is %v, %v", name, e, err)
		}
	}
}

func TestRusticNotInstalled(t *testing.T) {
	fakeTools(t, nil)
	_, err := NewLinux().VerifyBackup(context.Background(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, "rustic", "", false, 0, nil)
	if !errors.Is(err, errNotInstalled) {
		t.Fatalf("got %v", err)
	}
}

func TestRusticAddress(t *testing.T) {
	s3 := map[string]string{"AWS_ACCESS_KEY_ID": "AKID", "AWS_SECRET_ACCESS_KEY": "SECRET"}
	ok := []struct {
		repo string
		env  map[string]string
		want string
		vars []string
	}{
		{"/srv/backups/repo", nil, "local:/srv/backups/repo", nil},
		{"local:/srv/a:b/repo", nil, "local:/srv/a:b/repo", nil},
		{"rclone:remote:backups/nas", nil, "rclone:remote:backups/nas", []string{"RCLONE_CONFIG=" + rcloneConfigPath}},
		{"s3:s3.amazonaws.com/bucket/nas/repo", s3, "opendal:s3", []string{"OPENDAL_ENDPOINT=https://s3.amazonaws.com", "OPENDAL_BUCKET=bucket", "OPENDAL_ROOT=/nas/repo", "OPENDAL_REGION=us-east-1",
			"OPENDAL_ACCESS_KEY_ID=AKID", "OPENDAL_SECRET_ACCESS_KEY=SECRET", "OPENDAL_DISABLE_CONFIG_LOAD=true", "OPENDAL_DISABLE_EC2_METADATA=true", "OPENDAL_CHECKSUM_ALGORITHM=md5"}},
		{"s3:http://127.0.0.1:9000/bkt", map[string]string{"AWS_DEFAULT_REGION": "eu-west-1"}, "opendal:s3", []string{"OPENDAL_ENDPOINT=http://127.0.0.1:9000", "OPENDAL_BUCKET=bkt", "OPENDAL_ROOT=/", "OPENDAL_REGION=eu-west-1",
			"OPENDAL_ACCESS_KEY_ID=", "OPENDAL_SECRET_ACCESS_KEY=", "OPENDAL_DISABLE_CONFIG_LOAD=true", "OPENDAL_DISABLE_EC2_METADATA=true", "OPENDAL_CHECKSUM_ALGORITHM=md5"}},
		{"b2:my-bucket:nas/repo", map[string]string{"B2_ACCOUNT_ID": "kid", "B2_ACCOUNT_KEY": "k"}, "opendal:b2", []string{"OPENDAL_BUCKET=my-bucket", "OPENDAL_ROOT=/nas/repo", "OPENDAL_APPLICATION_KEY_ID=kid", "OPENDAL_APPLICATION_KEY=k"}},
	}
	for _, c := range ok {
		a, err := rusticAddress(c.repo, c.env)
		if err != nil || a.repository != c.want || !slices.Equal(a.env, c.vars) {
			t.Errorf("%s: %+v, %v", c.repo, a, err)
		}
	}
	for _, repo := range []string{
		"relative/repo", "opendal:s3", "local:relative", "/srv/../etc", "/srv/repo/",
		"rclone::local:/etc", "rclone:local:/etc", "rclone:LOCAL:/etc",
		"s3:https://user:pw@host/bucket", "s3:host/bucket?x=1", "s3:host/bucket#f", "s3:host/", "s3:host/bucket/../x", "s3:host/bucket/a//b",
		"s3:ho st/bucket", "s3:-host/bucket", "s3:host/bu cket", "b2:bkt", "b2:my-bucket:../x", "b2:my_bucket:x",
	} {
		if a, err := rusticAddress(repo, nil); err == nil {
			t.Errorf("%s was accepted as %+v", repo, a)
		}
	}
}

// Values from outside go into variables Diskyard names, never into an
// argument, so none can become an option such as --password-command.
func TestRusticValuesNeverBecomeOptions(t *testing.T) {
	dir := fakeTools(t, map[string]string{"rustic": fakeRustic})
	t.Setenv("TMPDIR", t.TempDir())
	hostile := "--password-command=touch /tmp/owned"
	creds := domain.RepoCredentials{Password: hostile, Env: map[string]string{"AWS_ACCESS_KEY_ID": "--warm-up-command=x", "AWS_SECRET_ACCESS_KEY": "--stdin-command=y"}}
	r, err := rusticEngine{}.Open("s3:host/bucket", creds)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_ = r.Check(ctx, "", &bytes.Buffer{})
	_, _ = r.Snapshots(ctx)
	r.Close()
	for _, run := range runs(t, dir) {
		for _, a := range run {
			if strings.Contains(a, "command") || strings.Contains(a, "owned") {
				t.Fatalf("a value became an argument: %q", run)
			}
		}
	}
	env := readLines(t, filepath.Join(dir, "env"))
	for _, want := range []string{"RUSTIC_PASSWORD=" + hostile, "OPENDAL_ACCESS_KEY_ID=--warm-up-command=x", "OPENDAL_SECRET_ACCESS_KEY=--stdin-command=y", "RUSTIC_REPOSITORY=opendal:s3"} {
		if !slices.Contains(env, want) {
			t.Fatalf("missing %s in %q", want, env)
		}
	}
	for _, line := range env {
		if strings.HasPrefix(line, "AWS_") {
			t.Fatalf("restic's variable reached rustic: %s", line)
		}
	}

	r, err = rusticEngine{}.Open("/srv/repo", domain.RepoCredentials{Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, snap := range []string{"-x", "--password-command=x", "latest~1", "abc", rusticTestID + ":/etc"} {
		if err := r.List(ctx, snap, "/srv", func(snapshotEntry) bool { return true }); err == nil {
			t.Errorf("snapshot %q was accepted", snap)
		}
		if err := r.Restore(ctx, snap, "/srv", heldForTest(t, t.TempDir()), false, &bytes.Buffer{}); err == nil {
			t.Errorf("snapshot %q was restored", snap)
		}
	}
	if err := r.Check(ctx, "--read-data-subset=1/1 --password-command=x", &bytes.Buffer{}); err == nil {
		t.Error("a subset that is not one was accepted")
	}
	if err := r.List(ctx, rusticTestID, "srv/../etc", func(snapshotEntry) bool { return true }); err == nil {
		t.Error("a relative path was listed")
	}
	if _, err := (rusticEngine{}).Open("/srv/repo", domain.RepoCredentials{Env: map[string]string{"RUSTIC_PASSWORD_COMMAND": "x"}}); err == nil {
		t.Error("a credential no backend takes was accepted")
	}
}

// What each program lists of a folder Rustic was asked to back up.
func TestAFolderRusticStoresWithoutItsOwnerIsKnown(t *testing.T) {
	for _, c := range []struct {
		node rusticNode
		want bool
	}{
		{rusticNode{Type: "dir", Mode: 0o755}, true},
		{rusticNode{Type: "dir", Mode: 0o755, Mtime: "0001-01-01T00:00:00Z"}, true},
		{rusticNode{Type: "dir", Mode: 0o755, Mtime: "2026-12-17T16:07:36.966120664+00:00"}, false},
		{rusticNode{Type: "file", Mode: 0o644}, false},
	} {
		if got := c.node.entry("/").unrecorded(); got != c.want {
			t.Errorf("%+v: %v", c.node, got)
		}
	}
}

func TestRusticRestoreGivesAFolderItsOwnerModeAndTimes(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	n := rusticNode{Type: "dir", Mode: uint32(os.ModeDir | os.ModeSetgid | 0o751), UID: &uid, GID: &gid, Mtime: "2020-01-02T03:04:05+00:00"}
	d := t.TempDir()
	if err := applyRusticMeta(d, "/srv/a", n, io.Discard); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(d)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&(os.ModePerm|os.ModeSetgid) != os.ModeSetgid|0o751 || !fi.ModTime().Equal(time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("folder is %v, %v", fi.Mode(), fi.ModTime())
	}
}

// Rustic starts "rclone serve restic" and can end without ending it.
func TestRusticLeavesNoProgramBehind(t *testing.T) {
	for _, exit := range []string{"0", "1"} {
		dir := fakeTools(t, map[string]string{"rustic": "sleep 60 >/dev/null 2>&1 &\necho $! > @DIR@/left\necho '[]'\nexit " + exit + "\n"})
		_, err := NewLinux().ListBackupSnapshots(t.Context(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, "rustic")
		if (err != nil) != (exit == "1") {
			t.Fatalf("exit %s: %v", exit, err)
		}
		pid := readLines(t, filepath.Join(dir, "left"))[0]
		gone := func() bool {
			stat, err := os.ReadFile("/proc/" + pid + "/stat")
			return err != nil || strings.Contains(string(stat), ") Z ")
		}
		for i := 0; !gone(); i++ {
			if i == 100 {
				t.Fatalf("exit %s: process %s still runs", exit, pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestRusticFailureKeepsTheMessage(t *testing.T) {
	stderr := "[INFO] using config /x\nerror: `rustic_core` experienced an error related to `credentials handling`.\n\nMessage:\nThe password that has been entered, seems to be incorrect.\n\nSome additional details ...\n\nBacktrace:\ndisabled backtrace\n"
	err := rusticFailure("rustic snapshots", errors.New("exit status 1"), stderr)
	if err.Error() != "rustic snapshots failed: exit status 1: The password that has been entered, seems to be incorrect." {
		t.Fatalf("%v", err)
	}
	err = rusticFailure("rustic check", errors.New("exit status 1"), "[ERROR] pack 1b54 is damaged\nerror: x experienced an error related to y.\n\nMessage:\ncheck found errors!\n")
	if err.Error() != "rustic check failed: exit status 1: pack 1b54 is damaged; check found errors!" {
		t.Fatalf("%v", err)
	}
}

func TestB2BucketLookup(t *testing.T) {
	var gotAuth, gotToken string
	var gotBody map[string]string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/b2api/v2/b2_authorize_account":
			user, pass, _ := r.BasicAuth()
			gotAuth = user + ":" + pass
			_ = json.NewEncoder(w).Encode(map[string]any{"accountId": "acc", "apiUrl": "http://" + r.Host, "authorizationToken": "tok"})
		case "/b2api/v2/b2_list_buckets":
			gotToken = r.Header.Get("Authorization")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"buckets": []map[string]string{{"bucketId": "4a48fe8875c6214145260818", "bucketName": "my-bucket"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	saved, savedLocal := b2AuthorizeURL, b2LocalAPI
	b2AuthorizeURL, b2LocalAPI = api.URL+"/b2api/v2/b2_authorize_account", true
	t.Cleanup(func() { b2AuthorizeURL, b2LocalAPI = saved, savedLocal })

	b := &b2Bucket{name: "my-bucket", keyID: "kid", key: "key"}
	id, err := b.lookup(context.Background())
	if err != nil || id != "4a48fe8875c6214145260818" {
		t.Fatalf("lookup: %q, %v", id, err)
	}
	if gotAuth != "kid:key" || gotToken != "tok" || gotBody["accountId"] != "acc" || gotBody["bucketName"] != "my-bucket" {
		t.Fatalf("auth %q token %q body %v", gotAuth, gotToken, gotBody)
	}
	if _, err := (&b2Bucket{name: "other-bucket", keyID: "kid", key: "key"}).lookup(context.Background()); err == nil {
		t.Fatal("a bucket B2 does not list was found")
	}
	// B2's API address must be Backblaze's own.
	b2LocalAPI = false
	if _, err := b.lookup(context.Background()); err == nil || !strings.Contains(err.Error(), "API address") {
		t.Fatalf("an API address that is not B2's was used: %v", err)
	}
}

// Output that is not a listing stops Rustic, which would otherwise wait
// for a reader.
func TestRusticListingItCannotRead(t *testing.T) {
	fakeTools(t, map[string]string{"rustic": strings.Replace(fakeRustic, `*) echo '[{"path":"srv","type":"dir"},`, `*) echo '[{"path":srv'; exec sleep 30; echo '[{"path":"srv","type":"dir"},`, 1)})
	t.Setenv("TMPDIR", t.TempDir())
	r, err := rusticEngine{}.Open("/srv/repo", domain.RepoCredentials{Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	start := time.Now()
	err = r.Walk(context.Background(), latestSnapshot, func(snapshotEntry) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "reading its listing") || time.Since(start) > 10*time.Second {
		t.Fatalf("unreadable output: %v after %v", err, time.Since(start))
	}
}

func TestRusticFailureNamesAnOldRustic(t *testing.T) {
	for _, stderr := range []string{
		"error: the argument '--json' cannot be used with '--long'\n\nUsage: rustic ls --json\n",
		"error: unexpected argument '--keep-marked-data' found\n",
	} {
		if err := rusticFailure("rustic ls", errors.New("exit status 2"), stderr); !strings.Contains(err.Error(), "needs Rustic 0.12.0 or later") {
			t.Errorf("%q: %v", stderr, err)
		}
	}
	if err := rusticFailure("rustic ls", errors.New("exit status 1"), "[ERROR] no such snapshot\n"); strings.Contains(err.Error(), "0.12") {
		t.Errorf("another error blames the version: %v", err)
	}
}
