package driver

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// extraToolDirs may be set at build time via -ldflags (e.g. Nix packaging) to
// a colon-separated list of trusted absolute directories appended to toolDirs
// and toolPath. It is never read from runtime environment variables.
var (
	toolDirs      = []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"}
	toolPath      = "/usr/sbin:/usr/bin:/sbin:/bin"
	extraToolDirs string
)

func init() {
	if extraToolDirs == "" {
		return
	}
	toolDirs = appendExtraToolDirs(toolDirs, extraToolDirs)
	toolPath = strings.Join(toolDirs, ":")
}

func appendExtraToolDirs(base []string, extra string) []string {
	if extra == "" {
		return base
	}
	seen := make(map[string]bool, len(base))
	out := make([]string, 0, len(base)+2)
	for _, d := range base {
		out = append(out, d)
		seen[d] = true
	}
	for _, raw := range strings.Split(extra, ":") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		d := filepath.Clean(raw)
		if d == "/" || !filepath.IsAbs(d) || seen[d] {
			continue
		}
		out = append(out, d)
		seen[d] = true
	}
	return out
}

var allowedTools = map[string]bool{
	"testparm": true, "smbcontrol": true, "pdbedit": true, "smbpasswd": true,
	"exportfs": true, "useradd": true, "userdel": true, "systemctl": true,
	"lsblk": true, "blkid": true, "smartctl": true, "zpool": true, "zfs": true,
	"btrfs": true, "mkfs.btrfs": true, "wipefs": true,
	"vgs": true, "pvs": true, "lvs": true,
}

const managedUserComment = "diskyard share user"

// LinuxHost executes privileged operations inside diskyardd (root host agent).
type LinuxHost struct {
	plans    *storagePlans
	inv      inventoryCache
	snapraid snapRAIDStatusCache
	opsFile  string
	opsOnce  sync.Once
	ops      *storageOperations
	// nfsStopped is what running plans stopped the NFS server with.
	nfsStopped stoppedNFS
	// placement is what moving files for a placement rule needs.
	placement placementHostState
	// DeclarativeUsers: the machine's configuration makes the accounts, so
	// none is created or deleted here (agent.json's declarativeUsers).
	DeclarativeUsers bool
	// ShareRoots are where the folders of snapshots and replications must
	// be (agent.json's shareRoots). The agent checks the path of a request;
	// this is checked again for the folder that is then opened. Empty: only
	// the caller checks.
	ShareRoots []string
	// exported is the last exportfs run that had nothing to complain about,
	// or nil. placementGateMu guards it, as it does every share change.
	exported *exportsState
}

