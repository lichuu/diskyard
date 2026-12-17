//go:build linux

package driver

// Keeping a mergerfs pool away from a rule's folders during a window (issue
// #26). A pool over whole disks shows the rule's folders too, and neither
// closing the rule's view nor withdrawing its shares closes that way in. The
// pool itself cannot be closed: everything else on the machine lives in it.
//
// So each of the rule's directories is covered: an empty, read-only directory
// of the agent's is mounted on top of it for the length of the window. The
// pool's mergerfs process finds its files by path, so from then on it reaches
// the cover and no longer the files, whichever mount of the pool, container,
// Samba share or NFS export a request came in by. What it already has open
// stays open and is seen by the access check, which the window waits for, as
// it does for the rule's own view.
//
// The agent keeps a handle on each directory from before it was covered and
// works through that: openPlacementDir. The kernel follows such a handle
// beneath the cover.
//
// That the pool really resolves its paths where the cover is mounted is not
// assumed but asked: the cover holds a file with a name never used before, and
// mergerfs must report it at each covered directory.
//
// Only a directory strictly inside a pool's branch is covered. Were the
// directory the branch itself, the pool would find a whole branch read-only,
// and mergerfs then marks the branch read-only in its own settings for good.
//
// Covers are runtime mounts: a reboot drops them. After a crash of the agent
// they are found by what they show, not by where they are, and taken off with
// the rest of the window's record.

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// placementPoolsOver finds the pools over dirs among mounts. own says which
// mounts are the rule's own view.
func placementPoolsOver(mounts []accessMount, dirs []string, own func(accessMount) bool, branchesOf func(string) ([]string, error)) []placementPool {
	var out []placementPool
	seen := map[uint64]bool{}
	for _, m := range mounts {
		dev := unix.Mkdev(m.maj, m.min)
		if !m.isMergerfs() || own(m) || seen[dev] || m.root != "/" {
			continue
		}
		branches, err := branchesOf(m.mountPoint)
		if err != nil {
			continue // not kept, so the access check finds it and says why
		}
		if p, ok := poolOver(m.mountPoint, branches, dirs); ok {
			p.Dev = dev
			seen[dev] = true
			out = append(out, p)
		}
	}
	return out
}

// ownPlacementView says whether a mount is the view of the rule at
// clientPath named fsname, or a bind of it. Without a name, any placement
// view counts: no two rules share a directory.
func ownPlacementView(clientPath, fsname string) func(accessMount) bool {
	return func(m accessMount) bool {
		if fsname == "" {
			return m.mountPoint == clientPath || strings.HasPrefix(m.source, placementFSNamePrefix)
		}
		return m.mountPoint == clientPath || m.source == fsname
	}
}

// placementPools lists the pools other than the rule's view over dirs.
func (linuxStorageEnv) placementPools(dirs []string, clientPath, fsname string) ([]placementPool, error) {
	return hostPlacementPools(dirs, clientPath, fsname)
}

func hostPlacementPools(dirs []string, clientPath, fsname string) ([]placementPool, error) {
	mounts, err := parseAccessMounts("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("cannot read the mount table: %w", err)
	}
	return placementPoolsOver(withoutCovers(mounts), dirs, ownPlacementView(filepath.Clean(clientPath), fsname), mergerfsBranches), nil
}

// --- the covers this process holds ---

// coverID is what a cover shows: one directory of one filesystem.
type coverID struct {
	maj, min uint32
	root     string
}

func (c coverID) is(m accessMount) bool {
	return c.root != "" && m.maj == c.maj && m.min == c.min && m.root == c.root
}

// placementCovers are the directories this process has covered, each with a
// handle that leads beneath the cover. One window is held at a time.
var placementCovers struct {
	sync.RWMutex
	id       coverID
	dev, ino uint64 // the cover directory as stat sees it
	fds      map[string]int
}

// placementDirPath is a path that leads to a rule's directory, beneath its
// cover while it has one.
func placementDirPath(dir string) string {
	placementCovers.RLock()
	defer placementCovers.RUnlock()
	if fd, ok := placementCovers.fds[filepath.Clean(dir)]; ok {
		return fmt.Sprintf("/proc/self/fd/%d", fd)
	}
	return dir
}

// openPlacementDir is openDirNoFollow for a rule's directory, covered or not.
func openPlacementDir(dir string) (int, error) {
	placementCovers.RLock()
	defer placementCovers.RUnlock()
	if fd, ok := placementCovers.fds[filepath.Clean(dir)]; ok {
		return unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	}
	return openDirNoFollow(dir)
}

// coveredAbove finds the covered directory that holds path: its handle, and
// path relative to it.
func coveredAbove(path string) (fd int, rel string, ok bool) {
	placementCovers.RLock()
	defer placementCovers.RUnlock()
	for dir, fd := range placementCovers.fds {
		if underPath(path, dir) {
			return fd, orNone(strings.TrimPrefix(strings.TrimPrefix(filepath.Clean(path), dir), "/"), "."), true
		}
	}
	return -1, "", false
}

