package driver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// The commands run as V1 ran them: argument lists without a shell, a fixed
// environment, one after another until one fails.
func TestRunBackupHooksRunsCommandsAsV1Did(t *testing.T) {
	h := NewLinux()
	out := filepath.Join(t.TempDir(), "env")
	var log bytes.Buffer
	err := h.RunBackupHooks(context.Background(), domain.BackupHooksRequest{
		JobID: "j", JobName: "offsite",
		Commands: [][]string{
			{"/bin/sh", "-c", `env | sort > "$0"; echo "$1"`, out, "it's one argument; $HOME is not expanded"},
		},
	}, &log)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	env, _ := os.ReadFile(out)
	got := strings.Fields(string(env))
	var keep []string
	for _, kv := range got {
		if !strings.HasPrefix(kv, "PWD=") && !strings.HasPrefix(kv, "SHLVL=") && !strings.HasPrefix(kv, "_=") {
			keep = append(keep, kv)
		}
	}
	want := "DISKYARD_BACKUP=offsite HOME=/root LC_ALL=C PATH=/usr/sbin:/usr/bin:/sbin:/bin"
	if strings.Join(keep, " ") != want {
		t.Fatalf("environment:\n got %v\nwant %s", keep, want)
	}
	if !strings.Contains(log.String(), "it's one argument; $HOME is not expanded") || !strings.Contains(log.String(), "$ /bin/sh -c ") {
		t.Fatalf("log should show the command and its output:\n%s", log.String())
	}

	log.Reset()
	marker := filepath.Join(t.TempDir(), "second")
	err = h.RunBackupHooks(context.Background(), domain.BackupHooksRequest{JobName: "x", Commands: [][]string{
		{"/bin/sh", "-c", "echo 'Unit app.service not loaded.' >&2; exit 5"},
		{"/bin/touch", marker},
	}}, &log)
	if err == nil || !strings.Contains(err.Error(), "/bin/sh exited with status 5: Unit app.service not loaded") {
		t.Fatalf("expected the status and the error output, got %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the commands after a failed one must not run")
	}

	if err := h.RunBackupHooks(context.Background(), domain.BackupHooksRequest{Commands: [][]string{{"sh", "-c", "true"}}}, nil); err == nil {
		t.Fatal("a command without a full path must be refused")
	}
}

// A stop ends the command and everything it started.
func TestRunBackupHooksStopEndsTheWholeCommand(t *testing.T) {
	h := NewLinux()
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- h.RunBackupHooks(ctx, domain.BackupHooksRequest{Commands: [][]string{
			{"/bin/sh", "-c", `sleep 300 & echo $! > "$0"; wait`, pidFile},
		}}, nil)
	}()
	var pid string
	for i := 0; i < 200 && pid == ""; i++ {
		time.Sleep(10 * time.Millisecond)
		b, _ := os.ReadFile(pidFile)
		pid = strings.TrimSpace(string(b))
	}
	if pid == "" {
		t.Fatal("the command never started")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "was stopped") {
			t.Fatalf("expected a stop, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stop did not end the command")
	}
	for i := 0; i < 100; i++ {
		if _, err := os.Stat("/proc/" + pid); err != nil {
			return
		}
		b, _ := os.ReadFile("/proc/" + pid + "/stat")
		if f := strings.Fields(string(b)); len(f) > 2 && f[2] == "Z" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the command's child %s outlived the stop", pid)
}

