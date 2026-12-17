//go:build realtools

package agent

// Runs backups, listings, restores, checks and retention against a real
// restic repository, through a real agent on a socket as the server runs
// them, in a throwaway container (see test/backup_engine_realtools.sh):
//
//	DISKYARD_ENGINE_REALTOOLS=1 ./engine.test -test.run TestRealBackupEngine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

type realEngine struct {
	c       *Client
	repo    string
	creds   domain.RepoCredentials
	secrets []string
}

func newRealEngine(t *testing.T, root string) *realEngine {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &Server{
		Host:        driver.NewLinux(),
		AllowedUIDs: map[uint32]bool{uint32(os.Getuid()): true},
		Policy:      Policy{ShareRoots: []string{root}},
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx, sock, -1) }()
	t.Cleanup(func() { cancel(); <-errCh })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent socket did not appear")
		}
	}
	e := &realEngine{c: NewClient(sock), repo: filepath.Join(root, "repo")}
	e.creds = domain.RepoCredentials{Password: e.secret(t)}
	return e
}

// secret makes a throwaway password that no output may show.
func (e *realEngine) secret(t *testing.T) string {
	t.Helper()
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	s := "pw-" + hex.EncodeToString(b)
	e.secrets = append(e.secrets, s)
	return s
}

// clean fails the test when any password shows in out.
func (e *realEngine) clean(t *testing.T, what string, out ...string) {
	t.Helper()
	for _, o := range out {
		for _, s := range e.secrets {
			if strings.Contains(o, s) {
				t.Errorf("%s: a password shows:\n%s", what, strings.ReplaceAll(o, s, "<PASSWORD>"))
			}
		}
	}
}

// restic runs restic itself, to set up and to check what Diskyard did.
func (e *realEngine) restic(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("restic", args...)
	cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+e.repo, "RESTIC_PASSWORD="+e.creds.Password)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restic %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func (e *realEngine) backup(t *testing.T, ctx context.Context, req domain.ResticBackupRequest) (string, string, error) {
	t.Helper()
	req.Repo, req.Creds = e.repo, e.creds
	var log bytes.Buffer
	res, err := e.c.RunResticBackup(ctx, req, &log)
	sum := res.Summary
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	e.clean(t, "backup", sum, log.String(), msg)
	return sum, log.String(), err
}

func (e *realEngine) snapshots(t *testing.T) []domain.BackupSnapshot {
	t.Helper()
	snaps, err := e.c.ListBackupSnapshots(context.Background(), e.repo, e.creds, "")
	if err != nil {
		t.Fatalf("snapshots: %v", err)
	}
	return snaps
}

func (e *realEngine) tagged(t *testing.T, tag string) []domain.BackupSnapshot {
	t.Helper()
	var out []domain.BackupSnapshot
	for _, sn := range e.snapshots(t) {
		if slices.Contains(sn.Tags, tag) {
			out = append(out, sn)
		}
	}
	return out
}

func (e *realEngine) restore(t *testing.T, req domain.BackupRestoreRequest) string {
	t.Helper()
	req.Repo = e.repo
	var log bytes.Buffer
	sum, err := e.c.RestoreBackup(context.Background(), req, e.creds, &log)
	if err != nil {
		t.Fatalf("restore %+v: %v\n%s", req, err, log.String())
	}
	e.clean(t, "restore", sum, log.String())
	return sum
}

func write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func names(files []domain.SnapshotFile) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.Name)
	}
	return out
}

