package driver

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

// --- Share Datasets & Per-Share Quotas (ZFS & Btrfs) ---

// zfsListForPath is the list resolveZFSDatasetForPath reads.
var zfsListForPath = []string{"list", "-Ho", "name,mountpoint,mounted"}

var errNoZFSParent = errors.New("no parent ZFS dataset mounted above")

// resolveZFSDatasetForPath inspects the output of zfsListForPath to determine
// either the ZFS dataset mounted at targetPath (over is empty) or the child
// dataset name to create under the nearest ancestor dataset mountpoint. over
// then lists the folders new datasets come to lie over, targetPath last: more
// than one when folders on the way are not datasets either, since
// `zfs create -p` makes one for each. It fails when a dataset of one of those
// names exists: zfs create -p would take it as it is, wherever it is mounted.
func resolveZFSDatasetForPath(zfsListOut, targetPath string) (dataset string, over []string, err error) {
	clean := filepath.Clean(targetPath)
	var bestDS, bestMP, unmounted string
	mountpoints := map[string]string{}
	for _, rawLine := range strings.Split(strings.TrimSpace(zfsListOut), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 3 {
			continue
		}
		ds := strings.TrimSpace(f[0])
		mp := strings.TrimSpace(f[1])
		if ds == "" || mp == "" {
			continue
		}
		mountpoints[ds] = mp
		if mp == "none" || mp == "legacy" || mp == "-" || !filepath.IsAbs(mp) {
			continue
		}
		mpClean := filepath.Clean(mp)
		if mpClean == clean {
			if strings.TrimSpace(f[2]) != "yes" {
				unmounted = ds
				continue
			}
			if err := ValidateZFSDataset(ds); err != nil {
				return "", nil, err
			}
			return ds, nil, nil
		}
		if mpClean != "/" && strings.HasPrefix(clean, mpClean+"/") {
			if len(mpClean) > len(bestMP) {
				bestMP = mpClean
				bestDS = ds
			}
		}
	}
	if unmounted != "" {
		return "", nil, fmt.Errorf("the ZFS dataset %s belongs at %s but is not mounted; mount it first", unmounted, clean)
	}
	if bestDS == "" {
		return "", nil, fmt.Errorf("%w %s", errNoZFSParent, clean)
	}
	dataset, dir := bestDS, bestMP
	for part := range strings.SplitSeq(strings.TrimPrefix(clean, bestMP+"/"), "/") {
		dataset, dir = dataset+"/"+part, dir+"/"+part
		if mp, ok := mountpoints[dataset]; ok {
			return "", nil, fmt.Errorf("the ZFS dataset %s already exists, but its mountpoint is %s and not %s", dataset, mp, dir)
		}
		over = append(over, dir)
	}
	if err := ValidateZFSDataset(dataset); err != nil {
		return "", nil, fmt.Errorf("derived ZFS dataset %q is invalid: %w", dataset, err)
	}
	return dataset, over, nil
}

func isBtrfsSubvolume(ctx context.Context, dir string, held ...*os.File) bool {
	if findTool("btrfs") == "" {
		return false
	}
	_, _, code, err := runToolHeld(ctx, "btrfs", []string{"subvolume", "show", dir}, "", held...)
	return err == nil && code == 0
}

func isBtrfsFilesystem(ctx context.Context, dir string) bool {
	if findTool("btrfs") == "" {
		return false
	}
	_, _, code, err := runTool(ctx, "btrfs", []string{"filesystem", "df", dir}, "")
	return err == nil && code == 0
}

