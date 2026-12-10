package system

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"diskyard/internal/model"
	"diskyard/internal/render"
)

// Folders from other servers (DESIGN.md, "Folders from other servers"):
// an SMB share or NFS export of another server mounted at a folder inside
// the share roots by a systemd mount unit diskyard writes. diskyard never
// edits /etc/fstab and changes or removes only units that carry its header
// and that its own record lists. Changes run as root outside the web
// service's sandbox (diskyard-remote@.service, or the command line); reads
// run anywhere.

// RemoteUnitDir is where diskyard writes the units of remote folders.
const RemoteUnitDir = "/etc/systemd/system"

// unitDirs are the directories systemd loads units from that a person, a
// package, systemd-mount (transient) or the fstab generator may have put a
// unit of the same name in.
var unitDirs = []string{RemoteUnitDir, "/run/systemd/system", "/run/systemd/transient", "/run/systemd/generator",
	"/run/systemd/generator.late", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"}

// RemoteHost is the seam between remote folders and the host: HostRemotes
// runs systemctl and reads the kernel's mount table; FakeRemotes pretends
// both on the fake host.
type RemoteHost interface {
	// Systemctl runs systemctl with args, which CheckRemoteCommand allows.
	Systemctl(ctx context.Context, args ...string) (Result, error)
	// Journal is what the unit logged since since, a few lines: the mount
	// helper's own words when a mount fails. "" when nothing could be read.
	Journal(ctx context.Context, unit string, since time.Time) string
	// Mountinfo is /proc/self/mountinfo.
	Mountinfo() ([]byte, error)
	// Statfs reads a mounted folder's size and free space. It may block
	// while the server does not answer; the caller bounds it.
	Statfs(path string) (RemoteSpace, error)
	// Helper reports whether the mount helper for fstype (cifs, nfs) is
	// installed.
	Helper(fstype string) bool
}

// RemoteSpace is a mounted folder's size and free space, in bytes.
type RemoteSpace struct {
	Size, Free, Avail uint64
}

func (s *System) remoteHost() RemoteHost {
	if s.Remotes != nil {
		return s.Remotes
	}
	return HostRemotes{Runner: s.Runner}
}

// --- the commands remote folders run ---

// remoteUnitRe is a remote folder's unit: the escaped mount point and
// .mount or .automount. The escaping leaves only letters, digits, ':',
// '_', '.', '-' and \xNN.
var remoteUnitRe = regexp.MustCompile(`^([A-Za-z0-9:_.-]|\\x[0-9a-f]{2})+\.(mount|automount)$`)

// CheckRemoteCommand allows exactly these:
//
//	systemctl daemon-reload
//	systemctl start|stop|enable|disable -- UNIT...
//	journalctl --unit UNIT --since @SECONDS --lines 8 --no-pager --quiet --output cat
//
// UNIT is a remote folder's .mount or .automount unit and never starts
// with a dash; nothing else is ever run for a remote folder.
func CheckRemoteCommand(tool string, args []string) error {
	refuse := fmt.Errorf("refusing to run %s with arguments %q for a folder from another server", tool, args)
	units := func(list []string) bool {
		if len(list) == 0 {
			return false
		}
		for _, u := range list {
			if !remoteUnitRe.MatchString(u) || strings.HasPrefix(u, "-") {
				return false
			}
		}
		return true
	}
	switch tool {
	case "systemctl":
		if len(args) == 1 && args[0] == "daemon-reload" {
			return nil
		}
		if len(args) >= 3 && args[1] == "--" && units(args[2:]) {
			switch args[0] {
			case "start", "stop", "enable", "disable":
				return nil
			}
		}
	case "journalctl":
		if len(args) == 10 && args[0] == "--unit" && units(args[1:2]) && args[2] == "--since" &&
			strings.HasPrefix(args[3], "@") && args[4] == "--lines" && args[5] == "8" &&
			args[6] == "--no-pager" && args[7] == "--quiet" && args[8] == "--output" && args[9] == "cat" {
			if _, err := strconv.ParseUint(args[3][1:], 10, 63); err == nil {
				return nil
			}
		}
	}
	return refuse
}

// HostRemotes is the real host.
type HostRemotes struct{ Runner Runner }

func (h HostRemotes) Systemctl(ctx context.Context, args ...string) (Result, error) {
	if err := CheckRemoteCommand("systemctl", args); err != nil {
		return Result{}, err
	}
	return h.Runner.Run(ctx, "systemctl", args, "")
}

func (h HostRemotes) Journal(ctx context.Context, unit string, since time.Time) string {
	args := []string{"--unit", unit, "--since", "@" + strconv.FormatInt(since.Unix(), 10), "--lines", "8", "--no-pager", "--quiet", "--output", "cat"}
	if CheckRemoteCommand("journalctl", args) != nil {
		return ""
	}
	res, err := h.Runner.Run(ctx, "journalctl", args, "")
	if err != nil || res.Code != 0 {
		return ""
	}
	return res.Stdout
}

func (HostRemotes) Mountinfo() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }

