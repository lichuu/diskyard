package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func TestResolveZFSDatasetForPath(t *testing.T) {
	t.Parallel()
	mounts := strings.Join([]string{
		"tank\t/mnt/tank\tyes",
		"tank/media\t/mnt/tank/media\tyes",
		"tank/legacy\tlegacy\tyes",
		"tank/none\tnone\tno",
		"tank/elsewhere\t/srv/elsewhere\tyes",
		"tank/vol\t-\t-",
		"tank/off\t/mnt/tank/off\tno",
		"old/root\t/mnt/tank/two\tno",
		"tank/two\t/mnt/tank/two\tyes",
		"fast\t/srv/fast\tyes",
		"hdd\t/srv/hdd\tno", // canmount=off, there for its children to inherit from
	}, "\n")
	for _, tc := range []struct{ path, dataset, over, err string }{
		{path: "/mnt/tank/media", dataset: "tank/media"},
		{path: "/mnt/tank/two", dataset: "tank/two"},
		{path: "/mnt/tank/media/photos", dataset: "tank/media/photos", over: "/mnt/tank/media/photos"},
		{path: "/srv/fast/backups", dataset: "fast/backups", over: "/srv/fast/backups"},
		{path: "/srv/fast/a/b/c", dataset: "fast/a/b/c", over: "/srv/fast/a /srv/fast/a/b /srv/fast/a/b/c"},
		{path: "/srv/hdd/films", dataset: "hdd/films", over: "/srv/hdd/films"},
		{path: "/var/data/other", err: "no parent ZFS dataset mounted above /var/data/other"},
		{path: "/mnt/tank/off", err: "the ZFS dataset tank/off belongs at /mnt/tank/off but is not mounted; mount it first"},
		{path: "/mnt/tank/legacy", err: "the ZFS dataset tank/legacy already exists, but its mountpoint is legacy and not /mnt/tank/legacy"},
		{path: "/mnt/tank/none/x", err: "the ZFS dataset tank/none already exists, but its mountpoint is none and not /mnt/tank/none"},
		{path: "/mnt/tank/elsewhere", err: "the ZFS dataset tank/elsewhere already exists, but its mountpoint is /srv/elsewhere and not /mnt/tank/elsewhere"},
		{path: "/mnt/tank/vol", err: "the ZFS dataset tank/vol already exists, but its mountpoint is - and not /mnt/tank/vol"},
	} {
		ds, over, err := resolveZFSDatasetForPath(mounts, tc.path)
		if got := fmt.Sprint(err); ds != tc.dataset || strings.Join(over, " ") != tc.over || (err != nil || tc.err != "") && got != tc.err {
			t.Errorf("%s: got %q over %q, %v", tc.path, ds, over, err)
		}
		if errors.Is(err, errNoZFSParent) != strings.HasPrefix(tc.err, "no parent") {
			t.Errorf("%s: taken for a path without ZFS: %v", tc.path, err)
		}
	}
}

// What zfs create -p makes on the way, or finds there, is not taken for the
// share's own dataset.
func TestEnsureShareDatasetLeavesOtherFoldersAndDatasetsAlone(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, []byte(text), mode)); err != nil {
			t.Fatal(err)
		}
	}
	list, calls := filepath.Join(bin, "list"), filepath.Join(bin, "calls")
	write(filepath.Join(bin, "zfs"), `#!/bin/sh
echo "$*" >>`+calls+`
case "$1" in
list) cat `+list+` ;;
create)
	mounted=yes
	[ -e `+bin+`/nomount ] && mounted=no
	printf '%s\t%s\t%s\n' "$3" "`+root+`/${3#tank/}" $mounted >>`+list+`
	;;
esac
`, 0o755)
	saved := toolDirs
	toolDirs = []string{bin}
	t.Cleanup(func() { toolDirs = saved })
	for _, dir := range []string{"plain/share", "way/share", "legacy", "fresh"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "plain/keep.txt"), "data", 0o644)
	for _, tc := range []struct {
		path, err string
		nomount   bool
		calls     string
	}{
		{path: "plain/share", err: "plain already contains files"},
		{path: "legacy", err: "already exists, but its mountpoint is legacy"},
		{path: "way/share", calls: "create -p tank/way/share\nset quota=5G tank/way/share\n"},
		{path: "fresh", nomount: true, err: "is not mounted", calls: "create -p tank/fresh\n"},
	} {
		write(list, "tank\t"+root+"\tyes\ntank/legacy\tlegacy\tno\n", 0o644)
		_ = os.Remove(filepath.Join(bin, "nomount"))
		if tc.nomount {
			write(filepath.Join(bin, "nomount"), "", 0o644)
		}
		for _, backend := range []string{"zfs", ""} {
			write(calls, "", 0o644)
			err := NewLinux().EnsureShareDataset(t.Context(), []string{root}, filepath.Join(root, tc.path), backend, 5)
			if (err != nil || tc.err != "") && (err == nil || tc.err == "" || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("%s with backend %q: %v", tc.path, backend, err)
			}
			raw, _ := os.ReadFile(calls)
			var changes strings.Builder
			for line := range strings.Lines(string(raw)) {
				if !strings.HasPrefix(line, "list") {
					changes.WriteString(line)
				}
			}
			want := tc.calls
			if backend == "" { // the second time
				want = strings.TrimPrefix(want, "create -p tank/"+tc.path+"\n")
			}
			if changes.String() != want {
				t.Errorf("%s with backend %q ran:\n%s", tc.path, backend, changes.String())
			}
		}
	}
}

