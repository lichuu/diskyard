package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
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

// A snapshot job owns exactly the snapshots it named itself:
//
//	<prefix>-<job id>_<UTC time>     e.g. auto-3f9a1c2b4d5e6f70_20261211-020000
//
// The '_' before the time is what Windows Previous Versions splits the name
// at (domain.SnapDelimiter), so any '_' in the prefix or the job id is
// written as '-'. Before Previous Versions could list them, jobs named their
// snapshots <prefix>-<job id>-<UTC time>; a job still owns those, and
// retention removes them as they age out.
//
// Retention looks at nothing else. Snapshots taken by hand, replication's
// repl-* snapshots (the next incremental send needs one, and replication
// removes the rest itself) and the snapshots of another job on the same share,
// even one with the same prefix, are never counted and never deleted.

var snapPrefixRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

func jobSnapshotStem(prefix, jobID string) string {
	if prefix == "" {
		prefix = "auto"
	}
	return domain.VersionsLabel(prefix+"-"+jobID) + domain.SnapDelimiter
}

func legacyJobSnapshotStem(prefix, jobID string) string {
	if prefix == "" {
		prefix = "auto"
	}
	return prefix + "-" + jobID + "-"
}

func jobOwnsSnapshot(prefix, jobID, name string) bool {
	return domain.OwnsSnapshot(jobSnapshotStem(prefix, jobID), name) ||
		domain.OwnsSnapshot(legacyJobSnapshotStem(prefix, jobID), name)
}

func (d *snapshotDriver) Validate(spec json.RawMessage) error {
	var s snapCreateSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	if s.ShareName == "" {
		return errors.New("snap.create requires shareName")
	}
	if s.Prefix != "" && !snapPrefixRe.MatchString(s.Prefix) {
		return errors.New("snap.create prefix must be 1-32 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if s.KeepCount < 0 {
		return errors.New("snap.create keepCount must not be negative")
	}
	return nil
}

func (d *snapshotDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s snapCreateSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	sh, err := d.store.GetShare(ctx, s.ShareName)
	if err != nil {
		return "", fmt.Errorf("share %q: %w", s.ShareName, err)
	}
	stem := jobSnapshotStem(s.Prefix, jobID)
	snap, err := d.host.CreateSnapshot(ctx, sh.Name, sh.Path, stem+time.Now().UTC().Format(domain.SnapTimeLayout))
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(logOut, "Created %s snapshot %s for share %s\n", snap.Backend, snap.Name, sh.Name)
	pruned := 0
	if s.KeepCount > 0 {
		list, err := d.host.ListSnapshots(ctx, sh.Name, sh.Path) // newest first
		if err != nil {
			return "", fmt.Errorf("created %s, but could not list snapshots to prune old ones: %w", snap.Name, err)
		}
		kept := 0
		for _, old := range list {
			if !jobOwnsSnapshot(s.Prefix, jobID, old.Name) {
				continue
			}
			if kept < s.KeepCount {
				kept++
				continue
			}
			if err := d.host.DeleteSnapshot(ctx, sh.Name, sh.Path, old.Name); err != nil {
				_, _ = fmt.Fprintf(logOut, "Could not prune old snapshot %s: %v\n", old.Name, err)
				continue
			}
			pruned++
			_, _ = fmt.Fprintf(logOut, "Pruned old snapshot %s\n", old.Name)
		}
	}
	return fmt.Sprintf("Created %s (pruned %d)", snap.Name, pruned), nil
}

// --- backup.restic: Scheduled Restic Backup + Forget/Prune ---

type resticBackupSpec struct {
	Repo       string   `json:"repo"`
	SecretName string   `json:"secretName,omitempty"`
	ShareID    string   `json:"shareId,omitempty"`
	Paths      []string `json:"paths,omitempty"`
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
	hasShare, hasPaths := s.ShareID != "", len(s.Paths) > 0
	if s.Repo == "" || hasShare == hasPaths {
		return errors.New("backup.restic requires a repo and exactly one source: shareId or paths")
	}
	for _, p := range s.Paths {
		if err := domain.ValidateAbsPath(p); err != nil {
			return err
		}
	}
	return validateRepoSecretName("backup.restic", s.SecretName)
}

// validateRepoSecretName limits the secret a repository job may load to the
// ones minted for jobs ("job:<id>:secret") or repositories ("restic:<repo>").
// Without it, anyone who can create jobs (jobs:run) could hand the admin
// password hash, the OIDC client secret or an alert token to a backup tool
// that sends it to a server they control (PBS_PASSWORD, for one).
func validateRepoSecretName(kind, name string) error {
	if name == "" || strings.HasPrefix(name, "job:") || strings.HasPrefix(name, "restic:") {
		return nil
	}
	return fmt.Errorf("%s secretName must reference a job or restic repository secret", kind)
}

func (d *resticBackupDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s resticBackupSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	if s.ShareID != "" {
		path, err := d.store.SharePathByID(ctx, s.ShareID)
		if err != nil {
			return "", fmt.Errorf("cannot resolve backup share %q: %w", s.ShareID, err)
		}
		s.Paths = []string{path}
	}
	if err := validateRepoSecretName("backup.restic", s.SecretName); err != nil {
		return "", err
	}
	pw := ""
	if s.SecretName != "" {
		if b, err := d.store.GetSecret(ctx, s.SecretName); err == nil {
			pw = string(b)
		}
	}
	return d.host.RunResticBackup(ctx, jobID, s.Repo, RepoCredentials(ctx, d.store, "restic", s.Repo, pw), s.Paths, s.KeepDaily, s.KeepWeekly, logOut)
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
	if s.MaxDelete < 0 {
		return errors.New("maxDelete cannot be negative")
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

func (d *replicationDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s replSendSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	sh, err := d.store.GetShare(ctx, s.ShareName)
	if err != nil {
		return "", fmt.Errorf("share %q: %w", s.ShareName, err)
	}
	return d.host.RunReplication(ctx, jobID, sh.Path, s.Target, s.SSHHost, logOut)
}
