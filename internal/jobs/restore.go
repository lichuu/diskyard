package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
func (e *Engine) resticJob(ctx context.Context, jobID string) (*resticBackupDriver, resticBackupSpec, domain.RepoCredentials, error) {
	var spec resticBackupSpec
	j, err := e.store.GetJob(ctx, jobID)
	if err != nil {
		return nil, spec, domain.RepoCredentials{}, err
	}
	d, ok := e.drivers[j.Kind].(*resticBackupDriver)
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
// say whose they are); all of them can be restored from.
func (e *Engine) BackupSnapshots(ctx context.Context, jobID string) ([]domain.BackupSnapshot, error) {
	d, spec, creds, err := e.resticJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	list, err := d.host.ListBackupSnapshots(ctx, spec.Repo, creds)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, k int) bool { return list[i].Time > list[k].Time })
	return list, nil
}

// BackupFiles lists one folder of a snapshot in a backup job's repository.
func (e *Engine) BackupFiles(ctx context.Context, jobID, snapshotID, dir string) (domain.BackupFilesResponse, error) {
	if err := domain.ValidateBackupSnapshotID(snapshotID); err != nil {
		return domain.BackupFilesResponse{}, invalidf("%s", err)
	}
	if err := domain.ValidateBackupPath(dir); err != nil {
		return domain.BackupFilesResponse{}, invalidf("%s", err)
	}
	d, spec, creds, err := e.resticJob(ctx, jobID)
	if err != nil {
		return domain.BackupFilesResponse{}, err
	}
	return d.host.ListBackupFiles(ctx, spec.Repo, creds, snapshotID, dir)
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
	d, spec, creds, err := e.resticJob(ctx, jobID)
	if err != nil {
		return domain.BackupRestoreRequest{}, err
	}
	snaps, err := d.host.ListBackupSnapshots(ctx, spec.Repo, creds)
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
	return e.startRun(ctx, jobID, domain.RunKindBackupRestore, "restore", func(runCtx context.Context, logOut io.Writer) (string, error) {
		// Read the job again: it may have been edited since the check.
		d, spec, creds, err := e.resticJob(runCtx, jobID)
		if err != nil {
			return "", err
		}
		if spec.Repo != req.Repo {
			return "", errors.New("the job's repository changed since the restore was asked for; start it again")
		}
		_, _ = fmt.Fprintf(logOut, "Snapshot %s, %s, %s\n", req.SnapshotID, restoreWhat(req), restoreWhere(req))
		return d.host.RestoreBackup(runCtx, req, creds, logOut)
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

// startRun runs fn as a run of the job: claimed like Trigger claims a job,
// recorded with kind and trigger, its output live while it runs, and
// canceled by Cancel(jobID).
func (e *Engine) startRun(ctx context.Context, jobID, kind, trigger string, fn func(context.Context, io.Writer) (string, error)) (domain.JobRun, error) {
	e.mu.Lock()
	if _, busy := e.running[jobID]; busy {
		e.mu.Unlock()
		return domain.JobRun{}, ErrJobRunning
	}
	runCtx, cancel := context.WithCancel(context.Background())
	e.running[jobID] = cancel
	e.mu.Unlock()
	release := func() {
		cancel()
		e.mu.Lock()
		delete(e.running, jobID)
		e.mu.Unlock()
	}
	j, err := e.store.GetJob(ctx, jobID)
	if err != nil {
		release()
		return domain.JobRun{}, err
	}
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	started := time.Now().UTC()
	run := domain.JobRun{
		ID: hex.EncodeToString(idBytes), JobID: j.ID, JobName: j.Name, Kind: kind,
		Trigger: trigger, Status: "running", StartedAt: started.Format(time.RFC3339Nano),
	}
	if err := e.store.InsertJobRun(ctx, run); err != nil {
		release()
		return domain.JobRun{}, err
	}
	logBuf := &liveLog{}
	e.mu.Lock()
	e.live[run.ID] = logBuf
	e.mu.Unlock()
	e.notify("jobs")

	go func() {
		defer func() {
			e.mu.Lock()
			delete(e.live, run.ID)
			e.mu.Unlock()
			release()
			e.notify("jobs")
		}()
		_, _ = fmt.Fprintf(logBuf, "[%s] Starting %s of job %q (trigger=%s)\n", started.Format(time.RFC3339), kind, j.Name, trigger)
		summary, runErr := fn(runCtx, logBuf)
		status := "ok"
		switch {
		case runErr != nil && errors.Is(runCtx.Err(), context.Canceled):
			status, summary = "canceled", "Canceled by user"
		case runErr != nil:
			status, summary = "failed", runErr.Error()
		}
		_, _ = fmt.Fprintf(logBuf, "[%s] Finished with status=%s: %s\n", time.Now().UTC().Format(time.RFC3339), status, summary)
		_ = e.store.FinishJobRun(context.Background(), run.ID, status, summary, logBuf.String(), time.Since(started).Milliseconds())
		_ = e.store.PruneJobRuns(context.Background(), j.ID, RunsKeptPerJob)
	}()
	return run, nil
}
