package web

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"diskyard/internal/domain"

	"github.com/danielgtaylor/huma/v2"
)

// RegisterSnapshotFileOps registers the local snapshot file browser/restore,
// share permission conflict warning, and per-share quota OpenAPI endpoints on
// api (or s.api when api is nil).
func (s *Server) RegisterSnapshotFileOps(api huma.API) {
	if api == nil {
		api = s.api
	}
	s.registerSnapshotFileOps(api)
}

func (s *Server) registerSnapshotFileOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listSnapshotFiles",
		Method:      http.MethodGet,
		Path:        "/api/v1/shares/{name}/snapshots/{snap}/files",
		Summary:     "Browse files and directories inside a local ZFS/Btrfs snapshot",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Snap string `path:"snap"`
		Path string `query:"path" doc:"Optional relative path inside the snapshot"`
	}) (*struct {
		Body struct {
			Files []domain.SnapshotFile `json:"files"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		sh, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, huma.Error404NotFound("share not found")
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		files, err := s.Host.ListSnapshotFiles(ctx, cfg.ShareRoots, sh.Path, in.Snap, in.Path)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if files == nil {
			files = []domain.SnapshotFile{}
		}
		out := &struct {
			Body struct {
				Files []domain.SnapshotFile `json:"files"`
			}
		}{}
		out.Body.Files = files
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "restoreSnapshotFile",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/{name}/snapshots/{snap}/restore",
		Summary:     "Restore a single file or directory from a local snapshot side-by-side",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Snap string `path:"snap"`
		Body struct {
			Path      string `json:"path"`
			TargetDir string `json:"targetDir,omitempty"`
		}
	}) (*struct {
		Body struct {
			RestoredPath string `json:"restoredPath"`
			Summary      string `json:"summary"`
		}
	}, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		sh, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, huma.Error404NotFound("share not found")
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		destDir := strings.TrimSpace(in.Body.TargetDir)
		if destDir == "" {
			destDir = sh.Path
		} else {
			if err := domain.ValidateAbsPath(destDir); err != nil {
				return nil, huma.Error400BadRequest(err.Error())
			}
			if !pathInsideShareRoots(cfg.ShareRoots, destDir) {
				return nil, huma.Error400BadRequest("targetDir is outside allowed share roots")
			}
		}
		restoredPath, err := s.Host.RestoreSnapshotFile(ctx, cfg.ShareRoots, sh.Path, in.Snap, in.Body.Path, destDir)
		if err != nil {
			s.audit(ctx, p, "snapshot.restore", sh.Name+"@"+in.Snap, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		summary := fmt.Sprintf("Restored %s from %s@%s into %s", in.Body.Path, sh.Name, in.Snap, restoredPath)
		s.audit(ctx, p, "snapshot.restore", sh.Name+"@"+in.Snap, "ok", restoredPath)
		out := &struct {
			Body struct {
				RestoredPath string `json:"restoredPath"`
				Summary      string `json:"summary"`
			}
		}{}
		out.Body.RestoredPath = restoredPath
		out.Body.Summary = summary
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getSharePermWarnings",
		Method:      http.MethodGet,
		Path:        "/api/v1/shares/{name}/perm-warnings",
		Summary:     "Check for conflicts between share access settings and Linux filesystem permissions",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*struct {
		Body struct {
			Warnings []domain.PermissionWarning `json:"warnings"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		sh, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, huma.Error404NotFound("share not found")
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		warnings, err := s.Host.CheckSharePermConflicts(ctx, cfg.ShareRoots, sh)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if warnings == nil {
			warnings = []domain.PermissionWarning{}
		}
		out := &struct {
			Body struct {
				Warnings []domain.PermissionWarning `json:"warnings"`
			}
		}{}
		out.Body.Warnings = warnings
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setShareQuota",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/{name}/quota",
		Summary:     "Ensure a ZFS dataset or Btrfs subvolume and set per-share quota",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Body struct {
			Backend string `json:"backend,omitempty" doc:"zfs or btrfs; empty detects it from the share path"`
			QuotaGB int    `json:"quotaGb" doc:"Quota in GiB, 0 to 1000000; 0 clears the quota"`
		}
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		sh, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, huma.Error404NotFound("share not found")
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		backend := strings.TrimSpace(in.Body.Backend)
		if err := s.Host.EnsureShareDataset(ctx, cfg.ShareRoots, sh.Path, backend, in.Body.QuotaGB); err != nil {
			s.audit(ctx, p, "share.quota", sh.Name, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "share.quota", sh.Name, "ok", fmt.Sprintf("backend=%s quotaGb=%d", backend, in.Body.QuotaGB))
		s.Events.Publish("shares")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})
}

func pathInsideShareRoots(roots []string, target string) bool {
	clean := filepath.Clean(target)
	for _, r := range roots {
		rc := filepath.Clean(r)
		if clean != rc && strings.HasPrefix(clean, rc+"/") {
			return true
		}
	}
	return false
}
