//go:build linux

package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

// The scan is advisory. An observed open handle disqualifies a candidate;
// absence of an observed handle never grants permission to move it.
type fileKey struct{ dev, ino uint64 }

func busyPlacementFiles(ctx context.Context, procDirs, loops []string) (map[fileKey]string, error) {
	busy := map[fileKey]string{}
	// record notes the file path leads to; false when nothing is there now.
	record := func(path, reason string) (bool, error) {
		var st unix.Stat_t
		if err := unix.Stat(path, &st); err != nil {
			if !alive(err) {
				return false, nil
			}
			return false, err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			busy[fileKey{uint64(st.Dev), st.Ino}] = reason
		}
		return true, nil
	}
	open := func(fd string) (bool, error) { return record(fd, "open") }
	for _, dir := range procDirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := processHandles(filepath.Dir(dir), open); err != nil {
			return nil, err
		}
	}

	for _, loop := range loops {
		raw, err := os.ReadFile(loop)
		if !alive(err) || errors.Is(err, unix.ENODEV) {
			continue // detached just now
		}
		if err != nil {
			return nil, err
		}
		if _, err := record(strings.TrimSuffix(string(raw), "\n"), "loop_backed"); err != nil {
			return nil, err
		}
	}
	return busy, nil
}

// processHandles records what the process shown in the directory proc holds
// open. Once its first thread has ended only the other threads show that.
func processHandles(proc string, record func(string) (bool, error)) error {
	ended, err := threadHandles(proc, record)
	if !ended {
		return err
	}
	threads, err := os.ReadDir(proc + "/task")
	if err != nil && alive(err) {
		return err
	}
	for _, t := range threads {
		if _, err := threadHandles(proc+"/task/"+t.Name(), record); err != nil {
			return err
		}
	}
	return nil
}

// threadHandles records what one thread holds open. ended: it has let go of
// its files, or is about to. What it shows then is no answer, and neither is
// an error: its fd directory may belong to root.
func threadHandles(thread string, record func(string) (bool, error)) (ended bool, err error) {
	fds, err := os.ReadDir(thread + "/fd")
	all := len(fds) > 0
	for _, fd := range fds {
		there, bad := record(thread + "/fd/" + fd.Name())
		all = all && there
		if err == nil {
			err = bad
		}
	}
	if all && err == nil {
		return false, nil
	}
	// Looked at after the files: it can have ended while they were read.
	stat, unread := os.ReadFile(thread + "/stat")
	if unread != nil && !alive(unread) {
		return false, nil // all of it is gone
	}
	if state, flags := threadState(stat); state == 'Z' || state == 'X' || flags&threadExiting != 0 {
		return true, nil
	}
	if err == nil || !alive(err) {
		err = unread
	}
	return false, err
}

// placementAttrs are the attributes statx found. Tests stand in for chattr,
// which needs root.
var placementAttrs = func(st *unix.Statx_t) uint64 { return st.Attributes }

// chattrProtected reports a file or folder with chattr +i or +a: the kernel
// refuses to rename it, or to take a name out of it, for root too.
func chattrProtected(st *unix.Statx_t) bool {
	return placementAttrs(st)&(unix.STATX_ATTR_IMMUTABLE|unix.STATX_ATTR_APPEND) != 0
}

// nameProtected reports whether chattr keeps name in the folder dirfd: on
// the file, or on the folder.
func nameProtected(dirfd int, name string) (bool, error) {
	var file, dir unix.Statx_t
	if err := unix.Statx(dirfd, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT, unix.STATX_BASIC_STATS, &file); err != nil {
		return false, err
	}
	if err := unix.Statx(dirfd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &dir); err != nil {
		return false, err
	}
	return chattrProtected(&file) || chattrProtected(&dir), nil
}

// refusesNewNames reports whether chattr +i keeps new names out of the folder
// that has to take one for rel: the nearest one on the way to it that is
// already on this branch. With chattr +a a folder still takes new names.
func (s *placementSide) refusesNewNames(rel string) (bool, error) {
	dirs, _, err := splitPlacementPath(rel)
	if err != nil {
		return false, err
	}
	cur, err := dupFolder(s.fd)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(cur) }()
	for _, d := range dirs {
		next, err := s.openChildDir(cur, d)
		if isGone(err) {
			break
		}
		if err != nil {
			return false, err
		}
		_ = unix.Close(cur)
		cur = next
	}
	var st unix.Statx_t
	if err := unix.Statx(cur, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &st); err != nil {
		return false, err
	}
	return placementAttrs(&st)&unix.STATX_ATTR_IMMUTABLE != 0, nil
}

type placementEntry struct {
	mode        uint16
	permissions permState
	size        int64
	tier        string
	dir         string // the branch directory the entry was found under
	dev, ino    uint64
	mtime       int64 // unix nanoseconds
	skip        string
	conflict    bool
}
type placementScan struct {
	result  *domain.PlacementPreview
	entries map[string]placementEntry
	busy    map[fileKey]string
}

// placementCandidate is one eligible file as the scan saw it: the mover
// checks it again by handle before it touches it.
type placementCandidate struct {
	rel   string
	tier  string
	dir   string
	size  int64
	dev   uint64
	ino   uint64
	mtime int64
}

