package driver

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func TestResolveZFSDatasetForPath(t *testing.T) {
	t.Parallel()

	mounts := strings.Join([]string{
		"tank\t/mnt/tank",
		"tank/media\t/mnt/tank/media",
		"tank/legacy\tlegacy",
		"tank/none\tnone",
		"fast\t/srv/fast",
	}, "\n")

	t.Run("exact match reports exists=true", func(t *testing.T) {
		ds, exists, err := resolveZFSDatasetForPath(mounts, "/mnt/tank/media")
		if err != nil || !exists || ds != "tank/media" {
			t.Fatalf("got (%q, %v, %v), want (tank/media, true, nil)", ds, exists, err)
		}
	})

	t.Run("longest ancestor match derives child dataset", func(t *testing.T) {
		ds, exists, err := resolveZFSDatasetForPath(mounts, "/mnt/tank/media/photos")
		if err != nil || exists || ds != "tank/media/photos" {
			t.Fatalf("got (%q, %v, %v), want (tank/media/photos, false, nil)", ds, exists, err)
		}
	})

	t.Run("direct child of pool root", func(t *testing.T) {
		ds, exists, err := resolveZFSDatasetForPath(mounts, "/srv/fast/backups")
		if err != nil || exists || ds != "fast/backups" {
			t.Fatalf("got (%q, %v, %v), want (fast/backups, false, nil)", ds, exists, err)
		}
	})

	t.Run("unmounted path fails cleanly", func(t *testing.T) {
		if _, _, err := resolveZFSDatasetForPath(mounts, "/var/data/other"); err == nil {
			t.Fatal("expected error when no parent ZFS dataset matches")
		}
	})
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
		if err := os.WriteFile(mountsFile, []byte("tank\t"+root+"\n"), 0o644); err != nil {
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
  echo "$ds	` + root + `/$rel" >> "` + mountsFile + `"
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
			"subvolume create " + sharePath,
			"quota enable " + sharePath,
			"qgroup limit 250G " + sharePath,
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

	// 1. ZFS snapshot layout (.zfs/snapshot/<snap>)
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

	// Root listing: dirs first, symlink escapes filtered out.
	files, err := h.ListSnapshotFiles(ctx, zfsShare, "daily-20261211", "")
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
	sub, err := h.ListSnapshotFiles(ctx, zfsShare, "daily-20261211", "docs/nested")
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
		if _, err := h.ListSnapshotFiles(ctx, zfsShare, "daily-20261211", bp); err == nil {
			t.Errorf("ListSnapshotFiles should have rejected %q", bp)
		}
	}
	if _, err := h.ListSnapshotFiles(ctx, zfsShare, "../evil", ""); err == nil {
		t.Error("ListSnapshotFiles should have rejected invalid snapshot name")
	}

	// Restore single file side-by-side: live file remains untouched!
	restoredPath, err := h.RestoreSnapshotFile(ctx, zfsShare, "daily-20261211", "report.txt", zfsShare)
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

	// Restore directory side-by-side: regular nested files copied, escaping symlink skipped.
	restoredDir, err := h.RestoreSnapshotFile(ctx, zfsShare, "daily-20261211", "docs", zfsShare)
	if err != nil {
		t.Fatalf("RestoreSnapshotFile(dir): %v", err)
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
		if _, err := h.RestoreSnapshotFile(ctx, zfsShare, "daily-20261211", bp, zfsShare); err == nil {
			t.Errorf("RestoreSnapshotFile should have rejected %q", bp)
		}
	}

	// 2. Btrfs snapshot layout (<sharePath>/.snapshots/<snap>)
	btrfsShare := filepath.Join(base, "btrfs-share")
	btrfsSnap := filepath.Join(btrfsShare, ".snapshots", "hourly-20261211")
	if err := os.MkdirAll(btrfsSnap, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(btrfsSnap, "photo.jpg"), []byte("JPEGDATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	bFiles, err := h.ListSnapshotFiles(ctx, btrfsShare, "hourly-20261211", "")
	if err != nil || len(bFiles) != 1 || bFiles[0].Name != "photo.jpg" {
		t.Fatalf("Btrfs snapshot listing failed: %+v err=%v", bFiles, err)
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
		if err != nil || prog != "/usr/bin/btrfs" || !slices.Equal(args, []string{"receive", "/mnt/backup/docs"}) {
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
  mkdir -p "$2/$snap"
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

	h := NewLinux()
	var buf bytes.Buffer

	// Run 1: initial full Btrfs send
	sum1, err := h.RunReplication(context.Background(), "btrfsjob1", sharePath, targetDir, "", &buf)
	if err != nil {
		t.Fatalf("first Btrfs replication failed: %v", err)
	}
	if !strings.Contains(sum1, "Replicated full (btrfs)") {
		t.Fatalf("expected full btrfs replication summary, got %q", sum1)
	}

	// Wait for next second so snapshot timestamp advances.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 15*time.Millisecond)))

	// Run 2: incremental Btrfs send using -p <first snap>
	sum2, err := h.RunReplication(context.Background(), "btrfsjob1", sharePath, targetDir, "", &buf)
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
}
