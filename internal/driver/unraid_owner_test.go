package driver

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestUnraidOwnership(t *testing.T) {
	debian := func() map[string]int { return map[string]int{"root": 0, "nobody": 65534, "alice": 1000} }
	groups := map[string]int{"root": 0, "users": 100, "nogroup": 65534}

	t.Run("missing account is offered for creation", func(t *testing.T) {
		own := unraidOwnership(debian(), groups, map[string]bool{"alice": true})
		want := domain.UnraidOwnership{UID: 99, GID: 100, User: "unraid-nobody", Group: "users", FileMode: "0666", DirectoryMode: "0777"}
		if own.User != want.User || own.UserExists || own.Group != want.Group || own.UID != 99 || own.GID != 100 ||
			own.FileMode != want.FileMode || own.DirectoryMode != want.DirectoryMode || own.Problem != "" {
			t.Errorf("own = %+v", own)
		}
	})
	t.Run("an account with ID 99 is used", func(t *testing.T) {
		u := debian()
		u["nfsnobody"] = 99
		own := unraidOwnership(u, groups, nil)
		if own.User != "nfsnobody" || !own.UserExists || own.Problem != "" {
			t.Errorf("own = %+v", own)
		}
	})
	for _, tc := range []struct {
		name       string
		users      map[string]int
		groups     map[string]int
		shareUsers map[string]bool
		want       string
	}{
		{"ID 99 is a share user", map[string]int{"bob": 99}, groups, map[string]bool{"bob": true}, "belongs to the share user bob"},
		{"ID 99 has two names", map[string]int{"a": 99, "b": 99}, groups, nil, "several accounts (a, b)"},
		{"the name has another ID", map[string]int{"unraid-nobody": 1500}, groups, nil, "unraid-nobody already exists with user ID 1500"},
		{"no group 100", map[string]int{}, map[string]int{"staff": 50}, nil, "no group has ID 100"},
		{"group 100 is root", map[string]int{}, map[string]int{"root": 100}, nil, "group ID 100 is root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := unraidOwnership(tc.users, tc.groups, tc.shareUsers)
			if !strings.Contains(own.Problem, tc.want) {
				t.Errorf("problem = %q, want %q", own.Problem, tc.want)
			}
		})
	}
}

// The account the agent creates is fixed: ID 99, group 100, no home, no
// login, not a share user (its comment marks it), never a duplicate ID.
func TestUnraidOwnerUseradd(t *testing.T) {
	got := strings.Join(unraidOwnerUseradd(), " ")
	want := "--system --uid 99 --gid 100 --no-user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin --comment " + unraidOwnerComment + " -- unraid-nobody"
	if got != want {
		t.Errorf("useradd %s\nwant    %s", got, want)
	}
	if slices.Contains(unraidOwnerUseradd(), "--non-unique") || slices.Contains(unraidOwnerUseradd(), "-o") {
		t.Error("useradd may reuse a taken ID")
	}
}

func TestUnraidUnwritable(t *testing.T) {
	type st struct {
		uid, gid int
		mode     os.FileMode
	}
	folders := map[string]st{
		"/mnt/user/unraid": {99, 100, 0o777},
		"/mnt/user/owner":  {99, 0, 0o700},
		"/mnt/user/ownerr": {99, 100, 0o577}, // the owner bits decide
		"/mnt/user/group":  {0, 100, 0o770},
		"/mnt/user/root":   {0, 0, 0o755},
		"/mnt/user/open":   {0, 0, 0o1777},
	}
	var shares []domain.ImportableShare
	for _, p := range []string{"/mnt/user/unraid", "/mnt/user/owner", "/mnt/user/ownerr", "/mnt/user/group", "/mnt/user/root", "/mnt/user/open", "/mnt/user/gone"} {
		shares = append(shares, domain.ImportableShare{Share: domain.Share{Path: p, SMB: domain.SMBConfig{Enabled: true}}})
	}
	// NFS-only shares are not written over SMB.
	shares = append(shares, domain.ImportableShare{Share: domain.Share{Path: "/mnt/user/root"}})
	got := unraidUnwritable(shares, 99, 100, func(p string) (int, int, os.FileMode, error) {
		s, ok := folders[p]
		if !ok {
			return 0, 0, 0, errors.New("missing")
		}
		return s.uid, s.gid, s.mode, nil
	})
	if want := []string{"/mnt/user/ownerr", "/mnt/user/root"}; !slices.Equal(got, want) {
		t.Errorf("unwritable = %v, want %v", got, want)
	}
}
