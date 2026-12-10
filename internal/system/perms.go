package system

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"diskyard/internal/model"
)

// Folder permissions (DESIGN.md, "Folder permissions"): read and change a
// folder's owner, group, mode and POSIX access lists, and apply the same
// change to everything inside it.
//
// Every folder is opened as the other folder operations open it: from / one
// component at a time with O_NOFOLLOW (openDir), inside a share root, and
// every change is made on the open descriptor. Inside, each entry is opened
// relative to its folder's descriptor with O_PATH|O_NOFOLLOW and looked at
// before anything else: a symbolic link is skipped and never changed, a
// device, pipe or socket is skipped, a folder on another filesystem is
// skipped and not entered. A folder or file is then opened again from that
// very descriptor (never by name), so swapping a name for a link after the
// look changes nothing.

// PermOps is the seam between the folder permission code and the host: the
// real host changes the inode behind the descriptor; the fake host (dev,
// demo) runs without root and records owners, modes and lists instead
// (FakeOwners).
type PermOps interface {
	// Stat reads the open entry's owner, group, mode, kind and device.
	Stat(fd int, path string) (PermStat, error)
	// GetACL reads an access-list attribute: nil when it has none,
	// errNoACLs when the filesystem keeps none.
	GetACL(fd int, path, name string) ([]byte, error)
	Chown(fd int, path string, uid, gid int) error
	Chmod(fd int, path string, mode uint32) error
	// SetACL writes an access-list attribute; nil removes it.
	SetACL(fd int, path, name string, data []byte) error
}

// PermStat is what PermOps.Stat reads.
type PermStat struct {
	UID, GID uint32
	// Mode is the permission bits with set-user-ID, set-group-ID and
	// sticky (07777).
	Mode uint32
	Dir  bool
	Dev  uint64
	Ino  uint64
}

// oPath is O_PATH (the same on amd64 and arm64), which package syscall
// does not name: a descriptor that only says where an entry is, opened
// without reading or following it.
const oPath = 0x200000

var errNoACLs = errors.New("this filesystem keeps no POSIX access lists")

type realPerms struct{}

func (realPerms) Stat(fd int, _ string) (PermStat, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return PermStat{}, err
	}
	return PermStat{UID: st.Uid, GID: st.Gid, Mode: st.Mode & 0o7777, Dir: st.Mode&syscall.S_IFMT == syscall.S_IFDIR,
		Dev: st.Dev, Ino: st.Ino}, nil
}

func xattrName(name string) (*byte, error) { return syscall.BytePtrFromString(name) }

func fgetxattr(fd int, name string, buf []byte) (int, error) {
	p, err := xattrName(name)
	if err != nil {
		return 0, err
	}
	var bp unsafe.Pointer
	if len(buf) > 0 {
		bp = unsafe.Pointer(&buf[0])
	}
	n, _, e := syscall.Syscall6(syscall.SYS_FGETXATTR, uintptr(fd), uintptr(unsafe.Pointer(p)), uintptr(bp), uintptr(len(buf)), 0, 0)
	if e != 0 {
		return 0, e
	}
	return int(n), nil
}

func (realPerms) GetACL(fd int, _ string, name string) ([]byte, error) {
	for range 3 {
		size, err := fgetxattr(fd, name, nil)
		if err == nil && size == 0 {
			return nil, nil
		}
		if err == nil {
			buf := make([]byte, size)
			n, err2 := fgetxattr(fd, name, buf)
			if errors.Is(err2, syscall.ERANGE) {
				continue // it grew in between
			}
			err, size = err2, n
			if err == nil {
				return buf[:size], nil
			}
		}
		switch {
		case errors.Is(err, syscall.ENODATA):
			return nil, nil
		case errors.Is(err, syscall.EOPNOTSUPP):
			return nil, errNoACLs
		}
		return nil, err
	}
	return nil, errors.New("the access list kept changing while it was read")
}

func (realPerms) Chown(fd int, _ string, uid, gid int) error { return syscall.Fchown(fd, uid, gid) }

func (realPerms) Chmod(fd int, _ string, mode uint32) error { return syscall.Fchmod(fd, mode) }

func (realPerms) SetACL(fd int, _ string, name string, data []byte) error {
	p, err := xattrName(name)
	if err != nil {
		return err
	}
	if data == nil {
		_, _, e := syscall.Syscall(syscall.SYS_FREMOVEXATTR, uintptr(fd), uintptr(unsafe.Pointer(p)), 0)
		if e != 0 && e != syscall.ENODATA {
			if e == syscall.EOPNOTSUPP {
				return errNoACLs
			}
			return e
		}
		return nil
	}
	_, _, e := syscall.Syscall6(syscall.SYS_FSETXATTR, uintptr(fd), uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), 0, 0)
	if e == syscall.EOPNOTSUPP {
		return errNoACLs
	}
	if e != 0 {
		return e
	}
	return nil
}

func (s *System) perms() PermOps {
	if s.Perms != nil {
		return s.Perms
	}
	// The fake host's folder groups and its permissions are one record.
	if p, ok := s.Owners.(PermOps); ok {
		return p
	}
	return realPerms{}
}

// permState is one entry's permissions as read.
type permState struct {
	st PermStat
	// access is the access list; the mode's when the entry has none.
	access ACL
	// def is the list new entries inherit, when hasDef (folders only).
	def    ACL
	hasDef bool
	// noACLs is set when the filesystem keeps no access lists.
	noACLs bool
	// raw are the attributes as read, for the version and a rollback.
	rawAccess, rawDef []byte
}