func finding(list *[]domain.PlacementFinding, code, path string) {
	for i := range *list {
		f := &(*list)[i]
		if f.Code == code {
			f.Count++
			if len(f.Examples) < 10 {
				f.Examples = append(f.Examples, path)
			}
			return
		}
	}
	*list = append(*list, domain.PlacementFinding{Code: code, Count: 1, Examples: []string{path}})
}

func (s *placementScan) incomplete(code, path string) {
	s.result.Complete = false
	finding(&s.result.Blockers, code, path)
}

func (s *placementScan) walk(ctx context.Context, fd int, rel string, branch *domain.PlacementBranch, root unix.Statx_t) error {
	dir := os.NewFile(uintptr(fd), rel)
	defer dir.Close()
	var own unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &own); err != nil {
		return err
	}
	empty := true
	for {
		names, err := dir.Readdirnames(256)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			empty = false
			if err := ctx.Err(); err != nil {
				return err
			}
			path := filepath.Join(rel, name)
			if rel == "" && name == placementPrivateName {
				// The mover's own staging and recovery area: never a
				// user file, and only a directory the mover itself could
				// have made is passed over.
				if err := checkPlacementPrivateEntry(fd, name); err != nil {
					finding(&s.result.Blockers, "private_area", path)
				}
				continue
			}
			var st unix.Statx_t
			if err := unix.Statx(fd, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID|unix.STATX_SUBVOL, &st); err != nil {
				s.incomplete("unreadable", path)
				continue
			}
			e := placementEntry{mode: st.Mode, size: int64(st.Size), tier: branch.Tier, dir: branch.Directory, dev: unix.Mkdev(st.Dev_major, st.Dev_minor), ino: st.Ino, mtime: st.Mtime.Sec*1e9 + int64(st.Mtime.Nsec)}
			typ := st.Mode & unix.S_IFMT
			switch {
			case st.Mask&unix.STATX_SUBVOL != 0 && root.Subvol != 0 && st.Subvol != root.Subvol:
				// Crossing into another Btrfs subvolume or snapshot. Btrfs
				// reports each subvolume with its own device and subvolume
				// id; an unmounted snapshot inside a shared folder is a
				// snapshot object, not a directory to move files through.
				e.skip = "snapshot"
			case st.Mnt_id != root.Mnt_id || st.Dev_major != root.Dev_major || st.Dev_minor != root.Dev_minor:
				e.skip = "nested_mount"
			case typ == unix.S_IFLNK:
				e.skip = "symlink"
			case typ == unix.S_IFDIR:
				if name == ".snapshots" || name == ".zfs" {
					e.skip = "snapshot"
					break
				}
				child, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err == nil {
					var after unix.Statx_t
					err = unix.Statx(child, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &after)
					if err != nil || after.Mnt_id != root.Mnt_id || after.Ino != st.Ino {
						unix.Close(child)
						s.incomplete("changed", path)
						continue
					}
					e.permissions, _, err = readPermState(child, &unix.Stat_t{Uid: st.Uid, Gid: st.Gid, Mode: uint32(st.Mode)}, true)
					if err != nil {
						unix.Close(child)
					} else {
						err = s.walk(ctx, child, path, branch, root)
					}
				}
				if err != nil {
					s.incomplete("unreadable", path)
				}
			case typ != unix.S_IFREG:
				e.skip = "special"
			case st.Nlink > 1:
				e.skip = "hard_link"
			case chattrProtected(&st) || chattrProtected(&own):
				e.skip = "write_protected"
			default:
				e.skip = s.busy[fileKey{unix.Mkdev(st.Dev_major, st.Dev_minor), st.Ino}]
			}
			if typ == unix.S_IFREG && e.skip != "nested_mount" {
				branch.Files++
				branch.LogicalBytes += e.size
			}
			if prev, ok := s.entries[path]; ok {
				if typ != unix.S_IFDIR || e.mode != prev.mode || !e.permissions.equal(prev.permissions) || e.skip != "" || prev.skip != "" || prev.conflict {
					e.conflict = true
				}
			}
			s.entries[path] = e
		}
	}
	if empty && rel != "" {
		s.result.EmptyDirectories++
	}
	return nil
}

func placementMount(ctx context.Context, path string, fd int) (string, int64, error) {
	mounts, err := os.ReadFile(sourceMountinfoPath)
	if err != nil {
		return "", 0, err
	}
	fstab, err := os.ReadFile(sourceFstabPath)
	if err != nil && !os.IsNotExist(err) {
		return "", 0, err
	}
	var st domain.SourceState
	sourceMountFacts(&st, path, mountinfoWithoutCovers(string(mounts)), string(fstab), "", func(dev string) string { return lookupBlockUUID(ctx, dev) })
	if st.MountPoint == "" || st.MountPoint == "/" || st.Problem != "" || st.MountIdentity == "" || (st.FSType != "ext4" && st.FSType != "xfs" && st.FSType != "btrfs") {
		return "", 0, errors.New("unverified mount")
	}
	var fs unix.Statfs_t
	if err = unix.Fstatfs(fd, &fs); err != nil {
		return "", 0, err
	}
	if fs.Flags&unix.ST_RDONLY != 0 {
		return "", 0, errors.New("read-only mount")
	}
	return st.MountIdentity, int64(fs.Bavail) * fs.Bsize, nil
}

