package driver

import (
	"context"
	"errors"
	"fmt"
	"io"

	"diskyard/internal/domain"
)

// A backup run: the backup, then the job's retention, with the engine the
// job names (backup_engine_linux.go).

// BackupEngines looks for the programs where the agent would start them.
func (h *LinuxHost) BackupEngines(context.Context) ([]string, error) {
	found := []string{}
	for _, name := range []string{domain.BackupEngineRestic, domain.BackupEngineRustic} {
		if findTool(name) != "" {
			found = append(found, name)
		}
	}
	return found, nil
}

func (h *LinuxHost) RunBackup(ctx context.Context, req domain.BackupRequest, logOut io.Writer) (domain.BackupResult, error) {
	fail := func(err error) (domain.BackupResult, error) { return domain.BackupResult{}, err }
	if err := domain.ValidateBackupExcludes(req.Exclude); err != nil {
		return fail(err)
	}
	engine, err := engineNamed(req.Engine)
	if err != nil {
		return fail(err)
	}
	r, err := engine.Open(req.Repo, req.Creds)
	if err != nil {
		return fail(err)
	}
	defer r.Close()
	if logOut == nil {
		logOut = io.Discard
	}
	logOut = &maskingWriter{w: logOut, mask: r.Mask}
	done, err := placementBulk.read(ctx, logOut, "backup")
	if err != nil {
		return fail(err)
	}
	defer done()
	tag := backupJobTag(req.JobID)
	if err := r.ReadyToWrite(ctx, logOut); err != nil {
		return fail(err)
	}
	added, err := r.Backup(ctx, tag, req.Paths, req.Exclude, logOut)
	if err != nil {
		return fail(err)
	}
	// Retention is scoped to THIS job's tag, so snapshots of other jobs or tools are never deleted.
	keep := retention{Daily: req.KeepDaily, Weekly: req.KeepWeekly, Monthly: req.KeepMonthly}
	f, err := r.Forget(ctx, tag, keep, !req.SkipPrune, req.PruneChecked, logOut)
	if err != nil {
		what := "Removing old snapshots did not finish"
		if errors.As(err, new(nothingForgotten)) {
			what = "No old snapshot was removed and nothing was pruned"
		}
		return fail(backupKept(err, what))
	}
	with, note := "", ""
	if name := engine.SummaryName(); name != "" {
		with = " with " + name
	}
	if f.Note != "" {
		note = ". " + f.Note
	}
	return domain.BackupResult{
		Engine: domain.BackupEngineName(req.Engine), Pruned: f.Pruned, PruneChecked: f.Checked, AddedBytes: added,
		Summary: fmt.Sprintf("Backed up %d path(s) to %s%s (tag %s)%s", len(req.Paths), r.Mask(req.Repo), with, tag, note),
	}, nil
}

func (h *LinuxHost) ListBackupSnapshots(ctx context.Context, repo string, creds domain.RepoCredentials, engineName string) ([]domain.BackupSnapshot, error) {
	engine, err := engineNamed(engineName)
	if err != nil {
		return nil, err
	}
	r, err := engine.Open(repo, creds)
	if errors.Is(err, errNotInstalled) && engineName == "" {
		// No restic: no backups yet. Rustic is asked for by name.
		return []domain.BackupSnapshot{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.Snapshots(ctx)
}

// errBackupKept marks the failure of what follows a backup that was saved.
var errBackupKept = errors.New("the backup was made and is kept")

// backupKept is the failure of what follows a backup that was saved.
func backupKept(err error, what string) error {
	return fmt.Errorf("%w. %s: %w", errBackupKept, what, err)
}
