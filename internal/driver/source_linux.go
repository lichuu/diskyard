package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	sourceByUUIDDir     = "/dev/disk/by-uuid"
	// sourceAnswerWait is how long a folder has to answer before it counts
	// as a hung network mount.
	sourceAnswerWait = 30 * time.Second
)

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
		if out, _, code, err := runTool(ctx, "zfs", []string{"list", "-H", "-t", "filesystem", "-o", "name,mountpoint,mounted,canmount,guid"}, ""); err == nil && code == 0 {
			zfsList = out
		} else if out, _, code, err := runTool(ctx, "zfs", []string{"list", "-H", "-t", "filesystem", "-o", "name,mountpoint,mounted,canmount"}, ""); err == nil && code == 0 {
			zfsList = out
		}
	}
	where := path
	if look.resolved != "" {
		where = look.resolved
	}
	sourceMountFacts(&st, where, string(mountinfo), string(fstab), zfsList, func(dev string) string {
		return lookupBlockUUID(ctx, dev)
	})
	return st, nil
}

// lookAtFolder says whether path exists, is a directory and holds anything
// besides domain.IsFilesystemsOwnName, and where it is once symbolic links are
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
			if !domain.IsFilesystemsOwnName(n) {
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

// mountEntry is one mount. super holds the superblock options, which name the
// Btrfs subvolume a mount exposes; nothing else about a mount's options is
// read here.
type mountEntry struct {
	root, point, fsType, source, super string
	id, parent                         string // the kernel's numbers, which mount is on which
	dev                                string // the same for all mounts of one filesystem
}

// parseMountinfo reads /proc/self/mountinfo: the mounts that can be reached, in
// its order.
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
		e := mountEntry{
			root:   unescapeMountPath(f[3]),
			point:  unescapeMountPath(f[4]),
			id:     f[0],
			parent: f[1],
			dev:    f[2],
		}
		if sep > 0 && sep+2 < len(f) {
			e.fsType, e.source = f[sep+1], unescapeMountPath(f[sep+2])
			if sep+3 < len(f) {
				e.super = f[sep+3]
			}
		}
		out = append(out, e)
	}
	return visibleMounts(out)
}

// visibleMounts leaves out the mounts nobody reaches any more: another one is
// on the same folder, or on a folder above it. The order says nothing about
// that, as a machine that starts mounts /run and /dev before /.
func visibleMounts(all []mountEntry) []mountEntry {
	at := make(map[string]int, len(all))            // by number
	on := make(map[string]map[string]int, len(all)) // by parent and folder
	for i, m := range all {
		at[m.id] = i
		if on[m.parent] == nil {
			on[m.parent] = map[string]int{}
		}
		on[m.parent][m.point] = i
	}
	reached := make([]bool, len(all))
	known := make([]bool, len(all))
	var reach func(i int) bool
	reach = func(i int) bool {
		if known[i] {
			return reached[i]
		}
		known[i], reached[i] = true, true // the first mount can name itself as its parent
		m := all[i]
		ok := true
		if p, listed := at[m.parent]; listed {
			ok = reach(p)
		}
		for p := m.point; ok; p = filepath.Dir(p) {
			if j, over := on[m.parent][p]; over && j != i {
				ok = false
			}
			if p == filepath.Dir(p) {
				break
			}
		}
		reached[i] = ok
		return ok
	}
	var visible []mountEntry
	for i, m := range all {
		if top, over := on[m.id][m.point]; reach(i) && (!over || top == i) {
			visible = append(visible, m)
		}
	}
	return visible
}

// pathUnder reports whether p is dir or inside it.
func pathUnder(p, dir string) bool {
	return dir == "/" || p == dir || strings.HasPrefix(p, dir+"/")
}

