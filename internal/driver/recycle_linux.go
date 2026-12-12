package driver

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// pruneRecycleBin removes the files under <sharePath>/.recycle that have
// been there since before cutoff, and the folders in it that held only such
// files. It works through open folder handles and never follows a link: not
// the bin itself, not a folder in it, so it deletes nothing outside the bin
// even if a folder in it is swapped for a link while it runs.
func pruneRecycleBin(roots []string, sharePath string, cutoff time.Time) (int, error) {
	real, err := filepath.EvalSymlinks(sharePath)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if err := ensureInsideRoots(roots, real); err != nil {
		return 0, err
	}
	shareFd, err := openDirNoFollow(real)
	if err != nil {
		return 0, err
	}
	defer unix.Close(shareFd)
	bin, err := unix.Openat(shareFd, ".recycle", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return 0, nil // no bin, or a link or file in its place: nothing of ours
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	pruneDirFd(bin, cutoff, &removed, 0)
	return removed, nil
}

// pruneDirFd prunes the folder open at fd (and closes it). It reports
// whether the folder is empty afterwards.
func pruneDirFd(fd int, cutoff time.Time, removed *int, depth int) bool {
	f := os.NewFile(uintptr(fd), "recycle")
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil || depth > 64 {
		return false
	}
	left := len(entries)
	for _, e := range entries {
		var st unix.Stat_t
		if unix.Fstatat(fd, e.Name(), &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			continue
		}
		mtime := time.Unix(st.Mtim.Unix())
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			if mtime.Before(cutoff) && unix.Unlinkat(fd, e.Name(), 0) == nil {
				*removed++
				left--
			}
		case unix.S_IFDIR:
			sub, err := unix.Openat(fd, e.Name(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			// A folder is removed once empty, if it was put in the bin
			// before cutoff (its time from before this run).
			if pruneDirFd(sub, cutoff, removed, depth+1) && mtime.Before(cutoff) && unix.Unlinkat(fd, e.Name(), unix.AT_REMOVEDIR) == nil {
				left--
			}
		}
	}
	return left == 0
}
