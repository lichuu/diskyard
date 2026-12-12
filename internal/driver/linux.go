package driver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/render"
	"golang.org/x/sys/unix"
)

// Fixed system tool directories and strict allowlist — never uses shell or $PATH.
var toolDirs = []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"}

var allowedTools = map[string]bool{
	"testparm": true, "smbcontrol": true, "pdbedit": true, "smbpasswd": true,
	"exportfs": true, "useradd": true, "userdel": true, "systemctl": true,
	"lsblk": true, "smartctl": true, "zpool": true, "zfs": true,
	"btrfs": true, "mkfs.btrfs": true, "wipefs": true,
	"vgs": true, "pvs": true, "lvs": true,
}

const managedUserComment = "diskyard share user"

// LinuxHost executes privileged operations inside diskyardd (root host agent).
type LinuxHost struct {
	mu    sync.Mutex
	plans map[string]domain.StoragePlan
}

func NewLinux() *LinuxHost {
	return &LinuxHost{plans: make(map[string]domain.StoragePlan)}
}

func findTool(name string) string {
	if !allowedTools[name] {
		return ""
	}
	for _, dir := range toolDirs {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func runTool(ctx context.Context, tool string, args []string, stdin string) (string, string, int, error) {
	p := findTool(tool)
	if p == "" {
		return "", "", -1, fmt.Errorf("%s is not installed", tool)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
		err = nil
	}
	return out.String(), errb.String(), code, err
}

// runLongTool runs an allowlisted system tool without a hardcoded 30s timeout
// (bounded solely by ctx) for long-running storage operations such as btrfs
// scrub/replace, snapraid diff/sync/scrub, and pool creation. When logOut is
// non-nil, stdout and stderr are streamed live in addition to being captured.
func runLongTool(ctx context.Context, tool string, args []string, logOut io.Writer) (string, string, int, error) {
	p := findTool(tool)
	if p == "" {
		return "", "", -1, fmt.Errorf("%s is not installed", tool)
	}
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	var out, errb bytes.Buffer
	if logOut != nil {
		cmd.Stdout = io.MultiWriter(&out, logOut)
		cmd.Stderr = io.MultiWriter(&errb, logOut)
	} else {
		cmd.Stdout, cmd.Stderr = &out, &errb
	}
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
		err = nil
	}
	return out.String(), errb.String(), code, err
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".diskyard-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// --- Status & Apply ---

func (h *LinuxHost) Status(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.HostStatus, error) {
	hostname, _ := os.Hostname()
	smb := checkService(ctx, "smbd", "smb")
	nfs := checkService(ctx, "nfs-server", "nfs-kernel-server")
	incActive := false
	if raw, err := os.ReadFile(cfg.SambaMain); err == nil {
		incActive = strings.Contains(string(raw), "include = "+cfg.SambaInclude)
	}
	inSync := generatedFileIs(cfg.SambaInclude, render.Samba(shares), render.Samba(nil)) &&
		generatedFileIs(cfg.NFSExports, render.Exports(shares), render.Exports(nil))
	return domain.HostStatus{
		Hostname:      hostname,
		Mode:          "linux",
		SMB:           smb,
		NFS:           nfs,
		IncludeActive: incActive,
		InSync:        inSync,
		Warnings:      []string{},
	}, nil
}

// generatedFileIs reports whether one of Diskyard's generated files on the
// host holds what the database would write. A file that does not exist serves
// nothing, so it stands for the file with no shares in it (empty): ApplyShares
// does not create a file it has nothing to put in.
func generatedFileIs(path, want, empty string) bool {
	got, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return want == empty
	}
	return err == nil && string(got) == want
}

func checkService(ctx context.Context, names ...string) domain.ServiceStatus {
	for _, n := range names {
		out, _, code, err := runTool(ctx, "systemctl", []string{"is-active", n}, "")
		if err == nil && code == 0 {
			return domain.ServiceStatus{Name: n, Installed: true, Active: true}
		}
		if strings.TrimSpace(out) == "inactive" || strings.TrimSpace(out) == "failed" {
			return domain.ServiceStatus{Name: n, Installed: true, Active: false, Message: strings.TrimSpace(out)}
		}
	}
	return domain.ServiceStatus{Name: names[0], Installed: false, Active: false}
}

func (h *LinuxHost) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	if err := checkSharesOnHost(shares, linuxShareFacts(ctx, cfg.ShareRoots)); err != nil {
		return domain.ApplyResult{}, err
	}
	smbText := render.Samba(shares)
	nfsText := render.Exports(shares)
	warnings := []string{}

	// 1. Pre-validate Samba with testparm before touching any live config.
	if hasSMB(shares) || fileExists(cfg.SambaInclude) {
		tmpSMB := cfg.SambaInclude + ".new"
		if err := writeAtomic(tmpSMB, []byte(smbText), 0o644); err != nil {
			return domain.ApplyResult{}, fmt.Errorf("stage samba config: %w", err)
		}
		defer func() { _ = os.Remove(tmpSMB) }()
		if findTool("testparm") != "" {
			_, stderr, code, err := runTool(ctx, "testparm", []string{"-s", tmpSMB}, "")
			if err != nil {
				return domain.ApplyResult{}, fmt.Errorf("testparm: %w", err)
			}
			if code != 0 {
				return domain.ApplyResult{}, fmt.Errorf("Samba rejected config: %s", strings.TrimSpace(stderr))
			}
		}
		// 2. Apply NFS exports with clean single-step rollback if rejected.
		if err := h.applyNFS(ctx, cfg.NFSExports, nfsText, hasNFS(shares)); err != nil {
			return domain.ApplyResult{}, err
		}
		// 3. Commit staged Samba include & reload.
		if err := os.Rename(tmpSMB, cfg.SambaInclude); err != nil {
			return domain.ApplyResult{}, err
		}
		if findTool("smbcontrol") != "" {
			if _, stderr, code, err := runTool(ctx, "smbcontrol", []string{"all", "reload-config"}, ""); err != nil || code != 0 {
				warnings = append(warnings, "Samba config saved, reload warning: "+strings.TrimSpace(stderr))
			}
		}
	} else if hasNFS(shares) || fileExists(cfg.NFSExports) {
		if err := h.applyNFS(ctx, cfg.NFSExports, nfsText, hasNFS(shares)); err != nil {
			return domain.ApplyResult{}, err
		}
	}

	return domain.ApplyResult{Applied: true, Warnings: warnings, SMBText: smbText, NFSText: nfsText}, nil
}