// readPerms reads the entry open as fd.
func (s *System) readPerms(fd int, path string) (permState, error) {
	ops := s.perms()
	var p permState
	var err error
	if p.st, err = ops.Stat(fd, path); err != nil {
		return p, fmt.Errorf("could not read the permissions of %s: %w", path, err)
	}
	p.access = aclFromMode(p.st.Mode)
	raw, err := ops.GetACL(fd, path, aclXattrAccess)
	switch {
	case errors.Is(err, errNoACLs):
		p.noACLs = true
		return p, nil
	case err != nil:
		return p, fmt.Errorf("could not read the access list of %s: %w", path, err)
	case raw != nil:
		a, err := DecodeACL(raw)
		if err != nil {
			return p, fmt.Errorf("the access list of %s cannot be read: %w", path, err)
		}
		p.access, p.rawAccess = a, raw
	}
	if !p.st.Dir {
		return p, nil
	}
	raw, err = ops.GetACL(fd, path, aclXattrDefault)
	switch {
	case errors.Is(err, errNoACLs):
		p.noACLs = true
	case err != nil:
		return p, fmt.Errorf("could not read the list new files in %s inherit: %w", path, err)
	case raw != nil:
		a, err := DecodeACL(raw)
		if err != nil {
			return p, fmt.Errorf("the list new files in %s inherit cannot be read: %w", path, err)
		}
		p.def, p.hasDef, p.rawDef = a, true, raw
	}
	return p, nil
}

// version is a short fingerprint of what was read, so a change can be
// refused when the folder changed after the page read it.
func (p permState) version() string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%d:%o:%x:%x", p.st.UID, p.st.GID, p.st.Mode, p.rawAccess, p.rawDef)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ResolvedChange is a model.PermChange with every name looked up.
type ResolvedChange struct {
	model.PermChange
	UID, GID        int // -1 to leave
	grant, dgrant   []resolvedEntry
	revoke, drevoke []resolvedEntry
}

type resolvedEntry struct {
	kind string
	id   uint32
	can  string
}

// lookupID finds a user's uid or a group's gid; a name that is not on the
// host, or that is root by number, is refused.
func (s *System) lookupID(ctx context.Context, kind, name string) (uint32, error) {
	var id int
	var found bool
	var err error
	if kind == model.PermUser {
		var e passwdEntry
		e, found, err = s.lookup(ctx, name)
		id = e.uid
	} else {
		id, found, err = s.groupID(ctx, name)
	}
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, &InputError{fmt.Sprintf("%s is not a %s on this host", name, kind)}
	}
	if id == 0 {
		return 0, &InputError{fmt.Sprintf("%s %s has id 0, like root; diskyard never gives root anything in a folder's permissions", kind, name)}
	}
	if id < 0 || id >= aclUndefinedID {
		return 0, &InputError{fmt.Sprintf("%s %s has an id diskyard cannot use", kind, name)}
	}
	return uint32(id), nil
}

// offeredOwner refuses an owner the page would not offer: a folder is given
// to a share user or an ordinary account (PermOwners), never root or a
// system account. The ordinary accounts are what a host that serves NFS
// only, with no share users, has to pick from.
func (s *System) offeredOwner(ctx context.Context, name string) error {
	// A share user may have a system id; when the share users cannot be
	// read (no Samba here), the account's own id decides.
	if users, err := s.ListUsers(ctx); err == nil {
		for _, u := range users {
			if u.Name == name && !u.Unsupported && u.UID != 0 {
				return nil
			}
		}
	}
	e, found, err := s.lookup(ctx, name)
	if err != nil {
		return fmt.Errorf("could not look up the new owner: %w", err)
	}
	if found && ordinaryUID(e.uid) {
		return nil
	}
	return &InputError{fmt.Sprintf("%s is not a share user or an ordinary account (ids %d to %d). A folder can be given to one of those only; pick one from the list.", name, minUserUID, maxUserUID)}
}

// offeredGroup refuses a group the page would not offer: users or an
// ordinary group (PermGroups).
func (s *System) offeredGroup(ctx context.Context, name string) error {
	groups, err := s.PermGroups(ctx)
	if err != nil {
		return fmt.Errorf("could not read the groups to check the new group: %w", err)
	}
	for _, g := range groups {
		if g == name {
			return nil
		}
	}
	return &InputError{fmt.Sprintf("group %s is not one a folder can be given: pick users or an ordinary group (ids %d to %d) from the list.", name, minUserUID, maxUserUID)}
}

// ResolveChange checks a change and looks up every name in it. Owner and
// group must be ones the page offers. Only names that exist on the host
// become ids, except that an entry shown by number may be taken out.
func (s *System) ResolveChange(ctx context.Context, c model.PermChange) (ResolvedChange, error) {
	rc := ResolvedChange{PermChange: c, UID: -1, GID: -1}
	if err := c.Validate(); err != nil {
		return rc, &InputError{err.Error()}
	}
	if c.Owner != "" {
		if err := s.offeredOwner(ctx, c.Owner); err != nil {
			return rc, err
		}
		id, err := s.lookupID(ctx, model.PermUser, c.Owner)
		if err != nil {
			return rc, err
		}
		rc.UID = int(id)
	}
	if c.Group != "" {
		if err := s.offeredGroup(ctx, c.Group); err != nil {
			return rc, err
		}
		id, err := s.lookupID(ctx, model.PermGroup, c.Group)
		if err != nil {
			return rc, err
		}
		rc.GID = int(id)
	}
	resolve := func(grant []model.PermEntry, revoke []model.PermRef) ([]resolvedEntry, []resolvedEntry, error) {
		var g, r []resolvedEntry
		for _, e := range grant {
			id, err := s.lookupID(ctx, e.Kind, e.Name)
			if err != nil {
				return nil, nil, err
			}
			g = append(g, resolvedEntry{e.Kind, id, e.Can})
		}
		for _, e := range revoke {
			if model.IsPermID(e.Name) {
				// An entry shown by number, its account or group gone: it may
				// be taken out, whatever the number (even 0, which diskyard
				// never gives but may find).
				id, _ := strconv.ParseUint(e.Name, 10, 32)
				r = append(r, resolvedEntry{e.Kind, uint32(id), ""})
				continue
			}
			id, err := s.lookupID(ctx, e.Kind, e.Name)
			if err != nil {
				return nil, nil, err
			}
			r = append(r, resolvedEntry{e.Kind, id, ""})
		}
		return g, r, nil
	}
	var err error
	if rc.grant, rc.revoke, err = resolve(c.Grant, c.Revoke); err != nil {
		return rc, err
	}
	if rc.dgrant, rc.drevoke, err = resolve(c.DefaultGrant, c.DefaultRevoke); err != nil {
		return rc, err
	}
	return rc, nil
}

