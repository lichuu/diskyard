package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"

	"diskyard/internal/domain"
)

// unraidOwnerComment marks the account diskyard creates for user 99. It is
// never a share user: it gets no Samba password and no login.
const unraidOwnerComment = "diskyard Unraid file owner"

// unraidOwnership resolves who new files would belong to if an Unraid
// import kept Unraid's ownership: the account with user ID 99 when there is
// one, else the account diskyard would create, and the group with ID 100.
// users and groups map names to IDs (/etc/passwd, /etc/group);
// shareUsers are the Samba accounts.
func unraidOwnership(users, groups map[string]int, shareUsers map[string]bool) domain.UnraidOwnership {
	own := domain.UnraidOwnership{
		UID: domain.UnraidOwnerUID, GID: domain.UnraidOwnerGID,
		FileMode: domain.UnraidFileMode, DirectoryMode: domain.UnraidDirectoryMode,
	}
	var problems []string
	if holders := namesWithID(users, own.UID); len(holders) > 0 {
		own.User, own.UserExists = holders[0], true
		switch {
		case len(holders) > 1:
			problems = append(problems, fmt.Sprintf("user ID %d belongs to several accounts (%s)", own.UID, strings.Join(holders, ", ")))
		case shareUsers[own.User]:
			problems = append(problems, fmt.Sprintf("user ID %d belongs to the share user %s", own.UID, own.User))
		case !domain.UserNameRe.MatchString(own.User):
			problems = append(problems, fmt.Sprintf("user ID %d belongs to %s, a name Samba's force user cannot take", own.UID, own.User))
		}
	} else {
		own.User = domain.UnraidOwnerName
		if id, taken := users[own.User]; taken {
			problems = append(problems, fmt.Sprintf("the account %s already exists with user ID %d", own.User, id))
		}
	}
	if holders := namesWithID(groups, own.GID); len(holders) > 0 {
		own.Group = holders[0]
		if !domain.UserNameRe.MatchString(own.Group) || own.Group == "root" {
			problems = append(problems, fmt.Sprintf("group ID %d is %s, a name Samba's force group cannot take", own.GID, own.Group))
		}
	} else {
		problems = append(problems, fmt.Sprintf("no group has ID %d", own.GID))
	}
	own.Problem = strings.Join(problems, "; ")
	return own
}

func namesWithID(m map[string]int, id int) []string {
	var out []string
	for name, v := range m {
		if v == id {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// unraidUnwritable lists the share folders user uid with group gid cannot
// write into, judged by their mode bits. stat returns a folder's owner,
// group and mode.
func unraidUnwritable(shares []domain.ImportableShare, uid, gid int, stat func(string) (int, int, os.FileMode, error)) []string {
	var out []string
	for _, imp := range shares {
		if imp.Unsupported != "" || imp.Share.Path == "" || !imp.Share.SMB.Enabled {
			continue
		}
		u, g, mode, err := stat(imp.Share.Path)
		if err != nil {
			continue
		}
		// The kernel checks the owner bits, else the group bits, else
		// the others bits: write and search are both needed.
		bits := os.FileMode(0o003)
		switch {
		case u == uid:
			bits = 0o300
		case g == gid:
			bits = 0o030
		}
		if mode.Perm()&bits != bits {
			out = append(out, imp.Share.Path)
		}
	}
	return out
}

func statFolderOwner(path string) (int, int, os.FileMode, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, errors.New("no owner")
	}
	return int(st.Uid), int(st.Gid), fi.Mode(), nil
}

func shareUserNames(users []domain.ShareUser) map[string]bool {
	out := make(map[string]bool, len(users))
	for _, u := range users {
		out[u.Name] = true
	}
	return out
}

// currentUnraidOwnership resolves the ownership from this server's
// accounts.
func (h *LinuxHost) currentUnraidOwnership(ctx context.Context) (domain.UnraidOwnership, error) {
	users, err := h.ListUsers(ctx)
	if err != nil {
		return domain.UnraidOwnership{}, err
	}
	own := unraidOwnership(readPasswdUIDs(), readGroupGIDs(), shareUserNames(users))
	if err := h.refuseNewAccount(own.User, unraidOwnerAttrs()); err != nil && !own.UserExists && own.Problem == "" {
		own.Problem = err.Error()
	}
	return own, nil
}

// CreateUnraidOwner creates the account for user 99 that an Unraid import
// keeping Unraid's ownership writes new files as. It takes no arguments on
// purpose: the ID, the name and the group are fixed, so the web server
// cannot ask root for any other account. The account has no password, no
// login shell and no home folder, and is not a share user. It is refused
// when the ID or the name is taken by another account; when an account
// already has the ID, that account is used and nothing is created.
func (h *LinuxHost) CreateUnraidOwner(ctx context.Context) (domain.UnraidOwnership, error) {
	own, err := h.currentUnraidOwnership(ctx)
	if err != nil {
		return own, err
	}
	if own.Problem != "" {
		return own, errors.New(own.Problem)
	}
	if own.UserExists {
		return own, nil
	}
	if err := h.addAccount(ctx, domain.UnraidOwnerName, unraidOwnerAttrs(), unraidOwnerUseradd()); err != nil {
		return own, err
	}
	if id, ok := readPasswdUIDs()[domain.UnraidOwnerName]; !ok || id != domain.UnraidOwnerUID {
		return own, fmt.Errorf("useradd did not create %s with user ID %d", domain.UnraidOwnerName, domain.UnraidOwnerUID)
	}
	own.UserExists = true
	return own, nil
}

// unraidOwnerUseradd is the one useradd call CreateUnraidOwner makes.
// useradd itself refuses a taken ID or name (no --non-unique) and leaves
// the password locked.
func unraidOwnerUseradd() []string {
	return []string{
		"--system",
		"--uid", fmt.Sprint(domain.UnraidOwnerUID),
		"--gid", fmt.Sprint(domain.UnraidOwnerGID),
		"--no-user-group",
		"--no-create-home", "--home-dir", "/nonexistent",
		"--shell", nologinShell(),
		"--comment", unraidOwnerComment,
		"--", domain.UnraidOwnerName,
	}
}

// refuseShareUser says why an existing account must never become a share
// user: root, and the account diskyard made to own Unraid's files.
func refuseShareUser(name string) error {
	if id, ok := readPasswdUIDs()[name]; (ok && id == 0) || name == "root" {
		return fmt.Errorf("%s cannot be a share user", name)
	}
	if readPasswdComments()[name] == unraidOwnerComment {
		return fmt.Errorf("%s owns the files of imported Unraid shares and cannot be a share user", name)
	}
	return nil
}

// refuseNewShareUser also refuses the accounts the system runs its services
// as: a Samba password would make one of them a way in. Accounts of people and
// those Diskyard made, whatever their ID, are fine.
func refuseNewShareUser(name string) error {
	if err := refuseShareUser(name); err != nil {
		return err
	}
	const firstPerson, nobody = 1000, 65534
	id, ok := readPasswdUIDs()[name]
	if ok && (id < firstPerson || id == nobody) && readPasswdComments()[name] != managedUserComment {
		return fmt.Errorf("%s is an account of the system and cannot be a share user: choose another name", name)
	}
	return nil
}
