package driver

import (
	"context"
	"fmt"
	"io"

	"diskyard/internal/domain"
)

// The mock's commands before and after a backup and its LVM snapshots. It
// runs no program: it logs each command, as the real host does, and fails
// one only when a test says so. Its LVM volumes are the demo's: each LVM
// pool holds one regular (thick) volume, "data", which the real host
// refuses to snapshot as Diskyard snapshots thin volumes only; a test adds
// thin ones with AddThinVolume.

type mockBackupHooks struct {
	failing map[string]string // program -> its error output
	ran     []string          // every command run, as shown in the log
	thin    map[string]bool   // vg/lv
	snaps   map[string]string // vg/snapshot -> the folder it is mounted on, "" when not
}

func (m *MockHost) backupHooks() *mockBackupHooks {
	ex := m.ensureExtra()
	if ex.backupHooks == nil {
		ex.backupHooks = &mockBackupHooks{failing: map[string]string{}, thin: map[string]bool{}, snaps: map[string]string{}}
	}
	return ex.backupHooks
}

// FailBackupHook makes every later run of program fail with msg.
func (m *MockHost) FailBackupHook(program, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.backupHooks().failing[program] = msg
}

// BackupHooksRan lists the commands run so far, oldest first.
func (m *MockHost) BackupHooksRan() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.backupHooks().ran...)
}

// AddThinVolume adds a thin LVM volume "vg/lv" that can be snapshotted.
func (m *MockHost) AddThinVolume(volume string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.backupHooks().thin[volume] = true
}

// LVMSnapshots lists the snapshots that exist, "vg/name" to the folder each
// is mounted on ("" when it is not).
func (m *MockHost) LVMSnapshots() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for k, v := range m.backupHooks().snaps {
		out[k] = v
	}
	return out
}

func (m *MockHost) RunBackupHooks(ctx context.Context, req domain.BackupHooksRequest, logOut io.Writer) error {
	if err := domain.ValidateBackupHooks(req.Commands, nil); err != nil {
		return err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	for _, argv := range req.Commands {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := displayArgv(argv)
		_, _ = fmt.Fprintf(logOut, "$ %s\n", line)
		m.mu.Lock()
		bh := m.backupHooks()
		bh.ran = append(bh.ran, line)
		msg, fails := bh.failing[argv[0]]
		m.mu.Unlock()
		if fails {
			_, _ = fmt.Fprintf(logOut, "  %s\n  exit status 1\n", msg)
			return fmt.Errorf("%s exited with status 1: %s", argv[0], msg)
		}
		_, _ = fmt.Fprintf(logOut, "  exit status 0\n")
	}
	return nil
}

func (m *MockHost) MountLVMSnapshots(ctx context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) ([]string, error) {
	if err := domain.ValidateLVMSnapshotSources(srcs, nil); err != nil {
		return nil, err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	bh := m.backupHooks()
	var dirs []string
	for _, s := range srcs {
		if err := ctx.Err(); err != nil {
			return dirs, err
		}
		vg, lv := domain.SplitLVMVolume(s.Volume)
		if !bh.thin[s.Volume] {
			if lv == "data" && m.poolIndex("lvm", vg) >= 0 {
				return dirs, fmt.Errorf("%s is not a thin LVM volume (its layout is \"linear\"): Diskyard snapshots thin volumes only", s.Volume)
			}
			return dirs, fmt.Errorf("LVM volume %s: lvs exited with status 5: Failed to find logical volume \"%s\"", s.Volume, s.Volume)
		}
		snap := vg + "/" + domain.LVMSnapshotName(jobID, lv)
		if _, ok := bh.snaps[snap]; ok {
			return dirs, fmt.Errorf("lvcreate exited with status 5: Logical Volume %q already exists in volume group %q", domain.LVMSnapshotName(jobID, lv), vg)
		}
		dir := domain.LVMSnapshotMountDir(jobID, s)
		for other, at := range bh.snaps {
			if at == dir {
				return dirs, fmt.Errorf("/dev/%s is already mounted on %s", other, dir)
			}
		}
		_, _ = fmt.Fprintf(logOut, "$ lvcreate -qq -s -n %s --addtag %s -- %s\n", domain.LVMSnapshotName(jobID, lv), domain.LVMSnapshotTag, s.Volume)
		bh.snaps[snap] = ""
		_, _ = fmt.Fprintf(logOut, "$ mount -o %s -- /dev/%s %s\n", domain.LVMSnapshotMountOptions(s), snap, dir)
		bh.snaps[snap] = dir
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func (m *MockHost) ReleaseLVMSnapshots(_ context.Context, jobID string, srcs []domain.LVMSnapshotSource, logOut io.Writer) error {
	if err := domain.ValidateLVMSnapshotSources(srcs, nil); err != nil {
		return err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	bh := m.backupHooks()
	for _, s := range srcs {
		vg, lv := domain.SplitLVMVolume(s.Volume)
		snap := vg + "/" + domain.LVMSnapshotName(jobID, lv)
		dir, ok := bh.snaps[snap]
		if !ok {
			continue
		}
		if dir != "" {
			_, _ = fmt.Fprintf(logOut, "$ umount -- %s\n", dir)
		}
		_, _ = fmt.Fprintf(logOut, "$ lvremove -fy -- %s\n", snap)
		delete(bh.snaps, snap)
	}
	return nil
}
