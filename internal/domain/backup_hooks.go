package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// A restic backup job may run commands before and after the backup, and may
// back up LVM volumes through a snapshot. Both run as root in diskyardd, as
// they did in V1 (internal/system/backupjob.go, internal/job/job.go there):
//
//   - The commands before run one after another once any snapshot a crashed
//     run left has been cleaned up; the first that fails stops the run.
//   - Each LVM volume is then snapshotted (thin volumes only, as in V1, so no
//     size is given), the snapshot activated and mounted read-only, and the
//     mount backed up with the job's folders in one restic snapshot.
//   - The commands after run whenever the commands before were reached,
//     after a failure or a stop too, so a service stopped before is started
//     again. Their failure is added to an earlier one.
//   - Last, every snapshot is unmounted and removed, after a failure or a
//     stop too. What a crashed run left is removed at the start of the next.
//
// Each command is a list: an absolute program path and its arguments. There
// is no shell. It sees only LC_ALL=C, PATH=/usr/sbin:/usr/bin:/sbin:/bin,
// HOME=/root and DISKYARD_BACKUP=<the job's name>, and is stopped after an
// hour.

// BackupHooksRequest is one list of commands to run for a job.
type BackupHooksRequest struct {
	JobID string `json:"jobId"`
	// JobName is passed to the commands as DISKYARD_BACKUP.
	JobName  string     `json:"jobName"`
	Commands [][]string `json:"commands"`
}

// LVMSnapshotSource is an LVM volume a backup job reads through a
// read-only snapshot.
type LVMSnapshotSource struct {
	// Volume is "volume-group/logical-volume", a thin volume.
	Volume string `json:"volume"`
	// Mount is where the snapshot is mounted and so the path restic records;
	// empty means LVMSnapshotDefaultBase/<volume group>/<snapshot name>.
	Mount string `json:"mount,omitempty"`
	// MountOptions are mount's -o; empty means LVMSnapshotDefaultOptions.
	// The snapshot is always mounted ro,nosuid,nodev before these.
	MountOptions string `json:"mountOptions,omitempty"`
}

const (
	MaxBackupHooks    = 16
	MaxBackupHookArgs = 64
	maxHookArgLen     = 4096
	// LVMSnapshotDefaultOptions is V1's default: read-only, and no journal
	// replay, which an ext4 snapshot of a mounted volume would otherwise need.
	LVMSnapshotDefaultOptions = "ro,noload"
	// LVMSnapshotDefaultBase holds the snapshots' default mount points. It is
	// root's alone, so the web service cannot redirect a mount.
	LVMSnapshotDefaultBase = "/run/diskyard-lvm"
	// LVMSnapshotTag marks the snapshots Diskyard takes: only a volume with
	// this tag is ever removed by a cleanup.
	LVMSnapshotTag = "diskyard_backup"
	// maxLVMName is LVM's limit on a volume name; the device-mapper name
	// (vg-lv, dashes doubled) has the same limit.
	maxLVMName      = 127
	maxLVMSnapshots = 64
)