func (HostRemotes) Statfs(path string) (RemoteSpace, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return RemoteSpace{}, err
	}
	bs := uint64(st.Bsize)
	return RemoteSpace{Size: st.Blocks * bs, Free: st.Bfree * bs, Avail: st.Bavail * bs}, nil
}

// mountHelpers are the programs mount runs for each type; diskyard only
// looks for them, it never runs them.
var mountHelpers = map[string]bool{"mount.cifs": true, "mount.nfs": true}

func (HostRemotes) Helper(fstype string) bool { return findTool(mountHelpers, "mount."+fstype) != "" }

// --- the mount table ---

// Mount is one line of /proc/self/mountinfo.
type Mount struct {
	ID, Parent int
	// Root is the part of the filesystem mounted (not "/" for a bind
	// mount); MountPoint where; FSType and Source what.
	Root, MountPoint, FSType, Source string
}

// ParseMountinfo reads the kernel's mount table. Fields are separated by
// single spaces; a space, tab, newline or backslash inside one is written
// as \040, \011, \012 or \134, which are undone. The optional fields
// before the "-" are skipped. A line that does not have this shape is
// skipped: one odd line must not hide every other mount.
func ParseMountinfo(data string) []Mount {
	var out []Mount
	for _, line := range strings.Split(data, "\n") {
		f := strings.Split(line, " ")
		sep := -1
		for i := 6; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		if len(f) < 10 || sep < 0 || sep+2 >= len(f) {
			continue
		}
		id, err1 := strconv.Atoi(f[0])
		parent, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil || f[4] == "" || f[sep+1] == "" {
			continue
		}
		out = append(out, Mount{ID: id, Parent: parent, Root: unescapeMount(f[3]), MountPoint: unescapeMount(f[4]),
			FSType: f[sep+1], Source: unescapeMount(f[sep+2])})
	}
	return out
}

// topAt is what is mounted at path last, the one a person reaching path
// sees: the one at path that no other mount at path sits on.
func topAt(mounts []Mount, path string) (Mount, bool) {
	var at []Mount
	for _, m := range mounts {
		if m.MountPoint == path {
			at = append(at, m)
		}
	}
	for _, m := range at {
		covered := false
		for _, o := range at {
			covered = covered || o.Parent == m.ID
		}
		if !covered {
			return m, true
		}
	}
	return Mount{}, false
}

// remoteFSTypes are the types the mount table shows for each protocol.
var remoteFSTypes = map[string][]string{
	model.RemoteSMB: {"cifs", "smb3"},
	model.RemoteNFS: {"nfs", "nfs4"},
}

func isRemoteType(t string) bool { return t == "cifs" || t == "smb3" || t == "nfs" || t == "nfs4" }

// sameSource compares a mount's source with the folder's. The kernel may
// write the server's name as typed or in another case.
func sameSource(r model.Remote, m Mount) bool {
	ok := false
	for _, t := range remoteFSTypes[r.Protocol] {
		ok = ok || t == m.FSType
	}
	if !ok {
		return false
	}
	want, got := r.Source(), m.Source
	if strings.EqualFold(want, got) {
		return true
	}
	// An NFS export of / may be shown with or without a trailing slash.
	return strings.EqualFold(strings.TrimSuffix(want, "/"), strings.TrimSuffix(got, "/"))
}

func (s *System) mounts() ([]Mount, error) {
	data, err := s.remoteHost().Mountinfo()
	if err != nil {
		return nil, s.scrub(fmt.Errorf("could not read the mount table: %w", err))
	}
	return ParseMountinfo(string(data)), nil
}

// --- what is already there ---

// remoteUnitPath is where a unit of the folder is written.
func remoteUnitPath(unit string) string { return RemoteUnitDir + "/" + unit }

// isOurUnit reports whether path holds a unit diskyard wrote.
func (s *System) isOurUnit(path string) (bool, error) {
	data, err := s.ReadLimited(path, 64<<10)
	if err != nil {
		return false, err
	}
	return strings.HasPrefix(string(data), render.RemoteHeader+"\n"), nil
}

// fstabEntry finds a line of /etc/fstab that mounts something at path, by
// its second field with the octal escapes undone. 0 when none.
func (s *System) fstabEntry(path string) (int, error) {
	data, err := s.ReadLimited("/etc/fstab", 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, s.scrub(fmt.Errorf("could not read /etc/fstab: %w", err))
	}
	for i, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if filepath.Clean(unescapeMount(f[1])) == path {
			return i + 1, nil
		}
	}
	return 0, nil
}