func (h *LinuxHost) applyNFS(ctx context.Context, path, content string, active bool) error {
	if !active && !fileExists(path) {
		return nil
	}
	prev, hadPrev := readFileIfExists(path)
	if err := writeAtomic(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write exports: %w", err)
	}
	if findTool("exportfs") == "" {
		return nil
	}
	_, stderr, code, err := runTool(ctx, "exportfs", []string{"-ra"}, "")
	if err == nil && code == 0 {
		return nil
	}
	// Rollback cleanly
	if hadPrev {
		_ = writeAtomic(path, prev, 0o644)
	} else {
		_ = os.Remove(path)
	}
	_, _, _, _ = runTool(ctx, "exportfs", []string{"-ra"}, "")
	if err != nil {
		return fmt.Errorf("exportfs failed: %w", err)
	}
	return fmt.Errorf("NFS exportfs rejected config (rolled back): %s", strings.TrimSpace(stderr))
}

func (h *LinuxHost) SetupSambaInclude(_ context.Context, cfg domain.SystemConfig) error {
	line := "include = " + cfg.SambaInclude + "\n"
	raw, err := os.ReadFile(cfg.SambaMain)
	if errors.Is(err, os.ErrNotExist) {
		minimal := "[global]\n    server role = standalone server\n    map to guest = Bad User\n    " + line
		return writeAtomic(cfg.SambaMain, []byte(minimal), 0o644)
	}
	if err != nil {
		return err
	}
	if strings.Contains(string(raw), "include = "+cfg.SambaInclude) {
		return nil
	}
	if !strings.HasSuffix(string(raw), "\n") {
		raw = append(raw, '\n')
	}
	raw = append(raw, []byte("\n# Added by diskyard setup\n"+line)...)
	return writeAtomic(cfg.SambaMain, raw, 0o644)
}

