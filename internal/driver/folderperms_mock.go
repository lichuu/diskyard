package driver

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"diskyard/internal/domain"
)

// idMaps are the mock's accounts and groups by name, as /etc/passwd and
// /etc/group would give them. The caller holds m.mu.
func (m *MockHost) idMaps() (map[string]int, map[string]int) {
	uids := map[string]int{"root": 0, "nobody": 65534}
	gids := map[string]int{"root": 0, "users": 100, "nogroup": 65534}
	for name, u := range m.users {
		uids[name] = u.UID
		gids[name] = u.UID
	}
	return uids, gids
}

// shareFacts checks shares against the mock's folders and accounts. The
// caller holds m.mu.
func (m *MockHost) shareFacts(roots []string) shareHostFacts {
	uids, gids := m.idMaps()
	return shareHostFacts{
		insideRoots: func(p string) error {
			if !inRoots(roots, p) {
				return fmt.Errorf("%s is outside allowed share roots", p)
			}
			return nil
		},
		folder: func(p string) error {
			if _, ok := m.folders[p]; !ok {
				return fmt.Errorf("folder %s does not exist", p)
			}
			return nil
		},
		shareUsers: func() (map[string]bool, error) {
			out := map[string]bool{}
			for name := range m.users {
				out[name] = true
			}
			return out, nil
		},
		sysUser:  func(n string) bool { _, ok := uids[n]; return ok },
		sysGroup: func(n string) bool { _, ok := gids[n]; return ok },
	}
}

