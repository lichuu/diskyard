package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// RecoveryReadiness summarizes overall data protection and per-share recoverability.
type RecoveryReadiness struct {
	OverallStatus     string                   `json:"overallStatus"` // protected | warning | at_risk
	PoolHealthSummary string                   `json:"poolHealthSummary"`
	HasConfigBackup   bool                     `json:"hasConfigBackup"`
	Shares            []ShareRecoveryReadiness `json:"shares"`
}

// ShareRecoveryReadiness summarizes snapshot, backup, and integrity-verification
// coverage for a single managed share.
type ShareRecoveryReadiness struct {
	Name                string `json:"name"`
	Path                string `json:"path"`
	LastSnapshotAt      string `json:"lastSnapshotAt,omitempty"`
	SnapshotCount       int    `json:"snapshotCount"`
	LastBackupAt        string `json:"lastBackupAt,omitempty"`
	LastBackupStatus    string `json:"lastBackupStatus,omitempty"`
	LastVerifiedAt      string `json:"lastVerifiedAt,omitempty"`
	LastVerifiedSummary string `json:"lastVerifiedSummary,omitempty"`
	Status              string `json:"status"` // protected | warning | at_risk
}

type configExportOut struct {
	ContentDisposition string `header:"Content-Disposition"`
	Body               store.ConfigBundle
}

type configImportOut struct {
	Body struct {
		OK       bool                      `json:"ok"`
		Summary  string                    `json:"summary"`
		Counts   store.ImportBundleSummary `json:"counts"`
		Warnings []string                  `json:"warnings,omitempty"`
	}
}

