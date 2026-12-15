//go:build realtools

package driver

// Takes, mounts, backs up and removes real LVM snapshots, as root in a
// throwaway privileged container with a thin pool on a loop device (see
// test/backup_hooks_realtools.sh):
//
//	DISKYARD_LVM_VG=dyvg ./backup.test -test.run TestRealLVMSnapshots
//
// The volume group must hold thin volumes thin1 (with /hello.txt holding
// "hello") and thin2, and a regular volume thick.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func lvsTags(t *testing.T, lv string) (string, bool) {
	t.Helper()
	out, err := exec.Command("lvs", "--noheadings", "-o", "lv_tags", lv).Output()
	return strings.TrimSpace(string(out)), err == nil
}

func TestRealLVMSnapshots(t *testing.T) {
	vg := os.Getenv("DISKYARD_LVM_VG")
	if vg == "" {
		t.Skip("DISKYARD_LVM_VG is not set")
	}
	ctx := context.Background()
	h := NewLinux()
	var log bytes.Buffer
	srcs := []domain.LVMSnapshotSource{
		{Volume: vg + "/thin1"},
		{Volume: vg + "/thin2", Mount: "/mnt/dy-snap/two", MountOptions: "noload"},
	}
	snap1 := vg + "/" + domain.LVMSnapshotName("job1", "thin1")
	snap2 := vg + "/" + domain.LVMSnapshotName("job1", "thin2")

	// Taken, tagged, mounted read-only where the job says.
	dirs, err := h.MountLVMSnapshots(ctx, "job1", srcs, &log)
	if err != nil {
		t.Fatalf("mount: %v\n%s", err, log.String())
	}
	want := []string{domain.LVMSnapshotMountDir("job1", srcs[0]), "/mnt/dy-snap/two"}
	if strings.Join(dirs, " ") != strings.Join(want, " ") {
		t.Fatalf("dirs %v, want %v", dirs, want)
	}
	if b, err := os.ReadFile(filepath.Join(dirs[0], "hello.txt")); err != nil || string(b) != "hello\n" {
		t.Fatalf("the snapshot should show the volume's files: %q %v", b, err)
	}
	if err := os.WriteFile(filepath.Join(dirs[0], "new"), nil, 0o600); err == nil {
		t.Fatal("the snapshot must be mounted read-only")
	}
	if tags, ok := lvsTags(t, snap1); !ok || tags != domain.LVMSnapshotTag {
		t.Fatalf("snapshot %s tags %q ok=%v", snap1, tags, ok)
	}
	mi, _ := os.ReadFile("/proc/self/mountinfo")
	for _, e := range parseMountinfo(string(mi)) {
		if e.point == dirs[0] && e.source != domain.LVMSnapshotMapperPath("job1", srcs[0].Volume) {
			t.Fatalf("mountinfo names the snapshot %s, the code expects %s", e.source, domain.LVMSnapshotMapperPath("job1", srcs[0].Volume))
		}
	}

	// Backed up by restic from the snapshot, when restic is there.
	if findTool("restic") != "" {
		repo := filepath.Join(t.TempDir(), "repo")
		creds := domain.RepoCredentials{Password: "pw"}
		cmd := exec.Command("restic", "init", "--repo", repo)
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=pw")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restic init: %v %s", err, out)
		}
		if _, err := h.RunResticBackup(ctx, domain.ResticBackupRequest{JobID: "job1", Repo: repo, Creds: creds, Paths: dirs}, &log); err != nil {
			t.Fatalf("restic backup of the snapshot: %v\n%s", err, log.String())
		}
		cmd = exec.Command("restic", "--repo", repo, "ls", "latest")
		cmd.Env = append(os.Environ(), "RESTIC_PASSWORD=pw")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), filepath.Join(dirs[0], "hello.txt")) {
			t.Fatalf("restic should hold %s/hello.txt: %v\n%s", dirs[0], err, out)
		}
	}

	// A second take while one is there fails: the run before cleans up first.
	if _, err := h.MountLVMSnapshots(ctx, "job1", srcs[:1], &log); err == nil {
		t.Fatal("a second snapshot over a mounted one must fail")
	}

	// Removed, whether this run or a crashed one took them.
	if err := h.ReleaseLVMSnapshots(ctx, "job1", srcs, &log); err != nil {
		t.Fatalf("release: %v\n%s", err, log.String())
	}
	for _, s := range []string{snap1, snap2} {
		if _, ok := lvsTags(t, s); ok {
			t.Fatalf("%s still exists after the cleanup", s)
		}
	}
	if m, _ := mountedAt(dirs[0]); m != nil {
		t.Fatalf("%s still mounted", dirs[0])
	}
	if err := h.ReleaseLVMSnapshots(ctx, "job1", srcs, &log); err != nil {
		t.Fatalf("a cleanup with nothing left must succeed: %v", err)
	}

	// A volume with the snapshot's name that Diskyard did not make is left alone.
	foreign := domain.LVMSnapshotName("job2", "thin1")
	if out, err := exec.Command("lvcreate", "-qq", "-s", "-n", foreign, vg+"/thin1").CombinedOutput(); err != nil {
		t.Fatalf("lvcreate foreign: %v %s", err, out)
	}
	err = h.ReleaseLVMSnapshots(ctx, "job2", srcs[:1], &log)
	if err == nil || !strings.Contains(err.Error(), "Diskyard did not create it") {
		t.Fatalf("expected the foreign volume to be reported, got %v", err)
	}
	if _, ok := lvsTags(t, vg+"/"+foreign); !ok {
		t.Fatal("the foreign volume was removed")
	}
	_ = exec.Command("lvremove", "-fy", vg+"/"+foreign).Run()

	// Only thin volumes, and only on a folder only root can change.
	if _, err := h.MountLVMSnapshots(ctx, "job3", []domain.LVMSnapshotSource{{Volume: vg + "/thick"}}, &log); err == nil || !strings.Contains(err.Error(), "not a thin LVM volume") {
		t.Fatalf("a regular volume must be refused: %v", err)
	}
	if _, err := h.MountLVMSnapshots(ctx, "job3", []domain.LVMSnapshotSource{{Volume: vg + "/thin1", Mount: "/tmp/dy-snap"}}, &log); err == nil || !strings.Contains(err.Error(), "can be changed by a user other than root") {
		t.Fatalf("a mount below /tmp must be refused: %v", err)
	}
	if _, ok := lvsTags(t, vg+"/"+domain.LVMSnapshotName("job3", "thin1")); ok {
		t.Fatal("a refused mount folder must leave no snapshot behind")
	}
	t.Logf("log:\n%s", log.String())
}
