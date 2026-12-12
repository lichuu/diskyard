package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// --- snap.create: Scheduled ZFS/Btrfs Snapshot + Retention ---

type snapCreateSpec struct {
	ShareName string `json:"shareName"`
	Prefix    string `json:"prefix,omitempty"`
	KeepCount int    `json:"keepCount,omitempty"`
}

type snapshotDriver struct {
	store *store.Store
	host  driver.Host
}

func (d *snapshotDriver) Kind() string { return "snap.create" }

func (d *snapshotDriver) Validate(spec json.RawMessage) error {
	var s snapCreateSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if s.ShareName == "" {
		return errors.New("snap.create requires shareName")
	}
	return nil
}

func (d *snapshotDriver) Run(ctx context.Context, _ string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s snapCreateSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	sh, err := d.store.GetShare(ctx, s.ShareName)
	if err != nil {
		return "", fmt.Errorf("share %q: %w", s.ShareName, err)
	}
	prefix := s.Prefix
	if prefix == "" {
		prefix = "auto"
	}
	name := prefix + "-" + time.Now().UTC().Format("20060102-150405")
	snap, err := d.host.CreateSnapshot(ctx, sh.Name, sh.Path, name)
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(logOut, "Created %s snapshot %s for share %s\n", snap.Backend, snap.Name, sh.Name)
	pruned := 0
	if s.KeepCount > 0 {
		list, err := d.host.ListSnapshots(ctx, sh.Name, sh.Path)
		if err == nil && len(list) > s.KeepCount {
			for _, old := range list[s.KeepCount:] {
				if d.host.DeleteSnapshot(ctx, sh.Name, sh.Path, old.Name) == nil {
					pruned++
					_, _ = fmt.Fprintf(logOut, "Pruned old snapshot %s\n", old.Name)
				}
			}
		}
	}
	return fmt.Sprintf("Created %s (pruned %d)", snap.Name, pruned), nil
}

// --- backup.restic: Scheduled Restic Backup + Forget/Prune ---

type resticBackupSpec struct {
	Repo       string   `json:"repo"`
	SecretName string   `json:"secretName,omitempty"`
	Paths      []string `json:"paths"`
	KeepDaily  int      `json:"keepDaily,omitempty"`
	KeepWeekly int      `json:"keepWeekly,omitempty"`
}

type resticBackupDriver struct {
	store *store.Store
	host  driver.Host
}

func (d *resticBackupDriver) Kind() string { return "backup.restic" }

func (d *resticBackupDriver) Validate(spec json.RawMessage) error {
	var s resticBackupSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if s.Repo == "" || len(s.Paths) == 0 {
		return errors.New("backup.restic requires repo and at least one path")
	}
	for _, p := range s.Paths {
		if err := domain.ValidateAbsPath(p); err != nil {
			return err
		}
	}
	return nil
}

func (d *resticBackupDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s resticBackupSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	pw := ""
	if s.SecretName != "" {
		if b, err := d.store.GetSecret(ctx, s.SecretName); err == nil {
			pw = string(b)
		}
	}
	return d.host.RunResticBackup(ctx, jobID, s.Repo, pw, s.Paths, s.KeepDaily, s.KeepWeekly, logOut)
}

// --- mirror.rclone: Scheduled Cloud Mirror with Max-Delete Guard ---

type cloudMirrorSpec struct {
	ShareName  string `json:"shareName"`
	RemoteName string `json:"remoteName"`
	DestPath   string `json:"destPath"`
	MaxDelete  int    `json:"maxDelete,omitempty"`
	DryRun     bool   `json:"dryRun,omitempty"`
}

type cloudMirrorDriver struct {
	store *store.Store
	host  driver.Host
}

func (d *cloudMirrorDriver) Kind() string { return "mirror.rclone" }

func (d *cloudMirrorDriver) Validate(spec json.RawMessage) error {
	var s cloudMirrorSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if s.ShareName == "" || !domain.RemoteNameRe.MatchString(s.RemoteName) {
		return errors.New("mirror.rclone requires shareName and valid remoteName")
	}
	return nil
}

func (d *cloudMirrorDriver) Run(ctx context.Context, _ string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s cloudMirrorSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	sh, err := d.store.GetShare(ctx, s.ShareName)
	if err != nil {
		return "", fmt.Errorf("share %q: %w", s.ShareName, err)
	}
	return d.host.RunCloudMirror(ctx, sh.Path, s.RemoteName, s.DestPath, s.MaxDelete, s.DryRun, logOut)
}

// --- repl.send: Scheduled ZFS/Btrfs Snapshot Replication ---

type replSendSpec struct {
	ShareName string `json:"shareName"`
	Target    string `json:"target"`
	SSHHost   string `json:"sshHost,omitempty"`
}

type replicationDriver struct {
	store *store.Store
	host  driver.Host
}

func (d *replicationDriver) Kind() string { return "repl.send" }

func (d *replicationDriver) Validate(spec json.RawMessage) error {
	var s replSendSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if s.ShareName == "" || s.Target == "" {
		return errors.New("repl.send requires shareName and target")
	}
	return nil
}

func (d *replicationDriver) Run(ctx context.Context, _ string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s replSendSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	sh, err := d.store.GetShare(ctx, s.ShareName)
	if err != nil {
		return "", fmt.Errorf("share %q: %w", s.ShareName, err)
	}
	return d.host.RunReplication(ctx, sh.Path, s.Target, s.SSHHost, logOut)
}
