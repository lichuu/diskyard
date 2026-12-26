//go:build linux

package driver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These tests hold real files in real child processes and run the check
// against the real /proc, unprivileged. Namespaces, bind mounts, Btrfs
// subvolumes and filesystems mounted under a target need root and run
// on a disposable machine.

// startHolder runs script in a shell, waits until it has written ready,
// then leaves it holding whatever the script opened (the shell becomes
// sleep, which keeps its fds and cwd). It returns the holder's pid.
func startHolder(t *testing.T, dir, script string) int {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	// A sleep of its own: some systems ship one file under a hundred hard
	// links for all of coreutils, and a mapping of that can't be placed.
	sleep := filepath.Join(t.TempDir(), "sleep")
	copyProgram(t, "sleep", sleep)
	cmd := exec.Command("sh", "-c", script+"\n: > "+ready+"\nexec "+sleep+" 300")
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	waitFor(t, ready)
	waitFor(t, fmt.Sprintf("/proc/%d/fd", cmd.Process.Pid))
	// Once sleep runs, the shell's setup is over.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", cmd.Process.Pid)); strings.TrimSpace(string(comm)) == "sleep" {
			return cmd.Process.Pid
		}
		if time.Now().After(deadline) {
			t.Fatal("holder never settled")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func writeFiles(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// sameFilesystem skips a test whose point is two directories on one
// filesystem when the temporary directories are not.
func sameFilesystem(t *testing.T, a, b string) {
	t.Helper()
	if deviceString(a) != deviceString(b) {
		t.Skip("the temporary directories are on different filesystems")
	}
}

func itemsOf(cat AccessCategory, pid int) []AccessItem {
	var out []AccessItem
	for _, i := range cat.Items {
		if i.PID == pid {
			out = append(out, i)
		}
	}
	return out
}

func notesMention(cat AccessCategory, subs ...string) bool {
	for _, n := range cat.Notes {
		hit := true
		for _, s := range subs {
			hit = hit && strings.Contains(n, s)
		}
		if hit {
			return true
		}
	}
	return false
}

// A file unlinked while open is placed by the directory its recorded
// name shows: under the target it is in use, beside it on the same
// filesystem it is proven elsewhere.
func TestAccessDeletedOpenPlacedByItsDirectory(t *testing.T) {
	target, other := t.TempDir(), t.TempDir()
	sameFilesystem(t, target, other)
	writeFiles(t, target+"/sub/gone.bin", other+"/gone.bin")
	in := startHolder(t, "/", "exec 3< "+target+"/sub/gone.bin; rm "+target+"/sub/gone.bin")
	out := startHolder(t, "/", "exec 3< "+other+"/gone.bin; rm "+other+"/gone.bin")

	r := NewAccessObserver().Check(t, target)
	item := requireItem(t, r.Processes, "process_deleted", target+"/sub/gone.bin")
	if item.PID != in {
		t.Fatalf("want pid %d, got %+v", in, item)
	}
	if got := itemsOf(r.Processes, out); len(got) != 0 || notesMention(r.Processes, fmt.Sprintf("pid %d ", out)) {
		t.Fatalf("a deleted file beside the target must be placed outside: %+v %v", got, r.Processes.Notes)
	}

	// Checked from the other side, only the other one is there.
	r = NewAccessObserver().Check(t, other)
	requireItem(t, r.Processes, "process_deleted", other+"/gone.bin")
	if got := itemsOf(r.Processes, in); len(got) != 0 {
		t.Fatalf("reported under the wrong directory: %+v", got)
	}
}

// When the directory of an unlinked file is gone too, nothing says where
// the file was: that is unknown, never clear.
func TestAccessDeletedWithoutDirectoryIsUnknown(t *testing.T) {
	nameEveryGap(t)
	target, other := t.TempDir(), t.TempDir()
	sameFilesystem(t, target, other)
	writeFiles(t, other+"/d/gone.bin")
	pid := startHolder(t, "/", "exec 3< "+other+"/d/gone.bin; rm "+other+"/d/gone.bin; rmdir "+other+"/d")
	r := NewAccessObserver().Check(t, target)
	if r.Processes.Status == AccessClear || r.Exclusive {
		t.Fatalf("an unplaceable deleted file must not be clear: %+v", r.Processes)
	}
	if !notesMention(r.Processes, fmt.Sprintf("pid %d ", pid), "unlinked") {
		t.Fatalf("expected a gap naming pid %d: %v", pid, r.Processes.Notes)
	}
	if len(itemsOf(r.Processes, pid)) != 0 {
		t.Fatalf("cannot be placed, so may not be claimed: %+v", r.Processes.Items)
	}
}

// The name an open file shows is its current one: moved within the
// target, into it or out of it while open, the answer follows the file,
// and so does a working directory moved out.
func TestAccessMovedWhileOpen(t *testing.T) {
	target, other := t.TempDir(), t.TempDir()
	sameFilesystem(t, target, other)
	writeFiles(t, target+"/a/within.bin", target+"/leaving.bin", other+"/arriving.bin")
	if err := os.MkdirAll(target+"/wd", 0o755); err != nil {
		t.Fatal(err)
	}
	pid := startHolder(t, target+"/wd", "exec 3< "+target+"/a/within.bin 4< "+target+"/leaving.bin 5< "+other+"/arriving.bin")
	mustRename(t, target+"/a/within.bin", target+"/within.bin")
	mustRename(t, target+"/leaving.bin", other+"/leaving.bin")
	mustRename(t, other+"/arriving.bin", target+"/arriving.bin")
	mustRename(t, target+"/wd", other+"/wd")

	r := NewAccessObserver().Check(t, target)
	requireItem(t, r.Processes, "process_open", target+"/within.bin")
	requireItem(t, r.Processes, "process_open", target+"/arriving.bin")
	for _, i := range itemsOf(r.Processes, pid) {
		if strings.Contains(i.Path, "leaving") || i.Kind == "process_cwd" {
			t.Fatalf("moved out of the target, still reported: %+v", i)
		}
	}
	if notesMention(r.Processes, fmt.Sprintf("pid %d ", pid)) {
		t.Fatalf("every handle can be placed: %v", r.Processes.Notes)
	}
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// A hard-linked file opened only by a name outside the target may have
// another name under it: without reading the tree that cannot be ruled
// out, so it is unknown. Once any handle places the same file under the
// target, every handle on it is in use.
func TestAccessHardLinks(t *testing.T) {
	nameEveryGap(t)
	target, other := t.TempDir(), t.TempDir()
	sameFilesystem(t, target, other)
	writeFiles(t, target+"/linked.bin", other+"/single.bin")
	if err := os.Link(target+"/linked.bin", other+"/alias.bin"); err != nil {
		t.Fatal(err)
	}
	outside := startHolder(t, "/", "exec 3< "+other+"/alias.bin 4< "+other+"/single.bin")
	r := NewAccessObserver().Check(t, target)
	if r.Processes.Status != AccessUnknown {
		t.Fatalf("a hard link found only outside must be unknown: %+v", r.Processes)
	}
	if !notesMention(r.Processes, fmt.Sprintf("pid %d ", outside), "hard links") {
		t.Fatalf("expected the hard link named: %v", r.Processes.Notes)
	}
	if notesMention(r.Processes, "single.bin") {
		t.Fatalf("a file with one name outside is proven outside: %v", r.Processes.Notes)
	}

	inside := startHolder(t, "/", "exec 3< "+target+"/linked.bin")
	r = NewAccessObserver().Check(t, target)
	if r.Processes.Status != AccessInUse {
		t.Fatalf("processes: %+v", r.Processes)
	}
	for _, pid := range []int{inside, outside} {
		if got := itemsOf(r.Processes, pid); len(got) != 1 || got[0].Kind != "process_open" {
			t.Fatalf("pid %d: want the linked file in use, got %+v (notes %v)", pid, got, r.Processes.Notes)
		}
		if notesMention(r.Processes, fmt.Sprintf("pid %d ", pid), "hard links") {
			t.Fatalf("pid %d: the linked file was placed; no gap may remain: %v", pid, r.Processes.Notes)
		}
	}
}

// Directories are placed by climbing from the handle itself: an open
// directory and a working directory under the target are found, a
// working directory beside it is not.
func TestAccessDirectoryHandles(t *testing.T) {
	target, other := t.TempDir(), t.TempDir()
	sameFilesystem(t, target, other)
	for _, d := range []string{target + "/a/b/c", target + "/opened", other + "/wd"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	in := startHolder(t, target+"/a/b/c", "exec 3< "+target+"/opened")
	out := startHolder(t, other+"/wd", "exec 3< "+other)
	r := NewAccessObserver().Check(t, target)
	requireItem(t, r.Processes, "process_cwd", target+"/a/b/c")
	open := requireItem(t, r.Processes, "process_open", target+"/opened")
	if open.PID != in {
		t.Fatalf("want pid %d: %+v", in, open)
	}
	if got := itemsOf(r.Processes, out); len(got) != 0 || notesMention(r.Processes, fmt.Sprintf("pid %d ", out)) {
		t.Fatalf("directories beside the target must be placed outside: %+v %v", got, r.Processes.Notes)
	}

	// The target directory itself, held open, is in use.
	held := startHolder(t, "/", "exec 3< "+target)
	r = NewAccessObserver().Check(t, target)
	if got := itemsOf(r.Processes, held); len(got) != 1 {
		t.Fatalf("an open handle on the target itself: %+v", r.Processes.Items)
	}
}

// copyProgram copies the program name to the file to.
func copyProgram(t *testing.T, name, to string) {
	t.Helper()
	src, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("no %s program", name)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// mappable copies an executable so a process can run (and so map) it
// from a directory of the test's choosing. It is a shell, which runs
// under any name; sleep may be a program that goes by the name it is
// called.
func mappable(t *testing.T, to string) { t.Helper(); copyProgram(t, "sh", to) }

func startMapped(t *testing.T, bin string) int {
	t.Helper()
	cmd := exec.Command(bin, "-c", "read -r line")
	// Held open, so the shell waits for the line.
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(10 * time.Second)
	for {
		if maps, _ := os.ReadFile(fmt.Sprintf("/proc/%d/maps", cmd.Process.Pid)); strings.Contains(string(maps), bin) {
			return cmd.Process.Pid
		}
		if time.Now().After(deadline) {
			t.Fatal("the mapped program never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A program run from under the target maps its file there; one run from
// beside it does not count. Unlinked while mapped, maps gives only the
// filesystem, the inode and a stale name: with map_files (root) the
// mapping is placed by its directory, without it the mapping is a gap.
func TestAccessMemoryMappings(t *testing.T) {
	nameEveryGap(t)
	target, other := t.TempDir(), t.TempDir()
	sameFilesystem(t, target, other)
	mappable(t, target+"/bin/hold")
	mappable(t, other+"/bin/hold")
	in := startMapped(t, target+"/bin/hold")
	out := startMapped(t, other+"/bin/hold")
	r := NewAccessObserver().Check(t, target)
	m := requireItem(t, r.Processes, "process_map", target+"/bin/hold")
	if m.PID != in {
		t.Fatalf("want pid %d: %+v", in, m)
	}
	if got := itemsOf(r.Processes, out); len(got) != 0 || notesMention(r.Processes, fmt.Sprintf("pid %d ", out)) {
		t.Fatalf("a mapping beside the target must be placed outside: %+v %v", got, r.Processes.Notes)
	}

	mappable(t, target+"/bin/gone")
	gone := startMapped(t, target+"/bin/gone")
	if err := os.Remove(target + "/bin/gone"); err != nil {
		t.Fatal(err)
	}
	r = NewAccessObserver().Check(t, target)
	if r.Exclusive {
		t.Fatal("must not be exclusive")
	}
	privileged := false
	if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/map_files", gone)); err == nil && len(entries) > 0 {
		_, err := os.Stat(fmt.Sprintf("/proc/%d/map_files/%s", gone, entries[0].Name()))
		privileged = err == nil
	}
	if privileged {
		requireItem(t, r.Processes, "process_map", target+"/bin/gone")
	} else if !notesMention(r.Processes, fmt.Sprintf("pid %d ", gone), "mapping") {
		t.Fatalf("an unlinked mapping that cannot be placed must be a gap: %v", r.Processes.Notes)
	}
}

// maps names a file by its filesystem's number: a mapping on the
// target's filesystem whose name leads nowhere is a gap, and one on
// another filesystem is none of the check's business even when it
// carries the target's inode number.
func TestAccessMappingCannotBePlaced(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	coverMountinfo(t, proc, target)
	devs := newAccessPlacer([]*accessTarget{{path: target}}).filesystemDevs()
	if len(devs) != 1 {
		t.Fatalf("filesystem of the target: %v", devs)
	}
	var st unix.Stat_t
	if err := unix.Stat(target, &st); err != nil {
		t.Fatal(err)
	}
	maps := fmt.Sprintf("7f0000000000-7f0000001000 r-xp 00000000 %02x:%02x 987654 %s/no/such/lib.so\n", unix.Major(devs[0]), unix.Minor(devs[0]), target) +
		fmt.Sprintf("7f1000000000-7f1000001000 r-xp 00000000 fe:71 %d %s\n", st.Ino, target)
	fakePid(t, proc, "903", map[string]string{"cmdline": "mapper\x00", "maps": maps}, map[string]string{"fd/0": "/dev/null"})
	r := testObserver(proc, sys, nil).Check(t, target)
	if len(findItem(r.Processes.Items, "process_map")) != 0 {
		t.Fatalf("no mapping may be claimed: %+v", r.Processes.Items)
	}
	if r.Processes.Status != AccessUnknown || !notesMention(r.Processes, "pid 903", "/no/such/lib.so") {
		t.Fatalf("an unplaceable mapping on the target's filesystem must be unknown: %+v", r.Processes)
	}
	if notesMention(r.Processes, "fe:71") {
		t.Fatalf("a mapping on another filesystem was considered: %v", r.Processes.Notes)
	}
}

// A process that exits during the check takes its handles with it; a
// /proc entry that cannot be read while the process lives is a gap.
func TestAccessVanishedAndUnreadable(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target := t.TempDir()
	coverMountinfo(t, proc, target)
	run := stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})
	// Gone between listing and reading: dangling links, no fd table.
	fakePid(t, proc, "904", map[string]string{"cmdline": "exiting\x00"}, map[string]string{
		"fd/3": target + "/was-here", "cwd": target + "/was-here", "root": "/"})
	if err := os.MkdirAll(proc+"/905", 0o755); err != nil {
		t.Fatal(err)
	}
	r := testObserver(proc, sys, run).Check(t, target)
	if r.Processes.Status != AccessClear {
		t.Fatalf("a process that went away holds nothing: %+v", r.Processes)
	}

	// A working directory the checker may not look into.
	locked := t.TempDir() + "/locked"
	if err := os.MkdirAll(locked+"/in", 0o755); err != nil {
		t.Fatal(err)
	}
	fakePid(t, proc, "906", map[string]string{"cmdline": "private\x00"}, map[string]string{"fd/0": "/dev/null", "cwd": locked + "/in", "root": "/"})
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root reads through permissions")
	}
	r = testObserver(proc, sys, run).Check(t, target)
	if r.Processes.Status != AccessUnknown || !strings.Contains(r.Processes.Reason, "pid 906") {
		t.Fatalf("an unreadable cwd must be unknown: %+v", r.Processes)
	}
}

// A backing file the kernel still names is placed like any other file;
// one that cannot be found and is not named under the target is
// unknown. Every swap file is read, not only the first.
func TestAccessBackingFiles(t *testing.T) {
	proc, sys := newAccessFixture(t)
	target, other := t.TempDir(), t.TempDir()
	writeFiles(t, target+"/img/disk.img", other+"/disk.img", target+"/second.swap", other+"/first.swap")
	loop := func(name, backing string) {
		if err := os.MkdirAll(sys+"/block/"+name+"/loop", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sys+"/block/"+name+"/loop/backing_file", []byte(backing+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	loop("loop1", target+"/img/disk.img")
	loop("loop2", other+"/disk.img")
	loop("loop3", target+"/old.img (deleted)")
	swaps := "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n" +
		other + "/first.swap\tfile\t65532\t0\t-2\n" +
		target + "/second.swap\tfile\t65532\t0\t-3\n"
	if err := os.WriteFile(proc+"/swaps", []byte(swaps), 0o644); err != nil {
		t.Fatal(err)
	}
	coverMountinfo(t, proc, target)
	run := stubRun(map[string]string{"testparm": "[global]\n", "exportfs": ""})
	r := testObserver(proc, sys, run).Check(t, target)
	requireItem(t, r.Block, "loop_backed", target+"/img/disk.img")
	requireItem(t, r.Block, "loop_backed", target+"/old.img")
	requireItem(t, r.Block, "swap_file", target+"/second.swap")
	if len(r.Block.Items) != 3 || len(r.Block.Notes) != 0 {
		t.Fatalf("only the target's backing files: %+v", r.Block)
	}

	loop("loop4", "/nowhere/lost.img")
	r = testObserver(proc, sys, run).Check(t, target)
	if !notesMention(r.Block, "/dev/loop4", "/nowhere/lost.img") {
		t.Fatalf("a backing file that cannot be found must be a gap: %+v", r.Block)
	}
}

// nfsd names the filesystem of every state it lists. Only a state on
// another real disk, with every checked filesystem on a real disk
// itself, is someone else's; anonymous numbers and unreadable lines
// keep counting.
func TestAccessNFSStateOnAnotherDisk(t *testing.T) {
	ours := []uint64{unix.Mkdev(8, 17)}
	line := func(sb string) string {
		return `- 0x0000000131771c6b7717411315550000: { type: open, access: rw, deny: --, superblock: "` + sb + `", filename: "a/b.mkv", owner: "open id:x" }`
	}
	pool := map[uint64]bool{unix.Mkdev(0, 0x33): true}
	cases := []struct {
		line  string
		devs  []uint64
		other bool
		kept  map[uint64]bool
	}{
		{line: line("08:21:4242"), devs: ours, other: true},
		{line: line("08:11:4242"), devs: ours, other: false},
		{line: line("00:33:4242"), devs: ours, other: false},                                           // anonymous: Btrfs, ZFS, overlay, FUSE
		{line: line("08:21:4242"), devs: []uint64{unix.Mkdev(8, 17), unix.Mkdev(0, 58)}, other: false}, // a checked Btrfs
		{line: line("08:21:4242"), devs: nil, other: false},
		{line: line("zz:21:4242"), devs: ours, other: false},
		{line: line("08:21"), devs: ours, other: false},
		{line: `- 0x01: { type: layout, filename: "a" }`, devs: ours, other: false},
		{line: line("103:2:77"), devs: []uint64{unix.Mkdev(259, 2)}, other: false}, // NVMe, major 259 printed in hex
		{line: line("103:3:77"), devs: []uint64{unix.Mkdev(259, 2)}, other: true},
		// A pool a window keeps out: its own mergerfs process holds what
		// is open, and the process scan sees that.
		{line: line("00:33:4242"), devs: ours, other: true, kept: pool},
		{line: line("00:34:4242"), devs: ours, other: false, kept: pool},
		{line: line("00:33:4242"), devs: []uint64{unix.Mkdev(0, 58)}, other: true, kept: pool},
	}
	for _, c := range cases {
		if got := nfsStateElsewhere(c.line, c.devs, c.kept); got != c.other {
			t.Errorf("%s with %v: elsewhere=%v, want %v", c.line, c.devs, got, c.other)
		}
	}

	// Through the scan: a client whose only state is on another disk
	// does not hold a withdrawn export's directories; one more state on
	// ours does.
	proc, sys, target, _ := nfsFixture(t)
	must := func(p, c string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must(proc+"/fs/nfsd/exports", "# Version 1.1\n# Path Client(Flags) # IPs\n")
	must(proc+"/fs/nfsd/clients/2/info", nfsdInfoFixture)
	must(proc+"/fs/nfsd/clients/2/states", line("08:21:4242")+"\n")
	o := testObserver(proc, sys, stubRun(map[string]string{"exportfs": ""}))
	scan := func() AccessCategory {
		r := &AccessReport{}
		r.NFS.Items = []AccessItem{}
		o.scanNFS(context.Background(), r, []*accessTarget{{path: target}}, nil, ours)
		r.NFS.finish()
		return r.NFS
	}
	if c := scan(); c.Status != AccessClear {
		t.Fatalf("state on another disk only: %+v", c)
	}
	must(proc+"/fs/nfsd/clients/2/states", line("08:21:4242")+"\n"+line("08:11:99")+"\n")
	if c := scan(); c.Status != AccessInUse {
		t.Fatalf("state on the checked disk: %+v", c)
	}
	requireItem(t, scan(), "nfs_client", "holds 1 ")
}

// The check never reads the checked tree: twenty thousand files
// under it cost nothing. Proven three ways: the answer comes in under two
// seconds; the number of filesystem calls placement makes is the same
// as for an empty directory; and the directory holding the files is
// never listed, which the kernel would record in its access time.
func TestAccessDoesNotReadTheTree(t *testing.T) {
	if testing.Short() {
		t.Skip("builds 20,000 files")
	}
	const n = 20000
	small, big := t.TempDir(), t.TempDir()
	makeFiles(t, big+"/bulk", n)
	makeFiles(t, small+"/bulk", 10)
	writeFiles(t, big+"/deep/a/b/c/held.bin", small+"/deep/a/b/c/held.bin")
	held := startHolder(t, "/", "exec 3< "+big+"/deep/a/b/c/held.bin 4< "+small+"/deep/a/b/c/held.bin")

	atimeBefore := atime(t, big+"/bulk")
	var opsBig, opsSmall int
	o := NewAccessObserver()
	o.countOps = &opsBig
	start := time.Now()
	r := o.Check(t, big)
	elapsed := time.Since(start)
	o.countOps = &opsSmall
	o.Check(t, small)

	t.Logf("%d files: checked in %v, %d placement calls (%d for 10 files)", n, elapsed, opsBig, opsSmall)
	if elapsed > 2*time.Second {
		t.Fatalf("the check took %v over %d files", elapsed, n)
	}
	if item := requireItem(t, r.Processes, "process_open", big+"/deep/a/b/c/held.bin"); item.PID != held {
		t.Fatalf("held file: %+v", item)
	}
	// Placement work follows the open files: the same handles under an
	// empty and a full tree cost the same, give or take processes that
	// came and went between the two checks. Half a call for each file is
	// room for those, and less than any walk of the tree makes.
	if opsBig > opsSmall+n/2 || opsBig > 50000 {
		t.Fatalf("placement work grew with the tree: %d calls against %d", opsBig, opsSmall)
	}
	if atime(t, big+"/bulk") != atimeBefore {
		t.Fatal("the checked tree was listed")
	}
	// The witness works: listing the directory does move its access time.
	time.Sleep(10 * time.Millisecond)
	if _, err := os.ReadDir(big + "/bulk"); err != nil {
		t.Fatal(err)
	}
	if atime(t, big+"/bulk") == atimeBefore {
		t.Log("this filesystem does not record directory reads; the listing witness proved nothing here")
	}
}

// makeFiles creates n empty files in dir, in parallel.
func makeFiles(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := w; i < n; i += workers {
				fd, err := unix.Open(fmt.Sprintf("%s/f%06d", dir, i), unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
				if err != nil {
					errs <- err
					return
				}
				unix.Close(fd)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func atime(t *testing.T, p string) syscall.Timespec {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Atim
}

// nameEveryGap lets a test find its own process among the notes, however
// many handles of other processes cannot be placed on this machine.
func nameEveryGap(t *testing.T) {
	t.Helper()
	old := accessGapLimit
	accessGapLimit = 1 << 20
	t.Cleanup(func() { accessGapLimit = old })
}

// Past the limit, handles are counted instead of named.
func TestAccessGapsAreCountedPastTheLimit(t *testing.T) {
	c := &AccessCategory{}
	g := &accessGaps{c: c}
	for i := range accessGapLimit + 3 {
		g.add("handle %d", i)
	}
	g.finish(nil)
	if n := len(c.Notes); n != accessGapLimit+1 {
		t.Fatalf("want %d handles named and one count, got %d notes: %v", accessGapLimit, n, c.Notes)
	}
	if last := c.Notes[len(c.Notes)-1]; last != "3 more handles could not be placed" {
		t.Fatalf("got %q", last)
	}
}