// touchesLists reports whether the change edits an access list.
func (rc ResolvedChange) touchesLists() bool {
	return len(rc.grant)+len(rc.revoke)+len(rc.dgrant)+len(rc.drevoke) > 0
}

// canBits turns a level into bits: folders get enter with read; a file
// keeps execute where it had any (as chmod's X), and never gains it.
func canBits(can string, dir, exec bool) uint8 {
	var b uint8
	switch can {
	case model.CanReadWrite:
		b = permR | permW
	case model.CanRead:
		b = permR
	default:
		return 0
	}
	if dir || exec {
		b |= permX
	}
	return b
}

func setID(list []ACLID, id uint32, perm uint8) []ACLID {
	out := append([]ACLID(nil), list...)
	for i := range out {
		if out[i].ID == id {
			out[i].Perm = perm
			return out
		}
	}
	return append(out, ACLID{id, perm})
}

func dropID(list []ACLID, id uint32) []ACLID {
	var out []ACLID
	for _, e := range list {
		if e.ID != id {
			out = append(out, e)
		}
	}
	return out
}

func editList(a ACL, grant, revoke []resolvedEntry, dir, exec bool) ACL {
	for _, e := range revoke {
		if e.kind == model.PermUser {
			a.Users = dropID(a.Users, e.id)
		} else {
			a.Groups = dropID(a.Groups, e.id)
		}
	}
	for _, e := range grant {
		if e.kind == model.PermUser {
			a.Users = setID(a.Users, e.id, canBits(e.can, dir, exec))
		} else {
			a.Groups = setID(a.Groups, e.id, canBits(e.can, dir, exec))
		}
	}
	return a
}

// apply is the state the change leaves, from p: the same change gives each
// entry of a recursive run its own result.
func (rc ResolvedChange) apply(p permState) permState {
	n := p
	dir := p.st.Dir
	exec := p.st.Mode&0o111 != 0
	if rc.UID >= 0 {
		n.st.UID = uint32(rc.UID)
	}
	if rc.GID >= 0 {
		n.st.GID = uint32(rc.GID)
	}
	a := p.access
	if rc.OwnerCan != "" {
		a.Owner = canBits(rc.OwnerCan, dir, exec)
	}
	if rc.GroupCan != "" {
		a.Group = canBits(rc.GroupCan, dir, exec)
	}
	if rc.OthersCan != "" {
		a.Other = canBits(rc.OthersCan, dir, exec)
	}
	a = editList(a, rc.grant, rc.revoke, dir, exec)
	if rc.GroupCan != "" || len(rc.grant) > 0 || len(rc.revoke) > 0 {
		// The mask is worked out again only when what it limits changes,
		// as setfacl does: a change of owner alone leaves a mask someone
		// set on purpose as it is.
		a.CalcMask()
	}
	n.access = a
	special := p.st.Mode & 0o7000
	if dir && rc.NewFilesTakeGroup != nil {
		special &^= syscall.S_ISGID
		if *rc.NewFilesTakeGroup {
			special |= syscall.S_ISGID
		}
	}
	if !dir && (n.st.UID != p.st.UID || n.st.GID != p.st.GID) {
		// chown clears these on a file, and they are never put back.
		special &^= syscall.S_ISUID | syscall.S_ISGID
	}
	n.st.Mode = special | a.modeBits()
	if dir && (len(rc.dgrant) > 0 || len(rc.drevoke) > 0) {
		d := p.def
		if !p.hasDef {
			d = ACL{Owner: a.Owner, Group: a.Group, Other: a.Other}
		}
		named := len(d.Users)+len(d.Groups) > 0
		d = editList(d, rc.dgrant, rc.drevoke, true, true)
		d.CalcMask()
		switch {
		case len(d.Users)+len(d.Groups) == 0 && !p.hasDef:
			// Nothing named and no list before (taking out an entry that
			// was not there): writing one would make new entries ignore the
			// creator's umask from now on.
		case named && len(d.Users)+len(d.Groups) == 0:
			// The last named entry went: new entries follow the creator's
			// umask again.
			n.hasDef, n.def = false, ACL{}
		default:
			n.def, n.hasDef = d, true
		}
	}
	return n
}

// same reports whether two states are the same on disk.
func same(a, b permState) bool {
	ea, _ := encodeOrNil(a.access)
	eb, _ := encodeOrNil(b.access)
	da, db := []byte(nil), []byte(nil)
	if a.hasDef {
		da, _ = a.def.Encode()
	}
	if b.hasDef {
		db, _ = b.def.Encode()
	}
	return a.st.UID == b.st.UID && a.st.GID == b.st.GID && a.st.Mode == b.st.Mode &&
		string(ea) == string(eb) && string(da) == string(db)
}

// encodeOrNil is the access attribute to write: nil (none) for a minimal
// list, which the mode says in full.
func encodeOrNil(a ACL) ([]byte, error) {
	if !a.Extended() {
		return nil, nil
	}
	return a.Encode()
}

