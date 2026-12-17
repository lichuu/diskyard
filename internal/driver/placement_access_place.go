//go:build linux

package driver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Placing an open handle inside or outside the checked directories
// without reading what is under them.
//
// A handle is first rejected on its device: only a file on a filesystem
// that holds a checked directory can be under one. Everything that
// remains is placed by asking the kernel for its ancestry: a directory
// is climbed with ".." from the handle itself, comparing each ancestor's
// device and inode with the checked directories'; a file is placed
// through its parent directory, found from the name the kernel records
// for the handle and proven to be its parent by finding the same device
// and inode there. The climb stops at the root of the mount it is on,
// where the mount table says which directory of the filesystem that
// mount shows: a bind of a subdirectory, a container's view or a Btrfs
// subvolume mount is placed by what it shows, not by where it is
// mounted. So the cost follows the open files of the machine and the
// depth of their directories, never the number of files in the checked
// directories.
//
// What this can promise: a handle that exists before the scan reaches
// its process and still exists when the scan has passed it is either
// reported, proven to be outside every checked directory, or makes its
// category unknown. Fail closed: anything that cannot be placed either
// way is unknown, never clear. What it cannot promise:
//   - It is a snapshot. A file opened after its process was scanned is
//     not seen; the mover's own later steps (flush, disconnect, export
//     withdrawal) and its final re-check are what close that window.
//   - A file with more than one hard link is placed by the one name the
//     kernel records; its other names could only be found by reading
//     the tree, so one that is not under a checked directory by that
//     name is unknown, not clear.
//   - A file unlinked while open has no name left. It is placed by the
//     parent its recorded name shows, which the kernel keeps current
//     while that parent exists; if the parent was removed too, or the
//     name cannot be resolved from a root that is known to be the one
//     the name was recorded in, it is unknown.
//   - Mount ids from the mount table and from statx are matched within
//     one check; an unmount and a new mount that reuses the same id
//     between the two readings would be misread.
//   - Handles the kernel keeps without a file descriptor in any process
//     (files in flight over a Unix socket, io_uring registered files,
//     the in-kernel SMB server, nfsd's file cache) are not seen here;
//     the Samba and NFS categories cover their servers' own state.
//   - Without statx mount ids (Linux before 5.8) no handle on a checked
//     filesystem can be proven outside, so it is unknown.

// kernelProc is the real /proc. Mount ids, magic links and namespace
// names belong to the running kernel, so they are looked up there even
// when ProcRoot points at a fixture.
const kernelProc = "/proc"

type accessPlace int

const (
	placeOutside accessPlace = iota
	placeUnder
	placeUnknown
)

type accessPlacement struct {
	where accessPlace
	t     *accessTarget
	why   string // what was missing, for unknown
	// otherNames: unknown only because the file has other hard links
	// than the one found outside; another handle may still place it.
	otherNames bool
}

func placedUnknown(format string, a ...any) accessPlacement {
	return accessPlacement{where: placeUnknown, why: fmt.Sprintf(format, a...)}
}

// accessAnchor is a directory everything under which belongs to a
// target: the target itself, or the root of a filesystem mounted
// beneath it in this namespace (a tree walk descends into those too).
type accessAnchor struct {
	t        *accessTarget
	dev, ino uint64 // the directory as stat sees it
	sbDev    uint64 // its filesystem's own number, as mountinfo, maps and nfsd print it
	fsPath   string // its path inside its filesystem, "" when unknown
}

// accessHandle is one thing that keeps a file: an fd, a cwd or root, a
// mapping, a loop device's or swap area's backing file.
type accessHandle struct {
	open     string // a path that opens it (a magic link, or the path itself)
	recorded string // the name the kernel records for it
	pid      string // the holder, for its root and its mount namespace; "self" for kernel paths
	procBase string // the holder's directory under ProcRoot
	dev, ino uint64
	sbDev    uint64 // known instead of dev for a mapping read from maps alone
	nlink    uint32
	mode     uint32
	mnt      uint64
	hasMnt   bool
	devKnown bool
	ourRoot  bool // the recorded name is a path from this process's root
}

