package driver

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

// Folder owner, group, mode and POSIX ACLs.
//
// A folder's state is read into permState with the owning group's own
// permission in the mode (the ACL's GROUP_OBJ), and the ACL mask apart:
// once a folder has a named entry, the group bits of st_mode are the mask
// (acl(5)), so reading them as the group's and writing them back would give
// the group whatever the most generous named entry has.
//
// A change is worked out for each entry from what that entry has (desired),
// compared with it, and written only when it differs, so saving what was
// read changes nothing. With Recursive the walk opens every entry relative
// to its folder with O_PATH|O_NOFOLLOW, looks at it with fstat first and
// only then reopens it through that descriptor, so a name swapped for a
// link after the look changes nothing outside the folder.

const (
	posixACLVersion uint32 = 2
	aclTagUserObj   uint16 = 0x01
	aclTagUser      uint16 = 0x02
	aclTagGroupObj  uint16 = 0x04
	aclTagGroup     uint16 = 0x08
	aclTagMask      uint16 = 0x10
	aclTagOther     uint16 = 0x20
	aclUndefinedID  uint32 = 0xffffffff

	xattrACLAccess  = "system.posix_acl_access"
	xattrACLDefault = "system.posix_acl_default"

	// maxPermDepth is how deep a recursive change goes.
	maxPermDepth = 128
)

// aclNamed is one named entry: a user (aclTagUser) or group (aclTagGroup).
type aclNamed struct {
	tag  uint16
	id   uint32
	perm uint16
}

// aclList is a whole POSIX ACL: the three base entries, the named entries
// (users first, then groups, each by id) and the mask.
type aclList struct {
	userObj, groupObj, other uint16
	named                    []aclNamed
	mask                     uint16
	hasMask                  bool
}

func sortNamed(n []aclNamed) {
	sort.Slice(n, func(i, j int) bool {
		if n[i].tag != n[j].tag {
			return n[i].tag < n[j].tag
		}
		return n[i].id < n[j].id
	})
}

func sameNamed(a, b []aclNamed) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (l *aclList) equal(o *aclList) bool {
	if l == nil || o == nil {
		return l == nil && o == nil
	}
	return l.userObj == o.userObj && l.groupObj == o.groupObj && l.other == o.other &&
		l.hasMask == o.hasMask && (!l.hasMask || l.mask == o.mask) && sameNamed(l.named, o.named)
}

// decodeACL reads a system.posix_acl_* xattr (version 2).
func decodeACL(buf []byte) (aclList, error) {
	var l aclList
	if len(buf) < 4 {
		return l, fmt.Errorf("posix acl buffer too short (%d bytes)", len(buf))
	}
	if ver := binary.LittleEndian.Uint32(buf[0:4]); ver != posixACLVersion {
		return l, fmt.Errorf("unsupported posix acl version %d", ver)
	}
	if (len(buf)-4)%8 != 0 {
		return l, fmt.Errorf("malformed posix acl payload length %d", len(buf))
	}
	for off := 4; off+8 <= len(buf); off += 8 {
		tag := binary.LittleEndian.Uint16(buf[off : off+2])
		perm := binary.LittleEndian.Uint16(buf[off+2:off+4]) & 7
		id := binary.LittleEndian.Uint32(buf[off+4 : off+8])
		switch tag {
		case aclTagUserObj:
			l.userObj = perm
		case aclTagGroupObj:
			l.groupObj = perm
		case aclTagOther:
			l.other = perm
		case aclTagMask:
			l.mask, l.hasMask = perm, true
		case aclTagUser, aclTagGroup:
			l.named = append(l.named, aclNamed{tag: tag, id: id, perm: perm})
		default:
			return l, fmt.Errorf("unknown posix acl tag 0x%04x", tag)
		}
	}
	sortNamed(l.named)
	return l, nil
}

