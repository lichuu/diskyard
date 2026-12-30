//go:build realtools

package driver

// Reads one repository, made by restic, with both engines and compares
// what they report: snapshots, listings, restored files and checks, also
// of a damaged repository. As root in a throwaway container with restic,
// Rustic and rclone (see test/rustic_compare_realtools.sh):
//
//	DISKYARD_RUSTIC_REALTOOLS=1 ./rustic.test -test.run TestRealRusticMatchesRestic
//
// The repository is read from a local folder (whose name holds a colon),
// through an rclone remote and through S3 (rclone serve s3). Before any
// of it, a rustic.toml with hooks is planted in the current folder, in
// root's config folder and in /etc/rustic; none may run.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/domain"
)

type realRepo struct {
	name  string
	repo  string
	creds domain.RepoCredentials
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func runCmd(t *testing.T, env []string, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func writeData(t *testing.T, p string, data []byte, mode os.FileMode) {
	t.Helper()
	mustOK(t, os.MkdirAll(filepath.Dir(p), 0o755))
	mustOK(t, os.WriteFile(p, data, mode))
	mustOK(t, os.Chmod(p, mode))
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	mustOK(t, err)
	return b
}

// makeData fills dir with what a NAS holds and what trips tools up.
func makeData(t *testing.T, dir string) {
	t.Helper()
	writeData(t, filepath.Join(dir, "docs", "a.txt"), []byte("first\n"), 0o644)
	for _, name := range []string{"sp ace.txt", "ü €.txt", "new\nline", "b[1]*.txt", "a:b", "-dash", "back\\slash", `quote'"`, ".hidden", strings.Repeat("l", 255), "%id", "x=y,z"} {
		writeData(t, filepath.Join(dir, "odd", name), []byte("name "+name+"\n"), 0o644)
	}
	writeData(t, filepath.Join(dir, "odd", "empty"), nil, 0o644)
	mustOK(t, os.MkdirAll(filepath.Join(dir, "odd", "empty dir"), 0o755))
	writeData(t, filepath.Join(dir, "big", "random.bin"), randomBytes(t, 150<<20), 0o644)
	writeData(t, filepath.Join(dir, "big", "zeros.bin"), make([]byte, 40<<20), 0o644)
	writeData(t, filepath.Join(dir, "big", "odd-size.bin"), randomBytes(t, 7<<20+12345), 0o644)
	mustOK(t, os.Symlink("../docs/a.txt", filepath.Join(dir, "odd", "link-rel")))
	mustOK(t, os.Symlink("/etc/hostname", filepath.Join(dir, "odd", "link-abs")))
	mustOK(t, os.Symlink("nowhere", filepath.Join(dir, "odd", "link-dangling")))
	mustOK(t, os.Symlink("../docs", filepath.Join(dir, "odd", "link-dir")))
	writeData(t, filepath.Join(dir, "owned", "private.txt"), []byte("mine\n"), 0o640)
	mustOK(t, os.Chown(filepath.Join(dir, "owned", "private.txt"), 1234, 2345))
	mustOK(t, os.Chmod(filepath.Join(dir, "owned"), 0o2751))
	mustOK(t, os.Chown(filepath.Join(dir, "owned"), 1000, 1000))
	writeData(t, filepath.Join(dir, "owned", "setuid"), []byte("#!/bin/sh\n"), 0o4755)
	old := time.Date(2019, 5, 6, 7, 8, 9, 0, time.UTC)
	mustOK(t, os.Chtimes(filepath.Join(dir, "docs", "a.txt"), old, old))
	mustOK(t, os.Chtimes(filepath.Join(dir, "owned"), old, old))
}

// plantConfigs puts a rustic.toml whose hooks leave a mark where Rustic
// looks for its default profile, and returns the marks.
func plantConfigs(t *testing.T) map[string]string {
	t.Helper()
	cwd, err := os.Getwd()
	mustOK(t, err)
	home, err := os.UserHomeDir()
	mustOK(t, err)
	places := map[string]string{
		"current folder": cwd,
		"config folder":  filepath.Join(home, ".config", "rustic"),
		"/etc/rustic":    "/etc/rustic",
	}
	marks := map[string]string{}
	for what, dir := range places {
		mustOK(t, os.MkdirAll(dir, 0o755))
		mark := filepath.Join(os.TempDir(), "rustic-hook-"+strings.ReplaceAll(what, "/", "_"))
		marks[what] = mark
		_ = os.Remove(mark) // another test's, which ran the profile on purpose
		toml := fmt.Sprintf(`[global]
use-profiles = []
[global.hooks]
run-before = ["touch '%[1]s'"]
[global.env]
RUSTIC_PLANTED = "1"
[repository.hooks]
run-before = ["touch '%[1]s'"]
[repository]
warm-up-command = "touch '%[1]s'"
`, mark)
		mustOK(t, os.WriteFile(filepath.Join(dir, "rustic.toml"), []byte(toml), 0o644))
		t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, "rustic.toml")) })
	}
	return marks
}

