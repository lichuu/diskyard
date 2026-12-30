//go:build linux

package driver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// newAccessFixture builds an empty /proc and /sys tree with just enough
// readable structure that "clear" means no evidence, not missing
// evidence. Real device numbers are filled in by writeCoverMountinfo.
func newAccessFixture(t *testing.T) (proc, sys string) {
	t.Helper()
	proc, sys = t.TempDir(), t.TempDir()
	for _, d := range []string{proc + "/self", sys + "/block"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(proc+"/swaps", []byte("Filename\tType\tSize\tUsed\tPriority\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return
}

func deviceString(dir string) string {
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		panic(err)
	}
	return fmt.Sprintf("%d:%d", unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev)))
}

func writeMountinfo(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o644); err != nil {
		t.Fatal(err)
	}
}

// coverMountinfo declares only the real filesystem of dir, mounted at
// "/", so every other line a test appends is a deliberate alias.
func coverMountinfo(t *testing.T, proc, dir string) {
	t.Helper()
	writeMountinfo(t, proc+"/self/mountinfo", coverLine(dir))
}

func coverLine(dir string) string {
	return "1 0 " + deviceString(dir) + " / / rw,relatime - ext4 /dev/sdb1 rw\n"
}

func fakePid(t *testing.T, proc, pid string, files map[string]string, links map[string]string) {
	t.Helper()
	base := filepath.Join(proc, pid)
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		full := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range links {
		full := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			t.Fatal(err)
		}
	}
}

func mapLineFor(path string) string {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		panic(err)
	}
	return fmt.Sprintf("55d530000000-55d530001000 r-xp 00000000 %02x:%02x %d %s\n", unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev)), st.Ino, path)
}

func stubRun(results map[string]string) func(context.Context, string, ...string) ([]byte, error) {
	return func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if out, ok := results[name]; ok {
			return []byte(out), nil
		}
		return nil, fmt.Errorf("%s: command not found", name)
	}
}

func findItem(items []AccessItem, kind string) []AccessItem {
	var out []AccessItem
	for _, i := range items {
		if i.Kind == kind {
			out = append(out, i)
		}
	}
	return out
}

func requireItem(t *testing.T, cat AccessCategory, kind, wantSubstr string) AccessItem {
	t.Helper()
	for _, i := range findItem(cat.Items, kind) {
		blob := fmt.Sprintf("%v", i)
		if strings.Contains(blob, wantSubstr) {
			return i
		}
	}
	t.Fatalf("no %s item containing %q in %+v", kind, wantSubstr, cat.Items)
	return AccessItem{}
}