func (h *accessHandle) isDir() bool { return h.mode&unix.S_IFMT == unix.S_IFDIR }

// accessPlacer answers which checked directory a handle lies under.
type accessPlacer struct {
	targets []*accessTarget
	anchors []accessAnchor
	stDevs  map[uint64]bool
	sbDevs  map[uint64]bool
	// subvols is set when a checked filesystem hands out device numbers
	// of its own to parts of itself (Btrfs subvolumes): a file there can
	// be under a checked directory on a device no anchor carries.
	subvols bool
	fsTypes map[int64]bool
	broken  string // why nothing can be placed at all

	mounts  map[uint64]accessMount // by mount id, from every namespace read
	ours    map[uint64]bool        // mount ids of this process's namespace
	nsReads map[string]int
	roots   map[string]*accessRoot // holder roots by pid
	dirs    map[fileKey]accessPlacement
	files   map[fileKey]accessPlacement
	// ops counts the filesystem calls placement made, so a test can show
	// they do not grow with the size of the checked directories.
	ops int
}

func newAccessPlacer(targets []*accessTarget) *accessPlacer {
	p := &accessPlacer{targets: targets, stDevs: map[uint64]bool{}, sbDevs: map[uint64]bool{}, fsTypes: map[int64]bool{},
		mounts: map[uint64]accessMount{}, ours: map[uint64]bool{}, nsReads: map[string]int{},
		roots: map[string]*accessRoot{}, dirs: map[fileKey]accessPlacement{}, files: map[fileKey]accessPlacement{}}
	if err := p.readNamespace("self", true); err != nil {
		p.broken = fmt.Sprintf("cannot read this process's mount table: %v", err)
	}
	for _, t := range targets {
		canon, ok := p.addAnchor(t, placementDirPath(t.path), 0)
		if !ok {
			continue
		}
		// Climbing with ".." out of a covered directory arrives at its
		// cover: whoever gets there came from a checked directory. Every
		// cover shows the same directory, so only one covered target
		// carries it, and a check of another rule's folders none.
		placementCovers.RLock()
		if _, covered := placementCovers.fds[t.path]; covered && p.anchorAt(fileKey{placementCovers.dev, placementCovers.ino}) == nil {
			p.anchors = append(p.anchors, accessAnchor{t: t, dev: placementCovers.dev, ino: placementCovers.ino})
		}
		placementCovers.RUnlock()
		// Filesystems mounted beneath the target hold files under it
		// too, on devices of their own.
		for id, m := range p.mounts {
			if p.ours[id] && m.mountPoint != canon && underPath(m.mountPoint, canon) {
				p.addAnchor(t, m.mountPoint, id)
			}
		}
	}
	return p
}

// addAnchor records dir as belonging to t. With mountID set, dir is that
// mount's mount point, and the mount is used only when it is the one
// visible there (a mount hidden under another holds nothing reachable).
func (p *accessPlacer) addAnchor(t *accessTarget, dir string, mountID uint64) (string, bool) {
	fd, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if p.broken == "" {
			p.broken = fmt.Sprintf("cannot open %s: %v", dir, err)
		}
		return "", false
	}
	defer unix.Close(fd)
	sx, err := p.statx(fd, "")
	if err != nil {
		if p.broken == "" {
			p.broken = fmt.Sprintf("cannot stat %s: %v", dir, err)
		}
		return "", false
	}
	if mountID != 0 && (sx.Mask&unix.STATX_MNT_ID == 0 || sx.Mnt_id != mountID) {
		return "", false
	}
	a := accessAnchor{t: t, dev: statxDev(sx), ino: sx.Ino}
	a.sbDev = a.dev
	canon, _ := os.Readlink(fmt.Sprintf("%s/self/fd/%d", kernelProc, fd))
	if m, ok := p.mounts[sx.Mnt_id]; ok && sx.Mask&unix.STATX_MNT_ID != 0 {
		a.sbDev = unix.Mkdev(m.maj, m.min)
		if canon != "" && underPath(canon, m.mountPoint) && !strings.HasSuffix(m.root, "//deleted") {
			a.fsPath = filepath.Join(m.root, strings.TrimPrefix(canon, m.mountPoint))
			if !strings.HasPrefix(a.fsPath, "/") {
				a.fsPath = "/" + a.fsPath
			}
		}
	}
	if a.dev != a.sbDev {
		var sfs unix.Statfs_t
		if unix.Fstatfs(fd, &sfs) == nil {
			p.fsTypes[sfs.Type] = true
		}
		p.subvols = true
	}
	p.anchors = append(p.anchors, a)
	p.stDevs[a.dev] = true
	p.sbDevs[a.sbDev] = true
	return canon, true
}