// EnsureShareDataset creates a dedicated ZFS dataset or Btrfs subvolume at
// path (strictly confined to roots) and applies an optional per-share quota in
// gigabytes (quotaGB > 0 sets the quota; quotaGB == 0 clears any existing quota).
func (h *LinuxHost) EnsureShareDataset(ctx context.Context, roots []string, targetPath, backend string, quotaGB int) error {
	if err := domain.ValidateAbsPath(targetPath); err != nil {
		return err
	}
	if err := ensureInsideRoots(roots, targetPath); err != nil {
		return err
	}
	if quotaGB < 0 || quotaGB > 1_000_000 {
		return errors.New("quotaGb must be between 0 and 1000000")
	}
	switch backend {
	case "", "zfs", "btrfs":
	default:
		return fmt.Errorf("unsupported dataset backend %q (want zfs or btrfs)", backend)
	}

	if backend == "" {
		if findTool("zfs") != "" {
			if out, _, code, err := runTool(ctx, "zfs", zfsListForPath, ""); err == nil && code == 0 {
				if _, _, rerr := resolveZFSDatasetForPath(out, targetPath); !errors.Is(rerr, errNoZFSParent) {
					backend = "zfs"
				}
			}
		}
		if backend == "" && findTool("btrfs") != "" {
			if isBtrfsSubvolume(ctx, targetPath) || isBtrfsFilesystem(ctx, filepath.Dir(targetPath)) {
				backend = "btrfs"
			}
		}
		if backend == "" {
			return fmt.Errorf("no ZFS pool or Btrfs filesystem found for %s", targetPath)
		}
	}

	switch backend {
	case "zfs":
		if findTool("zfs") == "" {
			return errors.New("zfs is not installed")
		}
		lookUp := func() (string, []string, error) {
			out, stderr, code, err := runTool(ctx, "zfs", zfsListForPath, "")
			if err != nil || code != 0 {
				return "", nil, fmt.Errorf("zfs list failed: %s", toolFailure(stderr, code, err))
			}
			return resolveZFSDatasetForPath(out, targetPath)
		}
		ds, over, err := lookUp()
		if err != nil {
			return err
		}
		exists := len(over) == 0
		if !exists {
			// The new datasets are mounted over these folders; anything
			// already in them would vanish from view under the mounts.
			for i, dir := range over {
				next := ""
				if i+1 < len(over) {
					next = filepath.Base(over[i+1])
				}
				if err := refuseNonEmptyDir(dir, next); err != nil {
					return err
				}
			}
			if _, stderr, code, err := runTool(ctx, "zfs", []string{"create", "-p", ds}, ""); err != nil || code != 0 {
				return fmt.Errorf("zfs create %s: %s", ds, toolFailure(stderr, code, err))
			}
			if made, left, err := lookUp(); err != nil {
				return err
			} else if made != ds || len(left) > 0 {
				return fmt.Errorf("zfs create %s: it is not mounted at %s", ds, targetPath)
			}
		}
		if quotaGB > 0 {
			prop := fmt.Sprintf("quota=%dG", quotaGB)
			if _, stderr, code, err := runTool(ctx, "zfs", []string{"set", prop, ds}, ""); err != nil || code != 0 {
				return fmt.Errorf("zfs set %s %s: %s", prop, ds, toolFailure(stderr, code, err))
			}
		} else if exists {
			if _, stderr, code, err := runTool(ctx, "zfs", []string{"set", "quota=none", ds}, ""); err != nil || code != 0 {
				return fmt.Errorf("zfs set quota=none %s: %s", ds, toolFailure(stderr, code, err))
			}
		}
		return nil

	case "btrfs":
		if findTool("btrfs") == "" {
			return errors.New("btrfs is not installed")
		}
		real, err := RealPath(targetPath)
		if err != nil {
			return err
		}
		if !insideRealRoots(roots, real) {
			return fmt.Errorf("%s is outside allowed share roots", targetPath)
		}
		fd, err := walkDirNoFollow(filepath.Dir(real), unix.O_RDONLY, 0o755)
		if err != nil {
			return &os.PathError{Op: "mkdir", Path: filepath.Dir(targetPath), Err: err}
		}
		parent := os.NewFile(uintptr(fd), filepath.Dir(targetPath))
		defer parent.Close()
		name := filepath.Base(real)
		subvol, err := holdSubdir(parent, name)
		alreadySubvol := err == nil
		switch {
		case alreadySubvol:
			defer subvol.Close()
			if !isBtrfsSubvolume(ctx, heldArg(0), subvol) {
				return fmt.Errorf("%s already exists and is not a Btrfs subvolume", targetPath)
			}
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("%s already exists and is not a Btrfs subvolume", targetPath)
		default:
			if _, stderr, code, err := runToolHeld(ctx, "btrfs", []string{"subvolume", "create", filepath.Join(heldArg(0), name)}, "", parent); err != nil || code != 0 {
				return fmt.Errorf("btrfs subvolume create %s: %s", targetPath, toolFailure(stderr, code, err))
			}
			if quotaGB == 0 {
				return nil
			}
			if subvol, err = holdSubdir(parent, name); err != nil {
				return err
			}
			defer subvol.Close()
		}
		if quotaGB > 0 {
			// Enable Btrfs quotas on the filesystem if not already enabled.
			_, _, _, _ = runToolHeld(ctx, "btrfs", []string{"quota", "enable", heldArg(0)}, "", subvol)
			limit := fmt.Sprintf("%dG", quotaGB)
			if _, stderr, code, err := runToolHeld(ctx, "btrfs", []string{"qgroup", "limit", limit, heldArg(0)}, "", subvol); err != nil || code != 0 {
				return fmt.Errorf("btrfs qgroup limit %s %s: %s", limit, targetPath, toolFailure(stderr, code, err))
			}
		} else if alreadySubvol {
			_, stderr, code, err := runToolHeld(ctx, "btrfs", []string{"qgroup", "limit", "none", heldArg(0)}, "", subvol)
			if err != nil || (code != 0 && !strings.Contains(strings.ToLower(stderr), "not enabled")) {
				return fmt.Errorf("btrfs qgroup limit none %s: %s", targetPath, toolFailure(stderr, code, err))
			}
		}
		return nil
	}
	return nil
}

