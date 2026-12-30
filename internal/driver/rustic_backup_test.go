package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

const (
	rusticOldID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testLockName = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
)

// fakeRusticWriter answers Rustic's writing commands and records each run
// in "runs", with restic's, in order. A file named <command>.sh in its
// folder runs first, so that a test can make it fail.
const fakeRusticWriter = `printf 'rustic' >> "@DIR@/runs"
env > "@DIR@/env"
shift 4
for a in "$@"; do printf ' [%s]' "$a" >> "@DIR@/runs"; done
echo >> "@DIR@/runs"
[ -f "@DIR@/$1.sh" ] && . "@DIR@/$1.sh"
case "$1" in
backup)
  echo "[INFO] starting, key $RUSTIC_PASSWORD" >&2
  echo '{"id":"` + rusticTestID + `","summary":{"files_new":3,"data_added_packed":7,"error_count":'${errors:-0}'}}'
  exit ${code:-0} ;;
snapshots)
  echo '[{"snapshots":[
   {"id":"` + rusticOldID + `","time":"2026-12-01T03:00:00+01:00","hostname":"nas","tags":["diskyard-job:j1"]},
   {"id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","time":"2026-12-01T04:00:00+01:00","hostname":"nas","tags":["diskyard-job:j2"]},
   {"id":"` + rusticTestID + `","time":"2026-12-02T03:00:00+01:00","hostname":"nas","tags":["diskyard-job:j1"]}]}]' ;;
forget|prune|check) exit ${code:-0} ;;
list) echo "Data PackId(0100000000000000000000000000000000000000000000000000000000000000) 1048576 " ;;
*) echo "error: unexpected $1" >&2; exit 2 ;;
esac
`

const fakeResticChecker = `echo "restic $*" >> "@DIR@/runs"
[ -f "@DIR@/restic-$1.sh" ] && . "@DIR@/restic-$1.sh"
exit 0
`

func writerTest(t *testing.T, withRestic bool) (dir string, req domain.BackupRequest) {
	t.Helper()
	tools := map[string]string{"rustic": fakeRusticWriter}
	if withRestic {
		tools["restic"] = fakeResticChecker
	}
	dir = fakeTools(t, tools)
	t.Setenv("TMPDIR", t.TempDir())
	src, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, domain.BackupRequest{
		JobID: "j1", Engine: "rustic", Repo: repo, Creds: domain.RepoCredentials{Password: "s3cr3t-pw"},
		Paths: []string{src}, KeepDaily: 1,
	}
}