func (m *MockHost) InspectShareFolder(_ context.Context, roots []string, path string) (domain.ShareFolder, error) {
	if !inRoots(roots, path) {
		return domain.ShareFolder{}, fmt.Errorf("%s is outside allowed share roots", path)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.folders[path]; !ok {
		return domain.ShareFolder{}, fmt.Errorf("folder %s does not exist", path)
	}
	return domain.ShareFolder{Path: path, FSType: "zfs", OwnDataset: true}, nil
}

// mockResolve accepts a name the mock knows, or the number the folder
// already has, as the real driver does.
func mockResolve(kind, name, current string, byName map[string]int) (string, int, error) {
	if id, ok := byName[name]; ok {
		return name, id, nil
	}
	if name == current {
		if n, err := strconv.Atoi(name); err == nil {
			return name, n, nil
		}
	}
	return "", 0, fmt.Errorf("unknown %s %q", kind, name)
}

// SetFolderPerms applies the same rules as the real driver to the mock's
// folders (the mock keeps no files, so a recursive change covers the
// folders inside).
func (m *MockHost) SetFolderPerms(_ context.Context, roots []string, req domain.SetFolderPermsRequest) (domain.FolderPermsReport, error) {
	rep := domain.FolderPermsReport{Path: req.Path, DryRun: req.DryRun,
		Changes: []domain.FolderPermsChange{}, SkippedPaths: []domain.FolderPermsNote{}, Failures: []domain.FolderPermsNote{}}
	if err := req.Validate(); err != nil {
		return rep, err
	}
	if !inRoots(roots, req.Path) {
		return rep, fmt.Errorf("%s is outside allowed share roots", req.Path)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	top, ok := m.folders[req.Path]
	if !ok {
		return rep, fmt.Errorf("folder %s not found", req.Path)
	}
	uids, gids := m.idMaps()
	curUID, curGID := uids[top.Owner], gids[top.Group]
	nextUID, nextGID := curUID, curGID
	if req.Owner != "" {
		_, id, err := mockResolve("owner", req.Owner, top.Owner, uids)
		if err != nil {
			return rep, err
		}
		nextUID = id
	}
	if req.Group != "" {
		_, id, err := mockResolve("group", req.Group, top.Group, gids)
		if err != nil {
			return rep, err
		}
		nextGID = id
	}
	curMode, _ := domain.ParseFolderMode(top.Mode)
	nextMode := curMode
	if req.Mode != "" {
		nextMode, _ = domain.ParseFolderMode(req.Mode)
	}
	if err := domain.CheckFolderPermsSafety(
		domain.FolderOwnership{UID: curUID, GID: curGID, Mode: curMode},
		domain.FolderOwnership{UID: nextUID, GID: nextGID, Mode: nextMode},
		req.Owner != "", req.Group != "", req.Recursive,
	); err != nil {
		return rep, err
	}
	for _, list := range [][]domain.ACLEntry{req.ACL, req.DefaultACL} {
		for _, e := range list {
			byName := uids
			if e.Kind == "group" {
				byName = gids
			}
			if _, ok := byName[e.Name]; !ok && !mockHasEntry(top, e) {
				return rep, fmt.Errorf("unknown ACL %s %q", e.Kind, e.Name)
			}
		}
	}

	paths := []string{req.Path}
	if req.Recursive {
		for p := range m.folders {
			if strings.HasPrefix(p, req.Path+"/") {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths[1:])
	}
	if len(paths) > domain.FolderPermsLimit {
		return rep, fmt.Errorf("%s holds more than %d files and folders", req.Path, domain.FolderPermsLimit)
	}
	for _, p := range paths {
		cur := m.folders[p]
		next := cur
		if req.Owner != "" {
			next.Owner = req.Owner
		}
		if req.Group != "" {
			next.Group = req.Group
		}
		if req.Mode != "" {
			next.Mode = fmt.Sprintf("%04o", nextMode)
			next.SetGID = nextMode&0o2000 != 0
		}
		if req.ACL != nil {
			next.ACL = append([]domain.ACLEntry{}, req.ACL...)
		}
		if req.DefaultACL != nil {
			next.DefaultACL = append([]domain.ACLEntry{}, req.DefaultACL...)
		}
		next.Mask = mockMask(cur, next, req.Mask)
		rep.Folders++
		before, after := mockDescribe(cur), mockDescribe(next)
		if before == after {
			continue
		}
		rep.ChangedFolders++
		if len(rep.Changes) < permSample {
			rep.Changes = append(rep.Changes, domain.FolderPermsChange{Path: p, Before: before, After: after})
		}
		if !req.DryRun {
			m.folders[p] = next
		}
	}
	return rep, nil
}

func mockHasEntry(fp domain.FolderPerms, e domain.ACLEntry) bool {
	for _, list := range [][]domain.ACLEntry{fp.ACL, fp.DefaultACL} {
		for _, x := range list {
			if x.Kind == e.Kind && x.Name == e.Name {
				return true
			}
		}
	}
	return false
}

// mockMask follows the real driver: a given mask wins, an unchanged group
// and entry list keeps the mask, anything else recomputes it.
func mockMask(cur, next domain.FolderPerms, given string) string {
	if len(next.ACL) == 0 {
		return ""
	}
	if given != "" {
		p, _ := domain.ParseACLPerm(given)
		return domain.FormatACLPerm(p)
	}
	group := func(mode string) uint16 {
		v, _ := domain.ParseFolderMode(mode)
		return uint16(v>>3) & 7
	}
	if cur.Mask != "" && group(cur.Mode) == group(next.Mode) && mockSameACL(cur.ACL, next.ACL) {
		return cur.Mask
	}
	m := group(next.Mode)
	for _, e := range next.ACL {
		p, _ := domain.ParseACLPerm(e.Perm)
		m |= p
	}
	return domain.FormatACLPerm(m)
}

func mockSameACL(a, b []domain.ACLEntry) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(l []domain.ACLEntry) []string {
		out := make([]string, len(l))
		for i, e := range l {
			p, _ := domain.ParseACLPerm(e.Perm)
			out[i] = e.Kind + ":" + e.Name + ":" + domain.FormatACLPerm(p)
		}
		sort.Strings(out)
		return out
	}
	ka, kb := key(a), key(b)
	for i := range ka {
		if ka[i] != kb[i] {
			return false
		}
	}
	return true
}

func mockDescribe(fp domain.FolderPerms) string {
	var acl, def []string
	for _, e := range fp.ACL {
		p, _ := domain.ParseACLPerm(e.Perm)
		acl = append(acl, e.Kind+":"+e.Name+":"+domain.FormatACLPerm(p))
	}
	for _, e := range fp.DefaultACL {
		p, _ := domain.ParseACLPerm(e.Perm)
		def = append(def, e.Kind+":"+e.Name+":"+domain.FormatACLPerm(p))
	}
	sort.Strings(acl)
	sort.Strings(def)
	out := fmt.Sprintf("%s:%s %s", fp.Owner, fp.Group, fp.Mode)
	if len(acl) > 0 {
		out += " acl(" + strings.Join(acl, ",") + ",mask:" + fp.Mask + ")"
	}
	if len(def) > 0 {
		out += " default(" + strings.Join(def, ",") + ")"
	}
	return out
}
