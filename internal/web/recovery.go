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
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
	"github.com/robfig/cron/v3"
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
	Status              string `json:"status"` // protected | warning | at_risk | not_needed
	// BackedUp is true while a current backup covers the share, whether or
	// not the repository has been checked.
	BackedUp bool `json:"backedUp"`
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
			if errors.Is(err, store.ErrHostHasShares) {
				return nil, huma.Error409Conflict(err.Error())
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
		if err := s.Auth.CheckOIDC(ctx, bundle.Config.OIDC); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Auth.ApplySSORules(ctx); err != nil { // notes the rules in force until now
			return nil, huma.Error500InternalServerError(err.Error())
		}
		for _, j := range bundle.Jobs {
			if cur, err := s.Store.GetJob(ctx, j.ID); err == nil {
				if err := jobs.BackupTargetChanged(ctx, s.Store, cur, j.Spec); err != nil {
					return nil, huma.Error500InternalServerError(err.Error())
				}
			}
		}
		summary, err := s.Store.ImportConfigBundle(ctx, s.Host, bundle, p.Actor)
		if err != nil {
			s.audit(ctx, p, "config.import", "system", "error", err.Error())
			if errors.Is(err, store.ErrHostHasShares) {
				return nil, huma.Error409Conflict(err.Error())
			}
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Auth.ApplySSORules(ctx); err != nil {
			return nil, huma.Error500InternalServerError("config imported, but people signed in through single sign-on could not be signed out", err)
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

// Readiness never trusts a backup or verification run without a schedule to
// measure it against for longer than these.
const (
	unscheduledBackupMaxAge = 48 * time.Hour
	unscheduledVerifyMaxAge = 8 * 24 * time.Hour
	recentRunsConsidered    = 10
)

// recoveryNow is the clock readiness measures run age against.
var recoveryNow = time.Now

type parsedBackupJob struct {
	job     domain.Job
	tool    string
	repo    string
	shareID string
	paths   []string
	// settings: a backup.restic job that also backs up Diskyard's own
	// database and key.
	settings bool
}

// runEvidence is what one job's history says about the protection it gives
// now. Status is ok only for an enabled job whose newest finished run
// succeeded under its current spec and is not yet overdue for its schedule.
type runEvidence struct {
	run     *domain.JobRun // newest finished run, if any
	status  string         // ok | failed | canceled | overdue | stale | disabled | never
	succeed bool           // newest finished run succeeded, however old
}

func (e runEvidence) at() string {
	if e.run == nil {
		return ""
	}
	return jobRunTimestamp(*e.run)
}

// normalizeRepo compares repositories the way a user would: surrounding
// space and a trailing slash do not make a different repository.
func normalizeRepo(repo string) string {
	r := strings.TrimSpace(repo)
	if len(r) > 1 {
		r = strings.TrimRight(r, "/")
	}
	return r
}

func parseRunTime(v string) (time.Time, bool) {
	if v == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	return t, err == nil
}

func newerTimestamp(a, b string) bool {
	if a == "" {
		return false
	}
	if b == "" {
		return true
	}
	ta, oka := parseRunTime(a)
	tb, okb := parseRunTime(b)
	if oka && okb {
		return ta.After(tb)
	}
	return a > b
}

// freshUntil is when a successful run started at ranAt stops counting: the
// next scheduled run plus a grace of half the schedule's period (1h to 24h).
// Jobs without a usable schedule get fallback from ranAt.
func freshUntil(schedule string, ranAt time.Time, fallback time.Duration) time.Time {
	if strings.TrimSpace(schedule) == "" {
		return ranAt.Add(fallback)
	}
	sched, err := cron.ParseStandard(schedule)
	if err != nil {
		return ranAt.Add(fallback)
	}
	next := sched.Next(ranAt.In(time.Local))
	if next.IsZero() {
		return ranAt.Add(fallback)
	}
	grace := sched.Next(next).Sub(next) / 2
	grace = min(max(grace, time.Hour), 24*time.Hour)
	return next.Add(grace)
}

// jobEvidence judges a job from its recent runs. A run that started before
// notBefore, or before what the job works on or where last changed
// (Store.JobContentSince), says nothing about the job
// as it is configured now and makes the evidence stale.
func (s *Server) jobEvidence(ctx context.Context, j domain.Job, now, notBefore time.Time, fallback time.Duration) (runEvidence, error) {
	ev := runEvidence{status: "never"}
	runs, err := s.Store.ListJobRuns(ctx, j.ID, recentRunsConsidered)
	if err != nil {
		return runEvidence{}, err
	}
	var bestStarted time.Time
	bestValid := false
	for i := range runs {
		if runs[i].Status == "running" {
			continue
		}
		t, ok := parseRunTime(runs[i].StartedAt)
		if ev.run == nil {
			r := runs[i]
			ev.run = &r
			bestStarted, bestValid = t, ok
			continue
		}
		if ok && bestValid && t.After(bestStarted) {
			r := runs[i]
			ev.run = &r
			bestStarted = t
		}
	}
	if ev.run != nil {
		ev.succeed = ev.run.Status == "ok"
	}
	if !j.Enabled {
		ev.status = "disabled"
		return ev, nil
	}
	if ev.run == nil {
		return ev, nil
	}
	started, ok := parseRunTime(ev.run.StartedAt)
	if !ok || started.After(now) {
		ev.status = "stale"
		ev.succeed = false
		return ev, nil
	}
	updated, okUpdated := parseRunTime(s.Store.JobContentSince(ctx, j))
	if !okUpdated || started.Before(updated) {
		ev.status = "stale"
		return ev, nil
	}
	switch ev.run.Status {
	case "ok":
		finished, okFinished := parseRunTime(ev.run.FinishedAt)
		if !okFinished || finished.Before(started) || finished.After(now) {
			ev.status = "stale"
			ev.succeed = false
			return ev, nil
		}
		if !notBefore.IsZero() && started.Before(notBefore) {
			ev.status = "stale"
			return ev, nil
		}
		if now.After(freshUntil(j.Schedule, started, fallback)) {
			ev.status = "overdue"
		} else {
			ev.status = "ok"
		}
	case "failed", "canceled":
		ev.status = ev.run.Status
	default:
		ev.status = "stale"
	}
	return ev, nil
}

func parseBackupJobs(jobsList []domain.Job) (restic, watch, verify []parsedBackupJob) {
	for _, j := range jobsList {
		var spec struct {
			Tool     string   `json:"tool"`
			Repo     string   `json:"repo"`
			ShareID  string   `json:"shareId"`
			Paths    []string `json:"paths"`
			Settings bool     `json:"settings"`
		}
		if json.Unmarshal(j.Spec, &spec) != nil {
			continue
		}
		pj := parsedBackupJob{job: j, tool: spec.Tool, repo: normalizeRepo(spec.Repo)}
		switch j.Kind {
		case "backup.restic":
			pj.shareID, pj.paths, pj.settings = spec.ShareID, spec.Paths, spec.Settings
			restic = append(restic, pj)
		case "backup.watch":
			pj.paths = spec.Paths
			watch = append(watch, pj)
		case "backup.verify":
			verify = append(verify, pj)
		}
	}
	return restic, watch, verify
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

	poolSummary, poolsDegraded, poolsFaulted := summarizePoolHealth(stor, storErr)
	resticJobs, watchJobs, verifyJobs := parseBackupJobs(jobsList)
	now := recoveryNow()
	hasConfigBackup := s.Store.HasConfigBackup(ctx)
	if !hasConfigBackup {
		if hasConfigBackup, err = s.settingsBackupCurrent(ctx, resticJobs, now); err != nil {
			return RecoveryReadiness{}, err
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
				if newerTimestamp(sn.CreatedAt, item.LastSnapshotAt) {
					item.LastSnapshotAt = sn.CreatedAt
				}
			}
		}

		status, err := s.shareBackupReadiness(ctx, sh, resticJobs, watchJobs, verifyJobs, now, &item)
		if err != nil {
			return RecoveryReadiness{}, err
		}
		if sh.NoBackup && !item.BackedUp {
			status = "not_needed"
		}
		if status == "" {
			if item.SnapshotCount > 0 {
				status = "warning"
			} else {
				status = "at_risk"
			}
		}
		item.Status = status
		switch status {
		case "at_risk":
			anyShareAtRisk = true
		case "warning":
			anyShareWarning = true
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

// settingsBackupCurrent reports whether a backup job that also backs up
// Diskyard's database and key ("settings") has a current, successful newest
// run: a paused, failed or overdue one does not count.
func (s *Server) settingsBackupCurrent(ctx context.Context, resticJobs []parsedBackupJob, now time.Time) (bool, error) {
	for _, rj := range resticJobs {
		if !rj.settings {
			continue
		}
		ev, err := s.jobEvidence(ctx, rj.job, now, time.Time{}, unscheduledBackupMaxAge)
		if err != nil {
			return false, err
		}
		if ev.status == "ok" {
			return true, nil
		}
	}
	return false, nil
}

// firstBackupFinish is when the first successful run of a backup job, as it
// is configured now, finished: a check of the repository from then on has
// seen this job's data, and stays good for its own schedule however often
// the backup runs in between. latest is the newest run's finish. Where older
// runs were dropped from the history the answer is the job's last change.
func (s *Server) firstBackupFinish(ctx context.Context, j domain.Job, latest time.Time) time.Time {
	runs, err := s.Store.ListJobRuns(ctx, j.ID, jobs.RunsKeptPerJob)
	updated, ok := parseRunTime(s.Store.JobContentSince(ctx, j))
	if err != nil || !ok {
		return latest
	}
	if len(runs) >= jobs.RunsKeptPerJob {
		if t, ok := parseRunTime(runs[len(runs)-1].StartedAt); ok && t.After(updated) {
			return updated
		}
	}
	first := latest
	for _, r := range runs {
		started, ok1 := parseRunTime(r.StartedAt)
		fin, ok2 := parseRunTime(r.FinishedAt)
		if r.Status == "ok" && ok1 && ok2 && !started.Before(updated) && fin.Before(first) {
			first = fin
		}
	}
	return first
}

// shareBackupReadiness fills item's backup and verification fields and
// returns protected, warning or at_risk, or "" when no backup job covers the
// share at all.
//
// A backup.restic job whose share or paths include the share counts as
// coverage, and so does a backup.watch job whose paths include it: its run
// checked that the outside tool's snapshots hold those folders (or, for Borg
// and PBS, took the setting as given). A watch without paths, and a
// backup.verify job, name a repository, not the data in it, so they count
// only for a repository a covering backup writes to: an unrelated external
// repository never vouches for this share. A share is protected when one
// covering backup is current and succeeded, and the same repository passed
// a verification that is current for its own schedule and started after
// that backup first succeeded. backup.verify checks restic repositories
// only, so a watched Borg, Kopia or PBS repository is never verified.
func (s *Server) shareBackupReadiness(ctx context.Context, sh domain.Share, resticJobs, watchJobs, verifyJobs []parsedBackupJob, now time.Time, item *ShareRecoveryReadiness) (string, error) {
	type coveringBackup struct {
		job      domain.Job
		repo     string
		shareID  string
		evidence runEvidence
		// finishedAt is when the newest run finished; for a watch,
		// evidence shows the snapshot's time instead.
		finishedAt string
		watch      bool
		tool       string
	}
	var backups []coveringBackup
	for _, rj := range resticJobs {
		if !resticJobMatchesShare(rj, sh) {
			continue
		}
		// A share ID follows a change of folder. Runs record no resolved
		// path, so only trust runs since the current share revision.
		var since time.Time
		missingShareUpdated := false
		if rj.shareID != "" {
			var ok bool
			since, ok = parseRunTime(sh.UpdatedAt)
			if !ok {
				missingShareUpdated = true
			}
		}
		ev, err := s.jobEvidence(ctx, rj.job, now, since, unscheduledBackupMaxAge)
		if err != nil {
			return "", err
		}
		if missingShareUpdated && ev.status == "ok" {
			ev.status = "stale"
		}
		item.BackedUp = item.BackedUp || ev.status == "ok"
		fin := ""
		if ev.run != nil {
			fin = ev.run.FinishedAt
		}
		backups = append(backups, coveringBackup{job: rj.job, repo: rj.repo, shareID: rj.shareID, evidence: ev, finishedAt: fin})
	}
	ownBackupOK := item.BackedUp
	for _, wj := range watchJobs {
		if len(wj.paths) == 0 || !resticJobMatchesShare(wj, sh) {
			continue
		}
		ev, err := s.jobEvidence(ctx, wj.job, now, time.Time{}, unscheduledBackupMaxAge)
		if err != nil {
			return "", err
		}
		snapAt, haveSnap := s.watchSnapshotAt(ctx, wj, sh, ev)
		if ev.status == "ok" && !haveSnap {
			ev.status = "stale"
		}
		// An outside backup that is not current neither covers the share
		// nor, while one of Diskyard's own backups of it is current, makes
		// it worse: that backup still holds the data, and the watch job's
		// own failure is reported on the job. With no current backup of
		// its own, the share takes the watch's state as any backup's.
		if ev.status != "ok" && ownBackupOK {
			continue
		}
		fin := ""
		if ev.run != nil {
			fin = ev.run.FinishedAt
			if haveSnap {
				r := *ev.run
				r.FinishedAt = snapAt
				ev.run = &r
			}
		}
		item.BackedUp = item.BackedUp || ev.status == "ok"
		backups = append(backups, coveringBackup{job: wj.job, repo: wj.repo, evidence: ev, finishedAt: fin, watch: true, tool: wj.tool})
	}
	if len(backups) == 0 {
		return "", nil
	}

	failed := false
	anySucceeded := false
	protected := false
	var shownBackup, shownVerify *runEvidence
	pick := func(cur *runEvidence, cand runEvidence) *runEvidence {
		if cand.run == nil {
			if cur == nil {
				return &cand
			}
			return cur
		}
		if cur == nil || cur.run == nil || (cur.status != "failed" && (cand.status == "failed" || newerTimestamp(cand.at(), cur.at()))) {
			return &cand
		}
		return cur
	}

	for _, cb := range backups {
		b, repo := cb.evidence, cb.repo
		failed = failed || b.status == "failed"
		anySucceeded = anySucceeded || b.succeed
		shownBackup = pick(shownBackup, b)

		if repo == "" || cb.watch && cb.tool != "restic" {
			continue
		}
		var verifyNotBefore time.Time
		hasBackupFinish := false
		if cb.finishedAt != "" {
			if fin, ok := parseRunTime(cb.finishedAt); ok {
				verifyNotBefore = s.firstBackupFinish(ctx, cb.job, fin)
				hasBackupFinish = true
			}
		}
		if updated, ok := parseRunTime(s.Store.JobContentSince(ctx, cb.job)); ok && updated.After(verifyNotBefore) {
			verifyNotBefore = updated
		}
		if cb.shareID != "" {
			if shUpdated, ok := parseRunTime(sh.UpdatedAt); ok && shUpdated.After(verifyNotBefore) {
				verifyNotBefore = shUpdated
			}
		}
		for _, wj := range watchJobs {
			if !cb.watch && (wj.tool == "" || wj.tool == "restic") && wj.repo == repo {
				w, err := s.jobEvidence(ctx, wj.job, now, time.Time{}, unscheduledBackupMaxAge)
				if err != nil {
					return "", err
				}
				failed = failed || w.status == "failed"
			}
		}
		repoVerified := false
		for _, vj := range verifyJobs {
			if vj.repo != repo {
				continue
			}
			v, err := s.jobEvidence(ctx, vj.job, now, verifyNotBefore, unscheduledVerifyMaxAge)
			if err != nil {
				return "", err
			}
			if !hasBackupFinish && v.status == "ok" {
				v.status = "stale"
			}
			failed = failed || v.status == "failed"
			repoVerified = repoVerified || v.status == "ok"
			shownVerify = pick(shownVerify, v)
		}
		if b.status == "ok" && hasBackupFinish && repoVerified {
			protected = true
		}
	}

	if shownBackup != nil && shownBackup.run != nil {
		item.LastBackupAt = shownBackup.at()
		item.LastBackupStatus = shownBackup.status
	} else if shownBackup != nil && (shownBackup.status == "disabled" || shownBackup.status == "stale") {
		item.LastBackupStatus = shownBackup.status
	}
	if shownVerify != nil && shownVerify.run != nil {
		item.LastVerifiedAt = shownVerify.at()
		item.LastVerifiedSummary = shownVerify.run.Summary
		if shownVerify.status != "ok" {
			item.LastVerifiedSummary = strings.TrimSpace(shownVerify.status + ": " + shownVerify.run.Summary)
		}
	}

	switch {
	case failed:
		return "at_risk", nil
	case protected:
		return "protected", nil
	case anySucceeded || item.SnapshotCount > 0:
		return "warning", nil
	default:
		return "at_risk", nil
	}
}

// watchSnapshotAt is the time of the newest snapshot holding the share that
// the watch job's latest run found, from the result that run recorded.
func (s *Server) watchSnapshotAt(ctx context.Context, wj parsedBackupJob, sh domain.Share, ev runEvidence) (string, bool) {
	if ev.run == nil {
		return "", false
	}
	started, ok := parseRunTime(ev.run.StartedAt)
	res, found := jobs.LoadWatchResult(ctx, s.Store, wj.job.ID)
	if !ok || !found || res.CheckedAt.Before(started) {
		return "", false
	}
	var newest time.Time
	for _, p := range wj.paths {
		if t, ok := res.Folders[p]; ok && pathCovers(p, sh.Path) && t.After(newest) {
			newest = t
		}
	}
	if newest.IsZero() {
		return "", false
	}
	return newest.UTC().Format(time.RFC3339Nano), true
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
	if rj.shareID != "" {
		return sh.ID != "" && rj.shareID == sh.ID
	}
	for _, p := range rj.paths {
		if pathCovers(p, sh.Path) {
			return true
		}
	}
	return false
}

func pathCovers(parent, target string) bool {
	if !isSafeAbsPath(parent) || !isSafeAbsPath(target) {
		return false
	}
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

func isSafeAbsPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

func jobRunTimestamp(r domain.JobRun) string {
	if r.FinishedAt != "" {
		return r.FinishedAt
	}
	return r.StartedAt
}