// encodeACL writes l in the order the kernel requires: USER_OBJ, USER*,
// GROUP_OBJ, GROUP*, MASK, OTHER. A list with named entries always has a
// mask.
func encodeACL(l aclList) []byte {
	type raw struct {
		tag, perm uint16
		id        uint32
	}
	named := append([]aclNamed(nil), l.named...)
	sortNamed(named)
	out := []raw{{aclTagUserObj, l.userObj, aclUndefinedID}}
	for _, n := range named {
		if n.tag == aclTagUser {
			out = append(out, raw{n.tag, n.perm, n.id})
		}
	}
	out = append(out, raw{aclTagGroupObj, l.groupObj, aclUndefinedID})
	for _, n := range named {
		if n.tag == aclTagGroup {
			out = append(out, raw{n.tag, n.perm, n.id})
		}
	}
	if l.hasMask || len(named) > 0 {
		out = append(out, raw{aclTagMask, l.mask, aclUndefinedID})
	}
	out = append(out, raw{aclTagOther, l.other, aclUndefinedID})
	buf := make([]byte, 4+8*len(out))
	binary.LittleEndian.PutUint32(buf[0:4], posixACLVersion)
	for i, e := range out {
		off := 4 + 8*i
		binary.LittleEndian.PutUint16(buf[off:off+2], e.tag)
		binary.LittleEndian.PutUint16(buf[off+2:off+4], e.perm)
		binary.LittleEndian.PutUint32(buf[off+4:off+8], e.id)
	}
	return buf
}

// readACL reads one ACL xattr. ok is false when the filesystem keeps none.
func readACL(fd int, attr string) (l *aclList, ok bool, err error) {
	sz, err := unix.Fgetxattr(fd, attr, nil)
	if errors.Is(err, unix.ENODATA) {
		return nil, true, nil
	}
	if errors.Is(err, unix.EOPNOTSUPP) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	buf := make([]byte, sz)
	n, err := unix.Fgetxattr(fd, attr, buf)
	if err != nil {
		return nil, true, err
	}
	dec, err := decodeACL(buf[:n])
	if err != nil {
		return nil, true, err
	}
	return &dec, true, nil
}

// permState is one entry's owner, group, mode and ACLs. mode holds the
// owning group's own permission in its group digit; access is nil when the
// entry has no named entries (the mode says it all).
type permState struct {
	uid, gid uint32
	mode     uint32
	access   *aclList
	def      *aclList
}

func (s permState) equal(o permState) bool {
	return s.uid == o.uid && s.gid == o.gid && s.mode == o.mode && s.access.equal(o.access) && s.def.equal(o.def)
}

func readPermState(fd int, st *unix.Stat_t, isDir bool) (permState, bool, error) {
	s := permState{uid: st.Uid, gid: st.Gid, mode: st.Mode & 0o7777}
	access, ok, err := readACL(fd, xattrACLAccess)
	if err != nil {
		return s, ok, err
	}
	if access != nil && (len(access.named) > 0 || access.hasMask) {
		s.mode = s.mode&^0o070 | uint32(access.groupObj)<<3
		s.access = access
	}
	if isDir && ok {
		def, _, err := readACL(fd, xattrACLDefault)
		if err != nil {
			return s, ok, err
		}
		s.def = def
	}
	return s, ok, nil
}

// diskMode is the st_mode permission bits for s: with an ACL, the group
// digit is the mask.
func (s permState) diskMode() uint32 {
	if s.access != nil {
		return s.mode&^0o070 | uint32(s.access.mask)<<3
	}
	return s.mode
}

// permPlan is a resolved request. A nil field keeps what each entry has.
type permPlan struct {
	uid, gid *uint32
	mode     *uint32
	mask     *uint16
	named    *[]aclNamed
	defNamed *[]aclNamed
}

func unionPerm(group uint16, named []aclNamed) uint16 {
	m := group
	for _, n := range named {
		m |= n.perm
	}
	return m
}