type placementProbe func(string, int) (string, int64, error)

func scanPlacement(ctx context.Context, p domain.PlacementRule, probe placementProbe, busy map[fileKey]string) (*domain.PlacementPreview, error) {
	v, _, err := scanPlacementCandidates(ctx, p, probe, busy)
	return v, err
}

// scanPlacementCandidates is scanPlacement that also lists the eligible
// files, in path order, for the mover.
func scanPlacementCandidates(ctx context.Context, p domain.PlacementRule, probe placementProbe, busy map[fileKey]string) (*domain.PlacementPreview, []placementCandidate, error) {
	var eligible []placementCandidate
	v := &domain.PlacementPreview{Complete: true, NextWrite: "blocked", Branches: []domain.PlacementBranch{}, Skipped: []domain.PlacementFinding{}, Blockers: []domain.PlacementFinding{}, Warnings: []string{}}

	s := placementScan{v, make(map[string]placementEntry), busy}
	if busy == nil {
		s.incomplete("busy_check_failed", ".")
	}
	dest := ""
	if p.Direction == "to_secondary" {
		dest = "secondary"
	} else if p.Direction == "to_primary" {
		dest = "primary"
	}
	var available []int64
	var firstRoot *permState
	identities := map[string]bool{}
	for i, t := range []*domain.PlacementTier{&p.Primary, p.Secondary} {
		if t == nil {
			continue
		}
		tier := []string{"primary", "secondary"}[i]
		for _, path := range t.Directories {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			fd, err := openPlacementDir(path)
			if err != nil {
				s.incomplete("unavailable", path)
				continue
			}
			id, free, err := probe(path, fd)
			var root unix.Statx_t
			if err != nil || id == "" || unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID|unix.STATX_SUBVOL, &root) != nil || root.Mnt_id == 0 {
				unix.Close(fd)
				s.incomplete("unverified_mount", path)
				continue
			}
			perms, _, permErr := readPermState(fd, &unix.Stat_t{Uid: root.Uid, Gid: root.Gid, Mode: uint32(root.Mode)}, true)
			if permErr != nil {
				s.incomplete("unreadable_permissions", path)
			} else if firstRoot == nil {
				firstRoot = &perms
			} else if !firstRoot.equal(perms) {
				finding(&v.Blockers, "directory_permissions", path)
			}
			vol, _, _ := strings.Cut(id, "#")
			if identities[vol] {
				finding(&v.Blockers, "shared_filesystem", path)
			}
			identities[vol] = true
			v.Branches = append(v.Branches, domain.PlacementBranch{Directory: path, Tier: tier, Identity: id, Redundancy: "unknown", FreeBytes: free})
			if free > t.ReserveBytes && v.NextWrite == "blocked" {
				v.NextWrite = tier
			}
			if tier == dest {
				floor := t.ReserveBytes
				if tier == "primary" {
					floor = p.RecoveryTargetBytes
				}
				available = append(available, max(0, free-floor))
			}
			if err = s.walk(ctx, fd, "", &v.Branches[len(v.Branches)-1], root); err != nil {
				s.incomplete("unreadable", path)
			}
		}
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	fits := true
	for _, path := range slices.Sorted(maps.Keys(s.entries)) {
		e := s.entries[path]
		switch {
		case e.conflict:
			finding(&v.Blockers, "conflict", path)
		case e.skip != "":
			finding(&v.Skipped, e.skip, path)
		case dest != "" && e.tier != dest && e.mode&unix.S_IFMT == unix.S_IFREG:
			// JSON would replace invalid bytes and lose the original name at restart.
			if !utf8.ValidString(path) {
				finding(&v.Skipped, "invalid_utf8", fmt.Sprintf("%q", path))
				continue
			}
			v.EligibleFiles++
			v.EligibleBytes += e.size
			eligible = append(eligible, placementCandidate{rel: path, tier: e.tier, dir: e.dir, size: e.size, dev: e.dev, ino: e.ino, mtime: e.mtime})
			// A file cannot span branches. Simulate first-fit in stable path order.
			idx := slices.IndexFunc(available, func(n int64) bool { return n >= e.size })
			if idx < 0 {
				fits = false
			} else {
				available[idx] -= e.size
			}
		}
	}
	if v.Complete && (v.NextWrite == "blocked" || !fits) {
		finding(&v.Blockers, "insufficient_space", ".")
	}
	if len(v.Blockers) != 0 {
		v.NextWrite = "blocked"
	}
	return v, eligible, nil
}

func previewPlan(v *domain.PlacementPreview) domain.StoragePlan {
	if v.Warnings == nil {
		v.Warnings = []string{}
	}
	return domain.StoragePlan{Action: "preview", Kind: "placement", Placement: v, Summary: fmt.Sprintf("%d eligible files", v.EligibleFiles), Steps: []domain.StorageStep{}, Warnings: []string{}}
}