// filesystemDevs lists the checked filesystems by their own numbers.
func (p *accessPlacer) filesystemDevs() []uint64 {
	var out []uint64
	for d := range p.sbDevs {
		out = append(out, d)
	}
	return out
}

func statxDev(sx unix.Statx_t) uint64 { return unix.Mkdev(sx.Dev_major, sx.Dev_minor) }

func (p *accessPlacer) statx(dirfd int, path string) (unix.Statx_t, error) {
	p.ops++
	var sx unix.Statx_t
	flags := unix.AT_SYMLINK_NOFOLLOW
	if path == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	err := unix.Statx(dirfd, path, flags, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &sx)
	return sx, err
}

// readNamespace adds the mounts of pid's mount namespace by id. Each
// namespace is read at most twice: once when first met, once more for a
// mount made since.
func (p *accessPlacer) readNamespace(pid string, ours bool) error {
	ns, err := os.Readlink(filepath.Join(kernelProc, pid, "ns", "mnt"))
	if err != nil {
		return err
	}
	if p.nsReads[ns] >= 2 {
		return nil
	}
	p.nsReads[ns]++
	p.ops++
	mounts, err := parseAccessMounts(filepath.Join(kernelProc, pid, "mountinfo"))
	if err != nil {
		return err
	}
	for _, m := range mounts {
		p.mounts[m.id] = m
		if ours {
			p.ours[m.id] = true
		}
	}
	return nil
}

func (p *accessPlacer) mount(id uint64, pid string) (accessMount, bool) {
	if m, ok := p.mounts[id]; ok {
		return m, true
	}
	if pid == "" {
		pid = "self"
	}
	_ = p.readNamespace(pid, pid == "self")
	m, ok := p.mounts[id]
	return m, ok
}

func (p *accessPlacer) isOurs(id uint64) bool {
	if !p.ours[id] {
		_ = p.readNamespace("self", true)
	}
	return p.ours[id]
}

// handleAt stats what a magic link (or a plain path) leads to.
func (p *accessPlacer) handleAt(link, recorded, pid, procBase string) (*accessHandle, error) {
	p.ops++
	var sx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, link, 0, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &sx); err != nil {
		return nil, err
	}
	return &accessHandle{open: link, recorded: recorded, pid: pid, procBase: procBase,
		dev: statxDev(sx), ino: sx.Ino, nlink: sx.Nlink, mode: uint32(sx.Mode),
		mnt: sx.Mnt_id, hasMnt: sx.Mask&unix.STATX_MNT_ID != 0, devKnown: true}, nil
}