// refuseNonEmptyDir fails when dir exists and is not an empty directory.
// refuseNonEmptyDir fails when dir has anything in it but except, which may be
// empty.
func refuseNonEmptyDir(dir, except string) error {
	// A named pipe there would wait for a writer.
	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	names, err := f.Readdirnames(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if slices.ContainsFunc(names, func(name string) bool { return name != except }) {
		return fmt.Errorf("%s already contains files; a new ZFS dataset mounted there would hide them, so move them out first", dir)
	}
	return nil
}

// --- Local Snapshot File Browsing & Single-File Side-by-Side Restore ---
//
// The agent runs these as root on paths that share users can write to. A share
// user can plant .snapshots (or anything below it) as a symlink to /, or swap
// a directory for a symlink between a check and a use. Every read therefore
// goes through an os.Root opened on the snapshot and every write through an
// os.Root opened on the destination: the kernel resolves each path beneath
// that root and refuses any symlink that leads out of it.

// validateSnapshotRelPath strictly rejects absolute paths, NUL/control bytes,
// and any ".." traversal component before returning a clean POSIX relative path.
func validateSnapshotRelPath(relPath string, requireNonEmpty bool) (string, error) {
	for _, r := range relPath {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("invalid relative path: control characters not allowed")
		}
	}
	if strings.HasPrefix(relPath, "/") || strings.HasPrefix(relPath, "\\") || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("invalid relative path %q: absolute paths are not allowed", relPath)
	}
	if strings.Contains(relPath, "\\") {
		return "", fmt.Errorf("invalid relative path %q: backslashes are not allowed", relPath)
	}
	if relPath != "" {
		for _, seg := range strings.Split(relPath, "/") {
			if seg == ".." {
				return "", fmt.Errorf("invalid relative path %q: path traversal not allowed", relPath)
			}
		}
	}
	clean := path.Clean(relPath)
	if clean == "." || clean == "" {
		clean = ""
	}
	if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("invalid relative path %q: path traversal not allowed", relPath)
	}
	if requireNonEmpty && clean == "" {
		return "", errors.New("snapshot file path is required")
	}
	return clean, nil
}

// insideRealRoots reports whether realPath, already free of symlinks, lies
// strictly below one of roots. Roots are resolved too, so a root that is
// itself a symlink (/srv -> /data/srv) still matches.
func insideRealRoots(roots []string, realPath string) bool {
	for _, r := range roots {
		rc := filepath.Clean(r)
		if resolved, err := filepath.EvalSymlinks(rc); err == nil {
			rc = resolved
		}
		if realPath != rc && strings.HasPrefix(realPath, strings.TrimSuffix(rc, "/")+"/") {
			return true
		}
	}
	return false
}

// openDirInsideRoots resolves every symlink in dir, including the last
// component, requires the result to be a directory inside roots, and holds
// that directory open. The file's name is the resolved path.
func openDirInsideRoots(roots []string, dir string) (*os.File, error) {
	if err := domain.ValidateAbsPath(dir); err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", dir, err)
	}
	if !insideRealRoots(roots, real) {
		return nil, fmt.Errorf("%s is outside allowed share roots", dir)
	}
	held, err := holdDir(real, real)
	if errors.Is(err, unix.ENOTDIR) {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	return held, err
}

