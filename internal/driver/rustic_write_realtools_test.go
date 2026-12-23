//go:build realtools

package driver

// Writes one repository with restic and Rustic in turn, through the same
// code a backup job runs, and has restic judge the result: it checks every
// byte and restores. As root in a throwaway container (see
// test/rustic_compare_realtools.sh). The repository is in a local folder,
// behind an rclone remote and behind S3.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	mrand "math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// addMeta gives the test data what makeData leaves out: hard links,
// extended attributes, ACLs, a sparse file, a FIFO, a socket and a name
// that is not UTF-8.
func addMeta(t *testing.T, dir string) {
	t.Helper()
	meta := filepath.Join(dir, "meta")
	writeData(t, filepath.Join(meta, "one"), []byte("linked\n"), 0o644)
	mustOK(t, os.Link(filepath.Join(meta, "one"), filepath.Join(meta, "two")))
	writeData(t, filepath.Join(meta, "xattr"), []byte("x\n"), 0o644)
	mustOK(t, unix.Setxattr(filepath.Join(meta, "xattr"), "user.diskyard", []byte("value\x00\xff"), 0))
	writeData(t, filepath.Join(meta, "acl"), []byte("acl\n"), 0o640)
	var acl bytes.Buffer
	mustOK(t, binary.Write(&acl, binary.LittleEndian, uint32(2)))
	for _, e := range []struct {
		tag, perm uint16
		id        uint32
	}{{1, 6, ^uint32(0)}, {2, 7, 1234}, {4, 4, ^uint32(0)}, {0x10, 7, ^uint32(0)}, {0x20, 0, ^uint32(0)}} {
		mustOK(t, binary.Write(&acl, binary.LittleEndian, e))
	}
	mustOK(t, unix.Setxattr(filepath.Join(meta, "acl"), "system.posix_acl_access", acl.Bytes(), 0))
	f, err := os.Create(filepath.Join(meta, "sparse"))
	mustOK(t, err)
	mustOK(t, f.Truncate(64<<20))
	_, err = f.WriteAt([]byte("end"), 64<<20-3)
	mustOK(t, err)
	mustOK(t, f.Close())
	mustOK(t, unix.Mkfifo(filepath.Join(meta, "fifo"), 0o600))
	l, err := net.Listen("unix", filepath.Join(meta, "socket"))
	mustOK(t, err)
	t.Cleanup(func() { _ = l.Close() })
	writeData(t, filepath.Join(meta, "latin1-\xe9"), []byte("not UTF-8\n"), 0o644)
}

// fullTree is readTree with extended attributes and hard links, without
// sockets: restic leaves those out, Rustic stores them.
func fullTree(t *testing.T, root string) fileTree {
	t.Helper()
	out := readTree(t, root)
	for rel, desc := range out {
		if strings.HasPrefix(desc, "S") {
			delete(out, rel)
			continue
		}
		p := filepath.Join(root, rel)
		buf := make([]byte, 4096)
		n, err := unix.Llistxattr(p, buf)
		mustOK(t, err)
		names := strings.Split(strings.TrimSuffix(string(buf[:n]), "\x00"), "\x00")
		sort.Strings(names)
		for _, name := range names {
			if name == "" {
				continue
			}
			val := make([]byte, 4096)
			k, err := unix.Lgetxattr(p, name, val)
			mustOK(t, err)
			desc += fmt.Sprintf(" %s=%x", name, val[:k])
		}
		var st unix.Stat_t
		mustOK(t, unix.Lstat(p, &st))
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			desc += fmt.Sprintf(" links=%d", st.Nlink)
		}
		out[rel] = desc
	}
	return out
}

// onSignal cancels a run once its log holds text.
type onSignal struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	text   string
	cancel context.CancelFunc
	hit    bool
}

func (w *onSignal) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if !w.hit && strings.Contains(w.buf.String(), w.text) {
		w.hit = true
		w.cancel()
	}
	return len(p), nil
}

