package web

import (
	"context"

	"diskyard/internal/domain"
)

// checkStoragePlan refuses a storage plan that would mount a new pool outside
// the share roots, or take away the folder of a share.
func (s *Server) checkStoragePlan(ctx context.Context, plan domain.StoragePlan) error {
	cfg, err := s.Store.GetConfig(ctx)
	if err != nil {
		return err
	}
	shares, err := s.Store.ListShares(ctx)
	if err != nil {
		return err
	}
	return domain.CheckStoragePlanAgainstShares(plan, cfg.ShareRoots, shares)
}