// onTarget is the cheap reject: whether h is on a filesystem that holds
// a checked directory at all.
func (p *accessPlacer) onTarget(h *accessHandle) bool {
	if !h.devKnown {
		return p.sbDevs[h.sbDev]
	}
	if p.stDevs[h.dev] {
		return true
	}
	if !p.subvols {
		return false
	}
	// A Btrfs subvolume under a checked directory has a device number
	// of its own: its mount says which filesystem it is.
	if h.hasMnt {
		if m, ok := p.mount(h.mnt, h.pid); ok {
			return p.sbDevs[unix.Mkdev(m.maj, m.min)]
		}
	}
	if unix.Major(h.dev) != 0 {
		return false // a real block device is never a subvolume
	}
	// A mount no table lists: kernel-internal (pipes, sockets, memfd)
	// or detached. Only one of the checked filesystem's own type can
	// matter.
	var sfs unix.Statfs_t
	p.ops++
	if err := unix.Statfs(h.open, &sfs); err != nil {
		return true
	}
	return p.fsTypes[sfs.Type]
}

func (p *accessPlacer) anchorAt(k fileKey) *accessAnchor {
	for i := range p.anchors {
		if p.anchors[i].dev == k.dev && p.anchors[i].ino == k.ino {
			return &p.anchors[i]
		}
	}
	return nil
}

// place says whether h lies under a checked directory.
func (p *accessPlacer) place(h *accessHandle) accessPlacement {
	if p.broken != "" {
		return placedUnknown("%s", p.broken)
	}
	if h.isDir() {
		p.ops++
		fd, err := unix.Open(h.open, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return placedUnknown("cannot open the directory: %v", err)
		}
		if sx, err := p.statx(fd, ""); err != nil || statxDev(sx) != h.dev || sx.Ino != h.ino {
			unix.Close(fd)
			return placedUnknown("the directory changed while it was being checked")
		}
		return p.climb(fd, h.pid)
	}
	return p.placeFile(h)
}

// climb walks up from the directory open at fd (and closes it) until a
// checked directory or the root of the mount it is on.
func (p *accessPlacer) climb(fd int, pid string) (pl accessPlacement) {
	var chain []fileKey
	defer func() {
		unix.Close(fd)
		if pl.where != placeUnknown {
			for _, k := range chain {
				p.dirs[k] = pl
			}
		}
	}()
	for range 4096 {
		sx, err := p.statx(fd, "")
		if err != nil {
			return placedUnknown("cannot stat a parent directory: %v", err)
		}
		k := fileKey{statxDev(sx), sx.Ino}
		if known, ok := p.dirs[k]; ok {
			return known
		}
		chain = append(chain, k)
		if a := p.anchorAt(k); a != nil {
			return accessPlacement{where: placeUnder, t: a.t}
		}
		if sx.Mask&unix.STATX_MNT_ID == 0 || sx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
			return placedUnknown("this kernel does not say where a mount begins")
		}
		if sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
			return p.atMountRoot(sx.Mnt_id, pid)
		}
		p.ops++
		up, err := unix.Openat(fd, "..", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return placedUnknown("cannot open a parent directory: %v", err)
		}
		unix.Close(fd)
		fd = up
	}
	return placedUnknown("the directory is nested too deep to place")
}

// atMountRoot places the root of a mount by the directory of its
// filesystem the mount shows: under a checked directory when that
// directory is one, or inside one.
func (p *accessPlacer) atMountRoot(id uint64, pid string) accessPlacement {
	m, ok := p.mount(id, pid)
	if !ok {
		return placedUnknown("mount %d is in no mount table that could be read", id)
	}
	if strings.HasSuffix(m.root, "//deleted") {
		return placedUnknown("the mount at %s shows a directory that was deleted", m.mountPoint)
	}
	sb := unix.Mkdev(m.maj, m.min)
	same := false
	for _, a := range p.anchors {
		if a.sbDev != sb {
			continue
		}
		same = true
		if a.fsPath == "" {
			return placedUnknown("the position of %s inside its filesystem is unknown", a.t.path)
		}
		if underPath(m.root, a.fsPath) {
			return accessPlacement{where: placeUnder, t: a.t}
		}
	}
	if !same {
		return placedUnknown("the mount at %s is on a filesystem no checked directory is on", m.mountPoint)
	}
	return accessPlacement{where: placeOutside}
}

