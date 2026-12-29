package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// jobUpdateBody is an edit of a job. A field left out keeps what the job
// has: its name, schedule, pause state, spec, secret, repository
// credentials and report token. A spec that is given replaces the whole
// stored spec.
type jobUpdateBody struct {
	ExpectedUpdatedAt    string            `json:"expectedUpdatedAt,omitempty" doc:"Reject the edit if the stored job changed since this updatedAt value."`
	Name                 *string           `json:"name,omitempty" doc:"Omit to keep the job's name"`
	Kind                 string            `json:"kind,omitempty" doc:"Optional; must equal the job's kind"`
	Schedule             *string           `json:"schedule,omitempty" doc:"5-field cron expression or a shortcut such as @daily; \"\" clears it so the job runs only by hand. Omit to keep the job's schedule"`
	Enabled              *bool             `json:"enabled,omitempty" doc:"Omit to keep the job's current state"`
	Spec                 json.RawMessage   `json:"spec,omitempty" doc:"The job's whole spec: it replaces the stored one, so a field left out of it is removed or reset to its default (the stored secretName, backup program and report token are kept). Omit to keep the spec"`
	Secret               string            `json:"secret,omitempty" doc:"New password or key; empty keeps the stored one"`
	ClearSecret          bool              `json:"clearSecret,omitempty"`
	RepoCredentials      map[string]string `json:"repoCredentials,omitempty" doc:"Storage credentials of the job's repository by variable name; an empty value keeps the stored one"`
	ClearRepoCredentials []string          `json:"clearRepoCredentials,omitempty"`
	ReportToken          string            `json:"reportToken,omitempty" doc:"New token sent with the job's report; empty keeps the stored one while the report address stays the same"`
}

func jobErr(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("job not found")
	case errors.Is(err, store.ErrDeclarative), errors.Is(err, jobs.ErrJobRunning), errors.Is(err, store.ErrStale), errors.Is(err, store.ErrConflict):
		return huma.Error409Conflict(conflictText(err))
	case jobs.IsAdminOnly(err), jobs.IsScope(err):
		return huma.Error403Forbidden(err.Error())
	case jobs.IsInvalid(err):
		return huma.Error400BadRequest(err.Error())
	}
	return huma.Error500InternalServerError(err.Error())
}

type schedulePreview struct {
	Valid    bool     `json:"valid"`
	Error    string   `json:"error,omitempty"`
	Next     []string `json:"next" doc:"The next run times, RFC 3339 in the server's time zone"`
	TimeZone string   `json:"timeZone"`
}

type repoCredentialsView struct {
	Tool        string `json:"tool"`
	Repo        string `json:"repo"`
	Backend     string `json:"backend"`
	PasswordSet bool   `json:"passwordSet"`
	// The programs new jobs on this restic repository use.
	BackupEngine string                    `json:"backupEngine,omitempty" enum:"restic,rustic" doc:"Program a new backup job to this restic repository uses by default"`
	VerifyEngine string                    `json:"verifyEngine,omitempty" enum:"restic,rustic" doc:"Program a new verify job of this restic repository uses by default"`
	Fields       []domain.CredentialStatus `json:"fields"`
	// What its storage costs, restic only.
	Price *domain.RepoPrice `json:"price,omitempty" doc:"What the storage of this restic repository costs: what was set, else the provider's list price where Diskyard knows it"`
	// What is known of a new job's share without reading it.
	ShareBytes       int64    `json:"shareBytes,omitempty" doc:"How much the share holds, only when it is a filesystem of its own"`
	ShareMonthlyCost *float64 `json:"shareMonthlyCost,omitempty" doc:"Estimated US dollars a month to store that much in this repository"`
}

// repoCredentialsView describes repo. For a new backup job, shareID and
// exclude are its share and exclude patterns as far as they are known: the
// program it gets depends on them.
func (s *Server) repoCredentialsView(ctx context.Context, tool, repo, shareID string, exclude []string) (repoCredentialsView, error) {
	fields, err := jobs.RepoCredentialStatus(ctx, s.Store, tool, repo)
	if err != nil {
		return repoCredentialsView{}, err
	}
	v := repoCredentialsView{Tool: tool, Repo: repo, Backend: domain.RepoBackend(tool, repo), Fields: fields}
	if tool == "restic" {
		v.PasswordSet = s.resticPasswordForRepo(ctx, repo) != ""
		var paths []string
		if shareID != "" {
			if p, err := s.Store.SharePathByID(ctx, shareID); err == nil {
				paths = []string{p}
				v.ShareBytes = s.Host.OwnFilesystemUsed(p)
			}
		}
		if repo != "" {
			price, err := s.Store.RepoPrice(ctx, repo)
			if err != nil {
				return repoCredentialsView{}, err
			}
			v.Price = &price
			if v.ShareBytes > 0 {
				v.ShareMonthlyCost = price.Monthly(v.ShareBytes)
			}
		}
		v.BackupEngine = s.Jobs.DefaultBackupEngine(ctx, repo, paths, exclude, nil)
		v.VerifyEngine = domain.BackupEngineName(jobs.RepoBackupEngine(ctx, s.Store, repo))
	}
	return v, nil
}