// writePerms makes the entry open as fd what want says, from have: owner
// and group, the access list, the inherited list, then the mode (which also
// sets the list's mask, consistently). Lists are encoded, and so refused
// when invalid, before anything is written.
func (s *System) writePerms(fd int, path string, have, want permState) error {
	acc, err := encodeOrNil(want.access)
	if err != nil {
		return &InputError{fmt.Sprintf("the access list for %s is not valid: %s", path, err)}
	}
	var def []byte
	if want.hasDef {
		if def, err = want.def.Encode(); err != nil {
			return &InputError{fmt.Sprintf("the list new files in %s would inherit is not valid: %s", path, err)}
		}
	}
	ops := s.perms()
	if want.st.UID != have.st.UID || want.st.GID != have.st.GID {
		uid, gid := -1, -1
		if want.st.UID != have.st.UID {
			uid = int(want.st.UID)
		}
		if want.st.GID != have.st.GID {
			gid = int(want.st.GID)
		}
		if err := ops.Chown(fd, path, uid, gid); err != nil {
			return fmt.Errorf("could not change the owner or group: %w", err)
		}
	}
	if acc != nil || have.access.Extended() {
		if err := ops.SetACL(fd, path, aclXattrAccess, acc); err != nil {
			return fmt.Errorf("could not write the access list: %w", err)
		}
	}
	if want.st.Dir && (want.hasDef || have.hasDef) {
		if err := ops.SetACL(fd, path, aclXattrDefault, def); err != nil {
			return fmt.Errorf("could not write the list new files inherit: %w", err)
		}
	}
	if err := ops.Chmod(fd, path, want.st.Mode); err != nil {
		return fmt.Errorf("could not set the mode: %w", err)
	}
	return nil
}

// Filesystem magic numbers for statfs f_type, besides ZFS and Btrfs.
const (
	nfsMagic  = 0x6969
	smbMagic  = 0x517b
	cifsMagic = 0xff534d42
	smb2Magic = 0xfe534d42
	stRdonly  = 0x1
)

// snapshotNames are folders that hold snapshots, which are read-only.
var snapshotNames = map[string]bool{".zfs": true, ".snapshots": true}

// isSnapshotPath reports whether a path goes through a snapshot folder.
func isSnapshotPath(path string) bool {
	for _, c := range strings.Split(path, "/") {
		if snapshotNames[c] {
			return true
		}
	}
	return false
}

// fsCheck says why the folder open as fd cannot be changed ("" when it
// can) and what filesystem it is on.
func (s *System) fsCheck(fd int, path string) (why, fstype string) {
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(fd, &fs); err != nil {
		return fmt.Sprintf("diskyard could not tell what filesystem %s is on (%v), so it changes nothing there.", path, err), ""
	}
	switch uint32(fs.Type) {
	case nfsMagic:
		return fmt.Sprintf("%s is on an NFS mount: its permissions belong to the server that exports it. Change them there.", path), "nfs"
	case smbMagic, cifsMagic, smb2Magic:
		return fmt.Sprintf("%s is on a mounted SMB share: its permissions belong to the server that shares it. Change them there.", path), "cifs"
	case zfsMagic:
		fstype = "zfs"
	case btrfsMagic:
		fstype = "btrfs"
	}
	if fs.Flags&stRdonly != 0 {
		return fmt.Sprintf("%s is on a filesystem that is read-only to diskyard. If the folder is under a share root you added yourself, list that root in ReadWritePaths in a drop-in for diskyard.service (see the install guide).", path), fstype
	}
	return "", fstype
}

// noACLsNote says why a folder keeps no access lists and what to do.
func (s *System) noACLsNote(st PermStat, path, fstype string) string {
	if fstype == "zfs" && s.Root == "" {
		if mounts, err := readMounts(); err == nil {
			if m, ok := mountOf(mounts, st.Dev, path); ok && m.fstype == "zfs" {
				return fmt.Sprintf("ZFS dataset %s keeps no POSIX access lists: its acltype is not posixacl. To use them, run zfs set acltype=posixacl %s (with xattr=sa). The owner, the group and what everyone may do can be changed without them.", m.source, m.source)
			}
		}
		return "This ZFS dataset keeps no POSIX access lists: its acltype is not posixacl. To use them, set acltype=posixacl on it (with xattr=sa). The owner, the group and what everyone may do can be changed without them."
	}
	return "This filesystem keeps no POSIX access lists here (on ext4 and XFS they are on unless turned off with the noacl mount option). The owner, the group and what everyone may do can still be changed."
}

// openFolder opens a folder for its permissions: path must be a share root
// or inside one, reached without a link.
func (s *System) openFolder(path string) (fd int, root string, err error) {
	if err := model.ValidatePath(path); err != nil {
		return -1, "", &InputError{err.Error()}
	}
	root, ok := s.folderRoot(path)
	if !ok {
		return -1, "", s.outsideRoots(path)
	}
	fd, err = s.openDir(path)
	if err != nil {
		return -1, "", err
	}
	return fd, root, nil
}

// FolderPermsRead is one folder's permissions as read, with what the page
// needs to say about them.
type FolderPermsRead struct {
	Perms FolderPerms
	state permState
}

// ReadFolderPerms reads the permissions of one folder.
func (s *System) ReadFolderPerms(ctx context.Context, path string) (FolderPermsRead, error) {
	fd, root, err := s.openFolder(path)
	if err != nil {
		return FolderPermsRead{}, err
	}
	defer func() { _ = syscall.Close(fd) }() // read-only
	p, err := s.readPerms(fd, path)
	if err != nil {
		return FolderPermsRead{}, s.scrub(err)
	}
	why, fstype := s.fsCheck(fd, path)
	switch {
	case root == path:
		why = fmt.Sprintf("%s is a share root; diskyard changes only the folders inside it.", path)
	case isSnapshotPath(strings.TrimPrefix(path, root)):
		why = fmt.Sprintf("%s is inside a snapshot, and snapshots are read-only.", path)
	}
	fp := s.describe(ctx, path, p)
	fp.IsRoot = root == path
	fp.Filesystem = fstype
	fp.CanChange, fp.WhyNot = why == "", why
	if p.noACLs {
		fp.ACLNote = s.noACLsNote(p.st, s.HostPath(path), fstype)
	}
	return FolderPermsRead{Perms: fp, state: p}, nil
}