func TestRealRusticWritesWhatResticReads(t *testing.T) {
	if os.Getenv("DISKYARD_RUSTIC_REALTOOLS") == "" {
		t.Skip("DISKYARD_RUSTIC_REALTOOLS is not set")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	marks := plantConfigs(t)
	root := t.TempDir()
	pw := "pw-" + hex.EncodeToString(randomBytes(t, 12))
	places := []realRepo{{"local", filepath.Join(root, "local", "nas"), domain.RepoCredentials{Password: pw}}}
	mustOK(t, os.MkdirAll(filepath.Join(root, "local"), 0o700))
	remote := filepath.Join(root, "remote")
	mustOK(t, os.MkdirAll(remote, 0o700))
	mustOK(t, os.MkdirAll(filepath.Dir(rcloneConfigPath), 0o755))
	mustOK(t, os.WriteFile(rcloneConfigPath, []byte("[nasremote]\ntype = alias\nremote = "+remote+"\n"), 0o600))
	t.Cleanup(func() { _ = os.Remove(rcloneConfigPath) })
	places = append(places, realRepo{"rclone", "rclone:nasremote:nas", domain.RepoCredentials{Password: pw}})
	s3 := filepath.Join(root, "s3")
	mustOK(t, os.MkdirAll(filepath.Join(s3, "bucket"), 0o700))
	addr, env := serveS3(t, s3)
	if addr == "" {
		t.Fatal("no S3")
	}
	places = append(places, realRepo{"s3", "s3:http://" + addr + "/bucket/nas", domain.RepoCredentials{Password: pw, Env: env}})
	onDisk := map[string]string{"local": filepath.Join(root, "local", "nas"), "rclone": filepath.Join(remote, "nas"), "s3": filepath.Join(s3, "bucket", "nas")}

	for _, rr := range places {
		t.Run(rr.name, func(t *testing.T) { writeInTurn(t, rr, onDisk[rr.name], pw) })
	}
	for what, mark := range marks {
		if _, err := os.Stat(mark); err == nil {
			t.Errorf("Rustic read the profile in the %s", what)
		}
	}
}

func writeInTurn(t *testing.T, rr realRepo, dir, pw string) {
	ctx := context.Background()
	data := filepath.Join(t.TempDir(), "data")
	makeData(t, data)
	addMeta(t, data)
	resticEnv := []string{"RESTIC_REPOSITORY=" + rr.repo, "RESTIC_PASSWORD=" + pw, "RCLONE_CONFIG=" + rcloneConfigPath}
	for k, v := range rr.creds.Env {
		resticEnv = append(resticEnv, k+"="+v)
	}
	restic := func(args ...string) string { t.Helper(); return runCmd(t, resticEnv, "restic", args...) }
	checkAll := func(when string) {
		t.Helper()
		if out := restic("check", "--read-data"); !strings.Contains(out, "no errors were found") {
			t.Fatalf("restic check after %s:\n%s", when, out)
		}
	}
	backup := func(ctx context.Context, engine, job string, change func(*domain.BackupRequest), logTo io.Writer) (domain.BackupResult, string, error) {
		t.Helper()
		req := domain.BackupRequest{JobID: job, Engine: engine, Repo: rr.repo, Creds: rr.creds, Paths: []string{data}}
		if change != nil {
			change(&req)
		}
		var log bytes.Buffer
		w := io.Writer(&log)
		if logTo != nil {
			w = io.MultiWriter(&log, logTo)
		}
		res, err := NewLinux().RunBackup(ctx, req, w)
		if strings.Contains(log.String()+res.Summary+fmt.Sprint(err), pw) {
			t.Fatal("the password shows")
		}
		return res, log.String(), err
	}
	must := func(engine, job string, change func(*domain.BackupRequest)) (domain.BackupResult, string) {
		t.Helper()
		res, log, err := backup(ctx, engine, job, change, nil)
		if err != nil {
			t.Fatalf("%s backup: %v\n%s", engine, err, log)
		}
		return res, log
	}
	newest := func(tag string) domain.BackupSnapshot {
		t.Helper()
		snaps, err := openEngine(t, "restic", rr).Snapshots(ctx)
		mustOK(t, err)
		for _, sn := range slices.Backward(snaps) {
			if slices.Contains(sn.Tags, tag) {
				return sn
			}
		}
		t.Fatalf("no snapshot tagged %s", tag)
		return domain.BackupSnapshot{}
	}
	count := func(tag string) int {
		t.Helper()
		snaps, err := openEngine(t, "restic", rr).Snapshots(ctx)
		mustOK(t, err)
		n := 0
		for _, sn := range snaps {
			if slices.Contains(sn.Tags, tag) {
				n++
			}
		}
		return n
	}
	// resticRestores restores a snapshot with restic and compares it with
	// the source, whose own folder Rustic stores without its metadata.
	resticRestores := func(id, when string) {
		t.Helper()
		to, err := os.MkdirTemp("", "write-restore-")
		mustOK(t, err)
		defer os.RemoveAll(to)
		restic("restore", id, "--target", to)
		if d := diffTrees(fullTree(t, data), fullTree(t, filepath.Join(to, data))); len(d) > 0 {
			t.Fatalf("restic's restore %s differs from the source (restic = source, rustic = restored):\n%s", when, strings.Join(d, "\n"))
		}
	}
	tag1, tag2 := backupJobTag("j1"), backupJobTag("j2")
	// The folder with a name that is not UTF-8 is listed alike.
	sameListing := func(id string) {
		t.Helper()
		var got [2][]snapshotEntry
		for i, engine := range []string{"restic", "rustic"} {
			r := openEngine(t, engine, rr)
			got[i] = collectEntries(t, func(f func(snapshotEntry) bool) error { return r.List(ctx, id, filepath.Join(data, "meta"), f) })
		}
		if len(got[0]) < 3 || fmt.Sprintf("%+v", got[0]) != fmt.Sprintf("%+v", got[1]) {
			t.Fatalf("listings differ:\nrestic %+v\nrustic %+v", got[0], got[1])
		}
	}

	// A place that holds no repository stays empty.
	mustOK(t, os.MkdirAll(dir, 0o700))
	if _, log, err := backup(ctx, "rustic", "j1", nil, nil); err == nil {
		t.Fatalf("a backup to an empty folder succeeded:\n%s", log)
	} else {
		t.Logf("no repository: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("the backup made %v in an empty folder", left)
	}
	if rr.name == "local" {
		// As the docs tell a person without restic to do it.
		none := filepath.Join(t.TempDir(), "none") // not the planted profile
		mustOK(t, os.WriteFile(none+".toml", nil, 0o600))
		runCmd(t, []string{"RUSTIC_PASSWORD=" + pw}, "rustic", "init", "-P", none, "-r", rr.repo)
	} else {
		restic("init")
	}

	// In turn, each reusing what the other stored.
	must("restic", "j1", nil)
	must("restic", "j2", nil)
	before := newest(tag1)
	res, log := must("rustic", "j1", nil)
	t.Logf("%s\n%s", res.Summary, log)
	sn := newest(tag1)
	if sn.ID == before.ID || sn.Hostname != before.Hostname || !slices.Equal(sn.Paths, before.Paths) || !slices.Equal(sn.Tags, before.Tags) {
		t.Fatalf("Rustic's snapshot %+v, restic's %+v", sn, before)
	}
	// Rustic counts symbolic links as changed and the socket as new; the
	// 200 MB of files it finds in the repository.
	added := -1
	if _, rest, ok := strings.Cut(log, " bytes, added "); ok {
		_, _ = fmt.Sscan(rest, &added)
	}
	if added < 0 || added > 100_000 {
		t.Fatalf("Rustic stored files again that restic had stored: %d bytes", added)
	}
	resticRestores(sn.ID, "of Rustic's first snapshot")
	sameListing(before.ID)
	sameListing(sn.ID)
	writeData(t, filepath.Join(data, "docs", "a.txt"), []byte("changed\n"), 0o600)
	writeData(t, filepath.Join(data, "big", "more.bin"), randomBytes(t, 60<<20), 0o644)
	must("rustic", "j1", nil)
	resticRestores(newest(tag1).ID, "of Rustic's second snapshot")
	if _, log := must("restic", "j1", nil); !strings.Contains(log, "Files:           0 new,     0 changed") {
		t.Fatalf("restic stored files again that Rustic had stored:\n%s", log)
	}
	checkAll("backups in turn")

	// Diskyard's restore of the whole folder, which Rustic stores as
	// root's with mode 0755.
	if rr.name == "local" {
		mustOK(t, os.Chown(data, 1000, 1001))
		mustOK(t, os.Chmod(data, 0o750|os.ModeSetgid))
		must("rustic", "private", nil)
		id := newest(backupJobTag("private")).ID
		for _, engine := range []string{"restic", "rustic"} {
			for _, p := range []string{data, ""} {
				to := t.TempDir()
				var log bytes.Buffer
				_, err := NewLinux().RestoreBackup(ctx, domain.BackupRestoreRequest{Repo: rr.repo, SnapshotID: id, Path: p, TargetDir: to, Engine: engine}, rr.creds, &log)
				if err != nil {
					t.Fatalf("restore of %q with %s: %v\n%s", p, engine, err, log.String())
				}
				at := filepath.Join(to, "*", filepath.Base(data))
				if p == "" {
					at = filepath.Join(to, "*", data)
				}
				found, _ := filepath.Glob(at)
				if len(found) != 1 {
					t.Fatalf("restore of %q with %s: %v", p, engine, found)
				}
				fi, err := os.Stat(found[0])
				mustOK(t, err)
				st := fi.Sys().(*syscall.Stat_t)
				if st.Uid != 1000 || st.Gid != 1001 || st.Mode&0o7777 != 0o2750 {
					t.Errorf("restore of %q with %s: the folder is %d:%d %o", p, engine, st.Uid, st.Gid, st.Mode&0o7777)
				}
				if d := diffTrees(fullTree(t, data), fullTree(t, found[0])); len(d) > 0 {
					t.Errorf("restore of %q with %s differs:\n%s", p, engine, strings.Join(d, "\n"))
				}
				mustOK(t, os.RemoveAll(found[0]))
			}
		}
	}

	// Sources: one inside another, and one that cannot be read in full.
	must("rustic", "nested", func(r *domain.BackupRequest) { r.Paths = []string{filepath.Join(data, "odd"), data} })
	resticRestores(newest(backupJobTag("nested")).ID, "of nested folders")

	if rr.name == "local" {
		t.Run("exclude patterns", func(t *testing.T) { sameExcludes(t, rr, restic) })
		t.Run("git ignore rules", func(t *testing.T) { ignoresNoGitRules(t, rr) })
	}

	// Retention keeps what restic keeps.
	old := filepath.Join(data, "docs")
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for i := range 40 {
		// Over New Year, where the two programs count weeks differently.
		restic("backup", "-q", "--tag", backupJobTag("ret"), "--time", at.AddDate(0, 0, -9*i).Format("2006-01-02 15:04:05"), old)
		if rr.name != "local" && i == 12 {
			break
		}
	}
	for _, k := range []retention{{Daily: 3}, {Weekly: 60}, {Daily: 7, Weekly: 4, Monthly: 6}, {Daily: 2, Monthly: 24}} {
		r := openEngine(t, "rustic", rr).(*rusticRepo)
		out, err := r.run(ctx, "snapshots", "snapshots", "--json")
		mustOK(t, err)
		all, err := decodeRusticSnapshots(out)
		mustOK(t, err)
		_, remove, err := snapshotsToForget(all, backupJobTag("ret"), k)
		mustOK(t, err)
		args := []string{"forget", "--dry-run", "--json", "--tag", backupJobTag("ret"), "--group-by", "host,tags"}
		for flag, n := range map[string]int{"--keep-daily": k.Daily, "--keep-weekly": k.Weekly, "--keep-monthly": k.Monthly} {
			if n > 0 {
				args = append(args, flag, fmt.Sprint(n))
			}
		}
		var groups []struct {
			Remove []struct{ ID string }
		}
		mustOK(t, json.Unmarshal([]byte(restic(args...)), &groups))
		var want []string
		for _, g := range groups {
			for _, s := range g.Remove {
				want = append(want, s.ID)
			}
		}
		slices.Sort(remove)
		slices.Sort(want)
		if !slices.Equal(remove, want) {
			t.Fatalf("%+v: Diskyard removes %v, restic %v", k, remove, want)
		}
		t.Logf("%+v: both remove %d", k, len(want))
	}

	// The first prune with Rustic: restic checks, only this job's snapshots
	// go, and the others still restore.
	others := count(tag2)
	res, log = must("rustic", "j1", func(r *domain.BackupRequest) { r.KeepDaily = 1 })
	if !res.Pruned || !res.PruneChecked || !strings.Contains(log, "Checking the repository with restic") {
		t.Fatalf("%+v\n%s", res, log)
	}
	if n := count(tag1); n != 1 || count(tag2) != others || count(backupJobTag("ret")) < 10 {
		t.Fatalf("%d snapshots of j1, %d of j2", n, count(tag2))
	}
	checkAll("Rustic's first prune")
	resticRestores(newest(tag1).ID, "after Rustic's first prune")

	// A prune with something to do: data only forgotten snapshots used.
	big := filepath.Join(data, "big", "gone.bin")
	for range 3 {
		writeData(t, big, randomBytes(t, 70<<20), 0o644)
		must("rustic", "j1", nil)
	}
	mustOK(t, os.Remove(big))
	passed := func(r *domain.BackupRequest) { r.KeepDaily, r.PruneChecked = 1, true }

	// Stopped in the middle of that prune.
	pctx, cancel := context.WithCancel(ctx)
	sig := &onSignal{text: "packs marked for deletion", cancel: cancel}
	_, log, err := backup(pctx, "rustic", "j1", passed, sig)
	cancel()
	if !errors.Is(err, context.Canceled) || !sig.hit || !strings.Contains(err.Error(), "prune") {
		t.Fatalf("a stopped prune: %v\n%s", err, log)
	}
	checkAll("a stopped prune")
	_, log = must("rustic", "j1", passed)
	t.Logf("prune:\n%s", log)
	checkAll("the prune after a stopped one")
	resticRestores(newest(tag1).ID, "after pruning")

	// A backup stopped midway.
	writeData(t, big, randomBytes(t, 300<<20), 0o644)
	n := count(tag1)
	bctx, cancel := context.WithCancel(ctx)
	sig = &onSignal{text: "starting to backup", cancel: cancel}
	_, log, err = backup(bctx, "rustic", "j1", nil, sig)
	cancel()
	if !errors.Is(err, context.Canceled) || count(tag1) != n {
		t.Fatalf("a stopped backup: %v, %d snapshots (was %d)\n%s", err, count(tag1), n, log)
	}
	checkAll("a stopped backup")
	must("rustic", "j1", nil)
	mustOK(t, os.Remove(big))

	// A restic that is not Diskyard's: its lock is seen and waited for.
	poll, wait := resticLockPoll, resticLockWait
	defer func() { resticLockPoll, resticLockWait = poll, wait }()
	resticLockPoll, resticLockWait = 200*time.Millisecond, 3*time.Second
	hold := exec.Command("sh", "-c", "sleep 600 | restic backup --stdin --tag held")
	hold.Env = append(os.Environ(), resticEnv...)
	hold.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	mustOK(t, hold.Start())
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if l, _ := os.ReadDir(filepath.Join(dir, "locks")); len(l) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restic took no lock")
		}
	}
	n = count(tag1)
	_, log, err = backup(ctx, "rustic", "j1", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "a restic process outside this run") || !strings.Contains(log, "Waiting for a restic process") || count(tag1) != n {
		t.Fatalf("a backup beside a running restic: %v\n%s", err, log)
	}
	t.Logf("%v", err)
	// Killed, it leaves its lock; restic unlock clears it at once here.
	_ = unix.Kill(-hold.Process.Pid, unix.SIGKILL)
	_ = hold.Wait()
	if l, _ := os.ReadDir(filepath.Join(dir, "locks")); len(l) == 0 {
		t.Fatal("the killed restic left no lock to clear")
	}
	must("rustic", "j1", nil)

	// Back to restic, which prunes what Rustic had marked; then to Rustic
	// again, whose prune finds those packs gone.
	res, _ = must("restic", "j1", func(r *domain.BackupRequest) { r.KeepDaily = 1 })
	if !res.Pruned || count(tag1) != 1 {
		t.Fatalf("%+v, %d snapshots", res, count(tag1))
	}
	checkAll("restic's prune")
	resticRestores(newest(tag1).ID, "after restic's prune")
	_, log = must("rustic", "j1", func(r *domain.BackupRequest) { r.KeepDaily = 1 })
	t.Logf("pruning after restic pruned: again=%v", strings.Contains(log, "pruning again"))
	checkAll("the last prune")
	resticRestores(newest(tag1).ID, "at the end")

	// What takes days or a large repository otherwise: Rustic rewrites half
	// empty packs and deletes marked ones, also after restic has pruned
	// them away, and stopped in the middle. Only the waiting times differ
	// from a job's prune.
	saved := rusticPruneArgs
	defer func() { rusticPruneArgs = saved }()
	rusticPruneArgs = []string{"--keep-marked", "0s", "--keep-pack", "0s", "--max-unused", "0%", "--max-repack", "100%", "--no-resize"}
	half := filepath.Join(data, "half")
	for i := range 120 {
		writeData(t, filepath.Join(half, fmt.Sprint(i)), randomBytes(t, 1<<20+i), 0o644)
	}
	must("rustic", "j1", nil)
	for i := 0; i < 120; i += 2 {
		mustOK(t, os.Remove(filepath.Join(half, fmt.Sprint(i))))
	}
	mustOK(t, os.Remove(filepath.Join(data, "big", "more.bin")))
	pctx, cancel = context.WithCancel(ctx)
	sig = &onSignal{text: "packs marked for deletion", cancel: cancel}
	_, log, err = backup(pctx, "rustic", "j1", passed, sig)
	cancel()
	if !errors.Is(err, context.Canceled) || !sig.hit {
		t.Fatalf("a stopped repack: %v\n%s", err, log)
	}
	checkAll("a stopped repack")
	_, log = must("rustic", "j1", passed)
	if m := regexp.MustCompile(`to repack: +([0-9]+) packs`).FindStringSubmatch(log); m == nil || m[1] == "0" {
		t.Fatalf("nothing was rewritten:\n%s", log)
	}
	checkAll("a repack")
	restic("prune", "--max-unused", "0") // deletes what Rustic has marked
	_, log = must("rustic", "j1", passed)
	t.Logf("deleting marked packs restic had deleted: pruned again=%v\n%s", strings.Contains(log, "pruning again"), log)
	checkAll("deleting marked packs")
	must("rustic", "j1", passed)
	checkAll("the prune after that")
	resticRestores(newest(tag1).ID, "after Rustic rewrote packs")

	// Sources Rustic cannot store as restic does are refused.
	if rr.name == "local" {
		_, _, err := backup(ctx, "rustic", "j1", func(r *domain.BackupRequest) { r.Paths = append(r.Paths, data+"-gone") }, nil)
		if err == nil {
			t.Fatal("a missing folder was passed over")
		}
		link := data + "-link"
		mustOK(t, os.Symlink(data, link))
		if _, _, err := backup(ctx, "rustic", "j1", func(r *domain.BackupRequest) { r.Paths = []string{link} }, nil); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("a folder behind a link: %v", err)
		}
	}
}

