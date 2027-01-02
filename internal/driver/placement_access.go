//go:build linux

package driver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Exclusive-access observation for the safe mover (issue #14, "Obtain
// exclusive access"). Nothing here is a proof of exclusivity in itself:
// an open-file scan, an idle export or a quiet second only show who is
// reachable right now. The mover still needs the client flush, the
// disconnect and the export withdrawal before it may touch a file.
// This library only observes. It never kills, unmounts or disconnects.

// AccessStatus is the verdict for one observation category. Unknown means
// the evidence was incomplete, which is never a permission to move.
type AccessStatus string

const (
	AccessClear   AccessStatus = "clear"
	AccessInUse   AccessStatus = "in_use"
	AccessUnknown AccessStatus = "unknown"
)

// AccessItem is one handle, route or client that can still reach the
// directories, with the identifying details an admin needs to chase it.
type AccessItem struct {
	Kind       string `json:"kind"` // process_open|process_deleted|process_cwd|process_root|process_map|bind_mount|mergerfs_view|container_mount|loop_backed|swap_file|smb_session|smb_open_file|smb_lock|nfs_export|nfs_client
	PID        int    `json:"pid,omitempty"`
	Command    string `json:"command,omitempty"`
	Path       string `json:"path,omitempty"`
	MountPoint string `json:"mountPoint,omitempty"`
	RootPath   string `json:"rootPath,omitempty"`
	Device     string `json:"device,omitempty"`
	Client     string `json:"client,omitempty"`
	Share      string `json:"share,omitempty"`
	Export     string `json:"export,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

type AccessCategory struct {
	Status AccessStatus `json:"status"`
	Reason string       `json:"reason,omitempty"`
	Notes  []string     `json:"notes,omitempty"`
	Items  []AccessItem `json:"items"`
	done   bool
}

func (c *AccessCategory) add(item AccessItem) { c.Items = append(c.Items, item) }

func (c *AccessCategory) note(format string, a ...any) {
	c.Notes = append(c.Notes, fmt.Sprintf(format, a...))
}

// setFinal records a verdict the scanner has already earned, such as an
// export that is published but whose writers cannot be proven absent:
// that is cannot tell even though items were listed.
func (c *AccessCategory) setFinal(status AccessStatus, reason string) {
	c.Status, c.Reason, c.done = status, reason, true
}

// finish decides the category verdict. Any missed observation makes the
// category unknown; a found user makes it in use regardless of gaps.
func (c *AccessCategory) finish() {
	if c.done {
		return
	}
	switch {
	case len(c.Items) > 0:
		c.Status = AccessInUse
	case len(c.Notes) > 0:
		if c.Reason == "" {
			c.Reason = strings.Join(c.Notes, "; ")
		}
		c.Status = AccessUnknown
	default:
		c.Status = AccessClear
	}
}

type AccessReport struct {
	CheckedDirectories []string       `json:"checkedDirectories"`
	Exclusive          bool           `json:"exclusive"`
	Processes          AccessCategory `json:"processes"`
	Mounts             AccessCategory `json:"mounts"`
	Block              AccessCategory `json:"block"`
	Samba              AccessCategory `json:"samba"`
	NFS                AccessCategory `json:"nfs"`
}

func (r *AccessReport) categories() []*AccessCategory {
	return []*AccessCategory{&r.Processes, &r.Mounts, &r.Block, &r.Samba, &r.NFS}
}

// AccessObserver reports who can still reach files under a set of
// physical directories. ProcRoot, SysRoot and Run are seams for tests;
// the zero value uses the real /proc and /sys and execs commands.
type AccessObserver struct {
	ProcRoot string
	SysRoot  string
	Run      func(ctx context.Context, name string, arg ...string) ([]byte, error)
	// Branches reads the branch directories of the mergerfs view mounted at
	// a path. nil asks mergerfs itself.
	Branches func(mountPoint string) ([]string, error)
	// countOps, when set, receives how many filesystem calls placing
	// handles took (see accessPlacer.ops).
	countOps *int
	// kept names the mergerfs mounts, by device, that a window keeps out of
	// the directories by covering them (placement_cover_linux.go). Their
	// mounts, shares and exports are no way in; what their mergerfs process
	// still has open counts as any process's does.
	kept map[uint64]bool
}

// mergerfsBranches asks a mergerfs mount for its branches through its
// control file. The mount table cannot answer: with fsname= set, as every
// view Diskyard mounts has, it shows that name in place of the branches.
func mergerfsBranches(mountPoint string) ([]string, error) {
	entries, err := mergerfsBranchEntries(mountPoint)
	var out []string
	for _, b := range entries {
		// A branch may carry its mode and floor: /mnt/disk1=RW,1234.
		if dir, _, _ := strings.Cut(b, "="); dir != "" {
			out = append(out, dir)
		}
	}
	return out, err
}

// mergerfsBranchEntries reads a mounted view's branches from its control file
// as mergerfs prints them, each with its mode and floor where it has them.
func mergerfsBranchEntries(mountPoint string) ([]string, error) {
	buf := make([]byte, 64<<10)
	var n int
	var err error
	// The control file is always there, but a lookup of it can fail for a
	// moment (seen while an NFS client hammered a view whose branches had
	// just been changed).
	for try := 0; ; try++ {
		n, err = unix.Getxattr(filepath.Join(mountPoint, ".mergerfs"), "user.mergerfs.branches", buf)
		transient := errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESTALE) || errors.Is(err, unix.EINTR)
		if !transient || try == 5 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, b := range strings.Split(strings.TrimRight(string(buf[:n]), "\x00"), ":") {
		if b != "" {
			out = append(out, b)
		}
	}
	return out, nil
}

// keeping is the observer for a window that keeps the pools in kept out of
// the directories.
func (o AccessObserver) keeping(kept map[uint64]bool) accessChecker {
	o.kept = kept
	return o
}

func NewAccessObserver() AccessObserver {
	return AccessObserver{ProcRoot: "/proc", SysRoot: "/sys", Run: runCommand}
}

func runCommand(ctx context.Context, name string, arg ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, arg...).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

// CheckExclusiveAccess inspects every channel that can still reach dirs:
// local processes in all visible mount namespaces, other mounts, loop
// devices and swap files, Samba and NFS. Any category that cannot be
// cleared, or cannot be told, makes the report not exclusive.
func (o AccessObserver) CheckExclusiveAccess(ctx context.Context, dirs []string) (*AccessReport, error) {
	if len(dirs) == 0 {
		return nil, errors.New("placement access check: no directories given")
	}
	if o.ProcRoot == "" {
		o.ProcRoot = "/proc"
	}
	if o.SysRoot == "" {
		o.SysRoot = "/sys"
	}
	r := &AccessReport{CheckedDirectories: dirs}
	for _, c := range r.categories() {
		c.Items = []AccessItem{}
	}
	mounts, mountErr := parseAccessMounts(o.proc("self", "mountinfo"))
	mounts = withoutCovers(mounts)
	targets, err := collectAccessTargets(dirs)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		t.maj, t.min = majorMinor(t.dev)
		t.root, t.base = dirWithinFilesystem(mounts, t.path)
		if t.base != nil {
			// The mount table numbers a filesystem by its superblock; a
			// Btrfs subvolume's own stat number is not that one.
			t.maj, t.min = t.base.maj, t.base.min
		}
	}
	placer := newAccessPlacer(targets)
	defer placer.close()
	if o.countOps != nil {
		defer func() { *o.countOps = placer.ops }()
	}
	views := o.scanMounts(ctx, r, mounts, mountErr, targets)
	o.scanProcesses(ctx, r, placer)
	o.scanBlock(r, placer)
	o.scanSamba(ctx, r, targets, views)
	o.scanNFS(ctx, r, targets, views, placer.filesystemDevs())
	for _, c := range r.categories() {
		c.finish()
	}
	r.Exclusive = !slices.ContainsFunc(r.categories(), func(c *AccessCategory) bool { return c.Status != AccessClear })
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r, nil
}

func (o AccessObserver) proc(parts ...string) string {
	return filepath.Join(append([]string{o.ProcRoot}, parts...)...)
}

// accessTarget is one requested directory. Handles are placed under it
// by the kernel's own ancestry of the file (see accessPlacer), not by
// reading the tree: nothing under the directory is listed or stat'd.
type accessTarget struct {
	path     string
	root     string // path of the directory inside its own filesystem, "" when unknown
	dev, ino uint64
	maj, min uint32       // its filesystem's number in the mount table
	base     *accessMount // the mount that presents the directory itself
}

func collectAccessTargets(dirs []string) ([]*accessTarget, error) {
	var targets []*accessTarget
	for _, dir := range dirs {
		var st unix.Stat_t
		if err := unix.Stat(placementDirPath(dir), &st); err != nil {
			return nil, fmt.Errorf("placement access check: %s: %w", dir, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return nil, fmt.Errorf("placement access check: %s is not a directory", dir)
		}
		targets = append(targets, &accessTarget{path: filepath.Clean(dir), dev: uint64(st.Dev), ino: st.Ino})
	}
	return targets, nil
}

// targetForPath is the fallback for a backing file the kernel still
// names but that can no longer be stat'd: a path stated in this
// namespace still says where it lives.
func targetForPath(targets []*accessTarget, p string) *accessTarget {
	for _, t := range targets {
		if underPath(p, t.path) {
			return t
		}
	}
	return nil
}

func majorMinor(dev uint64) (uint32, uint32) {
	return unix.Major(dev), unix.Minor(dev)
}

type accessMount struct {
	id         uint64
	maj, min   uint32
	root       string
	mountPoint string
	fstype     string
	source     string
}

var mountUnescape = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func parseAccessMounts(path string) ([]accessMount, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []accessMount
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		dash := slices.Index(f, "-")
		if len(f) < 6 || dash < 2 || dash+3 > len(f)-1 {
			continue
		}
		maj, min, ok := parseDev(f[2])
		if !ok {
			continue
		}
		id, _ := strconv.ParseUint(f[0], 10, 64)
		out = append(out, accessMount{id: id, maj: maj, min: min, root: mountUnescape.Replace(f[3]), mountPoint: mountUnescape.Replace(f[4]), fstype: f[dash+1], source: f[dash+2]})
	}
	return out, nil
}

func mountKey(m accessMount) string {
	return fmt.Sprintf("%d:%d %s %s", m.maj, m.min, m.root, m.mountPoint)
}

func parseDev(s string) (uint32, uint32, bool) {
	maj, min, ok := strings.Cut(s, ":")
	if !ok {
		return 0, 0, false
	}
	a, err1 := strconv.ParseUint(maj, 10, 32)
	b, err2 := strconv.ParseUint(min, 10, 32)
	return uint32(a), uint32(b), err1 == nil && err2 == nil
}

// dirWithinFilesystem locates dir inside its own filesystem, which is
// what identifies the same content in another mount's "root" field, and
// returns the mount that presents it.
func dirWithinFilesystem(mounts []accessMount, dir string) (string, *accessMount) {
	best := -1
	for i, m := range mounts {
		if underPath(dir, m.mountPoint) && (best < 0 || len(m.mountPoint) > len(mounts[best].mountPoint)) {
			best = i
		}
	}
	if best < 0 {
		return "", nil
	}
	m := mounts[best]
	return filepath.Join(m.root, strings.TrimPrefix(dir, m.mountPoint)), &mounts[best]
}

// exposes reports whether this mount makes the target reachable under
// another name: a bind of the directory (or of the whole filesystem),
// or a mergerfs view built on branches under it.
func (m accessMount) exposes(t *accessTarget) bool {
	if m.isMergerfs() {
		// Without fsname= the kernel shows the branch list, without
		// leading slashes. scanMounts asks mergerfs itself first.
		return m.hasBranchUnder(strings.Split(m.source, ":"), t)
	}
	if m.maj != t.maj || m.min != t.min || t.root == "" {
		return false
	}
	return underPath(m.root, t.root) || underPath(t.root, m.root)
}

func (m accessMount) isMergerfs() bool {
	return m.fstype == "fuse.mergerfs" || m.fstype == "mergerfs"
}

// hasBranchUnder reports whether one of a view's branches is the target, is
// inside it, or contains it.
func (m accessMount) hasBranchUnder(branches []string, t *accessTarget) bool {
	return slices.ContainsFunc(branches, func(b string) bool {
		b = "/" + strings.TrimPrefix(b, "/")
		return underPath(b, t.path) || underPath(t.path, b)
	})
}

// scanMounts lists every other way the directories are mounted: binds,
// mergerfs views and, from /proc/*/mountinfo, mounts inside container
// namespaces, matched by device and root path instead of by name. The
// returned views are the aliases visible in this namespace, used to
// attribute SMB shares and NFS exports that sit on a merged view.
func (o AccessObserver) scanMounts(ctx context.Context, r *AccessReport, host []accessMount, hostErr error, targets []*accessTarget) []string {
	c := &r.Mounts
	seen := map[string]bool{}
	for _, t := range targets {
		if t.base != nil {
			seen[mountKey(*t.base)] = true // the directory's own mount is not an alias
		}
	}
	var views []string
	report := func(m accessMount, kind string, pid int, cmd string, isView bool) {
		key := mountKey(m)
		if seen[key] {
			return
		}
		seen[key] = true
		c.add(AccessItem{Kind: kind, PID: pid, Command: cmd, MountPoint: m.mountPoint, RootPath: m.root, Detail: m.fstype + " " + m.source})
		if isView {
			views = append(views, m.mountPoint)
		}
	}
	readBranches := o.Branches
	if readBranches == nil {
		readBranches = mergerfsBranches
	}
	// scan returns thread, or what threadOf names instead once thread has ended.
	scan := func(mounts []accessMount, thread string, pid int, cmd string, inHost bool) string {
		for _, m := range mounts {
			var branches []string
			branchesKnown := false
			if m.isMergerfs() {
				if o.kept[unix.Mkdev(m.maj, m.min)] {
					continue
				}
				// Seen from the namespace that has it mounted.
				at := m.mountPoint
				if !inHost {
					at = filepath.Join(o.proc(thread, "root"), m.mountPoint)
				}
				var err error
				branches, err = readBranches(at)
				if err != nil && !inHost {
					if next := o.threadOf(strconv.Itoa(pid)); next != thread {
						return next
					}
				}
				if err == nil {
					branchesKnown = true
				} else if !strings.Contains(m.source, "/") && !seen["unread "+mountKey(m)] {
					// Neither mergerfs nor the mount table names its branches.
					seen["unread "+mountKey(m)] = true
					c.note("cannot read the branches of the merged view at %s (%s): %v", m.mountPoint, m.source, err)
				}
			}
			for _, t := range targets {
				if m.mountPoint == t.path {
					continue
				}
				if branchesKnown {
					if !m.hasBranchUnder(branches, t) {
						continue
					}
				} else if !m.exposes(t) {
					continue
				}
				kind := "bind_mount"
				if m.isMergerfs() {
					kind = "mergerfs_view"
				} else if !inHost {
					kind = "container_mount"
				}
				report(m, kind, pid, cmd, inHost)
			}
		}
		return thread
	}
	scan(host, "", 0, "", true)
	pids, err := os.ReadDir(o.ProcRoot)
	if err != nil {
		c.note("cannot list %s: %v", o.ProcRoot, err)
		return views
	}
	for _, e := range pids {
		if ctx.Err() != nil || !isPid(e.Name()) {
			continue
		}
		thread := o.threadOf(e.Name())
		for tries := 0; thread != ""; tries++ {
			if tries == 10 {
				c.note("pid %s: its threads end before their mounts are read", e.Name())
				break
			}
			mounts, err := parseAccessMounts(o.proc(thread, "mountinfo"))
			var next string
			if err == nil {
				next = scan(mounts, thread, mustAtoi(e.Name()), accessCommand(o.proc(thread)), false)
			} else {
				next = o.threadOf(e.Name())
			}
			if next != thread { // it ended just now
				thread = next
				continue
			}
			if err != nil && alive(err) {
				c.note("pid %s: cannot read mountinfo: %v", e.Name(), err)
			}
			break
		}
	}
	if hostErr != nil {
		c.note("cannot read %s: %v", o.proc("self", "mountinfo"), hostErr)
	}
	return views
}

// scanProcesses walks every process visible to root: its open files,
// working directory, root and memory mappings. Each is placed by the
// kernel's own ancestry of the file (accessPlacer), so it holds through
// bind mounts, container namespaces and names changed while open, at a
// cost that follows the open files of the machine. Stopped processes
// are included: a SIGSTOP'd writer still owns its handles.
func (o AccessObserver) scanProcesses(ctx context.Context, r *AccessReport, p *accessPlacer) {
	c := &r.Processes
	gaps := &accessGaps{c: c}
	defer gaps.finish(p)
	pids, err := os.ReadDir(o.ProcRoot)
	if err != nil {
		c.note("cannot list %s: %v", o.ProcRoot, err)
		return
	}
	for _, e := range pids {
		if ctx.Err() != nil || !isPid(e.Name()) {
			continue
		}
		// The thread that was read can have ended since, and the others go on.
		for thread := o.threadOf(e.Name()); thread != ""; {
			o.scanProcess(thread, mustAtoi(e.Name()), c, p, gaps)
			next := o.threadOf(e.Name())
			if next == thread {
				break
			}
			thread = next
		}
	}
}

// scanProcess is scanProcesses for process pid, as thread shows it (threadOf).
func (o AccessObserver) scanProcess(thread string, pid int, c *AccessCategory, p *accessPlacer, gaps *accessGaps) {
	base := o.proc(thread)
	cmd := accessCommand(base)
	// check places one handle and reports what it found. A handle
	// that cannot be placed and is still there is a gap.
	check := func(link, what string, report func(t *accessTarget, h *accessHandle)) {
		h, err := p.handleAt(link, readLink(link), thread, base)
		if err != nil {
			if alive(err) {
				c.note("pid %d (%s): cannot stat %s: %v", pid, cmd, what, err)
			}
			return
		}
		if !p.onTarget(h) {
			return
		}
		switch pl := p.place(h); pl.where {
		case placeUnder:
			report(pl.t, h)
		case placeUnknown:
			// A process that exited took its handles with it.
			if _, err := os.Lstat(link); err == nil || alive(err) {
				gaps.unplaced(h, pl, func(t *accessTarget) { report(t, h) },
					"pid %d (%s): cannot tell whether %s (%s) is under a checked directory: %s", pid, cmd, what, h.recorded, pl.why)
			}
		}
	}
	fds, err := os.ReadDir(base + "/fd")
	if err != nil {
		if alive(err) {
			c.note("pid %d (%s): cannot read fd: %v", pid, cmd, err)
		}
		return
	}
	for _, fd := range fds {
		if pid == os.Getpid() && isCoverHandle(mustAtoi(fd.Name())) {
			continue // the window's own way beneath a cover
		}
		check(base+"/fd/"+fd.Name(), "fd "+fd.Name(), func(t *accessTarget, h *accessHandle) {
			item := AccessItem{Kind: "process_open", PID: pid, Command: cmd, Path: h.recorded, Detail: "fd " + fd.Name() + " under " + t.path}
			if h.nlink == 0 && !h.isDir() {
				item.Kind = "process_deleted"
				item.Path, _ = strings.CutSuffix(h.recorded, " (deleted)")
				item.Detail += ", unlinked while open"
			}
			c.add(item)
		})
	}
	for _, w := range []struct{ name, kind string }{{"cwd", "process_cwd"}, {"root", "process_root"}} {
		check(base+"/"+w.name, w.name, func(t *accessTarget, h *accessHandle) {
			c.add(AccessItem{Kind: w.kind, PID: pid, Command: cmd, Path: h.recorded, Detail: w.name + " under " + t.path})
		})
	}
	o.scanMaps(base, thread, pid, cmd, c, p, gaps)
}

// scanMaps places executable and library mappings. maps names each
// mapped file by its filesystem's number, its inode and the name the
// kernel records; map_files, readable with CAP_SYS_ADMIN, opens the
// mapped file itself. Without it, the recorded name must lead to that
// very inode, or the mapping is a gap.
func (o AccessObserver) scanMaps(base, pidName string, pid int, cmd string, c *AccessCategory, p *accessPlacer, gaps *accessGaps) {
	f, err := os.Open(base + "/maps")
	if err != nil {
		if alive(err) {
			c.note("pid %d (%s): cannot read maps: %v", pid, cmd, err)
		}
		return
	}
	defer f.Close()
	seen := map[fileKey]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		header, name, found := strings.Cut(sc.Text(), "/")
		if !found {
			continue
		}
		fl := strings.Fields(header)
		if len(fl) != 5 {
			continue
		}
		maj, min, ok := strings.Cut(fl[3], ":")
		a, err1 := strconv.ParseUint(maj, 16, 32)
		b, err2 := strconv.ParseUint(min, 16, 32)
		ino, err3 := strconv.ParseUint(fl[4], 10, 64)
		if !ok || err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		key := fileKey{uint64(unix.Mkdev(uint32(a), uint32(b))), ino}
		if key.ino == 0 || seen[key] {
			continue
		}
		seen[key] = true
		recorded := "/" + name
		h, err := p.handleAt(base+"/map_files/"+fl[0], recorded, pidName, base)
		if err != nil {
			h = &accessHandle{recorded: recorded, pid: pidName, procBase: base, sbDev: key.dev, ino: key.ino, mode: unix.S_IFREG}
		}
		if !p.sbDevs[key.dev] && !(h.devKnown && p.onTarget(h)) {
			continue
		}
		path, _ := strings.CutSuffix(recorded, " (deleted)")
		report := func(t *accessTarget) {
			c.add(AccessItem{Kind: "process_map", PID: pid, Command: cmd, Path: path, Detail: "memory mapping under " + t.path})
		}
		switch pl := p.place(h); pl.where {
		case placeUnder:
			report(pl.t)
		case placeUnknown:
			if _, err := os.Stat(base); err == nil || alive(err) {
				gaps.unplaced(h, pl, report, "pid %d (%s): cannot tell whether the mapping of %s is under a checked directory: %s", pid, cmd, recorded, pl.why)
			}
		}
	}
}

func isPid(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0
}

func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// threadOf names the directory under /proc that shows what process pid has
// open: its own or, once its first thread has ended before the others, that of
// one that goes on. /proc/PID shows a zombie without files or mounts then,
// although the process has both. "" means that all of it has ended: a machine
// littered with defunct children can still report exclusive.
func (o AccessObserver) threadOf(pid string) string {
	if !o.ended(pid) {
		return pid
	}
	threads, err := os.ReadDir(o.proc(pid, "task"))
	if err != nil && alive(err) {
		return pid // reading it says what is wrong
	}
	for _, t := range threads {
		if name := filepath.Join(pid, "task", t.Name()); !o.ended(name) {
			return name
		}
	}
	return ""
}

// ended reports a thread that has let go of its files and mounts: one that is
// gone, a zombie, or one about to be, for which the kernel has no mounts to show any more and
// says EINVAL. It lets go of the files before that. A stat that cannot be read
// is a sign of neither, so a real reading gap still surfaces.
func (o AccessObserver) ended(thread string) bool {
	stat, err := os.ReadFile(o.proc(thread, "stat"))
	if state, _ := threadState(stat); err == nil && (state == 'Z' || state == 'X') {
		return true
	}
	f, err := os.Open(o.proc(thread, "mountinfo"))
	if err == nil {
		_ = f.Close()
		return false
	}
	if errors.Is(err, unix.EINVAL) {
		return true
	}
	_, err = os.Stat(o.proc(thread)) // reaped by now
	return err != nil && !alive(err)
}

// threadExiting is the kernel's PF_EXITING flag: set just before a thread
// lets go of its files, while its state still says that it runs.
const threadExiting = 0x4

// threadState reads the state letter and the kernel's flags from a thread's
// stat; 0 for what is not there.
func threadState(stat []byte) (state byte, flags uint64) {
	// They follow the (possibly space-and-paren bearing) comm field, so
	// count from the last ')'.
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(fields) > 0 {
		state = fields[0][0]
	}
	if len(fields) > 6 {
		flags, _ = strconv.ParseUint(string(fields[6]), 10, 64)
	}
	return state, flags
}

// alive distinguishes a process that vanished mid-scan (normal) from a
// real reading gap, which must leave the category unable to clear.
func alive(err error) bool {
	return !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ESRCH)
}

func readLink(p string) string {
	s, _ := os.Readlink(p)
	return s
}

func accessCommand(base string) string {
	if b, err := os.ReadFile(base + "/cmdline"); err == nil {
		if parts := strings.FieldsFunc(string(b), func(r rune) bool { return r == 0 }); len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}
	if b, err := os.ReadFile(base + "/comm"); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

// scanBlock reports loop devices and swap files whose backing file is
// under a checked directory. A loop-backed image is writable through
// the block device even while nothing has it open. The kernel names
// backing files from this process's root; one that cannot be found
// there cannot be placed, which is unknown.
func (o AccessObserver) scanBlock(r *AccessReport, p *accessPlacer) {
	c := &r.Block
	gaps := &accessGaps{c: c}
	defer gaps.finish(p)
	backing := func(path, what string, report func(t *accessTarget, path string)) {
		h, err := p.handleAt(path, path, "self", kernelProc+"/self")
		if err != nil {
			gone, deleted := strings.CutSuffix(path, " (deleted)")
			if t := targetForPath(p.targets, gone); t != nil {
				report(t, gone)
				return
			}
			if deleted {
				gaps.add("%s: its backing file %s was deleted and cannot be placed", what, gone)
			} else {
				gaps.add("%s: cannot stat its backing file %s: %v", what, path, err)
			}
			return
		}
		h.ourRoot = true
		if !p.onTarget(h) {
			return
		}
		switch pl := p.place(h); pl.where {
		case placeUnder:
			report(pl.t, path)
		case placeUnknown:
			gaps.unplaced(h, pl, func(t *accessTarget) { report(t, path) },
				"%s: cannot tell whether its backing file %s is under a checked directory: %s", what, path, pl.why)
		}
	}
	loops, err := os.ReadDir(o.SysRoot + "/block")
	if err != nil {
		c.note("cannot list %s/block: %v", o.SysRoot, err)
	} else {
		for _, l := range loops {
			if !strings.HasPrefix(l.Name(), "loop") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(o.SysRoot, "block", l.Name(), "loop", "backing_file"))
			if err != nil {
				if alive(err) && !errors.Is(err, unix.ENODEV) { // else detached just now
					c.note("%s: cannot read backing_file: %v", l.Name(), err)
				}
				continue
			}
			path := strings.TrimSuffix(string(raw), "\n")
			if path == "" {
				continue
			}
			backing(path, "/dev/"+l.Name(), func(t *accessTarget, path string) {
				c.add(AccessItem{Kind: "loop_backed", Device: "/dev/" + l.Name(), Path: path, Detail: "loop device over a file under " + t.path})
			})
		}
	}
	data, err := os.ReadFile(o.proc("swaps"))
	if err != nil {
		if alive(err) {
			c.note("cannot read %s: %v", o.proc("swaps"), err)
		}
		return
	}
	for _, line := range strings.Split(string(data), "\n")[1:] { // under the header
		fl := strings.Fields(line)
		if len(fl) < 2 || fl[1] != "file" {
			continue
		}
		backing(swapName(fl[0]), "swap", func(t *accessTarget, path string) {
			c.add(AccessItem{Kind: "swap_file", Path: path, Detail: "active swap file under " + t.path})
		})
	}
}

// swapName undoes the escaping /proc/swaps applies to blanks in a name.
func swapName(s string) string { return mountUnescape.Replace(s) }

// covered reports whether a server-side path (Samba share, NFS export)
// reaches one of the directories or a view found over them. A share
// above a directory reaches through it too, hence both directions.
func covered(path string, targets []*accessTarget, views []string) bool {
	for _, t := range targets {
		if underPath(path, t.path) || underPath(t.path, path) {
			return true
		}
	}
	return slices.ContainsFunc(views, func(v string) bool { return underPath(path, v) })
}

type smbShare struct{ name, path string }

// scanSamba asks Samba itself. Shares are read with testparm, sessions
// and open files with smbstatus --json, whose shape (sessions, tcons
// keyed by id, open_files) is the one emitted by Samba 4.22. Without
// JSON support or with an unparsable reply the answer is "cannot tell",
// never "none".
func (o AccessObserver) scanSamba(ctx context.Context, r *AccessReport, targets []*accessTarget, views []string) {
	c := &r.Samba
	if o.Run == nil {
		c.note("no command runner configured")
		return
	}
	out, err := o.Run(ctx, "testparm", "-s")
	if err != nil {
		c.note("testparm unavailable, cannot map shares to paths: %v", err)
		return
	}
	shares := parseTestparmShares(string(out))
	interested := map[string]smbShare{}
	for _, s := range shares {
		if covered(s.path, targets, views) {
			interested[s.name] = s
		}
	}
	if len(interested) == 0 {
		return
	}
	out, err = o.Run(ctx, "smbstatus", "-j")
	if err != nil {
		c.note("smbstatus --json unavailable, cannot tell who is connected: %v", err)
		return
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out, &top); err != nil {
		c.note("smbstatus JSON unparsable, cannot tell who is connected: %v", err)
		return
	}
	// Sessions and connections are always there, empty with nobody connected.
	// Open files are left out until the first client ever connects.
	lists := map[string]map[string]map[string]any{}
	for _, key := range []string{"sessions", "tcons", "open_files", "locks"} {
		raw, ok := top[key]
		if !ok && (key == "open_files" || key == "locks") {
			continue
		}
		var list map[string]map[string]any
		if err := json.Unmarshal(raw, &list); err != nil || list == nil {
			c.note("smbstatus JSON has no readable list of %s, cannot tell who is connected", key)
			return
		}
		lists[key] = list
	}
	sessions, tcons, files, locks := lists["sessions"], lists["tcons"], lists["open_files"], lists["locks"]
	client := func(tcon map[string]any) string {
		if m := str(tcon, "machine"); m != "" {
			return m
		}
		if s, ok := sessions[str(tcon, "session_id")]; ok {
			return firstNonEmpty(str(s, "remote_machine"), str(s, "hostname"))
		}
		return ""
	}
	for _, tc := range tcons {
		service := strings.ToLower(str(tc, "service"))
		if _, ok := interested[service]; ok {
			c.add(AccessItem{Kind: "smb_session", Client: client(tc), Share: service, Detail: "connected session " + str(tc, "session_id")})
		}
	}
	for _, kind := range []struct {
		key, kind string
		list      map[string]map[string]any
	}{{"open_files", "smb_open_file", files}, {"locks", "smb_lock", locks}} {
		for path, e := range kind.list {
			// Samba 4.22 keys entries by the full local path; older
			// and other builds state it inside the entry.
			if !strings.HasPrefix(path, "/") {
				path = str(e, "posix_path", "path", "name", "filename")
			}
			if path == "" || !covered(path, targets, views) {
				continue
			}
			item := AccessItem{Kind: kind.kind, Path: path, Client: str(e, "client")}
			for _, sh := range interested {
				if !underPath(path, sh.path) {
					continue
				}
				item.Share = sh.name
				for _, tc := range tcons {
					if strings.ToLower(str(tc, "service")) == sh.name {
						item.Client = firstNonEmpty(client(tc), item.Client)
						break
					}
				}
				break
			}
			c.add(item)
		}
	}
}

func parseTestparmShares(out string) []smbShare {
	var shares []smbShare
	section := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.Trim(line, "[]"))
			continue
		}
		if section == "" || section == "global" || section == "homes" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "path") {
			if p := strings.TrimSpace(value); p != "" {
				shares = append(shares, smbShare{name: section, path: filepath.Clean(p)})
			}
		}
	}
	return shares
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

type accessExport struct{ path, clients string }

// scanNFS reports whether the directories (or a view over them) are
// currently exported and which NFSv4 clients hold state. An export that
// still exists is never clear: NFSv3 keeps no open state on the server
// at all, and an NFSv4 client between two operations leaves none
// either, so the server cannot tell anyone from writing.
//
// fsDevs are the checked filesystems' own numbers, the ones nfsd names a
// state's superblock by; a state proven to be on another real disk is
// not counted (see nfsStateElsewhere).
func (o AccessObserver) scanNFS(ctx context.Context, r *AccessReport, targets []*accessTarget, views []string, fsDevs []uint64) {
	c := &r.NFS
	var exports []accessExport
	informed := false
	nfsd := false // the kernel's nfsd tables are there
	if o.Run == nil {
		c.note("no command runner configured")
	} else if out, err := o.Run(ctx, "exportfs", "-s"); err != nil {
		c.note("exportfs unavailable: %v", err)
	} else {
		informed = true
		for _, line := range strings.Split(string(out), "\n") {
			fl := strings.Fields(line)
			if len(fl) == 0 || !strings.HasPrefix(fl[0], "/") {
				continue
			}
			exports = append(exports, accessExport{path: fl[0], clients: strings.Join(fl[1:], " ")})
		}
	}
	data, err := os.ReadFile(o.proc("fs", "nfsd", "exports"))
	switch {
	case err == nil:
		informed, nfsd = true, true
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "#") {
				continue
			}
			fl := strings.Fields(line)
			if len(fl) < 2 || !strings.HasPrefix(fl[0], "/") {
				continue
			}
			exports = append(exports, accessExport{path: fl[0], clients: fl[1]})
		}
	case os.IsNotExist(err) || errors.Is(err, unix.ENOENT):
		// No nfsd table at all means no kernel NFS export is active.
	case informed:
		c.note("cannot read %s: %v", o.proc("fs", "nfsd", "exports"), err)
	default:
		c.note("cannot tell: neither exportfs nor %s could be read", o.proc("fs", "nfsd", "exports"))
		return
	}
	if !informed && os.IsNotExist(err) {
		// Without the kernel's nfsd table no export can be served at
		// all, even where exportfs itself is not installed.
		c.setFinal(AccessClear, "")
	}
	seen := map[string]bool{}
	covering := 0
	for _, e := range exports {
		if strings.Contains(e.clients, "v4root") {
			// NFSv4 pseudo-filesystem plumbing: while anything is exported
			// the kernel table lists ro v4root entries above every path
			// (seen on Debian 13 nfs-utils 2.8). They export nothing and
			// grant no write access; only real entries count.
			continue
		}
		if !covered(e.path, targets, views) {
			continue
		}
		covering++
		key := e.path + " " + e.clients
		if seen[key] {
			continue
		}
		seen[key] = true
		client, _, _ := strings.Cut(e.clients, "(")
		c.add(AccessItem{Kind: "nfs_export", Export: e.path, Client: client, Detail: e.clients})
	}
	// Client state is checked even when no export covers the directories
	// any more: `exportfs -u` withdraws an export without dropping the
	// state clients already hold, so the answer stays not clear until
	// that state is gone.
	clients, err := os.ReadDir(o.proc("fs", "nfsd", "clients"))
	if err != nil && (nfsd || !os.IsNotExist(err)) {
		c.note("cannot list the NFS clients: %v", err)
	}
	for _, cl := range clients {
		info, err := os.ReadFile(o.proc("fs", "nfsd", "clients", cl.Name(), "info"))
		if err != nil {
			if alive(err) {
				c.note("cannot read state of NFS client %s: %v", cl.Name(), err)
			}
			continue
		}
		states, err := nfsClientStates(o.proc("fs", "nfsd", "clients", cl.Name(), "states"), fsDevs, o.kept)
		if err != nil {
			if alive(err) {
				c.note("cannot read state of NFS client %s: %v", cl.Name(), err)
			}
			continue
		}
		if states == 0 {
			continue
		}
		c.add(AccessItem{Kind: "nfs_client", Client: nfsInfoValue(string(info), "address"), Detail: fmt.Sprintf("%s holds %d open/lock/delegation state(s)", nfsInfoValue(string(info), "name"), states)})
	}
	if slices.ContainsFunc(c.Items, func(i AccessItem) bool { return i.Kind == "nfs_client" }) {
		c.setFinal(AccessInUse, "")
		c.note("NFSv4 clients hold state on this server; states are not attributable to a single export")
		return
	}
	if covering == 0 {
		return
	}
	v3 := false
	if data, err := os.ReadFile(o.proc("fs", "nfsd", "versions")); err == nil {
		v3 = strings.Contains(string(data), "+3")
	}
	if v3 {
		c.setFinal(AccessUnknown, fmt.Sprintf("%d export(s) still cover the directories; NFSv3 keeps no open state on the server, so no client can be proven to stop writing", covering))
		return
	}
	c.setFinal(AccessUnknown, fmt.Sprintf("%d export(s) still cover the directories; no client state is recorded, but the export has not been withdrawn", covering))
}

// nfsClientStates counts the states one client reports that may be on
// the checked filesystems. The kernel exposes them as a single file with
// one line per state ("- 0x…: { type: open, … }"), not a directory of
// per-state files: reading it with ReadDir fails ENOTDIR on any kernel
// new enough to serve NFSv4.1+ sessions.
func nfsClientStates(path string, fsDevs []uint64, kept map[uint64]bool) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "- ") && !nfsStateElsewhere(line, fsDevs, kept) {
			n++
		}
	}
	return n, nil
}

// nfsStateElsewhere reports a state line proven to be on a filesystem
// other than the checked ones. nfsd names the file's superblock as
// `superblock: "08:11:1234"`: hex major:minor of the filesystem, then
// the inode. Only a real block device (major not 0) differing from
// every checked filesystem, with every checked filesystem itself on a
// real block device, is proof: anonymous numbers (Btrfs, ZFS, overlay,
// FUSE such as a merged view, tmpfs) are handed out per mount and
// subvolume and say nothing about which disk a file is on, and a line
// that cannot be read proves nothing.
//
// A state on a pool in kept is elsewhere too: the file behind an open, a lock
// or a delegation is held open by the pool's mergerfs process, where the
// process scan sees it.
func nfsStateElsewhere(line string, fsDevs []uint64, kept map[uint64]bool) bool {
	_, rest, ok := strings.Cut(line, `superblock: "`)
	if !ok {
		return false
	}
	sb, _, ok := strings.Cut(rest, `"`)
	f := strings.Split(sb, ":")
	if !ok || len(f) != 3 {
		return false
	}
	maj, err1 := strconv.ParseUint(f[0], 16, 32)
	min, err2 := strconv.ParseUint(f[1], 16, 32)
	if err1 != nil || err2 != nil {
		return false
	}
	dev := unix.Mkdev(uint32(maj), uint32(min))
	if kept[dev] {
		return true
	}
	if maj == 0 || len(fsDevs) == 0 || slices.ContainsFunc(fsDevs, func(d uint64) bool { return unix.Major(d) == 0 }) {
		return false
	}
	return !slices.Contains(fsDevs, dev)
}

func nfsInfoValue(info, field string) string {
	for _, line := range strings.Split(info, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && k == field {
			return strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	return ""
}