// PermLimit is the most entries a change to everything inside looks at:
// folders and files, and also the links, special files, hard-linked files
// and folders it leaves as they are, so that a tree of millions of links
// costs no more than one of 20 000 files. Each entry costs about ten system
// calls (open, look, open again, up to two list reads, owner, mode, up to
// two list writes); on a disk whose metadata is not cached that is about a
// minute for 20 000, which the web service can run and a person can wait
// for. A larger tree is a job for the terminal (chown -R, chmod -R,
// setfacl -R), where it can be watched.
const PermLimit = 20000

// permLimit is PermLimit, lowered by tests.
var permLimit = PermLimit

// maxPermDepth is how deep a change to everything inside goes; two
// descriptors stay open per level.
const maxPermDepth = 128

// maxPermNames is how many paths of each kind (left as they are, hard
// links, failures) are kept to show an admin.
const maxPermNames = 20

// permReadBatch is how many names of one folder are read at a time, so a
// folder with a million names is never held in memory at once.
const permReadBatch = 256

// InsideCount is what is inside a folder: counted before a change to
// everything inside, and kept as the change goes.
type InsideCount struct {
	Folders int `json:"folders"`
	Files   int `json:"files"`
	// Skipped are symbolic links, devices, pipes and sockets, folders on
	// another filesystem, and snapshot and restore folders that root owns:
	// never changed, never entered.
	Skipped int `json:"skipped"`
	// HardLinks are files with another name somewhere else on the disk.
	// They are left as they are unless the change asks for them
	// (HardLinksIncluded), and then also counted in Files.
	HardLinks         int  `json:"hardLinks"`
	HardLinksIncluded bool `json:"hardLinksIncluded"`
	// Failed are entries that could not be listed, opened or changed, and
	// folders too deep to enter.
	Failed int `json:"failed"`
	// More is set when there were more than PermLimit, and counting stopped.
	More bool `json:"more"`
	// The first few paths of each kind, with why. File names: for admins
	// only (HideNames).
	SkippedNames  []string `json:"skippedNames"`
	HardLinkNames []string `json:"hardLinkNames"`
	Failures      []string `json:"failures"`
}

// Seen is how many entries were looked at, which PermLimit bounds.
func (n InsideCount) Seen() int {
	s := n.Folders + n.Files + n.Skipped + n.Failed
	if !n.HardLinksIncluded {
		s += n.HardLinks
	}
	return s
}

// HideNames leaves the counts and drops every path inside the folder: a
// viewer sees folder names only.
func (n *InsideCount) HideNames() {
	n.SkippedNames, n.HardLinkNames, n.Failures = []string{}, []string{}, []string{}
}

func addName(list []string, s string) []string {
	if len(list) < maxPermNames {
		list = append(list, s)
	}
	return list
}

func (n *InsideCount) fail(s string) { n.Failed++; n.Failures = addName(n.Failures, s) }
func (n *InsideCount) skip(s string) { n.Skipped++; n.SkippedNames = addName(n.SkippedNames, s) }
func (n *InsideCount) hardLink(s string) {
	n.HardLinks++
	n.HardLinkNames = addName(n.HardLinkNames, s)
}

// FolderIdent is which folder a path led to: its filesystem and inode.
type FolderIdent struct {
	Dev, Ino uint64
}

// PermPlan is what a change will do, before it does it.
type PermPlan struct {
	Before FolderPerms `json:"before"`
	After  FolderPerms `json:"after"`
	// Inside is set for a change to everything inside.
	Inside *InsideCount `json:"inside"`
	before permState
	after  permState
	change ResolvedChange
}

func (p PermPlan) target() permState        { return p.after }
func (r FolderPermsRead) target() permState { return r.state }

// Ident is the folder the plan was made for, so that a change to
// everything inside can make sure it goes into that very folder.
func (p PermPlan) Ident() FolderIdent { return FolderIdent{p.before.st.Dev, p.before.st.Ino} }

// PlanFolderPerms checks a change to one folder, and with recursive counts
// what is inside, without changing anything. hardLinks says whether files
// with another name elsewhere would be changed too.
func (s *System) PlanFolderPerms(ctx context.Context, path string, c model.PermChange, recursive, hardLinks bool) (PermPlan, error) {
	rc, err := s.ResolveChange(ctx, c)
	if err != nil {
		return PermPlan{}, err
	}
	fd, root, err := s.openFolder(path)
	if err != nil {
		return PermPlan{}, err
	}
	defer func() { _ = syscall.Close(fd) }() // read-only
	return s.planOpen(ctx, fd, root, path, rc, recursive, hardLinks)
}

// changeable refuses a folder diskyard does not change: a share root, a
// folder inside a snapshot, one on a network or read-only filesystem.
func (s *System) changeable(fd int, root, path string) error {
	if root == path {
		return &InputError{fmt.Sprintf("%s is a share root; diskyard changes only the folders inside it.", path)}
	}
	if isSnapshotPath(strings.TrimPrefix(path, root)) {
		return &InputError{fmt.Sprintf("%s is inside a snapshot, and snapshots are read-only.", path)}
	}
	if why, _ := s.fsCheck(fd, path); why != "" {
		return &InputError{why}
	}
	return nil
}