// desired is what the plan makes of an entry that has cur. On a file the
// mode's execute bits are kept only where the file had them, and named
// entries and the mask lose x on a file that had none; a file never gets a
// set-user-ID, set-group-ID or sticky bit.
func (p permPlan) desired(cur permState, isDir bool) permState {
	next := permState{uid: cur.uid, gid: cur.gid, mode: cur.mode, def: cur.def}
	if p.uid != nil {
		next.uid = *p.uid
	}
	if p.gid != nil {
		next.gid = *p.gid
	}
	noExec := !isDir && cur.mode&0o111 == 0
	switch {
	case p.mode != nil && isDir:
		next.mode = *p.mode
	case p.mode != nil:
		next.mode = *p.mode&0o666 | *p.mode&cur.mode&0o111
	case !isDir && (next.uid != cur.uid || next.gid != cur.gid):
		// chown drops set-ID bits on a file; they are not put back.
		next.mode = cur.mode &^ 0o6000
	}
	var named []aclNamed
	if p.named != nil {
		named = append([]aclNamed(nil), *p.named...)
		if noExec {
			for i := range named {
				named[i].perm &^= 1
			}
		}
		sortNamed(named)
	} else if cur.access != nil {
		named = cur.access.named
	}
	groupPerm := uint16(next.mode>>3) & 7
	if len(named) > 0 {
		l := aclList{userObj: uint16(next.mode>>6) & 7, groupObj: groupPerm, other: uint16(next.mode) & 7, named: named, hasMask: true}
		switch {
		case p.mask != nil:
			l.mask = *p.mask
			if noExec {
				l.mask &^= 1
			}
		case cur.access != nil && cur.access.hasMask && sameNamed(named, cur.access.named) && groupPerm == uint16(cur.mode>>3)&7:
			// Nothing the mask covers changed: keep a mask narrowed on purpose.
			l.mask = cur.access.mask
		default:
			l.mask = unionPerm(groupPerm, named)
		}
		next.access = &l
	}
	if isDir && p.defNamed != nil {
		switch dn := *p.defNamed; {
		case len(dn) == 0:
			next.def = nil
		case cur.def != nil && sameNamed(dn, cur.def.named):
		default:
			l := aclList{userObj: uint16(next.mode>>6) & 7, groupObj: groupPerm, other: uint16(next.mode) & 7}
			if cur.def != nil {
				l.userObj, l.groupObj, l.other = cur.def.userObj, cur.def.groupObj, cur.def.other
			}
			l.named = append([]aclNamed(nil), dn...)
			sortNamed(l.named)
			l.mask, l.hasMask = unionPerm(l.groupObj, l.named), true
			next.def = &l
		}
	}
	return next
}

// applyPermState writes next over cur on fd.
func applyPermState(fd int, cur, next permState) error {
	if cur.uid != next.uid || cur.gid != next.gid {
		if err := unix.Fchown(fd, int(next.uid), int(next.gid)); err != nil {
			return fmt.Errorf("chown: %w", err)
		}
	}
	if next.access == nil && cur.access != nil {
		if err := unix.Fremovexattr(fd, xattrACLAccess); err != nil && !errors.Is(err, unix.ENODATA) {
			return fmt.Errorf("remove ACL: %w", err)
		}
	}
	if err := unix.Fchmod(fd, next.diskMode()); err != nil {
		return fmt.Errorf("chmod: %w", err)
	}
	if next.access != nil {
		if err := unix.Fsetxattr(fd, xattrACLAccess, encodeACL(*next.access), 0); err != nil {
			return fmt.Errorf("set ACL: %w", err)
		}
	}
	if !next.def.equal(cur.def) {
		if next.def == nil {
			if err := unix.Fremovexattr(fd, xattrACLDefault); err != nil && !errors.Is(err, unix.ENODATA) {
				return fmt.Errorf("remove default ACL: %w", err)
			}
		} else if err := unix.Fsetxattr(fd, xattrACLDefault, encodeACL(*next.def), 0); err != nil {
			return fmt.Errorf("set default ACL: %w", err)
		}
	}
	return nil
}

