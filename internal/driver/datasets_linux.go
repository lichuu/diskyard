package driver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// --- Share Datasets & Per-Share Quotas (ZFS & Btrfs) ---

// resolveZFSDatasetForPath inspects `zfs list -Ho name,mountpoint` output to
// determine either the exact ZFS dataset mounted at targetPath (exists=true)
// or the child dataset name to create under the nearest ancestor dataset
// mountpoint (exists=false).
func resolveZFSDatasetForPath(zfsListOut, targetPath string) (dataset string, exists bool, err error) {
	clean := filepath.Clean(targetPath)
	var bestDS, bestMP string
	for _, rawLine := range strings.Split(strings.TrimSpace(zfsListOut), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 2 {
			continue
		}
		ds := strings.TrimSpace(f[0])
		mp := strings.TrimSpace(f[1])
		if ds == "" || mp == "" || mp == "none" || mp == "legacy" || mp == "-" || !filepath.IsAbs(mp) {
			continue
		}
		mpClean := filepath.Clean(mp)
		if mpClean == clean {
			if err := ValidateZFSDataset(ds); err != nil {
				return "", false, err
			}
			return ds, true, nil
		}
		if mpClean != "/" && strings.HasPrefix(clean, mpClean+"/") {
			if len(mpClean) > len(bestMP) {
				bestMP = mpClean
				bestDS = ds
			}
		}
	}
	if bestDS == "" {
		return "", false, fmt.Errorf("no parent ZFS dataset mounted above %s", clean)
	}
	rel := strings.TrimPrefix(clean, bestMP+"/")
	cand := bestDS + "/" + filepath.ToSlash(rel)
	if err := ValidateZFSDataset(cand); err != nil {
		return "", false, fmt.Errorf("derived ZFS dataset %q is invalid: %w", cand, err)
	}
	return cand, false, nil
}