func TestAccessProcesses(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	if err := os.Mkdir(target+"/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{target + "/data.bin", target + "/sub/nested.bin", target + "/app  file.bin"} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A path outside the target that is the same inode: only a device
	// and inode match can tie it back, which is what a bind mount or a
	// container namespace shows.
	alias := t.TempDir() + "/alias.bin"
	if err := os.Link(target+"/data.bin", alias); err != nil {
		t.Fatal(err)
	}
	coverMountinfo(t, proc, target)
	fakePid(t, proc, "4242",
		map[string]string{
			"cmdline": "holder\x00--running\x00",
			"maps":    mapLineFor(target+"/app  file.bin") + "7fff00000000-7fff00001000 r--p 00000000 00:00 0 [vvar]\n",
		},
		map[string]string{
			"fd/3": target + "/data.bin",
			"fd/4": target + "/sub/nested.bin",
			"fd/5": alias,
			"fd/6": "/etc/hostname",
			"cwd":  target + "/sub",
			"root": "/",
		})
	r := testObserver(proc, sys, nil).Check(t, target)
	if r.Processes.Status != AccessInUse {
		t.Fatalf("processes: %+v", r.Processes)
	}
	if got := len(findItem(r.Processes.Items, "process_open")); got != 3 {
		t.Fatalf("want 3 open items, got %d: %+v", got, r.Processes.Items)
	}
	requireItem(t, r.Processes, "process_open", alias)
	requireItem(t, r.Processes, "process_open", target+"/sub/nested.bin")
	requireItem(t, r.Processes, "process_cwd", target+"/sub")
	requireItem(t, r.Processes, "process_map", target+"/app  file.bin")
	for _, i := range r.Processes.Items {
		if i.PID != 4242 || i.Command != "holder --running" {
			t.Fatalf("missing pid/command: %+v", i)
		}
	}
	if r.Mounts.Status != AccessClear || r.Block.Status != AccessClear {
		t.Fatalf("expected mount and block categories clear: %+v", r)
	}
	if r.Samba.Status != AccessUnknown {
		t.Fatalf("samba with no runner must be unknown, got %+v", r.Samba)
	}
	if r.NFS.Status != AccessClear {
		t.Fatalf("no kernel nfsd table is a real absence of exports, got %+v", r.NFS)
	}
	if r.Exclusive {
		t.Fatal("must not be exclusive")
	}
}

func (o AccessObserver) Check(t *testing.T, dirs ...string) *AccessReport {
	t.Helper()
	r, err := o.CheckExclusiveAccess(context.Background(), dirs)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testObserver(proc, sys string, run func(context.Context, string, ...string) ([]byte, error)) AccessObserver {
	return AccessObserver{ProcRoot: proc, SysRoot: sys, Run: run}
}

func TestAccessDeletedOpen(t *testing.T) {
	target := t.TempDir()
	f := target + "/gone.bin"
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(f)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	r := NewAccessObserver().Check(t, target)
	item := requireItem(t, r.Processes, "process_deleted", target)
	if item.PID != os.Getpid() {
		t.Fatalf("want self, got %+v", item)
	}
}

func TestAccessStoppedProcess(t *testing.T) {
	target := t.TempDir()
	f := target + "/held.bin"
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "exec 3< "+f+"; sleep 120")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	fd3 := fmt.Sprintf("/proc/%d/fd/3", cmd.Process.Pid)
	deadline := time.Now().Add(10 * time.Second)
	for { // stop the holder only after it really holds the file
		// By name: until it runs sh, the child still has this process's fds.
		if held, _ := os.Readlink(fd3); held == f {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("holder never opened the file")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		r := NewAccessObserver().Check(t, target)
		if r.Processes.Status == AccessInUse {
			item := requireItem(t, r.Processes, "process_open", f)
			if item.PID != cmd.Process.Pid {
				t.Fatalf("want pid %d, got %+v", cmd.Process.Pid, item)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stopped process was never found: %+v", r.Processes)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestAccessUnreadableProcMeansUnknown(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	coverMountinfo(t, proc, target)
	fakePid(t, proc, "902", map[string]string{"cmdline": "locked\n"}, nil)
	fdDir := proc + "/902/fd"
	if err := os.Mkdir(fdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fdDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(fdDir, 0o755) })
	r := testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})).Check(t, target)
	if r.Processes.Status != AccessUnknown || !strings.Contains(r.Processes.Reason, "pid 902") {
		t.Fatalf("want unknown about pid 902, got %+v", r.Processes)
	}
	if r.Exclusive {
		t.Fatal("cannot tell must not be exclusive")
	}
}

func TestAccessZombieIgnored(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	coverMountinfo(t, proc, target)
	dev := deviceString(target)
	// A reaped child still in /proc has no fds and its mountinfo reads
	// as EINVAL on Linux; a stale mount of theirs must not keep the
	// directory claimed.
	fakePid(t, proc, "902", map[string]string{"cmdline": "worker\n", "stat": "902 (worker) Z 1 902 0 0 -1 0 1 0 0 0 0 0 0 0 20 0 0 0\n"}, nil)
	writeMountinfo(t, proc+"/902/mountinfo", "1 0 "+dev+" / / rw - ext4 /dev/sdb1 rw\n", "2 1 "+dev+" "+target+" /tmp/ghost rw - ext4 /dev/sdb1 rw\n")
	r := testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})).Check(t, target)
	if !r.Exclusive {
		t.Fatalf("zombie must not keep the directory claimed: %+v", *r)
	}
	// Control: the same mount from a live process is still found.
	proc2, sys2 := newAccessFixture(t)
	coverMountinfo(t, proc2, target)
	fakePid(t, proc2, "902", map[string]string{"cmdline": "worker\n", "stat": "902 (worker) S 1 902 0 0 -1 0 1 0 0 0 0 0 0 0 20 0 0 0\n"}, nil)
	writeMountinfo(t, proc2+"/902/mountinfo", "1 0 "+dev+" / / rw - ext4 /dev/sdb1 rw\n", "2 1 "+dev+" "+target+" /tmp/ghost rw - ext4 /dev/sdb1 rw\n")
	if r2 := testObserver(proc2, sys2, stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})).Check(t, target); r2.Exclusive {
		t.Fatal("live process mount must still be reported")
	}
	// A process whose first thread has ended shows the same zombie, and has
	// its mounts and files as long as another thread goes on.
	proc3, sys3 := newAccessFixture(t)
	coverMountinfo(t, proc3, target)
	zombie := "902 (worker) Z 1 902 0 0 -1 0 1 0 0 0 0 0 0 0 20 0 0 0\n"
	fakePid(t, proc3, "902", map[string]string{"cmdline": "", "stat": zombie}, nil)
	fakePid(t, proc3, "902/task/902", map[string]string{"cmdline": "", "stat": zombie}, nil)
	fakePid(t, proc3, "902/task/907", map[string]string{"cmdline": "worker\x00", "stat": "907 (a) b) S 1 902 0 0 -1 0 1 0 0 0 0 0 0 0 20 0 0 0\n"},
		map[string]string{"fd/3": target, "cwd": "/", "root": "/"})
	writeMountinfo(t, proc3+"/902/task/907/mountinfo", "1 0 "+dev+" / / rw - ext4 /dev/sdb1 rw\n", "2 1 "+dev+" "+target+" /tmp/ghost rw - ext4 /dev/sdb1 rw\n")
	r3 := testObserver(proc3, sys3, stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})).Check(t, target)
	if it := requireItem(t, r3.Mounts, "container_mount", ""); it.PID != 902 || it.Command != "worker" {
		t.Errorf("mount of a process without its first thread: %+v", it)
	}
	if it := requireItem(t, r3.Processes, "process_open", target); it.PID != 902 {
		t.Errorf("file of a process without its first thread: %+v", it)
	}
}