// accessRoot is a holder's own root, under which the names the kernel
// records for its handles are resolved when they are not ours.
type accessRoot struct {
	fd  int
	err error
	// top: this root is the top of its mount namespace, which is what
	// the kernel records names from; a name from a root that is not can
	// only be trusted when the file found there is proven to be it.
	top bool
}

func (p *accessPlacer) holderRoot(h *accessHandle) *accessRoot {
	if r, ok := p.roots[h.procBase]; ok {
		return r
	}
	r := &accessRoot{fd: -1}
	p.roots[h.procBase] = r
	p.ops++
	r.fd, r.err = unix.Open(h.procBase+"/root", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if r.err != nil {
		r.fd = -1
		return r
	}
	sx, err := p.statx(r.fd, "")
	if err != nil || sx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 || sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return r
	}
	up, err := unix.Openat(r.fd, "..", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return r
	}
	defer unix.Close(up)
	if ux, err := p.statx(up, ""); err == nil && ux.Mnt_id == sx.Mnt_id && ux.Ino == sx.Ino && statxDev(ux) == statxDev(sx) {
		r.top = true
	}
	return r
}

func (p *accessPlacer) close() {
	for _, r := range p.roots {
		if r.fd >= 0 {
			unix.Close(r.fd)
		}
	}
	p.roots = map[string]*accessRoot{}
}

type nameRoot struct {
	fd      int // AT_FDCWD for this process's root
	pid     string
	trusted bool // names were recorded from this root
}

// nameRoots lists where the name recorded for h may be resolved: this
// process's root when the handle's mount is in this namespace (the
// kernel names it from there), otherwise the holder's own root.
func (p *accessPlacer) nameRoots(h *accessHandle) []nameRoot {
	ours := nameRoot{fd: unix.AT_FDCWD, pid: "self", trusted: true}
	if h.ourRoot {
		return []nameRoot{ours}
	}
	holder := func(trusted bool) []nameRoot {
		r := p.holderRoot(h)
		if r.fd < 0 {
			return nil
		}
		return []nameRoot{{fd: r.fd, pid: h.pid, trusted: trusted && r.top}}
	}
	if h.hasMnt {
		if p.isOurs(h.mnt) {
			return []nameRoot{ours}
		}
		return holder(true)
	}
	// A mapping known from maps alone: either may hold the name, and
	// only a file proven to be the mapped one is accepted.
	ours.trusted = false
	return append([]nameRoot{ours}, holder(false)...)
}

func (p *accessPlacer) openDir(r nameRoot, dir string) (int, error) {
	p.ops++
	how := &unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS}
	if r.fd == unix.AT_FDCWD {
		// A name recorded before its directory was covered leads beneath.
		if fd, rel, ok := coveredAbove(dir); ok {
			return unix.Openat2(fd, rel, how)
		}
	} else {
		how.Resolve |= unix.RESOLVE_IN_ROOT
		if dir = strings.TrimPrefix(dir, "/"); dir == "" {
			dir = "."
		}
	}
	return unix.Openat2(r.fd, dir, how)
}

