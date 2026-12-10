package system

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"diskyard/internal/model"
)

// Who can reach a folder, for the warnings beside its permissions, and the
// groups a person may pick.

// reachTarget is a folder's permissions as read (FolderPermsRead) or as a
// change would leave them (PermPlan).
type reachTarget interface{ target() permState }

// ReachWarnings says, for each user an SMB share lists (users maps a name
// to rw or ro), when the folder at path, inside the share's folder
// sharePath, would not let them do what the share allows: enter every
// folder from the share's folder down, then read, and for rw write. Only
// the plain cases are judged: a user the host does not have is left out.
// When what the check needs cannot be read (a folder on the way, a user, a
// group's members), it says so in a sentence rather than show no warning.
// The caller leaves out shares that force a user or keep Windows
// permissions, where the answer is not in these bits.
func (s *System) ReachWarnings(ctx context.Context, share, sharePath, path string, t reachTarget, users map[string]string) []string {
	if path != sharePath && !strings.HasPrefix(path, sharePath+"/") {
		return nil
	}
	type step struct {
		path string
		p    permState
	}
	var chain []step
	for dir := sharePath; dir != path; {
		fd, err := s.openDir(dir)
		if err != nil {
			return []string{notChecked(share, s.Scrub(err.Error()))}
		}
		p, err := s.readPerms(fd, dir)
		_ = syscall.Close(fd) // read-only
		if err != nil {
			return []string{notChecked(share, s.Scrub(err.Error()))}
		}
		chain = append(chain, step{dir, p})
		rest := strings.TrimPrefix(path, dir+"/")
		next, _, _ := strings.Cut(rest, "/")
		dir = filepath.Join(dir, next)
	}
	target := t.target()
	names := make([]string, 0, len(users))
	for n := range users {
		names = append(names, n)
	}
	sort.Strings(names)
	gids := aclGIDs(target)
	for _, st := range chain {
		gids = append(gids, aclGIDs(st.p)...)
	}
	groups := map[uint32]map[string]bool{}
	var out []string
	for _, name := range names {
		who, found, err := s.whoIs(ctx, name, gids, groups)
		if err != nil {
			out = append(out, fmt.Sprintf("Whether %s, whom share %s lets in, can open this folder could not be checked: %s.", name, share, strings.TrimSuffix(s.Scrub(err.Error()), ".")))
			continue
		}
		if !found || who.uid == 0 {
			continue
		}
		blocked := ""
		for _, st := range chain {
			if !st.p.access.Allows(st.p.st.UID, st.p.st.GID, who, permX) {
				blocked = st.path
				break
			}
		}
		a := target.access
		switch {
		case blocked != "":
			out = append(out, fmt.Sprintf("%s is allowed into share %s, but the folder %s on the way does not let %s in.", name, share, blocked, name))
		case !a.Allows(target.st.UID, target.st.GID, who, permX):
			out = append(out, fmt.Sprintf("%s is allowed into share %s, but this folder does not let %s in.", name, share, name))
		case !a.Allows(target.st.UID, target.st.GID, who, permR):
			out = append(out, fmt.Sprintf("%s is allowed into share %s, but this folder does not let %s see what is in it.", name, share, name))
		case users[name] == model.PermRW && !a.Allows(target.st.UID, target.st.GID, who, permW):
			out = append(out, fmt.Sprintf("%s may write in share %s, but this folder does not let %s write.", name, share, name))
		}
	}
	return out
}

// aclGIDs are the groups whose membership decides access to p.
func aclGIDs(p permState) []uint32 {
	out := []uint32{p.st.GID}
	for _, g := range p.access.Groups {
		out = append(out, g.ID)
	}
	return out
}

