package mcp

import (
	"context"
	"encoding/json"
	"net/http"
)

// backupUsageTools show how big backup repositories are and what they cost,
// through the API's own routes.
func (s *Server) backupUsageTools() []toolDef {
	num := map[string]any{"type": "number", "minimum": 0}
	return []toolDef{
		{
			Name: "get_backup_usage",
			Description: "How big restic backup repositories are, with the old versions the storage provider still bills for, and about what they cost a month. " +
				"With jobId, that job's repository with its size on each day; without, every repository.",
			Scope:       "read",
			InputSchema: obj(nil, map[string]any{"jobId": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					JobID string `json:"jobId"`
				}](args)
				if err != nil {
					return nil, err
				}
				if p.JobID == "" {
					return s.callAPI(ctx, http.MethodGet, "/api/v1/backups/usage", nil)
				}
				return s.callAPI(ctx, http.MethodGet, "/api/v1/jobs/"+esc(p.JobID)+"/usage", nil)
			},
		},
		{
			Name: "measure_backup", Description: "Measure a restic backup job's repository now, in the background; get_backup_usage has measuring until it is done. Only reads the repository.", Scope: "admin",
			InputSchema: obj([]string{"jobId"}, map[string]any{"jobId": str}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					JobID string `json:"jobId"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodPost, "/api/v1/jobs/"+esc(p.JobID)+"/usage/measure", nil)
			},
		},
		{
			Name: "set_backup_price", Description: "Set what a restic repository's storage costs, for the monthly estimate: US dollars per TB (1000^4 bytes) a month and the GB that are free. Without pricePerTB no cost is shown.", Scope: "jobs:run",
			InputSchema: obj([]string{"repo"}, map[string]any{"repo": str, "pricePerTB": num, "freeGB": num}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					Repo       string   `json:"repo"`
					PricePerTB *float64 `json:"pricePerTB,omitempty"`
					FreeGB     float64  `json:"freeGB,omitempty"`
				}](args)
				if err != nil {
					return nil, err
				}
				return s.callAPI(ctx, http.MethodPut, "/api/v1/backups/price", p)
			},
		},
	}
}
