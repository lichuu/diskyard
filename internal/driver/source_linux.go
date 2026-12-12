package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// A disk or pool that is not mounted leaves its mount point as an empty
// folder on the filesystem below it. Backing that folder up, mirroring it or
// snapshotting it makes the destination lose what it holds: retention ages
// out the real backups, a sync deletes the copy. InspectSource gathers what
// tells such a folder apart; internal/jobs decides.

var (
	sourceMountinfoPath = "/proc/self/mountinfo"
	sourceFstabPath     = "/etc/fstab"
	// sourceAnswerWait is how long a folder has to answer before it counts
	// as a hung network mount.
	sourceAnswerWait = 30 * time.Second
)

// sourceIgnoredNames do not make a folder hold something: Btrfs snapshots
// and the recycle bin are Diskyard's own, lost+found is in every new ext4
// filesystem, and .zfs is ZFS's snapshot directory.
var sourceIgnoredNames = map[string]bool{".snapshots": true, ".recycle": true, "lost+found": true, ".zfs": true}

type folderLook struct {
	exists, isDir, empty bool
	resolved             string
}

func (h *LinuxHost) InspectSource(ctx context.Context, path string) (domain.SourceState, error) {
	if err := domain.ValidateAbsPath(path); err != nil {
		return domain.SourceState{}, err
	}
	path = filepath.Clean(path)
	st := domain.SourceState{Path: path}

	type answer struct {
		look folderLook
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		l, err := lookAtFolder(path)
		done <- answer{l, err}
	}()
	t := time.NewTimer(sourceAnswerWait)
	defer t.Stop()
	var look folderLook
	select {
	case a := <-done:
		if a.err != nil {
			return st, a.err
		}
		look = a.look
	case <-t.C:
		st.Exists = true
		st.Problem = fmt.Sprintf("%s did not answer within %s (a hung network mount or a failing disk?)", path, sourceAnswerWait)
		return st, nil
	case <-ctx.Done():
		return st, ctx.Err()
	}
	st.Exists, st.IsDir, st.Empty = look.exists, look.isDir, look.empty

	mountinfo, err := os.ReadFile(sourceMountinfoPath)
	if err != nil {
		return st, fmt.Errorf("cannot tell which filesystem %s is on: %w", path, err)
	}
	fstab, err := os.ReadFile(sourceFstabPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return st, fmt.Errorf("cannot read %s: %w", sourceFstabPath, err)
	}
	zfsList := ""
	if findTool("zfs") != "" {
		// zfs fails when its kernel module is not loaded: then no dataset is
		// mounted and none can hold the folder, and the job's own history
		// (internal/jobs) still catches a folder that fell off its disk.
		if out, _, code, err := runTool(ctx, "zfs", []string{"list", "-H", "-t", "filesystem", "-o", "name,mountpoint,mounted,canmount"}, ""); err == nil && code == 0 {
			zfsList = out
		}
	}
	where := path
	if look.resolved != "" {
		where = look.resolved
	}
	sourceMountFacts(&st, where, string(mountinfo), string(fstab), zfsList)
	return st, nil
}

// lookAtFolder says whether path exists, is a directory and holds anything
// besides sourceIgnoredNames, and where it is once symbolic links are
// followed.
func lookAtFolder(path string) (folderLook, error) {
	var l folderLook
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, fmt.Errorf("cannot read %s: %w", path, err)
	}
	l.exists, l.isDir = true, fi.IsDir()
	if r, err := filepath.EvalSymlinks(path); err == nil {
		l.resolved = r
	}
	if !l.isDir {
		return l, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return l, fmt.Errorf("cannot read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	l.empty = true
	for {
		names, err := f.Readdirnames(64)
		for _, n := range names {
			if !sourceIgnoredNames[n] {
				l.empty = false
				return l, nil
			}
		}
		if errors.Is(err, io.EOF) || (err == nil && len(names) == 0) {
			return l, nil
		}
		if err != nil {
			return l, fmt.Errorf("cannot read %s: %w", path, err)
		}
	}
}

type mountEntry struct{ point, fsType, source string }

// parseMountinfo reads /proc/self/mountinfo in mount order.
func parseMountinfo(raw string) []mountEntry {
	var out []mountEntry
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 7 {
			continue
		}
		sep := -1
		for i := 6; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		e := mountEntry{point: unescapeMountPath(f[4])}
		if sep > 0 && sep+2 < len(f) {
			e.fsType, e.source = f[sep+1], unescapeMountPath(f[sep+2])
		}
		out = append(out, e)
	}
	return out
}