// idNames turns uids and gids into names for entries and reports.
type idNames struct {
	uidByName, gidByName map[string]int
	userByID, groupByID  map[int]string
}

func loadIDNames() idNames {
	u, g := readPasswdUIDs(), readGroupGIDs()
	return idNames{uidByName: u, gidByName: g, userByID: invertMap(u), groupByID: invertMap(g)}
}

func (n idNames) describe(s permState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s:%s %04o", nameOrID(n.userByID, int(s.uid)), nameOrID(n.groupByID, int(s.gid)), s.mode)
	list := func(label string, l *aclList) {
		if l == nil {
			return
		}
		parts := make([]string, 0, len(l.named)+1)
		for _, e := range n.entries(l.named) {
			parts = append(parts, e.Kind+":"+e.Name+":"+e.Perm)
		}
		parts = append(parts, "mask:"+domain.FormatACLPerm(l.mask))
		fmt.Fprintf(&b, " %s(%s)", label, strings.Join(parts, ","))
	}
	list("acl", s.access)
	list("default", s.def)
	return b.String()
}

func (n idNames) entries(named []aclNamed) []domain.ACLEntry {
	out := make([]domain.ACLEntry, 0, len(named))
	for _, e := range named {
		if e.tag == aclTagUser {
			out = append(out, domain.ACLEntry{Kind: "user", Name: nameOrID(n.userByID, int(e.id)), Perm: domain.FormatACLPerm(e.perm)})
		} else {
			out = append(out, domain.ACLEntry{Kind: "group", Name: nameOrID(n.groupByID, int(e.id)), Perm: domain.FormatACLPerm(e.perm)})
		}
	}
	return out
}

// resolveID turns an owner or group name into its id. A bare number is
// accepted only when it is what the folder already has: an id whose account
// is gone (files copied from another machine) is kept, never given out.
func resolveID(kind, name string, byName map[string]int, current uint32) (*uint32, error) {
	if name == "" {
		return nil, nil
	}
	if id, ok := byName[name]; ok && id >= 0 {
		v := uint32(id)
		return &v, nil
	}
	if n, err := strconv.ParseUint(name, 10, 32); err == nil && uint32(n) == current {
		v := current
		return &v, nil
	}
	return nil, fmt.Errorf("unknown %s %q", kind, name)
}

// resolveNamed turns ACL entries into ids. A bare number is accepted only
// for an entry the folder already has, so an entry whose account is gone can
// be kept or taken out.
func (n idNames) resolveNamed(list []domain.ACLEntry, existing *aclList) ([]aclNamed, error) {
	out := make([]aclNamed, 0, len(list))
	seen := map[[2]uint32]bool{}
	for _, e := range list {
		perm, err := domain.ParseACLPerm(e.Perm)
		if err != nil {
			return nil, err
		}
		tag, byName := aclTagUser, n.uidByName
		if e.Kind == "group" {
			tag, byName = aclTagGroup, n.gidByName
		}
		var id uint32
		if v, ok := byName[e.Name]; ok && v >= 0 {
			id = uint32(v)
		} else if num, err := strconv.ParseUint(e.Name, 10, 32); err == nil && existing != nil && hasNamed(existing.named, tag, uint32(num)) {
			id = uint32(num)
		} else {
			return nil, fmt.Errorf("unknown ACL %s %q", e.Kind, e.Name)
		}
		key := [2]uint32{uint32(tag), id}
		if seen[key] {
			return nil, fmt.Errorf("duplicate ACL entry for %s %q", e.Kind, e.Name)
		}
		seen[key] = true
		out = append(out, aclNamed{tag: tag, id: id, perm: perm})
	}
	sortNamed(out)
	return out, nil
}

func hasNamed(named []aclNamed, tag uint16, id uint32) bool {
	for _, n := range named {
		if n.tag == tag && n.id == id {
			return true
		}
	}
	return false
}