// --- Users (reads /etc/passwd once instead of N+1 getent forks) ---

func (h *LinuxHost) ListUsers(ctx context.Context) ([]domain.ShareUser, error) {
	if findTool("pdbedit") == "" {
		return []domain.ShareUser{}, nil
	}
	stdout, stderr, code, err := runTool(ctx, "pdbedit", []string{"-L"}, "")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("pdbedit -L: %s", strings.TrimSpace(stderr))
	}
	comments := readPasswdComments()
	out := make([]domain.ShareUser, 0)
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) < 2 || strings.HasSuffix(parts[0], "$") {
			continue
		}
		uid, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		out = append(out, domain.ShareUser{
			Name:    parts[0],
			UID:     uid,
			Managed: comments[parts[0]] == managedUserComment,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (h *LinuxHost) CreateUser(ctx context.Context, name, password string) error {
	if !domain.UserNameRe.MatchString(name) {
		return fmt.Errorf("invalid username %q", name)
	}
	if err := domain.ValidatePassword(password); err != nil {
		return err
	}
	if _, exists := readPasswdUIDs()[name]; !exists {
		_, stderr, code, err := runTool(ctx, "useradd", []string{"--no-create-home", "--shell", "/usr/sbin/nologin", "--comment", managedUserComment, "--", name}, "")
		if err != nil || code != 0 {
			return fmt.Errorf("useradd %s: %s %v", name, strings.TrimSpace(stderr), err)
		}
	}
	_, stderr, code, err := runTool(ctx, "smbpasswd", []string{"-s", "-a", name}, password+"\n"+password+"\n")
	if err != nil || code != 0 {
		return fmt.Errorf("smbpasswd -a %s: %s %v", name, strings.TrimSpace(stderr), err)
	}
	return nil
}

func (h *LinuxHost) SetUserPassword(ctx context.Context, name, password string) error {
	if !domain.UserNameRe.MatchString(name) {
		return fmt.Errorf("invalid username %q", name)
	}
	if err := domain.ValidatePassword(password); err != nil {
		return err
	}
	_, stderr, code, err := runTool(ctx, "smbpasswd", []string{"-s", name}, password+"\n"+password+"\n")
	if err != nil || code != 0 {
		return fmt.Errorf("smbpasswd %s: %s %v", name, strings.TrimSpace(stderr), err)
	}
	return nil
}

func (h *LinuxHost) DeleteUser(ctx context.Context, name string) error {
	if !domain.UserNameRe.MatchString(name) {
		return fmt.Errorf("invalid username %q", name)
	}
	_, stderr, code, err := runTool(ctx, "smbpasswd", []string{"-x", name}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("smbpasswd -x %s: %s %v", name, strings.TrimSpace(stderr), err)
	}
	if readPasswdComments()[name] == managedUserComment {
		_, _, _, _ = runTool(ctx, "userdel", []string{"--", name}, "")
	}
	return nil
}

// --- Folders & TOCTOU-free POSIX ACLs using x/sys/unix ---

func (h *LinuxHost) ListFolders(_ context.Context, roots []string, path string) ([]domain.FolderEntry, error) {
	uids := invertMap(readPasswdUIDs())
	gids := invertMap(readGroupGIDs())
	targets := roots
	if path != "" {
		if err := ensureInsideOrEqualRoots(roots, path); err != nil {
			return nil, err
		}
		targets = []string{path}
	}
	out := make([]domain.FolderEntry, 0)
	for _, base := range targets {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, de := range entries {
			if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
				continue
			}
			full := filepath.Join(base, de.Name())
			var st unix.Stat_t
			if err := unix.Lstat(full, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
				continue
			}
			out = append(out, domain.FolderEntry{
				Name:    de.Name(),
				Path:    full,
				Owner:   nameOrID(uids, int(st.Uid)),
				Group:   nameOrID(gids, int(st.Gid)),
				Mode:    fmt.Sprintf("%04o", st.Mode&0o7777),
				HasACLs: hasACLXattr(full),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (h *LinuxHost) CreateFolder(_ context.Context, roots []string, path, owner, group, mode string) error {
	if err := ensureInsideRoots(roots, path); err != nil {
		return err
	}
	uid, gid, m, err := resolveNewFolder(readPasswdUIDs(), readGroupGIDs(), owner, group, mode)
	if err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	fd, err := openDirNoFollow(path)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Fchown(fd, uid, gid); err != nil {
		return err
	}
	return unix.Fchmod(fd, m)
}

// resolveNewFolder checks a new folder's owner, group and mode before it is
// made: an owner or group that does not exist is refused, not ignored. The
// defaults are root, the group users and 2775, as in the mock.
func resolveNewFolder(uids, gids map[string]int, owner, group, mode string) (int, int, uint32, error) {
	if owner == "" {
		owner = "root"
	}
	if group == "" {
		group = "users"
	}
	if mode == "" {
		mode = "2775"
	}
	m, err := domain.ParseFolderMode(mode)
	if err != nil {
		return 0, 0, 0, err
	}
	uid, ok := uids[owner]
	if !ok {
		return 0, 0, 0, fmt.Errorf("unknown owner %q", owner)
	}
	gid, ok := gids[group]
	if !ok {
		return 0, 0, 0, fmt.Errorf("unknown group %q", group)
	}
	next := domain.FolderOwnership{UID: uid, GID: gid, Mode: m}
	if err := domain.CheckFolderPermsSafety(domain.FolderOwnership{UID: -1, GID: -1}, next, owner != "root", true, false); err != nil {
		return 0, 0, 0, err
	}
	return uid, gid, m, nil
}

// --- Storage Inspection & Plan-Preview-Execute ---

func (h *LinuxHost) InspectStorage(ctx context.Context) (domain.StorageReport, error) {
	rep := domain.StorageReport{
		Disks:     []domain.Disk{},
		Pools:     []domain.Pool{},
		Problems:  []string{},
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if out, _, code, err := runTool(ctx, "lsblk", []string{"-J", "-b", "-d", "-o", "NAME,PATH,SIZE,MODEL,SERIAL,ROTA,TRAN"}, ""); err == nil && code == 0 {
		var parsed struct {
			Blockdevices []struct {
				Name   string `json:"name"`
				Path   string `json:"path"`
				Size   int64  `json:"size"`
				Model  string `json:"model"`
				Serial string `json:"serial"`
				Rota   bool   `json:"rota"`
				Tran   string `json:"tran"`
			} `json:"blockdevices"`
		}
		if json.Unmarshal([]byte(out), &parsed) == nil {
			for _, d := range parsed.Blockdevices {
				if strings.HasPrefix(d.Name, "loop") || strings.HasPrefix(d.Name, "ram") {
					continue
				}
				rep.Disks = append(rep.Disks, domain.Disk{
					Name:       d.Name,
					Path:       d.Path,
					Model:      strings.TrimSpace(d.Model),
					Serial:     strings.TrimSpace(d.Serial),
					Transport:  d.Tran,
					SizeBytes:  d.Size,
					Rotational: d.Rota,
					Health:     "unknown",
				})
			}
		}
	}
	if out, _, code, err := runTool(ctx, "zpool", []string{"list", "-Hp", "-o", "name,size,alloc,free,health"}, ""); err == nil && code == 0 {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			f := strings.Split(line, "\t")
			if len(f) < 5 {
				continue
			}
			sz, _ := strconv.ParseInt(f[1], 10, 64)
			used, _ := strconv.ParseInt(f[2], 10, 64)
			free, _ := strconv.ParseInt(f[3], 10, 64)
			rep.Pools = append(rep.Pools, domain.Pool{
				Kind:      "zfs",
				Name:      f[0],
				SizeBytes: sz,
				UsedBytes: used,
				FreeBytes: free,
				State:     strings.ToLower(f[4]),
				CanScrub:  true,
				CanModify: true,
				Members:   []domain.PoolMember{},
			})
		}
	}
	h.inspectExtraStorage(ctx, &rep)
	return rep, nil
}

func (h *LinuxHost) PlanStorageOp(ctx context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	if err := req.Validate(); err != nil {
		return domain.StoragePlan{}, err
	}
	if req.Action == "sync_array" && req.Kind == "snapraid" {
		if err := preflightSnapRAIDSync(snapRAIDConfPath, findTool("snapraid") != "", isSeparateMount); err != nil {
			return domain.StoragePlan{}, err
		}
	}
	plan, err := BuildStoragePlan(req)
	if err != nil {
		return domain.StoragePlan{}, err
	}
	if req.Action == "wipe_disk" {
		if out, _, code, err := runTool(ctx, "lsblk", []string{"-lnpo", "PATH,TYPE", req.Devices[0]}, ""); err == nil && code == 0 {
			plan.Steps = withPartitionWipe(plan.Steps, lsblkPartitions(out))
		}
	}
	h.mu.Lock()
	h.plans[plan.PlanID] = plan
	h.mu.Unlock()
	return plan, nil
}

// lsblkPartitions returns the partition paths in `lsblk -lnpo PATH,TYPE` output.
func lsblkPartitions(out string) []string {
	var parts []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == "part" && domain.DevPathRe.MatchString(f[0]) {
			parts = append(parts, f[0])
		}
	}
	return parts
}

// withPartitionWipe puts a step that erases the signatures inside each
// partition ahead of a disk wipe. Erasing only the partition table leaves the
// old ZFS labels, RAID superblocks and filesystems in place, and they come
// back as soon as a partition is made at the same offset again.
func withPartitionWipe(steps []domain.StorageStep, parts []string) []domain.StorageStep {
	if len(parts) == 0 {
		return steps
	}
	first := domain.StorageStep{
		Description: "Erase signatures inside each partition",
		Program:     "wipefs",
		Args:        append([]string{"-a"}, parts...),
	}
	return append([]domain.StorageStep{first}, steps...)
}

func (h *LinuxHost) ExecuteStoragePlan(ctx context.Context, req domain.ExecutePlanRequest, logOut io.Writer) error {
	h.mu.Lock()
	plan, ok := h.plans[req.PlanID]
	if !ok {
		h.mu.Unlock()
		return errors.New("storage plan not found or expired")
	}
	if req.ConfirmPhrase != plan.ConfirmPhrase {
		h.mu.Unlock()
		return fmt.Errorf("confirmation phrase mismatch: expected %q", plan.ConfirmPhrase)
	}
	delete(h.plans, req.PlanID)
	h.mu.Unlock()

	for _, step := range plan.Steps {
		if step.Program == "snapraid" && len(step.Args) > 0 && step.Args[0] == "sync" {
			if findTool("snapraid") == "" {
				return errors.New("snapraid sync refused: snapraid is not installed")
			}
			shouldSync, err := runSnapRAIDSyncGuard(
				ctx,
				snapRAIDConfPath,
				DefaultSnapRAIDMaxDeleted,
				isSeparateMount,
				func(ctx context.Context) (string, string, int, error) {
					return runLongTool(ctx, "snapraid", []string{"diff"}, nil)
				},
				logOut,
			)
			if err != nil {
				return err
			}
			if !shouldSync {
				if logOut != nil {
					_, _ = fmt.Fprintln(logOut, "No differences detected; skipping snapraid sync.")
				}
				continue
			}
		}
		if logOut != nil {
			_, _ = fmt.Fprintf(logOut, "→ %s\n  $ %s %s\n", step.Description, step.Program, strings.Join(step.Args, " "))
		}
		_, stderr, code, err := runLongTool(ctx, step.Program, step.Args, logOut)
		if err != nil || code != 0 {
			return fmt.Errorf("%s failed (exit %d): %s %v", step.Program, code, strings.TrimSpace(stderr), err)
		}
	}
	return nil
}

// PruneRecycleBin removes files that have been inside <sharePath>/.recycle
// for more than olderThanDays. A file's time in the bin counts from its
// modification time, which Samba sets when it moves the file there
// (recycle:touch_mtime in the generated share section).
func (h *LinuxHost) PruneRecycleBin(_ context.Context, roots []string, sharePath string, olderThanDays int) (int, error) {
	if err := ensureInsideRoots(roots, sharePath); err != nil {
		return 0, err
	}
	if olderThanDays <= 0 {
		return 0, nil
	}
	recycleDir := filepath.Join(sharePath, ".recycle")
	if !fileExists(recycleDir) {
		return 0, nil
	}
	cutoff := time.Now().Add(-time.Duration(olderThanDays) * 24 * time.Hour)
	removed := 0
	err := filepath.WalkDir(recycleDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if info.ModTime().Before(cutoff) {
			if os.Remove(p) == nil {
				removed++
			}
		}
		return nil
	})
	return removed, err
}

// --- Helpers ---

func openDirNoFollow(path string) (int, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return -1, fmt.Errorf("not absolute: %s", path)
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, seg := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if seg == "" {
			continue
		}
		next, err := unix.Openat(fd, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func ensureInsideRoots(roots []string, path string) error {
	resolved, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err == nil {
		path = filepath.Join(resolved, filepath.Base(path))
	}
	if !inRoots(roots, path) {
		return fmt.Errorf("%s is outside allowed share roots", path)
	}
	return nil
}

func ensureInsideOrEqualRoots(roots []string, path string) error {
	clean := filepath.Clean(path)
	for _, r := range roots {
		rc := filepath.Clean(r)
		if clean == rc || strings.HasPrefix(clean, rc+"/") {
			return nil
		}
	}
	return fmt.Errorf("%s is outside allowed share roots", path)
}

func readPasswdComments() map[string]string {
	out := map[string]string{}
	f, err := os.Open("/etc/passwd")
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) >= 5 {
			out[p[0]] = p[4]
		}
	}
	return out
}

func readPasswdUIDs() map[string]int {
	out := map[string]int{}
	f, err := os.Open("/etc/passwd")
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) >= 3 {
			if id, err := strconv.Atoi(p[2]); err == nil {
				out[p[0]] = id
			}
		}
	}
	return out
}

func readGroupGIDs() map[string]int {
	out := map[string]int{}
	f, err := os.Open("/etc/group")
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ":")
		if len(p) >= 3 {
			if id, err := strconv.Atoi(p[2]); err == nil {
				out[p[0]] = id
			}
		}
	}
	return out
}

func invertMap(m map[string]int) map[int]string {
	out := make(map[int]string, len(m))
	for k, v := range m {
		out[v] = k
	}
	return out
}

func nameOrID(m map[int]string, id int) string {
	if n, ok := m[id]; ok {
		return n
	}
	return strconv.Itoa(id)
}

func hasSMB(shares []domain.Share) bool {
	for _, s := range shares {
		if s.SMB.Enabled {
			return true
		}
	}
	return false
}

func hasNFS(shares []domain.Share) bool {
	for _, s := range shares {
		if s.NFS.Enabled {
			return true
		}
	}
	return false
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func readFileIfExists(p string) ([]byte, bool) {
	b, err := os.ReadFile(p)
	return b, err == nil
}
