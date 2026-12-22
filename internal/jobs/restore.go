package jobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"diskyard/internal/domain"
)

// Restoring from a backup.restic job's repository. The job supplies the
// repository and its credentials, so nobody types (or sees) a password to
// restore, and the restore is recorded in the job's run history like any
// other run: started in the background, its output readable while it runs,
// and cancelable with the job's Cancel.
//
// A restore holds the job like a backup run does: the job's backup does not
// start while it restores (restic's prune would lock the repository), and
// a restore does not start while the job backs up.

// resticJob reads a backup.restic job and what it takes to open its repository.
func (e *Engine) resticJob(ctx context.Context, jobID string) (*backupDriver, backupSpec, domain.RepoCredentials, error) {
	var spec backupSpec
	j, err := e.store.GetJob(ctx, jobID)
	if err != nil {
		return nil, spec, domain.RepoCredentials{}, err
	}
	d, ok := e.drivers[j.Kind].(*backupDriver)
	if !ok {
		return nil, spec, domain.RepoCredentials{}, invalidf("job %q is a %s job; only restic backup jobs can be restored from", j.Name, j.Kind)
	}
	if err := json.Unmarshal(j.Spec, &spec); err != nil {
		return nil, spec, domain.RepoCredentials{}, err
	}
	if spec.Repo == "" {
		return nil, spec, domain.RepoCredentials{}, invalidf("job %q has no repository", j.Name)
	}
	if err := validateRepoSecretName("backup.restic", spec.SecretName); err != nil {
		return nil, spec, domain.RepoCredentials{}, err
	}
	pw := ""
	if spec.SecretName != "" {
		if b, err := e.store.GetSecret(ctx, spec.SecretName); err == nil {
			pw = string(b)
		}
	}
	return d, spec, RepoCredentials(ctx, e.store, "restic", spec.Repo, pw), nil
}

// BackupSnapshots lists the snapshots in a backup job's repository, newest
// first. The repository may hold other jobs' snapshots too (their tags
// say whose they are); all of them can be restored from. engine reads the
// repository: "restic" or "rustic", "" for the job's own.
func (e *Engine) BackupSnapshots(ctx context.Context, jobID, engine string) ([]domain.BackupSnapshot, error) {
	if err := domain.ValidateBackupEngine(engine); err != nil {
		return nil, invalidf("%s", err)
	}
	d, spec, creds, err := e.resticJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	list, err := d.host.ListBackupSnapshots(ctx, spec.Repo, creds, cmp.Or(engine, spec.Engine))
	if err != nil {
		return nil, err
	}
	// Restic and Rustic can mix offsets and fractional precision. Parse once
	// and leave undated entries at the end in repository order.
	times := make(map[string]time.Time, len(list))
	for _, snap := range list {
		times[snap.Time], _ = parseBackupTimestamp(snap.Time)
	}
	sort.SliceStable(list, func(i, k int) bool { return times[list[i].Time].After(times[list[k].Time]) })
	return list, nil
}

// BackupFiles lists one folder of a snapshot in a backup job's repository.
func (e *Engine) BackupFiles(ctx context.Context, jobID, snapshotID, dir, engine string) (domain.BackupFilesResponse, error) {
	if err := domain.ValidateBackupSnapshotID(snapshotID); err != nil {
		return domain.BackupFilesResponse{}, invalidf("%s", err)
	}
	if err := domain.ValidateBackupEngine(engine); err != nil {
		return domain.BackupFilesResponse{}, invalidf("%s", err)
	}
	if err := domain.ValidateBackupPath(dir); err != nil {
		return domain.BackupFilesResponse{}, invalidf("%s", err)
	}
	d, spec, creds, err := e.resticJob(ctx, jobID)
	if err != nil {
		return domain.BackupFilesResponse{}, err
	}
	return d.host.ListBackupFiles(ctx, spec.Repo, creds, cmp.Or(engine, spec.Engine), snapshotID, dir)
}

// PlanRestore checks a restore and fills in its defaults without starting
// it: the snapshot must be in the job's repository and the path in the
// snapshot. An in-place restore that was not confirmed is refused here.
func (e *Engine) PlanRestore(ctx context.Context, jobID, snapshotID string, opt domain.BackupRestoreOptions) (domain.BackupRestoreRequest, error) {
	if err := domain.ValidateBackupSnapshotID(snapshotID); err != nil {
		return domain.BackupRestoreRequest{}, invalidf("%s", err)
	}
	if opt.InPlace && !opt.ConfirmOverwrite {
		return domain.BackupRestoreRequest{}, invalidf("%s", domain.ErrOverwriteNotConfirmed)
	}
	if err := domain.ValidateBackupEngine(opt.Engine); err != nil {
		return domain.BackupRestoreRequest{}, invalidf("%s", err)
	}
	d, spec, creds, err := e.resticJob(ctx, jobID)
	if err != nil {
		return domain.BackupRestoreRequest{}, err
	}
	opt.Engine = cmp.Or(opt.Engine, spec.Engine)
	snaps, err := d.host.ListBackupSnapshots(ctx, spec.Repo, creds, opt.Engine)
	if err != nil {
		return domain.BackupRestoreRequest{}, err
	}
	for _, sn := range snaps {
		if sn.ID == snapshotID {
			req, err := domain.ResolveBackupRestore(spec.Repo, sn.ID, sn.Paths, opt)
			if err != nil {
				return req, invalidf("%s", err)
			}
			return req, nil
		}
	}
	return domain.BackupRestoreRequest{}, invalidf("snapshot %s is not in this job's repository", snapshotID)
}

// StartRestore checks a restore (see PlanRestore) and runs it in the
// background, recorded in the job's run history. allowed, when set, vets
// the final request (the web server checks the destination against the
// share roots) before anything runs.
func (e *Engine) StartRestore(ctx context.Context, jobID, snapshotID string, opt domain.BackupRestoreOptions, allowed func(domain.BackupRestoreRequest) error) (domain.JobRun, error) {
	req, err := e.PlanRestore(ctx, jobID, snapshotID, opt)
	if err != nil {
		return domain.JobRun{}, err
	}
	if allowed != nil {
		if err := allowed(req); err != nil {
			return domain.JobRun{}, err
		}
	}
	return e.start(ctx, jobID, "restore", "", func(domain.Job) (string, runFunc, error) {
		return domain.RunKindBackupRestore, func(runCtx context.Context, logOut io.Writer) (string, error) {
			// Read the job again: it may have been edited since the check.
			d, spec, creds, err := e.resticJob(runCtx, jobID)
			if err != nil {
				return "", err
			}
			if spec.Repo != req.Repo {
				return "", errors.New("the job's repository changed since the restore was asked for; start it again")
			}
			_, _ = fmt.Fprintf(logOut, "Snapshot %s, %s, %s\n", req.SnapshotID, restoreWhat(req), restoreWhere(req))
			if req.Engine != "" {
				_, _ = fmt.Fprintf(logOut, "Read with %s\n", req.Engine)
			}
			return d.host.RestoreBackup(runCtx, req, creds, logOut)
		}, nil
	})
}

func restoreWhat(r domain.BackupRestoreRequest) string {
	if r.Path == "" {
		return "the whole snapshot"
	}
	return r.Path
}

func restoreWhere(r domain.BackupRestoreRequest) string {
	if r.InPlace {
		return "over the original (the current version is kept beside it)"
	}
	return "into a new folder in " + r.TargetDir
}
