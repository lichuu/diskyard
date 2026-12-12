package driver

import (
	"fmt"
	"sort"
	"strings"

	"diskyard/internal/domain"
)

// permSample is how many changes, skips and failures a folder permission
// report names.
const permSample = 20

// shareHostFacts are what every share is checked against on the host before
// it is applied, by the real driver and the mock alike, so the demo never
// accepts a share a real machine would refuse.
type shareHostFacts struct {
	// insideRoots and folder refuse a path outside the share roots, or a
	// folder that does not exist.
	insideRoots func(path string) error
	folder      func(path string) error
	// shareUsers lists the accounts Samba knows (pdbedit). It is called
	// only when a share names users.
	shareUsers func() (map[string]bool, error)
	sysUser    func(name string) bool
	sysGroup   func(name string) bool
}

func checkSharesOnHost(shares []domain.Share, f shareHostFacts) error {
	if err := domain.ValidateShares(shares); err != nil {
		return err
	}
	var smbUsers map[string]bool
	for _, sh := range shares {
		if err := f.insideRoots(sh.Path); err != nil {
			return err
		}
		if err := f.folder(sh.Path); err != nil {
			return fmt.Errorf("share %q: %w", sh.Name, err)
		}
		if !sh.SMB.Enabled {
			continue
		}
		if len(sh.SMB.Users) > 0 && smbUsers == nil {
			var err error
			if smbUsers, err = f.shareUsers(); err != nil {
				return fmt.Errorf("share %q: can't check its users: %w", sh.Name, err)
			}
		}
		names := make([]string, 0, len(sh.SMB.Users))
		for u := range sh.SMB.Users {
			names = append(names, u)
		}
		sort.Strings(names)
		for _, u := range names {
			if !smbUsers[u] {
				return fmt.Errorf("share %q: share user %q does not exist", sh.Name, u)
			}
		}
		if sh.SMB.ForceUser != "" && !f.sysUser(sh.SMB.ForceUser) {
			return fmt.Errorf("share %q: force user %q does not exist", sh.Name, sh.SMB.ForceUser)
		}
		if sh.SMB.ForceGroup != "" && !f.sysGroup(sh.SMB.ForceGroup) {
			return fmt.Errorf("share %q: force group %q does not exist", sh.Name, sh.SMB.ForceGroup)
		}
		for _, u := range sh.SMB.InvalidUsers {
			if g, ok := strings.CutPrefix(u, "@"); ok && !f.sysGroup(g) {
				return fmt.Errorf("share %q: refused group %q does not exist", sh.Name, g)
			}
		}
	}
	return nil
}