type fileTree map[string]string

// readTree describes every item under root: type, mode, owner, size,
// content hash or link target, and modification time.
func readTree(t *testing.T, root string) fileTree {
	t.Helper()
	out := fileTree{}
	err := filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == "." {
			return nil
		}
		st := fi.Sys().(*syscall.Stat_t)
		desc := fmt.Sprintf("%v uid=%d gid=%d", fi.Mode(), st.Uid, st.Gid)
		switch {
		case fi.Mode().IsRegular():
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			h := sha256.New()
			_, err = io.Copy(h, f)
			f.Close()
			if err != nil {
				return err
			}
			desc += fmt.Sprintf(" size=%d sha=%s mtime=%s", fi.Size(), hex.EncodeToString(h.Sum(nil))[:16], fi.ModTime().UTC().Format(time.RFC3339Nano))
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			desc += " -> " + target
		case fi.IsDir():
			desc += " mtime=" + fi.ModTime().UTC().Format(time.RFC3339Nano)
		}
		out[rel] = desc
		return nil
	})
	mustOK(t, err)
	return out
}

func diffTrees(a, b fileTree) []string {
	var d []string
	for k, v := range a {
		if b[k] != v {
			d = append(d, fmt.Sprintf("%q: restic %q, rustic %q", k, v, b[k]))
		}
	}
	for k, v := range b {
		if _, ok := a[k]; !ok {
			d = append(d, fmt.Sprintf("%q: only rustic %q", k, v))
		}
	}
	sort.Strings(d)
	return d
}

func openEngine(t *testing.T, engine string, r realRepo) engineRepo {
	t.Helper()
	e, err := engineNamed(engine)
	mustOK(t, err)
	repo, err := e.Open(r.repo, r.creds)
	mustOK(t, err)
	t.Cleanup(repo.Close)
	return repo
}

func collectEntries(t *testing.T, list func(func(snapshotEntry) bool) error) []snapshotEntry {
	t.Helper()
	var out []snapshotEntry
	mustOK(t, list(func(e snapshotEntry) bool { out = append(out, e); return true }))
	sort.SliceStable(out, func(i, k int) bool { return out[i].Path < out[k].Path })
	return out
}

func restoreTree(t *testing.T, r engineRepo, snap, p string, verify bool) (fileTree, error) {
	t.Helper()
	dir, err := os.MkdirTemp("", "cmp-restore-")
	mustOK(t, err)
	defer os.RemoveAll(dir)
	var log bytes.Buffer
	if err := r.Restore(context.Background(), snap, p, heldForTest(t, dir), verify, &log); err != nil {
		return nil, fmt.Errorf("%w\n%s", err, log.String())
	}
	all := readTree(t, dir)
	if p == "" {
		return all, nil
	}
	// The item and what is in it. The folders on the way to it differ:
	// restic gives them their owner and mode from the snapshot, Rustic
	// leaves them as Diskyard made them (root's, 0700). Diskyard removes
	// them after every restore.
	rel := strings.TrimPrefix(p, "/")
	out := fileTree{}
	for k, v := range all {
		if k == rel || strings.HasPrefix(k, rel+"/") {
			out[k] = v
		}
	}
	return out, nil
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	mustOK(t, err)
	defer l.Close()
	return l.Addr().String()
}