// RemoteConflicts says why the folder cannot be added: a unit of the same
// name that diskyard did not write, or one it wrote that its record does
// not list (owned is false for a new folder), a line in /etc/fstab for the
// same folder, or another remote folder's place. nil when it is free.
func (s *System) RemoteConflicts(r model.Remote, owned bool) error {
	name := r.UnitName()
	for _, unit := range []string{name + ".mount", name + ".automount"} {
		for _, dir := range unitDirs {
			p := dir + "/" + unit
			if _, err := s.lstat(p); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return s.scrub(fmt.Errorf("could not look at %s: %w", p, err))
			}
			if dir != RemoteUnitDir {
				return &InputError{fmt.Sprintf("%s already mounts something at %s, and diskyard did not write it; diskyard does not change units it did not write, so pick another folder or remove that unit first", p, r.MountPoint)}
			}
			ours, err := s.isOurUnit(p)
			if err != nil {
				return s.scrub(fmt.Errorf("could not read %s: %w", p, err))
			}
			switch {
			case !ours:
				return &InputError{fmt.Sprintf("%s already mounts something at %s, and diskyard did not write it; diskyard does not change units it did not write, so pick another folder or remove that unit first", p, r.MountPoint)}
			case !owned:
				return &InputError{fmt.Sprintf("%s was written by diskyard but is not in its list of folders from other servers (left from an interrupted change); remove the file, run \"systemctl daemon-reload\", and try again", p)}
			}
		}
	}
	line, err := s.fstabEntry(r.MountPoint)
	if err != nil {
		return err
	}
	if line > 0 {
		return &InputError{fmt.Sprintf("line %d of /etc/fstab already mounts something at %s; diskyard never edits /etc/fstab, so pick another folder or remove that line first", line, r.MountPoint)}
	}
	return nil
}

// --- the folder here ---

// prepareMountPoint makes the folder (root, 0755) or checks the one there:
// inside the share roots but not one, reached without a link, a directory,
// empty and not a mount point. made says diskyard made it.
func (s *System) prepareMountPoint(path string) (made bool, err error) {
	root, ok := s.folderRoot(path)
	switch {
	case !ok:
		return false, s.outsideRoots(path)
	case root == path:
		return false, &InputError{fmt.Sprintf("%s is a share root itself; pick a folder inside it", path)}
	}
	parent, name := filepath.Dir(path), filepath.Base(path)
	pfd, err := s.openDir(parent)
	if err != nil {
		return false, err
	}
	defer func() { _ = syscall.Close(pfd) }()
	fd, err := syscall.Openat(pfd, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		if err := syscall.Mkdirat(pfd, name, 0o755); err != nil {
			return false, s.scrub(fmt.Errorf("could not create %s: %w", path, err))
		}
		fd, err = syscall.Openat(pfd, name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			return false, s.undoCreate(pfd, path, fmt.Errorf("could not open %s after creating it: %w", path, err))
		}
		defer func() { _ = syscall.Close(fd) }()
		if err := s.owners().SetGroup(fd, path, 0, 0, "root", true); err != nil {
			return false, s.undoCreate(pfd, path, fmt.Errorf("could not give %s to root: %w", path, err))
		}
		if err := syscall.Fchmod(fd, 0o755); err != nil {
			return false, s.undoCreate(pfd, path, fmt.Errorf("could not set the mode of %s: %w", path, err))
		}
		return true, nil
	}
	if err != nil {
		return false, s.openError(s.HostPath(path), err)
	}
	defer func() { _ = syscall.Close(fd) }()
	var pst, st syscall.Stat_t
	if err := syscall.Fstat(pfd, &pst); err != nil {
		return false, s.scrub(err)
	}
	if err := syscall.Fstat(fd, &st); err != nil {
		return false, s.scrub(err)
	}
	if st.Dev != pst.Dev {
		return false, &InputError{fmt.Sprintf("%s is a mount point already; pick an empty folder that is not", path)}
	}
	empty, err := dirEmpty(fd)
	if err != nil {
		return false, s.scrub(fmt.Errorf("could not list %s: %w", path, err))
	}
	if !empty {
		return false, &InputError{fmt.Sprintf("%s is not empty; a folder from another server would hide what is in it, so pick an empty folder or a new one", path)}
	}
	return false, nil
}

// dirEmpty reports whether the directory open as fd has no entries.
func dirEmpty(fd int) (bool, error) {
	d, err := syscall.Dup(fd)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(d), "dir")
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return len(names) == 0, err
}

// removeMountPoint removes the folder diskyard made, if it is still an
// empty directory reached without a link.
func (s *System) removeMountPoint(path string) error {
	pfd, err := s.openDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(pfd) }()
	// rmdir through the open parent: it removes only an empty directory,
	// never a file or a link put in its place.
	if err := syscall.Rmdir(fmt.Sprintf("/proc/self/fd/%d/%s", pfd, filepath.Base(path))); err != nil && !errors.Is(err, syscall.ENOENT) {
		return s.scrub(fmt.Errorf("could not remove the folder %s: %w", path, err))
	}
	return s.owners().Forget(path)
}

// --- changes ---

