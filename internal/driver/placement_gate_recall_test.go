//go:build linux

package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestParseNFSDelegations(t *testing.T) {
	states := `- 0x00000001aabbccdd: { type: open, access: rw, deny: --, superblock: "00:3c:11", filename: "imports/open.bin", owner: "open id:..." }
- 0x00000002aabbccdd: { type: deleg, access: r, superblock: "00:3c:5078781533327500977", filename: "imports/seen.txt" }
- 0x00000003aabbccdd: { type: deleg, access: w, superblock: "fd:01:42", filename: "x/y" }
- 0x00000004aabbccdd: { type: deleg, access: r, superblock: "00:3c:-1", filename: "imports/big" }
- 0x00000005aabbccdd: { type: lock, superblock: "00:3c:12", filename: "imports/locked" }
- 0x00000006aabbccdd: { type: deleg, access: r }
- 0x00000007aabbccdd: { type: deleg, access: r, superblock: "zz:3c:13", filename: "a/b" }
`
	got := map[fileKey]bool{}
	parseNFSDelegations(states, got)
	want := map[fileKey]bool{
		{unix.Mkdev(0, 0x3c), 5078781533327500977}: true,
		{unix.Mkdev(0xfd, 1), 42}:                  true,
		{unix.Mkdev(0, 0x3c), ^uint64(0)}:          true, // printed signed
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k := range want {
		if !got[k] {
			t.Errorf("missing %v in %v", k, got)
		}
	}
}

func TestNFSDelegationsReadsEveryClient(t *testing.T) {
	root := t.TempDir()
	if got, err := nfsDelegations(root); err != nil || len(got) != 0 {
		t.Fatalf("without nfsd: %v %v", got, err)
	}
	for i, line := range []string{`- 0x1: { type: deleg, access: r, superblock: "00:3c:7", filename: "a/b" }`, `- 0x2: { type: open, access: r, superblock: "00:3c:8", filename: "a/c" }`} {
		dir := filepath.Join(root, "fs", "nfsd", "clients", string(rune('1'+i)))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "states"), []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := nfsDelegations(root)
	if err != nil || len(got) != 1 || !got[fileKey{unix.Mkdev(0, 0x3c), 7}] {
		t.Errorf("got %v %v", got, err)
	}
}

func mergerfsOpen(path string) AccessItem {
	return AccessItem{Kind: "process_open", PID: 300, Command: "/usr/bin/mergerfs -o allow_other /mnt/fast/imports:/mnt/slow/imports /srv/imports", Path: path}
}

func TestRecallPathsAreTheMergerfsFilesInTheViewAndPools(t *testing.T) {
	rec := placementGateRecord{ClientPath: "/srv/imports", Branches: []string{"/mnt/fast/imports", "/mnt/slow/imports"}, Pools: []placementPool{gatePool()}}
	seen := clearReport()
	seen.Processes.Items = []AccessItem{
		mergerfsOpen("/mnt/fast/imports/seen.txt"),
		mergerfsOpen("/mnt/slow/imports/sub/deep.bin"),
		mergerfsOpen("/mnt/fast/imports"),        // the directory itself
		mergerfsOpen("/mnt/fast/importsX/a"),     // beside it
		mergerfsOpen("/mnt/fast/other/seen.txt"), // another folder
		{Kind: "process_open", PID: 7, Command: "cat /srv/imports/app.txt", Path: "/mnt/fast/imports/app.txt"},
		{Kind: "process_deleted", PID: 300, Command: "mergerfs", Path: "/mnt/fast/imports/gone"},
		{Kind: "process_cwd", PID: 300, Command: "mergerfs", Path: "/mnt/fast/imports/dir"},
	}
	got := recallPaths(rec, seen)
	want := []placementRecallPath{
		{"/srv/imports", "seen.txt"}, {"/mnt/pool/imports", "seen.txt"},
		{"/srv/imports", "sub/deep.bin"}, {"/mnt/pool/imports", "sub/deep.bin"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if recallPaths(rec, nil) != nil {
		t.Error("paths without a check")
	}
	for cmd, want := range map[string]bool{"mergerfs a b": true, "/sbin/mount.mergerfs a b": true, "smbd": false, "": false, "nfsd mergerfs": false} {
		if isMergerfsCommand(cmd) != want {
			t.Errorf("isMergerfsCommand(%q) = %v", cmd, !want)
		}
	}
}

// recallGate is a gate whose check saw the view's mergerfs process with
// seen.txt and other.txt open, a pool over the disks, and a delegation on
// seen.txt in the view.
func recallGate(t *testing.T) (*placementGate, *fakeGateHost, fileKey) {
	t.Helper()
	first := viewReport()
	first.Processes.Status = AccessInUse
	first.Processes.Items = []AccessItem{mergerfsOpen("/mnt/fast/imports/seen.txt"), mergerfsOpen("/mnt/slow/imports/other.txt")}
	g, host, _ := newTestGate(t, first, clearReport())
	host.pools = []placementPool{gatePool()}
	view, pool := unix.Mkdev(0, 60), unix.Mkdev(0, 77)
	seen := fileKey{view, 1001}
	host.nfsFiles = map[string]fileKey{
		"/srv/imports/seen.txt": seen, "/srv/imports/other.txt": {view, 1002},
		"/mnt/pool/imports/seen.txt": {pool, 2001}, "/mnt/pool/imports/other.txt": {pool, 2002},
	}
	host.delegs = map[fileKey]bool{
		seen: true,
		// The same inode on another filesystem is not the file.
		{unix.Mkdev(0, 61), 1002}: true,
	}
	return g, host, seen
}

func TestGateRecallsDelegationsBeforeClosing(t *testing.T) {
	g, host, seen := recallGate(t)
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	if !slices.Equal(host.recalled, []string{"/srv/imports/seen.txt"}) {
		t.Errorf("recalled %v, want only the delegated file, through the view", host.recalled)
	}
	if i, j := slices.Index(host.calls, "recall"), slices.Index(host.calls, "set-closed"); i < 0 || j < i || slices.Index(host.calls, "cover") < j {
		t.Errorf("steps %v: the recall must come before the view is closed and the folder covered", host.calls)
	}
	if host.delegs[seen] {
		t.Error("the delegation was not given back")
	}
}

func TestGateRecallsThroughThePool(t *testing.T) {
	g, host, _ := recallGate(t)
	poolFile := host.nfsFiles["/mnt/pool/imports/other.txt"]
	host.delegs = map[fileKey]bool{poolFile: true}
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	if !slices.Equal(host.recalled, []string{"/mnt/pool/imports/other.txt"}) {
		t.Errorf("recalled %v", host.recalled)
	}
}

func TestGateWithoutDelegationsOpensNothing(t *testing.T) {
	g, host, _ := recallGate(t)
	host.delegs = nil
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	if len(host.recalled) != 0 || host.reads != 1 {
		t.Errorf("recalled %v after %d readings of the states", host.recalled, host.reads)
	}
}

// A client that does not give its delegation back costs the bounded wait
// once; the window then goes on and the drain decides.
func TestGateRecallWaitIsBounded(t *testing.T) {
	g, host, _ := recallGate(t)
	host.keepDelegs = true
	g.recallWait = 150 * time.Millisecond
	start := time.Now()
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	took := time.Since(start)
	if took < g.recallWait || took > g.recallWait+2*time.Second {
		t.Errorf("took %s, want about %s", took, g.recallWait)
	}
	if len(host.recalled) != 1 {
		t.Errorf("recalled %v: a pending recall is not asked again", host.recalled)
	}
}

// A file delegated while the first recall was waited for is recalled in a
// second round, and there is no third.
func TestGateRecallLooksOnceMore(t *testing.T) {
	g, host, _ := recallGate(t)
	other := host.nfsFiles["/srv/imports/other.txt"]
	host.onRead = func(n int) {
		if n == 2 { // while the first recall is waited for
			host.delegs[other] = true
		}
	}
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	if !slices.Equal(host.recalled, []string{"/srv/imports/seen.txt", "/srv/imports/other.txt"}) {
		t.Errorf("recalled %v", host.recalled)
	}

	g, host, _ = recallGate(t)
	host.onRead = func(n int) {
		host.delegs[fileKey{unix.Mkdev(0, 60), 1001}] = true
		host.delegs[fileKey{unix.Mkdev(0, 60), 1002}] = true
	}
	host.keepDelegs = true
	held, err = g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	if len(host.recalled) != 2 {
		t.Errorf("recalled %v: at most two rounds, each file once", host.recalled)
	}
}

func TestGateRecallFailureIsNoError(t *testing.T) {
	g, host, _ := recallGate(t)
	host.fail["delegations"] = errors.New("permission denied")
	held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()
	if len(host.recalled) != 0 {
		t.Errorf("recalled %v", host.recalled)
	}
}

// Nothing is recalled for a window that is refused before it changes
// anything.
func TestGateRefusedWindowRecallsNothing(t *testing.T) {
	g, host, _ := recallGate(t)
	a := gateApproval()
	a.DisconnectClients = false
	if _, err := g.acquire(context.Background(), gateTarget(), a); err == nil {
		t.Fatal("acquired without consent")
	}
	if host.reads != 0 || len(host.recalled) != 0 {
		t.Errorf("read the states %d times, recalled %v", host.reads, host.recalled)
	}
}

func TestGateCancelledDuringRecallPutsBack(t *testing.T) {
	g, host, _ := recallGate(t)
	host.keepDelegs = true
	g.recallWait = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	host.onRead = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	if _, err := g.acquire(ctx, gateTarget(), gateApproval()); err == nil {
		t.Fatal("acquired after being cancelled")
	}
	if slices.Contains(host.calls, "set-closed") {
		t.Errorf("steps %v: the view was closed after the cancel", host.calls)
	}
	assertAsBefore(t, g, host)
}

// recallFixture is a directory with a regular file, a FIFO and symlinks to
// the file, each named as delegated by its own device and inode.
func recallFixture(t *testing.T) (dir string, delegs map[fileKey]bool, key func(string) fileKey) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{"link": "file.txt", "dirlink": "sub", "out": "/etc/hostname"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "in.txt"), []byte("in"), 0o644); err != nil {
		t.Fatal(err)
	}
	key = func(name string) fileKey {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(dir, name), &st); err != nil {
			t.Fatal(err)
		}
		return fileKey{uint64(st.Dev), st.Ino}
	}
	delegs = map[fileKey]bool{key("file.txt"): true, key("fifo"): true, key("sub/in.txt"): true}
	return dir, delegs, key
}

