package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"diskyard/internal/domain"
)

// ErrNothingSelected is returned by ImportShares when the request names no
// share and does not ask for all of them. Importing is never the default: a
// caller that names nothing previews instead.
var ErrNothingSelected = errors.New("name the shares to import, or ask for all of them; nothing was imported")

// ImportShares imports hand-written shares into diskyard. It imports exactly
// the named shares (or every importable one with req.All), in one change: if
// any selected share cannot be imported, nothing is.
//
// A share whose original enforces access limits diskyard cannot represent
// (its Restrictions) is imported only when req.Acknowledge names it ("*"
// acknowledges every selected share). With
// All, shares that cannot be imported at all are skipped and reported; a
// share with unacknowledged restrictions still refuses the whole import, so
// that "all" never quietly drops an access limit.
func (s *Store) ImportShares(ctx context.Context, host ShareHost, req domain.ImportSharesRequest) (domain.ImportSharesResult, error) {
	result := domain.ImportSharesResult{Imported: []string{}}
	if !req.All && len(req.Names) == 0 {
		return result, ErrNothingSelected
	}
	acked := func(name string) bool {
		return slices.ContainsFunc(req.Acknowledge, func(a string) bool { return a == "*" || strings.EqualFold(a, name) })
	}
	_, err := s.changeShares(ctx, host, func(ctx context.Context, tx *sql.Tx, cfg domain.SystemConfig, shares []domain.Share) error {
		avail, err := host.InspectImportableShares(ctx, cfg, shares)
		if err != nil {
			return err
		}
		var selected []domain.ImportableShare
		if req.All {
			for _, imp := range avail {
				if imp.Unsupported != "" {
					result.Skipped = append(result.Skipped, fmt.Sprintf("%s: %s", imp.Share.Name, imp.Unsupported))
					continue
				}
				selected = append(selected, imp)
			}
		} else {
			for _, name := range req.Names {
				i := slices.IndexFunc(avail, func(imp domain.ImportableShare) bool { return strings.EqualFold(imp.Share.Name, name) })
				if i < 0 {
					return fmt.Errorf("no hand-written share %q to import (it may already be managed by diskyard; see the import preview)", name)
				}
				if avail[i].Unsupported != "" {
					return fmt.Errorf("share %q cannot be imported: %s", avail[i].Share.Name, avail[i].Unsupported)
				}
				if !slices.ContainsFunc(selected, func(imp domain.ImportableShare) bool { return imp.Share.Name == avail[i].Share.Name }) {
					selected = append(selected, avail[i])
				}
			}
		}
		if len(selected) == 0 {
			return errors.New("no hand-written share can be imported")
		}
		var refused []string
		for _, imp := range selected {
			if len(imp.Restrictions) > 0 && !acked(imp.Share.Name) {
				refused = append(refused, fmt.Sprintf("%s: %s", imp.Share.Name, strings.Join(imp.Restrictions, "; ")))
			}
		}
		if len(refused) > 0 {
			return fmt.Errorf("not imported, because diskyard would not enforce these access limits of the original (acknowledge the share by name to import it anyway): %s", strings.Join(refused, " | "))
		}
		for _, imp := range selected {
			sh := imp.Share
			if err := s.declarativeAllowsTx(ctx, tx, sh.Name); err != nil {
				return err
			}
			if err := s.writeShare(ctx, tx, &sh, true); err != nil {
				if errors.Is(err, ErrConflict) {
					return fmt.Errorf("share %q: a share with that name already exists", sh.Name)
				}
				return fmt.Errorf("share %q: %w", sh.Name, err)
			}
			if err := s.recordShareHistoryTx(ctx, tx, sh, "import", actorFromContext(ctx)); err != nil {
				return err
			}
			result.Imported = append(result.Imported, sh.Name)
			for _, w := range imp.Warnings {
				result.Warnings = append(result.Warnings, sh.Name+": "+w)
			}
			for _, w := range imp.Restrictions {
				result.Warnings = append(result.Warnings, sh.Name+" (acknowledged): "+w)
			}
			result.RemoveFrom = append(result.RemoveFrom, imp.RemoveFrom...)
		}
		return nil
	})
	if err != nil {
		return domain.ImportSharesResult{Imported: []string{}}, err
	}
	return result, nil
}
