package system

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/model"
)

// restoreHost is a fake host where /mnt/media is ZFS dataset tank/media
// (limit limit bytes, 0 for none) holding a few files, a folder with a
// link inside, a link to /etc/shadow and a link to a folder, and one
// snapshot of it, whose name it returns.
func restoreHost(t *testing.T, limit int64) (*System, Volume, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sys, err := DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := FakeVolumeData{Datasets: []FakeDataset{
		{Name: "tank", Mountpoint: "/mnt", Snapshots: []FakeSnapshot{}},
		{Name: "tank/media", Mountpoint: "/mnt/media", Referenced: 1 << 20, Refquota: limit, Snapshots: []FakeSnapshot{}},
	}}
	if err := WriteFakeVolumes(filepath.Join(dir, "volumes.json"), d); err != nil {
		t.Fatal(err)
	}
	live := sys.HostPath("/mnt/media")
	for p, data := range map[string]string{
		"report.docx": "march", "Projects/plan.txt": "plan", "Projects/2026/notes.md": "notes",
		"-dash": "dash", "new\nline": "nl", "Zebra.txt": "z",
	} {
		full := filepath.Join(live, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(live, "report.docx"), old, old); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"shadow": "/etc/shadow", "Projects/up": "../report.docx", "linkdir": "Projects"} {
		if err := os.Symlink(target, filepath.Join(live, link)); err != nil {
			t.Fatal(err)
		}
	}
	v, err := sys.InspectFolder(context.Background(), "/mnt/media")
	if err != nil || v.Kind != KindDataset {
		t.Fatalf("%+v %v", v, err)
	}
	name := model.SnapshotName(model.SnapManual, old)
	if err := sys.TakeSnapshot(context.Background(), v, name); err != nil {
		t.Fatal(err)
	}
	return sys, v, name
}

func TestListSnapshotFolder(t *testing.T) {
	sys, v, snap := restoreHost(t, 0)
	top, err := sys.ListSnapshotFolder(v, snap, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range top.Entries {
		got = append(got, e.Kind+":"+e.Name)
	}
	want := "folder:Projects file:-dash link:linkdir file:new\nline file:report.docx link:shadow file:Zebra.txt"
	if strings.Join(got, " ") != want || top.Total != 7 || top.More {
		t.Errorf("top:\n%q\nwant\n%q (%d)", strings.Join(got, " "), want, top.Total)
	}
	for _, e := range top.Entries {
		switch e.Name {
		case "report.docx":
			if e.SizeBytes == nil || *e.SizeBytes != 5 || e.Modified == nil || !e.CanRestore {
				t.Errorf("%+v", e)
			}
		case "shadow":
			if e.Target != "/etc/shadow" || e.SizeBytes != nil || !e.CanRestore {
				t.Errorf("%+v", e)
			}
		}
	}
	sub, err := sys.ListSnapshotFolder(v, snap, "Projects/2026")
	if err != nil || len(sub.Entries) != 1 || sub.Entries[0].Name != "notes.md" {
		t.Errorf("%+v %v", sub, err)
	}
	// Hostile paths: climbing out, absolute, through a link, a file.
	for path, want := range map[string]string{
		"..": "without . or ..", "Projects/../..": "without . or ..", "/etc": "without a leading /",
		"Projects//2026": "empty part", "linkdir": "is a symbolic link", "linkdir/2026": "is a symbolic link",
		"report.docx": "not a folder", "nothing": "is not in the snapshot", "a\x00b": "NUL",
	} {
		_, err := sys.ListSnapshotFolder(v, snap, path)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", path, err, want)
		}
	}
	if _, err := sys.ListSnapshotFolder(v, "../../etc", ""); err == nil || !strings.Contains(err.Error(), "not a snapshot name") {
		t.Errorf("snapshot name: %v", err)
	}
	if _, err := sys.ListSnapshotFolder(v, "nosuch", ""); err == nil {
		t.Error("a snapshot that is not there was listed")
	}
}

func readHost(t *testing.T, sys *System, p string) string {
	t.Helper()
	b, err := os.ReadFile(sys.HostPath(p))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// noStaging fails when a restore left its private folder anywhere.
func noStaging(t *testing.T, sys *System) {
	t.Helper()
	_ = filepath.WalkDir(sys.HostPath("/mnt/media"), func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), RestoreStagingPrefix) {
			t.Errorf("left behind: %s", p)
		}
		return nil
	})
}

