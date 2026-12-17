package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// Browsing and restoring a backup job's restic snapshots. Admin only: a
// backup holds every share's files, whoever may read them. The job holds
// the repository and its credentials, so neither is sent to or from the
// browser. A restore runs in the background as a run of the job (see
// jobs.Engine.StartRestore); the API, CLI and MCP all come through here.

type backupRestoreStarted struct {
	Run       domain.JobRun `json:"run"`
	Path      string        `json:"path,omitempty" doc:"What is restored; empty for the whole snapshot"`
	TargetDir string        `json:"targetDir" doc:"The folder the restore goes into (in place: the original's folder)"`
	InPlace   bool          `json:"inPlace"`
}

func restoreErr(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("job not found")
	case errors.Is(err, jobs.ErrJobRunning):
		return huma.Error409Conflict("the job is running (a backup or another restore); wait for it to finish or cancel it first")
	}
	return huma.Error400BadRequest(err.Error())
}

// insideShareRoots reports whether dir is a share root or inside one: the
// only places Diskyard writes a restore (the root agent checks it again).
func insideShareRoots(roots []string, dir string) bool {
	for _, r := range roots {
		if domain.PathWithin(filepath.Clean(r), dir) {
			return true
		}
	}
	return false
}

func (s *Server) registerBackupRestoreOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listJobBackups",
		Method:      http.MethodGet,
		Path:        "/api/v1/jobs/{id}/backups",
		Summary:     "List the snapshots in a restic backup job's repository, newest first",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		ID     string `path:"id"`
		Engine string `query:"engine" enum:"restic,rustic" doc:"Program that reads the backup: restic (the default) or rustic, which only reads"`
	}) (*struct {
		Body struct {
			Snapshots []domain.BackupSnapshot `json:"snapshots"`
		}
	}, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		list, err := s.Jobs.BackupSnapshots(ctx, in.ID, in.Engine)
		if err != nil {
			return nil, restoreErr(err)
		}
		out := &struct {
			Body struct {
				Snapshots []domain.BackupSnapshot `json:"snapshots"`
			}
		}{}
		out.Body.Snapshots = list
		if out.Body.Snapshots == nil {
			out.Body.Snapshots = []domain.BackupSnapshot{}
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "listJobBackupFiles",
		Method:      http.MethodGet,
		Path:        "/api/v1/jobs/{id}/backups/{snapshot}/files",
		Summary:     "List one folder inside a backup snapshot",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		ID       string `path:"id"`
		Snapshot string `path:"snapshot"`
		Path     string `query:"path" doc:"Absolute folder inside the snapshot; default /"`
		Engine   string `query:"engine" enum:"restic,rustic" doc:"Program that reads the backup: restic (the default) or rustic, which only reads"`
	}) (*struct{ Body domain.BackupFilesResponse }, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		dir := strings.TrimSpace(in.Path)
		if dir == "" {
			dir = "/"
		}
		res, err := s.Jobs.BackupFiles(ctx, in.ID, in.Snapshot, dir, in.Engine)
		if err != nil {
			return nil, restoreErr(err)
		}
		return &struct{ Body domain.BackupFilesResponse }{Body: res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID:   "restoreJobBackup",
		Method:        http.MethodPost,
		Path:          "/api/v1/jobs/{id}/backups/{snapshot}/restore",
		Summary:       "Restore a file, folder or whole snapshot in the background",
		Description:   "By default into a new folder beside the original, so nothing is overwritten. inPlace writes over the original and is refused unless confirmOverwrite is set; the current version is kept beside it. The restore is a run in the job's history: follow it with the run log, stop it with the job's cancel.",
		Tags:          []string{"Protection"},
		DefaultStatus: http.StatusAccepted,
	}, func(ctx context.Context, in *struct {
		ID       string `path:"id"`
		Snapshot string `path:"snapshot"`
		Body     domain.BackupRestoreOptions
	}) (*struct{ Body backupRestoreStarted }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		target := in.ID + "@" + in.Snapshot
		var started domain.BackupRestoreRequest
		run, err := s.Jobs.StartRestore(ctx, in.ID, in.Snapshot, in.Body, func(req domain.BackupRestoreRequest) error {
			cfg, err := s.Store.GetConfig(ctx)
			if err != nil {
				return err
			}
			if !insideShareRoots(cfg.ShareRoots, req.TargetDir) {
				return fmt.Errorf("%s is outside the share folders (%s); Diskyard restores only into them", req.TargetDir, strings.Join(cfg.ShareRoots, ", "))
			}
			started = req
			return nil
		})
		if err != nil {
			s.audit(ctx, p, "backup.restore", target, "refused", err.Error())
			return nil, restoreErr(err)
		}
		detail := fmt.Sprintf("path=%q into=%q inPlace=%t run=%s", started.Path, started.TargetDir, started.InPlace, run.ID)
		s.audit(ctx, p, "backup.restore", target, "ok", detail)
		s.Events.Publish("jobs")
		return &struct{ Body backupRestoreStarted }{Body: backupRestoreStarted{
			Run: run, Path: started.Path, TargetDir: started.TargetDir, InPlace: started.InPlace,
		}}, nil
	})
}