// openSnapshotRoot opens <sharePath>/.zfs/snapshot/<snapName> (ZFS) or
// <sharePath>/.snapshots/<snapName> (Btrfs) as an os.Root. The snapshot is
// looked up through a root on the share itself, so a planted symlink that
// points out of the share is refused rather than followed.
func openSnapshotRoot(roots []string, sharePath, snapName string) (*os.Root, error) {
	if !domain.SnapNameRe.MatchString(snapName) {
		return nil, fmt.Errorf("invalid snapshot name %q", snapName)
	}
	held, err := openDirInsideRoots(roots, sharePath)
	if err != nil {
		return nil, err
	}
	defer held.Close()
	share, err := openHeldRoot(held)
	if err != nil {
		return nil, err
	}
	defer share.Close()
	for _, rel := range []string{".zfs/snapshot/" + snapName, ".snapshots/" + snapName} {
		fi, err := share.Stat(rel)
		if err != nil || !fi.IsDir() {
			continue
		}
		snap, err := share.OpenRoot(rel)
		if err != nil {
			return nil, fmt.Errorf("open snapshot %q: %w", snapName, err)
		}
		return snap, nil
	}
	return nil, fmt.Errorf("snapshot %q not found for %s", snapName, sharePath)
}

func statOwner(fi os.FileInfo) (uid, gid int, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// ListSnapshotFiles lists files and subdirectories inside a local ZFS
// (.zfs/snapshot/<snap>) or Btrfs (<sharePath>/.snapshots/<snap>) snapshot.
// Entries whose symlinks lead out of the snapshot are left out.
func (h *LinuxHost) ListSnapshotFiles(_ context.Context, roots []string, sharePath, snapName, relPath string) ([]domain.SnapshotFile, error) {
	cleanRel, err := validateSnapshotRelPath(relPath, false)
	if err != nil {
		return nil, err
	}
	snap, err := openSnapshotRoot(roots, sharePath, snapName)
	if err != nil {
		return nil, err
	}
	defer snap.Close()

	dirName := cleanRel
	if dirName == "" {
		dirName = "."
	}
	fi, err := snap.Stat(dirName)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", cleanRel)
	}
	// Opening a named pipe would wait for a writer.
	d, err := snap.OpenFile(dirName, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	out := make([]domain.SnapshotFile, 0, len(entries))
	for _, de := range entries {
		entryRel := de.Name()
		if cleanRel != "" {
			entryRel = path.Join(cleanRel, de.Name())
		}
		// Stat through the root: a symlink that leads out of the snapshot
		// fails here and the entry is skipped.
		info, serr := snap.Stat(entryRel)
		if serr != nil {
			continue
		}
		var sz int64
		if !info.IsDir() {
			sz = info.Size()
		}
		out = append(out, domain.SnapshotFile{
			Name:      de.Name(),
			Path:      entryRel,
			IsDir:     info.IsDir(),
			SizeBytes: sz,
			ModTime:   info.ModTime().UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// RestoreSnapshotFile restores a single file or directory from a local ZFS or
// Btrfs snapshot side-by-side into a freshly created timestamped directory
// under destDir (the share itself when empty), never overwriting live files.
// Restored files keep their owner, group, mode and modification time; the new
// directory belongs to destDir's owner so share users can tidy it away.
func (h *LinuxHost) RestoreSnapshotFile(_ context.Context, roots []string, sharePath, snapName, relPath, destDir string) (string, error) {
	cleanRel, err := validateSnapshotRelPath(relPath, true)
	if err != nil {
		return "", err
	}
	if destDir == "" {
		destDir = sharePath
	}
	destHeld, err := openDirInsideRoots(roots, destDir)
	if err != nil {
		return "", err
	}
	defer destHeld.Close()
	snap, err := openSnapshotRoot(roots, sharePath, snapName)
	if err != nil {
		return "", err
	}
	defer snap.Close()
	srcInfo, err := snap.Stat(cleanRel)
	if err != nil {
		return "", err
	}
	if !srcInfo.Mode().IsRegular() && !srcInfo.IsDir() {
		return "", fmt.Errorf("cannot restore special file %q", cleanRel)
	}

	dest, err := openHeldRoot(destHeld)
	if err != nil {
		return "", err
	}
	defer dest.Close()
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	dirName := "diskyard-snap-restore-" + time.Now().UTC().Format(domain.SnapTimeLayout) + "-" + hex.EncodeToString(rnd[:])
	if err := dest.Mkdir(dirName, 0o700); err != nil {
		return "", err
	}
	cleanup := func() { _ = dest.RemoveAll(dirName) }
	outHeld, err := holdSubdir(destHeld, dirName)
	if err != nil {
		cleanup()
		return "", err
	}
	defer outHeld.Close()
	out, err := openHeldRoot(outHeld)
	if err != nil {
		cleanup()
		return "", err
	}
	defer out.Close()

	base := path.Base(cleanRel)
	if srcInfo.IsDir() {
		err = copyTreeBetweenRoots(snap, cleanRel, out, base)
	} else {
		err = copyFileBetweenRoots(snap, cleanRel, out, base)
	}
	if err == nil {
		// The restore directory takes the owner of the directory it sits in.
		var destInfo os.FileInfo
		if destInfo, err = dest.Stat("."); err == nil {
			err = setDirAttrs(out, ".", 0o755, destInfo, false)
		}
	}
	if err != nil {
		cleanup()
		return "", err
	}
	return filepath.Join(outHeld.Name(), base), nil
}

// copyFileBetweenRoots copies the regular file srcName in src to the new file
// dstName in dst. The source is opened non-blocking and checked on the open
// descriptor, so a FIFO or device swapped in after the Stat is refused
// instead of hanging the agent or reading a device.
func copyFileBetweenRoots(src *os.Root, srcName string, dst *os.Root, dstName string) error {
	in, err := src.OpenFile(srcName, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("cannot restore special file %q", srcName)
	}
	out, err := dst.OpenFile(dstName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := applyAttrs(out, fi.Mode().Perm(), fi, true); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// applyAttrs sets owner, mode and times on an open file. Chown is best
// effort: it only succeeds as root, which is how the agent runs.
func applyAttrs(f *os.File, perm os.FileMode, from os.FileInfo, keepTimes bool) error {
	if uid, gid, ok := statOwner(from); ok {
		_ = f.Chown(uid, gid)
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if keepTimes {
		mt := unix.NsecToTimeval(from.ModTime().UnixNano())
		_ = unix.Futimes(int(f.Fd()), []unix.Timeval{mt, mt})
	}
	return nil
}

func setDirAttrs(r *os.Root, name string, perm os.FileMode, from os.FileInfo, keepTimes bool) error {
	d, err := r.Open(name)
	if err != nil {
		return err
	}
	defer d.Close()
	return applyAttrs(d, perm, from, keepTimes)
}

// copyTreeBetweenRoots copies the directory srcDir in src to dstDir in dst.
// Symlinks and special files are skipped. Directories are created private
// and given their real mode last, so a read-only directory in the snapshot
// can still be filled.
func copyTreeBetweenRoots(src *os.Root, srcDir string, dst *os.Root, dstDir string) error {
	type dirAttr struct {
		name string
		info os.FileInfo
	}
	var dirs []dirAttr
	err := fs.WalkDir(src.FS(), srcDir, func(cur string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(cur, srcDir), "/")
		target := dstDir
		if rel != "" {
			target = path.Join(dstDir, rel)
		}
		switch {
		case d.IsDir():
			info, err := d.Info()
			if err != nil {
				return err
			}
			if err := dst.Mkdir(target, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirAttr{name: target, info: info})
			return nil
		case d.Type().IsRegular():
			return copyFileBetweenRoots(src, cur, dst, target)
		default:
			// Symlinks, sockets, FIFOs and devices are not restored.
			return nil
		}
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		perm := dirs[i].info.Mode().Perm()
		if perm&0o700 == 0 {
			perm |= 0o700
		}
		if err := setDirAttrs(dst, dirs[i].name, perm, dirs[i].info, true); err != nil {
			return err
		}
	}
	return nil
}

// --- Filesystem vs. Share Permission Conflict Warnings ---

// CheckSharePermConflicts inspects the real directory mode, owner, group, and
// POSIX ACLs of sh.Path and returns warnings when SMB or NFS configuration
// grants access that the underlying Linux filesystem will deny.
func (h *LinuxHost) CheckSharePermConflicts(ctx context.Context, roots []string, sh domain.Share) ([]domain.PermissionWarning, error) {
	if err := domain.ValidateAbsPath(sh.Path); err != nil {
		return nil, err
	}
	if err := ensureInsideRoots(roots, sh.Path); err != nil {
		return nil, err
	}
	fp, err := h.GetFolderPerms(ctx, roots, sh.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []domain.PermissionWarning{{
				Share:    sh.Name,
				Path:     sh.Path,
				Severity: "error",
				Message:  fmt.Sprintf("Share directory %s does not exist on disk", sh.Path),
			}}, nil
		}
		return nil, err
	}
	return evaluateSharePermConflicts(sh, fp, readUserGroups()), nil
}

// readUserGroups maps username -> set of group names (primary + supplementary)
// from /etc/passwd and /etc/group.
func readUserGroups() map[string]map[string]bool {
	gidToName := invertMap(readGroupGIDs())
	out := make(map[string]map[string]bool)
	add := func(user, group string) {
		if user == "" || group == "" {
			return
		}
		if out[user] == nil {
			out[user] = make(map[string]bool)
		}
		out[user][group] = true
	}

	if f, err := os.Open("/etc/passwd"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			p := strings.Split(sc.Text(), ":")
			if len(p) >= 4 {
				if gid, err := strconv.Atoi(p[3]); err == nil {
					if gname, ok := gidToName[gid]; ok {
						add(p[0], gname)
					}
				}
			}
		}
		_ = f.Close()
	}

	if f, err := os.Open("/etc/group"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			p := strings.Split(sc.Text(), ":")
			if len(p) >= 4 && p[3] != "" {
				for _, member := range strings.Split(p[3], ",") {
					add(strings.TrimSpace(member), p[0])
				}
			}
		}
		_ = f.Close()
	}
	return out
}

// evaluateSharePermConflicts compares a share's SMB and NFS access policy
// against folder ownership, mode bits, and POSIX ACLs.
func evaluateSharePermConflicts(sh domain.Share, fp domain.FolderPerms, userGroups map[string]map[string]bool) []domain.PermissionWarning {
	warnings := make([]domain.PermissionWarning, 0)

	parsedMode, err := strconv.ParseUint(fp.Mode, 8, 32)
	if err != nil {
		return warnings
	}
	ownerBits := uint16((parsedMode >> 6) & 7)
	groupBits := uint16((parsedMode >> 3) & 7)
	otherBits := uint16(parsedMode & 7)
	// With named entries the mask limits the owning group and every named
	// entry (acl(5)); fp.Mode holds the group's own bits.
	mask := uint16(7)
	if fp.Mask != "" {
		if m, err := domain.ParseACLPerm(fp.Mask); err == nil {
			mask = m
		}
	}
	groupBits &= mask

	userACL := make(map[string]uint16)
	groupACL := make(map[string]uint16)
	for _, entry := range fp.ACL {
		bits, perr := domain.ParseACLPerm(entry.Perm)
		if perr != nil {
			continue
		}
		bits &= mask
		switch entry.Kind {
		case "user":
			userACL[entry.Name] = bits
		case "group":
			groupACL[entry.Name] = bits
		}
	}

	effectivePerm := func(user string) uint16 {
		if user == "root" {
			return 7
		}
		if user == fp.Owner {
			return ownerBits
		}
		if p, ok := userACL[user]; ok {
			return p
		}
		groups := userGroups[user]
		matched := false
		var best uint16
		if groups[fp.Group] {
			matched = true
			best |= groupBits
		}
		for g, p := range groupACL {
			if groups[g] {
				matched = true
				best |= p
			}
		}
		if matched {
			return best
		}
		return otherBits
	}

	effectiveGuestPerm := func() uint16 {
		if sh.SMB.ForceUser != "" {
			return effectivePerm(sh.SMB.ForceUser)
		}
		if sh.SMB.ForceGroup != "" {
			if sh.SMB.ForceGroup == fp.Group {
				return groupBits
			}
			if p, ok := groupACL[sh.SMB.ForceGroup]; ok {
				return p
			}
		}
		return otherBits
	}

	effectiveSMBUserPerm := func(user string) uint16 {
		if sh.SMB.ForceUser != "" {
			return effectivePerm(sh.SMB.ForceUser)
		}
		p := effectivePerm(user)
		if sh.SMB.ForceGroup != "" {
			if sh.SMB.ForceGroup == fp.Group {
				p |= groupBits
			} else if gp, ok := groupACL[sh.SMB.ForceGroup]; ok {
				p |= gp
			}
		}
		return p
	}

	addWarn := func(severity, msg string) {
		warnings = append(warnings, domain.PermissionWarning{
			Share:    sh.Name,
			Path:     sh.Path,
			Severity: severity,
			Message:  msg,
		})
	}

	if sh.SMB.Enabled {
		switch sh.SMB.Access {
		case domain.AccessPublic:
			p := effectiveGuestPerm()
			if p&5 != 5 {
				addWarn("warning", fmt.Sprintf("SMB share is public (guest read-write), but %s (mode %s, owner %s:%s) is not readable/traversable by guest/other users", sh.Path, fp.Mode, fp.Owner, fp.Group))
			} else if p&2 == 0 {
				addWarn("warning", fmt.Sprintf("SMB share is public (guest read-write), but %s (mode %s, owner %s:%s) is read-only for guest/other users", sh.Path, fp.Mode, fp.Owner, fp.Group))
			}
		case domain.AccessReadOnly:
			p := effectiveGuestPerm()
			if p&5 != 5 {
				addWarn("warning", fmt.Sprintf("SMB share is guest read-only, but %s (mode %s, owner %s:%s) is not readable/traversable by guest/other users", sh.Path, fp.Mode, fp.Owner, fp.Group))
			}
		case domain.AccessSecure:
			if gp := effectiveGuestPerm(); gp&5 != 5 {
				addWarn("warning", fmt.Sprintf("SMB share allows guest read-only browsing (secure), but %s (mode %s, owner %s:%s) is not readable/traversable by guest/other users", sh.Path, fp.Mode, fp.Owner, fp.Group))
			}
			users := make([]string, 0, len(sh.SMB.Users))
			for u := range sh.SMB.Users {
				users = append(users, u)
			}
			sort.Strings(users)
			for _, u := range users {
				if sh.SMB.Users[u] != domain.PermRW {
					continue
				}
				p := effectiveSMBUserPerm(u)
				if p&5 != 5 {
					addWarn("warning", fmt.Sprintf("SMB grants user %q read-write access, but %s (mode %s, owner %s:%s) is not accessible to %q", u, sh.Path, fp.Mode, fp.Owner, fp.Group, u))
				} else if p&2 == 0 {
					addWarn("warning", fmt.Sprintf("SMB grants user %q read-write access, but filesystem permissions on %s (mode %s, owner %s:%s) are read-only for %q", u, sh.Path, fp.Mode, fp.Owner, fp.Group, u))
				}
			}
		case domain.AccessPrivate:
			users := make([]string, 0, len(sh.SMB.Users))
			for u := range sh.SMB.Users {
				users = append(users, u)
			}
			sort.Strings(users)
			for _, u := range users {
				want := sh.SMB.Users[u]
				p := effectiveSMBUserPerm(u)
				if want == domain.PermRW {
					if p&5 != 5 {
						addWarn("warning", fmt.Sprintf("SMB grants user %q read-write access, but %s (mode %s, owner %s:%s) is not accessible to %q", u, sh.Path, fp.Mode, fp.Owner, fp.Group, u))
					} else if p&2 == 0 {
						addWarn("warning", fmt.Sprintf("SMB grants user %q read-write access, but filesystem permissions on %s (mode %s, owner %s:%s) are read-only for %q", u, sh.Path, fp.Mode, fp.Owner, fp.Group, u))
					}
				} else if want == domain.PermRO {
					if p&5 != 5 {
						addWarn("warning", fmt.Sprintf("SMB grants user %q read-only access, but %s (mode %s, owner %s:%s) is not readable/accessible to %q", u, sh.Path, fp.Mode, fp.Owner, fp.Group, u))
					}
				}
			}
		}
	}

	if sh.NFS.Enabled {
		for _, cl := range sh.NFS.Clients {
			if cl.Squash != domain.SquashAll {
				continue
			}
			// If anonUid/anonGid aren't customized, all_squash maps to nobody (other bits).
			if cl.AnonUID != nil || cl.AnonGID != nil {
				continue
			}
			if !cl.ReadOnly && (otherBits&7 != 7) {
				addWarn("warning", fmt.Sprintf("NFS client %s uses all_squash with read-write access, but %s (mode %s) does not grant rwx to other/anonymous users", cl.Host, sh.Path, fp.Mode))
			} else if cl.ReadOnly && (otherBits&5 != 5) {
				addWarn("warning", fmt.Sprintf("NFS client %s uses all_squash with read-only access, but %s (mode %s) is not readable/traversable by other/anonymous users", cl.Host, sh.Path, fp.Mode))
			}
		}
	}

	return warnings
}