func testRestore(t *testing.T, withCP bool) {
	sys, v, snap := restoreHost(t, 0)
	if withCP {
		if RestoreToolPath() == "" {
			t.Skip("no cp here")
		}
		sys.Runner = ExecRunner{}
	}
	ctx := context.Background()
	taken := time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC)
	spec := func(p string) RestoreSpec { return RestoreSpec{Volume: v, Snapshot: snap, Path: p, Taken: &taken} }
	live := "/mnt/media"
	// The file is there and changed: the copy goes beside it.
	if err := os.WriteFile(sys.HostPath(live+"/report.docx"), []byte("april"), 0o640); err != nil {
		t.Fatal(err)
	}
	done, err := sys.Restore(ctx, spec("report.docx"), nil)
	beside := RestoredName("report.docx", &taken, 1)
	if err != nil || done.Final != beside || done.Kind != EntryFile || done.Into != "" {
		t.Fatalf("%+v %v", done, err)
	}
	if readHost(t, sys, live+"/report.docx") != "april" || readHost(t, sys, live+"/"+beside) != "march" {
		t.Error("the file there was changed, or the copy is wrong")
	}
	if fi, _ := os.Stat(sys.HostPath(live + "/" + beside)); !fi.ModTime().Equal(taken) || fi.Mode().Perm() != 0o640 {
		t.Errorf("times or mode not kept: %v %v", fi.ModTime(), fi.Mode())
	}
	// Again: a second name.
	if done, err := sys.Restore(ctx, spec("report.docx"), nil); err != nil || done.Final != RestoredName("report.docx", &taken, 2) {
		t.Errorf("%+v %v", done, err)
	}
	// Gone from the share: it comes back under its own name.
	if err := os.Remove(sys.HostPath(live + "/Projects/plan.txt")); err != nil {
		t.Fatal(err)
	}
	if done, err := sys.Restore(ctx, spec("Projects/plan.txt"), nil); err != nil || done.Final != "plan.txt" || done.Into != "Projects" {
		t.Errorf("%+v %v", done, err)
	}
	// Names starting with a dash or holding a newline.
	for _, n := range []string{"-dash", "new\nline"} {
		if err := os.Remove(sys.HostPath(live + "/" + n)); err != nil {
			t.Fatal(err)
		}
		if done, err := sys.Restore(ctx, spec(n), nil); err != nil || done.Final != n {
			t.Errorf("%q: %+v %v", n, done, err)
		}
	}
	// A folder, beside the one there, with its link copied as a link.
	done, err = sys.Restore(ctx, spec("Projects"), nil)
	if err != nil || done.Kind != EntryFolder || done.Final != RestoredName("Projects", &taken, 1) {
		t.Fatalf("%+v %v", done, err)
	}
	if target, err := os.Readlink(sys.HostPath(live + "/" + done.Final + "/up")); err != nil || target != "../report.docx" {
		t.Errorf("link inside the folder: %q %v", target, err)
	}
	if readHost(t, sys, live+"/"+done.Final+"/2026/notes.md") != "notes" {
		t.Error("folder contents")
	}
	// A link to /etc/shadow is restored as that link, never followed.
	if err := os.Remove(sys.HostPath(live + "/shadow")); err != nil {
		t.Fatal(err)
	}
	if done, err := sys.Restore(ctx, spec("shadow"), nil); err != nil || done.Kind != EntryLink {
		t.Errorf("%+v %v", done, err)
	}
	if fi, err := os.Lstat(sys.HostPath(live + "/shadow")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("shadow came back as %v %v", fi, err)
	}
	noStaging(t, sys)
}

func TestRestoreFake(t *testing.T) { testRestore(t, false) }

// TestRestoreWithCP runs the real copy: cp from the system directories,
// with descriptors 3 and 4, as the restore unit does.
func TestRestoreWithCP(t *testing.T) { testRestore(t, true) }

func TestRestoreKeepsExtendedAttributes(t *testing.T) {
	sys, v, snap := restoreHost(t, 0)
	if RestoreToolPath() == "" {
		t.Skip("no cp here")
	}
	sys.Runner = ExecRunner{}
	top, _ := snapshotTop(Volume{Path: sys.HostPath(v.Path), Kind: v.Kind}, snap)
	src := filepath.Join(top, "report.docx")
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setxattr(src, "user.DOSATTRIB", []byte{0x10, 0x20}, 0); err != nil {
		t.Skipf("no user extended attributes on this filesystem: %v", err)
	}
	if err := os.Remove(sys.HostPath("/mnt/media/report.docx")); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.Restore(context.Background(), RestoreSpec{Volume: v, Snapshot: snap, Path: "report.docx"}, nil); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	n, err := syscall.Getxattr(sys.HostPath("/mnt/media/report.docx"), "user.DOSATTRIB", buf)
	if err != nil || string(buf[:n]) != "\x10\x20" {
		t.Errorf("xattr %q %v", buf[:n], err)
	}
}