// isCoverHandle says whether fd is one of this process's own handles beneath
// a cover.
func isCoverHandle(fd int) bool {
	placementCovers.RLock()
	defer placementCovers.RUnlock()
	for _, f := range placementCovers.fds {
		if f == fd {
			return true
		}
	}
	return false
}

// withoutCovers drops this process's covers from a mount table, leaving what
// is beneath them.
func withoutCovers(mounts []accessMount) []accessMount {
	placementCovers.RLock()
	id := placementCovers.id
	placementCovers.RUnlock()
	if id.root == "" {
		return mounts
	}
	return slices.DeleteFunc(mounts, id.is)
}

// mountinfoWithoutCovers is withoutCovers for the text of mountinfo.
func mountinfoWithoutCovers(text string) string {
	placementCovers.RLock()
	id := placementCovers.id
	placementCovers.RUnlock()
	if id.root == "" {
		return text
	}
	var keep []string
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) > 4 {
			if maj, min, ok := parseDev(f[2]); ok && id.is(accessMount{maj: maj, min: min, root: mountUnescape.Replace(f[3])}) {
				continue
			}
		}
		keep = append(keep, line)
	}
	return strings.Join(keep, "\n")
}

// --- covering and uncovering ---

// coverIDOf says what a mount of dir shows.
func coverIDOf(dir string) (coverID, error) {
	mounts, err := parseAccessMounts("/proc/self/mountinfo")
	if err != nil {
		return coverID{}, err
	}
	root, m := dirWithinFilesystem(mounts, dir)
	if m == nil {
		return coverID{}, fmt.Errorf("cannot tell which filesystem %s is on", dir)
	}
	return coverID{maj: m.maj, min: m.min, root: root}, nil
}

// coverPlacementDirs mounts the empty directory coverDir on every one of dirs
// and proves that each pool now finds the cover there. On failure it takes
// back what it did.
func coverPlacementDirs(coverDir string, dirs []string, pools []placementPool) (err error) {
	if err := ensureCoverDir(coverDir); err != nil {
		return err
	}
	name := make([]byte, 16)
	if _, err := rand.Read(name); err != nil {
		return err
	}
	marker := ".diskyard-" + hex.EncodeToString(name)
	if err := os.WriteFile(filepath.Join(coverDir, marker), nil, 0o600); err != nil {
		return err
	}
	id, err := coverIDOf(coverDir)
	if err != nil {
		return err
	}
	if mounts, err := parseAccessMounts("/proc/self/mountinfo"); err != nil {
		return err
	} else if i := slices.IndexFunc(mounts, id.is); i >= 0 {
		return fmt.Errorf("%s is still covered from an earlier window", mounts[i].mountPoint)
	}
	var st unix.Stat_t
	if err := unix.Stat(coverDir, &st); err != nil {
		return err
	}
	fds := map[string]int{}
	for _, d := range dirs {
		fd, err := openDirNoFollow(d)
		if err != nil {
			for _, f := range fds {
				_ = unix.Close(f)
			}
			return fmt.Errorf("cannot open %s: %w", d, err)
		}
		fds[filepath.Clean(d)] = fd
	}
	placementCovers.Lock()
	placementCovers.id, placementCovers.dev, placementCovers.ino, placementCovers.fds = id, uint64(st.Dev), st.Ino, fds
	placementCovers.Unlock()
	defer func() {
		if err != nil {
			err = errors.Join(err, uncoverPlacementDirs(coverDir))
		}
	}()
	for _, d := range dirs {
		if err := mountCover(coverDir, fds[filepath.Clean(d)]); err != nil {
			return fmt.Errorf("cannot cover %s: %w", d, err)
		}
	}
	for _, p := range pools {
		for i, d := range p.Dirs {
			if err := poolSeesCover(filepath.Join(p.Shown[i], marker), filepath.Join(d, marker)); err != nil {
				return fmt.Errorf("the pool at %s could not be kept out of %s: %w", p.Mount, d, err)
			}
		}
	}
	// Proven: what clients see in the window is an empty folder.
	if err := os.Remove(filepath.Join(coverDir, marker)); err != nil {
		return err
	}
	return nil
}

// ensureCoverDir makes coverDir, or empties it of an earlier window's marker.
// Anything else in it was not put there by the agent.
func ensureCoverDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".diskyard-") {
			return fmt.Errorf("%s should be empty but holds %s", dir, e.Name())
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.Chmod(dir, 0o755)
}

// mountCover mounts coverDir on the directory open at onto. The mount is
// read-only before it appears anywhere: a bind mount made read-only
// afterwards would be writable for a moment, and its copies in other mount
// namespaces would stay so.
func mountCover(coverDir string, onto int) error {
	tree, err := unix.OpenTree(unix.AT_FDCWD, coverDir, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("open_tree: %w", err)
	}
	defer unix.Close(tree)
	attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC}
	if err := unix.MountSetattr(tree, "", unix.AT_EMPTY_PATH, &attr); err != nil {
		return fmt.Errorf("mount_setattr (needs Linux 5.12 or later): %w", err)
	}
	if err := unix.MoveMount(tree, "", onto, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH); err != nil {
		return fmt.Errorf("move_mount: %w", err)
	}
	return nil
}

