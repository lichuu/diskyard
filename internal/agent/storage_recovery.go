package agent

import (
	"context"
	"net/http"

	"diskyard/internal/domain"
)

// registerStorageRecoveryRPCs registers dataset/quota, local snapshot file
// browse/restore, and share permission conflict RPCs on the privileged Unix
// socket server with strict root-owned policy enforcement.
func (s *Server) registerStorageRecoveryRPCs(mux *http.ServeMux) {
	mux.HandleFunc("POST /rpc/datasets/ensure", s.handleEnsureShareDataset)
	mux.HandleFunc("POST /rpc/snapshots/files/list", s.handleListSnapshotFiles)
	mux.HandleFunc("POST /rpc/snapshots/files/restore", s.handleRestoreSnapshotFile)
	mux.HandleFunc("POST /rpc/shares/perm-conflicts", s.handleCheckSharePermConflicts)
}

type ensureDatasetReq struct {
	Roots   []string `json:"roots"`
	Path    string   `json:"path"`
	Backend string   `json:"backend"`
	QuotaGB int      `json:"quotaGb"`
}

type snapFilesReq struct {
	Roots     []string `json:"roots"`
	SharePath string   `json:"sharePath"`
	SnapName  string   `json:"snapName"`
	RelPath   string   `json:"relPath,omitempty"`
	DestDir   string   `json:"destDir,omitempty"`
}

type restoreSnapFileResp struct {
	RestoredPath string `json:"restoredPath"`
}

type permConflictsReq struct {
	Roots []string     `json:"roots"`
	Share domain.Share `json:"share"`
}

func (s *Server) handleEnsureShareDataset(w http.ResponseWriter, r *http.Request) {
	var req ensureDatasetReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.Path); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	writeRPCResp(w, map[string]bool{"ok": true}, s.Host.EnsureShareDataset(r.Context(), s.enforceRoots(req.Roots), req.Path, req.Backend, req.QuotaGB))
}

func (s *Server) handleListSnapshotFiles(w http.ResponseWriter, r *http.Request) {
	var req snapFilesReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.SharePath); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.ListSnapshotFiles(r.Context(), s.enforceRoots(req.Roots), req.SharePath, req.SnapName, req.RelPath)
	writeRPCResp(w, res, err)
}

func (s *Server) handleRestoreSnapshotFile(w http.ResponseWriter, r *http.Request) {
	var req snapFilesReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.SharePath); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	if req.DestDir != "" {
		if err := s.checkPathInsidePolicy(req.DestDir); err != nil {
			writeRPCErr(w, http.StatusForbidden, err)
			return
		}
	}
	restoredPath, err := s.Host.RestoreSnapshotFile(r.Context(), s.enforceRoots(req.Roots), req.SharePath, req.SnapName, req.RelPath, req.DestDir)
	writeRPCResp(w, restoreSnapFileResp{RestoredPath: restoredPath}, err)
}

func (s *Server) handleCheckSharePermConflicts(w http.ResponseWriter, r *http.Request) {
	var req permConflictsReq
	if !decodeReq(w, r, &req) {
		return
	}
	if err := s.checkPathInsidePolicy(req.Share.Path); err != nil {
		writeRPCErr(w, http.StatusForbidden, err)
		return
	}
	res, err := s.Host.CheckSharePermConflicts(r.Context(), s.enforceRoots(req.Roots), req.Share)
	writeRPCResp(w, res, err)
}

// --- Client methods implementing driver.Host ---

func (c *Client) EnsureShareDataset(ctx context.Context, roots []string, path, backend string, quotaGB int) error {
	return c.call(ctx, "/rpc/datasets/ensure", ensureDatasetReq{
		Roots:   roots,
		Path:    path,
		Backend: backend,
		QuotaGB: quotaGB,
	}, nil)
}

func (c *Client) ListSnapshotFiles(ctx context.Context, roots []string, sharePath, snapName, relPath string) ([]domain.SnapshotFile, error) {
	var out []domain.SnapshotFile
	return out, c.call(ctx, "/rpc/snapshots/files/list", snapFilesReq{
		Roots:     roots,
		SharePath: sharePath,
		SnapName:  snapName,
		RelPath:   relPath,
	}, &out)
}

func (c *Client) RestoreSnapshotFile(ctx context.Context, roots []string, sharePath, snapName, relPath, destDir string) (string, error) {
	var out restoreSnapFileResp
	if err := c.call(ctx, "/rpc/snapshots/files/restore", snapFilesReq{
		Roots:     roots,
		SharePath: sharePath,
		SnapName:  snapName,
		RelPath:   relPath,
		DestDir:   destDir,
	}, &out); err != nil {
		return "", err
	}
	return out.RestoredPath, nil
}

func (c *Client) CheckSharePermConflicts(ctx context.Context, roots []string, sh domain.Share) ([]domain.PermissionWarning, error) {
	var out []domain.PermissionWarning
	return out, c.call(ctx, "/rpc/shares/perm-conflicts", permConflictsReq{
		Roots: roots,
		Share: sh,
	}, &out)
}
