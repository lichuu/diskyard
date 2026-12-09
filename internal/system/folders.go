package system

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"diskyard/internal/model"
)

// Folders: list the directories a share may use, create one, and set the
// group and mode of one. Every path is walked one component at a time with
// O_NOFOLLOW, so a symbolic link anywhere in it is refused at the moment it
// is opened, and the change is made on the open descriptor: the check and the
// change cannot be raced apart by swapping a component for a link.

// FolderModes are the only modes a folder may be given: owner root, the
// group may or may not write, others may read or not, with setgid (2xxx) so
// new files keep the folder's group, and 1777 for a shared drop folder.
var FolderModes = []string{"0755", "0775", "2775", "0750", "0770", "2770", "1777"}

const (
	DefaultFolderGroup = "users"
	DefaultFolderMode  = "2775"
	// MaxFolderEntries caps one listing; maxFolderScan caps how many
	// directory entries are read to find them.
	MaxFolderEntries = 500
	maxFolderScan    = 100000
)

// FolderEntry is one sub-directory, or a symbolic link, which is listed but
// never followed.
type FolderEntry struct {
	Name string `json:"name"`
	Link bool   `json:"link"`
}

// FolderOwner is who owns a folder: names where they resolve, numbers
// otherwise, and the mode as four octal digits.
type FolderOwner struct {
	Owner string `json:"owner"`
	Group string `json:"group"`
	Mode  string `json:"mode"`
}

// FolderList is what GET /api/folders returns.
type FolderList struct {
	// Path is the folder listed; "" when the share roots were asked for.
	Path string `json:"path"`
	// Roots are the share roots, always.
	Roots []string `json:"roots"`
	// IsRoot is true when Path is a share root.
	IsRoot  bool          `json:"isRoot"`
	Entries []FolderEntry `json:"entries"`
	// Truncated is true when there were more than MaxFolderEntries.
	Truncated bool `json:"truncated"`
	// Owner is Path's owner, group and mode; null for a share root or no
	// path.
	Owner *FolderOwner `json:"owner"`
}

// Owners is the seam for setting a folder's group. The real host changes it
// with fchown on the open descriptor. The fake host (dev, demo) runs without
// root and cannot, so it records the group in owners.json instead and
// reports it back; the mode is always applied for real.
type Owners interface {
	// SetGroup gives the folder open as fd the group gid (named group) and,
	// when uid is not -1, the owner uid. created marks a folder diskyard
	// has just made.
	SetGroup(fd int, path string, uid, gid int, group string, created bool) error
	// Forget undoes SetGroup for a folder that was removed again.
	Forget(path string) error
	// Lookup returns the recorded owner ("" when not recorded) and group.
	Lookup(path string) (owner, group string, ok bool)
}

type realOwners struct{}

func (realOwners) SetGroup(fd int, _ string, uid, gid int, _ string, _ bool) error {
	return syscall.Fchown(fd, uid, gid)
}
func (realOwners) Forget(string) error                  { return nil }
func (realOwners) Lookup(string) (string, string, bool) { return "", "", false }
func (s *System) owners() Owners {
	if s.Owners != nil {
		return s.Owners
	}
	return realOwners{}
}

// FakeOwners keeps the fake host's folder groups in a JSON file.
type FakeOwners struct {
	File string
	mu   sync.Mutex
}

type fakeOwner struct {
	Owner   string `json:"owner,omitempty"`
	Group   string `json:"group"`
	Created bool   `json:"created,omitempty"`
	// What the folder permission operations recorded (PermOps): ids, the
	// mode and the two access lists as the kernel would keep them.
	UID     *uint32 `json:"uid,omitempty"`
	GID     *uint32 `json:"gid,omitempty"`
	Mode    *uint32 `json:"mode,omitempty"`
	Access  []byte  `json:"access,omitempty"`
	Default []byte  `json:"default,omitempty"`
}

func (o *FakeOwners) load() (map[string]fakeOwner, error) {
	m := map[string]fakeOwner{}
	data, err := os.ReadFile(o.File)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("the fake host's owners.json is damaged: %w", err)
	}
	return m, nil
}

func (o *FakeOwners) save(m map[string]fakeOwner) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(o.File, append(data, '\n'), 0o644)
}

