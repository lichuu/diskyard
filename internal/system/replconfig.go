package system

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"diskyard/internal/model"
)

// ReplicationConfig is one entry of "replications": a share whose
// snapshots diskyard sends to another pool or another server. One per
// share. See DESIGN.md, "Replication to another server".
type ReplicationConfig struct {
	Share  string            `json:"share"`
	Target ReplicationTarget `json:"target"`
	// Schedule, when set, runs the replication at its own times. Nil runs
	// it after each scheduled snapshot of the share.
	Schedule *JobSchedule `json:"schedule,omitempty"`
	// LimitKiB caps the transfer at that many KiB a second; 0 is no limit.
	LimitKiB int `json:"limit_kib,omitempty"`
	// Keep, when set, prunes the copy: of the scheduled snapshots diskyard
	// sent, the copy keeps as the rule says (the snapshot keep rule's
	// shape). Nil keeps everything sent.
	Keep *SnapshotKeep `json:"keep,omitempty"`
}

// ReplicationTarget is where a copy lives: on this server when Host is
// empty, else on Host over SSH as User. Exactly one of Dataset (ZFS) and
// Path (Btrfs) is set.
type ReplicationTarget struct {
	Host    string `json:"host,omitempty"`
	Port    int    `json:"port,omitempty"`
	User    string `json:"user,omitempty"`
	Dataset string `json:"dataset,omitempty"`
	Path    string `json:"path,omitempty"`
}

// Local reports whether the copy is on this server.
func (t ReplicationTarget) Local() bool { return t.Host == "" }

// SSHPort is Port, or 22.
func (t ReplicationTarget) SSHPort() int {
	if t.Port == 0 {
		return 22
	}
	return t.Port
}

// Where is the dataset or folder on the far side.
func (t ReplicationTarget) Where() string {
	if t.Dataset != "" {
		return t.Dataset
	}
	return t.Path
}

// String names the target the way people write it: tank/copies/media on
// this server, or diskyard@backup.example.com:tank/copies/media (with
// :PORT after the host when it is not 22).
func (t ReplicationTarget) String() string {
	if t.Local() {
		return t.Where()
	}
	host := t.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if t.SSHPort() != 22 {
		host += ":" + strconv.Itoa(t.SSHPort())
	}
	return t.User + "@" + host + ":" + t.Where()
}

// Server names the far server alone: backup.example.com, or
// backup.example.com:2222; "this server" when local.
func (t ReplicationTarget) Server() string {
	if t.Local() {
		return "this server"
	}
	if t.SSHPort() != 22 {
		h := t.Host
		if strings.Contains(h, ":") {
			h = "[" + h + "]"
		}
		return h + ":" + strconv.Itoa(t.SSHPort())
	}
	return t.Host
}

const (
	maxReplicationEntries = 256
	// MaxReplicationLimitKiB caps limit_kib: 1 TiB a second.
	MaxReplicationLimitKiB = 1 << 30
)

// ValidateTarget checks a target alone; the message names what is wrong
// without a prefix.
func ValidateTarget(t ReplicationTarget) error {
	switch {
	case t.Dataset != "" && t.Path != "":
		return fmt.Errorf("give a dataset (ZFS) or a folder (Btrfs), not both")
	case t.Dataset == "" && t.Path == "":
		return fmt.Errorf("give the dataset (ZFS) or the folder (Btrfs) the copy goes in")
	case t.Dataset != "":
		if err := model.ValidateZFSDataset(t.Dataset); err != nil {
			return err
		}
	default:
		if err := model.ValidateBtrfsTarget(t.Path); err != nil {
			return err
		}
	}
	if t.Local() {
		if t.User != "" || t.Port != 0 {
			return fmt.Errorf("a copy on this server has no user or port; give a host to send it to another server")
		}
		return nil
	}
	if err := model.ValidateReplHost(t.Host); err != nil {
		return err
	}
	if err := model.ValidateSSHUser(t.User); err != nil {
		return err
	}
	return model.ValidatePort(t.Port)
}

// ValidateReplications checks the "replications" list.
func ValidateReplications(list []ReplicationConfig) error {
	if len(list) > maxReplicationEntries {
		return fmt.Errorf("config: at most %d replications entries may be listed, got %d", maxReplicationEntries, len(list))
	}
	seen := map[string]bool{}
	for i, c := range list {
		where := fmt.Sprintf("config: replications entry %d", i+1)
		if !model.ValidName(c.Share) {
			return fmt.Errorf("%s: share %q is not a share name", where, c.Share)
		}
		where += " (" + c.Share + ")"
		if err := ValidateTarget(c.Target); err != nil {
			return fmt.Errorf("%s: target: %w", where, err)
		}
		if c.Schedule != nil {
			if err := validSchedule(*c.Schedule); err != nil {
				return fmt.Errorf("%s: schedule: %w", where, err)
			}
		}
		if c.LimitKiB < 0 || c.LimitKiB > MaxReplicationLimitKiB {
			return fmt.Errorf("%s: limit_kib must be 0 to %d, got %d", where, MaxReplicationLimitKiB, c.LimitKiB)
		}
		if c.Keep != nil {
			any := false
			for _, p := range model.SnapPeriods {
				n := c.Keep.Of(p)
				if n < 0 || n > MaxSnapshotKeep {
					return fmt.Errorf("%s: keep.%s must be 0 to %d, got %d", where, p, MaxSnapshotKeep, n)
				}
				any = any || n > 0
			}
			if !any {
				return fmt.Errorf("%s: keep must keep at least one period; leave keep out to keep every snapshot sent", where)
			}
		}
		key := strings.ToLower(c.Share)
		if seen[key] {
			return fmt.Errorf("%s: share %s is listed twice; a share has one replication", where, c.Share)
		}
		seen[key] = true
	}
	return nil
}

// replTools are the programs a replication runs (internal/repl), apart
// from the other allowlists; repl.CheckCommand allows each only in fixed
// shapes.
var replTools = map[string]bool{"zfs": true, "btrfs": true, "ssh": true, "ssh-keyscan": true, "ssh-keygen": true}

// ReplToolPath returns the absolute path of a replication tool, found in
// the fixed system directories, or "" when it is not installed.
func ReplToolPath(tool string) string { return findTool(replTools, tool) }

// ReplToolDir reports whether program is a replication tool in one of the
// fixed tool directories.
func ReplToolDir(program string) bool {
	if !replTools[filepath.Base(program)] || filepath.Clean(program) != program {
		return false
	}
	for _, d := range toolDirs {
		if filepath.Dir(program) == d {
			return true
		}
	}
	return false
}

// Data reads the fake volumes as they are now.
func (f *FakeVolumes) Data() (FakeVolumeData, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.load()
}

// ReplicationEntry finds the "replications" entry of a share, ignoring
// case.
func (c Config) ReplicationEntry(share string) (ReplicationConfig, bool) {
	for _, e := range c.Replications {
		if strings.EqualFold(e.Share, share) {
			return e, true
		}
	}
	return ReplicationConfig{}, false
}