func (s *System) planOpen(ctx context.Context, fd int, root, path string, rc ResolvedChange, recursive, hardLinks bool) (PermPlan, error) {
	if err := s.changeable(fd, root, path); err != nil {
		return PermPlan{}, err
	}
	have, err := s.readPerms(fd, path)
	if err != nil {
		return PermPlan{}, s.scrub(err)
	}
	if have.noACLs && rc.touchesLists() {
		_, fstype := s.fsCheck(fd, path)
		return PermPlan{}, &InputError{s.noACLsNote(have.st, s.HostPath(path), fstype)}
	}
	want := rc.apply(have)
	plan := PermPlan{before: have, after: want, change: rc,
		Before: s.describe(ctx, path, have), After: s.describe(ctx, path, want)}
	if recursive {
		n := InsideCount{HardLinksIncluded: hardLinks}
		if err := s.walkInside(ctx, fd, path, have.st.Dev, walkOpts{limit: permLimit, hardLinks: hardLinks}, &n); err != nil {
			return PermPlan{}, s.scrub(err)
		}
		plan.Inside = &n
		if n.More {
			return plan, &InputError{fmt.Sprintf("%s holds more than %d files, folders and other entries, more than diskyard changes from the page. Make this change in a terminal (chown -R, chmod -R, setfacl -R), where it can be watched.", path, permLimit)}
		}
	}
	return plan, nil
}

// ErrPermsChanged is a folder whose permissions changed after the caller
// read them.
var ErrPermsChanged = errors.New("the folder's permissions changed since they were read")

// putBack gives the entry open as fd the permissions it had.
func (s *System) putBack(fd int, path string, had permState) error {
	cur, err := s.readPerms(fd, path)
	if err != nil {
		return err
	}
	return s.writePerms(fd, path, cur, had)
}

// SetFolderPerms changes one folder, never what is inside it, and only when
// its permissions are still those of version (when version is not empty).
// It fully applies or is put back: on a failure the folder is given back
// what it had, and the error says if even that failed. The plan comes back
// with the error too, so the caller can record what the folder had.
func (s *System) SetFolderPerms(ctx context.Context, path, version string, c model.PermChange) (PermPlan, error) {
	rc, err := s.ResolveChange(ctx, c)
	if err != nil {
		return PermPlan{}, err
	}
	fd, root, err := s.openFolder(path)
	if err != nil {
		return PermPlan{}, err
	}
	defer func() { _ = syscall.Close(fd) }() // read-only
	plan, err := s.planOpen(ctx, fd, root, path, rc, false, false)
	if err != nil {
		return plan, err
	}
	if version != "" && plan.before.version() != version {
		return plan, ErrPermsChanged
	}
	if same(plan.before, plan.after) {
		return plan, nil
	}
	if err := s.writePerms(fd, path, plan.before, plan.after); err != nil {
		var in *InputError
		if errors.As(err, &in) {
			return plan, err
		}
		if rerr := s.putBack(fd, path, plan.before); rerr != nil {
			return plan, s.scrub(fmt.Errorf("%s: %w; putting the folder back also failed (%v), so it may be left part way: it had %s", path, err, rerr, plan.Before.Summary()))
		}
		return plan, s.scrub(fmt.Errorf("%s: %w; the folder was put back as it was", path, err))
	}
	return plan, nil
}

// InsideProgress is how far a change to everything inside has got.
type InsideProgress struct {
	InsideCount
	// Done are the folders and files looked at and, where needed, changed.
	Done    int `json:"done"`
	Changed int `json:"changed"`
	// Partly are entries whose change failed half way and could not be put
	// back; they are counted in Failed too.
	Partly int `json:"partly"`
}

// ApplyInside makes the same change to everything inside the folder at
// path (not the folder itself), one entry at a time, up to PermLimit
// entries looked at. ident is the folder that was just changed: if the
// path now leads elsewhere, nothing is changed. It stops when ctx is done.
// An entry that cannot be listed, opened or changed is counted and named,
// and the run goes on; only a failure on the folder itself ends it.
// progress is told after each folder and file.
func (s *System) ApplyInside(ctx context.Context, path string, ident FolderIdent, c model.PermChange, hardLinks bool, progress func(InsideProgress)) (InsideProgress, error) {
	out := InsideProgress{InsideCount: InsideCount{HardLinksIncluded: hardLinks}}
	rc, err := s.ResolveChange(ctx, c)
	if err != nil {
		return out, err
	}
	fd, root, err := s.openFolder(path)
	if err != nil {
		return out, err
	}
	defer func() { _ = syscall.Close(fd) }() // read-only
	if err := s.changeable(fd, root, path); err != nil {
		return out, err
	}
	top, err := s.perms().Stat(fd, path)
	if err != nil {
		return out, s.scrub(err)
	}
	if top.Dev != ident.Dev || top.Ino != ident.Ino {
		return out, &InputError{fmt.Sprintf("%s is no longer the folder that was just changed: another folder was moved into its place. Nothing inside it was changed; look at it again.", path)}
	}
	visit := func(efd int, epath string) {
		out.Done++
		have, err := s.readPerms(efd, epath)
		if err == nil && have.noACLs && rc.touchesLists() {
			err = errNoACLs
		}
		if err == nil {
			want := rc.apply(have)
			if !same(have, want) {
				if err = s.writePerms(efd, epath, have, want); err == nil {
					out.Changed++
				} else if rerr := s.putBack(efd, epath, have); rerr != nil {
					out.Partly++
					err = fmt.Errorf("%w; it is partly changed, and putting it back failed too (%v)", err, rerr)
				}
			}
		}
		if err != nil {
			out.fail(s.Scrub(fmt.Sprintf("%s: %v", epath, err)))
		}
		if progress != nil {
			progress(out)
		}
	}
	err = s.walkInside(ctx, fd, path, top.Dev, walkOpts{limit: permLimit, hardLinks: hardLinks, visit: visit}, &out.InsideCount)
	if err == nil && out.More {
		err = &InputError{fmt.Sprintf("%s now holds more than %d files, folders and other entries. diskyard stopped after looking at %d of them, of which %d were changed; the rest were left as they are. Change the rest in a terminal (chown -R, chmod -R, setfacl -R).", path, permLimit, out.Seen(), out.Changed)}
	}
	return out, s.scrub(err)
}