func isBtrfsSubvolume(ctx context.Context, dir string) bool {
	if findTool("btrfs") == "" {
		return false
	}
	_, _, code, err := runTool(ctx, "btrfs", []string{"subvolume", "show", dir}, "")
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
			if out, _, code, err := runTool(ctx, "zfs", []string{"list", "-Ho", "name,mountpoint"}, ""); err == nil && code == 0 {
				if ds, _, rerr := resolveZFSDatasetForPath(out, targetPath); rerr == nil && ds != "" {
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
		out, stderr, code, err := runTool(ctx, "zfs", []string{"list", "-Ho", "name,mountpoint"}, "")
		if err != nil || code != 0 {
			return fmt.Errorf("zfs list failed: %s %v", strings.TrimSpace(stderr), err)
		}
		ds, exists, err := resolveZFSDatasetForPath(out, targetPath)
		if err != nil {
			return err
		}
		if !exists {
			if _, stderr, code, err := runTool(ctx, "zfs", []string{"create", "-p", ds}, ""); err != nil || code != 0 {
				return fmt.Errorf("zfs create %s: %s %v", ds, strings.TrimSpace(stderr), err)
			}
		}
		if quotaGB > 0 {
			prop := fmt.Sprintf("quota=%dG", quotaGB)
			if _, stderr, code, err := runTool(ctx, "zfs", []string{"set", prop, ds}, ""); err != nil || code != 0 {
				return fmt.Errorf("zfs set %s %s: %s %v", prop, ds, strings.TrimSpace(stderr), err)
			}
		} else if exists {
			if _, stderr, code, err := runTool(ctx, "zfs", []string{"set", "quota=none", ds}, ""); err != nil || code != 0 {
				return fmt.Errorf("zfs set quota=none %s: %s %v", ds, strings.TrimSpace(stderr), err)
			}
		}
		return nil

	case "btrfs":
		if findTool("btrfs") == "" {
			return errors.New("btrfs is not installed")
		}
		alreadySubvol := isBtrfsSubvolume(ctx, targetPath)
		if !alreadySubvol {
			if _, err := os.Lstat(targetPath); err == nil {
				return fmt.Errorf("%s already exists and is not a Btrfs subvolume", targetPath)
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
				return err
			}
			if _, stderr, code, err := runTool(ctx, "btrfs", []string{"subvolume", "create", targetPath}, ""); err != nil || code != 0 {
				return fmt.Errorf("btrfs subvolume create %s: %s %v", targetPath, strings.TrimSpace(stderr), err)
			}
		}
		if quotaGB > 0 {
			// Enable Btrfs quotas on the filesystem if not already enabled.
			_, _, _, _ = runTool(ctx, "btrfs", []string{"quota", "enable", targetPath}, "")
			limit := fmt.Sprintf("%dG", quotaGB)
			if _, stderr, code, err := runTool(ctx, "btrfs", []string{"qgroup", "limit", limit, targetPath}, ""); err != nil || code != 0 {
				return fmt.Errorf("btrfs qgroup limit %s %s: %s %v", limit, targetPath, strings.TrimSpace(stderr), err)
			}
		} else if alreadySubvol {
			_, stderr, code, err := runTool(ctx, "btrfs", []string{"qgroup", "limit", "none", targetPath}, "")
			if err != nil || (code != 0 && !strings.Contains(strings.ToLower(stderr), "not enabled")) {
				return fmt.Errorf("btrfs qgroup limit none %s: %s %v", targetPath, strings.TrimSpace(stderr), err)
			}
		}
		return nil
	}
	return nil
}

// --- Local Snapshot File Browsing & Single-File Side-by-Side Restore ---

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

func isWithinDir(baseReal, targetReal string) bool {
	if targetReal == baseReal {
		return true
	}
	prefix := baseReal
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(targetReal, prefix)
}

// resolveSnapshotRoot locates the snapshot directory under either
// <sharePath>/.zfs/snapshot/<snapName> or <sharePath>/.snapshots/<snapName>
// and returns its symlink-resolved real path.
func resolveSnapshotRoot(sharePath, snapName string) (string, error) {
	if err := domain.ValidateAbsPath(sharePath); err != nil {
		return "", err
	}
	if !domain.SnapNameRe.MatchString(snapName) {
		return "", fmt.Errorf("invalid snapshot name %q", snapName)
	}
	candidates := []string{
		filepath.Join(sharePath, ".zfs", "snapshot", snapName),
		filepath.Join(sharePath, ".snapshots", snapName),
	}
	for _, cand := range candidates {
		fi, err := os.Stat(cand)
		if err == nil && fi.IsDir() {
			realRoot, err := filepath.EvalSymlinks(cand)
			if err != nil {
				return "", fmt.Errorf("resolve snapshot root: %w", err)
			}
			return realRoot, nil
		}
	}
	return "", fmt.Errorf("snapshot %q not found for %s", snapName, sharePath)
}

func resolveInsideSnapshot(snapRootReal, cleanRel string) (string, error) {
	if cleanRel == "" {
		return snapRootReal, nil
	}
	cand := filepath.Join(snapRootReal, filepath.FromSlash(cleanRel))
	realPath, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return "", err
	}
	if !isWithinDir(snapRootReal, realPath) {
		return "", fmt.Errorf("path %q escapes snapshot root", cleanRel)
	}
	return realPath, nil
}

