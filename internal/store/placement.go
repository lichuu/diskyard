package store

import (
	"context"
	"fmt"
	"strings"

	"diskyard/internal/domain"
)

// CheckPlacement runs before asking the privileged agent to inspect a tree.
// The agent independently applies its own root-owned path policy.
func (s *Store) CheckPlacement(ctx context.Context, req domain.StorageOpRequest) error {
	if req.Kind != "placement" && req.Placement == nil {
		return nil
	}
	if err := req.Validate(); err != nil {
		return err
	}
	if req.Placement.Proposed == nil {
		// move, pause, drain and detach work on the saved rule; its stored
		// paths are checked when the store resolves it.
		return nil
	}
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return err
	}
	shares, err := s.ListShares(ctx)
	if err != nil {
		return err
	}
	for i, path := range req.Placement.Proposed.Paths() {
		allowed := false
		for _, root := range cfg.ShareRoots {
			if strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/") {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("placement path %s is outside configured share roots", path)
		}
		for _, sh := range shares {
			if i == 0 && path == sh.Path {
				continue
			}
			if path == sh.Path || strings.HasPrefix(path, sh.Path+"/") || strings.HasPrefix(sh.Path, path+"/") {
				return fmt.Errorf("placement path overlaps share %s", sh.Name)
			}
		}
	}
	return nil
}