// sameExcludes backs a tree of odd names up with both programs and the same
// exclude patterns, fixed and random ones, and compares what is stored.
func sameExcludes(t *testing.T, rr realRepo, restic func(...string) string) {
	ctx := context.Background()
	rnd := mrand.New(mrand.NewSource(time.Now().UnixNano()))
	src := filepath.Join(t.TempDir(), "x")
	names := []string{"a", "b", "ab", "a b", "a.tmp", "b.TMP", "c.log", "{a,b}", "a,b", "[a]", "a]", "!a", "#a", "a ", "a\\", "-a", "ä", "aä.tmp", "*", "a*b", "**", "\xe9", "caf\xe9.tmp", "nbsp\u00a0", "~$x.doc", "cache", "x-1", "x-2", "x-9"}
	var paths []string
	for _, d := range []string{"", "a", "cache", "a/cache", "{a,b}/a", "ä/x-1/a"} {
		for _, n := range names {
			p := filepath.Join(src, d, n)
			if fi, err := os.Stat(p); err == nil && fi.IsDir() {
				continue
			}
			if slices.Contains([]string{"a", "cache", "{a,b}", "ä"}, n) && d == "" || d == "a" && n == "cache" || d == "{a,b}" && n == "a" || strings.HasPrefix("ä/x-1/a", d+"/") && strings.Contains(d, "ä") {
				p = filepath.Join(p, "in")
			}
			writeData(t, p, []byte(p), 0o644)
			paths = append(paths, p)
		}
	}
	patterns := [][]string{
		{"*.tmp"}, {"a/*"}, {"cache/**"}, {"**/cache/a"}, {src + "/a"}, {src + "/*/cache"}, {src + "/**/x-[1-2]"}, {"{a,b}"}, {"a,b"}, {`\*`}, {`\[a]`}, {"a "},
		{"nbsp\u00a0"}, {"a**b"}, {"#a"}, {`\!a`}, {"~$*"}, {"[ä*]*"}, {"-a"}, {`a\\`}, {"a/cache/"}, {"./cache"}, {"/a"}, {"x-[!-3]"}, {"caf*"}, {"**/cache/**"}, {src + "/cache/**"}, {"a/**/x-1"}, {src + "/**/cache"},
		{"?*.tmp"}, {"*?.log"}, {"[^.a-cTtx0]*"}, {"x-[^1]*"}, {"x*[^2]"}, {"../a"}, {"a/.."}, {src + "/**/a/**/in"}, {src + "/**/cache/**/a"}, {src + "/**/a/**"}, {src + "/**/x-1/**/a/**"},
	}
	atoms := []string{"a", "b", "*", "*a", "a*", "**", "**", "**", ".tmp", "[a-c]", "[ab]*", `\*`, "{a,b}", "x-[0-5]", "ä", " ", ",", "cache", "#", `\\`, "in", "!", "]", "?*", "*?", "[^.a-cTtx0]*", "a*[^b]", ".."}
	for len(patterns) < 140 {
		var parts []string
		for range 1 + rnd.Intn(3) {
			p := atoms[rnd.Intn(len(atoms))]
			if rnd.Intn(2) == 0 {
				p += atoms[rnd.Intn(len(atoms))]
			}
			parts = append(parts, p)
		}
		p := strings.Join(parts, "/")
		switch rnd.Intn(4) {
		case 0:
			p = src + "/" + p
		case 1:
			p = src + "/**/" + p
		}
		if domain.ValidateRusticExcludes([]string{p}, []string{src}) == nil {
			patterns = append(patterns, []string{p})
		}
	}
	for i, x := range patterns {
		if i%7 == 6 {
			x = append(slices.Clone(x), patterns[i-1]...)
		}
		var got [2]map[string]bool
		for k, engine := range []string{"restic", "rustic"} {
			r := openEngine(t, engine, rr)
			tag := fmt.Sprintf("x%d-%s", i, engine)
			var log bytes.Buffer
			if _, err := r.Backup(ctx, tag, []string{src}, x, &log); err != nil {
				t.Fatalf("%q with %s: %v\n%s", x, engine, err, log.String())
			}
			snaps, err := r.Snapshots(ctx)
			mustOK(t, err)
			id := ""
			for _, sn := range snaps {
				if slices.Contains(sn.Tags, tag) {
					id = sn.ID
				}
			}
			got[k] = map[string]bool{}
			// Listed by restic: Rustic cannot list a name that is not UTF-8.
			mustOK(t, openEngine(t, "restic", rr).Walk(ctx, id, func(e snapshotEntry) bool {
				if strings.HasPrefix(e.Path, src+"/") {
					got[k][e.Path] = true
				}
				return true
			}))
		}
		// Everything below the source left out: Rustic then has no source
		// folder either, which is no difference in what is backed up.
		if !maps.Equal(got[0], got[1]) {
			t.Errorf("%q:\nrestic %v\nrustic %v", x, slices.Sorted(maps.Keys(got[0])), slices.Sorted(maps.Keys(got[1])))
		}
		for _, p := range paths {
			want := !slices.ContainsFunc(x, func(x string) bool { return domain.ResticExcludeMatches(x, p) })
			if got[0][p] != want {
				// Names that are not UTF-8 are listed with a stand-in.
				if !strings.Contains(p, "\xe9") {
					t.Errorf("%q on %q: Diskyard thinks kept=%v, restic %v", x, p, want, got[0][p])
				}
			}
		}
	}
	t.Logf("%d patterns over %d files: the same as restic", len(patterns), len(paths))
	ids := []string{}
	for i := range patterns {
		ids = append(ids, "--tag", fmt.Sprintf("x%d-restic", i), "--tag", fmt.Sprintf("x%d-rustic", i))
	}
	restic(append([]string{"forget", "--unsafe-allow-remove-all"}, ids...)...)
}

