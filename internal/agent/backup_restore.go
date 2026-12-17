package agent

import (
	"context"
	"net/http"

	"diskyard/internal/domain"
)

type backupFilesReq struct {
	Repo       string                 `json:"repo"`
	Creds      domain.RepoCredentials `json:"creds"`
	Engine     string                 `json:"engine,omitempty"`
	SnapshotID string                 `json:"snapshotId"`
	Dir        string                 `json:"dir"`
}

func (s *Server) handleListBackupFiles(w http.ResponseWriter, r *http.Request) {
	var req backupFilesReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkBackupRepoPolicy("restic", req.Repo); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.ListBackupFiles(r.Context(), req.Repo, req.Creds, req.Engine, req.SnapshotID, req.Dir)
	writeRPCResp(w, res, err)
}

func (c *Client) ListBackupFiles(ctx context.Context, repo string, creds domain.RepoCredentials, engine, snapshotID, dir string) (domain.BackupFilesResponse, error) {
	var out domain.BackupFilesResponse
	err := c.call(ctx, "/rpc/backup/files", backupFilesReq{Repo: repo, Creds: creds, Engine: engine, SnapshotID: snapshotID, Dir: dir}, &out)
	return out, err
}