// closeWrites collects the IN_CLOSE_WRITE events of dir and dir/sub: the
// files that were opened for writing.
func closeWrites(t *testing.T, dir string) func() []string {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Skipf("inotify: %v", err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	names := map[int32]string{}
	for _, d := range []string{"", "sub"} {
		wd, err := unix.InotifyAddWatch(fd, filepath.Join(dir, d), unix.IN_CLOSE_WRITE)
		if err != nil {
			t.Fatal(err)
		}
		names[int32(wd)] = d
	}
	return func() []string {
		var out []string
		buf := make([]byte, 4096)
		n, _ := unix.Read(fd, buf)
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			ev := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
			name := string(buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(ev.Len)])
			out = append(out, filepath.Join(names[ev.Wd], trimNUL(name)))
			off += unix.SizeofInotifyEvent + int(ev.Len)
		}
		return out
	}
}

func trimNUL(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return s[:i]
		}
	}
	return s
}

func TestRecallOpensOnlyADelegatedRegularFile(t *testing.T) {
	dir, delegs, key := recallFixture(t)
	written := closeWrites(t, dir)
	var before unix.Stat_t
	_ = unix.Stat(filepath.Join(dir, "file.txt"), &before)

	// Not followed, not regular, or not delegated: never opened.
	for _, rel := range []string{"fifo", "link", "dirlink/in.txt", "out", "../x", "sub"} {
		if _, ok, _ := recallNFSDelegation(dir, rel, delegs); ok {
			t.Errorf("%s was opened", rel)
		}
	}
	if _, ok, err := recallNFSDelegation(dir, "file.txt", map[fileKey]bool{}); ok || err != nil {
		t.Errorf("a file without a delegation: %v %v", ok, err)
	}
	if got := written(); len(got) != 0 {
		t.Errorf("opened for writing: %v", got)
	}

	// With no lease on it any more the open goes through and writes nothing.
	k, ok, err := recallNFSDelegation(dir, "file.txt", delegs)
	if err != nil || !ok || k != key("file.txt") {
		t.Fatalf("got %v %v %v", k, ok, err)
	}
	if got := written(); !slices.Equal(got, []string{"file.txt"}) {
		t.Errorf("opened for writing: %v", got)
	}
	var after unix.Stat_t
	_ = unix.Stat(filepath.Join(dir, "file.txt"), &after)
	if after.Size != before.Size || after.Mtim != before.Mtim || after.Atim != before.Atim || after.Ctim != before.Ctim {
		t.Errorf("the file changed: before %+v after %+v", before, after)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "file.txt")); string(b) != "data" {
		t.Errorf("content %q", b)
	}
	if _, ok, err := recallNFSDelegation(dir, "sub/in.txt", delegs); !ok || err != nil {
		t.Errorf("a file in a subdirectory: %v %v", ok, err)
	}
}

// A lease on the file, as nfsd holds one for a delegation: the open does not
// block, starts the break, and never reaches the file.
func TestRecallBreaksALease(t *testing.T) {
	dir, delegs, _ := recallFixture(t)
	path := filepath.Join(dir, "file.txt")
	lfd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(lfd)
	if _, err := unix.FcntlInt(uintptr(lfd), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		t.Skipf("no leases on this filesystem here: %v", err)
	}
	defer unix.FcntlInt(uintptr(lfd), unix.F_SETLEASE, unix.F_UNLCK)
	written := closeWrites(t, dir)
	start := time.Now()
	if _, ok, err := recallNFSDelegation(dir, "file.txt", delegs); !ok || err != nil {
		t.Fatalf("got %v %v", ok, err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the open blocked for %s", took)
	}
	// During a break F_GETLEASE answers with the type the lease is to
	// become: none, for a writer.
	if got, err := unix.FcntlInt(uintptr(lfd), unix.F_GETLEASE, 0); err != nil || got != unix.F_UNLCK {
		t.Errorf("lease %d (%v), want it being broken to F_UNLCK", got, err)
	}
	if got := written(); len(got) != 0 {
		t.Errorf("the open reached the file: %v", got)
	}
}