// whoIs looks a user up: uid, primary group, and which of gids they are a
// member of. found is false when the host has no such user; err says what
// could not be read.
func (s *System) whoIs(ctx context.Context, name string, gids []uint32, cache map[uint32]map[string]bool) (aclWho, bool, error) {
	line, found, err := s.getent(ctx, "passwd", name)
	if err != nil || !found {
		return aclWho{}, false, err
	}
	f := strings.Split(line, ":")
	if len(f) < 4 {
		return aclWho{}, false, fmt.Errorf("the account entry for %s cannot be read", name)
	}
	uid, err1 := strconv.ParseUint(f[2], 10, 32)
	gid, err2 := strconv.ParseUint(f[3], 10, 32)
	if err1 != nil || err2 != nil {
		return aclWho{}, false, fmt.Errorf("the account entry for %s cannot be read", name)
	}
	who := aclWho{uid: uint32(uid), gids: map[uint32]bool{uint32(gid): true}}
	for _, g := range gids {
		members, ok := cache[g]
		if !ok {
			line, found, err := s.getent(ctx, "group", strconv.FormatUint(uint64(g), 10))
			if err != nil {
				return aclWho{}, false, fmt.Errorf("the members of group %d could not be read: %w", g, err)
			}
			members = map[string]bool{}
			if found {
				f := strings.Split(line, ":")
				if len(f) < 4 {
					return aclWho{}, false, fmt.Errorf("the entry for group %d cannot be read", g)
				}
				for _, m := range strings.Split(f[3], ",") {
					if m != "" {
						members[m] = true
					}
				}
			}
			cache[g] = members
		}
		if members[name] {
			who.gids[g] = true
		}
	}
	return who, true, nil
}

// notChecked says that a share's people could not be checked against the
// folder, and why.
func notChecked(share, why string) string {
	return fmt.Sprintf("Whether the people share %s lets in can open this folder could not be checked: %s.", share, strings.TrimSuffix(why, "."))
}

// PermOwners lists who a folder may be given to or name in an access list:
// the share users, and the host's ordinary accounts (ids 1000 to 59999),
// so a host that serves NFS only has people to pick too. Never root or a
// system account that is not a share user. Sorted, at most 500. shareErr
// is why the share users could not be read, when they could not.
func (s *System) PermOwners(ctx context.Context) (names []string, shareErr, err error) {
	seen := map[string]bool{}
	users, shareErr := s.ListUsers(ctx)
	for _, u := range users {
		if !u.Unsupported && u.UID != 0 && !seen[u.Name] {
			seen[u.Name] = true
			names = append(names, u.Name)
		}
	}
	res, err := s.Runner.Run(ctx, "getent", []string{"passwd"}, "")
	if err == nil && res.Code != 0 {
		err = fmt.Errorf("getent exited %d", res.Code)
	}
	if err != nil {
		return names, shareErr, fmt.Errorf("could not list the accounts: %w", err)
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 3 {
			continue
		}
		uid, err := strconv.Atoi(f[2])
		if err != nil || !ordinaryUID(uid) || !model.UserNameRe.MatchString(f[0]) || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		names = append(names, f[0])
	}
	sort.Strings(names)
	if len(names) > 500 {
		names = names[:500]
	}
	return names, shareErr, nil
}

// PermGroups lists the groups a folder may be given or name in an access
// list: users (gid 100) and ordinary groups (1000 to 59999), never root
// or the system's own, sorted, at most 500.
func (s *System) PermGroups(ctx context.Context) ([]string, error) {
	res, err := s.Runner.Run(ctx, "getent", []string{"group"}, "")
	if err != nil {
		return nil, fmt.Errorf("could not list the groups: %w", err)
	}
	if res.Code != 0 {
		return nil, fmt.Errorf("could not list the groups: getent exited %d", res.Code)
	}
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(res.Stdout, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 3 {
			continue
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil || !(gid == 100 || (gid >= minUserUID && gid <= maxUserUID)) {
			continue
		}
		if !model.UserNameRe.MatchString(f[0]) || f[0] == "root" || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		out = append(out, f[0])
	}
	sort.Strings(out)
	if len(out) > 500 {
		out = out[:500]
	}
	return out, nil
}