// placeFile places a file that is not a directory through its parent.
func (p *accessPlacer) placeFile(h *accessHandle) (pl accessPlacement) {
	key := fileKey{h.dev, h.ino}
	if h.devKnown && h.nlink > 0 {
		if known, ok := p.files[key]; ok {
			return known
		}
		defer func() {
			if pl.where != placeUnknown {
				p.files[key] = pl
			}
		}()
	}
	name := h.recorded
	deleted := h.devKnown && h.nlink == 0
	if deleted || !h.devKnown {
		var cut bool
		name, cut = strings.CutSuffix(name, " (deleted)")
		if !h.devKnown && cut {
			deleted = true
		}
		if deleted && !cut {
			return placedUnknown("it was unlinked, and its recorded name %q does not say where it was", h.recorded)
		}
	}
	if !strings.HasPrefix(name, "/") {
		return placedUnknown("it has no path (%q)", h.recorded)
	}
	dir, base := filepath.Dir(name), filepath.Base(name)
	var lastErr error
	for _, r := range p.nameRoots(h) {
		if deleted && !r.trusted {
			continue
		}
		dfd, err := p.openDir(r, dir)
		if err != nil {
			lastErr = err
			continue
		}
		ds, err := p.statx(dfd, "")
		if err != nil {
			unix.Close(dfd)
			lastErr = err
			continue
		}
		if !deleted {
			fs, err := p.statx(dfd, base)
			switch {
			case err != nil:
				lastErr = err
			case fs.Ino != h.ino || (h.devKnown && statxDev(fs) != h.dev) || (!h.devKnown && p.sbOf(fs, r.pid) != h.sbDev):
				lastErr = fmt.Errorf("%s names another file now", name)
				err = lastErr
			case !h.devKnown:
				h.dev, h.nlink, h.devKnown = statxDev(fs), fs.Nlink, true
			}
			if err != nil {
				unix.Close(dfd)
				continue
			}
		}
		if statxDev(ds) != h.dev {
			// An overlay shows a file of the layer below in a directory
			// of its own: the directory's ancestry is not the file's.
			unix.Close(dfd)
			return placedUnknown("its directory %s is on another device than the file", dir)
		}
		pl := p.climb(dfd, r.pid)
		if pl.where == placeOutside && h.nlink > 1 {
			pl = placedUnknown("it has %d hard links and only %s was found, outside; another may be under a checked directory", h.nlink, name)
			pl.otherNames = true
		}
		return pl
	}
	switch {
	case deleted:
		return placedUnknown("it was unlinked and its former directory %s cannot be found from the root its name was recorded in (%v)", dir, lastErr)
	case lastErr != nil:
		return placedUnknown("%s does not lead to it (%v)", name, lastErr)
	}
	return placedUnknown("no root to resolve %s in", name)
}

// sbOf is the number of the filesystem a stat result is on.
func (p *accessPlacer) sbOf(sx unix.Statx_t, pid string) uint64 {
	if sx.Mask&unix.STATX_MNT_ID != 0 {
		if m, ok := p.mount(sx.Mnt_id, pid); ok {
			return unix.Mkdev(m.maj, m.min)
		}
	}
	return statxDev(sx)
}

// accessGaps notes handles that could not be placed, up to a limit, so
// a machine full of them still gets a readable reason. A hard-linked
// file found only outside waits until every handle has been seen: if
// another handle placed the same file under a checked directory, it is
// reported as in use there instead.
type accessGaps struct {
	c     *AccessCategory
	n     int
	later []accessLater
}

type accessLater struct {
	key    fileKey
	report func(*accessTarget)
	note   string
}

// accessGapLimit is how many handles are named. A variable for the tests:
// other processes of the machine they run on must not use it up.
var accessGapLimit = 20

func (g *accessGaps) add(format string, a ...any) {
	g.n++
	if g.n <= accessGapLimit {
		g.c.note(format, a...)
	}
}

// unplaced records a handle that could not be placed.
func (g *accessGaps) unplaced(h *accessHandle, pl accessPlacement, report func(*accessTarget), format string, a ...any) {
	if pl.otherNames {
		g.later = append(g.later, accessLater{key: fileKey{h.dev, h.ino}, report: report, note: fmt.Sprintf(format, a...)})
		return
	}
	g.add(format, a...)
}

func (g *accessGaps) finish(p *accessPlacer) {
	for _, l := range g.later {
		if pl, ok := p.files[l.key]; ok && pl.where == placeUnder {
			l.report(pl.t)
			continue
		}
		g.add("%s", l.note)
	}
	if g.n > accessGapLimit {
		g.c.note("%d more handles could not be placed", g.n-accessGapLimit)
	}
}