// walkOpts says how walkInside goes.
type walkOpts struct {
	// limit bounds the entries looked at (InsideCount.Seen).
	limit int
	// hardLinks opens files with another name elsewhere too.
	hardLinks bool
	// visit, when not nil, is called with each folder and file, open.
	visit func(fd int, path string)
}

// gone is an entry removed or replaced while the walk was looking at it.
func gone(err error) bool { return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) }

// walkInside goes through everything inside the folder open as dir (path),
// depth first, counting into n, and calls o.visit with each folder and
// file, opened from its own descriptor. It never follows or changes a
// symbolic link, never opens a device, pipe or socket, and does not enter a
// folder on another filesystem than dev, or a snapshot or restore folder
// that root owns (one a share user made with such a name is an ordinary
// folder). A file with another name elsewhere is left alone unless
// o.hardLinks. An entry that cannot be listed or opened is counted as a
// failure and the walk goes on; one removed meanwhile is passed over. Only
// a failure to list dir itself, or ctx ending, is an error. It stops after
// o.limit entries, with n.More set.
func (s *System) walkInside(ctx context.Context, dir int, path string, dev uint64, o walkOpts, n *InsideCount) error {
	var walk func(fd int, path string, depth int) error
	walk = func(fd int, path string, depth int) error {
		listFailed := func(err error) error {
			if depth == 1 {
				return fmt.Errorf("could not list %s: %w", path, err)
			}
			if !gone(err) {
				n.fail(s.Scrub(fmt.Sprintf("%s: could not be listed: %v", path, err)))
			}
			return nil
		}
		d, err := reopen(fd)
		if err != nil {
			return listFailed(err)
		}
		f := os.NewFile(uintptr(d), fdPath(d))
		defer func() { _ = f.Close() }() // read-only
		for {
			names, rerr := f.Readdirnames(permReadBatch)
			for _, name := range names {
				if err := ctx.Err(); err != nil {
					return err
				}
				if n.Seen() >= o.limit {
					n.More = true
					return nil
				}
				if err := s.walkEntry(fd, path, name, depth, dev, o, n, walk); err != nil || n.More {
					return err
				}
			}
			if errors.Is(rerr, io.EOF) || (rerr == nil && len(names) == 0) {
				return nil
			}
			if rerr != nil {
				return listFailed(rerr)
			}
		}
	}
	return walk(dir, path, 1)
}