func TestEnsureShareDatasetZFSAndBtrfs(t *testing.T) {
	t.Run("refuses path outside policy roots", func(t *testing.T) {
		h := NewLinux()
		if err := h.EnsureShareDataset(context.Background(), []string{"/srv"}, "/etc/pwn", "zfs", 10); err == nil {
			t.Fatal("expected refusal for path outside roots")
		}
		if err := h.EnsureShareDataset(context.Background(), []string{"/srv"}, "/srv", "zfs", 10); err == nil {
			t.Fatal("expected refusal for root itself")
		}
		if err := h.EnsureShareDataset(context.Background(), []string{"/srv"}, "/srv/ok", "invalid", 10); err == nil {
			t.Fatal("expected refusal for invalid backend")
		}
		if err := h.EnsureShareDataset(context.Background(), []string{"/srv"}, "/srv/ok", "zfs", -5); err == nil {
			t.Fatal("expected refusal for negative quota")
		}
	})

	t.Run("zfs create and quota via fake zfs binary", func(t *testing.T) {
		root := t.TempDir()
		binDir := t.TempDir()
		logFile := filepath.Join(binDir, "calls.log")
		mountsFile := filepath.Join(binDir, "mounts.txt")
		if err := os.WriteFile(mountsFile, []byte("tank\t"+root+"\tyes\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
case "$1" in
list)
  cat "` + mountsFile + `"
  ;;
create)
  # Record created dataset as mounted so a subsequent call sees it as existing
  ds=""
  for a; do ds="$a"; done
  rel="${ds#tank/}"
  echo "$ds	` + root + `/$rel	yes" >> "` + mountsFile + `"
  ;;
set)
  ;;
*)
  echo "unexpected zfs subcommand $1" >&2
  exit 1
  ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "zfs"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		saved := toolDirs
		toolDirs = []string{binDir}
		t.Cleanup(func() { toolDirs = saved })

		h := NewLinux()
		sharePath := filepath.Join(root, "projects")
		if err := h.EnsureShareDataset(context.Background(), []string{root}, sharePath, "zfs", 50); err != nil {
			t.Fatalf("EnsureShareDataset(zfs create+quota): %v", err)
		}
		// Second call with quotaGB=0 should clear quota on the existing dataset.
		if err := h.EnsureShareDataset(context.Background(), []string{root}, sharePath, "zfs", 0); err != nil {
			t.Fatalf("EnsureShareDataset(zfs clear quota): %v", err)
		}
		rawLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logText := string(rawLog)
		for _, want := range []string{
			"create -p tank/projects",
			"set quota=50G tank/projects",
			"set quota=none tank/projects",
		} {
			if !strings.Contains(logText, want) {
				t.Errorf("expected zfs call %q in log:\n%s", want, logText)
			}
		}

		// A plain directory that already holds files must not disappear
		// under a freshly mounted dataset.
		busy := filepath.Join(root, "busy")
		if err := os.MkdirAll(busy, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(busy, "keep.txt"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		err = h.EnsureShareDataset(context.Background(), []string{root}, busy, "zfs", 0)
		if err == nil || !strings.Contains(err.Error(), "already contains files") {
			t.Fatalf("expected refusal to mount a dataset over a non-empty directory, got %v", err)
		}
		if rawLog, _ := os.ReadFile(logFile); strings.Contains(string(rawLog), "create -p tank/busy") {
			t.Fatalf("zfs create ran over a non-empty directory:\n%s", rawLog)
		}
	})

	t.Run("btrfs subvolume create and qgroup limit via fake btrfs binary", func(t *testing.T) {
		root := t.TempDir()
		binDir := t.TempDir()
		logFile := filepath.Join(binDir, "calls.log")
		subvolsFile := filepath.Join(binDir, "subvols.txt")
		if err := os.WriteFile(subvolsFile, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
case "$1 $2" in
"subvolume show")
  grep -Fxq "$3" "` + subvolsFile + `" && exit 0
  exit 1
  ;;
"subvolume create")
  mkdir -p "$3"
  echo "$3" >> "` + subvolsFile + `"
  exit 0
  ;;
"quota enable"|"qgroup limit")
  exit 0
  ;;
*)
  echo "unexpected btrfs command: $*" >&2
  exit 1
  ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "btrfs"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		saved := toolDirs
		toolDirs = []string{binDir}
		t.Cleanup(func() { toolDirs = saved })

		h := NewLinux()
		sharePath := filepath.Join(root, "photos")
		if err := h.EnsureShareDataset(context.Background(), []string{root}, sharePath, "btrfs", 250); err != nil {
			t.Fatalf("EnsureShareDataset(btrfs): %v", err)
		}
		rawLog, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		logText := string(rawLog)
		for _, want := range []string{
			"subvolume create /proc/self/fd/3/photos",
			"quota enable /proc/self/fd/3",
			"qgroup limit 250G /proc/self/fd/3",
		} {
			if !strings.Contains(logText, want) {
				t.Errorf("expected btrfs call %q in log:\n%s", want, logText)
			}
		}
	})
}