func (o *FakeOwners) SetGroup(_ int, path string, uid, gid int, group string, created bool) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, err := o.load()
	if err != nil {
		return err
	}
	e := m[path]
	e.Group = group
	g := uint32(gid)
	e.GID = &g
	if uid == 0 {
		e.Owner = "root"
		u := uint32(0)
		e.UID = &u
	}
	e.Created = e.Created || created
	m[path] = e
	return o.save(m)
}

func (o *FakeOwners) Forget(path string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, err := o.load()
	if err != nil {
		return err
	}
	if _, ok := m[path]; !ok {
		return nil
	}
	delete(m, path)
	return o.save(m)
}

func (o *FakeOwners) Lookup(path string) (string, string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, err := o.load()
	if err != nil {
		return "", "", false
	}
	e, ok := m[path]
	return e.Owner, e.Group, ok
}

// The fake host's PermOps: owners, groups, modes and lists are recorded in
// owners.json, keyed by the path as seen on the host, and read back over
// what the directory really has. Nothing is recorded is root:root with the
// real mode. A mode is also applied for real with the owner's bits kept
// open, so the developer's own process can always get back in.

func (o *FakeOwners) edit(path string, f func(e *fakeOwner)) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, err := o.load()
	if err != nil {
		return err
	}
	e := m[path]
	f(&e)
	m[path] = e
	return o.save(m)
}