func TestAccessOtherMounts(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	if err := os.Mkdir(target+"/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	coverMountinfo(t, proc, target)
	dev := deviceString(target)
	writeMountinfo(t, proc+"/self/mountinfo", coverLine(target),
		"2 1 "+dev+" "+target+"/sub /data/alias rw,relatime - ext4 /dev/sdb1 rw\n",
		"3 1 0:9 / /pool/merged rw,relatime - fuse.mergerfs "+strings.TrimPrefix(target, "/")+":srv/other rw\n",
		"4 1 "+dev+" /elsewhere /data/other rw,relatime - ext4 /dev/sdb1 rw\n")
	fakePid(t, proc, "901", map[string]string{"cmdline": "containerd-shim\n"}, nil)
	writeMountinfo(t, proc+"/901/mountinfo", "1 0 "+dev+" "+target+" /mnt/import rw,relatime - ext4 /dev/sdb1 rw\n", "5 1 "+dev+" "+target+" /inside rw,relatime - ext4 /dev/sdb1 rw\n")
	r := testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})).Check(t, target)
	if r.Mounts.Status != AccessInUse {
		t.Fatalf("mounts: %+v", r.Mounts)
	}
	requireItem(t, r.Mounts, "bind_mount", "/data/alias")
	requireItem(t, r.Mounts, "mergerfs_view", "/pool/merged")
	c := requireItem(t, r.Mounts, "container_mount", "/inside")
	if c.PID != 901 || !strings.Contains(c.Command, "containerd-shim") {
		t.Fatalf("container item: %+v", c)
	}
	for _, i := range r.Mounts.Items {
		if i.MountPoint == "/" || i.MountPoint == target || i.MountPoint == "/data/other" {
			t.Fatalf("target's own mount and unrelated mounts must not be listed: %+v", i)
		}
	}
}