func TestListAndRestoreSnapshotFilesAndEscapeProtection(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	outsideFile := filepath.Join(base, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(base, "outside-dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "passwd"), []byte("root:x:0:0"), 0o600); err != nil {
		t.Fatal(err)
	}

	// ZFS snapshot layout (.zfs/snapshot/<snap>)
	zfsShare := filepath.Join(base, "zfs-share")
	zfsSnap := filepath.Join(zfsShare, ".zfs", "snapshot", "daily-20261211")
	if err := os.MkdirAll(filepath.Join(zfsSnap, "docs", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(zfsSnap, "report.txt"), []byte("snapshot-version"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(zfsSnap, "docs", "nested", "plan.md"), []byte("plan-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Live file that MUST NOT be overwritten by restore.
	liveReport := filepath.Join(zfsShare, "report.txt")
	if err := os.WriteFile(liveReport, []byte("live-version"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink escapes inside snapshot.
	if err := os.Symlink(outsideFile, filepath.Join(zfsSnap, "escape-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(zfsSnap, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(zfsSnap, "docs", "nested-escape")); err != nil {
		t.Fatal(err)
	}

	h := NewLinux()
	ctx := context.Background()
	roots := []string{base}

	// Root listing: dirs first, symlink escapes filtered out.
	files, err := h.ListSnapshotFiles(ctx, roots, zfsShare, "daily-20261211", "")
	if err != nil {
		t.Fatalf("ListSnapshotFiles root: %v", err)
	}
	if len(files) != 2 || files[0].Name != "docs" || !files[0].IsDir || files[1].Name != "report.txt" || files[1].IsDir {
		t.Fatalf("unexpected root snapshot files (symlinks must be excluded): %+v", files)
	}
	if files[1].SizeBytes != int64(len("snapshot-version")) {
		t.Errorf("report.txt size = %d, want %d", files[1].SizeBytes, len("snapshot-version"))
	}

	// Subdirectory listing
	sub, err := h.ListSnapshotFiles(ctx, roots, zfsShare, "daily-20261211", "docs/nested")
	if err != nil || len(sub) != 1 || sub[0].Path != "docs/nested/plan.md" {
		t.Fatalf("unexpected nested listing: %+v err=%v", sub, err)
	}

	// Path traversal, absolute path, and symlink escape attempts MUST fail.
	badPaths := []string{
		"..",
		"../secret.txt",
		"docs/../../secret.txt",
		"/etc/passwd",
		"\\etc\\passwd",
		"escape-dir",
		"escape-dir/passwd",
	}
	for _, bp := range badPaths {
		if _, err := h.ListSnapshotFiles(ctx, roots, zfsShare, "daily-20261211", bp); err == nil {
			t.Errorf("ListSnapshotFiles should have rejected %q", bp)
		}
	}
	if _, err := h.ListSnapshotFiles(ctx, roots, zfsShare, "../evil", ""); err == nil {
		t.Error("ListSnapshotFiles should have rejected invalid snapshot name")
	}

	// Restore single file side-by-side: live file remains untouched!
	restoredPath, err := h.RestoreSnapshotFile(ctx, roots, zfsShare, "daily-20261211", "report.txt", zfsShare)
	if err != nil {
		t.Fatalf("RestoreSnapshotFile(file): %v", err)
	}
	if !strings.HasPrefix(restoredPath, zfsShare+string(filepath.Separator)+"diskyard-snap-restore-") {
		t.Fatalf("expected timestamped restore dir under share, got %q", restoredPath)
	}
	gotRestored, err := os.ReadFile(restoredPath)
	if err != nil || string(gotRestored) != "snapshot-version" {
		t.Fatalf("restored content = %q err=%v, want snapshot-version", string(gotRestored), err)
	}
	gotLive, err := os.ReadFile(liveReport)
	if err != nil || string(gotLive) != "live-version" {
		t.Fatalf("live file was modified! got %q err=%v", string(gotLive), err)
	}

	// Linux file and folder names need not be UTF-8.
	odd := "old-\xff/plan-\xfe"
	if err := os.Mkdir(filepath.Join(zfsSnap, "docs", filepath.Dir(odd)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(zfsSnap, "docs", odd), []byte("old plan"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Restore directory side-by-side: regular nested files copied, escaping symlink skipped.
	restoredDir, err := h.RestoreSnapshotFile(ctx, roots, zfsShare, "daily-20261211", "docs", zfsShare)
	if err != nil {
		t.Fatalf("RestoreSnapshotFile(dir): %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(restoredDir, odd)); err != nil || string(b) != "old plan" {
		t.Fatalf("restored file with original name: %q, %v", b, err)
	}
	gotPlan, err := os.ReadFile(filepath.Join(restoredDir, "nested", "plan.md"))
	if err != nil || string(gotPlan) != "plan-v1" {
		t.Fatalf("restored nested file = %q err=%v", string(gotPlan), err)
	}
	if _, err := os.Lstat(filepath.Join(restoredDir, "nested-escape")); !os.IsNotExist(err) {
		t.Fatalf("escaping symlink inside restored dir must be skipped, got err=%v", err)
	}

	// Restore escape attempts MUST fail.
	for _, bp := range []string{"", ".", "..", "../secret.txt", "/etc/passwd", "escape-file", "escape-dir/passwd"} {
		if _, err := h.RestoreSnapshotFile(ctx, roots, zfsShare, "daily-20261211", bp, zfsShare); err == nil {
			t.Errorf("RestoreSnapshotFile should have rejected %q", bp)
		}
	}
}

func TestEvaluateSharePermConflicts(t *testing.T) {
	t.Parallel()

	groups := map[string]map[string]bool{
		"alice": {"users": true},
		"bob":   {"media": true},
	}

	t.Run("public SMB share on read-only other dir warns", func(t *testing.T) {
		sh := domain.Share{
			Name: "pub", Path: "/srv/pub",
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
		}
		fp := domain.FolderPerms{Path: "/srv/pub", Owner: "root", Group: "users", Mode: "0755"}
		warns := evaluateSharePermConflicts(sh, fp, groups)
		if len(warns) != 1 || !strings.Contains(warns[0].Message, "read-only") {
			t.Fatalf("expected 1 read-only warning, got: %+v", warns)
		}
	})

	t.Run("public SMB share on 0750 dir warns not readable", func(t *testing.T) {
		sh := domain.Share{
			Name: "pub", Path: "/srv/pub",
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
		}
		fp := domain.FolderPerms{Path: "/srv/pub", Owner: "root", Group: "users", Mode: "0750"}
		warns := evaluateSharePermConflicts(sh, fp, groups)
		if len(warns) != 1 || !strings.Contains(warns[0].Message, "not readable") {
			t.Fatalf("expected not-readable warning, got: %+v", warns)
		}
	})

	t.Run("public SMB share with forceUser owner has no conflict", func(t *testing.T) {
		sh := domain.Share{
			Name: "pub", Path: "/srv/pub",
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic, ForceUser: "alice"},
		}
		fp := domain.FolderPerms{Path: "/srv/pub", Owner: "alice", Group: "users", Mode: "0750"}
		warns := evaluateSharePermConflicts(sh, fp, groups)
		if len(warns) != 0 {
			t.Fatalf("expected no warnings when forceUser owns 0750 dir, got: %+v", warns)
		}
	})

	t.Run("private SMB rw user blocked by 0750 group r-x unless POSIX ACL grants rwx", func(t *testing.T) {
		sh := domain.Share{
			Name: "docs", Path: "/srv/docs",
			SMB: domain.SMBConfig{
				Enabled: true, Access: domain.AccessPrivate,
				Users: map[string]string{"alice": domain.PermRW, "bob": domain.PermRO},
			},
		}
		fpNoACL := domain.FolderPerms{Path: "/srv/docs", Owner: "root", Group: "users", Mode: "0750"}
		warns := evaluateSharePermConflicts(sh, fpNoACL, groups)
		if len(warns) != 2 {
			t.Fatalf("expected 2 warnings (alice read-only, bob inaccessible), got: %+v", warns)
		}

		// With POSIX ACLs granting alice rwx and bob rx, both conflicts clear.
		fpWithACL := domain.FolderPerms{
			Path: "/srv/docs", Owner: "root", Group: "users", Mode: "0750",
			ACL: []domain.ACLEntry{
				{Kind: "user", Name: "alice", Perm: "rwx"},
				{Kind: "user", Name: "bob", Perm: "rx"},
			},
		}
		if warns := evaluateSharePermConflicts(sh, fpWithACL, groups); len(warns) != 0 {
			t.Fatalf("expected 0 warnings with matching POSIX ACLs, got: %+v", warns)
		}
	})

	t.Run("NFS all_squash rw client on 0755 warns", func(t *testing.T) {
		sh := domain.Share{
			Name: "nfsdata", Path: "/srv/nfsdata",
			NFS: domain.NFSConfig{
				Enabled: true,
				Clients: []domain.NFSClient{{Host: "10.0.0.0/24", ReadOnly: false, Squash: domain.SquashAll}},
			},
		}
		fp := domain.FolderPerms{Path: "/srv/nfsdata", Owner: "root", Group: "root", Mode: "0755"}
		warns := evaluateSharePermConflicts(sh, fp, groups)
		if len(warns) != 1 || !strings.Contains(warns[0].Message, "all_squash") {
			t.Fatalf("expected all_squash warning, got: %+v", warns)
		}
	})

	t.Run("LinuxHost CheckSharePermConflicts reports missing dir and real mode conflict", func(t *testing.T) {
		root := t.TempDir()
		h := NewLinux()
		missing := domain.Share{
			Name: "gone", Path: filepath.Join(root, "gone"),
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
		}
		warns, err := h.CheckSharePermConflicts(context.Background(), []string{root}, missing)
		if err != nil || len(warns) != 1 || warns[0].Severity != "error" {
			t.Fatalf("expected error warning for missing dir, got %+v err=%v", warns, err)
		}

		restricted := filepath.Join(root, "restricted")
		if err := os.Mkdir(restricted, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(restricted, 0o700); err != nil {
			t.Fatal(err)
		}
		sh := domain.Share{
			Name: "restricted", Path: restricted,
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic},
		}
		warns, err = h.CheckSharePermConflicts(context.Background(), []string{root}, sh)
		if err != nil || len(warns) == 0 {
			t.Fatalf("expected permission conflict warning for public share on 0700 dir, got %+v err=%v", warns, err)
		}
	})
}

func TestBtrfsReplicationHelpersAndCommandConstruction(t *testing.T) {
	t.Parallel()

	t.Run("ValidateBtrfsTargetDir", func(t *testing.T) {
		for _, ok := range []string{"/mnt/backup/docs", "/srv/repl/share_1"} {
			if err := ValidateBtrfsTargetDir(ok); err != nil {
				t.Errorf("expected %q valid, got %v", ok, err)
			}
		}
		for _, bad := range []string{"", "/", "relative/dir", "/mnt/a/../b", "/mnt/a;rm -rf /", "/mnt/a b", "/mnt/a$(id)"} {
			if err := ValidateBtrfsTargetDir(bad); err == nil {
				t.Errorf("expected %q rejected", bad)
			}
		}
	})

	t.Run("selectBtrfsParentSnapshot picks newest common snapshot excluding current", func(t *testing.T) {
		local := []string{"repl-j1-20261201-010000", "repl-j1-20261202-010000", "repl-j1-20261203-010000", "repl-j1-20261204-010000"}
		remote := []string{"repl-j1-20261201-010000", "repl-j1-20261202-010000", "unrelated-snap"}

		got := selectBtrfsParentSnapshot(local, remote, "repl-j1-20261204-010000")
		if got != "repl-j1-20261202-010000" {
			t.Fatalf("parent = %q, want repl-j1-20261202-010000", got)
		}
		if none := selectBtrfsParentSnapshot(local, []string{"only-remote"}, "repl-j1-20261204-010000"); none != "" {
			t.Fatalf("expected empty parent when no common snapshot, got %q", none)
		}
	})

	t.Run("buildBtrfsSendArgs full vs incremental", func(t *testing.T) {
		full := buildBtrfsSendArgs("/srv/docs/.snapshots", "", "repl-j1-20261201-010000")
		wantFull := []string{"send", "/srv/docs/.snapshots/repl-j1-20261201-010000"}
		if !slices.Equal(full, wantFull) {
			t.Fatalf("full send args = %v, want %v", full, wantFull)
		}

		inc := buildBtrfsSendArgs("/srv/docs/.snapshots", "repl-j1-20261201-010000", "repl-j1-20261202-010000")
		wantInc := []string{"send", "-p", "/srv/docs/.snapshots/repl-j1-20261201-010000", "/srv/docs/.snapshots/repl-j1-20261202-010000"}
		if !slices.Equal(inc, wantInc) {
			t.Fatalf("incremental send args = %v, want %v", inc, wantInc)
		}
	})

	t.Run("buildBtrfsReceiveCommand local vs ssh", func(t *testing.T) {
		prog, args, err := buildBtrfsReceiveCommand("/usr/bin/btrfs", "/usr/bin/ssh", "/mnt/backup/docs", "")
		if err != nil || prog != "/usr/bin/btrfs" || !slices.Equal(args, []string{"receive", "--chroot", "/mnt/backup/docs"}) {
			t.Fatalf("local receive = (%q, %v, %v)", prog, args, err)
		}

		prog, args, err = buildBtrfsReceiveCommand("/usr/bin/btrfs", "/usr/bin/ssh", "/mnt/backup/docs", "backup@10.0.0.5")
		wantSSH := []string{"-o", "BatchMode=yes", "--", "backup@10.0.0.5", "btrfs", "receive", "/mnt/backup/docs"}
		if err != nil || prog != "/usr/bin/ssh" || !slices.Equal(args, wantSSH) {
			t.Fatalf("ssh receive = (%q, %v, %v)", prog, args, err)
		}

		if _, _, err := buildBtrfsReceiveCommand("/usr/bin/btrfs", "", "/mnt/backup/docs", "backup@10.0.0.5"); err == nil {
			t.Fatal("expected error when ssh binary is missing")
		}
	})
}

func TestRunReplicationIncrementalBtrfsEndToEnd(t *testing.T) {
	base := t.TempDir()
	sharePath := filepath.Join(base, "photos")
	targetDir := filepath.Join(base, "backup-target")
	if err := os.MkdirAll(sharePath, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing non-job snapshot that must never be pruned.
	if err := os.MkdirAll(filepath.Join(sharePath, ".snapshots", "manual-keep"), 0o755); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "btrfs.log")
	script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
case "$1" in
subvolume)
  case "$2" in
  show)
    [ -d "$3" ] && exit 0
    exit 1
    ;;
  snapshot)
    # subvolume snapshot -r <src> <dst>
    mkdir -p "$5"
    exit 0
    ;;
  delete)
    rm -rf "$3"
    exit 0
    ;;
  esac
  ;;
send)
  parent="-"
  if [ "$2" = "-p" ]; then
    parent=$(basename "$3")
    snap=$(basename "$4")
  else
    snap=$(basename "$2")
  fi
  echo "$snap $parent"
  exit 0
  ;;
receive)
  read -r snap parent
  mkdir -p "$3/$snap"
  exit 0
  ;;
esac
echo "unexpected btrfs args: $*" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "btrfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := toolDirs
	toolDirs = []string{binDir}
	t.Cleanup(func() { toolDirs = saved })
	standInKernel(t)

	h := NewLinux()
	var buf bytes.Buffer

	// Run 1: initial full Btrfs send
	sum1, err := h.RunReplication(context.Background(), "btrfsjob1", sharePath, targetDir, "", 0, &buf)
	if err != nil {
		t.Fatalf("first Btrfs replication failed: %v", err)
	}
	if !strings.Contains(sum1, "Replicated full (btrfs)") {
		t.Fatalf("expected full btrfs replication summary, got %q", sum1)
	}

	// Wait for next second so snapshot timestamp advances.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 15*time.Millisecond)))

	// Run 2: incremental Btrfs send using -p <first snap>
	sum2, err := h.RunReplication(context.Background(), "btrfsjob1", sharePath, targetDir, "", 0, &buf)
	if err != nil {
		t.Fatalf("second Btrfs replication failed: %v", err)
	}
	if !strings.Contains(sum2, "Replicated incrementally (btrfs)") {
		t.Fatalf("expected incremental btrfs replication summary, got %q", sum2)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawLog), "send -p ") {
		t.Fatalf("expected incremental 'send -p' invocation in btrfs log:\n%s", string(rawLog))
	}
	// Manual snapshot must remain untouched.
	if _, err := os.Stat(filepath.Join(sharePath, ".snapshots", "manual-keep")); err != nil {
		t.Fatalf("non-job snapshot manual-keep was deleted: %v", err)
	}
	owned := func(dir string) []string {
		var out []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if domain.OwnsSnapshot(replSnapshotStem("btrfsjob1"), e.Name()) {
				out = append(out, e.Name())
			}
		}
		return out
	}
	// The share keeps only the job's newest snapshot, the next run's parent;
	// the copy keeps both runs' as history.
	src, dst := owned(filepath.Join(sharePath, ".snapshots")), owned(targetDir)
	if len(src) != 1 || len(dst) != 2 || dst[1] != src[0] {
		t.Fatalf("want the newest snapshot on the share and both on the copy\n share: %v\n copy:  %v", src, dst)
	}

	// Run 3 keeping two on the copy: the oldest goes from the copy.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 15*time.Millisecond)))
	if _, err := h.RunReplication(context.Background(), "btrfsjob1", sharePath, targetDir, "", 2, &buf); err != nil {
		t.Fatalf("third Btrfs replication failed: %v", err)
	}
	src3, dst3 := owned(filepath.Join(sharePath, ".snapshots")), owned(targetDir)
	if len(src3) != 1 || len(dst3) != 2 || dst3[0] != dst[1] || dst3[1] != src3[0] {
		t.Fatalf("with keepOnCopy 2 the copy should hold the two newest\n share: %v\n copy before: %v\n copy now: %v", src3, dst, dst3)
	}
}

// fakeBtrfs installs a btrfs stand-in whose receive fails while failFile
// exists, and returns the path of its call log.
func fakeBtrfs(t *testing.T, failFile string) string {
	t.Helper()
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "btrfs.log")
	script := `#!/bin/sh
echo "$*" >> "` + logFile + `"
case "$1" in
subvolume)
  case "$2" in
  show) [ -d "$3" ] && exit 0; exit 1 ;;
  snapshot) mkdir -p "$5"; exit 0 ;;
  delete) rm -rf "$3"; exit 0 ;;
  esac
  ;;
send)
  if [ "$2" = "-p" ]; then echo "$(basename "$4") $(basename "$3")"; else echo "$(basename "$2") -"; fi
  exit 0
  ;;
receive)
  read -r snap parent
  mkdir -p "$3/$snap"
  if [ -e "` + failFile + `" ]; then echo "ERROR: short stream" >&2; exit 1; fi
  exit 0
  ;;
esac
echo "unexpected btrfs args: $*" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(binDir, "btrfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := toolDirs
	toolDirs = []string{binDir}
	t.Cleanup(func() { toolDirs = saved })
	standInKernel(t)
	return logFile
}

// A failed transfer can leave a partly received subvolume on the copy under
// the new snapshot's name. If the local snapshot stayed too, the next run
// would pick that pair as its parent and fail every time after.
func TestBtrfsReplicationFailureDropsUnsentSnapshot(t *testing.T) {
	base := t.TempDir()
	sharePath := filepath.Join(base, "photos")
	targetDir := filepath.Join(base, "copy")
	if err := os.MkdirAll(sharePath, 0o755); err != nil {
		t.Fatal(err)
	}
	failFile := filepath.Join(base, "fail")
	if err := os.WriteFile(failFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	logFile := fakeBtrfs(t, failFile)
	h := NewLinux()

	var buf bytes.Buffer
	if _, err := h.RunReplication(context.Background(), "job2", sharePath, targetDir, "", 0, &buf); err == nil || !strings.Contains(err.Error(), "btrfs receive") {
		t.Fatalf("expected btrfs receive failure, got %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(sharePath, ".snapshots")); len(entries) != 0 {
		t.Fatalf("unsent snapshot left behind: %v\n%s", entries, buf.String())
	}

	if err := os.Remove(failFile); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 15*time.Millisecond)))
	sum, err := h.RunReplication(context.Background(), "job2", sharePath, targetDir, "", 0, &buf)
	if err != nil {
		t.Fatalf("replication after a failed run: %v\n%s", err, buf.String())
	}
	if !strings.Contains(sum, "Replicated full (btrfs)") {
		t.Fatalf("run after a failure must send in full, not against the partial copy: %q", sum)
	}
	rawLog, _ := os.ReadFile(logFile)
	if strings.Contains(string(rawLog), "send -p") {
		t.Fatalf("incremental send against a snapshot that never arrived:\n%s", rawLog)
	}
	// The partial copy from the failed run is the job's and is pruned.
	entries, _ := os.ReadDir(targetDir)
	if len(entries) != 1 {
		t.Fatalf("copy should hold only the newest snapshot, got %v", entries)
	}
}

// A share user can replace .snapshots with a symlink; btrfs run as root must
// not then create or delete subvolumes wherever it points.
func TestBtrfsSnapshotDirSymlinkRefused(t *testing.T) {
	base := t.TempDir()
	sharePath := filepath.Join(base, "share")
	elsewhere := filepath.Join(base, "elsewhere")
	for _, d := range []string{sharePath, filepath.Join(elsewhere, "victim")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(elsewhere, filepath.Join(sharePath, ".snapshots")); err != nil {
		t.Fatal(err)
	}
	fakeBtrfs(t, filepath.Join(base, "never"))
	h := NewLinux()
	if _, err := h.CreateSnapshot(context.Background(), "share", sharePath, "snap1"); err == nil {
		t.Fatal("CreateSnapshot followed a symlinked .snapshots")
	}
	if err := h.DeleteSnapshot(context.Background(), "share", sharePath, "victim"); err == nil {
		t.Fatal("DeleteSnapshot followed a symlinked .snapshots")
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "victim")); err != nil {
		t.Fatalf("subvolume outside the share was deleted: %v", err)
	}
	if _, err := h.RunReplication(context.Background(), "job3", sharePath, filepath.Join(base, "copy"), "", 0, io.Discard); err == nil {
		t.Fatal("RunReplication followed a symlinked .snapshots")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 1 {
		t.Fatalf("snapshot created outside the share: %v", entries)
	}
}

// A share user who can write the share root can plant .snapshots or .zfs as a
// symlink to anywhere. The root agent must not list or copy what it points at.
func TestSnapshotBrowseRefusesPlantedSymlinks(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	share := filepath.Join(base, "share")
	host := filepath.Join(base, "host")
	if err := os.MkdirAll(filepath.Join(host, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "etc", "shadow"), []byte("root:hash"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(share, ".zfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(host, filepath.Join(share, ".snapshots")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(host, filepath.Join(share, ".zfs", "snapshot")); err != nil {
		t.Fatal(err)
	}
	h := NewLinux()
	ctx := context.Background()
	roots := []string{base}
	if files, err := h.ListSnapshotFiles(ctx, roots, share, "etc", ""); err == nil {
		t.Fatalf("listed a directory outside the share through a planted symlink: %+v", files)
	}
	if snaps, err := h.ListSnapshots(ctx, "share", share); err != nil || len(snaps) != 0 {
		t.Fatalf("listed folders outside the share as snapshots: %+v, %v", snaps, err)
	}
	if p, err := h.RestoreSnapshotFile(ctx, roots, share, "etc", "shadow", share); err == nil {
		t.Fatalf("restored a file from outside the share through a planted symlink: %s", p)
	}
	if entries, _ := os.ReadDir(share); len(entries) != 2 {
		t.Fatalf("restore left something in the share: %v", entries)
	}
}

// Opening a named pipe waits for a writer, so nothing but a folder is opened.
func TestSnapshotBrowseDoesNotWaitForAPipe(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	share := filepath.Join(base, "share")
	snap := filepath.Join(share, ".snapshots", "s1")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(snap, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := NewLinux().ListSnapshotFiles(context.Background(), []string{base}, share, "s1", "pipe")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), `"pipe" is not a directory`) {
			t.Fatalf("listing a pipe: %v", err)
		}
	case <-time.After(5 * time.Second):
		if f, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
		t.Fatal("listing a pipe waits for a writer")
	}
}

func TestRestoreSnapshotDestinationConfinement(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "srv")
	share := filepath.Join(root, "share")
	outside := filepath.Join(base, "outside")
	snap := filepath.Join(share, ".zfs", "snapshot", "s1")
	for _, d := range []string{snap, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(snap, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The last path component is the symlink, which a check of the parent
	// directory alone lets through.
	link := filepath.Join(share, "out")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	h := NewLinux()
	ctx := context.Background()
	roots := []string{root}
	if p, err := h.RestoreSnapshotFile(ctx, roots, share, "s1", "a.txt", link); err == nil {
		t.Fatalf("restored through a destination symlink leading out of the roots: %s", p)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("restore wrote outside the roots: %v", entries)
	}
	if _, err := h.RestoreSnapshotFile(ctx, roots, share, "s1", "a.txt", "/tmp"); err == nil {
		t.Fatal("restored to a destination outside the roots")
	}
	if _, err := h.ListSnapshotFiles(ctx, []string{outside}, share, "s1", ""); err == nil {
		t.Fatal("listed a snapshot of a share outside the roots")
	}
}

func TestRestoreSnapshotTreeKeepsModesAndSkipsSpecialFiles(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	share := filepath.Join(base, "share")
	snap := filepath.Join(share, ".snapshots", "s1")
	ro := filepath.Join(snap, "docs", "frozen")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "f.txt"), []byte("frozen"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(snap, "docs", "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(snap, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(ro, "f.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	// Read-only in the snapshot: the copy must still be filled.
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })

	h := NewLinux()
	ctx := context.Background()
	roots := []string{base}

	// A FIFO named directly is refused rather than opened (which would block).
	if _, err := h.RestoreSnapshotFile(ctx, roots, share, "s1", "pipe", share); err == nil {
		t.Fatal("restored a FIFO")
	}

	got, err := h.RestoreSnapshotFile(ctx, roots, share, "s1", "docs", share)
	if err != nil {
		t.Fatalf("restore docs: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(got, "frozen"), 0o755) })
	data, err := os.ReadFile(filepath.Join(got, "frozen", "f.txt"))
	if err != nil || string(data) != "frozen" {
		t.Fatalf("restored file = %q, %v", data, err)
	}
	fi, err := os.Stat(filepath.Join(got, "frozen", "f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 || !fi.ModTime().Equal(old) {
		t.Errorf("restored file mode %v mtime %v, want 0640 %v", fi.Mode().Perm(), fi.ModTime(), old)
	}
	if di, err := os.Stat(filepath.Join(got, "frozen")); err != nil || di.Mode().Perm() != 0o555 {
		t.Errorf("restored read-only dir mode = %v, %v; want 0555", di, err)
	}
	if _, err := os.Lstat(filepath.Join(got, "pipe")); !os.IsNotExist(err) {
		t.Errorf("FIFO inside a restored directory was recreated: %v", err)
	}
	if ci, err := os.Stat(filepath.Dir(got)); err != nil || ci.Mode().Perm() != 0o755 {
		t.Errorf("restore directory mode = %v, %v; want 0755", ci, err)
	}
}
