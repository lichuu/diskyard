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
	guard, err := checkSources(ctx, d.store, d.host, jobID, []string{sh.Path}, guardOptions{
		role: "share", nothingDone: "No snapshot was taken and none was removed.",
	}, logOut)
	if err != nil {
		return "", err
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
	guard.succeeded(ctx, logOut)
	return fmt.Sprintf("Created %s (pruned %d)", snap.Name, pruned), nil
}

// --- backup.restic: Scheduled Restic Backup + Forget/Prune ---

type backupSpec struct {
	Repo string `json:"repo"`
	// Engine is the program that makes the backups: "restic" or "rustic".
	// A job without it uses restic (backup_program.go).
	Engine      string   `json:"engine,omitempty"`
	SecretName  string   `json:"secretName,omitempty"`
	ShareID     string   `json:"shareId,omitempty"`
	Paths       []string `json:"paths,omitempty"`
	KeepDaily   int      `json:"keepDaily,omitempty"`
	KeepWeekly  int      `json:"keepWeekly,omitempty"`
	KeepMonthly int      `json:"keepMonthly,omitempty"`
	// PruneEvery is how often the data of forgotten snapshots is removed:
	// "" after every run, "week" at most once a week.
	PruneEvery string   `json:"pruneEvery,omitempty"`
	Exclude    []string `json:"exclude,omitempty"`
	// Settings also backs up Diskyard's own database and master key.
	Settings bool `json:"settings,omitempty"`
	// Before and After are commands run as root before and after the
	// backup; LVMSnapshots are thin LVM volumes backed up through a
	// read-only snapshot (backup_hooks.go). Only an admin may set them.
	Before       [][]string                 `json:"before,omitempty"`
	After        [][]string                 `json:"after,omitempty"`
	LVMSnapshots []domain.LVMSnapshotSource `json:"lvmSnapshots,omitempty"`
}

type backupDriver struct {
	store *store.Store
	host  driver.Host
	meter *repoMeter // nil: the repository is not measured
}

func (d *backupDriver) Kind() string { return "backup.restic" }

func (d *backupDriver) Validate(spec json.RawMessage) error {
	var s backupSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return err
	}
	hasShare, hasPaths := s.ShareID != "", len(s.Paths) > 0
	if s.Repo == "" || hasShare && hasPaths || !hasShare && !hasPaths && len(s.LVMSnapshots) == 0 && !s.Settings {
		return errors.New("backup.restic requires a repo and a source: shareId or paths, and/or lvmSnapshots, settings")
	}
	if s.KeepDaily < 0 || s.KeepWeekly < 0 || s.KeepMonthly < 0 {
		return errors.New("backup.restic cannot keep a negative number of backups")
	}
	if s.PruneEvery != "" && s.PruneEvery != "week" {
		return errors.New("backup.restic pruneEvery must be empty or week")
	}
	if err := domain.ValidateBackupExcludes(s.Exclude); err != nil {
		return fmt.Errorf("backup.restic: %w", err)
	}
	for _, p := range s.Paths {
		if err := domain.ValidateAbsPath(p); err != nil {
			return err
		}
	}
	if err := domain.ValidateBackupHooks(s.Before, s.After); err != nil {
		return fmt.Errorf("backup.restic: %w", err)
	}
	if err := domain.ValidateLVMSnapshotSources(s.LVMSnapshots, s.Paths); err != nil {
		return fmt.Errorf("backup.restic: %w", err)
	}
	if err := domain.ValidateBackupEngine(s.Engine); err != nil {
		return fmt.Errorf("backup.restic: %w", err)
	}
	if err := driver.CanWrite(s.Engine, s.Repo, sourcePaths(context.Background(), d.store, s), s.Exclude); err != nil {
		return fmt.Errorf("backup.restic: %w", err)
	}
	return validateRepoSecretName("backup.restic", s.SecretName)
}

// prunedKeyPrefix keeps when a job last removed the data of forgotten
// snapshots.
const prunedKeyPrefix = store.JobFlagPruned