// RemoteRequest is one remote folder as a change needs it: the folder, the
// ids and credentials file its unit names (SMB), and whether diskyard made
// the folder here.
type RemoteRequest struct {
	Remote model.Remote
	Spec   render.RemoteMountSpec
	// MadeFolder is set for a folder diskyard made, which it removes again
	// with the remote folder.
	MadeFolder bool
}

// credentialsRe is the credentials file's path: it goes into Options=,
// so it may hold nothing a comma or a space could split.
var credentialsRe = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)

// checkSpec checks what a unit names besides the folder.
func checkSpec(r model.Remote, spec render.RemoteMountSpec) error {
	if r.Protocol != model.RemoteSMB {
		return nil
	}
	switch {
	case !credentialsRe.MatchString(spec.Credentials) || filepath.Clean(spec.Credentials) != spec.Credentials:
		return fmt.Errorf("the credentials file %q cannot be named in a unit", spec.Credentials)
	case spec.UID <= 0 || spec.GID <= 0:
		return errors.New("the files of a folder from another server never appear to belong to root")
	}
	return nil
}

// RemoteIDs looks up the local user and group an SMB folder's files appear
// to belong to. Neither may be root's (uid or gid 0).
func (s *System) RemoteIDs(ctx context.Context, owner, group string) (uid, gid int, err error) {
	line, ok, err := s.getent(ctx, "passwd", owner)
	if err != nil {
		return 0, 0, err
	}
	if !ok {
		return 0, 0, &InputError{fmt.Sprintf("%q is not a user on this server", owner)}
	}
	f := strings.Split(line, ":")
	if len(f) < 3 {
		return 0, 0, fmt.Errorf("unexpected getent output for user %s", owner)
	}
	if uid, err = strconv.Atoi(f[2]); err != nil {
		return 0, 0, fmt.Errorf("unexpected uid for user %s", owner)
	}
	gid, found, err := s.groupID(ctx, group)
	if err != nil {
		return 0, 0, err
	}
	if !found {
		return 0, 0, &InputError{fmt.Sprintf("%q is not a group on this server", group)}
	}
	if uid == 0 || gid == 0 {
		return 0, 0, &InputError{"the files of a folder from another server never appear to belong to root here; pick a share user and a group such as users"}
	}
	return uid, gid, nil
}

// RemoteGroups lists the groups an SMB folder's files may appear to belong
// to: every group but root's, by name, as getent lists them.
func (s *System) RemoteGroups(ctx context.Context) ([]string, error) {
	res, err := s.Runner.Run(ctx, "getent", []string{"group"}, "")
	if err != nil {
		return nil, s.scrub(fmt.Errorf("could not list the groups: %w", err))
	}
	if res.Code != 0 {
		return nil, fmt.Errorf("could not list the groups: getent exited %d", res.Code)
	}
	var out []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 3 || f[2] == "0" || !model.UserNameRe.MatchString(f[0]) {
			continue
		}
		out = append(out, f[0])
	}
	sort.Strings(out)
	return out, nil
}

// MountFailure is a mount that did not happen: the helper's own words and
// a plain hint for the common causes.
type MountFailure struct {
	// Said is what the mount helper or systemd said, a line or two.
	Said string
	// Hint says what is the likely cause and what to do; "" when diskyard
	// cannot tell.
	Hint string
}

func (e *MountFailure) Error() string {
	msg := "It did not connect"
	if e.Said != "" {
		msg += ": " + e.Said
	}
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	if e.Hint != "" {
		msg += " " + e.Hint
	}
	return msg
}

// mountHint words the common causes from what mount.cifs and mount.nfs
// say.
func mountHint(r model.Remote, said string) string {
	l := strings.ToLower(said)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(l, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("wrong fs type", "helper program", "unknown filesystem type"):
		if r.Protocol == model.RemoteSMB {
			return "The SMB mount helper is missing: install cifs-utils."
		}
		return "The NFS mount helper is missing: install nfs-common (Debian, Ubuntu) or nfs-utils (Arch)."
	case has("error(13)", "permission denied") && r.Protocol == model.RemoteSMB:
		return fmt.Sprintf("%s refused the user name or password; check both, and the domain if it needs one.", r.Server)
	case has("access denied by server"):
		return fmt.Sprintf("%s does not let this server mount %s; add this server's address to that export on %s.", r.Server, r.Export, r.Server)
	case has("error(2)", "no such file or directory"):
		if r.Protocol == model.RemoteSMB {
			return fmt.Sprintf("%s has no share called %s, or no such sub-folder in it; check the names.", r.Server, r.Share)
		}
		return fmt.Sprintf("%s does not export %s; check the path.", r.Server, r.Export)
	case has("error(112)", "error(113)", "error(115)", "error(110)", "host is down", "no route to host", "unable to find suitable address",
		"could not resolve", "failed to resolve", "name or service not known", "timed out", "timeout", "connection refused", "network is unreachable"):
		return fmt.Sprintf("%s could not be reached: check that it is on, that its name or address is right, and that this server may reach it.", r.Server)
	case has("error(95)", "operation not supported", "protocol not supported", "requested nfs version"):
		return "The server does not offer the version chosen; leave the version automatic."
	}
	return ""
}

