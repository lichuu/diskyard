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

// ImportUnraidShares imports the shares of an Unraid config folder into
// diskyard. It imports exactly the named shares (or every importable one
// with req.All), in one change: if any selected share cannot be imported,
// none is.
//
// The missing share users come first: every share user of the folder that
// diskyard does not know yet is created with the password hash from
// req.PasswordsFile when it holds one, so their password keeps working;
// users without a hash are reported in result.NeedsPassword to be set with
// diskyard user add NAME.
//
// With req.KeepOwnership, new files over SMB are written as user 99 and
// group 100 with Unraid's modes (see domain.UnraidOwnership); the account
// for user 99 is created only when req.CreateOwner confirms it.
//
// As with hand-written shares, a share whose original enforces access
// limits diskyard cannot represent (its Restrictions) is imported only when
// req.Acknowledge names it ("*" acknowledges every selected share). With
// All, shares that cannot be imported at all are skipped and reported; a
// share with unacknowledged restrictions still refuses the whole import, so
// that "all" never quietly drops an access limit.
func (s *Store) ImportUnraidShares(ctx context.Context, host ShareHost, req domain.ImportUnraidRequest) (domain.ImportUnraidResult, error) {
	result := domain.ImportUnraidResult{Imported: []string{}}
	if req.Dir == "" {
		return result, errors.New("name the Unraid config folder with dir")
	}
	if !req.All && len(req.Names) == 0 {
		return result, ErrNothingSelected
	}
	acked := func(name string) bool {
		return slices.ContainsFunc(req.Acknowledge, func(a string) bool { return a == "*" || strings.EqualFold(a, name) })
	}
	_, err := s.changeShares(ctx, host, func(ctx context.Context, tx *sql.Tx, cfg domain.SystemConfig, shares []domain.Share) error {
		imp, err := host.InspectUnraidShares(ctx, req.Dir, req.Root)
		if err != nil {
			return err
		}

		// Select and refuse first, so a refused import creates no users.
		var selected []domain.ImportableShare
		if req.All {
			for _, im := range imp.Shares {
				if im.Unsupported != "" {
					result.Skipped = append(result.Skipped, fmt.Sprintf("%s: %s", im.Share.Name, im.Unsupported))
					continue
				}
				selected = append(selected, im)
			}
		} else {
			for _, name := range req.Names {
				i := slices.IndexFunc(imp.Shares, func(im domain.ImportableShare) bool { return strings.EqualFold(im.Share.Name, name) })
				if i < 0 {
					return fmt.Errorf("no share %q in the Unraid config folder %s", name, req.Dir)
				}
				if imp.Shares[i].Unsupported != "" {
					return fmt.Errorf("share %q cannot be imported: %s", imp.Shares[i].Share.Name, imp.Shares[i].Unsupported)
				}
				if !slices.ContainsFunc(selected, func(im domain.ImportableShare) bool { return im.Share.Name == imp.Shares[i].Share.Name }) {
					selected = append(selected, imp.Shares[i])
				}
			}
		}
		if len(selected) == 0 {
			return errors.New("no share of the Unraid config folder can be imported")
		}
		var refused []string
		for _, im := range selected {
			if len(im.Restrictions) > 0 && !acked(im.Share.Name) {
				refused = append(refused, fmt.Sprintf("%s: %s", im.Share.Name, strings.Join(im.Restrictions, "; ")))
			}
		}
		if len(refused) > 0 {
			return fmt.Errorf("not imported, because diskyard would not enforce these access limits of the original (acknowledge the share by name to import it anyway): %s", strings.Join(refused, " | "))
		}

		if req.PasswordsFile != "" && imp.AccountsProblem != "" {
			return errors.New(imp.AccountsProblem)
		}

		// The owner of new files, when the import keeps Unraid's: only
		// after the refusals above, so a refused import creates nothing.
		var own *domain.UnraidOwnership
		if req.KeepOwnership {
			o := imp.Ownership
			if o.Problem != "" {
				return fmt.Errorf("Unraid's file ownership cannot be kept: %s", o.Problem)
			}
			if !o.UserExists {
				if !req.CreateOwner {
					return fmt.Errorf("no account has user ID %d: confirm creating %s to keep Unraid's file ownership", o.UID, o.User)
				}
				created, err := host.CreateUnraidOwner(ctx)
				if err != nil {
					return fmt.Errorf("creating the account for user ID %d: %w", o.UID, err)
				}
				o.User, o.Group, o.UserExists = created.User, created.Group, true
				result.CreatedOwner = created.User
			}
			own = &o
		}

		// The share users, before the shares that name them.
		known, err := host.ListUsers(ctx)
		if err != nil {
			return err
		}
		exists := make(map[string]bool, len(known))
		for _, u := range known {
			exists[u.Name] = true
		}
		for _, u := range imp.Users {
			if exists[u.Name] {
				continue
			}
			if req.PasswordsFile == "" {
				result.NeedsPassword = append(result.NeedsPassword, u.Name)
				continue
			}
			found, err := host.ImportUserHash(ctx, req.PasswordsFile, u.Name, u.UID)
			if err != nil {
				return err
			}
			if found {
				result.Created = append(result.Created, u.Name)
			} else {
				result.NeedsPassword = append(result.NeedsPassword, u.Name)
			}
		}

		for _, im := range selected {
			sh := im.Share
			if own != nil {
				// Existing files keep their owner: only the export changes.
				domain.KeepUnraidOwnership(&sh, *own)
			}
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
			for _, w := range im.Warnings {
				result.Warnings = append(result.Warnings, sh.Name+": "+w)
			}
			for _, w := range im.Restrictions {
				result.Warnings = append(result.Warnings, sh.Name+" (acknowledged): "+w)
			}
		}
		return nil
	})
	if err != nil {
		// The shares are undone, the accounts on the host are not.
		var kept []string
		if result.CreatedOwner != "" {
			kept = append(kept, "the account "+result.CreatedOwner)
		}
		if len(result.Created) > 0 {
			kept = append(kept, "the share users "+strings.Join(result.Created, ", "))
		}
		if len(kept) > 0 {
			err = fmt.Errorf("%w (no share was imported, but %s had been created before and stay)", err, strings.Join(kept, " and "))
		}
		return domain.ImportUnraidResult{Imported: []string{}, Created: result.Created, CreatedOwner: result.CreatedOwner}, err
	}
	return result, nil
}
