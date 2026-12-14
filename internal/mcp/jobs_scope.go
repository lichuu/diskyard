package mcp

import (
	"context"

	"diskyard/internal/jobs"
)

// checkJobScope refuses a caller who may not work with the saved job's kind
// (a scheduled folder move needs storage:write as well as jobs:run).
func (s *Server) checkJobScope(ctx context.Context, id string) error {
	caller, _ := principalFrom(ctx)
	return jobs.CheckJobScope(ctx, s.Store, id, caller.Can)
}