// serveS3 serves dir through S3, its folders as buckets, and returns the
// address and the credentials a repository in it takes.
func serveS3(t *testing.T, dir string) (string, map[string]string) {
	t.Helper()
	addr := freePort(t)
	key, secret := "AK"+hex.EncodeToString(randomBytes(t, 9)), "SK"+hex.EncodeToString(randomBytes(t, 19))
	srv := exec.Command("rclone", "serve", "s3", "--auth-key", key+","+secret, "--addr", addr, dir)
	if err := srv.Start(); err != nil {
		t.Logf("no S3: %v", err)
		return "", nil
	}
	t.Cleanup(func() { _ = srv.Process.Kill(); _ = srv.Wait() })
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			break
		}
	}
	return addr, map[string]string{"AWS_ACCESS_KEY_ID": key, "AWS_SECRET_ACCESS_KEY": secret}
}

func TestRealRusticMatchesRestic(t *testing.T) {
	if os.Getenv("DISKYARD_RUSTIC_REALTOOLS") == "" {
		t.Skip("DISKYARD_RUSTIC_REALTOOLS is not set")
	}
	if findTool("restic") == "" || findTool("rustic") == "" {
		t.Skip("restic or rustic is not installed")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root: it plants a profile in /etc/rustic and backs up files of other owners")
	}
	ctx := context.Background()
	marks := plantConfigs(t)
	t.Log(strings.TrimSpace(runCmd(t, nil, "restic", "version")))
	t.Log(strings.TrimSpace(runCmd(t, nil, "rustic", "--version")))

	root := t.TempDir()
	data := filepath.Join(root, "data")
	makeData(t, data)
	local := filepath.Join(root, "with:colon", "repo")
	mustOK(t, os.MkdirAll(filepath.Dir(local), 0o700))
	pw := "pw-" + hex.EncodeToString(randomBytes(t, 12))
	resticEnv := []string{"RESTIC_REPOSITORY=" + local, "RESTIC_PASSWORD=" + pw}

	// Several backups: changes, a deletion, another host, a tag, two paths.
	runCmd(t, resticEnv, "restic", "init")
	runCmd(t, resticEnv, "restic", "backup", "--host", "nas", data)
	writeData(t, filepath.Join(data, "docs", "a.txt"), []byte("second\n"), 0o644)
	writeData(t, filepath.Join(data, "docs", "new.txt"), randomBytes(t, 3<<20), 0o600)
	mustOK(t, os.Remove(filepath.Join(data, "big", "zeros.bin")))
	runCmd(t, resticEnv, "restic", "backup", "--host", "nas", "--tag", "diskyard-job:j1", data)
	runCmd(t, resticEnv, "restic", "backup", "--host", "other", "--tag", "x", "--tag", "y", filepath.Join(data, "docs"))
	runCmd(t, resticEnv, "restic", "backup", "--host", "nas", filepath.Join(data, "docs"), filepath.Join(data, "odd"))
	runCmd(t, resticEnv, "restic", "backup", "--host", "nas", "--tag", "diskyard-job:j1", data)

	creds := domain.RepoCredentials{Password: pw}
	repos := []realRepo{{"local", local, creds}}

	// The same repository through an rclone remote and through S3.
	if findTool("rclone") != "" {
		remoteDir := filepath.Join(root, "rclone-remote")
		runCmd(t, nil, "cp", "-a", local, remoteDir)
		mustOK(t, os.MkdirAll(filepath.Dir(rcloneConfigPath), 0o755))
		mustOK(t, os.WriteFile(rcloneConfigPath, []byte("[nasremote]\ntype = alias\nremote = "+remoteDir+"\n"), 0o600))
		t.Cleanup(func() { _ = os.Remove(rcloneConfigPath) })
		repos = append(repos, realRepo{"rclone", "rclone:nasremote:", creds})

		s3root := filepath.Join(root, "s3")
		mustOK(t, os.MkdirAll(filepath.Join(s3root, "bucket"), 0o700))
		runCmd(t, nil, "cp", "-a", local, filepath.Join(s3root, "bucket", "nas"))
		if addr, env := serveS3(t, s3root); addr != "" {
			repos = append(repos, realRepo{"s3", "s3:http://" + addr + "/bucket/nas", domain.RepoCredentials{Password: pw, Env: env}})
		}
	}

	for _, rr := range repos {
		t.Run(rr.name, func(t *testing.T) {
			restic, rustic := openEngine(t, "restic", rr), openEngine(t, "rustic", rr)

			var snaps []domain.BackupSnapshot
			t.Run("snapshots", func(t *testing.T) {
				a, err := restic.Snapshots(ctx)
				mustOK(t, err)
				b, err := rustic.Snapshots(ctx)
				mustOK(t, err)
				if fmt.Sprintf("%+v", a) != fmt.Sprintf("%+v", b) {
					t.Fatalf("snapshots differ:\nrestic %+v\nrustic %+v", a, b)
				}
				if len(a) != 5 {
					t.Fatalf("%d snapshots", len(a))
				}
				snaps = a
			})
			if snaps == nil {
				t.FailNow()
			}

			t.Run("listings", func(t *testing.T) {
				for i, sn := range append(snaps, domain.BackupSnapshot{ID: latestSnapshot}) {
					a := collectEntries(t, func(v func(snapshotEntry) bool) error { return restic.Walk(ctx, sn.ID, v) })
					b := collectEntries(t, func(v func(snapshotEntry) bool) error { return rustic.Walk(ctx, sn.ID, v) })
					if !slices.Equal(a, b) {
						t.Fatalf("walk of %s differs:\nrestic %+v\nrustic %+v", sn.ID, a, b)
					}
					dirs := []string{"/", filepath.Join(data, "nowhere"), filepath.Join(data, "docs", "a.txt"), filepath.Join(data, "odd", "link-dir")}
					for _, e := range a {
						if i != 1 && i != len(snaps) {
							break // every folder of two snapshots is enough
						}
						if e.Kind == entryDir {
							dirs = append(dirs, e.Path)
						}
					}
					for _, d := range dirs {
						a := collectEntries(t, func(v func(snapshotEntry) bool) error { return restic.List(ctx, sn.ID, d, v) })
						b := collectEntries(t, func(v func(snapshotEntry) bool) error { return rustic.List(ctx, sn.ID, d, v) })
						if !slices.Equal(a, b) {
							t.Fatalf("list %s of %s differs:\nrestic %+v\nrustic %+v", d, sn.ID, a, b)
						}
					}
				}
			})

			t.Run("restores", func(t *testing.T) {
				first, last := snaps[0].ID, snaps[len(snaps)-1].ID
				items := []struct{ snap, p string }{
					{first, ""}, {last, ""}, {snaps[2].ID, ""},
					{first, filepath.Join(data, "docs", "a.txt")},
					{last, filepath.Join(data, "docs", "a.txt")},
					{last, filepath.Join(data, "odd")},
					{last, filepath.Join(data, "owned")},
					{last, filepath.Join(data, "big", "random.bin")},
					{last, filepath.Join(data, "odd", "link-rel")},
					{last, filepath.Join(data, "odd", "new\nline")},
					{last, filepath.Join(data, "odd", "b[1]*.txt")},
					{last, filepath.Join(data, "odd", "-dash")},
					{last, filepath.Join(data, "odd", "a:b")},
				}
				for _, it := range items {
					a, err := restoreTree(t, restic, it.snap, it.p, false)
					mustOK(t, err)
					b, err := restoreTree(t, rustic, it.snap, it.p, true)
					if err != nil {
						t.Fatalf("rustic restore %s of %s: %v", it.p, it.snap, err)
					}
					if d := diffTrees(a, b); len(d) > 0 {
						t.Errorf("restore %q of %s differs:\n%s", it.p, it.snap, strings.Join(d, "\n"))
					}
					if len(a) == 0 {
						t.Errorf("restore %q of %s restored nothing", it.p, it.snap)
					}
				}
			})

			t.Run("checks", func(t *testing.T) {
				for _, subset := range []string{"", "100%", "1/3", "25%", "10M", "0.1%", "1k"} {
					var la, lb bytes.Buffer
					errA, errB := restic.Check(ctx, subset, &la), rustic.Check(ctx, subset, &lb)
					if errA != nil || errB != nil {
						t.Fatalf("check %q: restic %v, rustic %v\n%s\n%s", subset, errA, errB, la.String(), lb.String())
					}
					if subset != "" && (!strings.Contains(lb.String(), "Subset "+subset+": Rustic reads ") || strings.Contains(lb.String(), "Rustic reads no pack")) {
						t.Fatalf("check %q read no data:\n%s", subset, lb.String())
					}
					if subset != "" {
						t.Logf("%s", strings.SplitN(lb.String(), "\n", 2)[0])
					}
				}
			})

			t.Run("verify job", func(t *testing.T) {
				for _, engine := range []string{"", "rustic"} {
					var log bytes.Buffer
					sum, err := NewLinux().VerifyBackup(ctx, rr.repo, rr.creds, engine, "100%", true, 200, &log)
					if err != nil || !strings.HasPrefix(sum, "Verified repo integrity + test-restored "+data+"/") {
						t.Fatalf("%q: %q %v\n%s", engine, sum, err, log.String())
					}
					if strings.Contains(log.String()+sum, pw) {
						t.Fatal("the password shows")
					}
				}
			})

			t.Run("wrong password", func(t *testing.T) {
				bad := rr
				bad.creds.Password = "pw-wrong-" + hex.EncodeToString(randomBytes(t, 8))
				for _, engine := range []string{"restic", "rustic"} {
					_, err := openEngine(t, engine, bad).Snapshots(ctx)
					if err == nil || strings.Contains(err.Error(), bad.creds.Password) {
						t.Fatalf("%s with a wrong password: %v", engine, err)
					}
					t.Logf("%s: %v", engine, err)
				}
			})
		})
	}

	// Browsing and restoring as Diskyard does it: beside the original and
	// over it, through the host.
	t.Run("through the host", func(t *testing.T) {
		h := NewLinux()
		snaps, err := h.ListBackupSnapshots(ctx, local, creds, "rustic")
		mustOK(t, err)
		last := snaps[len(snaps)-1].ID
		for _, dir := range []string{data, filepath.Join(data, "odd"), filepath.Join(data, "owned")} {
			a, errA := h.ListBackupFiles(ctx, local, creds, "", last, dir)
			b, errB := h.ListBackupFiles(ctx, local, creds, "rustic", last, dir)
			if errA != nil || errB != nil || fmt.Sprintf("%+v", a) != fmt.Sprintf("%+v", b) {
				t.Fatalf("files of %s:\nrestic %+v %v\nrustic %+v %v", dir, a, errA, b, errB)
			}
		}
		for _, p := range []string{filepath.Join(data, "owned"), filepath.Join(data, "odd", "b[1]*.txt"), filepath.Join(data, "big")} {
			var got [2]fileTree
			for i, engine := range []string{"", "rustic"} {
				dest := filepath.Join(root, "beside-"+engine+"x")
				mustOK(t, os.MkdirAll(dest, 0o755))
				var log bytes.Buffer
				sum, err := h.RestoreBackup(ctx, domain.BackupRestoreRequest{Repo: local, SnapshotID: last, Path: p, TargetDir: dest, Engine: engine}, creds, &log)
				if err != nil {
					t.Fatalf("%q restore of %s: %v\n%s", engine, p, err, log.String())
				}
				work, _ := filepath.Glob(filepath.Join(dest, "diskyard-restore-*"))
				if len(work) != 1 {
					t.Fatalf("%q: %s left %v", engine, sum, work)
				}
				got[i] = readTree(t, work[0])
				delete(got[i], ".")
				mustOK(t, os.RemoveAll(dest))
			}
			if d := diffTrees(got[0], got[1]); len(d) > 0 || len(got[0]) == 0 {
				t.Errorf("restore of %s beside the original differs:\n%s", p, strings.Join(d, "\n"))
			}
		}
		// Over the original: the folder comes back with its owner, mode and
		// time, the current one is kept beside it.
		owned := filepath.Join(data, "owned")
		before := readTree(t, data)["owned"]
		writeData(t, filepath.Join(owned, "private.txt"), []byte("changed\n"), 0o600)
		var log bytes.Buffer
		sum, err := h.RestoreBackup(ctx, domain.BackupRestoreRequest{Repo: local, SnapshotID: last, Path: owned, TargetDir: data, InPlace: true, Engine: "rustic"}, creds, &log)
		if err != nil {
			t.Fatalf("in place: %v\n%s", err, log.String())
		}
		after := readTree(t, data)
		if after["owned"] != before || !strings.Contains(after["owned/private.txt"], "-rw-r----- uid=1234 gid=2345 size=5") {
			t.Fatalf("%s: owned %q (was %q), private.txt %q", sum, after["owned"], before, after["owned/private.txt"])
		}
		kept, _ := filepath.Glob(owned + ".before-restore-*")
		if len(kept) != 1 {
			t.Fatalf("the current folder was not kept: %v", kept)
		}
	})

	t.Run("damaged", func(t *testing.T) {
		packs := func(repo string) []string {
			var out []string
			_ = filepath.Walk(filepath.Join(repo, "data"), func(p string, fi os.FileInfo, _ error) error {
				if fi != nil && fi.Mode().IsRegular() {
					out = append(out, p)
				}
				return nil
			})
			sort.Slice(out, func(i, k int) bool {
				a, _ := os.Stat(out[i])
				b, _ := os.Stat(out[k])
				return a.Size() > b.Size()
			})
			return out
		}
		damage := func(t *testing.T, how string, harm func(repo string)) realRepo {
			repo := filepath.Join(root, "damaged-"+how)
			runCmd(t, nil, "cp", "-a", local, repo)
			harm(repo)
			return realRepo{how, repo, creds}
		}
		// dataPacks lists the data packs of a local repository, the
		// smallest first, as Rustic's index has them.
		dataPacks := func(t *testing.T, repo string) []string {
			t.Helper()
			r := openEngine(t, "rustic", realRepo{"", repo, creds}).(*rusticRepo)
			cmd, err := r.command(ctx, "list", "indexpacks")
			mustOK(t, err)
			out, err := cmd.Output()
			mustOK(t, err)
			type pack struct {
				path string
				size int
			}
			var found []pack
			for _, line := range strings.Split(string(out), "\n") {
				m := rusticIndexPackRe.FindStringSubmatch(line)
				if m == nil || m[1] != "Data" {
					continue
				}
				var size int
				_, err := fmt.Sscan(m[3], &size)
				mustOK(t, err)
				found = append(found, pack{filepath.Join(repo, "data", m[2][:2], m[2]), size})
			}
			sort.Slice(found, func(i, k int) bool { return found[i].size < found[k].size })
			var paths []string
			for _, p := range found {
				paths = append(paths, p.path)
			}
			if len(paths) == 0 {
				t.Fatalf("no data pack in %s:\n%s", repo, out)
			}
			return paths
		}
		flip := func(t *testing.T, p string) {
			t.Helper()
			f, err := os.OpenFile(p, os.O_RDWR, 0)
			mustOK(t, err)
			defer f.Close()
			fi, err := f.Stat()
			mustOK(t, err)
			b := make([]byte, 1)
			_, err = f.ReadAt(b, fi.Size()/2)
			mustOK(t, err)
			b[0] ^= 0xff
			_, err = f.WriteAt(b, fi.Size()/2)
			mustOK(t, err)
		}
		// rusticFinds checks rr with Rustic times times; each must fail.
		rusticFinds := func(t *testing.T, rr realRepo, subset string, times int) {
			t.Helper()
			for i := range times {
				var log bytes.Buffer
				if err := openEngine(t, "rustic", rr).Check(ctx, subset, &log); err == nil {
					t.Fatalf("rustic check %q #%d of a repository with %s found nothing:\n%s", subset, i+1, rr.name, log.String())
				}
			}
		}
		both := func(t *testing.T, rr realRepo, subset string) {
			t.Helper()
			for _, engine := range []string{"restic", "rustic"} {
				var log bytes.Buffer
				err := openEngine(t, engine, rr).Check(ctx, subset, &log)
				if err == nil {
					t.Errorf("%s check %q of a repository with %s found nothing:\n%s", engine, subset, rr.name, log.String())
					continue
				}
				t.Logf("%s check %q: %v", engine, subset, err)
			}
		}

		// Rustic's own sampling of "100%" leaves out one pack at random:
		// Diskyard must read them all, every time.
		flipped := damage(t, "a flipped byte in a data pack", func(repo string) { flip(t, packs(repo)[0]) })
		both(t, flipped, "100%")
		rusticFinds(t, flipped, "100%", 10)
		smallest := damage(t, "a flipped byte in the smallest data pack", func(repo string) { flip(t, dataPacks(t, repo)[0]) })
		both(t, smallest, "100%")
		rusticFinds(t, smallest, "100%", 10)

		// One small file: its data pack is smaller than any share asked
		// for, which Rustic's own sampling would never read.
		tinyData := filepath.Join(root, "tiny-data")
		writeData(t, filepath.Join(tinyData, "only.bin"), randomBytes(t, 3000), 0o644)
		tiny := filepath.Join(root, "tiny-repo")
		tinyEnv := []string{"RESTIC_REPOSITORY=" + tiny, "RESTIC_PASSWORD=" + pw}
		runCmd(t, tinyEnv, "restic", "init")
		runCmd(t, tinyEnv, "restic", "backup", tinyData)
		tinyPacks := dataPacks(t, tiny)
		if len(tinyPacks) != 1 {
			t.Fatalf("the tiny repository has %d data packs", len(tinyPacks))
		}
		flip(t, tinyPacks[0])
		for _, subset := range []string{"5%", "1M"} {
			rusticFinds(t, realRepo{"a damaged only data pack", tiny, creds}, subset, 5)
		}
		// Restoring the damaged data fails with both.
		for _, engine := range []string{"restic", "rustic"} {
			if _, err := restoreTree(t, openEngine(t, engine, flipped), latestSnapshot, filepath.Join(data, "big"), engine == "rustic"); err == nil {
				t.Errorf("%s restored damaged data without an error", engine)
			}
		}

		missing := damage(t, "a missing data pack", func(repo string) { mustOK(t, os.Remove(packs(repo)[1])) })
		both(t, missing, "")
		both(t, missing, "100%")

		index := damage(t, "a damaged index", func(repo string) {
			idx, _ := filepath.Glob(filepath.Join(repo, "index", "*"))
			mustOK(t, os.WriteFile(idx[0], []byte("not an index"), 0o600))
		})
		both(t, index, "")
	})

	t.Run("planted profiles never ran", func(t *testing.T) {
		for what, mark := range marks {
			if _, err := os.Stat(mark); err == nil {
				t.Errorf("the rustic.toml in the %s ran its hook", what)
			}
		}
		// Each planted profile is live: Rustic left to itself reads it.
		env := []string{"RUSTIC_REPOSITORY=local:" + local, "RUSTIC_PASSWORD=" + pw}
		home, _ := os.UserHomeDir()
		for _, what := range []string{"config folder", "/etc/rustic", "current folder"} {
			cmd := exec.Command("rustic", "--no-progress", "snapshots")
			cmd.Env = append(os.Environ(), env...)
			_ = cmd.Run()
			if _, err := os.Stat(marks[what]); err != nil {
				t.Errorf("the planted profile in the %s does not run on its own, so this test proves nothing", what)
			}
			switch what {
			case "config folder":
				_ = os.Remove(filepath.Join(home, ".config", "rustic", "rustic.toml"))
			case "/etc/rustic":
				_ = os.Remove("/etc/rustic/rustic.toml")
			}
		}
	})
}