// ignoresNoGitRules: Rustic's walker can read git's ignore files, and a
// file one names would be missing from the backup. Diskyard asks for none
// of that, so Rustic must store what restic does: a source that is a git
// working tree with .gitignore files, .git/info/exclude and an .ignore
// file, with a global ignore file and core.excludesFile in the HOME
// Diskyard gives Rustic.
func ignoresNoGitRules(t *testing.T, rr realRepo) {
	ctx := context.Background()
	home := ""
	for _, kv := range backupToolBaseEnv() {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v
		}
	}
	if home == "" {
		t.Fatal("Diskyard gives Rustic no HOME")
	}
	plant := func(p, text string) {
		t.Helper()
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s is already there", p)
		}
		writeData(t, p, []byte(text), 0o644)
		t.Cleanup(func() { _ = os.Remove(p) })
	}
	global := filepath.Join(t.TempDir(), "excludes")
	writeData(t, global, []byte("coreexcl*\n"), 0o644)
	plant(filepath.Join(home, ".config", "git", "ignore"), "globalign*\n")
	plant(filepath.Join(home, ".gitconfig"), "[core]\n\texcludesFile = "+global+"\n")

	top := filepath.Join(t.TempDir(), "top")
	src := filepath.Join(top, "repo")
	writeData(t, filepath.Join(top, ".gitignore"), []byte("parentign*\n"), 0o644)
	writeData(t, filepath.Join(src, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	writeData(t, filepath.Join(src, ".git", "info", "exclude"), []byte("infoexcl*\n"), 0o644)
	writeData(t, filepath.Join(src, ".gitignore"), []byte("gitign*\n/build/\n"), 0o644)
	writeData(t, filepath.Join(src, ".ignore"), []byte("ignfile*\n"), 0o644)
	writeData(t, filepath.Join(src, "sub", ".gitignore"), []byte("*\n"), 0o644)
	var want []string
	for _, d := range []string{"", "sub", "build", "deep/er"} {
		for _, n := range []string{"globalign.txt", "coreexcl.txt", "infoexcl.txt", "gitign.txt", "ignfile.txt", "parentign.txt", "plain.txt", ".hidden"} {
			p := filepath.Join(src, d, n)
			writeData(t, p, []byte(p), 0o644)
			want = append(want, p)
		}
	}
	var got [2]map[string]bool
	for k, engine := range []string{"restic", "rustic"} {
		r := openEngine(t, engine, rr)
		tag := "gitignore-" + engine
		var log bytes.Buffer
		if _, err := r.Backup(ctx, tag, []string{src}, nil, &log); err != nil {
			t.Fatalf("%s: %v\n%s", engine, err, log.String())
		}
		snaps, err := r.Snapshots(ctx)
		mustOK(t, err)
		id := ""
		for _, sn := range snaps {
			if slices.Contains(sn.Tags, tag) {
				id = sn.ID
			}
		}
		got[k] = map[string]bool{}
		mustOK(t, openEngine(t, "restic", rr).Walk(ctx, id, func(e snapshotEntry) bool {
			if strings.HasPrefix(e.Path, src+"/") {
				got[k][e.Path] = true
			}
			return true
		}))
	}
	for _, p := range want {
		if !got[0][p] {
			t.Errorf("restic left out %s", p)
		}
	}
	if !maps.Equal(got[0], got[1]) {
		for p := range got[0] {
			if !got[1][p] {
				t.Errorf("Rustic left out %s, which restic backed up", p)
			}
		}
		for p := range got[1] {
			if !got[0][p] {
				t.Errorf("Rustic backed up %s, which restic did not", p)
			}
		}
	}
	t.Logf("%d items, git ignore rules in place: the same as restic", len(got[0]))
}
