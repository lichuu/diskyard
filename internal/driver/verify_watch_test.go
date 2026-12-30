package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// fakeTools points the tool allowlist at dir and writes executable shell
// scripts there. "@DIR@" in a script is replaced with dir, which is where
// scripts record their arguments and environment (they get no inherited env).
func fakeTools(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	saved := toolDirs
	toolDirs = []string{dir}
	t.Cleanup(func() { toolDirs = saved })
	for name, body := range scripts {
		body = strings.ReplaceAll(body, "@DIR@", dir)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

const fakeRestic = `echo "$*" >> "@DIR@/args"
echo "repo=$RESTIC_REPOSITORY pw=$RESTIC_PASSWORD" >> "@DIR@/env"
case "$1" in
check) echo "no errors were found" ;;
ls)
  echo '{"struct_type":"snapshot","id":"abc"}'
  echo '{"type":"dir","path":"/srv"}'
  echo '{"type":"file","path":"/srv/a[1]*.txt","size":12}'
  echo '{"type":"file","path":"/srv/../etc/shadow","size":5}'
  echo '{"type":"file","path":"/srv/huge.bin","size":999999999}'
  ;;
restore)
  mkdir -p "$4/srv"
  printf 'hello world\n' > "$4/srv/a[1]*.txt"
  (cd "$4" && pwd -P) > "@DIR@/target"
  ;;
esac
`

func TestVerifyResticBackupChecksAndTestRestoresSample(t *testing.T) {
	dir := fakeTools(t, map[string]string{"restic": fakeRestic})
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	savedRand := verifyRandIntn
	verifyRandIntn = func(int) int { return 0 }
	t.Cleanup(func() { verifyRandIntn = savedRand })

	const pw = "s3cr3t-pw"
	var logBuf bytes.Buffer
	sum, err := NewLinux().VerifyBackup(context.Background(), "/srv/backups/repo", domain.RepoCredentials{Password: pw}, "", "10%", true, 1, &logBuf)
	if err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	digest := sha256.Sum256([]byte("hello world\n"))
	want := "Verified repo integrity + test-restored /srv/a[1]*.txt (12 bytes, sha256:" + hex.EncodeToString(digest[:])[:12] + ")"
	if sum != want {
		t.Fatalf("summary = %q, want %q", sum, want)
	}

	args := readLines(t, filepath.Join(dir, "args"))
	if len(args) != 3 || args[0] != "check --read-data-subset=10%" || args[1] != "ls --json latest" {
		t.Fatalf("unexpected restic calls: %q", args)
	}
	target := strings.TrimSpace(readLines(t, filepath.Join(dir, "target"))[0])
	if args[2] != "restore latest --target /proc/self/fd/3/. --verify --include /srv/a\\[1\\]\\*.txt" {
		t.Fatalf("restore must use --verify and a glob-escaped include: %q", args[2])
	}
	for _, line := range append(args, logBuf.String()) {
		if strings.Contains(line, pw) {
			t.Fatalf("password leaked into arguments or log: %q", line)
		}
	}
	for _, line := range readLines(t, filepath.Join(dir, "env")) {
		if line != "repo=/srv/backups/repo pw="+pw {
			t.Fatalf("password must reach restic only via RESTIC_PASSWORD: %q", line)
		}
	}
	if !strings.HasPrefix(target, tmp+"/diskyard-verify-") {
		t.Fatalf("restore target %q is not a private temp dir under %s", target, tmp)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("temp restore dir %s not removed (err=%v)", target, err)
	}
}

func TestVerifyResticBackupSizeMismatchAndNoSample(t *testing.T) {
	fakeTools(t, map[string]string{"restic": strings.Replace(fakeRestic, `"size":12`, `"size":5`, 1)})
	t.Setenv("TMPDIR", t.TempDir())
	savedRand := verifyRandIntn
	verifyRandIntn = func(int) int { return 0 }
	t.Cleanup(func() { verifyRandIntn = savedRand })

	_, err := NewLinux().VerifyBackup(context.Background(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, "", "", true, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("want size mismatch, got %v", err)
	}

	fakeTools(t, map[string]string{"restic": strings.Replace(fakeRestic, `"size":12`, `"size":99999999`, 1)})
	sum, err := NewLinux().VerifyBackup(context.Background(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, "", "", true, 1, nil)
	if err != nil || sum != "Verified repo integrity (no sample file <= 1 MB in latest snapshot)" {
		t.Fatalf("want no-sample summary, got %q, %v", sum, err)
	}
}

func TestVerifyResticBackupCheckOnly(t *testing.T) {
	dir := fakeTools(t, map[string]string{"restic": fakeRestic})
	sum, err := NewLinux().VerifyBackup(context.Background(), "s3:host/bucket", domain.RepoCredentials{Password: "pw"}, "", "", false, 0, nil)
	if err != nil || sum != "Verified repo integrity" {
		t.Fatalf("got %q, %v", sum, err)
	}
	if args := readLines(t, filepath.Join(dir, "args")); len(args) != 1 || args[0] != "check" {
		t.Fatalf("verifyRandomFile=false must only run check: %q", args)
	}
}

func TestVerifyResticBackupRejectsBadInput(t *testing.T) {
	dir := fakeTools(t, map[string]string{"restic": fakeRestic})
	h := NewLinux()
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"dash repo": func() error {
			_, err := h.VerifyBackup(ctx, "-o=evil", domain.RepoCredentials{Password: ""}, "", "", false, 0, nil)
			return err
		},
		"control char": func() error {
			_, err := h.VerifyBackup(ctx, "/srv/r\nx", domain.RepoCredentials{Password: ""}, "", "", false, 0, nil)
			return err
		},
		"bad subset": func() error {
			_, err := h.VerifyBackup(ctx, "/srv/r", domain.RepoCredentials{Password: ""}, "", "--x", false, 0, nil)
			return err
		},
		"negative size": func() error {
			_, err := h.VerifyBackup(ctx, "/srv/r", domain.RepoCredentials{Password: ""}, "", "", true, -1, nil)
			return err
		},
	} {
		if call() == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "args")); !os.IsNotExist(err) {
		t.Fatal("restic must not run for rejected input")
	}
}

func TestVerifyResticBackupMasksPasswordInErrors(t *testing.T) {
	fakeTools(t, map[string]string{"restic": `echo "Fatal: wrong password $RESTIC_PASSWORD for rest:https://bob:hunter2@backup.local/" >&2
exit 1
`})
	const pw = "s3cr3t-pw"
	var logBuf bytes.Buffer
	_, err := NewLinux().VerifyBackup(context.Background(), "/srv/repo", domain.RepoCredentials{Password: pw}, "", "", true, 0, &logBuf)
	if err == nil {
		t.Fatal("expected failure")
	}
	msg := err.Error() + logBuf.String()
	if strings.Contains(msg, pw) || strings.Contains(msg, "hunter2") {
		t.Fatalf("secret leaked: %s", msg)
	}
	if !strings.Contains(msg, "[REDACTED]") || !strings.Contains(msg, "restic check failed") {
		t.Fatalf("expected a masked restic check error, got %s", msg)
	}
}

// The end of an error message is shown, and a credential may start before it.
func TestACutErrorShowsNoEndOfACredential(t *testing.T) {
	const pw = "firsthalf-secondhalf"
	creds := domain.RepoCredentials{Password: pw}
	h := NewLinux()
	for _, tool := range []string{"restic", "rustic"} {
		for _, what := range []string{pw, "rest:https://bob:" + pw + "@backup.local/"} {
			// Every place the cut can fall inside of what is printed.
			for pad := 600 - len(what); pad <= 600; pad += 7 {
				script := "printf '%s%0" + strconv.Itoa(pad-1) + "d\\n' '" + what + "' 0 >&2\nexit 1\n"
				fakeTools(t, map[string]string{tool: script, "rclone": script})
				_, listErr := h.ListBackupSnapshots(t.Context(), "/srv/repo", creds, tool)
				_, watchErr := h.VerifyBackup(t.Context(), "/srv/repo", creds, tool, "", false, 0, io.Discard)
				_, filesErr := h.ListBackupFiles(t.Context(), "/srv/repo", creds, tool, "0123abcd", "/srv")
				_, locksErr := rcloneLocks("far:r", "/dev/null", nil, (&toolSession{secrets: []string{pw}}).mask)(t.Context())
				for _, err := range []error{listErr, watchErr, filesErr, locksErr} {
					if err == nil || !strings.Contains(err.Error(), "000000") {
						t.Fatalf("%s: %v", tool, err)
					}
					if strings.Contains(err.Error(), "half") {
						t.Fatalf("%s, %d bytes after it: %s", tool, pad, err)
					}
				}
			}
		}
	}
}

func TestVerifyResticBackupFollowsCallerContextOnly(t *testing.T) {
	fakeTools(t, map[string]string{"restic": "exec sleep 30\n"})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := NewLinux().VerifyBackup(ctx, "/srv/repo", domain.RepoCredentials{Password: "pw"}, "", "", false, 0, nil)
	if err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("want caller deadline error, got %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("restic was not stopped when the caller's context ended")
	}
}

func TestWatchExternalBackupRunsEachToolWithoutShell(t *testing.T) {
	record := `echo "$*" > "@DIR@/args"
env | grep -E '^(RESTIC_|BORG_|KOPIA_|PBS_|TZ=)' | sort > "@DIR@/env"
echo '[]'
`
	dir := fakeTools(t, map[string]string{
		"restic": record, "borg": record, "kopia": record, "proxmox-backup-client": record,
	})
	cases := []struct {
		tool, repo string
		args       string
		env        []string
	}{
		{"restic", "s3:host/bucket", "snapshots --json", []string{"RESTIC_PASSWORD=pw", "RESTIC_REPOSITORY=s3:host/bucket"}},
		{"borg", "/srv/borg", "list --json -- /srv/borg", []string{"BORG_PASSPHRASE=pw", "TZ=UTC"}},
		{"kopia", "/srv/kopia.config", "snapshot list --all --json --config-file=/srv/kopia.config", []string{"KOPIA_CHECK_FOR_UPDATES=false", "KOPIA_PASSWORD=pw"}},
		{"kopia", "default", "snapshot list --all --json", []string{"KOPIA_CHECK_FOR_UPDATES=false", "KOPIA_PASSWORD=pw"}},
		{"pbs", "backup@pbs@pbs.local:8007:nas", "snapshot list --output-format=json --repository=backup@pbs@pbs.local:8007:nas", []string{"PBS_PASSWORD=pw"}},
	}
	for _, c := range cases {
		out, err := NewLinux().WatchExternalBackup(context.Background(), c.tool, c.repo, domain.RepoCredentials{Password: "pw"}, "", "")
		if err != nil || strings.TrimSpace(out) != "[]" {
			t.Fatalf("%s: got %q, %v", c.tool, out, err)
		}
		if got := readLines(t, filepath.Join(dir, "args"))[0]; got != c.args {
			t.Fatalf("%s args = %q, want %q", c.tool, got, c.args)
		}
		if got := readLines(t, filepath.Join(dir, "env")); strings.Join(got, ",") != strings.Join(c.env, ",") {
			t.Fatalf("%s env = %q, want %q", c.tool, got, c.env)
		}
	}
}

func TestWatchExternalBackupAllowlist(t *testing.T) {
	fakeTools(t, map[string]string{"sh": "echo pwned\n", "restic": "echo '[]'\n"})
	if _, err := NewLinux().WatchExternalBackup(context.Background(), "sh", "/srv/x", domain.RepoCredentials{Password: ""}, "", ""); err == nil {
		t.Fatal("unsupported tool must be rejected")
	}
	if findTool("sh") != "" {
		t.Fatal("sh must not be on the tool allowlist")
	}
	if _, err := NewLinux().WatchExternalBackup(context.Background(), "restic", "-r/etc", domain.RepoCredentials{Password: ""}, "", ""); err == nil {
		t.Fatal("repository starting with '-' must be rejected")
	}
	if _, err := NewMock().WatchExternalBackup(context.Background(), "tar", "/srv/x", domain.RepoCredentials{Password: ""}, "", ""); err == nil {
		t.Fatal("mock must reject unsupported tools")
	}
}

// A restic repository is listed by the backup engine, so the watch gets
// Diskyard's own snapshot list; the other tools' listings come back raw.
func TestWatchExternalBackupReturnsListingsAndMaskedErrors(t *testing.T) {
	listing := `[{"id":"0123456789abcdef","short_id":"01234567","time":"2026-06-15T10:00:00Z","hostname":"nas","paths":["/srv/a"],"tree":"ff"}]`
	fakeTools(t, map[string]string{"restic": "echo '" + listing + "'\n"})
	out, err := NewLinux().WatchExternalBackup(context.Background(), "restic", "/srv/r", domain.RepoCredentials{Password: "pw"}, "", "")
	if want := `[{"id":"01234567","time":"2026-06-15T10:00:00Z","hostname":"nas","paths":["/srv/a"]}]`; err != nil || out != want {
		t.Fatalf("got %q, %v, want %q", out, err, want)
	}
	kopia := `[{"id":"k1","endTime":"2026-06-15T11:30:00Z","source":{"host":"nas"}}]`
	fakeTools(t, map[string]string{"kopia": "echo '" + kopia + "'\n"})
	out, err = NewLinux().WatchExternalBackup(context.Background(), "kopia", "default", domain.RepoCredentials{}, "", "")
	if err != nil || strings.TrimSpace(out) != kopia {
		t.Fatalf("got %q, %v", out, err)
	}

	fakeTools(t, map[string]string{"borg": "echo \"passphrase $BORG_PASSPHRASE rejected\" >&2\nexit 2\n"})
	_, err = NewLinux().WatchExternalBackup(context.Background(), "borg", "/srv/b", domain.RepoCredentials{Password: "topsecret"}, "", "")
	if err == nil || strings.Contains(err.Error(), "topsecret") || !strings.Contains(err.Error(), "borg list failed") {
		t.Fatalf("want masked borg error, got %v", err)
	}
}

// The sample is a regular file no bigger than the limit, picked with equal
// chances from the whole listing.
func TestVerifySampleIsASmallRegularFile(t *testing.T) {
	fakeTools(t, map[string]string{"restic": `cat <<'END'
{"message_type":"snapshot","time":"2026-06-15T02:00:00Z","paths":["/srv/media"],"id":"abcdef0123456789"}
{"name":"media","type":"dir","path":"/srv/media","size":0,"struct_type":"node"}
{"name":"huge.mkv","type":"file","path":"/srv/media/huge.mkv","size":60000000,"struct_type":"node"}
{"name":"link","type":"symlink","path":"/srv/media/link","size":12,"struct_type":"node"}
{"name":"escape","type":"file","path":"/srv/media/../etc/passwd","size":100,"struct_type":"node"}
{"name":"notes.txt","type":"file","path":"/srv/media/notes.txt","size":1024,"struct_type":"node"}
not json
{"name":"exact.bin","type":"file","path":"/srv/media/exact.bin","size":52428800,"struct_type":"node","message_type":"node"}
END
`})
	r, err := resticEngine{}.Open("/srv/repo", domain.RepoCredentials{Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	saved := verifyRandIntn
	t.Cleanup(func() { verifyRandIntn = saved })
	const max = 50 << 20
	for _, c := range []struct {
		keep int // the candidate whose draw is 0
		want string
	}{{1, "/srv/media/notes.txt"}, {2, "/srv/media/exact.bin"}} {
		var draws []int
		verifyRandIntn = func(n int) int {
			draws = append(draws, n)
			if n == c.keep {
				return 0
			}
			return 1
		}
		got, ok, err := pickVerifySample(context.Background(), r, max)
		if err != nil || !ok || got.path != c.want {
			t.Fatalf("picked %+v ok=%v err=%v, want %s", got, ok, err, c.want)
		}
		if len(draws) != 2 || draws[0] != 1 || draws[1] != 2 {
			t.Fatalf("draws %v: want one per eligible file", draws)
		}
	}
	if _, ok, err := pickVerifySample(context.Background(), r, 512); ok || err != nil {
		t.Fatalf("a file over the limit was picked (err %v)", err)
	}
}

func TestEscapeResticInclude(t *testing.T) {
	for in, want := range map[string]string{
		"/srv/photos/family.txt": "/srv/photos/family.txt",
		"/srv/what?*.md":         `/srv/what\?\*.md`,
		`/srv/back\slash`:        `/srv/back\\slash`,
	} {
		if got := escapeResticInclude(in); got != want {
			t.Fatalf("escapeResticInclude(%q) = %q, want %q", in, got, want)
		}
	}
}

// A listing the agent runs as root is held to maxBackupToolOutput, however
// the tool writes it.
func TestBackupToolOutputIsCapped(t *testing.T) {
	fakeTools(t, map[string]string{
		"restic": "/usr/bin/head -c 70000000 /dev/zero | /usr/bin/tr '\\0' ' '\necho '[]'\n",
		"borg":   "/usr/bin/head -c 70000000 /dev/zero | /usr/bin/tr '\\0' ' '\necho '{\"archives\":[]}'\n",
	})
	if _, err := NewLinux().ListBackupSnapshots(context.Background(), "/srv/repo", domain.RepoCredentials{Password: "pw"}, ""); err == nil || !strings.Contains(err.Error(), "output exceeded") {
		t.Fatalf("snapshot list: want the output limit, got %v", err)
	}
	if _, err := NewLinux().WatchExternalBackup(context.Background(), "borg", "/srv/borg", domain.RepoCredentials{Password: "pw"}, "", ""); err == nil || !strings.Contains(err.Error(), "output exceeded") {
		t.Fatalf("borg watch: want the output limit, got %v", err)
	}
}