func TestRestoreRefuses(t *testing.T) {
	sys, v, snap := restoreHost(t, 0)
	ctx := context.Background()
	live := sys.HostPath("/mnt/media")
	for path, want := range map[string]string{
		"":                         "Choose a file or folder",
		"../../etc/shadow":         "without . or ..",
		"/etc/shadow":              "without a leading /",
		"linkdir/plan.txt":         "is a symbolic link",
		"report.docx/x":            "not a folder",
		".zfs":                     "holds snapshots",
		".zfs/snapshot/x":          "holds snapshots",
		"nothing.txt":              "is not in the snapshot",
		RestoreStagingPrefix + "x": "a copy diskyard was making",
	} {
		_, err := sys.Restore(ctx, RestoreSpec{Volume: v, Snapshot: snap, Path: path}, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", path, err, want)
		}
	}
	// The folder it goes back to is gone, or is now a link to outside.
	if err := os.RemoveAll(filepath.Join(live, "Projects")); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.Restore(ctx, RestoreSpec{Volume: v, Snapshot: snap, Path: "Projects/plan.txt"}, nil); err == nil || !strings.Contains(err.Error(), "no longer in the share") {
		t.Errorf("missing folder: %v", err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(live, "Projects")); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.Restore(ctx, RestoreSpec{Volume: v, Snapshot: snap, Path: "Projects/plan.txt"}, nil); err == nil || !strings.Contains(err.Error(), "is a symbolic link") {
		t.Errorf("linked folder: %v", err)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("wrote outside the share: %v", ents)
	}
	// A link in the snapshot's own way: .zfs/snapshot/NAME replaced.
	if _, err := sys.Restore(ctx, RestoreSpec{Volume: v, Snapshot: "../../../etc", Path: "passwd"}, nil); err == nil || !strings.Contains(err.Error(), "not a snapshot name") {
		t.Errorf("snapshot name: %v", err)
	}
	noStaging(t, sys)
}

// TestRestoreSwapAfterCheck swaps the folder a restore goes into for a
// link to somewhere outside the share after it was checked and opened:
// the copy still lands in the folder that was opened, never outside.
func TestRestoreSwapAfterCheck(t *testing.T) {
	sys, v, snap := restoreHost(t, 0)
	live := sys.HostPath("/mnt/media")
	outside := t.TempDir()
	if err := os.Remove(filepath.Join(live, "Projects/plan.txt")); err != nil {
		t.Fatal(err)
	}
	spec := RestoreSpec{Volume: v, Snapshot: snap, Path: "Projects/plan.txt", OnStaging: func(string, string) {
		if err := os.Rename(filepath.Join(live, "Projects"), filepath.Join(live, "Moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(live, "Projects")); err != nil {
			t.Fatal(err)
		}
	}}
	done, err := sys.Restore(context.Background(), spec, nil)
	if err != nil || done.Final != "plan.txt" {
		t.Fatalf("%+v %v", done, err)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Errorf("wrote through the swapped-in link: %v", ents)
	}
	if b, err := os.ReadFile(filepath.Join(live, "Moved/plan.txt")); err != nil || string(b) != "plan" {
		t.Errorf("the copy is not in the folder that was opened: %q %v", b, err)
	}
	noStaging(t, sys)
}

func TestRestoreSpaceAndStop(t *testing.T) {
	// A limit of 1 MiB, all of it used: nothing fits on ZFS.
	sys, v, snap := restoreHost(t, 1<<20)
	ctx := context.Background()
	_, err := sys.Restore(ctx, RestoreSpec{Volume: v, Snapshot: snap, Path: "Projects"}, nil)
	var in *InputError
	if !errors.As(err, &in) || !strings.Contains(err.Error(), "needs about") || !strings.Contains(err.Error(), "has only 0 bytes free") {
		t.Errorf("space: %v", err)
	}
	// On Btrfs a copy shares the snapshot's blocks: no refusal.
	bv := v
	bv.Filesystem = "btrfs"
	done, err := sys.Restore(ctx, RestoreSpec{Volume: bv, Snapshot: snap, Path: "Projects"}, nil)
	if err != nil || !done.Reflinked {
		t.Errorf("btrfs: %+v %v", done, err)
	}
	// Stopped: nothing is left under any name.
	sys2, v2, snap2 := restoreHost(t, 0)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sys2.Restore(stopped, RestoreSpec{Volume: v2, Snapshot: snap2, Path: "Projects"}, nil); err == nil {
		t.Error("a stopped restore succeeded")
	}
	if _, err := os.Lstat(sys2.HostPath("/mnt/media/" + RestoredName("Projects", nil, 1))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stopped restore left a copy: %v", err)
	}
	noStaging(t, sys2)
}

func TestRemoveRestoreLeftover(t *testing.T) {
	sys, v, _ := restoreHost(t, 0)
	name := RestoreStagingPrefix + "abcdefghijkl"
	if err := os.MkdirAll(sys.HostPath("/mnt/media/Projects/"+name+"/x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := sys.RemoveRestoreLeftover(v.Path, "Projects", name); err != nil {
		t.Fatal(err)
	}
	noStaging(t, sys)
	for _, bad := range []string{"Projects", "../x", RestoreStagingPrefix + "a/b", RestoreStagingPrefix + "short"} {
		if err := sys.RemoveRestoreLeftover(v.Path, "", bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if _, err := os.Stat(sys.HostPath("/mnt/media/Projects/2026/notes.md")); err != nil {
		t.Error("removed more than the leftover")
	}
}

func TestRestoredName(t *testing.T) {
	at := time.Date(2026, 3, 1, 2, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		name string
		n    int
		want string
	}{
		{"report.docx", 0, "report.docx"},
		{"report.docx", 1, "report (from 2026-03-01 02-00).docx"},
		{"report.docx", 3, "report (from 2026-03-01 02-00, 3).docx"},
		{"Projects", 1, "Projects (from 2026-03-01 02-00)"},
		{".bashrc", 1, ".bashrc (from 2026-03-01 02-00)"},
		{"archive.tar.gz", 1, "archive.tar (from 2026-03-01 02-00).gz"},
		{"notes. final version", 1, "notes. final version (from 2026-03-01 02-00)"},
	} {
		if got := RestoredName(tc.name, &at, tc.n); got != tc.want {
			t.Errorf("%q %d: %q, want %q", tc.name, tc.n, got, tc.want)
		}
	}
	if got := RestoredName("x", nil, 1); got != "x (from snapshot)" {
		t.Error(got)
	}
	long := strings.Repeat("é", 127) + ".txt"
	got := RestoredName(long, &at, 1)
	if len(got) > 255 || !strings.HasSuffix(got, "02-00).txt") || !strings.HasPrefix(got, "é") {
		t.Errorf("%d %q", len(got), got)
	}
	if strings.ContainsAny(RestoredName("a.b", &at, 2), `:\/*?"<>|`) {
		t.Error("a character Windows refuses")
	}
}

func TestCheckRestoreCommand(t *testing.T) {
	if err := CheckRestoreCommand("/usr/bin/cp", RestoreArgs("-dash")); err != nil {
		t.Error(err)
	}
	if err := CheckRestoreCommand("/usr/bin/cp", RestoreArgs("new\nline")); err != nil {
		t.Error(err)
	}
	bad := [][]string{
		RestoreArgs("a/b"), RestoreArgs(".."), RestoreArgs(""),
		{"-a", "--preserve=xattr", "--reflink=auto", "--no-target-directory", "--", "/proc/self/fd/3/a", "/proc/self/fd/4/b"},
		{"-a", "--reflink=auto", "--no-target-directory", "--", "/proc/self/fd/3/a", "/proc/self/fd/4/a", "x"},
		{"-rL", "--preserve=xattr", "--reflink=auto", "--no-target-directory", "--", "/proc/self/fd/3/a", "/proc/self/fd/4/a"},
	}
	for _, args := range bad {
		if err := CheckRestoreCommand("/usr/bin/cp", args); err == nil {
			t.Errorf("%q allowed", args)
		}
	}
	for _, p := range []string{"cp", "/tmp/cp", "/usr/bin/../bin/cp", "/usr/bin/mv"} {
		if err := CheckRestoreCommand(p, RestoreArgs("a")); err == nil {
			t.Errorf("%s allowed", p)
		}
	}
}

// TestPlaceFallback is the path for a filesystem without
// RENAME_NOREPLACE: a file or link by hard link, a folder after a check;
// neither replaces what is there.
func TestPlaceFallback(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	for _, d := range []string{from, to, filepath.Join(from, "folder")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, s := range map[string]string{filepath.Join(from, "f"): "new", filepath.Join(to, "f"): "old"} {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(to, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	ffd, _ := syscall.Open(from, dirOpenFlags, 0)
	tfd, _ := syscall.Open(to, dirOpenFlags, 0)
	defer func() { _ = syscall.Close(ffd); _ = syscall.Close(tfd) }()
	if err := placeFallback(ffd, tfd, "f", "f", EntryFile); !errors.Is(err, syscall.EEXIST) {
		t.Errorf("file over a file: %v", err)
	}
	if err := placeFallback(ffd, tfd, "folder", "folder", EntryFolder); !errors.Is(err, syscall.EEXIST) {
		t.Errorf("folder over a folder: %v", err)
	}
	if err := placeFallback(ffd, tfd, "f", "f2", EntryFile); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(filepath.Join(to, "f")); string(b) != "old" {
		t.Error("replaced")
	}
	if _, err := os.Stat(filepath.Join(from, "f")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the source of a hard link was left")
	}
	if err := placeFallback(ffd, tfd, "folder", "folder2", EntryFolder); err != nil {
		t.Error(err)
	}
}