// systemctl runs one systemctl command and turns a failure into an error.
func (s *System) systemctl(ctx context.Context, args ...string) error {
	res, err := s.remoteHost().Systemctl(ctx, args...)
	if err != nil {
		return s.scrub(err)
	}
	if res.Code != 0 {
		msg := strings.Join(strings.Fields(res.Stderr), " ")
		if msg == "" {
			msg = "exit status " + strconv.Itoa(res.Code)
		}
		return s.scrub(fmt.Errorf("systemctl %s failed: %s", args[0], msg))
	}
	return nil
}

// said is the mount helper's own words, a few lines at most, without
// systemd's own lines about the unit.
func said(text string) string {
	var keep []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Mounting ") || strings.HasPrefix(line, "Failed to mount ") ||
			strings.Contains(line, "Failed with result") || strings.HasPrefix(line, "Unmounting ") || strings.HasPrefix(line, "Unmounted ") ||
			strings.Contains(line, ": Deactivated successfully") {
			continue
		}
		keep = append(keep, line)
	}
	if len(keep) > 3 {
		keep = keep[len(keep)-3:]
	}
	out := strings.Join(keep, " ")
	if len(out) > 600 {
		out = out[:600] + "..."
	}
	return out
}

// bringUp starts the folder's mount and checks the mount table shows the
// right thing there; for a folder used on demand it then hands the folder
// to its automount unit. On failure the mount is stopped again.
func (s *System) bringUp(ctx context.Context, r model.Remote) error {
	name := r.UnitName()
	mount, auto := name+".mount", name+".automount"
	since := time.Now().Add(-time.Second)
	res, err := s.remoteHost().Systemctl(ctx, "start", "--", mount)
	if err != nil {
		return s.scrub(err)
	}
	if res.Code != 0 {
		text := s.remoteHost().Journal(ctx, mount, since)
		w := said(text)
		if w == "" {
			w = strings.Join(strings.Fields(res.Stderr), " ")
		}
		_ = s.systemctl(context.WithoutCancel(ctx), "stop", "--", mount) // leave nothing half done
		return &MountFailure{Said: s.Scrub(w), Hint: mountHint(r, w)}
	}
	mounts, err := s.mounts()
	if err != nil {
		_ = s.systemctl(context.WithoutCancel(ctx), "stop", "--", mount)
		return err
	}
	m, ok := topAt(mounts, r.MountPoint)
	if !ok || !sameSource(r, m) {
		_ = s.systemctl(context.WithoutCancel(ctx), "stop", "--", mount)
		got := "nothing"
		if ok {
			got = fmt.Sprintf("%s (%s)", m.Source, m.FSType)
		}
		return fmt.Errorf("systemd started %s, but the mount table shows %s at %s instead of %s", mount, got, r.MountPoint, r.Source())
	}
	if !r.OnDemand {
		if err := s.systemctl(ctx, "enable", "--", mount); err != nil {
			_ = s.systemctl(context.WithoutCancel(ctx), "stop", "--", mount)
			return err
		}
		return nil
	}
	// systemd will not start an automount on a folder that is mounted.
	if err := s.systemctl(ctx, "stop", "--", mount); err != nil {
		return err
	}
	if err := s.systemctl(ctx, "start", "--", auto); err != nil {
		return err
	}
	if err := s.systemctl(ctx, "enable", "--", auto); err != nil {
		_ = s.systemctl(context.WithoutCancel(ctx), "stop", "--", auto)
		return err
	}
	return nil
}

// remoteUnits are the folder's units, the automount first when it has
// one: the order they are stopped in.
func remoteUnits(r model.Remote) []string {
	if r.OnDemand {
		return []string{r.UnitName() + ".automount", r.UnitName() + ".mount"}
	}
	return []string{r.UnitName() + ".mount"}
}

// takeDown stops the folder's units and checks nothing of it is mounted
// any more. A folder in use stays mounted and is an error.
func (s *System) takeDown(ctx context.Context, r model.Remote) error {
	if err := s.systemctl(ctx, append([]string{"stop", "--"}, remoteUnits(r)...)...); err != nil {
		return s.inUse(r, err)
	}
	mounts, err := s.mounts()
	if err != nil {
		return err
	}
	for _, m := range mounts {
		if m.MountPoint == r.MountPoint && (isRemoteType(m.FSType) || m.FSType == "autofs") {
			return s.inUse(r, fmt.Errorf("%s is still mounted", r.MountPoint))
		}
	}
	return nil
}

func (s *System) inUse(r model.Remote, err error) error {
	msg := err.Error()
	if strings.Contains(strings.ToLower(msg), "busy") || strings.Contains(msg, "still mounted") {
		return &InputError{fmt.Sprintf("%s could not be disconnected: something on this server still has files open in it (%s). Close them, then try again.", r.MountPoint, s.Scrub(msg))}
	}
	return err
}