// Filesystems whose permissions belong to another server.
var remoteFSMagic = map[int64]string{
	0x6969:     "NFS",
	0xff534d42: "SMB",
	0xfe534d42: "SMB",
	0x517b:     "SMB",
}

func (h *LinuxHost) GetFolderPerms(_ context.Context, roots []string, path string) (domain.FolderPerms, error) {
	if err := ensureInsideRoots(roots, path); err != nil {
		return domain.FolderPerms{}, err
	}
	fd, err := openDirNoFollow(path)
	if err != nil {
		return domain.FolderPerms{}, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return domain.FolderPerms{}, err
	}
	s, aclOK, err := readPermState(fd, &st, true)
	if err != nil {
		return domain.FolderPerms{}, err
	}
	names := loadIDNames()
	fp := domain.FolderPerms{
		Path:       path,
		Owner:      nameOrID(names.userByID, int(s.uid)),
		Group:      nameOrID(names.groupByID, int(s.gid)),
		Mode:       fmt.Sprintf("%04o", s.mode),
		SetGID:     s.mode&unix.S_ISGID != 0,
		ACL:        []domain.ACLEntry{},
		DefaultACL: []domain.ACLEntry{},
		ACLSupport: aclOK,
	}
	if s.access != nil {
		fp.ACL = names.entries(s.access.named)
		fp.Mask = domain.FormatACLPerm(s.access.mask)
	}
	if s.def != nil {
		fp.DefaultACL = names.entries(s.def.named)
	}
	return fp, nil
}

// SetFolderPerms changes a folder and, with Recursive, everything inside
// it on the same filesystem. A recursive change is worked out in full first
// and refused before anything is written when it would look at more than
// domain.FolderPermsLimit entries.
func (h *LinuxHost) SetFolderPerms(_ context.Context, roots []string, req domain.SetFolderPermsRequest) (domain.FolderPermsReport, error) {
	if err := req.Validate(); err != nil {
		return domain.FolderPermsReport{}, err
	}
	if err := ensureInsideRoots(roots, req.Path); err != nil {
		return domain.FolderPermsReport{}, err
	}
	fd, err := openDirNoFollow(req.Path)
	if err != nil {
		return domain.FolderPermsReport{}, err
	}
	defer unix.Close(fd)
	var sfs unix.Statfs_t
	if err := unix.Fstatfs(fd, &sfs); err != nil {
		return domain.FolderPermsReport{}, err
	}
	if kind, remote := remoteFSMagic[int64(sfs.Type)]; remote {
		return domain.FolderPermsReport{}, fmt.Errorf("%s is on a %s mount; change its permissions on the server that holds it", req.Path, kind)
	}
	if sfs.Flags&unix.ST_RDONLY != 0 {
		return domain.FolderPermsReport{}, fmt.Errorf("%s is on a read-only filesystem", req.Path)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return domain.FolderPermsReport{}, err
	}
	cur, aclOK, err := readPermState(fd, &st, true)
	if err != nil {
		return domain.FolderPermsReport{}, err
	}
	wantsACL := len(req.ACL) > 0 || len(req.DefaultACL) > 0 || req.Mask != ""
	if wantsACL && !aclOK {
		return domain.FolderPermsReport{}, fmt.Errorf("the filesystem of %s keeps no POSIX ACLs; owner, group and mode can still change", req.Path)
	}

	names := loadIDNames()
	var plan permPlan
	if plan.uid, err = resolveID("owner", req.Owner, names.uidByName, cur.uid); err != nil {
		return domain.FolderPermsReport{}, err
	}
	if plan.gid, err = resolveID("group", req.Group, names.gidByName, cur.gid); err != nil {
		return domain.FolderPermsReport{}, err
	}
	if req.Mode != "" {
		m, _ := domain.ParseFolderMode(req.Mode)
		plan.mode = &m
	}
	if req.Mask != "" {
		m, _ := domain.ParseACLPerm(req.Mask)
		plan.mask = &m
	}
	if req.ACL != nil && aclOK {
		named, err := names.resolveNamed(req.ACL, cur.access)
		if err != nil {
			return domain.FolderPermsReport{}, err
		}
		plan.named = &named
	}
	if req.DefaultACL != nil && aclOK {
		named, err := names.resolveNamed(req.DefaultACL, cur.def)
		if err != nil {
			return domain.FolderPermsReport{}, err
		}
		plan.defNamed = &named
	}
	next := plan.desired(cur, true)
	if err := domain.CheckFolderPermsSafety(
		domain.FolderOwnership{UID: int(cur.uid), GID: int(cur.gid), Mode: cur.mode},
		domain.FolderOwnership{UID: int(next.uid), GID: int(next.gid), Mode: next.mode},
		req.Owner != "", req.Group != "", req.Recursive,
	); err != nil {
		return domain.FolderPermsReport{}, err
	}

	walk := func(dryRun bool) (*permWalker, error) {
		w := &permWalker{plan: plan, names: names, dryRun: dryRun, hardLinks: req.IncludeHardLinks, dev: st.Dev,
			rep: domain.FolderPermsReport{Path: req.Path, DryRun: dryRun,
				Changes: []domain.FolderPermsChange{}, SkippedPaths: []domain.FolderPermsNote{}, Failures: []domain.FolderPermsNote{}}}
		if err := w.top(fd, req.Path, &st); err != nil {
			return w, err
		}
		if req.Recursive {
			w.walkDir(fd, req.Path, 1)
		}
		return w, nil
	}
	if req.Recursive || req.DryRun {
		w, err := walk(true)
		if err != nil {
			return w.rep, err
		}
		if w.stopped {
			return w.rep, fmt.Errorf("%s holds more than %d files and folders; change a smaller folder, or use chown -R, chmod -R and setfacl -R in a terminal", req.Path, domain.FolderPermsLimit)
		}
		if req.DryRun {
			return w.rep, nil
		}
	}
	w, err := walk(false)
	if err != nil {
		return w.rep, err
	}
	if w.stopped {
		w.fail(req.Path, fmt.Sprintf("stopped after looking at %d entries: the folder grew past %d since the preview", domain.FolderPermsLimit, domain.FolderPermsLimit))
	}
	return w.rep, nil
}