func TestAccessLoopAndSwap(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	if err := os.MkdirAll(sys+"/block/loop7/loop", 0o755); err != nil {
		t.Fatal(err)
	}
	img := target + "/disk.img"
	if err := os.WriteFile(img, []byte("i"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sys+"/block/loop7/loop/backing_file", []byte(img+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sys+"/block/loop2/loop", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sys+"/block/loop2/loop/backing_file", []byte("/boot/bzmodules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sw := target + "/swapfile"
	if err := os.WriteFile(proc+"/swaps", []byte("Filename\tType\tSize\tUsed\tPriority\n"+sw+"\tfile\t65528\t0\t-2\n/dev/sda3\tpartition\t2097148\t0\t-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	coverMountinfo(t, proc, target)
	r := testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})).Check(t, target)
	if r.Block.Status != AccessInUse {
		t.Fatalf("block: %+v", r.Block)
	}
	requireItem(t, r.Block, "loop_backed", "/dev/loop7")
	requireItem(t, r.Block, "swap_file", sw)
	if len(findItem(r.Block.Items, "loop_backed")) != 1 {
		t.Fatalf("unrelated loop listed: %+v", r.Block.Items)
	}
}

const sambaSharesFixture = `[global]
	workgroup = NAS
[media]
	path = ` + "%s" + `
[beyond]
	path = /pool/merged/media
[far]
	path = /srv/somewhere-else
`

// Sessions, tcons and open_files use the shape captured from a live
// Samba 4.22 smbstatus -j (open_files keyed by full path with
// service_path, filename and fileid). The client address is invented.
const smbstatusFixture = `{"timestamp": "2026-12-14T04:17:57+0000", "version": "4.22.11-Debian-4.22.11+dfsg-0+deb13u2", "smb_conf": "/etc/samba/smb.conf",
 "sessions": {"2725855531": {"session_id": "2725855531", "server_id": {"pid": "1604", "task_id": "0", "vnn": "4294967295", "unique_id": "2913010673044474373"}, "uid": 1000, "gid": 1000, "username": "dan", "remote_machine": "10.57.0.9", "hostname": "ipv4:10.57.0.9:39300", "session_dialect": "SMB3_11"}},
 "tcons": {"2649714192": {"service": "MEDIA", "tcon_id": "2649714192", "session_id": "2725855531", "machine": "10.57.0.9"}, "2649714193": {"service": "IPC$", "tcon_id": "2649714193", "session_id": "2725855531", "machine": "10.57.0.9"}},
 "open_files": {"%s/movie.mkv": {"service_path": "%s", "filename": "movie.mkv", "fileid": {"devid": 91, "inode": 22091698, "extid": 0}, "opens": {"1604/5": {"uid": 1000, "share_file_id": "5", "access_mask": {"text": "R"}}}}}}`

func TestAccessSamba(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	shares := strings.ReplaceAll(sambaSharesFixture, "%s", target+"/exported")
	smb := strings.ReplaceAll(smbstatusFixture, "%s", target+"/exported")
	writeMountinfo(t, proc+"/self/mountinfo", coverLine(target), "3 1 0:9 / /pool/merged rw,relatime - fuse.mergerfs "+strings.TrimPrefix(target, "/")+":srv/other rw\n")

	r := testObserver(proc, sys, stubRun(map[string]string{"testparm": shares, "smbstatus": smb, "exportfs": ""})).Check(t, target)
	if r.Samba.Status != AccessInUse {
		t.Fatalf("samba: %+v", r.Samba)
	}
	s := requireItem(t, r.Samba, "smb_session", "media")
	if s.Client != "10.57.0.9" {
		t.Fatalf("session client: %+v", s)
	}
	requireItem(t, r.Samba, "smb_open_file", target+"/exported/movie.mkv")

	r = testObserver(proc, sys, stubRun(map[string]string{"testparm": shares, "exportfs": ""})).Check(t, target)
	if r.Samba.Status != AccessUnknown || !strings.Contains(r.Samba.Reason, "smbstatus") {
		t.Fatalf("no json support must be cannot tell: %+v", r.Samba)
	}

	r = testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\nworkgroup = X\n", "exportfs": ""})).Check(t, target)
	if r.Samba.Status != AccessClear {
		t.Fatalf("no shares must be clear: %+v", r.Samba)
	}
}

func TestAccessSambaUnparsable(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	run := stubRun(map[string]string{"testparm": "[media]\npath = " + target + "\n", "smbstatus": "session-usage-...", "exportfs": ""})
	r := testObserver(proc, sys, run).Check(t, target)
	if r.Samba.Status != AccessUnknown || !strings.Contains(r.Samba.Reason, "unparsable") {
		t.Fatalf("want cannot tell, got %+v", r.Samba)
	}
}

// Samba always lists sessions and connections, also when they are empty. A
// reply without them, or with something else in their place, was not
// understood. Shapes "never connected" and "nobody" are real replies of Samba
// 4.17 and 4.22.
func TestAccessSambaReplyNotUnderstood(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	for name, c := range map[string]struct {
		reply string
		want  AccessStatus
	}{
		"never connected":        {`{"version": "4.22.11", "sessions": {}, "tcons": {}}`, AccessClear},
		"nobody":                 {`{"version": "4.22.11", "sessions": {}, "tcons": {}, "open_files": {}}`, AccessClear},
		"null":                   {`null`, AccessUnknown},
		"empty":                  {`{}`, AccessUnknown},
		"no connections":         {`{"sessions": {}}`, AccessUnknown},
		"no sessions":            {`{"tcons": {}}`, AccessUnknown},
		"connections as a list":  {`{"sessions": {}, "tcons": [{"service": "media"}]}`, AccessUnknown},
		"connections are null":   {`{"sessions": {}, "tcons": null}`, AccessUnknown},
		"open files as a list":   {`{"sessions": {}, "tcons": {}, "open_files": []}`, AccessUnknown},
		"open file is no object": {`{"sessions": {}, "tcons": {}, "open_files": {"/x": 1}}`, AccessUnknown},
		"locks as a list":        {`{"sessions": {}, "tcons": {}, "locks": []}`, AccessUnknown},
	} {
		run := stubRun(map[string]string{"testparm": "[media]\npath = " + target + "\n", "smbstatus": c.reply, "exportfs": ""})
		if r := testObserver(proc, sys, run).Check(t, target); r.Samba.Status != c.want {
			t.Errorf("%s: %+v, want %s", name, r.Samba, c.want)
		}
	}
}

// exportfs and the kernel table shapes are taken from a live Samba/NFS
// server; the paths and addresses are invented.
const exportfsFixture = `exportfs: No host name given with /srv/pool/far (ro,async), suggest *(ro,async) to avoid warning
/srv/pool/far  10.57.0.4(async,wdelay,no_subtree_check,sec=sys,ro)
` + "%s" + `  10.57.0.24(async,wdelay,no_subtree_check,sec=sys,rw)
`

const kernelExportsFixture = `# Version 1.1
# Path Client(Flags) # IPs
` + "%s" + `	*,10.57.0.24(rw,async,wdelay,no_subtree_check,sec=1)
`

const nfsdInfoFixture = `clientid: 0x134117776b1c7731
address: "10.57.0.4:877"
status: confirmed
seconds from last renew: 1
name: "Linux NFSv4.2 client-host"
minor version: 2
`

// The kernel lists every state a client holds in one file, one line per
// state ("- 0x…: { type: open, … }"), a shape captured live from a
// kernel 6.18 nfsd and read unchanged in the v5.15 through v6.12
// sources — not a directory of per-state files. State ids,
// superblock and file names are invented.
const nfsdStatesFixture = `- 0x0000000131771c6b7717411315550000: { type: open, access: rw, deny: --, superblock: "00:33:12103423999599466", filename: "stage/night-shift.mkv", owner: "open id:\x00\x00\x00A\x00\x00\x00\x00\x00\x00\x00C\x00\x134\xb2\xd4/\x17\xda" }
- 0x0000000131771c6b7717411315550001: { type: lock, superblock: "00:33:12103423999599466", filename: "stage/night-shift.mkv", owner: "lock owner:\x00\x00\x00A\x00\x00\x00\x00\x00\x00\x00C" }
`

func nfsFixture(t *testing.T) (proc, sys, target string, run func(context.Context, string, ...string) ([]byte, error)) {
	t.Helper()
	proc, sys = newAccessFixture(t)
	target = t.TempDir()
	coverMountinfo(t, proc, target)
	run = stubRun(map[string]string{"testparm": "[global]\n", "exportfs": strings.ReplaceAll(exportfsFixture, "%s", target)})
	return
}

func TestAccessNFSServerState(t *testing.T) {
	proc, sys, target, run := nfsFixture(t)
	must := func(p, c string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must(proc+"/fs/nfsd/exports", strings.ReplaceAll(kernelExportsFixture, "%s", target))
	must(proc+"/fs/nfsd/versions", "+3 +4 -4.0 +4.1 +4.2\n")
	must(proc+"/fs/nfsd/clients/2/info", nfsdInfoFixture)
	must(proc+"/fs/nfsd/clients/2/states", nfsdStatesFixture)
	r := testObserver(proc, sys, run).Check(t, target)
	if r.NFS.Status != AccessInUse {
		t.Fatalf("nfs: %+v", r.NFS)
	}
	requireItem(t, r.NFS, "nfs_client", "10.57.0.4")
	requireItem(t, r.NFS, "nfs_client", "holds 2")
	requireItem(t, r.NFS, "nfs_export", target)
	requireItem(t, r.NFS, "nfs_export", "10.57.0.24")

	// An idle mount holds no state: the states file is empty. With
	// NFSv3 enabled nothing can be proven anyway.
	must(proc+"/fs/nfsd/clients/2/states", "")
	r = testObserver(proc, sys, run).Check(t, target)
	if r.NFS.Status != AccessUnknown || !strings.Contains(r.NFS.Reason, "NFSv3") {
		t.Fatalf("want cannot-prove for v3, got %+v", r.NFS)
	}

	// Even v4-only: an export that is still published is never clear.
	must(proc+"/fs/nfsd/versions", "-3 +4 -4.0 +4.1 +4.2\n")
	r = testObserver(proc, sys, run).Check(t, target)
	if r.NFS.Status != AccessUnknown || !strings.Contains(r.NFS.Reason, "not been withdrawn") {
		t.Fatalf("want cannot-prove for idle v4, got %+v", r.NFS)
	}
}

func TestAccessNFSNoExports(t *testing.T) {
	proc, sys, target, _ := nfsFixture(t)
	if err := os.MkdirAll(proc+"/fs/nfsd", 0o755); err != nil {
		t.Fatal(err)
	}
	// No exportfs and no kernel table: nothing is served at all.
	r := testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\n"})).Check(t, target)
	if r.NFS.Status != AccessClear {
		t.Fatalf("no nfsd must be clear: %+v", r.NFS)
	}

	// Both evidence sources broken is cannot tell, never clear.
	if err := os.Mkdir(proc+"/fs/nfsd/exports", 0o755); err != nil {
		t.Fatal(err) // a directory where a file is read forces EISDIR
	}
	r = testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\n"})).Check(t, target)
	if r.NFS.Status != AccessUnknown {
		t.Fatalf("no evidence must be unknown: %+v", r.NFS)
	}
}

// The kernel's list of NFS clients is the only place that shows who holds a
// file open over NFSv4. A list that cannot be read is no proof of nobody.
func TestAccessNFSClientListUnreadable(t *testing.T) {
	proc, sys, target, _ := nfsFixture(t)
	if err := os.MkdirAll(proc+"/fs/nfsd", 0o755); err != nil {
		t.Fatal(err)
	}
	table := strings.ReplaceAll(kernelExportsFixture, "%s", "/srv/pool/unrelated")
	if err := os.WriteFile(proc+"/fs/nfsd/exports", []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	run := stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})
	clients := proc + "/fs/nfsd/clients"
	for name, breakList := range map[string]func() error{
		"missing":      func() error { return nil },
		"not a folder": func() error { return os.WriteFile(clients, nil, 0o644) },
	} {
		if err := breakList(); err != nil {
			t.Fatal(err)
		}
		r := testObserver(proc, sys, run).Check(t, target)
		if r.NFS.Status != AccessUnknown || !strings.Contains(r.NFS.Reason, "NFS clients") {
			t.Errorf("%s: want cannot tell, got %+v", name, r.NFS)
		}
		_ = os.Remove(clients)
	}
	if err := os.Mkdir(clients, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := testObserver(proc, sys, run).Check(t, target); r.NFS.Status != AccessClear {
		t.Errorf("an empty list means nobody: %+v", r.NFS)
	}
}

// Withdrawing an export does not drop the state a client already holds:
// open files survive `exportfs -u`. So the directories are not proven
// quiet until that state is gone, even when no export covers them any
// more; client state cannot be attributed to one export.
func TestAccessNFSStateOutlivesExport(t *testing.T) {
	proc, sys, target, _ := nfsFixture(t)
	must := func(p, c string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := stubRun(map[string]string{"testparm": "[global]\n", "exportfs": "/srv/pool/unrelated  10.57.0.24(async,wdelay,no_subtree_check,sec=sys,rw)\n"})
	must(proc+"/fs/nfsd/exports", strings.ReplaceAll(kernelExportsFixture, "%s", "/srv/pool/unrelated"))
	must(proc+"/fs/nfsd/versions", "+3 +4 -4.0 +4.1 +4.2\n")
	must(proc+"/fs/nfsd/clients/2/info", nfsdInfoFixture)
	must(proc+"/fs/nfsd/clients/2/states", nfsdStatesFixture)
	r := testObserver(proc, sys, run).Check(t, target)
	if r.NFS.Status != AccessInUse {
		t.Fatalf("withdrawn export with a client still holding state must not be clear: %+v", r.NFS)
	}
	requireItem(t, r.NFS, "nfs_client", "10.57.0.4")

	// Once the state is gone, the withdrawn export is clear.
	must(proc+"/fs/nfsd/clients/2/states", "")
	if r := testObserver(proc, sys, run).Check(t, target); r.NFS.Status != AccessClear {
		t.Fatalf("no export covering the directory and no state held must be clear: %+v", r.NFS)
	}
}

// A real kernel keeps the NFSv4 pseudo-filesystem in the same export
// table: while anything is exported, read-only "v4root" entries cover
// every path above it (shape captured from Debian 13 nfs-utils 2.8,
// values invented). They export nothing and grant no write access, so
// they must not hold an unrelated directory's answer to "cannot tell",
// and only the real export may be reported.
func TestAccessNFSIgnoresV4PseudoRoots(t *testing.T) {
	proc, sys, target, _ := nfsFixture(t)
	other := t.TempDir()
	if err := os.MkdirAll(proc+"/fs/nfsd/clients", 0o755); err != nil {
		t.Fatal(err)
	}
	table := "# Version 1.1\n# Path Client(Flags) # IPs\n" +
		target + " *(rw,sync,no_subtree_check,no_root_squash)\n" +
		filepath.Dir(target) + " *(ro,insecure,no_root_squash,sync,no_wdelay,no_subtree_check,v4root,uuid=11223344:55667788:99aabbcc:ddeeff00,sec=1)\n" +
		"/  *(ro,insecure,no_root_squash,sync,no_wdelay,no_subtree_check,v4root,fsid=0,sec=1)\n"
	if err := os.WriteFile(proc+"/fs/nfsd/exports", []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	run := stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})

	// A directory only the pseudo-roots reach is still clear.
	if r := testObserver(proc, sys, run).Check(t, other); r.NFS.Status != AccessClear {
		t.Fatalf("v4root entries must not count as exports: %+v", r.NFS)
	}

	// The real export is reported, without the pseudo entries.
	real := testObserver(proc, sys, run).Check(t, target)
	if real.NFS.Status != AccessUnknown {
		t.Fatalf("the real export must hold the answer: %+v", real.NFS)
	}
	requireItem(t, real.NFS, "nfs_export", target)
	for _, item := range real.NFS.Items {
		if strings.Contains(item.Detail, "v4root") {
			t.Fatalf("pseudo-root entry reported as an export: %+v", item)
		}
	}
}

// A merged view mounted with fsname= shows that name, not its branches, in
// the mount table: mergerfs itself is asked. A view that will not say is a
// reason the answer cannot be "clear".
func TestAccessMergerfsViewNamedByFsname(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	writeMountinfo(t, proc+"/self/mountinfo", coverLine(target),
		"3 1 0:9 / /srv/view rw,relatime - fuse.mergerfs placement-pl_1 rw\n",
		"4 1 0:10 / /srv/unrelated rw,relatime - fuse.mergerfs pool rw\n")
	o := testObserver(proc, sys, stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""}))
	o.Branches = func(mp string) ([]string, error) {
		if mp == "/srv/view" {
			return []string{target, "/mnt/archive/imports"}, nil
		}
		return []string{"/mnt/disk1", "/mnt/disk2"}, nil
	}
	r := o.Check(t, target)
	requireItem(t, r.Mounts, "mergerfs_view", "/srv/view")
	if len(r.Mounts.Items) != 1 || r.Exclusive {
		t.Fatalf("mounts: %+v exclusive=%v", r.Mounts, r.Exclusive)
	}

	o.Branches = func(string) ([]string, error) { return nil, os.ErrPermission }
	r = o.Check(t, target)
	if r.Mounts.Status != AccessUnknown || r.Exclusive {
		t.Fatalf("a view that will not name its branches: %+v exclusive=%v", r.Mounts, r.Exclusive)
	}
}