func TestRealBackupEngine(t *testing.T) {
	if os.Getenv("DISKYARD_ENGINE_REALTOOLS") == "" {
		t.Skip("DISKYARD_ENGINE_REALTOOLS is not set")
	}
	ctx := context.Background()
	root := t.TempDir()
	e := newRealEngine(t, root)
	t.Log(strings.TrimSpace(e.restic(t, "version")))
	data := filepath.Join(root, "data")
	write(t, filepath.Join(data, "docs", "a.txt"), "first\n")
	write(t, filepath.Join(data, "docs", "b[1]*.txt"), "glob\n")
	write(t, filepath.Join(data, "photos", "p.jpg"), "jpeg\n")
	write(t, filepath.Join(data, "cache", "x.tmp"), "scratch\n")
	// Diskyard backs up into a repository that exists.
	e.restic(t, "init")

	job := domain.ResticBackupRequest{JobID: "job1", Paths: []string{data}, Exclude: []string{"*.tmp"}}
	const tag = "diskyard-job:job1"

	t.Run("backup", func(t *testing.T) {
		sum, log, err := e.backup(t, ctx, job)
		if err != nil {
			t.Fatalf("%v\n%s", err, log)
		}
		if sum != "Backed up 1 path(s) to "+e.repo+" (tag "+tag+")" || !strings.Contains(log, "Starting restic backup") {
			t.Fatalf("summary %q, log:\n%s", sum, log)
		}
	})
	write(t, filepath.Join(data, "docs", "a.txt"), "second\n")
	t.Run("second backup", func(t *testing.T) {
		if _, log, err := e.backup(t, ctx, job); err != nil {
			t.Fatalf("%v\n%s", err, log)
		}
		// Another tool's snapshot in the same repository.
		e.restic(t, "backup", "--tag", "other", filepath.Join(data, "photos"))
	})

	var first, second domain.BackupSnapshot
	t.Run("list", func(t *testing.T) {
		snaps := e.snapshots(t)
		mine := e.tagged(t, tag)
		if len(snaps) != 3 || len(mine) != 2 {
			t.Fatalf("want 3 snapshots, 2 of the job: %+v", snaps)
		}
		first, second = mine[0], mine[1]
		for _, sn := range mine {
			if len(sn.ID) != 8 || !slices.Equal(sn.Paths, []string{data}) || sn.Hostname == "" || sn.Time == "" {
				t.Fatalf("snapshot %+v", sn)
			}
		}
	})

	t.Run("list files", func(t *testing.T) {
		res, err := e.c.ListBackupFiles(ctx, e.repo, e.creds, "", second.ID, data)
		if err != nil {
			t.Fatal(err)
		}
		if got := names(res.Files); !slices.Equal(got, []string{"cache", "docs", "photos"}) || !res.Files[0].IsDir {
			t.Fatalf("data holds %v", res.Files)
		}
		res, err = e.c.ListBackupFiles(ctx, e.repo, e.creds, "", second.ID, filepath.Join(data, "docs"))
		if err != nil {
			t.Fatal(err)
		}
		if got := names(res.Files); !slices.Equal(got, []string{"a.txt", "b[1]*.txt"}) {
			t.Fatalf("docs holds %v", got)
		}
		if f := res.Files[0]; f.IsDir || f.SizeBytes != 7 || f.Path != filepath.Join(data, "docs", "a.txt") || !strings.HasSuffix(f.ModTime, "Z") {
			t.Fatalf("a.txt is %+v", f)
		}
		res, err = e.c.ListBackupFiles(ctx, e.repo, e.creds, "", second.ID, filepath.Join(data, "cache"))
		if err != nil || len(res.Files) != 0 {
			t.Fatalf("the excluded file was backed up: %+v %v", res.Files, err)
		}
		if _, err := e.c.ListBackupFiles(ctx, e.repo, e.creds, "", second.ID, filepath.Join(data, "nowhere")); err == nil || !strings.Contains(err.Error(), "is not in snapshot") {
			t.Fatalf("a missing folder: %v", err)
		}
	})

	t.Run("restore", func(t *testing.T) {
		out := filepath.Join(root, "out")
		if err := os.Mkdir(out, 0o755); err != nil {
			t.Fatal(err)
		}
		a := filepath.Join(data, "docs", "a.txt")
		sum := e.restore(t, domain.BackupRestoreRequest{SnapshotID: first.ID, Path: a, TargetDir: out})
		got, _ := filepath.Glob(filepath.Join(out, "diskyard-restore-*", "a.txt"))
		if len(got) != 1 || read(t, got[0]) != "first\n" {
			t.Fatalf("file restore %q left %v", sum, got)
		}
		glob := filepath.Join(data, "docs", "b[1]*.txt")
		e.restore(t, domain.BackupRestoreRequest{SnapshotID: second.ID, Path: glob, TargetDir: out})
		got, _ = filepath.Glob(filepath.Join(out, "diskyard-restore-*", "b\\[1\\]\\*.txt"))
		if len(got) != 1 || read(t, got[0]) != "glob\n" {
			t.Fatalf("a name with glob characters restored as %v", got)
		}
		e.restore(t, domain.BackupRestoreRequest{SnapshotID: second.ID, Path: filepath.Join(data, "docs"), TargetDir: out})
		got, _ = filepath.Glob(filepath.Join(out, "diskyard-restore-*", "docs", "a.txt"))
		if len(got) != 1 || read(t, got[0]) != "second\n" {
			t.Fatalf("folder restore left %v", got)
		}
		// Over the original: the current copy is kept beside it.
		sum = e.restore(t, domain.BackupRestoreRequest{SnapshotID: first.ID, Path: a, TargetDir: filepath.Dir(a), InPlace: true})
		kept, _ := filepath.Glob(a + ".before-restore-*")
		if read(t, a) != "first\n" || len(kept) != 1 || read(t, kept[0]) != "second\n" {
			t.Fatalf("in-place restore %q: kept %v", sum, kept)
		}
		_ = os.Remove(kept[0])
		write(t, a, "second\n")
	})

	t.Run("verify", func(t *testing.T) {
		var log bytes.Buffer
		sum, err := e.c.VerifyResticBackup(ctx, e.repo, e.creds, "", "100%", true, 1, &log)
		e.clean(t, "verify", sum, log.String())
		if err != nil || !strings.HasPrefix(sum, "Verified repo integrity + test-restored "+data+"/") {
			t.Fatalf("%q %v\n%s", sum, err, log.String())
		}
		if !strings.Contains(log.String(), "no errors were found") {
			t.Fatalf("the check's output is missing:\n%s", log.String())
		}
	})

	t.Run("forget with prune", func(t *testing.T) {
		req := job
		req.KeepDaily = 1
		if _, log, err := e.backup(t, ctx, req); err != nil {
			t.Fatalf("%v\n%s", err, log)
		}
		mine := e.tagged(t, tag)
		if len(mine) != 1 || mine[0].ID == first.ID || mine[0].ID == second.ID {
			t.Fatalf("the job keeps %+v", mine)
		}
		if other := e.tagged(t, "other"); len(other) != 1 {
			t.Fatalf("another tool's snapshot was removed: %+v", e.snapshots(t))
		}
		e.restic(t, "check", "--read-data")
	})

	t.Run("wrong password", func(t *testing.T) {
		good := e.creds
		e.creds = domain.RepoCredentials{Password: e.secret(t)}
		defer func() { e.creds = good }()
		_, err := e.c.ListBackupSnapshots(ctx, e.repo, e.creds, "")
		if err == nil || !strings.Contains(err.Error(), "wrong password") {
			t.Fatalf("snapshots: %v", err)
		}
		e.clean(t, "snapshots", err.Error())
		if _, log, err := e.backup(t, ctx, job); err == nil || !strings.Contains(log, "wrong password") {
			t.Fatalf("backup: %v\n%s", err, log)
		}
		var log bytes.Buffer
		_, err = e.c.VerifyResticBackup(ctx, e.repo, e.creds, "", "", true, 1, &log)
		if err == nil || !strings.Contains(err.Error(), "wrong password") {
			t.Fatalf("verify: %v", err)
		}
		e.clean(t, "verify", err.Error(), log.String())
		_, err = e.c.ListBackupFiles(ctx, e.repo, e.creds, "", second.ID, data)
		if err == nil || !strings.Contains(err.Error(), "wrong password") {
			t.Fatalf("files: %v", err)
		}
		e.clean(t, "files", err.Error())
	})

	// Big enough that restic is still writing when it is stopped.
	big := filepath.Join(data, "big")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		b := make([]byte, 128<<20)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(big, "f"+string(rune('0'+i))), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	packs := func() int {
		n := 0
		_ = filepath.Walk(filepath.Join(e.repo, "data"), func(_ string, fi os.FileInfo, _ error) error {
			if fi != nil && fi.Mode().IsRegular() {
				n++
			}
			return nil
		})
		return n
	}

	t.Run("stopped midway, then a good backup", func(t *testing.T) {
		before, snaps := packs(), len(e.snapshots(t))
		stopCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		var log string
		go func() {
			var err error
			_, log, err = e.backup(t, stopCtx, job)
			done <- err
		}()
		for deadline := time.Now().Add(2 * time.Minute); packs() < before+3; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("restic wrote nothing")
			}
		}
		stop()
		if err := <-done; err == nil {
			t.Fatalf("the backup finished before it was stopped: make the data bigger\n%s", log)
		}
		if n := len(e.snapshots(t)); n != snaps {
			t.Fatalf("a stopped backup left a snapshot (%d, was %d)", n, snaps)
		}
		req := job
		req.KeepDaily = 1
		if _, log, err := e.backup(t, ctx, req); err != nil {
			t.Fatalf("the backup after the stopped one: %v\n%s", err, log)
		}
		if n := len(e.tagged(t, tag)); n != 1 {
			t.Fatalf("the job has %d snapshots", n)
		}
		e.restic(t, "check")
	})

	t.Run("killed midway, then a good backup", func(t *testing.T) {
		// A restic killed outright (power cut, out of memory) leaves its
		// lock, which the next run's retention would trip over.
		write(t, filepath.Join(big, "new"), hex.EncodeToString(make([]byte, 64)))
		for i := range 4 {
			b := make([]byte, 128<<20)
			_, _ = rand.Read(b)
			_ = os.WriteFile(filepath.Join(big, "g"+string(rune('0'+i))), b, 0o644)
		}
		before := packs()
		cmd := exec.Command("restic", "backup", "--tag", tag, data)
		cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+e.repo, "RESTIC_PASSWORD="+e.creds.Password)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(2 * time.Minute); packs() < before+3; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("restic wrote nothing")
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		locks, _ := os.ReadDir(filepath.Join(e.repo, "locks"))
		if len(locks) == 0 {
			t.Fatal("the killed restic left no lock: this case tests nothing")
		}
		req := job
		req.KeepDaily = 1
		if _, log, err := e.backup(t, ctx, req); err != nil {
			t.Fatalf("the backup after the killed one: %v\n%s", err, log)
		}
		e.restic(t, "check", "--read-data")
	})
}
