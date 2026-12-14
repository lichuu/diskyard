//go:build linux

package driver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// TestObserveAssignmentRealLoopDevice observes a filesystem the kernel really
// mounted, so the reads the observation makes for real — the mount table, the
// directory's own stat, the superblock, the device list — are checked against a
// real kernel and a real mkfs rather than against recorded output. It needs
// root, a loop device and mkfs.ext4, and skips when any of those are missing,
// so it runs on a machine set up for it and quietly nowhere else. Nothing here
// touches a real disk: the storage is a file in a temporary directory. The
// setup commands run outside the driver's allowlisted tool runner on purpose;
// they set the scene and are not what is being tested.
func TestObserveAssignmentRealLoopDevice(t *testing.T) {
	// Asked for by name: a loop device made in a container belongs to the
	// host's kernel, and a desktop that mounts new disks by itself will
	// mount this one and keep it attached after the test.
	if os.Getenv("DISKYARD_LOOP_TEST") == "" {
		t.Skip("set DISKYARD_LOOP_TEST=1 to format and mount a loop device")
	}
	if os.Geteuid() != 0 {
		t.Skip("mounting needs root")
	}
	const uuid = "2f6c1d8a-7b3e-4a55-9c11-64e8d2b0f77a"
	root := t.TempDir()
	img := filepath.Join(root, "assignment.img")
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(64 << 20); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	if out, err := run("mkfs.ext4", "-q", "-U", uuid, "-L", "probe", img); err != nil {
		t.Skipf("mkfs.ext4: %v %s", err, out)
	}
	out, err := run("losetup", "-f", "--show", img)
	if err != nil {
		t.Skipf("loop device: %v %s", err, out)
	}
	loop := strings.TrimSpace(out)
	t.Cleanup(func() { run("losetup", "-d", loop) })

	mnt := filepath.Join(root, "data")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	// Mounted read-only, which is also how a filesystem the kernel remounted
	// read-only after an error arrives.
	if out, err := run("mount", "-o", "ro", loop, mnt); err != nil {
		t.Skipf("mount %s: %v %s", loop, err, out)
	}
	t.Cleanup(func() { run("umount", mnt) })

	got, err := observeAssignment(context.Background(), mnt, linuxIdentityEnv())
	if err != nil {
		t.Fatal(err)
	}
	if got.Problem != "" {
		t.Fatalf("problem reported: %s", got.Problem)
	}
	if !got.Found || !got.OwnMount || !got.ReadOnly {
		t.Errorf("found=%v ownMount=%v readOnly=%v, want all true", got.Found, got.OwnMount, got.ReadOnly)
	}
	if got.FSType != "ext4" || got.FSUUID != uuid || got.FSLabel != "probe" {
		t.Errorf("filesystem = %s %s %q, want ext4 %s %q", got.FSType, got.FSUUID, got.FSLabel, uuid, "probe")
	}
	if got.MountPoint != mnt {
		t.Errorf("mount point = %q, want %q", got.MountPoint, mnt)
	}
	if got.DirDevice == 0 || got.DirInode == 0 {
		t.Errorf("dir stat = dev %d ino %d, want the mounted filesystem's own", got.DirDevice, got.DirInode)
	}
	if got.PoolKind != "single" || len(got.Members) != 1 {
		t.Fatalf("pool = %q with %d members, want one device: %+v", got.PoolKind, len(got.Members), got.Members)
	}
	if got.Members[0].DevicePath != loop {
		t.Errorf("member = %q, want %s", got.Members[0].DevicePath, loop)
	}
	// A loop device has no serial, WWN or by-id name, so nothing on the machine
	// says which disk this is, and a filesystem uuid on its own cannot claim the
	// approved storage.
	v := domain.CompareAssignment(approvedAs(got), got)
	if v.Kind != domain.VerdictAmbiguous || !strings.Contains(v.Reason, "no stable id") {
		t.Errorf("verdict = %q: %s, want ambiguous for want of a hardware id", v.Kind, v.Reason)
	}
}

// run runs a setup command and returns what it printed.
func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			var ee *exec.Error
			if errors.As(err, &ee) {
				msg = ee.Err.Error()
			} else {
				msg = err.Error()
			}
		}
		return string(out), errors.New(msg)
	}
	return string(out), nil
}