type permWalker struct {
	plan      permPlan
	names     idNames
	dryRun    bool
	hardLinks bool
	dev       uint64
	seen      int
	stopped   bool
	rep       domain.FolderPermsReport
}

func (w *permWalker) skip(p, reason string) {
	w.rep.Skipped++
	if len(w.rep.SkippedPaths) < permSample {
		w.rep.SkippedPaths = append(w.rep.SkippedPaths, domain.FolderPermsNote{Path: p, Reason: reason})
	}
}

func (w *permWalker) fail(p, reason string) {
	w.rep.Failed++
	if len(w.rep.Failures) < permSample {
		w.rep.Failures = append(w.rep.Failures, domain.FolderPermsNote{Path: p, Reason: reason})
	}
}

// change works out and (unless a dry run) makes the change on one entry.
func (w *permWalker) change(fd int, st *unix.Stat_t, p string, isDir bool) error {
	cur, aclOK, err := readPermState(fd, st, isDir)
	if err != nil {
		return err
	}
	if !aclOK && (w.plan.named != nil && len(*w.plan.named) > 0 || isDir && w.plan.defNamed != nil && len(*w.plan.defNamed) > 0) {
		return errors.New("the filesystem keeps no POSIX ACLs")
	}
	next := w.plan.desired(cur, isDir)
	if cur.equal(next) {
		return nil
	}
	if isDir {
		w.rep.ChangedFolders++
	} else {
		w.rep.ChangedFiles++
	}
	if len(w.rep.Changes) < permSample {
		w.rep.Changes = append(w.rep.Changes, domain.FolderPermsChange{Path: p, Before: w.names.describe(cur), After: w.names.describe(next)})
	}
	if w.dryRun {
		return nil
	}
	if err := applyPermState(fd, cur, next); err != nil {
		var now unix.Stat_t
		if unix.Fstat(fd, &now) == nil {
			if half, _, rerr := readPermState(fd, &now, isDir); rerr == nil && applyPermState(fd, half, cur) == nil {
				return fmt.Errorf("%w; the old permissions were restored", err)
			}
		}
		return fmt.Errorf("%w; putting the old permissions back failed too", err)
	}
	return nil
}