// ListSnapshotFiles lists files and subdirectories inside a local ZFS
// (.zfs/snapshot/<snap>) or Btrfs (<sharePath>/.snapshots/<snap>) snapshot,
// strictly blocking "..", absolute paths, and symlink escapes.
func (h *LinuxHost) ListSnapshotFiles(_ context.Context, sharePath, snapName, relPath string) ([]domain.SnapshotFile, error) {
	cleanRel, err := validateSnapshotRelPath(relPath, false)
	if err != nil {
		return nil, err
	}
	snapRootReal, err := resolveSnapshotRoot(sharePath, snapName)
	if err != nil {
		return nil, err
	}
	targetReal, err := resolveInsideSnapshot(snapRootReal, cleanRel)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(targetReal)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", cleanRel)
	}
	entries, err := os.ReadDir(targetReal)
	if err != nil {
		return nil, err
	}

	out := make([]domain.SnapshotFile, 0, len(entries))
	for _, de := range entries {
		entryPath := filepath.Join(targetReal, de.Name())
		// Never expose symlinks that resolve outside the snapshot root.
		if de.Type()&os.ModeSymlink != 0 {
			resolved, rerr := filepath.EvalSymlinks(entryPath)
			if rerr != nil || !isWithinDir(snapRootReal, resolved) {
				continue
			}
		}
		info, serr := os.Stat(entryPath)
		if serr != nil {
			continue
		}
		entryRel := de.Name()
		if cleanRel != "" {
			entryRel = path.Join(cleanRel, de.Name())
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
// under destDir, never overwriting live files.
func (h *LinuxHost) RestoreSnapshotFile(_ context.Context, sharePath, snapName, relPath, destDir string) (string, error) {
	cleanRel, err := validateSnapshotRelPath(relPath, true)
	if err != nil {
		return "", err
	}
	if destDir == "" {
		destDir = sharePath
	}
	if err := domain.ValidateAbsPath(destDir); err != nil {
		return "", err
	}
	snapRootReal, err := resolveSnapshotRoot(sharePath, snapName)
	if err != nil {
		return "", err
	}
	srcReal, err := resolveInsideSnapshot(snapRootReal, cleanRel)
	if err != nil {
		return "", err
	}
	if srcReal == snapRootReal {
		return "", errors.New("cannot restore snapshot root directly; specify a file or subdirectory")
	}
	srcInfo, err := os.Stat(srcReal)
	if err != nil {
		return "", err
	}
	if !srcInfo.Mode().IsRegular() && !srcInfo.IsDir() {
		return "", fmt.Errorf("cannot restore special file %q", cleanRel)
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	destDirReal, err := filepath.EvalSymlinks(destDir)
	if err != nil {
		return "", fmt.Errorf("resolve destination dir: %w", err)
	}
	safeDir, err := os.MkdirTemp(destDirReal, "diskyard-snap-restore-"+time.Now().UTC().Format("20060102-150405")+"-")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(safeDir, 0o755); err != nil {
		_ = os.RemoveAll(safeDir)
		return "", err
	}
	restoredPath := filepath.Join(safeDir, filepath.Base(srcReal))
	if !isWithinDir(safeDir, restoredPath) || restoredPath == safeDir {
		_ = os.RemoveAll(safeDir)
		return "", errors.New("invalid restore target filename")
	}

	if srcInfo.IsDir() {
		err = copyDirSafe(srcReal, restoredPath, snapRootReal)
	} else {
		err = copyFileSafe(srcReal, restoredPath, srcInfo)
	}
	if err != nil {
		_ = os.RemoveAll(safeDir)
		return "", err
	}
	return restoredPath, nil
}

func copyFileSafe(src, dst string, srcInfo os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	perm := srcInfo.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chtimes(dst, time.Now(), srcInfo.ModTime())
	return nil
}

func copyDirSafe(srcDir, dstDir, snapRootReal string) error {
	return filepath.WalkDir(srcDir, func(cur string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		// Never follow symlinks when restoring a directory tree.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcDir, cur)
		if err != nil {
			return err
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return errors.New("path escaped source directory during restore")
		}
		realCur, err := filepath.EvalSymlinks(cur)
		if err != nil || !isWithinDir(snapRootReal, realCur) {
			return nil
		}
		target := dstDir
		if rel != "." {
			target = filepath.Join(dstDir, rel)
		}
		if !isWithinDir(dstDir, target) {
			return errors.New("path escaped destination directory during restore")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			perm := info.Mode().Perm()
			if perm&0o700 == 0 {
				perm |= 0o755
			}
			return os.MkdirAll(target, perm)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFileSafe(cur, target, info)
	})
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

	userACL := make(map[string]uint16)
	groupACL := make(map[string]uint16)
	for _, entry := range fp.ACL {
		bits, perr := parsePermStrict(entry.Perm)
		if perr != nil {
			continue
		}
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