// pruneDue reports whether this run removes the data of forgotten snapshots.
// Half a day of slack keeps a weekly cleanup on its weekday when one run
// starts a little earlier than the last.
func (s backupSpec) pruneDue(ctx context.Context, st *store.Store, jobID string, now time.Time) bool {
	if s.PruneEvery == "" || st == nil {
		return true
	}
	raw, err := st.GetMetaFlag(ctx, prunedKeyPrefix+jobID)
	if err != nil {
		return true
	}
	last, err := time.Parse(time.RFC3339, raw)
	return err != nil || last.After(now) || now.Sub(last) >= 7*24*time.Hour-12*time.Hour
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

func (d *backupDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s backupSpec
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
	if err := domain.ValidateLVMSnapshotSources(s.LVMSnapshots, s.Paths); err != nil {
		return "", err
	}
	var added *int64
	creds := RepoCredentials(ctx, d.store, "restic", s.Repo, pw)
	summary, err := d.runBackupSteps(ctx, jobID, s, logOut, func(ctx context.Context, snapDirs []string) (string, error) {
		// The snapshots were just mounted by this run: only the folders
		// are guarded.
		guard, err := checkSources(ctx, d.store, d.host, jobID, s.Paths, guardOptions{
			role: "source", nothingDone: "Nothing was backed up and the repository was not changed.",
		}, logOut)
		if err != nil {
			return "", err
		}
		paths := append(append([]string(nil), s.Paths...), snapDirs...)
		if s.Settings {
			dir, err := d.store.SnapshotSettings(ctx)
			if err != nil {
				return "", fmt.Errorf("couldn't copy Diskyard's settings: %w. Nothing was backed up", err)
			}
			paths = append(paths, dir)
		}
		prune := s.pruneDue(ctx, d.store, jobID, time.Now())
		// The job keeps what the run reports. Until it reports, the
		// repository counts as unchecked: what a run that fails or never
		// ends wrote is not known to be checked.
		checked := pruneChecked(ctx, d.store, jobID, s.Repo)
		if err := forgetPruneChecked(ctx, d.store, jobID); err != nil {
			return "", err
		}
		res, err := d.host.RunBackup(ctx, domain.BackupRequest{
			JobID: jobID, Engine: s.Engine, PruneChecked: checked, Repo: s.Repo, Creds: creds,
			Paths: paths, Exclude: s.Exclude,
			KeepDaily: s.KeepDaily, KeepWeekly: s.KeepWeekly, KeepMonthly: s.KeepMonthly, SkipPrune: !prune,
		}, logOut)
		if err != nil {
			return "", err
		}
		if res.PruneChecked {
			if err := setPruneChecked(ctx, d.store, jobID, s.Repo); err != nil {
				_, _ = fmt.Fprintf(logOut, "Could not record that the repository was checked: %v\n", err)
			}
		}
		// A run can leave out the prune it was asked for.
		if res.Pruned && s.PruneEvery != "" {
			if err := d.store.SetMetaFlag(ctx, prunedKeyPrefix+jobID, time.Now().UTC().Format(time.RFC3339)); err != nil {
				_, _ = fmt.Fprintf(logOut, "Could not record the cleanup: %v\n", err)
			}
		}
		guard.succeeded(ctx, logOut)
		added = res.AddedBytes
		return res.Summary, nil
	})
	if err == nil {
		// After the job's own commands, which may be waiting to start
		// something again.
		d.meter.afterRun(ctx, jobID, s.Repo, creds, s.Engine, added, logOut)
	}
	return summary, err
}

// --- mirror.rclone: Scheduled Cloud Mirror with Max-Delete Guard ---

type cloudMirrorSpec struct {
	ShareName  string `json:"shareName"`
	RemoteName string `json:"remoteName"`
	DestPath   string `json:"destPath"`
	// Mode is "copy" (never deletes at the destination; the default) or
	// "sync" (deletes what is gone from the share, at most MaxDelete files).
	Mode      string `json:"mode,omitempty"`
	MaxDelete int    `json:"maxDelete,omitempty"`
	DryRun    bool   `json:"dryRun,omitempty"`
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
	if s.Mode != "" && s.Mode != domain.MirrorModeCopy && s.Mode != domain.MirrorModeSync {
		return errors.New(`mirror.rclone mode must be "copy" or "sync"`)
	}
	if s.ShareName == "" || !domain.RemoteNameRe.MatchString(s.RemoteName) {
		return errors.New("mirror.rclone requires shareName and valid remoteName")
	}
	return nil
}

func (d *cloudMirrorDriver) Run(ctx context.Context, jobID string, spec json.RawMessage, logOut io.Writer) (string, error) {
	var s cloudMirrorSpec
	if err := json.Unmarshal(spec, &s); err != nil {
		return "", err
	}
	sh, err := d.store.GetShare(ctx, s.ShareName)
	if err != nil {
		return "", fmt.Errorf("share %q: %w", s.ShareName, err)
	}
	opt := guardOptions{role: "share", nothingDone: "Nothing was copied and nothing was deleted at the destination."}
	if s.Mode == domain.MirrorModeSync {
		opt.emptyAlwaysRefused = "syncing it would delete everything at the destination"
	}
	guard, err := checkSources(ctx, d.store, d.host, jobID, []string{sh.Path}, opt, logOut)
	if err != nil {
		return "", err
	}
	sum, err := d.host.RunCloudMirror(ctx, domain.CloudMirrorRequest{
		SrcPath: sh.Path, RemoteName: s.RemoteName, DestPath: s.DestPath,
		Mode: s.Mode, MaxDelete: s.MaxDelete, DryRun: s.DryRun,
	}, logOut)
	if err != nil {
		return "", err
	}
	guard.succeeded(ctx, logOut)
	return sum, nil
}

// --- repl.send: Scheduled ZFS/Btrfs Snapshot Replication ---

type replSendSpec struct {
	ShareName string `json:"shareName"`
	Target    string `json:"target"`
	SSHHost   string `json:"sshHost,omitempty"`
	// KeepOnCopy is how many of the job's snapshots the copy keeps, so it
	// can be rolled back past a deletion that reached it; 0 means
	// domain.DefaultReplicationKeepOnCopy.
	KeepOnCopy int `json:"keepOnCopy,omitempty"`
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
	if s.KeepOnCopy < 0 || s.KeepOnCopy > domain.MaxReplicationKeepOnCopy {
		return fmt.Errorf("repl.send keepOnCopy must be 1 to %d (0 for the default, %d)", domain.MaxReplicationKeepOnCopy, domain.DefaultReplicationKeepOnCopy)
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
	guard, err := checkSources(ctx, d.store, d.host, jobID, []string{sh.Path}, guardOptions{
		role: "share", nothingDone: "Nothing was sent and no snapshot was removed.",
	}, logOut)
	if err != nil {
		return "", err
	}
	sum, err := d.host.RunReplication(ctx, jobID, sh.Path, s.Target, s.SSHHost, s.KeepOnCopy, logOut)
	if err != nil {
		return "", err
	}
	guard.succeeded(ctx, logOut)
	return sum, nil
}
