package web

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
)

// How big backup repositories are and about what they cost. Whoever may
// read sees it, whoever may edit jobs sets the price, as with a
// repository's credentials, and only an admin has one measured now.

type backupPriceBody struct {
	Repo       string   `json:"repo" doc:"The repository's address, as its jobs have it"`
	PricePerTB *float64 `json:"pricePerTB,omitempty" doc:"US dollars per TB (1000^4 bytes) a month; leave out for no price"`
	FreeGB     float64  `json:"freeGB,omitempty" doc:"GB (1000^3 bytes) that cost nothing. A provider's allowance is per account: with several repositories in one account, set it on one of them and 0 on the others"`
}

func (s *Server) registerBackupUsageOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listBackupUsage",
		Method:      http.MethodGet,
		Path:        "/api/v1/backups/usage",
		Summary:     "How big each restic backup repository is and about what it costs a month",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Repositories []domain.RepoUsage `json:"repositories"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		list, err := s.Jobs.RepoUsages(ctx)
		if err != nil {
			return nil, jobErr(err)
		}
		out := &struct {
			Body struct {
				Repositories []domain.RepoUsage `json:"repositories"`
			}
		}{}
		out.Body.Repositories = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getJobBackupUsage",
		Method:      http.MethodGet,
		Path:        "/api/v1/jobs/{id}/usage",
		Summary:     "How big a restic backup job's repository is, about what it costs a month, and how it grew",
		Description: "The repository is measured after each successful backup. oldBytes is what old versions and deleted files still take at a provider with versioning or Object Lock, which bills them too; it is missing when the storage does not say.",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body domain.RepoUsage }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		u, err := s.Jobs.JobRepoUsage(ctx, in.ID)
		if err != nil {
			return nil, jobErr(err)
		}
		return &struct{ Body domain.RepoUsage }{Body: u}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID:   "measureJobBackup",
		Method:        http.MethodPost,
		Path:          "/api/v1/jobs/{id}/usage/measure",
		Summary:       "Measure a restic backup job's repository now, in the background",
		Description:   "Only reads the repository. Refused with 409 while it is being measured; measuring in the job's usage says when it is done.",
		Tags:          []string{"Protection"},
		DefaultStatus: http.StatusAccepted,
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body domain.RepoUsage }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if err := s.Jobs.MeasureRepository(ctx, in.ID); err != nil {
			if errors.Is(err, jobs.ErrMeasuring) {
				return nil, huma.Error409Conflict(err.Error())
			}
			return nil, jobErr(err)
		}
		s.audit(ctx, p, "backup.measure", in.ID, "ok", "")
		u, err := s.Jobs.JobRepoUsage(ctx, in.ID)
		if err != nil {
			return nil, jobErr(err)
		}
		return &struct{ Body domain.RepoUsage }{Body: u}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setBackupPrice",
		Method:      http.MethodPut,
		Path:        "/api/v1/backups/price",
		Summary:     "Set what a restic repository's storage costs, for the monthly estimate",
		Tags:        []string{"Protection"},
	}, func(ctx context.Context, in *struct{ Body backupPriceBody }) (*struct{ Body domain.RepoPrice }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		price := domain.RepoPrice{PerTB: in.Body.PricePerTB, FreeGB: in.Body.FreeGB}
		repo := strings.TrimSpace(in.Body.Repo)
		if err := s.Jobs.SetRepoPrice(ctx, repo, price); err != nil {
			return nil, jobErr(err)
		}
		s.audit(ctx, p, "backup.price", domain.RepoWithoutLogin(repo), "ok", "")
		s.Events.Publish("jobs")
		return &struct{ Body domain.RepoPrice }{Body: price}, nil
	})
}