// pathUnder reports whether p is dir or inside it.
func pathUnder(p, dir string) bool {
	return dir == "/" || p == dir || strings.HasPrefix(p, dir+"/")
}

// sourceMountFacts fills in which mount holds where, and a Problem when
// /etc/fstab or ZFS says something should be mounted at or above it that is
// not.
func sourceMountFacts(st *domain.SourceState, where, mountinfo, fstab, zfsList string) {
	mounts := parseMountinfo(mountinfo)
	mounted := make(map[string]bool, len(mounts))
	best := -1
	for i, m := range mounts {
		mounted[m.point] = true
		// The last of several mounts on one point is the one on top.
		if pathUnder(where, m.point) && (best < 0 || len(m.point) >= len(mounts[best].point)) {
			best = i
		}
	}
	if best >= 0 {
		st.MountPoint, st.FSType, st.MountSource = mounts[best].point, mounts[best].fsType, mounts[best].source
	}
	if mp := unmountedFstabMount(where, fstab, mounted); mp != "" {
		if where == mp {
			st.Problem = fmt.Sprintf("%s is a mount point in /etc/fstab, but nothing is mounted there", st.Path)
		} else {
			st.Problem = fmt.Sprintf("%s is under %s, a mount point in /etc/fstab, but nothing is mounted there", st.Path, mp)
		}
		return
	}
	if ds, mp := unmountedZFSDataset(where, zfsList); ds != "" {
		st.Problem = fmt.Sprintf("%s is on ZFS dataset %s (mountpoint %s), which is not mounted", st.Path, ds, mp)
	}
}

// unmountedFstabMount returns the deepest mount point in fstab, other than
// /, that holds where and that nothing is mounted on.
func unmountedFstabMount(where, fstab string, mounted map[string]bool) string {
	best := ""
	for _, line := range strings.Split(fstab, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 || f[2] == "swap" {
			continue
		}
		mp := filepath.Clean(unescapeMountPath(f[1]))
		if !strings.HasPrefix(mp, "/") || mp == "/" {
			continue
		}
		if pathUnder(where, mp) && !mounted[mp] && len(mp) > len(best) {
			best = mp
		}
	}
	return best
}

// unmountedZFSDataset returns the dataset whose mountpoint is the deepest
// one holding where, with that mountpoint, when it is not mounted. Datasets
// with canmount=off are never mounted and hold nothing at their mountpoint,
// so they are passed over. Several datasets can share a mountpoint (boot
// environments on a ZFS root, say); it is enough that one of them is mounted.
func unmountedZFSDataset(where, zfsList string) (string, string) {
	bestDS, bestMP, bestMounted := "", "", true
	for _, line := range strings.Split(zfsList, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) < 4 || f[3] == "off" {
			continue
		}
		mp := f[1]
		if !strings.HasPrefix(mp, "/") {
			continue
		}
		mp = filepath.Clean(mp)
		if !pathUnder(where, mp) {
			continue
		}
		switch {
		case len(mp) > len(bestMP):
			bestDS, bestMP, bestMounted = f[0], mp, f[2] == "yes"
		case mp == bestMP && f[2] == "yes":
			bestMounted = true
		}
	}
	if bestDS == "" || bestMounted {
		return "", ""
	}
	return bestDS, bestMP
}