func NewLinux() *LinuxHost {
	h := &LinuxHost{plans: newStoragePlans(), placement: placementHostState{grants: &sync.Map{}}}
	h.placement.held = func(ruleID string) bool { return h.operations().holds(domain.PlacementRuleKey(ruleID)) }
	return h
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

// toolPipeGrace is how long the output of a tool that has ended is read when
// something it started still holds it open.
var toolPipeGrace = 5 * time.Second

func runTool(ctx context.Context, tool string, args []string, stdin string) (string, string, int, error) {
	return runToolHeld(ctx, tool, args, stdin)
}

// runToolHeld is runTool for a tool that works in held folders, which it finds
// at heldArg(0), heldArg(1) and so on.
func runToolHeld(ctx context.Context, tool string, args []string, stdin string, held ...*os.File) (string, string, int, error) {
	p := findTool(tool)
	if p == "" {
		return "", "", -1, fmt.Errorf("%s is not installed", tool)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := &toolCmd{Cmd: exec.CommandContext(ctx, p, args...), keepChildrenWhile: ctx}
	cmd.Env = []string{"LC_ALL=C", "PATH=" + toolPath}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.ExtraFiles = held
	// What the tool started can keep its output open after it has ended.
	cmd.WaitDelay = toolPipeGrace
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		code = exitErr.ExitCode()
		err = nil
	case errors.Is(err, exec.ErrWaitDelay): // the tool itself did its work
		err = nil
	}
	names := heldNames(held)
	return names.Replace(out.String()), names.Replace(errb.String()), code, err
}

// toolFailure words why a tool that runTool ran has failed: what it wrote, or
// else how it ended.
func toolFailure(stderr string, code int, err error) string {
	text := strings.TrimSpace(stderr)
	switch {
	case err != nil && text != "":
		return text + ": " + err.Error()
	case err != nil:
		return err.Error()
	case text != "":
		return text
	case code < 0:
		return "it gave no answer within 30 s, or was stopped"
	}
	return fmt.Sprintf("exit status %d", code)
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
	cmd := &toolCmd{Cmd: exec.CommandContext(ctx, p, args...), keepChildrenWhile: ctx}
	cmd.Env = []string{"LC_ALL=C", "PATH=" + toolPath}
	// Ask a cancelled tool to stop as it would on Ctrl-C (snapraid saves its
	// progress, btrfs and zpool leave a clean state) before killing it.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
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
	if err := refuseNixManaged(path); err != nil {
		return err
	}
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
	return renameSynced(tmpName, path)
}

// renameSynced moves a written file to its final name in the same folder and
// writes that folder out, so a power cut does not bring the old file back.
func renameSynced(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	_ = syncDir(filepath.Dir(to)) // the file is in place either way
	return nil
}

// --- Status & Apply ---

func (h *LinuxHost) Status(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.HostStatus, error) {
	hostname, _ := os.Hostname()
	smb := checkService(ctx, "smbd", "smb", "samba-smbd")
	nfs := checkService(ctx, "nfs-server", "nfs-kernel-server")
	incActive := false
	if raw, err := os.ReadFile(cfg.SambaMain); err == nil {
		incActive = hasSambaInclude(string(raw), cfg.SambaInclude)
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

type toolRunner func(ctx context.Context, tool string, args []string, stdin string) (string, string, int, error)

func checkService(ctx context.Context, names ...string) domain.ServiceStatus {
	return checkServiceWith(ctx, runTool, names...)
}

func checkServiceWith(ctx context.Context, run toolRunner, names ...string) domain.ServiceStatus {
	if len(names) == 0 {
		return domain.ServiceStatus{}
	}
	var firstInstalled *domain.ServiceStatus
	var firstInstalledFileState string
	for _, n := range names {
		out, _, code, err := run(ctx, "systemctl", []string{"show", "-p", "LoadState,ActiveState,UnitFileState", n}, "")
		if err != nil || code != 0 {
			continue
		}
		props := parseSystemctlShow(out)
		loadState := props["LoadState"]
		if loadState == "" || loadState == "not-found" {
			continue
		}
		activeState := props["ActiveState"]
		unitFileState := props["UnitFileState"]
		if activeState == "active" || activeState == "reloading" {
			return domain.ServiceStatus{
				Name:        n,
				Installed:   true,
				Active:      true,
				BootEnabled: resolveUnitBootEnabled(ctx, run, n, unitFileState),
			}
		}
		if firstInstalled == nil {
			msg := activeState
			if loadState == "masked" {
				msg = "masked"
			} else if msg == "" {
				msg = loadState
			}
			st := domain.ServiceStatus{
				Name:      n,
				Installed: true,
				Active:    false,
				Message:   msg,
			}
			firstInstalled = &st
			firstInstalledFileState = unitFileState
		}
	}
	if firstInstalled != nil {
		firstInstalled.BootEnabled = resolveUnitBootEnabled(ctx, run, firstInstalled.Name, firstInstalledFileState)
		return *firstInstalled
	}
	return domain.ServiceStatus{Name: names[0], Installed: false, Active: false}
}

func parseSystemctlShow(out string) map[string]string {
	props := make(map[string]string, 3)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			props[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return props
}

// resolveUnitBootEnabled interprets systemd's UnitFileState, falling back to
// `systemctl is-enabled` when the property is empty or unrecognized. Units
// started some other way (static, indirect, generated, alias) count as
// enabled; nil means systemd could not say.
func resolveUnitBootEnabled(ctx context.Context, run toolRunner, unit, unitFileState string) *bool {
	if enabled := parseUnitBootEnabled(unitFileState); enabled != nil {
		return enabled
	}
	out, _, _, err := run(ctx, "systemctl", []string{"is-enabled", unit}, "")
	if err != nil {
		return nil
	}
	return parseUnitBootEnabled(out)
}

func parseUnitBootEnabled(state string) *bool {
	var on bool
	switch strings.TrimSpace(state) {
	case "enabled", "enabled-runtime", "static", "indirect", "generated", "alias", "linked", "linked-runtime":
		on = true
	case "disabled", "masked", "masked-runtime":
		on = false
	default:
		return nil
	}
	return &on
}

func (h *LinuxHost) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	// A placement maintenance window has withdrawn some shares; see placement_gate.go.
	done, err := h.shareChangeAllowed(ctx)
	if err != nil {
		return domain.ApplyResult{}, err
	}
	defer done()
	// Saving an SMB share leaves the NFS exports alone. exportfs would look up
	// every client name again: with a name server that does not answer that
	// takes 20 seconds, and withdraws the exports of those clients. Applying
	// the same shares again still runs everything.
	if smb, _ := readFileIfExists(cfg.SambaInclude); string(smb) == render.Samba(shares) {
		h.exported = nil
	}
	return h.applyShares(ctx, cfg, shares)
}

func (h *LinuxHost) applyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	if err := checkSharesOnHost(shares, linuxShareFacts(ctx, cfg.ShareRoots)); err != nil {
		return domain.ApplyResult{}, err
	}
	smbText := render.Samba(shares)
	nfsText := render.Exports(shares)
	warnings := []string{}
	for _, f := range []string{cfg.SambaInclude, cfg.NFSExports} {
		if err := refuseNixManaged(f); err != nil {
			return domain.ApplyResult{}, err
		}
	}

	// 1. Pre-validate Samba with testparm before touching any live config.
	if hasSMB(shares) || fileExists(cfg.SambaInclude) {
		tmpSMB := cfg.SambaInclude + ".new"
		if err := writeAtomic(tmpSMB, []byte(smbText), 0o644); err != nil {
			return domain.ApplyResult{}, fmt.Errorf("stage samba config: %w", err)
		}
		defer func() { _ = os.Remove(tmpSMB) }()
		if findTool("testparm") != "" {
			_, stderr, code, err := runTool(ctx, "testparm", testparmArgs(tmpSMB), "")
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
		if err := renameSynced(tmpSMB, cfg.SambaInclude); err != nil {
			return domain.ApplyResult{}, err
		}
		if findTool("smbcontrol") != "" {
			if _, stderr, code, err := runTool(ctx, "smbcontrol", []string{"all", "reload-config"}, ""); err != nil || code != 0 {
				warnings = append(warnings, "Samba config saved, reload warning: "+toolFailure(stderr, code, err))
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
	if h.exportsUpToDate(path, content) {
		return nil
	}
	h.exported = nil
	prev, hadPrev := readFileIfExists(path)
	if err := writeAtomic(path, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write exports: %w", err)
	}
	if findTool("exportfs") == "" {
		return nil
	}
	config, known := readExportsConfig(path)
	_, stderr, code, err := runTool(ctx, "exportfs", []string{"-ra"}, "")
	if err == nil && code == 0 {
		// A name it could not look up is only a warning, and the next save
		// has to try again.
		if live, ok := readExportsLive(); ok && known && strings.TrimSpace(stderr) == "" {
			h.exported = &exportsState{config, live}
		}
		return nil
	}
	// Rollback cleanly
	if hadPrev {
		_ = writeAtomic(path, prev, 0o644)
	} else {
		_ = os.Remove(path)
	}
	_, _, _, _ = runTool(context.WithoutCancel(ctx), "exportfs", []string{"-ra"}, "")
	if err != nil {
		return fmt.Errorf("exportfs failed: %w", err)
	}
	return fmt.Errorf("NFS exportfs rejected config (rolled back): %s", strings.TrimSpace(stderr))
}

func (h *LinuxHost) SetupSambaInclude(_ context.Context, cfg domain.SystemConfig) error {
	line := "include = " + cfg.SambaInclude + "\n"
	raw, err := os.ReadFile(cfg.SambaMain)
	if err == nil && hasSambaInclude(string(raw), cfg.SambaInclude) {
		return nil
	}
	if nixManaged(cfg.SambaMain) {
		return fmt.Errorf("%s is made by the NixOS configuration, so Diskyard does not change it: set services.samba.settings.GLOBAL.include = %q there and run nixos-rebuild switch", cfg.SambaMain, cfg.SambaInclude)
	}
	if errors.Is(err, os.ErrNotExist) {
		minimal := "[global]\n    server role = standalone server\n    map to guest = Bad User\n    " + line
		return writeAtomic(cfg.SambaMain, []byte(minimal), 0o644)
	}
	if err != nil {
		return err
	}
	if !strings.HasSuffix(string(raw), "\n") {
		raw = append(raw, '\n')
	}
	raw = append(raw, []byte("\n# Added by diskyard setup\n"+line)...)
	return writeAtomic(cfg.SambaMain, raw, 0o644)
}

// hasSambaInclude reports whether smb.conf text contains an active
// (uncommented) include directive whose target is a proven absolute match for
// includePath. Relative include paths are rejected because Samba resolves them
// against the process working directory rather than smb.conf's parent.
func hasSambaInclude(confText, includePath string) bool {
	includePath = strings.TrimSpace(includePath)
	if includePath == "" || !filepath.IsAbs(includePath) {
		return false
	}
	want := filepath.Clean(includePath)
	for _, l := range smbLogicalLines(confText) {
		inc, ok := smbIncludeTarget(l)
		if !ok || inc == "" || !filepath.IsAbs(inc) {
			continue
		}
		if filepath.Clean(inc) == want {
			return true
		}
	}
	return false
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
	if err := refuseNewShareUser(name); err != nil {
		return err
	}
	if _, exists := readPasswdUIDs()[name]; !exists {
		if err := h.addAccount(ctx, name, shareUserAttrs, []string{"--no-create-home", "--shell", nologinShell(), "--comment", managedUserComment, "--", name}); err != nil {
			return err
		}
	}
	_, stderr, code, err := runTool(ctx, "smbpasswd", []string{"-s", "-a", name}, password+"\n"+password+"\n")
	if err != nil || code != 0 {
		return fmt.Errorf("smbpasswd -a %s: %s", name, toolFailure(stderr, code, err))
	}
	return nil
}

func (h *LinuxHost) SetUserPassword(ctx context.Context, name, password string) error {
	if !domain.UserNameRe.MatchString(name) {
		return fmt.Errorf("invalid username %q", name)
	}
	if err := refuseShareUser(name); err != nil {
		return err
	}
	if err := domain.ValidatePassword(password); err != nil {
		return err
	}
	_, stderr, code, err := runTool(ctx, "smbpasswd", []string{"-s", name}, password+"\n"+password+"\n")
	if err != nil || code != 0 {
		return fmt.Errorf("smbpasswd %s: %s", name, toolFailure(stderr, code, err))
	}
	return nil
}

func (h *LinuxHost) DeleteUser(ctx context.Context, name string) error {
	if !domain.UserNameRe.MatchString(name) {
		return fmt.Errorf("invalid username %q", name)
	}
	if err := refuseShareUser(name); err != nil {
		return err
	}
	_, stderr, code, err := runTool(ctx, "smbpasswd", []string{"-x", name}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("smbpasswd -x %s: %s", name, toolFailure(stderr, code, err))
	}
	if readPasswdComments()[name] == managedUserComment && !h.accountsDeclared() {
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
		targets = []string{path}
	}
	out := make([]domain.FolderEntry, 0)
	for _, base := range targets {
		real, err := RealPath(base)
		if path != "" && !slices.Contains(roots, filepath.Clean(path)) {
			if err != nil {
				return nil, err
			}
			if !insideRealRoots(roots, real) {
				return nil, fmt.Errorf("%s is outside allowed share roots", base)
			}
		}
		if err != nil {
			continue
		}
		beforeHold(real)
		dir, err := holdDir(real, base)
		if err != nil {
			continue
		}
		defer dir.Close()
		entries, err := os.ReadDir(heldPath(dir))
		if err != nil {
			continue
		}
		for _, de := range entries {
			if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
				continue
			}
			held := filepath.Join(heldPath(dir), de.Name())
			var st unix.Stat_t
			if err := unix.Lstat(held, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
				continue
			}
			out = append(out, domain.FolderEntry{
				Name:    de.Name(),
				Path:    filepath.Join(base, de.Name()),
				Owner:   nameOrID(uids, int(st.Uid)),
				Group:   nameOrID(gids, int(st.Gid)),
				Mode:    fmt.Sprintf("%04o", st.Mode&0o7777),
				HasACLs: hasACLXattr(held),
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
	// Made and opened inside its parent's open folder, so nobody can put a
	// link in the way between the check and the mkdir.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	if err := ensureInsideRoots(roots, filepath.Join(parent, filepath.Base(path))); err != nil {
		return err
	}
	dir, err := openDirNoFollow(parent)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	if err := unix.Mkdirat(dir, filepath.Base(path), 0o700); err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	fd, err := unix.Openat(dir, filepath.Base(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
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
	return h.inv.inspect(ctx, linuxStorageProbe(), h.inspectSnapRAIDAndMergerFS), nil
}

func (h *LinuxHost) PlanStorageOp(ctx context.Context, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	if req.Kind == "placement" {
		if err := req.Validate(); err != nil {
			return domain.StoragePlan{}, err
		}
		if err := placementPlannable(req.Action); err != nil {
			return domain.StoragePlan{}, err
		}
		if req.Action == "preview" {
			procs, _ := filepath.Glob("/proc/[0-9]*/fd")
			loops, _ := filepath.Glob("/sys/block/loop*/loop/backing_file")
			busy, err := busyPlacementFiles(ctx, procs, loops)
			if err != nil || len(procs) == 0 {
				busy = nil
			}
			rule := *req.Placement.Proposed
			v, err := scanPlacement(ctx, rule, func(path string, fd int) (string, int64, error) { return placementMount(ctx, path, fd) }, busy)
			if err != nil {
				return domain.StoragePlan{}, err
			}
			pools, err := h.storageEnv(ctx).placementPools(placementRuleDirs(rule), rule.ClientPath, "")
			if err != nil {
				return domain.StoragePlan{}, err
			}
			v.Warnings = placementPoolWarnings(pools, false, false)
			return previewPlan(v), nil
		}
		if req.Action == "move" && h.placement.rules == nil {
			if err := h.grantPlacementMove(req); err != nil {
				return domain.StoragePlan{}, err
			}
		}
		// Activation, drain, detach and moves read the machine again in the
		// plan builder below.
	}
	return h.plans.make(h.storageEnv(ctx), req)
}

// PruneRecycleBin removes files that have been inside <sharePath>/.recycle
// for more than olderThanDays. A file's time in the bin counts from its
// modification time, which Samba sets when it moves the file there
// (recycle:touch_mtime in the generated share section).
func (h *LinuxHost) PruneRecycleBin(_ context.Context, roots []string, sharePath string, olderThanDays int) (int, error) {
	if err := ensureInsideRoots(roots, sharePath); err != nil {
		return 0, err
	}
	// No file is older than a time.Duration can say, 292 years; more days
	// would wrap round to a time in the future.
	const longest = int(math.MaxInt64 / (24 * time.Hour))
	if olderThanDays <= 0 || olderThanDays > longest {
		return 0, nil
	}
	return pruneRecycleBin(roots, sharePath, time.Now().Add(-time.Duration(olderThanDays)*24*time.Hour))
}

// --- Helpers ---

func openDirNoFollow(path string) (int, error) { return walkDirNoFollow(path, unix.O_RDONLY, 0) }

// walkDirNoFollow opens the folder at path one component at a time, none of
// which may be a link. See walkDirAt.
func walkDirNoFollow(path string, last int, mkdir uint32) (int, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return -1, fmt.Errorf("not absolute: %s", path)
	}
	fd, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(fd)
	return walkDirAt(fd, clean, last, mkdir)
}

// walkDirAt opens the folder at rel below the open folder dir the same way,
// with the flags last. With a mode in mkdir it makes the missing ones. The
// folders on the way need no more than to be passable, as for any path.
func walkDirAt(dir int, rel string, last int, mkdir uint32) (int, error) {
	segs := strings.Split(strings.TrimPrefix(filepath.Clean("/"+rel), "/"), "/")
	at := dir
	for i, seg := range segs {
		flags := unix.O_PATH
		if i == len(segs)-1 {
			flags = last
		}
		if seg == "" {
			seg = "." // only of "/": dir itself
		}
		flags |= unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		next, err := unix.Openat(at, seg, flags, 0)
		if mkdir != 0 && errors.Is(err, unix.ENOENT) {
			if err = unix.Mkdirat(at, seg, mkdir); err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat(at, seg, flags, 0)
			}
		}
		if at != dir {
			_ = unix.Close(at)
		}
		if err != nil {
			return -1, err
		}
		at = next
	}
	return at, nil
}

// ensureInsideRoots wants path, with every link in it followed, strictly
// inside one of roots.
func ensureInsideRoots(roots []string, path string) error {
	real, err := RealPath(path)
	if err != nil {
		return err
	}
	if !insideRealRoots(roots, real) {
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

// invertMap names each ID. Of several names for one ID it takes the first in
// the alphabet, so that the answer is the same every time.
func invertMap(m map[string]int) map[int]string {
	out := make(map[int]string, len(m))
	for k, v := range m {
		if other, taken := out[v]; !taken || k < other {
			out[v] = k
		}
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

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// testparmArgs builds the argv for `testparm` syntax validation of a staged
// share include file. On NixOS (before services.samba creates /var/lib/samba
// and /var/cache/samba) or in isolated sandboxes, Samba's default state/cache
// directory check fails even when the share config is valid; point missing
// directories at the staged file's existing parent directory so syntax checks
// still run without altering host paths.
func testparmArgs(confPath string) []string {
	args := []string{"-s"}
	dir := filepath.Dir(confPath)
	if !dirExists("/var/lib/samba") {
		args = append(args, "--option=state directory="+dir)
	}
	if !dirExists("/var/cache/samba") {
		args = append(args, "--option=cache directory="+dir)
	}
	return append(args, confPath)
}

func readFileIfExists(p string) ([]byte, bool) {
	b, err := os.ReadFile(p)
	return b, err == nil
}