// Root mounts a snapshot only on a folder no other user can redirect, that
// is empty and has nothing mounted on it.
func TestPrepareLVMMountDirRefusesUnsafeFolders(t *testing.T) {
	old := lvmMountOwner
	lvmMountOwner = os.Getuid() // root, or the test's own user, owns the folders
	t.Cleanup(func() { lvmMountOwner = old })
	// Below the package folder: /tmp is writable by everyone, so a snapshot
	// may never be mounted below it.
	wd, _ := os.Getwd()
	base, err := os.MkdirTemp(wd, ".lvmtest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	for dir := filepath.Dir(base); dir != "/"; dir = filepath.Dir(dir) {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm()&0o022 != 0 {
			t.Skipf("%s is writable by others; the checks need a private folder", dir)
		}
	}

	good := filepath.Join(base, "good", "vg0", "snap")
	if err := prepareLVMMountDir(good); err != nil {
		t.Fatalf("a private empty folder is fine: %v", err)
	}
	if fi, err := os.Stat(good); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the folder should be made 0700: %v %v", fi, err)
	}
	if err := os.WriteFile(filepath.Join(good, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareLVMMountDir(good); err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Fatalf("a folder with files must be refused: %v", err)
	}

	gw := filepath.Join(base, "gw")
	if err := os.MkdirAll(filepath.Join(gw, "snap"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gw, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := prepareLVMMountDir(filepath.Join(gw, "snap")); err == nil || !strings.Contains(err.Error(), gw+" can be changed by a user other than root") {
		t.Fatalf("a group-writable parent must be refused: %v", err)
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "good"), link); err != nil {
		t.Fatal(err)
	}
	if err := prepareLVMMountDir(filepath.Join(link, "x")); err == nil || !strings.Contains(err.Error(), link+" is not a folder") {
		t.Fatalf("a path through a symlink must be refused: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(good, "x")); !os.IsNotExist(err) {
		t.Errorf("a refused mount folder was created behind the link: %v", err)
	}
}

func TestReleaseLeavesAForeignMountAlone(t *testing.T) {
	mi := filepath.Join(t.TempDir(), "mountinfo")
	old := lvmMountinfoPath
	lvmMountinfoPath = mi
	t.Cleanup(func() { lvmMountinfoPath = old })
	src := domain.LVMSnapshotSource{Volume: "vg0/data", Mount: "/mnt/snap"}
	if err := os.WriteFile(mi, []byte("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n50 22 8:2 / /mnt/snap rw - ext4 /dev/sdb1 rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := NewLinux().ReleaseLVMSnapshots(context.Background(), "j", []domain.LVMSnapshotSource{src}, nil)
	if err == nil || !strings.Contains(err.Error(), "/dev/sdb1 is mounted on /mnt/snap, not the snapshot of vg0/data") {
		t.Fatalf("expected the foreign mount to be reported, got %v", err)
	}
}

// Only a volume that is not there needs no removing: lvs has the same exit
// status when it could not look.
func TestReleaseReportsASnapshotItCannotSee(t *testing.T) {
	dir := t.TempDir()
	mi, calls := filepath.Join(dir, "mountinfo"), filepath.Join(dir, "calls")
	oldInfo, oldTools := lvmMountinfoPath, toolDirs
	lvmMountinfoPath, toolDirs = mi, []string{dir}
	t.Cleanup(func() { lvmMountinfoPath, toolDirs = oldInfo, oldTools })
	src := domain.LVMSnapshotSource{Volume: "vg0/data", Mount: "/mnt/snap"}
	snap := "vg0/" + domain.LVMSnapshotName("j", "data")
	if err := errors.Join(os.WriteFile(mi, nil, 0o644),
		os.WriteFile(filepath.Join(dir, "lvremove"), []byte("#!/bin/sh\necho \"$*\" >>"+calls+"\n"), 0o755)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, lvs, err, removed string }{
		{"there", "echo '  " + domain.LVMSnapshotTag + "'", "", "-fy -- " + snap + "\n"},
		{"gone", `echo '  Failed to find logical volume "` + snap + `"' >&2; exit 5`, "", ""},
		{"its group is gone", `echo '  Volume group "vg0" not found' >&2; exit 5`, "", ""},
		{"another volume is not found", `echo '  Failed to find logical volume "vg0/data"' >&2; exit 5`, "can't tell whether the snapshot " + snap + " is still there", ""},
		{"no lock", "echo \"  Can't get lock for vg0\" >&2; exit 5", "Can't get lock for vg0", ""},
		{"no message", "exit 5", "exit status 5", ""},
		{"killed", "kill -9 $$", "is still there", ""},
	} {
		if err := errors.Join(os.WriteFile(filepath.Join(dir, "lvs"), []byte("#!/bin/sh\n"+tc.lvs+"\n"), 0o755), os.WriteFile(calls, nil, 0o644)); err != nil {
			t.Fatal(err)
		}
		err := NewLinux().ReleaseLVMSnapshots(t.Context(), "j", []domain.LVMSnapshotSource{src}, nil)
		if (err != nil || tc.err != "") && (err == nil || tc.err == "" || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got, _ := os.ReadFile(calls); string(got) != tc.removed {
			t.Errorf("%s: lvremove ran with %q", tc.name, got)
		}
	}
}
