//go:build linux

package driver

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

var gateTestDirs = []string{"/mnt/fast/imports", "/mnt/slow/imports"}

// wantTouches checks the change times moved forward twice: the rule's
// directories while the folder still looked closed (covered when covered
// says so, the shares withdrawn when withdrawn says so), then with every
// directory below them once it was shown again.
func wantTouches(t *testing.T, host *fakeGateHost, covered, withdrawn bool) {
	t.Helper()
	if len(host.touches) != 2 {
		t.Fatalf("touches %+v, want two", host.touches)
	}
	before, after := host.touches[0], host.touches[1]
	if before.kind != "dirs" || !slices.Equal(before.dirs, gateTestDirs) || before.covered != covered || !before.closed || before.published == withdrawn || !before.record {
		t.Errorf("first touch %+v: want the rule's directories while the folder is closed", before)
	}
	if after.kind != "trees" || !slices.Equal(after.dirs, gateTestDirs) || after.covered || after.closed || !after.published || after.record {
		t.Errorf("second touch %+v: want the trees once the folder and its shares are back", after)
	}
}

func TestGateTouchesTheFolderOnRelease(t *testing.T) {
	for _, pool := range []bool{false, true} {
		t.Run(map[bool]string{false: "view only", true: "with a pool kept out"}[pool], func(t *testing.T) {
			g, host, _ := newTestGate(t)
			if pool {
				host.pools = []placementPool{gatePool()}
			}
			held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
			if err != nil {
				t.Fatal(err)
			}
			if len(host.touches) != 0 {
				t.Errorf("touched while acquiring: %+v", host.touches)
			}
			if err := held.release(); err != nil {
				t.Fatal(err)
			}
			wantTouches(t, host, pool, true)
			assertAsBefore(t, g, host)
		})
	}
}

// A refusal after the folder was covered and the view closed puts it back
// the same way. The drain gave up, so the shares were never withdrawn.
func TestGateTouchesTheFolderWhenARefusalPutsItBack(t *testing.T) {
	stillOpen := busyReport(func(r *AccessReport) *AccessCategory { return &r.Processes },
		AccessItem{Kind: "process_open", PID: 42, Path: "/mnt/fast/imports/a"})
	g, host, _ := newTestGate(t, viewReport(), stillOpen)
	host.pools = []placementPool{gatePool()}
	_, err := g.acquire(context.Background(), gateTarget(), gateApproval())
	var r *PlacementGateRefusal
	if !errors.As(err, &r) || !r.Busy || !r.Changed || r.RestoreErr != nil {
		t.Fatalf("got %v, want a busy refusal that put everything back", err)
	}
	wantTouches(t, host, true, false)
	assertAsBefore(t, g, host)
}

func TestGateTouchesTheFolderWhenACrashedWindowIsPutBack(t *testing.T) {
	g, host, _ := newTestGate(t)
	host.pools = []placementPool{gatePool()}
	if _, err := g.acquire(context.Background(), gateTarget(), gateApproval()); err != nil {
		t.Fatal(err)
	}
	placementGateMu.Lock()
	delete(placementGateLive, g.stateDir)
	placementGateMu.Unlock()
	placementBulk.closeWindow()

	restarted := &placementGate{stateDir: g.stateDir, host: host, access: &fakeAccess{reports: []*AccessReport{clearReport()}}, now: time.Now}
	placementGateMu.Lock()
	err := restarted.reconcile(context.Background())
	placementGateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	wantTouches(t, host, true, true)
	assertAsBefore(t, g, host)

	// After a reboot nothing is covered or closed any more; the clients'
	// caches may still be there.
	g2, host2, _ := newTestGate(t)
	if _, err := g2.acquire(context.Background(), gateTarget(), gateApproval()); err != nil {
		t.Fatal(err)
	}
	placementGateMu.Lock()
	delete(placementGateLive, g2.stateDir)
	placementGateMu.Unlock()
	placementBulk.closeWindow()
	host2.raw = gateOrigRaw // the view came up from fstab
	host2.current, host2.files = nil, map[string]string{}
	tg := gateTarget()
	host2.files[tg.Config.SambaInclude], host2.files[tg.Config.NFSExports] = "", ""
	host2.touches = nil
	placementGateMu.Lock()
	err = g2.reconcile(context.Background())
	placementGateMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(host2.touches) != 2 || host2.touches[0].kind != "dirs" || host2.touches[1].kind != "trees" || !host2.touches[1].published {
		t.Errorf("touches after a reboot %+v", host2.touches)
	}
}