func (s *Server) registerRecoveryOps(api huma.API) {
	// --- Recovery Readiness Overview ---
	huma.Register(api, huma.Operation{
		OperationID: "getRecoveryReadiness",
		Method:      http.MethodGet,
		Path:        "/api/v1/recovery/readiness",
		Summary:     "Summarize pool health, config backup status, and per-share recovery readiness",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body RecoveryReadiness }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		readiness, err := s.computeRecoveryReadiness(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body RecoveryReadiness }{Body: readiness}, nil
	})

	// --- Share Change History & Rollback ---
	huma.Register(api, huma.Operation{
		OperationID: "listShareHistory",
		Method:      http.MethodGet,
		Path:        "/api/v1/shares/{name}/history",
		Summary:     "List historical revisions of a share definition",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name  string `path:"name"`
		Limit int    `query:"limit" default:"50" minimum:"1" maximum:"200"`
	}) (*struct {
		Body struct {
			Entries []store.ShareHistoryEntry `json:"entries"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		entries, err := s.Store.ListShareHistory(ctx, in.Name, in.Limit)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Entries []store.ShareHistoryEntry `json:"entries"`
			}
		}{}
		out.Body.Entries = entries
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "rollbackShareHistory",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/{name}/history/{id}/rollback",
		Summary:     "Restore a share to a previous historical revision and apply to host",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		ID   int64  `path:"id" minimum:"1"`
	}) (*ShareOut, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		if curCfg, err := s.Store.GetConfig(ctx); err == nil && curCfg.Declarative {
			return nil, huma.Error409Conflict("server is running in --declarative mode")
		}
		saved, res, err := s.Store.RollbackShare(ctx, s.Host, in.Name, in.ID, p.Actor)
		if err != nil {
			s.audit(ctx, p, "share.rollback", in.Name, "error", err.Error())
			if errors.Is(err, store.ErrNotFound) {
				return nil, huma.Error404NotFound("share history entry not found")
			}
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "share.rollback", saved.Name, "ok", fmt.Sprintf("history:%d->rev:%d", in.ID, saved.Revision))
		if s.Events != nil {
			s.Events.Publish("shares")
		}
		out := &ShareOut{}
		out.Body.Share = saved
		out.Body.Warnings = res.Warnings
		return out, nil
	})

	// --- Config Backup Export & Import ---
	huma.Register(api, huma.Operation{
		OperationID: "exportConfigBundle",
		Method:      http.MethodGet,
		Path:        "/api/v1/config/export",
		Summary:     "Export portable Diskyard configuration bundle JSON (excluding raw secrets)",
		Tags:        []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*configExportOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		bundle, err := s.Store.ExportConfigBundle(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "config.export", "system", "ok",
			fmt.Sprintf("shares=%d jobs=%d routes=%d", len(bundle.Shares), len(bundle.Jobs), len(bundle.AlertRoutes)))
		return &configExportOut{
			ContentDisposition: `attachment; filename="diskyard-config-backup.json"`,
			Body:               bundle,
		}, nil
	})

	// The body is decoded only after authorization so unauthenticated callers
	// get 401 rather than schema validation details.
	bundleSchema := api.OpenAPI().Components.Schemas.Schema(reflect.TypeOf(store.ConfigBundle{}), true, "ConfigBundle")
	huma.Register(api, huma.Operation{
		OperationID: "importConfigBundle",
		Method:      http.MethodPost,
		Path:        "/api/v1/config/import",
		Summary:     "Validate and restore a Diskyard configuration bundle JSON and apply shares",
		Tags:        []string{"System"},
		RequestBody: &huma.RequestBody{
			Required: true,
			Content:  map[string]*huma.MediaType{"application/json": {Schema: bundleSchema}},
		},
		SkipValidateBody: true,
	}, func(ctx context.Context, in *struct {
		RawBody []byte
	}) (*configImportOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if curCfg, err := s.Store.GetConfig(ctx); err == nil && curCfg.Declarative {
			return nil, huma.Error409Conflict("server is running in --declarative mode")
		}
		var bundle store.ConfigBundle
		if err := json.Unmarshal(in.RawBody, &bundle); err != nil {
			return nil, huma.Error400BadRequest("invalid config bundle JSON: " + err.Error())
		}
		if s.Jobs != nil {
			for _, j := range bundle.Jobs {
				if len(j.Spec) == 0 {
					j.Spec = json.RawMessage("{}")
				}
				if err := s.Jobs.ValidateJob(j); err != nil {
					s.audit(ctx, p, "config.import", "system", "error", err.Error())
					return nil, huma.Error400BadRequest(fmt.Sprintf("job %q: %v", j.Name, err))
				}
			}
		}
		summary, err := s.Store.ImportConfigBundle(ctx, s.Host, bundle, p.Actor)
		if err != nil {
			s.audit(ctx, p, "config.import", "system", "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		if s.Jobs != nil {
			if err := s.Jobs.Reload(context.WithoutCancel(ctx)); err != nil {
				s.audit(ctx, p, "config.import", "system", "error", "reload jobs: "+err.Error())
				return nil, huma.Error500InternalServerError("config imported, but schedules could not be refreshed", err)
			}
		}
		s.audit(ctx, p, "config.import", "system", "ok",
			fmt.Sprintf("shares=%d jobs=%d routes=%d mounts=%d", summary.Shares, summary.Jobs, summary.AlertRoutes, summary.RemoteMounts))
		if s.Events != nil {
			s.Events.Publish("config")
			s.Events.Publish("shares")
			s.Events.Publish("jobs")
		}
		out := &configImportOut{}
		out.Body.OK = true
		out.Body.Summary = fmt.Sprintf("Restored %d share(s), %d job(s), %d alert route(s), %d remote mount(s), %d user link(s)",
			summary.Shares, summary.Jobs, summary.AlertRoutes, summary.RemoteMounts, summary.UserLinks)
		out.Body.Counts = summary
		if len(summary.RedactedSecrets) > 0 {
			out.Body.Warnings = append(out.Body.Warnings,
				fmt.Sprintf("%d secret(s) were not included in the bundle; re-enter any that do not already exist on this host", len(summary.RedactedSecrets)))
		}
		return out, nil
	})
}

type parsedBackupJob struct {
	job     domain.Job
	repo    string
	shareID string
	paths   []string
}

func (s *Server) computeRecoveryReadiness(ctx context.Context) (RecoveryReadiness, error) {
	shares, err := s.Store.ListShares(ctx)
	if err != nil {
		return RecoveryReadiness{}, err
	}
	jobsList, err := s.Store.ListJobs(ctx)
	if err != nil {
		return RecoveryReadiness{}, err
	}
	stor, storErr := s.Host.InspectStorage(ctx)
	hasConfigBackup := s.Store.HasConfigBackup(ctx)

	poolSummary, poolsDegraded, poolsFaulted := summarizePoolHealth(stor, storErr)

	var resticJobs []parsedBackupJob
	var watchJobs []parsedBackupJob
	var verifyJobs []parsedBackupJob

	for _, j := range jobsList {
		switch j.Kind {
		case "backup.restic":
			var spec struct {
				Repo    string   `json:"repo"`
				ShareID string   `json:"shareId"`
				Paths   []string `json:"paths"`
			}
			if json.Unmarshal(j.Spec, &spec) == nil {
				resticJobs = append(resticJobs, parsedBackupJob{
					job: j, repo: strings.TrimSpace(spec.Repo), shareID: spec.ShareID, paths: spec.Paths,
				})
			}
		case "backup.watch":
			var spec struct {
				Repo string `json:"repo"`
			}
			if json.Unmarshal(j.Spec, &spec) == nil {
				watchJobs = append(watchJobs, parsedBackupJob{
					job: j, repo: strings.TrimSpace(spec.Repo),
				})
			}
		case "backup.verify":
			var spec struct {
				Repo string `json:"repo"`
			}
			if json.Unmarshal(j.Spec, &spec) == nil {
				verifyJobs = append(verifyJobs, parsedBackupJob{
					job: j, repo: strings.TrimSpace(spec.Repo),
				})
			}
		}
	}

	shareStatuses := make([]ShareRecoveryReadiness, 0, len(shares))
	anyShareAtRisk := false
	anyShareWarning := false

	for _, sh := range shares {
		item := ShareRecoveryReadiness{
			Name: sh.Name,
			Path: sh.Path,
		}

		if snaps, err := s.Host.ListSnapshots(ctx, sh.Name, sh.Path); err == nil {
			item.SnapshotCount = len(snaps)
			for _, sn := range snaps {
				if sn.CreatedAt > item.LastSnapshotAt {
					item.LastSnapshotAt = sn.CreatedAt
				}
			}
		}

		matchedRepos := make(map[string]bool)
		var bestBackup *domain.JobRun
		matchedRestic := false

		for _, rj := range resticJobs {
			if resticJobMatchesShare(rj, sh) {
				matchedRestic = true
				if rj.repo != "" {
					matchedRepos[rj.repo] = true
				}
				bestBackup = newerJobRun(bestBackup, rj.job.LastRun)
			}
		}

		// External backup.watch jobs apply to matching repos, or as external backup
		// coverage for shares without a dedicated Diskyard backup.restic job.
		for _, wj := range watchJobs {
			if (wj.repo != "" && matchedRepos[wj.repo]) || !matchedRestic {
				if wj.repo != "" {
					matchedRepos[wj.repo] = true
				}
				bestBackup = newerJobRun(bestBackup, wj.job.LastRun)
			}
		}

		if bestBackup != nil {
			item.LastBackupAt = jobRunTimestamp(*bestBackup)
			item.LastBackupStatus = bestBackup.Status
		}

		var bestVerify *domain.JobRun
		for _, vj := range verifyJobs {
			if vj.repo != "" && matchedRepos[vj.repo] {
				bestVerify = newerJobRun(bestVerify, vj.job.LastRun)
			}
		}
		if bestVerify != nil {
			item.LastVerifiedAt = jobRunTimestamp(*bestVerify)
			item.LastVerifiedSummary = bestVerify.Summary
		}

		backupOK := bestBackup != nil && bestBackup.Status == "ok"
		backupFailed := bestBackup != nil && bestBackup.Status == "failed"
		verifyOK := bestVerify != nil && bestVerify.Status == "ok"
		verifyFailed := bestVerify != nil && bestVerify.Status == "failed"

		switch {
		case backupFailed || verifyFailed:
			item.Status = "at_risk"
			anyShareAtRisk = true
		case backupOK && verifyOK:
			item.Status = "protected"
		case backupOK || item.SnapshotCount > 0:
			item.Status = "warning"
			anyShareWarning = true
		default:
			item.Status = "at_risk"
			anyShareAtRisk = true
		}

		shareStatuses = append(shareStatuses, item)
	}

	overall := "protected"
	switch {
	case poolsFaulted || anyShareAtRisk:
		overall = "at_risk"
	case poolsDegraded || anyShareWarning || !hasConfigBackup:
		overall = "warning"
	}

	return RecoveryReadiness{
		OverallStatus:     overall,
		PoolHealthSummary: poolSummary,
		HasConfigBackup:   hasConfigBackup,
		Shares:            shareStatuses,
	}, nil
}

func summarizePoolHealth(rep domain.StorageReport, inspectErr error) (summary string, degraded bool, faulted bool) {
	if inspectErr != nil {
		return "Storage health unknown (inspection failed)", true, false
	}
	total := len(rep.Pools)
	if total == 0 {
		if len(rep.Problems) > 0 {
			return fmt.Sprintf("No managed pools (%d storage problem(s))", len(rep.Problems)), true, false
		}
		return "No managed storage pools", false, false
	}
	onlineCount := 0
	degradedCount := 0
	faultedCount := 0
	for _, p := range rep.Pools {
		switch strings.ToLower(p.State) {
		case "online", "scrubbing":
			onlineCount++
		case "faulted", "offline":
			faultedCount++
		default:
			degradedCount++
		}
	}
	if faultedCount > 0 {
		return fmt.Sprintf("%d/%d pools online (%d faulted, %d degraded)", onlineCount, total, faultedCount, degradedCount), true, true
	}
	if degradedCount > 0 {
		return fmt.Sprintf("%d/%d pools online (%d degraded)", onlineCount, total, degradedCount), true, false
	}
	if len(rep.Problems) > 0 {
		return fmt.Sprintf("%d/%d pools online (%d warning(s))", onlineCount, total, len(rep.Problems)), true, false
	}
	return fmt.Sprintf("All %d pool(s) online", total), false, false
}

func resticJobMatchesShare(rj parsedBackupJob, sh domain.Share) bool {
	if rj.shareID != "" && sh.ID != "" && rj.shareID == sh.ID {
		return true
	}
	cleanShare := filepath.Clean(sh.Path)
	for _, p := range rj.paths {
		if pathCovers(p, cleanShare) {
			return true
		}
	}
	return false
}

func pathCovers(parent, target string) bool {
	p := filepath.Clean(parent)
	t := filepath.Clean(target)
	if p == t {
		return true
	}
	if p == "/" {
		return strings.HasPrefix(t, "/")
	}
	return strings.HasPrefix(t, p+"/")
}

func jobRunTimestamp(r domain.JobRun) string {
	if r.FinishedAt != "" {
		return r.FinishedAt
	}
	return r.StartedAt
}

func newerJobRun(cur, cand *domain.JobRun) *domain.JobRun {
	if cand == nil {
		return cur
	}
	if cur == nil {
		c := *cand
		return &c
	}
	if jobRunTimestamp(*cand) > jobRunTimestamp(*cur) {
		c := *cand
		return &c
	}
	return cur
}