// sourceMountFacts fills in which mount holds where, its stable identity when
// known, and a Problem when /etc/fstab or ZFS says something should be mounted
// at or above it that is not.
func sourceMountFacts(st *domain.SourceState, where, mountinfo, fstab, zfsList string, blockUUID func(string) string) {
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
		m := mounts[best]
		st.MountPoint, st.FSType, st.MountSource = m.point, m.fsType, m.source
		st.MountIdentity = mountIdentity(m, zfsList, blockUUID)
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

// mountIdentity derives a reboot-stable identifier for m, including any
// non-root mount subtree (such as a Btrfs subvolume or bind mount). Volatile
// kernel device paths like /dev/sdb1 return "" when no filesystem UUID can be
// resolved, so a device renumbering on reboot does not cause a false alarm.
func mountIdentity(m mountEntry, zfsList string, blockUUID func(string) string) string {
	base := mountIdentityBase(m, zfsList, blockUUID)
	if base == "" {
		return ""
	}
	root := filepath.Clean(m.root)
	if root != "" && root != "/" && root != "." {
		return base + "#" + root
	}
	return base
}

func mountIdentityBase(m mountEntry, zfsList string, blockUUID func(string) string) string {
	switch {
	case m.fsType == "zfs":
		if m.source == "" {
			return ""
		}
		if guid := zfsDatasetGUID(m.source, zfsList); guid != "" {
			return "zfs:" + m.source + ":" + guid
		}
		return "zfs:" + m.source
	case strings.HasPrefix(m.source, "/dev/"):
		if blockUUID != nil {
			if u := strings.TrimSpace(blockUUID(m.source)); u != "" {
				return "uuid:" + u
			}
		}
		if u, ok := strings.CutPrefix(m.source, "/dev/disk/by-uuid/"); ok && u != "" && !strings.Contains(u, "/") {
			return "uuid:" + u
		}
		if isStableDevPath(m.source) {
			return "dev:" + m.source
		}
		return ""
	default:
		if m.source == "" || m.source == "none" || m.source == m.fsType {
			return ""
		}
		if m.fsType != "" {
			return m.fsType + ":" + m.source
		}
		return m.source
	}
}

func isStableDevPath(dev string) bool {
	for _, prefix := range []string{
		"/dev/disk/by-uuid/",
		"/dev/disk/by-partuuid/",
		"/dev/disk/by-id/",
		"/dev/disk/by-label/",
		"/dev/mapper/",
		"/dev/zvol/",
	} {
		if strings.HasPrefix(dev, prefix) {
			return true
		}
	}
	return false
}

func zfsDatasetGUID(dataset, zfsList string) string {
	if dataset == "" || zfsList == "" {
		return ""
	}
	for _, line := range strings.Split(zfsList, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) < 5 || f[0] != dataset {
			continue
		}
		guid := strings.TrimSpace(f[4])
		if guid != "" && guid != "-" {
			return guid
		}
	}
	return ""
}

// lookupBlockUUID returns the filesystem UUID for a /dev/... mount source.
// It reads the superblock first (blkid -p, which bypasses the blkid cache and
// udev): /dev/disk/by-uuid and lsblk show what udev recorded, and udev can
// miss the event of a disk that was just reformatted, leaving no UUID or the
// old one. Only when the probe has no answer does it fall back to
// /dev/disk/by-uuid, then lsblk (for example on multi-device Btrfs where
// /dev/disk/by-uuid only links one member device).
func lookupBlockUUID(ctx context.Context, dev string) string {
	if !strings.HasPrefix(dev, "/dev/") {
		return ""
	}
	if u := probeBlockUUID(ctx, dev); u != "" {
		return u
	}
	if u := blockUUIDFromByUUID(sourceByUUIDDir, dev); u != "" {
		return u
	}
	if findTool("lsblk") != "" {
		if out, _, code, err := runTool(ctx, "lsblk", []string{"-dn", "-o", "UUID", dev}, ""); err == nil && code == 0 {
			for _, line := range strings.Split(out, "\n") {
				if u := strings.TrimSpace(line); u != "" {
					return u
				}
			}
		}
	}
	return ""
}

// probeBlockUUID reads the filesystem UUID from dev's superblock. It returns
// "" when blkid is missing, finds no filesystem or finds more than one.
func probeBlockUUID(ctx context.Context, dev string) string {
	if findTool("blkid") == "" {
		return ""
	}
	out, _, code, err := runTool(ctx, "blkid", []string{"-p", "-s", "UUID", "-o", "value", dev}, "")
	if err != nil || code != 0 {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		if u := strings.TrimSpace(line); u != "" {
			return u
		}
	}
	return ""
}

func blockUUIDFromByUUID(byUUIDDir, dev string) string {
	if byUUIDDir == "" || dev == "" {
		return ""
	}
	entries, err := os.ReadDir(byUUIDDir)
	if err != nil {
		return ""
	}
	devResolved, err := filepath.EvalSymlinks(dev)
	if err != nil {
		devResolved = filepath.Clean(dev)
	}
	devRdev, hasRdev := blockDeviceRdev(devResolved)
	for _, ent := range entries {
		linkPath := filepath.Join(byUUIDDir, ent.Name())
		target, err := filepath.EvalSymlinks(linkPath)
		if err != nil {
			continue
		}
		if target == devResolved {
			return ent.Name()
		}
		if hasRdev {
			if rdev, ok := blockDeviceRdev(target); ok && rdev == devRdev {
				return ent.Name()
			}
		}
	}
	return ""
}

func blockDeviceRdev(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil || fi.Mode()&os.ModeDevice == 0 || fi.Mode()&os.ModeCharDevice != 0 {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Rdev), true
}