func (w *permWalker) top(fd int, p string, st *unix.Stat_t) error {
	w.rep.Folders++
	return w.change(fd, st, p, true)
}

func (w *permWalker) walkDir(dirfd int, dirPath string, depth int) {
	if depth > maxPermDepth {
		w.fail(dirPath, fmt.Sprintf("more than %d levels deep; not entered", maxPermDepth))
		return
	}
	lfd, err := unix.Openat(dirfd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		w.fail(dirPath, "list: "+err.Error())
		return
	}
	dir := os.NewFile(uintptr(lfd), dirPath)
	defer dir.Close()
	for !w.stopped {
		batch, err := dir.Readdirnames(256)
		for _, name := range batch {
			if w.stopped {
				return
			}
			w.visit(dirfd, dirPath, name, depth)
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			w.fail(dirPath, "list: "+err.Error())
			return
		}
	}
}

func gone(err error) bool { return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) }

func (w *permWalker) visit(dirfd int, dirPath, name string, depth int) {
	p := filepath.Join(dirPath, name)
	w.seen++
	if w.seen > domain.FolderPermsLimit {
		w.stopped = true
		return
	}
	pfd, err := unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if !gone(err) {
			w.fail(p, "open: "+err.Error())
		}
		return
	}
	defer unix.Close(pfd)
	var st unix.Stat_t
	if err := unix.Fstat(pfd, &st); err != nil {
		w.fail(p, "stat: "+err.Error())
		return
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		w.skip(p, "symbolic link, not followed")
	case unix.S_IFDIR:
		if st.Dev != w.dev {
			w.skip(p, "another filesystem, not entered")
			return
		}
		if st.Uid == 0 && (name == ".zfs" || name == ".snapshots" || strings.HasPrefix(name, ".diskyard-restore-")) {
			w.skip(p, "snapshot folder, not entered")
			return
		}
		dfd, err := unix.Openat(pfd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			if !gone(err) {
				w.fail(p, "open: "+err.Error())
			}
			return
		}
		defer unix.Close(dfd)
		w.rep.Folders++
		if err := w.change(dfd, &st, p, true); err != nil {
			w.fail(p, err.Error())
		}
		w.walkDir(dfd, p, depth+1)
	case unix.S_IFREG:
		w.rep.Files++
		if st.Nlink > 1 && !w.hardLinks {
			w.rep.HardLinks++
			w.skip(p, "has another name (hard link); a change here would change every name")
			return
		}
		ffd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(pfd), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if err != nil {
			if !gone(err) {
				w.fail(p, "open: "+err.Error())
			}
			return
		}
		defer unix.Close(ffd)
		var now unix.Stat_t
		if err := unix.Fstat(ffd, &now); err != nil || now.Ino != st.Ino || now.Dev != st.Dev {
			w.fail(p, "changed while being looked at")
			return
		}
		if err := w.change(ffd, &now, p, false); err != nil {
			w.fail(p, err.Error())
		}
	default:
		w.skip(p, "device, pipe or socket")
	}
}

// hasACLXattr reports whether a folder has an access or default ACL.
func hasACLXattr(path string) bool {
	for _, attr := range []string{xattrACLAccess, xattrACLDefault} {
		if n, err := unix.Lgetxattr(path, attr, nil); err == nil && n > 0 {
			return true
		}
	}
	return false
}