// Without an NFS export that shows the folder nothing is touched; an export
// of a kept pool that shows it is enough.
func TestGateTouchesOnlyWhenNFSShowsTheFolder(t *testing.T) {
	for _, c := range []struct {
		name    string
		exports []string
		fail    bool
		want    bool
	}{
		{name: "no export", want: false},
		{name: "an export elsewhere in the pool", exports: []string{"/mnt/pool/photos"}, want: false},
		{name: "the pool exported", exports: []string{"/mnt/pool"}, want: true},
		{name: "a folder below it exported", exports: []string{"/mnt/pool/imports/sub"}, want: true},
		{name: "exports cannot be listed", fail: true, want: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, host, tg := poolNFSGate(t)
			host.exports = c.exports
			held, err := g.acquire(context.Background(), tg, gateApproval())
			if err != nil {
				t.Fatal(err)
			}
			if c.fail {
				host.fail["live"] = errors.New("exportfs: not found")
			}
			if err := held.release(); err != nil {
				t.Fatal(err)
			}
			if got := len(host.touches) > 0; got != c.want {
				t.Errorf("touched %v (%+v), want %v", got, host.touches, c.want)
			}
		})
	}
}

// A failure to move the change times is logged and audited; the folder
// comes back all the same.
func TestGateTouchFailureDoesNotKeepTheFolderClosed(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*fakeGateHost)
	}{
		{"beneath the covers", func(h *fakeGateHost) { h.fail["touch-dirs"] = errors.New("read-only file system") }},
		{"the walk", func(h *fakeGateHost) { h.fail["touch-trees"] = errors.New("permission denied") }},
		{"the walk ran out of time", func(h *fakeGateHost) { h.touchPartial = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, host, _ := newTestGate(t)
			host.pools = []placementPool{gatePool()}
			held, err := g.acquire(context.Background(), gateTarget(), gateApproval())
			if err != nil {
				t.Fatal(err)
			}
			c.set(host)
			if err := held.release(); err != nil {
				t.Fatalf("release failed: %v", err)
			}
			assertAsBefore(t, g, host)
			if len(host.touches) != 2 {
				t.Errorf("touches %+v: a failure of the first must not skip the second", host.touches)
			}
			events := auditEvents(t, g)
			if !slices.Contains(events, "client caches not refreshed") || events[len(events)-1] != "released" {
				t.Errorf("audit %v", events)
			}
			data, _ := os.ReadFile(filepath.Join(g.stateDir, placementGateAudit))
			if !strings.Contains(string(data), "NFS clients that looked while the folder was closed") {
				t.Errorf("audit log does not say what the failure means:\n%s", data)
			}
		})
	}
}

// --- the real touch, on this machine's filesystem ---

func ctimeOf(t *testing.T, path string) (unix.Stat_t, unix.Timespec) {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st, st.Ctim
}