func writeHook(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".sh"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRusticBackupRun(t *testing.T) {
	dir, req := writerTest(t, true)
	req.Exclude = []string{"*.tmp", "{x}/y"}
	var log bytes.Buffer
	res, err := NewLinux().RunBackup(context.Background(), req, &log)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	src := req.Paths[0]
	prune := "rustic [prune]"
	for _, a := range rusticPruneArgs {
		prune += " [" + a + "]"
	}
	want := []string{
		"rustic [backup] [--no-scan] [--json] [--tag] [diskyard-job:j1] [--glob=!**/*.tmp] [--glob=!**/\\{x\\}/y] [--] [" + src + "]",
		"restic check",
		"rustic [snapshots] [--json]",
		// Only this job's older snapshot, by its full ID.
		"rustic [forget] [--filter-tags] [diskyard-job:j1] [--] [" + rusticOldID + "]",
		prune,
	}
	if got := readLines(t, filepath.Join(dir, "runs")); !slices.Equal(got, want) {
		t.Fatalf("runs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !res.Pruned || !res.PruneChecked || res.Engine != "rustic" || !strings.Contains(res.Summary, "with Rustic") {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(log.String()+res.Summary, "s3cr3t-pw") || !strings.Contains(log.String(), "snapshot 01234567 saved") {
		t.Fatalf("log:\n%s", log.String())
	}
	env := strings.Join(readLines(t, filepath.Join(dir, "env")), "\n")
	if !strings.Contains(env, "RUSTIC_PASSWORD=s3cr3t-pw") || !strings.Contains(env, "RUSTIC_REPOSITORY=local:"+req.Repo) || strings.Contains(env, "TMPDIR") {
		t.Fatalf("environment:\n%s", env)
	}

	// Once restic has passed the repository, it is not asked again.
	_ = os.Remove(filepath.Join(dir, "runs"))
	req.PruneChecked = true
	if res, err = NewLinux().RunBackup(context.Background(), req, nil); err != nil || !res.Pruned || !res.PruneChecked {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := strings.Join(readLines(t, filepath.Join(dir, "runs")), "\n"); strings.Contains(got, "restic check") {
		t.Fatalf("checked again:\n%s", got)
	}
}

func TestRusticChecksBeforeTheFirstPrune(t *testing.T) {
	ran := func(t *testing.T, dir, cmd string) bool {
		return strings.Contains(strings.Join(readLines(t, filepath.Join(dir, "runs")), "\n"), "rustic ["+cmd+"]")
	}
	t.Run("restic missing", func(t *testing.T) {
		dir, req := writerTest(t, false)
		var log bytes.Buffer
		res, err := NewLinux().RunBackup(context.Background(), req, &log)
		if err != nil || !res.Pruned || !res.PruneChecked || !strings.Contains(log.String(), "with Rustic, since restic is not installed, before this job's first prune") {
			t.Fatalf("%+v, %v\n%s", res, err, log.String())
		}
		all := strings.Join(readLines(t, filepath.Join(dir, "runs")), "\n")
		check, prune := strings.Index(all, "rustic [check]"), strings.Index(all, "rustic [prune]")
		if check < 0 || prune < check || !strings.Contains(all, "[--read-data") {
			t.Fatalf("no check with a read of the data before the prune:\n%s", all)
		}
	})
	// Rustic's own check failing, or ending without a result, removes
	// nothing either.
	for name, hook := range map[string]string{
		"fails":       "echo '[ERROR] pack is missing' >&2; exit 1",
		"is stopped":  "echo '[INFO] Ctrl-C received, shutting down...' >&2; exit 0",
		"finds error": "echo '[ERROR] pack 01: size mismatch' >&2; exit 0",
	} {
		t.Run("restic missing, check "+name, func(t *testing.T) {
			dir, req := writerTest(t, false)
			writeHook(t, dir, "check", hook)
			res, err := NewLinux().RunBackup(context.Background(), req, nil)
			if !errors.Is(err, errBackupKept) || !errors.As(err, new(nothingForgotten)) || res.PruneChecked || ran(t, dir, "forget") || ran(t, dir, "prune") {
				t.Fatalf("%+v, %v", res, err)
			}
		})
	}
	t.Run("restic missing, packs cannot be listed", func(t *testing.T) {
		dir, req := writerTest(t, false)
		writeHook(t, dir, "list", "exit 1")
		if _, err := NewLinux().RunBackup(context.Background(), req, nil); !errors.As(err, new(nothingForgotten)) || ran(t, dir, "forget") || ran(t, dir, "prune") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("check fails", func(t *testing.T) {
		dir, req := writerTest(t, true)
		writeHook(t, dir, "restic-check", "echo 'Fatal: repository contains errors' >&2; exit 1")
		_, err := NewLinux().RunBackup(context.Background(), req, nil)
		if !errors.Is(err, errBackupKept) || !errors.As(err, new(nothingForgotten)) || !strings.Contains(err.Error(), "repository contains errors") {
			t.Fatalf("%v", err)
		}
		if ran(t, dir, "forget") || ran(t, dir, "prune") {
			t.Fatal("removed something from a damaged repository")
		}
	})
	t.Run("prune not due", func(t *testing.T) {
		dir, req := writerTest(t, true)
		req.SkipPrune = true
		res, err := NewLinux().RunBackup(context.Background(), req, nil)
		if err != nil || res.Pruned || res.PruneChecked || ran(t, dir, "prune") || !ran(t, dir, "forget") {
			t.Fatalf("%+v, %v", res, err)
		}
	})
}

func TestRusticRetentionRejectsAmbiguousInventory(t *testing.T) {
	// A repeated snapshot can otherwise be both kept and forgotten.
	snapshot := `{"id":"` + rusticTestID + `","time":"2026-12-02T03:00:00Z","tags":["diskyard-job:j1"]}`
	group := `{"snapshots":[` + snapshot + `]}`
	for name, listing := range map[string]string{
		"duplicate":          "[" + group + "," + group + "]",
		"missing group data": "[" + group + ",{}]",
		"null list":          "null",
		"null snapshot":      `[{"snapshots":[null]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			dir, req := writerTest(t, true)
			writeHook(t, dir, "snapshots", "echo '"+listing+"'; exit 0")
			_, err := NewLinux().RunBackup(context.Background(), req, nil)
			runs := strings.Join(readLines(t, filepath.Join(dir, "runs")), "\n")
			if !errors.Is(err, errBackupKept) || !errors.As(err, new(nothingForgotten)) || strings.Contains(runs, "[forget]") || strings.Contains(runs, "[prune]") {
				t.Fatalf("retention with unreliable inventory: %v\n%s", err, runs)
			}
		})
	}
}

func TestRusticBackupMustProveItself(t *testing.T) {
	for name, c := range map[string]struct{ hook, want string }{
		"stopped, status 0":   {"echo '[INFO] Ctrl-C received, shutting down...' >&2; exit 0", "stopped before it finished"},
		"no snapshot":         {"exit 0", "without saving a snapshot"},
		"unreadable files":    {"errors=2; code=3", "the backup is incomplete: snapshot 01234567 was saved"},
		"errors, status 0":    {"errors=2", "2 item(s) could not be read"},
		"unreadable metadata": {"echo '[WARN] ignoring error obtaining xargs: Error getting xattrs for `\"/srv/a\"`: `Os { code: 13, kind: PermissionDenied, message: \"Permission denied\" }`' >&2", "1 item(s) could not be read"},
		"no repository":       {"echo '[ERROR] No repository config file found' >&2; exit 1", "No repository config file found"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, req := writerTest(t, true)
			writeHook(t, dir, "backup", c.hook)
			_, err := NewLinux().RunBackup(context.Background(), req, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if n := len(readLines(t, filepath.Join(dir, "runs"))); n != 1 {
				t.Fatalf("%d runs after a failed backup", n)
			}
		})
	}
	t.Run("no extended attributes on the file system", func(t *testing.T) {
		dir, req := writerTest(t, true)
		writeHook(t, dir, "backup", "echo '[WARN] ignoring error obtaining xargs: Error getting xattrs for `\"/etc/pve/a.conf\"`: `Os { code: 95, kind: Unsupported, message: \"Not supported\" }`' >&2")
		var log bytes.Buffer
		if _, err := NewLinux().RunBackup(context.Background(), req, &log); err != nil || strings.Contains(log.String(), "xargs") {
			t.Fatalf("%v\n%s", err, log.String())
		}
	})
}

func TestRusticPrunesAgainAfterResticRemovedItsPacks(t *testing.T) {
	dir, req := writerTest(t, true)
	writeHook(t, dir, "prune", `[ -f "`+dir+`/once" ] || { touch "`+dir+`/once"; echo "Failed to remove the file x. Was the file already removed or is it in use?" >&2; exit 1; }`)
	if res, err := NewLinux().RunBackup(context.Background(), req, nil); err != nil || !res.Pruned {
		t.Fatalf("%+v, %v", res, err)
	}
	writeHook(t, dir, "prune", "echo '[ERROR] out of space' >&2; exit 1")
	_, err := NewLinux().RunBackup(context.Background(), req, nil)
	if !errors.Is(err, errBackupKept) || errors.As(err, new(nothingForgotten)) || !strings.Contains(err.Error(), "out of space") {
		t.Fatalf("%v", err)
	}
}

// restic's forget fails the same way: the backup it made is kept.
func TestResticForgetFailureKeepsTheBackup(t *testing.T) {
	dir := fakeTools(t, map[string]string{"restic": fakeResticChecker})
	writeHook(t, dir, "restic-forget", "echo 'Fatal: unable to create lock' >&2; exit 1")
	src := t.TempDir()
	req := domain.BackupRequest{JobID: "j1", Repo: t.TempDir(), Creds: domain.RepoCredentials{Password: "pw"}, Paths: []string{src}, KeepDaily: 1, PruneChecked: true}
	_, err := NewLinux().RunBackup(context.Background(), req, nil)
	if !errors.Is(err, errBackupKept) || errors.As(err, new(nothingForgotten)) {
		t.Fatalf("%v", err)
	}
	// Retention none: no forget, and restic never says the repository
	// was checked.
	req.KeepDaily = 0
	res, err := NewLinux().RunBackup(context.Background(), req, nil)
	if err != nil || res.Pruned || res.PruneChecked || res.Engine != "restic" {
		t.Fatalf("%+v, %v", res, err)
	}
	req.KeepDaily = 1
	writeHook(t, dir, "restic-forget", "")
	if res, err = NewLinux().RunBackup(context.Background(), req, nil); err != nil || !res.Pruned || res.PruneChecked {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestRusticMissingNeverFallsBack(t *testing.T) {
	dir, req := writerTest(t, true)
	if err := os.Remove(filepath.Join(dir, "rustic")); err != nil {
		t.Fatal(err)
	}
	_, err := NewLinux().RunBackup(context.Background(), req, nil)
	if !errors.Is(err, errNotInstalled) || !strings.Contains(err.Error(), "rustic") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runs")); err == nil {
		t.Fatal("something ran")
	}
	if got, _ := NewLinux().BackupEngines(context.Background()); !slices.Equal(got, []string{"restic"}) {
		t.Fatalf("installed: %v", got)
	}
}

func TestRusticSources(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b, l := filepath.Join(root, "a"), filepath.Join(root, "a", "b"), filepath.Join(root, "link")
	if err := os.MkdirAll(b, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, l); err != nil {
		t.Fatal(err)
	}
	if got, err := rusticSources([]string{b, a, a}, io.Discard); err != nil || !slices.Equal(got, []string{a}) {
		t.Fatalf("%v, %v", got, err)
	}
	if _, err := rusticSources([]string{filepath.Join(l, "b")}, io.Discard); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("a path through a link: %v", err)
	}
	if _, err := rusticSources([]string{filepath.Join(root, "gone")}, io.Discard); err == nil {
		t.Fatal("a missing folder was accepted")
	}
}

func TestRusticWaitsForResticsLock(t *testing.T) {
	poll, wait, stale := resticLockPoll, resticLockWait, resticLockStale
	t.Cleanup(func() { resticLockPoll, resticLockWait, resticLockStale = poll, wait, stale })
	resticLockPoll = 5 * time.Millisecond

	lock := func(t *testing.T, req domain.BackupRequest, age time.Duration) string {
		t.Helper()
		p := filepath.Join(req.Repo, "locks", testLockName)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Run("goes away", func(t *testing.T) {
		_, req := writerTest(t, true)
		p := lock(t, req, time.Minute)
		time.AfterFunc(50*time.Millisecond, func() { _ = os.Remove(p) })
		var log bytes.Buffer
		if _, err := NewLinux().RunBackup(context.Background(), req, &log); err != nil || !strings.Contains(log.String(), "Waiting for a restic process that is using the repository (lock 00112233)") {
			t.Fatalf("%v\n%s", err, log.String())
		}
	})
	t.Run("stays", func(t *testing.T) {
		resticLockWait = 30 * time.Millisecond
		defer func() { resticLockWait = wait }()
		dir, req := writerTest(t, true)
		lock(t, req, time.Minute)
		_, err := NewLinux().RunBackup(context.Background(), req, nil)
		if err == nil || !strings.Contains(err.Error(), "lock 00112233") {
			t.Fatalf("%v", err)
		}
		if got := readLines(t, filepath.Join(dir, "runs")); !slices.Equal(got, []string{"restic unlock"}) {
			t.Fatalf("runs: %q", got)
		}
	})
	t.Run("stale", func(t *testing.T) {
		_, req := writerTest(t, false)
		lock(t, req, time.Hour)
		if _, err := NewLinux().RunBackup(context.Background(), req, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a clock that is off", func(t *testing.T) {
		resticLockStale = 40 * time.Millisecond
		defer func() { resticLockStale = stale }()
		_, req := writerTest(t, false)
		lock(t, req, -24*time.Hour)
		if _, err := NewLinux().RunBackup(context.Background(), req, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("removed by restic unlock", func(t *testing.T) {
		dir, req := writerTest(t, true)
		p := lock(t, req, time.Minute)
		writeHook(t, dir, "restic-unlock", "rm '"+p+"'")
		var log bytes.Buffer
		if _, err := NewLinux().RunBackup(context.Background(), req, &log); err != nil || strings.Contains(log.String(), "Waiting") {
			t.Fatalf("%v\n%s", err, log.String())
		}
	})
	t.Run("cannot be listed", func(t *testing.T) {
		dir, req := writerTest(t, true)
		p := filepath.Join(req.Repo, "locks")
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLinux().RunBackup(context.Background(), req, nil); err == nil {
			t.Fatal("wrote without knowing")
		}
		if _, err := os.Stat(filepath.Join(dir, "runs")); err == nil {
			t.Fatal("something ran")
		}
	})
}

func TestS3LocksAreListedWithASignedRequest(t *testing.T) {
	// The example "GET Bucket (List Objects)" in AWS's description of
	// Signature Version 4 for Amazon S3.
	b := s3Bucket{region: "us-east-1", keyID: "AKIAIOSFODNN7EXAMPLE", key: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J", nil)
	b.sign(req, "max-keys=2&prefix=J", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature=34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7") {
		t.Fatal(got)
	}

	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+"?"+r.URL.RawQuery)
		if r.URL.Query().Get("continuation-token") == "" {
			_, _ = fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>t+1</NextContinuationToken></ListBucketResult>`)
			return
		}
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated><Contents><Key>nas/r/locks/%s</Key><LastModified>2026-12-17T01:02:03.000Z</LastModified></Contents></ListBucketResult>`, testLockName)
	}))
	defer srv.Close()
	addr, err := rusticAddress("s3:"+srv.URL+"/bucket/nas/r", map[string]string{"AWS_ACCESS_KEY_ID": "a", "AWS_SECRET_ACCESS_KEY": "b"})
	if err != nil {
		t.Fatal(err)
	}
	locks, err := addr.locks(context.Background())
	if err != nil || len(locks) != 1 || locks[0].name != testLockName || locks[0].at.Year() != 2026 {
		t.Fatalf("%v, %v", locks, err)
	}
	if want := []string{"/bucket?list-type=2&prefix=nas%2Fr%2Flocks%2F", "/bucket?continuation-token=t%2B1&list-type=2&prefix=nas%2Fr%2Flocks%2F"}; !slices.Equal(asked, want) {
		t.Fatalf("asked %q", asked)
	}
}

func TestRusticRejectsIncompleteS3LockListings(t *testing.T) {
	for name, body := range map[string]string{
		"error with HTTP 200": "<Error><Code>InternalError</Code></Error>",
		"missing token":       "<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>",
		"missing key":         "<ListBucketResult><IsTruncated>false</IsTruncated><Contents/></ListBucketResult>",
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			b := s3Bucket{endpoint: server.URL, bucket: "bucket"}
			if _, err := b.locks("nas")(context.Background()); err == nil {
				t.Fatal("an incomplete listing was treated as an unlocked repository")
			}
		})
	}
}

func TestB2AndRcloneLocks(t *testing.T) {
	saved, local := b2AuthorizeURL, b2LocalAPI
	t.Cleanup(func() { b2AuthorizeURL, b2LocalAPI = saved, local })
	var srv *httptest.Server
	var asked map[string]any
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "b2_authorize_account"):
			_, _ = fmt.Fprintf(w, `{"accountId":"acc","apiUrl":%q,"authorizationToken":"tok","allowed":{"bucketId":"b1","bucketName":"nas-backups"}}`, srv.URL)
		case strings.HasSuffix(r.URL.Path, "b2_list_file_names") && r.Header.Get("Authorization") == "tok":
			_ = json.NewDecoder(r.Body).Decode(&asked)
			if asked["prefix"] == "missing/locks/" {
				_, _ = io.WriteString(w, "{}")
				return
			}
			_, _ = fmt.Fprintf(w, `{"files":[{"fileName":"r/locks/%s","uploadTimestamp":1797465600000}],"nextFileName":null}`, testLockName)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	b2AuthorizeURL, b2LocalAPI = srv.URL+"/b2api/v2/b2_authorize_account", true
	addr, err := rusticAddress("b2:nas-backups:r", map[string]string{"B2_ACCOUNT_ID": "i", "B2_ACCOUNT_KEY": "k"})
	if err != nil {
		t.Fatal(err)
	}
	if locks, err := addr.locks(context.Background()); err != nil || len(locks) != 1 || locks[0].name != testLockName || locks[0].at.IsZero() || asked["prefix"] != "r/locks/" {
		t.Fatalf("%v, %v, asked %v", locks, err, asked)
	}
	missing, err := rusticAddress("b2:nas-backups:missing", map[string]string{"B2_ACCOUNT_ID": "i", "B2_ACCOUNT_KEY": "k"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missing.locks(context.Background()); err == nil {
		t.Error("a B2 response missing the file list passed for no locks")
	}

	dir := fakeTools(t, map[string]string{"rclone": `echo "$*" > "@DIR@/args"
echo '[{"Name":"` + testLockName + `","ModTime":"2000-01-01T00:00:00.000000000Z"}]'`})
	locks, err := rcloneLocks("offsite:nas/r", rcloneConfigPath, nil, domain.RedactURLUserinfo)(context.Background())
	if err != nil || len(locks) != 1 || !locks[0].at.IsZero() {
		t.Fatalf("%v, %v", locks, err)
	}
	if got := readLines(t, filepath.Join(dir, "args"))[0]; !strings.HasSuffix(got, "-- offsite:nas/r/locks") {
		t.Fatal(got)
	}
	fakeTools(t, map[string]string{"rclone": "exit 3"})
	if locks, err := rcloneLocks("offsite:", rcloneConfigPath, nil, domain.RedactURLUserinfo)(context.Background()); err != nil || locks != nil {
		t.Fatalf("a missing folder: %v, %v", locks, err)
	}
	fakeTools(t, map[string]string{"rclone": "exit 1"})
	if _, err := rcloneLocks("offsite:", rcloneConfigPath, nil, domain.RedactURLUserinfo)(context.Background()); err == nil {
		t.Fatal("a failed listing passed for no locks")
	}
	for _, body := range []string{"null", "[{}]"} {
		fakeTools(t, map[string]string{"rclone": "echo '" + body + "'"})
		if _, err := rcloneLocks("offsite:", rcloneConfigPath, nil, domain.RedactURLUserinfo)(context.Background()); err == nil {
			t.Errorf("rclone response %s passed for no locks", body)
		}
	}
}

func TestRepositoryKey(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(real, "l")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, same := range [][]string{
		{real, "local:" + real, real + "/", link, " " + real},
		{"s3:https://S3.example.com/b/r", "s3:s3.example.com/b/r/", "s3:https://s3.example.com:443/b//r"},
		{"b2:bucket:r", "b2:bucket:/r/"},
		{"b2:bucket", "b2:bucket:", "b2:bucket:/"},
		{"rclone:x:a/b", "rclone:x:a/b/"},
		{"sftp:u@h:/r", "sftp:u@h:/r/"},
	} {
		for _, r := range same {
			if got := RepositoryKey(r); got != RepositoryKey(same[0]) {
				t.Errorf("%q: %q, want %q", r, got, RepositoryKey(same[0]))
			}
		}
	}
	seen := map[string]string{}
	for _, r := range []string{"/srv/a", "/srv/b", "s3:h/b", "s3:h/b/r", "b2:b:r", "b2:b", "rclone:x:a", "rclone:x:/a", "rclone:y:a", "rclone:x:", "sftp:h:/a"} {
		k := RepositoryKey(r)
		if seen[k] != "" {
			t.Errorf("%q and %q share %q", r, seen[k], k)
		}
		seen[k] = r
	}
}

// resticPolicy is restic's ApplyPolicy for daily, weekly and monthly, kept
// as close to its source as the types allow.
func resticPolicy(times []time.Time, keep retention) (kept []bool) {
	buckets := []struct {
		count, last int
		f           func(time.Time) int
	}{
		{keep.Daily, -1, func(d time.Time) int { return d.Year()*10000 + int(d.Month())*100 + d.Day() }},
		{keep.Weekly, -1, func(d time.Time) int { y, w := d.ISOWeek(); return y*100 + w }},
		{keep.Monthly, -1, func(d time.Time) int { return d.Year()*100 + int(d.Month()) }},
	}
	for nr, cur := range times {
		k := false
		for i, b := range buckets {
			if b.count > 0 {
				val := b.f(cur)
				if val != b.last || nr == len(times)-1 {
					k = true
					buckets[i].last = val
					buckets[i].count--
				}
			}
		}
		kept = append(kept, k)
	}
	return kept
}

func TestSnapshotsToForget(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for range 300 {
		at := time.Date(2026, 1, 20, 3, 0, 0, 0, time.FixedZone("", 3600))
		var times []time.Time
		var all []rusticSnapshot
		for i := range 60 {
			times = append(times, at)
			all = append(all, rusticSnapshot{ID: fmt.Sprintf("%064x", i), Time: at.Format(time.RFC3339Nano), Hostname: "nas", Tags: []string{"diskyard-job:j"}})
			at = at.Add(-time.Duration(1+rnd.Intn(60)) * time.Hour)
		}
		keep := retention{Daily: rnd.Intn(8), Weekly: rnd.Intn(6), Monthly: 1 + rnd.Intn(6)}
		var want []string
		for i, k := range resticPolicy(times, keep) {
			if !k {
				want = append(want, all[i].ID)
			}
		}
		rnd.Shuffle(len(all), func(i, k int) { all[i], all[k] = all[k], all[i] })
		kept, got, err := snapshotsToForget(all, "diskyard-job:j", keep)
		if err != nil || !slices.Equal(got, want) || kept != len(all)-len(want) {
			t.Fatalf("%+v: removes %v, want %v (%v)", keep, got, want, err)
		}
	}

	// Another tag, another host and another set of tags are not this group.
	mk := func(id byte, host string, tags ...string) rusticSnapshot {
		return rusticSnapshot{ID: strings.Repeat(string(id), 64), Time: fmt.Sprintf("2026-12-0%cT00:00:00Z", id), Hostname: host, Tags: tags}
	}
	kept, remove, err := snapshotsToForget([]rusticSnapshot{
		mk('1', "nas", "j"), mk('2', "nas", "j"), mk('3', "old", "j"), mk('4', "nas", "j", "keep"), mk('5', "nas", "other"), mk('6', "nas"),
	}, "j", retention{Daily: 1})
	if err != nil || kept != 3 || !slices.Equal(remove, []string{strings.Repeat("1", 64)}) {
		t.Fatalf("kept %d, remove %v, %v", kept, remove, err)
	}
	if _, _, err := snapshotsToForget([]rusticSnapshot{{ID: "12", Time: "x", Tags: []string{"j"}}}, "j", retention{Daily: 1}); err == nil {
		t.Fatal("an unreadable snapshot was passed over")
	}
}

func TestRusticCanWrite(t *testing.T) {
	for _, ok := range []string{"/srv/repo", "rclone:b2:nas", "s3:https://s3.example.com/b/r", "b2:nas-backups:r", "sftp:u@h:/r", "rest:https://h/", "azure:backups:/", "gs:nas-backups:/r", "swift:c:/"} {
		if err := (rusticEngine{}).CanWrite(ok, []string{"/srv/a"}, []string{"*.tmp"}); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "repo", "sftp:u@h:", "rest:h", "azure:c:/", "gs:b:/", "swift:c", "-x"} {
		if err := (rusticEngine{}).CanWrite(bad, nil, nil); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if err := (rusticEngine{}).CanWrite("/srv/repo", []string{"/srv/a"}, []string{"a"}); err == nil {
		t.Error("a pattern that leaves out the source was accepted")
	}

	// A folder reached through a symbolic link, as rusticSources refuses
	// it; one that does not exist yet is no reason.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(root, "link"), filepath.Join(root, "link", "sub")} {
		err := (rusticEngine{}).CanWrite("/srv/repo", []string{filepath.Join(root, "real"), p}, nil)
		_, want := rusticSources([]string{p}, io.Discard)
		if err == nil || want == nil || err.Error() != want.Error() {
			t.Errorf("%s: %v, want %v", p, err, want)
		}
	}
	for _, p := range []string{filepath.Join(root, "real", "sub"), filepath.Join(root, "not-yet"), filepath.Join(root, "link", "not-yet")} {
		if err := (rusticEngine{}).CanWrite("/srv/repo", []string{p}, nil); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