func (s *Server) registerJobEditOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "updateJob",
		Method:      http.MethodPut,
		Path:        "/api/v1/jobs/{id}",
		Summary:     "Edit a job: every setting, the schedule, and separately its secret. The job keeps its ID.",
		Description: "Send only what changes: a field left out keeps the job's current value, so leaving out schedule keeps it and \"schedule\": \"\" clears it. A spec that is sent replaces the stored spec as a whole. A change to what a run does (spec, secret, credentials) is refused with 409 while the job runs; name, schedule and enabled can change at any time.",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		ID   string `path:"id"`
		Body jobUpdateBody
	}) (*struct{ Body domain.Job }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		b := in.Body
		cur, err := s.Store.GetJob(ctx, in.ID)
		if err != nil {
			return nil, jobErr(err)
		}
		if err := jobs.CheckKindScope(cur.Kind, p.Can); err != nil {
			return nil, jobErr(err)
		}
		if b.ExpectedUpdatedAt == "" {
			b.ExpectedUpdatedAt = cur.UpdatedAt
		}
		j, err := s.Jobs.UpdateJob(ctx, in.ID, jobs.JobChange{
			ExpectedUpdatedAt: b.ExpectedUpdatedAt,
			Name:              b.Name, Kind: b.Kind, Schedule: b.Schedule, Enabled: b.Enabled, Spec: b.Spec,
			Secret: b.Secret, ClearSecret: b.ClearSecret,
			RepoCredentials: b.RepoCredentials, ClearRepoCredentials: b.ClearRepoCredentials,
			ReportToken: b.ReportToken,
			Admin:       p.Can("admin"), Actor: p.Actor,
		})
		if err != nil {
			s.audit(ctx, p, "job.update", in.ID, "error", err.Error())
			return nil, jobErr(err)
		}
		s.audit(ctx, p, "job.update", j.Name, "ok", j.Kind)
		if before, after := jobs.MoveConsent(cur.Spec), jobs.MoveConsent(j.Spec); before != after {
			if after == "" {
				after = "withdrawn: runs no longer close the folder"
			}
			s.audit(ctx, p, "job.move_consent", j.Name, "ok", after)
		}
		s.Events.Publish("jobs")
		return &struct{ Body domain.Job }{Body: j}, nil
	})

	for _, op := range []struct {
		path, id, summary string
		enabled           bool
	}{
		{"/api/v1/jobs/{id}/pause", "pauseJob", "Pause a job's schedule (a run in progress continues)", false},
		{"/api/v1/jobs/{id}/resume", "resumeJob", "Resume a paused job's schedule", true},
	} {
		huma.Register(api, huma.Operation{
			OperationID: op.id,
			Method:      http.MethodPost,
			Path:        op.path,
			Summary:     op.summary,
			Tags:        []string{"Jobs"},
		}, func(ctx context.Context, in *struct {
			ID string `path:"id"`
		}) (*struct{ Body domain.Job }, error) {
			p, err := requireScope(ctx, "jobs:run")
			if err != nil {
				return nil, err
			}
			if err := jobs.CheckJobScope(ctx, s.Store, in.ID, p.Can); err != nil {
				return nil, jobErr(err)
			}
			j, err := s.Jobs.SetEnabled(ctx, in.ID, op.enabled)
			if err != nil {
				return nil, jobErr(err)
			}
			action := "job.pause"
			if op.enabled {
				action = "job.resume"
			}
			s.audit(ctx, p, action, j.Name, "ok", "")
			s.Events.Publish("jobs")
			return &struct{ Body domain.Job }{Body: j}, nil
		})
	}

	huma.Register(api, huma.Operation{
		OperationID: "setJobProgram",
		Method:      http.MethodPost,
		Path:        "/api/v1/jobs/{id}/program",
		Summary:     "Choose the program a job uses for its restic repository",
		Description: "For backup.restic, backup.verify and backup.watch jobs on a restic repository, which stays as it is. Refused when the program is not installed or cannot do the job, and with 409 while the job runs.",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		ID   string `path:"id"`
		Body struct {
			Program string `json:"program" enum:"rustic,restic"`
		}
	}) (*struct{ Body domain.Job }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		if err := jobs.CheckJobScope(ctx, s.Store, in.ID, p.Can); err != nil {
			return nil, jobErr(err)
		}
		j, err := s.Jobs.SetProgram(ctx, in.ID, in.Body.Program, p.Can("admin"), p.Actor)
		if err != nil {
			s.audit(ctx, p, "job.program", in.ID, "error", err.Error())
			return nil, jobErr(err)
		}
		s.audit(ctx, p, "job.program", j.Name, "ok", in.Body.Program)
		s.Events.Publish("jobs")
		return &struct{ Body domain.Job }{Body: j}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "listJobRuns",
		Method:      http.MethodGet,
		Path:        "/api/v1/jobs/{id}/runs",
		Summary:     "A job's own run history, newest first",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		ID    string `path:"id"`
		Limit int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
	}) (*struct {
		Body struct {
			Runs []domain.JobRun `json:"runs"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		if _, err := s.Store.GetJob(ctx, in.ID); err != nil {
			return nil, jobErr(err)
		}
		runs, err := s.Store.ListJobRuns(ctx, in.ID, in.Limit)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Runs []domain.JobRun `json:"runs"`
			}
		}{}
		if runs == nil {
			runs = []domain.JobRun{}
		}
		out.Body.Runs = runs
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "previewSchedule",
		Method:      http.MethodPost,
		Path:        "/api/v1/schedule/preview",
		Summary:     "Check a cron schedule and list its next run times",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Schedule string `json:"schedule"`
			Count    int    `json:"count,omitempty" minimum:"0" maximum:"10"`
		}
	}) (*struct{ Body schedulePreview }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		n := in.Body.Count
		if n == 0 {
			n = 3
		}
		now := time.Now()
		zone, _ := now.Zone()
		out := schedulePreview{Valid: true, Next: []string{}, TimeZone: zone}
		times, err := jobs.NextRuns(in.Body.Schedule, now, n)
		if err != nil {
			out.Valid = false
			out.Error = strings.TrimPrefix(err.Error(), "expected exactly 5 fields, found ")
			if out.Error != err.Error() {
				out.Error = "A schedule has 5 fields (minute hour day-of-month month day-of-week); found " + out.Error
			}
		}
		for _, t := range times {
			out.Next = append(out.Next, t.Format(time.RFC3339))
		}
		return &struct{ Body schedulePreview }{Body: out}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getRepoCredentials",
		Method:      http.MethodGet,
		Path:        "/api/v1/backups/credentials",
		Summary:     "Which storage credentials a backup repository takes and which are stored (never their values)",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Tool    string   `query:"tool" default:"restic" enum:"restic,borg,kopia,pbs"`
		Repo    string   `query:"repo" required:"true"`
		ShareID string   `query:"shareId" doc:"The share a new backup job backs up, for backupEngine"`
		Exclude []string `query:"exclude,explode" doc:"The exclude patterns of a new backup job, for backupEngine"`
	}) (*struct{ Body repoCredentialsView }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		v, err := s.repoCredentialsView(ctx, in.Tool, strings.TrimSpace(in.Repo), in.ShareID, in.Exclude)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body repoCredentialsView }{Body: v}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setRepoCredentials",
		Method:      http.MethodPut,
		Path:        "/api/v1/backups/credentials",
		Summary:     "Store a backup repository's password and storage credentials",
		Description: "A credential left empty keeps its stored value; list a key in clear to remove it. Values are encrypted at rest and only ever given to the backup tool run for this repository.",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Tool        string            `json:"tool,omitempty" enum:"restic,borg,kopia,pbs"`
			Repo        string            `json:"repo"`
			Password    string            `json:"password,omitempty" doc:"restic only: the repository password"`
			Credentials map[string]string `json:"credentials,omitempty"`
			Clear       []string          `json:"clear,omitempty"`
		}
	}) (*struct{ Body repoCredentialsView }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		tool := in.Body.Tool
		if tool == "" {
			tool = "restic"
		}
		repo := strings.TrimSpace(in.Body.Repo)
		if repo == "" {
			return nil, huma.Error400BadRequest("repository is required")
		}
		if err := jobs.SetRepoCredentials(ctx, s.Store, tool, repo, in.Body.Password, in.Body.Credentials, in.Body.Clear); err != nil {
			return nil, jobErr(err)
		}
		s.audit(ctx, p, "backup.credentials", redactRepoForAudit(repo), "ok", tool)
		v, err := s.repoCredentialsView(ctx, tool, repo, "", nil)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body repoCredentialsView }{Body: v}, nil
	})
}

// redactRepoForAudit drops user:password@ from a repository URL.
func redactRepoForAudit(repo string) string {
	if i := strings.Index(repo, "://"); i >= 0 {
		rest := repo[i+3:]
		if at := strings.Index(rest, "@"); at >= 0 && !strings.Contains(rest[:at], "/") {
			return repo[:i+3] + "***@" + rest[at+1:]
		}
	}
	return repo
}