// The walk moves the change time of every directory below the rule's
// directories forward and changes nothing else: not the mode with its
// setgid and sticky bits, the owner, the ACLs, mtime or atime, nor any
// file, nor anything a symbolic link leads to, nor the private area.
func TestTouchPlacementTreesChangesOnlyTheChangeTime(t *testing.T) {
	root := t.TempDir()
	branch := filepath.Join(root, "imports")
	outside := filepath.Join(root, "outside")
	dirs := []string{branch, filepath.Join(branch, "sub"), filepath.Join(branch, "sub", "deeper"), filepath.Join(branch, "other")}
	for _, d := range append(slices.Clone(dirs), outside, filepath.Join(branch, placementPrivateName, "staging")) {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Chmod(filepath.Join(branch, "sub"), 0o3775); err != nil { // setgid and sticky
		t.Fatal(err)
	}
	file := filepath.Join(branch, "sub", "x")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(branch, "link")); err != nil {
		t.Fatal(err)
	}
	acl, _ := base64.StdEncoding.DecodeString("AgAAAAEABwD/////AgAHANIEAAAEAAcA/////xAABwD/////IAAFAP////8=")
	aclKept := unix.Setxattr(filepath.Join(branch, "other"), "system.posix_acl_access", acl, 0) == nil
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, d := range dirs {
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}
	before := map[string]unix.Stat_t{}
	for _, p := range append(slices.Clone(dirs), file, outside, filepath.Join(branch, placementPrivateName), filepath.Join(branch, placementPrivateName, "staging")) {
		before[p], _ = ctimeOf(t, p)
	}
	time.Sleep(20 * time.Millisecond) // past the coarse clock's tick

	n, complete, err := touchPlacementTrees(context.Background(), []string{branch}, time.Now().Add(time.Minute))
	if err != nil || !complete || n != len(dirs) {
		t.Fatalf("touched %d of %d, complete %v, err %v", n, len(dirs), complete, err)
	}
	for p, b := range before {
		a, _ := ctimeOf(t, p)
		moved := a.Ctim != b.Ctim
		if want := slices.Contains(dirs, p); moved != want {
			t.Errorf("%s: change time moved %v, want %v", p, moved, want)
		}
		if a.Mode != b.Mode || a.Uid != b.Uid || a.Gid != b.Gid || a.Mtim != b.Mtim || a.Atim != b.Atim || a.Ino != b.Ino {
			t.Errorf("%s changed beyond its change time: mode %o→%o uid %d→%d gid %d→%d mtime %v→%v atime %v→%v",
				p, b.Mode, a.Mode, b.Uid, a.Uid, b.Gid, a.Gid, b.Mtim, a.Mtim, b.Atim, a.Atim)
		}
	}
	if st, _ := ctimeOf(t, filepath.Join(branch, "sub")); st.Mode&0o7777 != 0o3775 {
		t.Errorf("sub has mode %o, want 3775", st.Mode&0o7777)
	}
	if aclKept {
		buf := make([]byte, 256)
		n, err := unix.Getxattr(filepath.Join(branch, "other"), "system.posix_acl_access", buf)
		if err != nil || !bytes.Equal(buf[:n], acl) {
			t.Errorf("the ACL changed: %x %v", buf[:max(n, 0)], err)
		}
	} else {
		t.Log("this filesystem keeps no ACLs; their part is not checked")
	}

	// The rule's directories alone, as before the folder is shown.
	b, _ := ctimeOf(t, branch)
	s, _ := ctimeOf(t, filepath.Join(branch, "sub"))
	time.Sleep(20 * time.Millisecond)
	if err := (linuxGateHost{}).touchDirs([]string{branch}); err != nil {
		t.Fatal(err)
	}
	if a, _ := ctimeOf(t, branch); a.Ctim == b.Ctim || a.Mode != b.Mode || a.Mtim != b.Mtim {
		t.Errorf("touchDirs: ctime %v→%v mode %o→%o mtime %v→%v", b.Ctim, a.Ctim, b.Mode, a.Mode, b.Mtim, a.Mtim)
	}
	if a, _ := ctimeOf(t, filepath.Join(branch, "sub")); a.Ctim != s.Ctim {
		t.Error("touchDirs touched a subdirectory")
	}
	if err := (linuxGateHost{}).touchDirs([]string{filepath.Join(root, "gone")}); err == nil {
		t.Error("touchDirs of a missing directory did not fail")
	}
}

// The walk stops at its deadline and says so; a cancelled context stops it
// too.
func TestTouchPlacementTreesStops(t *testing.T) {
	root := t.TempDir()
	for i := range 600 {
		if err := os.MkdirAll(filepath.Join(root, "d", string(rune('a'+i%26)), strings.Repeat("x", 1+i/26)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	n, complete, err := touchPlacementTrees(context.Background(), []string{filepath.Join(root, "d")}, time.Now().Add(-time.Second))
	if err != nil || complete || n > 256 {
		t.Errorf("past the deadline: touched %d, complete %v, err %v", n, complete, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, complete, _ := touchPlacementTrees(ctx, []string{filepath.Join(root, "d")}, time.Now().Add(time.Minute)); complete || n != 0 {
		t.Errorf("cancelled: touched %d, complete %v", n, complete)
	}
	n, complete, err = touchPlacementTrees(context.Background(), []string{filepath.Join(root, "d")}, time.Now().Add(time.Minute))
	if err != nil || !complete || n != 1+26+600 {
		t.Errorf("touched %d, complete %v, err %v; want %d", n, complete, err, 1+26+600)
	}
}