// writeUnits writes the folder's units: the mount unit, and the automount
// unit when it is used on demand (or removes one left from before).
func (s *System) writeUnits(req RemoteRequest) error {
	r := req.Remote
	name := r.UnitName()
	if err := s.mkdirAll(RemoteUnitDir, 0o755); err != nil {
		return err
	}
	if err := s.writeAtomic(remoteUnitPath(name+".mount"), []byte(render.RemoteMountUnit(&r, req.Spec)), 0o644); err != nil {
		return fmt.Errorf("could not write %s: %w", remoteUnitPath(name+".mount"), err)
	}
	auto := remoteUnitPath(name + ".automount")
	if r.OnDemand {
		if err := s.writeAtomic(auto, []byte(render.RemoteAutomountUnit(&r)), 0o644); err != nil {
			return fmt.Errorf("could not write %s: %w", auto, err)
		}
	} else if err := s.remove(auto); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not remove %s: %w", auto, err)
	}
	return nil
}

// removeUnits removes the folder's unit files, only diskyard's.
func (s *System) removeUnits(r model.Remote) error {
	var errs []error
	for _, unit := range []string{r.UnitName() + ".mount", r.UnitName() + ".automount"} {
		p := remoteUnitPath(unit)
		ours, err := s.isOurUnit(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			errs = append(errs, err)
			continue
		case !ours:
			errs = append(errs, fmt.Errorf("%s was not written by diskyard, so it was left alone", p))
			continue
		}
		if err := s.remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func checkRequest(req RemoteRequest) error {
	if err := req.Remote.Validate(); err != nil {
		return &InputError{err.Error()}
	}
	if err := checkSpec(req.Remote, req.Spec); err != nil {
		return &InputError{err.Error()}
	}
	return nil
}

// AddRemote makes the folder here (or checks the empty one there), writes
// the units, reloads systemd, connects and checks the mount table. Any
// failure takes everything away again. It returns whether it made the
// folder.
func (s *System) AddRemote(ctx context.Context, req RemoteRequest) (madeFolder bool, err error) {
	if err := checkRequest(req); err != nil {
		return false, err
	}
	r := req.Remote
	if err := s.RemoteConflicts(r, false); err != nil {
		return false, err
	}
	made, err := s.prepareMountPoint(r.MountPoint)
	if err != nil {
		return false, err
	}
	undo := func(failure error) error {
		bg := context.WithoutCancel(ctx)
		var left []string
		if err := s.removeUnits(r); err != nil {
			left = append(left, err.Error())
		}
		if err := s.systemctl(bg, "daemon-reload"); err != nil {
			left = append(left, err.Error())
		}
		if made {
			if err := s.removeMountPoint(r.MountPoint); err != nil {
				left = append(left, err.Error())
			}
		}
		if len(left) > 0 {
			return fmt.Errorf("%w (putting things back also failed: %s)", failure, s.Scrub(strings.Join(left, "; ")))
		}
		return failure
	}
	if err := s.writeUnits(req); err != nil {
		return false, undo(err)
	}
	if err := s.systemctl(ctx, "daemon-reload"); err != nil {
		return false, undo(err)
	}
	if err := s.bringUp(ctx, r); err != nil {
		return false, undo(err)
	}
	return made, nil
}

// ChangeRemote replaces a folder's settings: it disconnects the old one,
// writes the new units, connects and checks; on failure it puts the old
// units back and connects them again. The folder here and the protocol do
// not change.
func (s *System) ChangeRemote(ctx context.Context, old, next RemoteRequest) error {
	if err := checkRequest(old); err != nil {
		return err
	}
	if err := checkRequest(next); err != nil {
		return err
	}
	if old.Remote.MountPoint != next.Remote.MountPoint || old.Remote.Protocol != next.Remote.Protocol {
		return &InputError{"the folder here and the protocol cannot be changed; remove the folder and add it again"}
	}
	if err := s.RemoteConflicts(old.Remote, true); err != nil {
		return err
	}
	if err := s.takeDown(ctx, old.Remote); err != nil {
		return err
	}
	if err := s.systemctl(ctx, append([]string{"disable", "--"}, remoteUnits(old.Remote)...)...); err != nil {
		if rerr := s.bringUp(context.WithoutCancel(ctx), old.Remote); rerr != nil {
			return fmt.Errorf("%w (connecting it again also failed: %v)", err, rerr)
		}
		return err
	}
	restore := func(failure error) error {
		bg := context.WithoutCancel(ctx)
		var left []string
		if err := s.writeUnits(old); err != nil {
			left = append(left, err.Error())
		} else if err := s.systemctl(bg, "daemon-reload"); err != nil {
			left = append(left, err.Error())
		} else if err := s.bringUp(bg, old.Remote); err != nil {
			left = append(left, "the old settings did not connect either: "+err.Error())
		}
		if len(left) > 0 {
			return fmt.Errorf("%w (the old settings were put back, but: %s)", failure, s.Scrub(strings.Join(left, "; ")))
		}
		return failure
	}
	if err := s.writeUnits(next); err != nil {
		return restore(err)
	}
	if err := s.systemctl(ctx, "daemon-reload"); err != nil {
		return restore(err)
	}
	if err := s.bringUp(ctx, next.Remote); err != nil {
		return restore(err)
	}
	return nil
}

// RemoveRemote disconnects the folder, disables and removes its units and
// the folder here if diskyard made it. A folder something still uses stays
// connected and is refused.
func (s *System) RemoveRemote(ctx context.Context, req RemoteRequest) error {
	if err := checkRequest(req); err != nil {
		return err
	}
	r := req.Remote
	if err := s.RemoteConflicts(r, true); err != nil {
		return err
	}
	if err := s.takeDown(ctx, r); err != nil {
		return err
	}
	if err := s.systemctl(ctx, append([]string{"disable", "--"}, remoteUnits(r)...)...); err != nil {
		return err
	}
	if err := s.removeUnits(r); err != nil {
		return err
	}
	if err := s.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if req.MadeFolder {
		if err := s.removeMountPoint(r.MountPoint); err != nil {
			return fmt.Errorf("disconnected and its units removed, but %w", err)
		}
	}
	return nil
}

// ConnectRemote tries to connect a folder that is not connected now.
func (s *System) ConnectRemote(ctx context.Context, req RemoteRequest) error {
	if err := checkRequest(req); err != nil {
		return err
	}
	if err := s.RemoteConflicts(req.Remote, true); err != nil {
		return err
	}
	if _, err := s.lstat(remoteUnitPath(req.Remote.UnitName() + ".mount")); err != nil {
		return &InputError{fmt.Sprintf("the unit %s is missing; remove the folder and add it again", remoteUnitPath(req.Remote.UnitName()+".mount"))}
	}
	mounts, err := s.mounts()
	if err != nil {
		return err
	}
	if m, ok := topAt(mounts, req.Remote.MountPoint); ok && isRemoteType(m.FSType) {
		if sameSource(req.Remote, m) {
			return nil
		}
		return &InputError{fmt.Sprintf("%s has %s mounted on it, which is not this folder; unmount it first", req.Remote.MountPoint, m.Source)}
	}
	if req.Remote.OnDemand {
		_ = s.systemctl(ctx, "stop", "--", req.Remote.UnitName()+".automount") // started again by bringUp
	}
	return s.bringUp(ctx, req.Remote)
}

// --- reading ---

// Remote folder states.
const (
	RemoteConnected = "connected"
	// RemoteWaiting is a folder used on demand that nobody has opened
	// since it was last disconnected.
	RemoteWaiting = "waiting"
	RemoteDown    = "down"
	// RemoteNotAnswering is mounted, but the server does not answer.
	RemoteNotAnswering = "not-answering"
	// RemoteOther is something else mounted at the folder.
	RemoteOther = "other"
)

// RemoteState is how one remote folder is now.
type RemoteState struct {
	State string
	// Problem says in a sentence what is wrong; "" when nothing is.
	Problem string
	Space   *RemoteSpace
}

// statfsWait is how long a read waits for a server to say how full the
// folder is before it calls it not answering.
var statfsWait = 3 * time.Second

// statfsGuard keeps one size read per folder at a time: a read of a dead
// NFS server can block for good, and a page read every minute must not
// pile up one stuck thread after another.
var statfsGuard = struct {
	sync.Mutex
	busy map[string]bool
}{busy: map[string]bool{}}

func (s *System) boundedStatfs(path string) (RemoteSpace, bool, error) {
	key := s.HostPath(path)
	statfsGuard.Lock()
	if statfsGuard.busy[key] {
		statfsGuard.Unlock()
		return RemoteSpace{}, false, nil
	}
	statfsGuard.busy[key] = true
	statfsGuard.Unlock()
	type answer struct {
		sp  RemoteSpace
		err error
	}
	ch := make(chan answer, 1)
	host := s.remoteHost()
	go func() {
		sp, err := host.Statfs(key)
		statfsGuard.Lock()
		delete(statfsGuard.busy, key)
		statfsGuard.Unlock()
		ch <- answer{sp, err}
	}()
	t := time.NewTimer(statfsWait)
	defer t.Stop()
	select {
	case a := <-ch:
		return a.sp, true, a.err
	case <-t.C:
		return RemoteSpace{}, false, nil
	}
}

// RemoteStates reads how each folder is now: from the mount table, never
// from systemd's word, and the size of each one connected, bounded so a
// server that does not answer never holds the read up for long.
func (s *System) RemoteStates(ctx context.Context, list []model.Remote) ([]RemoteState, error) {
	mounts, err := s.mounts()
	if err != nil {
		return nil, err
	}
	out := make([]RemoteState, len(list))
	for i, r := range list {
		out[i] = s.remoteState(ctx, r, mounts)
	}
	return out, nil
}

func (s *System) remoteState(ctx context.Context, r model.Remote, mounts []Mount) RemoteState {
	unit := r.UnitName() + ".mount"
	if _, err := s.lstat(remoteUnitPath(unit)); err != nil {
		return RemoteState{State: RemoteDown, Problem: fmt.Sprintf("%s is not connected: its unit %s is missing. Remove the folder and add it again.", r.MountPoint, remoteUnitPath(unit))}
	}
	m, ok := topAt(mounts, r.MountPoint)
	switch {
	case ok && sameSource(r, m):
		sp, answered, err := s.boundedStatfs(r.MountPoint)
		switch {
		case !answered:
			return RemoteState{State: RemoteNotAnswering, Problem: fmt.Sprintf("%s is connected, but %s does not answer; files there cannot be read until it does. Check that %s is on and reachable.", r.MountPoint, r.Server, r.Server)}
		case err != nil:
			return RemoteState{State: RemoteNotAnswering, Problem: s.Scrub(fmt.Sprintf("%s is connected, but reading it failed: %v. Check that %s is on and reachable.", r.MountPoint, err, r.Server))}
		}
		return RemoteState{State: RemoteConnected, Space: &sp}
	case ok && m.FSType == "autofs" && r.OnDemand:
		return RemoteState{State: RemoteWaiting}
	case ok:
		return RemoteState{State: RemoteOther, Problem: fmt.Sprintf("%s has %s (%s) mounted on it, not %s; unmount that, then use Connect.", r.MountPoint, m.Source, m.FSType, r.Source())}
	}
	msg := fmt.Sprintf("%s is not connected to %s.", r.MountPoint, r.Server)
	if r.OnDemand {
		msg = fmt.Sprintf("%s is not connected to %s and is not set to connect when used.", r.MountPoint, r.Server)
	}
	if w := said(s.remoteHost().Journal(ctx, unit, time.Now().Add(-7*24*time.Hour))); w != "" {
		msg += " The last attempt said: " + s.Scrub(w)
		if !strings.HasSuffix(msg, ".") {
			msg += "."
		}
		if h := mountHint(r, w); h != "" {
			msg += " " + h
		}
	} else {
		msg += fmt.Sprintf(" Check that %s is on and reachable, then use Connect.", r.Server)
	}
	return RemoteState{State: RemoteDown, Problem: msg}
}

// OutsideMount is an SMB or NFS mount diskyard did not make: from
// /etc/fstab or by hand. It is shown, never changed.
type OutsideMount struct {
	Source     string `json:"source"`
	MountPoint string `json:"mountPoint"`
	FSType     string `json:"type"`
}

// OutsideRemotes lists the SMB and NFS mounts in the mount table at a
// folder no remote folder of diskyard's is at. Only what is mounted now: a
// line in /etc/fstab for a server that is off is not listed.
func (s *System) OutsideRemotes(list []model.Remote) ([]OutsideMount, error) {
	mounts, err := s.mounts()
	if err != nil {
		return nil, err
	}
	ours := map[string]bool{}
	for _, r := range list {
		ours[r.MountPoint] = true
	}
	out := []OutsideMount{}
	seen := map[string]bool{}
	for _, m := range mounts {
		if !isRemoteType(m.FSType) || ours[m.MountPoint] || seen[m.MountPoint] {
			continue
		}
		seen[m.MountPoint] = true
		shown, ok := s.shown(s.HostPath(m.MountPoint))
		if !ok {
			continue
		}
		out = append(out, OutsideMount{Source: m.Source, MountPoint: shown, FSType: m.FSType})
	}
	return out, nil
}

// RemoteTools says whether each protocol's mount helper is installed, and
// if not, how to install it on this distribution.
func (s *System) RemoteTools() map[string]RemoteTool {
	ids := s.osIDs()
	debian := ids["debian"] || ids["ubuntu"]
	arch := ids["arch"]
	out := map[string]RemoteTool{}
	for proto, fstype := range map[string]string{model.RemoteSMB: "cifs", model.RemoteNFS: "nfs"} {
		t := RemoteTool{Installed: s.remoteHost().Helper(fstype)}
		pkg := "cifs-utils"
		if proto == model.RemoteNFS {
			pkg = "nfs-common"
			if arch {
				pkg = "nfs-utils"
			}
		}
		t.Package = pkg
		switch {
		case debian:
			t.Install = "apt install " + pkg
		case arch:
			t.Install = "pacman -S " + pkg
		case proto == model.RemoteNFS:
			t.Package = "nfs-common or nfs-utils"
		}
		out[proto] = t
	}
	return out
}

// RemoteTool is one protocol's mount helper.
type RemoteTool struct {
	Installed bool `json:"installed"`
	// Package is the distribution's package that has it; Install the
	// command that installs it, "" when the distribution is not known.
	Package string `json:"package"`
	Install string `json:"install"`
}