// walkEntry looks at one name in the folder open as fd, and changes and
// enters it as walkInside says.
func (s *System) walkEntry(fd int, path, name string, depth int, dev uint64, o walkOpts, n *InsideCount, walk func(int, string, int) error) error {
	epath := path + "/" + name
	failed := func(what string, err error) {
		if !gone(err) {
			n.fail(s.Scrub(fmt.Sprintf("%s: %s: %v", epath, what, err)))
		}
	}
	p, err := syscall.Openat(fd, name, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		failed("could not be opened", err)
		return nil
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(p, &st); err != nil {
		_ = syscall.Close(p)
		failed("could not be looked at", err)
		return nil
	}
	kind := st.Mode & syscall.S_IFMT
	why := ""
	switch {
	case kind == syscall.S_IFLNK:
		why = "a symbolic link, never followed"
	case kind != syscall.S_IFDIR && kind != syscall.S_IFREG:
		why = "a device, pipe or socket"
	case kind == syscall.S_IFDIR && st.Dev != dev:
		why = "a folder on another filesystem, not entered"
	case kind == syscall.S_IFDIR && (snapshotNames[name] || strings.HasPrefix(name, RestoreStagingPrefix)):
		// Only root makes these (diskyard, the snapshot tools); a share
		// user's folder of the same name is changed like any other.
		if pst, err := s.perms().Stat(p, epath); err != nil {
			_ = syscall.Close(p)
			failed("could not be looked at", err)
			return nil
		} else if pst.UID == 0 {
			why = "a snapshot folder"
			if !snapshotNames[name] {
				why = "diskyard's own folder for a restore"
			}
		}
	}
	if why != "" {
		_ = syscall.Close(p)
		n.skip(s.Scrub(epath + " (" + why + ")"))
		return nil
	}
	if kind == syscall.S_IFDIR && depth >= maxPermDepth {
		_ = syscall.Close(p)
		n.fail(s.Scrub(fmt.Sprintf("%s: more than %d folders deep, so not entered", epath, maxPermDepth)))
		return nil
	}
	if kind == syscall.S_IFREG && st.Nlink > 1 {
		n.hardLink(s.Scrub(epath))
		if !o.hardLinks {
			_ = syscall.Close(p)
			return nil
		}
	}
	var efd int
	if kind == syscall.S_IFDIR {
		efd, err = reopen(p)
	} else {
		efd, err = syscall.Open(fdPath(p), syscall.O_RDONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	}
	_ = syscall.Close(p)
	if err != nil {
		failed("could not be opened", err)
		return nil
	}
	defer func() { _ = syscall.Close(efd) }() // changed through, never written to
	if kind == syscall.S_IFDIR {
		n.Folders++
	} else {
		n.Files++
	}
	if o.visit != nil {
		o.visit(efd, epath)
	}
	if kind == syscall.S_IFDIR {
		return walk(efd, epath, depth+1)
	}
	return nil
}

// --- words ---

// Level is what someone may do, in bits and in words.
type Level struct {
	Bits int `json:"bits"`
	// Can is rw, r or none when the bits are one of the three the page
	// offers, and "" otherwise.
	Can   string `json:"can"`
	Words string `json:"words"`
}

var dirWords = [8]string{"nothing", "enter only", "nothing (write without enter does nothing)", "enter and write, not list", "list names only", "read only", "list names only", "read and write"}

func level(bits uint8) Level {
	l := Level{Bits: int(bits), Words: dirWords[bits&7]}
	switch bits {
	case 7:
		l.Can = model.CanReadWrite
	case 5:
		l.Can = model.CanRead
	case 0:
		l.Can = model.CanNothing
	}
	return l
}

// Who is a user or group, by name where the host has one.
type Who struct {
	Name string `json:"name"`
	ID   uint32 `json:"id"`
	// Known is false when the id has no name on the host; Name is then the
	// number.
	Known bool `json:"known"`
}

// NamedPerm is one named entry of an access list.
type NamedPerm struct {
	Kind string `json:"kind"`
	Who
	Level
	// Effective is what the entry gives once the mask has limited it.
	Effective Level `json:"effective"`
	// CutByMask is set when the mask takes something away.
	CutByMask bool `json:"cutByMask"`
}

// ListPerms is an access list's owner, group, other and named entries.
type ListPerms struct {
	OwnerCan  Level       `json:"ownerCan"`
	GroupCan  Level       `json:"groupCan"`
	OthersCan Level       `json:"othersCan"`
	Entries   []NamedPerm `json:"entries"`
	// Mask is set when the list has one.
	Mask *Level `json:"mask"`
}

// FolderPerms is one folder's permissions, for the page, the command line
// and MCP.
type FolderPerms struct {
	Path   string `json:"path"`
	IsRoot bool   `json:"isRoot"`
	Owner  Who    `json:"owner"`
	Group  Who    `json:"group"`
	// Mode is four octal digits.
	Mode string `json:"mode"`
	ListPerms
	// NewFilesTakeGroup is the set-group-ID bit.
	NewFilesTakeGroup bool `json:"newFilesTakeGroup"`
	// Setuid and Sticky are shown when set; diskyard never adds them.
	Setuid bool `json:"setuid"`
	Sticky bool `json:"sticky"`
	// Defaults is what new files and folders inside inherit; null when
	// they inherit no list.
	Defaults *ListPerms `json:"defaults"`
	// ACLs is false when the filesystem keeps no access lists; ACLNote
	// then says why and what to do.
	ACLs       bool   `json:"acls"`
	ACLNote    string `json:"aclNote"`
	Filesystem string `json:"filesystem"`
	CanChange  bool   `json:"canChange"`
	WhyNot     string `json:"whyNot"`
	// Version changes whenever the permissions do; a change can name it to
	// be refused when the folder changed after it was read.
	Version string `json:"version"`
}

func (s *System) who(ctx context.Context, db string, id uint32) Who {
	name := s.idName(ctx, db, int(id))
	return Who{Name: name, ID: id, Known: name != strconv.FormatUint(uint64(id), 10)}
}

func (s *System) listPerms(ctx context.Context, a ACL) ListPerms {
	l := ListPerms{OwnerCan: level(a.Owner), GroupCan: level(a.Group), OthersCan: level(a.Other), Entries: []NamedPerm{}}
	if a.HasMask {
		m := level(a.Mask)
		l.Mask = &m
	}
	add := func(kind, db string, list []ACLID) {
		for _, e := range sortedIDs(list) {
			eff := a.effective(e.Perm)
			l.Entries = append(l.Entries, NamedPerm{Kind: kind, Who: s.who(ctx, db, e.ID), Level: level(e.Perm),
				Effective: level(eff), CutByMask: eff != e.Perm})
		}
	}
	add(model.PermUser, "passwd", a.Users)
	add(model.PermGroup, "group", a.Groups)
	return l
}

func (s *System) describe(ctx context.Context, path string, p permState) FolderPerms {
	fp := FolderPerms{Path: path, Owner: s.who(ctx, "passwd", p.st.UID), Group: s.who(ctx, "group", p.st.GID),
		Mode: fmt.Sprintf("%04o", p.st.Mode&0o7777), ListPerms: s.listPerms(ctx, p.access),
		NewFilesTakeGroup: p.st.Mode&syscall.S_ISGID != 0, Setuid: p.st.Mode&syscall.S_ISUID != 0,
		Sticky: p.st.Mode&syscall.S_ISVTX != 0, ACLs: !p.noACLs, Version: p.version()}
	if p.hasDef {
		d := s.listPerms(ctx, p.def)
		fp.Defaults = &d
	}
	return fp
}

// GroupCanEffective is what members of the owning group get once the mask
// has limited them.
func (fp FolderPerms) groupEffective() Level {
	if fp.Mask == nil {
		return fp.GroupCan
	}
	return level(uint8(fp.GroupCan.Bits & fp.Mask.Bits))
}

// Summary is the permissions in one line of words, for the audit log and a
// message: "owner root (read and write), group users (read only), everyone
// else nothing; alice read and write; new files take the group; new files
// inherit: alice read and write; mode 2750".
func (fp FolderPerms) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "owner %s (%s), group %s (%s), everyone else %s", fp.Owner.Name, fp.OwnerCan.Words, fp.Group.Name, fp.groupEffective().Words, fp.OthersCan.Words)
	for _, e := range fp.Entries {
		fmt.Fprintf(&b, "; %s %s", entryName(e), e.Effective.Words)
	}
	if fp.NewFilesTakeGroup {
		b.WriteString("; new files take the group")
	}
	if fp.Defaults != nil {
		var parts []string
		for _, e := range fp.Defaults.Entries {
			parts = append(parts, entryName(e)+" "+e.Effective.Words)
		}
		if len(parts) == 0 {
			parts = append(parts, fmt.Sprintf("owner %s, group %s, everyone else %s", fp.Defaults.OwnerCan.Words, fp.Defaults.GroupCan.Words, fp.Defaults.OthersCan.Words))
		}
		b.WriteString("; new files inherit: " + strings.Join(parts, ", "))
	}
	fmt.Fprintf(&b, "; mode %s", fp.Mode)
	return b.String()
}

// entryName is a named entry as written in words: a group says so.
func entryName(e NamedPerm) string {
	if e.Kind == model.PermGroup {
		return "group " + e.Name
	}
	return e.Name
}