var (
	lvmNameRe    = regexp.MustCompile(`^[A-Za-z0-9+_.][A-Za-z0-9+_.-]*$`)
	mountOptRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9,=._-]{0,255}$`)
	lvmReserved  = []string{"_cdata", "_cmeta", "_corig", "_iorig", "_mimage", "_mlog", "_pmspare", "_rimage", "_rmeta", "_tdata", "_tmeta", "_vdata", "_vorigin", "_wcorig"}
	writableOpts = map[string]bool{"rw": true, "suid": true, "dev": true}
)

// ValidateBackupHooks checks the commands before and after a backup.
func ValidateBackupHooks(before, after [][]string) error {
	if len(before) > MaxBackupHooks || len(after) > MaxBackupHooks {
		return fmt.Errorf("at most %d commands before and %d after the backup", MaxBackupHooks, MaxBackupHooks)
	}
	for _, list := range [][][]string{before, after} {
		for _, h := range list {
			if err := validateBackupHook(h); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateBackupHook(h []string) error {
	if len(h) == 0 {
		return errors.New("a command must not be empty")
	}
	if len(h) > MaxBackupHookArgs {
		return fmt.Errorf("a command may have at most %d arguments", MaxBackupHookArgs)
	}
	if len(h[0]) > maxHookArgLen || ValidateAbsPath(h[0]) != nil || h[0] == "/" {
		return fmt.Errorf("a command must start with the program's full path, such as /usr/bin/systemctl, got %q", h[0])
	}
	for _, a := range h[1:] {
		if len(a) > maxHookArgLen || hasControl(a) {
			return fmt.Errorf("an argument of %s is over %d bytes or holds a control character", h[0], maxHookArgLen)
		}
	}
	return nil
}

// SplitLVMVolume splits "vg/lv".
func SplitLVMVolume(v string) (vg, lv string) {
	vg, lv, _ = strings.Cut(v, "/")
	return vg, lv
}

func validLVMName(n string) bool {
	if len(n) == 0 || len(n) > maxLVMName || n == "." || n == ".." || !lvmNameRe.MatchString(n) {
		return false
	}
	if strings.HasPrefix(n, "snapshot") || strings.HasPrefix(n, "pvmove") {
		return false
	}
	for _, r := range lvmReserved {
		if strings.Contains(n, r) {
			return false
		}
	}
	return true
}

// lvmDMName is the device-mapper name LVM gives vg/lv.
func lvmDMName(vg, lv string) string {
	return strings.ReplaceAll(vg, "-", "--") + "-" + strings.ReplaceAll(lv, "-", "--")
}

// LVMSnapshotName is the name of the snapshot a job takes of lv: the same
// for every run of the job, so a run finds what a crashed one left.
func LVMSnapshotName(jobID, lv string) string {
	sum := sha256.Sum256([]byte(jobID))
	return "diskyard-" + hex.EncodeToString(sum[:])[:10] + "-" + lv
}

// LVMSnapshotDevice is the snapshot's device path, as mounted.
func LVMSnapshotDevice(jobID, volume string) string {
	vg, lv := SplitLVMVolume(volume)
	return "/dev/" + vg + "/" + LVMSnapshotName(jobID, lv)
}

// LVMSnapshotMapperPath is the snapshot's device as /proc/self/mountinfo
// names it.
func LVMSnapshotMapperPath(jobID, volume string) string {
	vg, lv := SplitLVMVolume(volume)
	return "/dev/mapper/" + lvmDMName(vg, LVMSnapshotName(jobID, lv))
}

// LVMSnapshotMountDir is where the job mounts the snapshot of s.
func LVMSnapshotMountDir(jobID string, s LVMSnapshotSource) string {
	if s.Mount != "" {
		return s.Mount
	}
	vg, lv := SplitLVMVolume(s.Volume)
	return filepath.Join(LVMSnapshotDefaultBase, vg, LVMSnapshotName(jobID, lv))
}

// LVMSnapshotMountOptions is mount's -o for s: never writable, no set-user-ID
// programs, no device files.
func LVMSnapshotMountOptions(s LVMSnapshotSource) string {
	opts := s.MountOptions
	if opts == "" {
		opts = LVMSnapshotDefaultOptions
	}
	return "ro,nosuid,nodev," + opts
}

// ValidateLVMSnapshotSources checks a job's LVM sources against each other
// and against the folders it also backs up.
func ValidateLVMSnapshotSources(srcs []LVMSnapshotSource, paths []string) error {
	if len(srcs) > maxLVMSnapshots {
		return fmt.Errorf("at most %d LVM volumes", maxLVMSnapshots)
	}
	volumes := map[string]bool{}
	mounts := map[string]string{}
	for _, s := range srcs {
		vg, lv := SplitLVMVolume(s.Volume)
		if strings.Count(s.Volume, "/") != 1 || !validLVMName(vg) || !validLVMName(lv) {
			return fmt.Errorf("an LVM volume must be volume-group/logical-volume, each a valid LVM name, got %q", s.Volume)
		}
		// The snapshot name is diskyard-<10 hex digits>-<lv>, whatever the job.
		snap := LVMSnapshotName("", lv)
		if !validLVMName(snap) || len(lvmDMName(vg, snap)) > maxLVMName {
			return fmt.Errorf("the name of the snapshot of %s would be too long for LVM; shorten the volume's name", s.Volume)
		}
		if volumes[s.Volume] {
			return fmt.Errorf("LVM volume %s is listed twice", s.Volume)
		}
		volumes[s.Volume] = true
		if s.Mount != "" {
			if err := ValidateAbsPath(s.Mount); err != nil || s.Mount == "/" {
				return fmt.Errorf("the folder to mount %s on must be a clean absolute path other than /, got %q", s.Volume, s.Mount)
			}
			if pathUnderDir(s.Mount, LVMSnapshotDefaultBase) {
				return fmt.Errorf("the folder to mount %s on can't be inside %s, which Diskyard manages; leave it empty to use it", s.Volume, LVMSnapshotDefaultBase)
			}
			if prev, ok := mounts[s.Mount]; ok {
				return fmt.Errorf("%s and %s are both mounted on %s", prev, s.Volume, s.Mount)
			}
			mounts[s.Mount] = s.Volume
		}
		if s.MountOptions != "" {
			if !mountOptRe.MatchString(s.MountOptions) {
				return fmt.Errorf("mount options for %s must be a comma-separated list such as ro,noload, got %q", s.Volume, s.MountOptions)
			}
			for _, o := range strings.Split(s.MountOptions, ",") {
				if writableOpts[o] {
					return fmt.Errorf("mount option %q is not allowed: a snapshot is always mounted read-only, without set-user-ID programs or devices", o)
				}
			}
		}
	}
	// A snapshot mounted over, inside or around a folder the job backs up
	// would hide that folder's files, or back them up twice.
	for m, v := range mounts {
		for o := range mounts {
			if o != m && pathUnderDir(o, m) {
				return fmt.Errorf("the mount folder %s of %s is inside %s", o, mounts[o], m)
			}
		}
		for _, p := range paths {
			if pathUnderDir(m, p) || pathUnderDir(p, m) {
				return fmt.Errorf("the mount folder %s of %s overlaps the folder %s this job backs up; pick another folder", m, v, p)
			}
		}
	}
	return nil
}

func pathUnderDir(p, dir string) bool {
	return dir == "/" || p == dir || strings.HasPrefix(p, dir+"/")
}