func (o *FakeOwners) Stat(fd int, path string) (PermStat, error) {
	st, err := realPerms{}.Stat(fd, path)
	if err != nil {
		return st, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	m, err := o.load()
	if err != nil {
		return st, err
	}
	e := m[path]
	st.UID, st.GID = 0, 0
	if e.UID != nil {
		st.UID = *e.UID
	}
	if e.GID != nil {
		st.GID = *e.GID
	}
	if e.Mode != nil {
		st.Mode = *e.Mode
	}
	return st, nil
}

func (o *FakeOwners) GetACL(_ int, path, name string) ([]byte, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, err := o.load()
	if err != nil {
		return nil, err
	}
	e := m[path]
	if name == aclXattrDefault {
		return e.Default, nil
	}
	return e.Access, nil
}

func (o *FakeOwners) Chown(_ int, path string, uid, gid int) error {
	return o.edit(path, func(e *fakeOwner) {
		if uid >= 0 {
			u := uint32(uid)
			e.UID, e.Owner = &u, ""
		}
		if gid >= 0 {
			g := uint32(gid)
			e.GID, e.Group = &g, ""
		}
	})
}

func (o *FakeOwners) Chmod(fd int, path string, mode uint32) error {
	if err := syscall.Fchmod(fd, mode|0o700); err != nil {
		return err
	}
	return o.edit(path, func(e *fakeOwner) {
		m := mode & 0o7777
		e.Mode = &m
		// As the kernel does: the mode's bits go to the access list's
		// owner, mask (or owning group) and other entries.
		if e.Access != nil {
			if a, err := DecodeACL(e.Access); err == nil {
				if b, err := a.withMode(mode).Encode(); err == nil {
					e.Access = b
				}
			}
		}
	})
}

func (o *FakeOwners) SetACL(_ int, path, name string, data []byte) error {
	return o.edit(path, func(e *fakeOwner) {
		if name == aclXattrDefault {
			e.Default = data
		} else {
			e.Access = data
		}
	})
}

// FakePerms are sample permissions for a folder on the fake host: owner and
// group by name, the mode, and named access-list entries (perm bits, 7 for
// rwx). With Inherit, the default list is the same as the access list.
type FakePerms struct {
	Owner, Group  string
	Mode          uint32
	Users, Groups map[string]uint8
	Inherit       bool
}

// SeedFakePerms records p for the folder path on the fake host, as if
// chown, chmod and setfacl had set it. The demo's seed uses it.
func (s *System) SeedFakePerms(ctx context.Context, path string, p FakePerms) error {
	fo, ok := s.Owners.(*FakeOwners)
	if !ok || s.Root == "" {
		return errors.New("only the fake host takes sample permissions")
	}
	uid, err := s.lookupID(ctx, model.PermUser, p.Owner)
	if err != nil {
		return err
	}
	gid, err := s.lookupID(ctx, model.PermGroup, p.Group)
	if err != nil {
		return err
	}
	a := aclFromMode(p.Mode)
	for name, perm := range p.Users {
		id, err := s.lookupID(ctx, model.PermUser, name)
		if err != nil {
			return err
		}
		a.Users = append(a.Users, ACLID{ID: id, Perm: perm})
	}
	for name, perm := range p.Groups {
		id, err := s.lookupID(ctx, model.PermGroup, name)
		if err != nil {
			return err
		}
		a.Groups = append(a.Groups, ACLID{ID: id, Perm: perm})
	}
	var access, def []byte
	if a.Extended() {
		a.CalcMask()
		if access, err = a.Encode(); err != nil {
			return err
		}
	}
	if p.Inherit {
		if def, err = a.Encode(); err != nil {
			return err
		}
	}
	mode := p.Mode & 0o7777
	if a.Extended() {
		mode = mode&^0o070 | uint32(a.Mask)<<3
	}
	if err := syscall.Chmod(s.HostPath(path), mode|0o700); err != nil {
		return s.scrub(err)
	}
	return fo.edit(path, func(e *fakeOwner) {
		e.Owner, e.Group = "", ""
		e.UID, e.GID, e.Mode = &uid, &gid, &mode
		e.Access, e.Default = access, def
	})
}

// Created lists the folders diskyard created on the fake host, sorted.
func (o *FakeOwners) Created() ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, err := o.load()
	if err != nil {
		return nil, err
	}
	var out []string
	for p, e := range m {
		if e.Created {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// CreatedFolders is how many folders diskyard created on the fake host; 0
// on a real host, which does not count them.
func (s *System) CreatedFolders() (int, error) {
	fo, ok := s.Owners.(*FakeOwners)
	if !ok {
		return 0, nil
	}
	list, err := fo.Created()
	return len(list), err
}

// RemoveCreatedFolders removes every folder diskyard created on the fake
// host, with what is in it, and forgets every recorded group. Demo resets
// use it. A real host never gets here.
func (s *System) RemoveCreatedFolders() error {
	fo, ok := s.Owners.(*FakeOwners)
	if !ok || s.Root == "" {
		return errors.New("only the fake host removes created folders")
	}
	list, err := fo.Created()
	if err != nil {
		return err
	}
	for _, p := range list {
		// RemoveAll never follows a link, and HostPath keeps it in Root.
		if err := os.RemoveAll(s.HostPath(p)); err != nil {
			return s.scrub(err)
		}
	}
	if err := os.Remove(fo.File); err != nil && !errors.Is(err, os.ErrNotExist) {
		return s.scrub(err)
	}
	return nil
}

// folderRoot returns the share root path equals or lies under. The roots are
// resolved as CheckPath resolves them; path must be the real path, which
// openDir then enforces.
func (s *System) folderRoot(path string) (root string, ok bool) {
	for _, r := range s.Cfg.ShareRoots {
		rr, outside, err := s.evalSymlinks(r)
		if err != nil || outside {
			continue
		}
		if path == rr || strings.HasPrefix(path, rr+"/") {
			return rr, true
		}
	}
	return "", false
}

func (s *System) outsideRoots(path string) error {
	return &InputError{fmt.Sprintf("%s is outside the allowed share roots (%s); change share_roots in the config to allow it",
		path, strings.Join(s.Cfg.ShareRoots, ", "))}
}

// openDir opens the directory path, as seen on the host, walking from / one
// component at a time with O_NOFOLLOW. A symbolic link at any position, a
// component that is not a directory, or one that is missing is refused with
// a sentence naming it.
func (s *System) openDir(path string) (int, error) {
	host := s.HostPath(path)
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	cur := ""
	for _, comp := range strings.Split(strings.TrimPrefix(host, "/"), "/") {
		if comp == "" {
			continue
		}
		cur += "/" + comp
		next, err := syscall.Openat(fd, comp, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		_ = syscall.Close(fd) // a directory opened read-only; nothing to lose
		if err != nil {
			return -1, s.openError(cur, err)
		}
		fd = next
	}
	return fd, nil
}

// openError says what stopped openDir at the host path cur.
func (s *System) openError(cur string, err error) error {
	shown, ok := s.shown(cur)
	if !ok {
		shown = "a folder above the share roots"
	}
	switch {
	case errors.Is(err, syscall.ENOENT):
		return &InputError{shown + " does not exist"}
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR):
		// O_NOFOLLOW with O_DIRECTORY gives either for a link; ask.
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return &InputError{shown + " is a symbolic link; diskyard never follows links in folder paths, so use the real path"}
		}
		return &InputError{shown + " is not a directory"}
	}
	return s.scrub(fmt.Errorf("%s cannot be opened: %w", shown, err))
}

// checkFolderArgs validates what every folder change takes.
func (s *System) checkFolderArgs(ctx context.Context, path, group, mode string) (gid int, perm uint32, err error) {
	if err := model.ValidatePath(path); err != nil {
		return 0, 0, &InputError{err.Error()}
	}
	ok := false
	for _, m := range FolderModes {
		ok = ok || m == mode
	}
	if !ok {
		return 0, 0, &InputError{fmt.Sprintf("mode %q is not offered; use one of %s", mode, strings.Join(FolderModes, ", "))}
	}
	p, _ := strconv.ParseUint(mode, 8, 32) // one of FolderModes
	if !model.UserNameRe.MatchString(group) {
		return 0, 0, &InputError{fmt.Sprintf("group %q is not a valid group name", group)}
	}
	gid, found, err := s.groupID(ctx, group)
	if err != nil {
		return 0, 0, err
	}
	if !found {
		return 0, 0, &InputError{fmt.Sprintf("group %q is not a group on this host", group)}
	}
	return gid, uint32(p), nil
}

// groupID looks a group up with getent.
func (s *System) groupID(ctx context.Context, group string) (int, bool, error) {
	line, ok, err := s.getent(ctx, "group", group)
	if err != nil || !ok {
		return 0, ok, err
	}
	f := strings.Split(line, ":")
	if len(f) < 3 {
		return 0, false, fmt.Errorf("unexpected getent output for group %s", group)
	}
	gid, err := strconv.Atoi(f[2])
	if err != nil {
		return 0, false, fmt.Errorf("unexpected gid for group %s", group)
	}
	return gid, true, nil
}

// CreateFolder makes one new directory whose parent exists and is a share
// root or inside one. Owner root, the given group and mode. A step that
// fails after the directory was made removes it again.
func (s *System) CreateFolder(ctx context.Context, path, group, mode string) error {
	gid, perm, err := s.checkFolderArgs(ctx, path, group, mode)
	if err != nil {
		return err
	}
	parent, name := filepath.Dir(path), filepath.Base(path)
	if _, ok := s.folderRoot(parent); !ok {
		return s.outsideRoots(path)
	}
	pfd, err := s.openDir(parent)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(pfd) }()
	if err := syscall.Mkdirat(pfd, name, 0o700); err != nil {
		if errors.Is(err, syscall.EEXIST) {
			// Only for the message; nothing is changed after this.
			what := "a folder"
			if fi, err := os.Lstat(s.HostPath(path)); err == nil {
				switch {
				case fi.Mode()&os.ModeSymlink != 0:
					what = "a symbolic link"
				case !fi.IsDir():
					what = "a file"
				}
			}
			return &InputError{fmt.Sprintf("%s already exists (%s); pick another name", path, what)}
		}
		return s.scrub(fmt.Errorf("could not create %s: %w", path, err))
	}
	fd, err := syscall.Openat(pfd, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return s.undoCreate(pfd, path, fmt.Errorf("could not open %s after creating it: %w", path, err))
	}
	if err := s.owners().SetGroup(fd, path, 0, gid, group, true); err != nil {
		_ = syscall.Close(fd)
		return s.undoCreate(pfd, path, fmt.Errorf("could not give %s the group %s: %w", path, group, err))
	}
	if err := s.perms().Chmod(fd, path, perm); err != nil {
		_ = syscall.Close(fd)
		return s.undoCreate(pfd, path, fmt.Errorf("could not set the mode of %s: %w", path, err))
	}
	return s.scrub(syscall.Close(fd))
}

// undoCreate removes the directory just made in the directory open as pfd,
// through /proc/self/fd so no path is looked up again.
func (s *System) undoCreate(pfd int, path string, failure error) error {
	rmErr := syscall.Rmdir(fmt.Sprintf("/proc/self/fd/%d/%s", pfd, filepath.Base(path)))
	if rmErr == nil {
		rmErr = s.owners().Forget(path)
	}
	if rmErr != nil {
		return s.scrub(fmt.Errorf("%w; removing the new folder again also failed (%v), so %s is left behind", failure, rmErr, path))
	}
	return s.scrub(fmt.Errorf("%w; the new folder was removed again", failure))
}

// SetFolderPermissions sets the group and mode of one existing folder that
// a share could use, on that directory only, never through a link.
func (s *System) SetFolderPermissions(ctx context.Context, path, group, mode string) error {
	gid, perm, err := s.checkFolderArgs(ctx, path, group, mode)
	if err != nil {
		return err
	}
	root, ok := s.folderRoot(path)
	if !ok {
		return s.outsideRoots(path)
	}
	if root == path {
		return &InputError{fmt.Sprintf("%s is a share root itself; diskyard changes only folders inside it", path)}
	}
	fd, err := s.openDir(path)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := s.owners().SetGroup(fd, path, -1, gid, group, false); err != nil {
		return s.scrub(fmt.Errorf("could not give %s the group %s: %w", path, group, err))
	}
	if err := s.perms().Chmod(fd, path, perm); err != nil {
		return s.scrub(fmt.Errorf("could not set the mode of %s: %w", path, err))
	}
	return nil
}

// ListFolders lists the sub-directories of path, which must be a share
// root or inside one. Without a path it lists the share roots.
func (s *System) ListFolders(ctx context.Context, path string) (FolderList, error) {
	out := FolderList{Path: path, Roots: append([]string{}, s.Cfg.ShareRoots...), Entries: []FolderEntry{}}
	if path == "" {
		for _, r := range s.Cfg.ShareRoots {
			out.Entries = append(out.Entries, FolderEntry{Name: r})
		}
		return out, nil
	}
	if err := model.ValidatePath(path); err != nil {
		return out, &InputError{err.Error()}
	}
	root, ok := s.folderRoot(path)
	if !ok {
		return out, s.outsideRoots(path)
	}
	out.IsRoot = root == path
	fd, err := s.openDir(path)
	if err != nil {
		return out, err
	}
	f := os.NewFile(uintptr(fd), s.HostPath(path))
	defer func() { _ = f.Close() }() // read-only
	var entries []FolderEntry
	scanned := 0
	for scanned < maxFolderScan {
		batch, err := f.ReadDir(1024)
		scanned += len(batch)
		for _, e := range batch {
			link := e.Type()&os.ModeSymlink != 0
			if !link && !e.IsDir() {
				continue
			}
			// A name that could not be a share path is not offered.
			if model.ValidatePath(filepath.Join(path, e.Name())) != nil {
				continue
			}
			entries = append(entries, FolderEntry{Name: e.Name(), Link: link})
		}
		if errors.Is(err, io.EOF) || (err == nil && len(batch) == 0) {
			break
		}
		if err != nil {
			return out, s.scrub(fmt.Errorf("could not list %s: %w", path, err))
		}
	}
	if scanned >= maxFolderScan {
		out.Truncated = true
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	if len(entries) > MaxFolderEntries {
		entries, out.Truncated = entries[:MaxFolderEntries], true
	}
	if entries != nil {
		out.Entries = entries
	}
	if !out.IsRoot {
		st, err := s.perms().Stat(fd, path)
		if err != nil {
			return out, s.scrub(fmt.Errorf("could not read the owner of %s: %w", path, err))
		}
		out.Owner = &FolderOwner{
			Owner: s.idName(ctx, "passwd", int(st.UID)),
			Group: s.idName(ctx, "group", int(st.GID)),
			Mode:  fmt.Sprintf("%04o", st.Mode),
		}
	}
	return out, nil
}

// idName is the name of a uid or gid, or the number when it has none.
func (s *System) idName(ctx context.Context, db string, id int) string {
	n := strconv.Itoa(id)
	line, ok, err := s.getent(ctx, db, n)
	if err != nil || !ok {
		return n
	}
	name, _, _ := strings.Cut(line, ":")
	if name == "" {
		return n
	}
	return name
}

// MissingPathError is a share path that does not exist, so the caller can
// offer to create it.
type MissingPathError struct{ Path string }

func (e *MissingPathError) Error() string { return e.Path + " does not exist" }