// poolSeesCover checks the pool shows the marker at path, a name nothing
// else ever had, and, where mergerfs says where it found it, that want is
// among the places. A pool built with xattr=nosys says nothing; finding the
// marker at all is then the proof.
func poolSeesCover(path, want string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fmt.Errorf("it does not show the folder closed: %w", err)
	}
	buf := make([]byte, 64<<10)
	n, err := unix.Getxattr(path, "user.mergerfs.allpaths", buf)
	switch {
	case errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENODATA):
		return nil
	case err != nil:
		return fmt.Errorf("cannot ask it where it finds the folder: %w", err)
	case !slices.Contains(strings.Split(strings.TrimRight(string(buf[:n]), "\x00"), "\x00"), want):
		return fmt.Errorf("it finds the folder at %q, not beneath the cover", strings.ReplaceAll(string(buf[:n]), "\x00", " "))
	}
	return nil
}

// uncoverPlacementDirs takes every cover off, whichever process mounted it,
// and is safe to run when there is none.
func uncoverPlacementDirs(coverDir string) error {
	if _, err := os.Stat(coverDir); errors.Is(err, os.ErrNotExist) {
		forgetCovers()
		return nil
	}
	id, err := coverIDOf(coverDir)
	if err != nil {
		return err
	}
	// Two mounts on one point come off one at a time, the upper one first.
	for range 64 {
		mounts, err := parseAccessMounts("/proc/self/mountinfo")
		if err != nil {
			return err
		}
		i := -1
		for j, m := range mounts {
			if id.is(m) {
				i = j // the last one listed is the latest
			}
		}
		if i < 0 {
			forgetCovers()
			return nil
		}
		// Detached, since a client may have its working directory in the
		// empty folder it was shown.
		if err := unix.Unmount(mounts[i].mountPoint, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW); err != nil {
			return fmt.Errorf("cannot uncover %s: %w", mounts[i].mountPoint, err)
		}
	}
	return errors.New("the folders are still covered after 64 attempts")
}

// forgetCovers closes this process's handles beneath the covers, which are
// all off.
func forgetCovers() {
	placementCovers.Lock()
	defer placementCovers.Unlock()
	for _, fd := range placementCovers.fds {
		_ = unix.Close(fd)
	}
	placementCovers.id, placementCovers.dev, placementCovers.ino, placementCovers.fds = coverID{}, 0, 0, nil
}

// adoptPlacementCovers takes on the covers a stopped diskyardd left behind:
// each covered directory is opened beneath its cover, so the moves a crash
// interrupted are finished on the real directories while the folder stays
// closed. The window's reconciliation takes the covers off afterwards.
func adoptPlacementCovers(coverDir string) error {
	if _, err := os.Stat(coverDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	id, err := coverIDOf(coverDir)
	if err != nil {
		return err
	}
	mounts, err := parseAccessMounts("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	var points []string
	for _, m := range mounts {
		if id.is(m) && !slices.Contains(points, m.mountPoint) {
			points = append(points, m.mountPoint)
		}
	}
	if len(points) == 0 {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Stat(coverDir, &st); err != nil {
		return err
	}
	beneath := slices.DeleteFunc(slices.Clone(mounts), id.is)
	fds := map[string]int{}
	for _, p := range points {
		fd, err := openBeneath(beneath, p)
		var got unix.Stat_t
		if err == nil {
			if err = unix.Fstat(fd, &got); err == nil && got.Dev == st.Dev && got.Ino == st.Ino {
				err = errors.New("it opens the cover")
			}
			if err != nil {
				_ = unix.Close(fd)
			}
		}
		if err != nil {
			for _, f := range fds {
				_ = unix.Close(f)
			}
			return fmt.Errorf("cannot open %s beneath its cover: %w", p, err)
		}
		fds[filepath.Clean(p)] = fd
	}
	placementCovers.Lock()
	defer placementCovers.Unlock()
	for _, f := range placementCovers.fds {
		_ = unix.Close(f)
	}
	placementCovers.id, placementCovers.dev, placementCovers.ino, placementCovers.fds = id, uint64(st.Dev), st.Ino, fds
	return nil
}

// openBeneath opens dir as it is beneath what is mounted on it, through a
// copy of the mount that holds it made without the mounts on top. mounts
// leave out what covers dir.
func openBeneath(mounts []accessMount, dir string) (int, error) {
	_, m := dirWithinFilesystem(mounts, dir)
	if m == nil {
		return -1, fmt.Errorf("cannot tell which filesystem %s is on", dir)
	}
	if m.mountPoint == filepath.Clean(dir) {
		// Its own mount point is reached only through the cover.
		return -1, errors.New("it is the mount point of its filesystem")
	}
	tree, err := unix.OpenTree(unix.AT_FDCWD, m.mountPoint, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("open_tree %s: %w", m.mountPoint, err)
	}
	defer unix.Close(tree)
	rel := strings.TrimPrefix(strings.TrimPrefix(filepath.Clean(dir), m.mountPoint), "/")
	return unix.Openat2(tree, rel, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_BENEATH})
}
