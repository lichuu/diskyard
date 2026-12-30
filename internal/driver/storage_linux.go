package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

func init() {
	for _, t := range []string{"udevadm", "mkfs.ext4", "mkfs.xfs", "update-initramfs", "lvextend", "vgremove", "pvremove", "resize2fs", "xfs_growfs"} {
		allowedTools[t] = true
	}
}

// linuxStorageEnv reads the real machine for storage planning.
type linuxStorageEnv struct {
	ctx context.Context
	// stateDir is the agent's private state directory, where placement
	// handoff journals live; "" when the agent keeps none.
	stateDir string
	// placement is where saved rules come from, for planning moves.
	placement placementHostState
}

func (e linuxStorageEnv) Disk(path string) (blockDev, error) {
	if !domain.DevPathRe.MatchString(path) {
		return blockDev{}, fmt.Errorf("invalid device path %q", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return blockDev{}, errNoDevice
	}
	if err != nil {
		return blockDev{}, err
	}
	if !strings.HasPrefix(real, "/dev/") {
		return blockDev{}, errors.New("not a device")
	}
	out, stderr, code, err := runTool(e.ctx, "lsblk", []string{"-J", "-b", "-o", "PATH,NAME,TYPE,SIZE,RO,FSTYPE,UUID,MOUNTPOINTS,SERIAL", real}, "")
	if err != nil || code != 0 {
		outOld, _, codeOld, errOld := runTool(e.ctx, "lsblk", []string{"-J", "-b", "-o", "PATH,NAME,TYPE,SIZE,RO,FSTYPE,UUID,MOUNTPOINT,SERIAL", real}, "")
		if errOld != nil || codeOld != 0 {
			return blockDev{}, fmt.Errorf("lsblk: %s", toolFailure(stderr, code, err))
		}
		out = outOld
	}
	devs, err := parseLsblkTree(out)
	if err != nil || len(devs) != 1 {
		return blockDev{}, fmt.Errorf("lsblk gave no single device for %s", real)
	}
	d := devs[0]
	d.ByID = diskByID(d.Path)
	return d, nil
}

// diskByIDRank orders /dev/disk/by-id names: those that carry the model and
// serial printed on the disk's label first.
func diskByIDRank(name string) int {
	switch {
	case strings.HasPrefix(name, "ata-"), strings.HasPrefix(name, "nvme-") && !strings.HasPrefix(name, "nvme-eui.") && !strings.HasPrefix(name, "nvme-nvme."):
		return 0
	case strings.HasPrefix(name, "scsi-"), strings.HasPrefix(name, "usb-"):
		return 1
	case strings.HasPrefix(name, "wwn-"):
		return 2
	}
	return 3
}

// diskByID finds the /dev/disk/by-id link that points at dev.
func diskByID(dev string) string {
	entries, err := os.ReadDir("/dev/disk/by-id")
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if strings.Contains(n, "-part") || !domain.DevPathRe.MatchString("/dev/disk/by-id/"+n) {
			continue
		}
		if t, err := filepath.EvalSymlinks("/dev/disk/by-id/" + n); err == nil && t == dev {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Slice(names, func(i, j int) bool {
		ri, rj := diskByIDRank(names[i]), diskByIDRank(names[j])
		if ri != rj {
			return ri < rj
		}
		return names[i] < names[j]
	})
	return "/dev/disk/by-id/" + names[0]
}

// kernelName maps a device path to its kernel name (sdb, sdb1, nvme0n1p2).
func kernelName(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return filepath.Base(p)
}

func (e linuxStorageEnv) ZFSMembers() map[string]string {
	out := map[string]string{}
	if findTool("zpool") == "" {
		return out
	}
	stdout, _, code, err := runTool(e.ctx, "zpool", []string{"list", "-vHPL", "-o", "name"}, "")
	if err != nil || code != 0 {
		return out
	}
	pool := ""
	for _, line := range strings.Split(stdout, "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if !strings.HasPrefix(line, "\t") && len(f) > 0 {
			pool = f[0]
			continue
		}
		for _, tok := range f {
			if strings.HasPrefix(tok, "/dev/") {
				name := kernelName(tok)
				out[name] = pool
				// A whole-disk vdev is a partition of the disk.
				if link, err := filepath.EvalSymlinks("/sys/class/block/" + name); err == nil && fileExists("/sys/class/block/"+name+"/partition") {
					out[filepath.Base(filepath.Dir(link))] = pool
				}
			}
		}
	}
	return out
}

var zfsVdevLineRe = regexp.MustCompile(`^\s+((?:mirror|raidz[1-3]|draid[1-3]?)-[0-9]+)\s`)

func (e linuxStorageEnv) ZFSPool(name string) (zfsPoolInfo, bool) {
	if findTool("zpool") == "" {
		return zfsPoolInfo{}, false
	}
	out, _, code, err := runTool(e.ctx, "zpool", []string{"status", "-P", name}, "")
	if err != nil || code != 0 {
		return zfsPoolInfo{}, false
	}
	p := domain.Pool{Name: name}
	parseZPoolStatus(&p, out)
	info := zfsPoolInfo{Members: p.Members}
	for _, line := range strings.Split(out, "\n") {
		if m := zfsVdevLineRe.FindStringSubmatch(line); m != nil {
			info.Vdevs = append(info.Vdevs, m[1])
		}
	}
	if mp, _, code, err := runTool(e.ctx, "zfs", []string{"get", "-Ho", "value", "mountpoint", name}, ""); err == nil && code == 0 {
		if mp = strings.TrimSpace(mp); strings.HasPrefix(mp, "/") {
			info.Mountpoint = mp
		}
	}
	return info, true
}

var zpoolImportNameRe = regexp.MustCompile(`(?m)^\s*pool:\s*(\S+)\s*$`)

func (e linuxStorageEnv) ZFSImportable() []string {
	if findTool("zpool") == "" {
		return nil
	}
	args := []string{"import"}
	if fileExists("/dev/disk/by-id") {
		args = append(args, "-d", "/dev/disk/by-id")
	}
	out, _, _, err := runTool(e.ctx, "zpool", args, "")
	if err != nil {
		return nil
	}
	var names []string
	for _, m := range zpoolImportNameRe.FindAllStringSubmatch(out, -1) {
		names = append(names, m[1])
	}
	return names
}

func readSys(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (e linuxStorageEnv) MDArray(name string) (mdArrayInfo, bool) {
	if !domain.MDArrayNameRe.MatchString(name) {
		return mdArrayInfo{}, false
	}
	return readMDArray("/sys/block/"+name+"/md", name, func(dev string) string {
		out, _, _, err := runTool(e.ctx, "mdadm", []string{"--detail", "--export", dev}, "")
		if err != nil {
			return ""
		}
		return exportValue(out, "MD_UUID")
	})
}

// readMDArray reads an md array from its sysfs directory.
func readMDArray(sys, name string, uuid func(dev string) string) (mdArrayInfo, bool) {
	level := readSys(sys + "/level")
	if level == "" {
		return mdArrayInfo{}, false
	}
	a := mdArrayInfo{Dev: "/dev/" + name, Level: level, SyncAction: readSys(sys + "/sync_action")}
	a.RaidDisks, _ = strconv.Atoi(readSys(sys + "/raid_disks"))
	a.Degraded, _ = strconv.Atoi(readSys(sys + "/degraded"))
	if kib, err := strconv.ParseInt(readSys(sys+"/component_size"), 10, 64); err == nil {
		a.ComponentSize = kib * 1024
	}
	entries, _ := os.ReadDir(sys)
	for _, en := range entries {
		if !strings.HasPrefix(en.Name(), "dev-") {
			continue
		}
		a.Members = append(a.Members, mdMember{Dev: "/dev/" + strings.TrimPrefix(en.Name(), "dev-"), State: readSys(sys + "/" + en.Name() + "/state")})
	}
	a.UUID = uuid(a.Dev)
	return a, true
}

func exportValue(out, key string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			return v
		}
	}
	return ""
}

func (e linuxStorageEnv) MDExamineUUID(dev string) string {
	out, _, _, err := runTool(e.ctx, "mdadm", []string{"--examine", "--export", dev}, "")
	if err != nil {
		return ""
	}
	return exportValue(out, "MD_UUID")
}

func (e linuxStorageEnv) Btrfs(name string) (btrfsInfo, bool) {
	if findTool("btrfs") == "" {
		return btrfsInfo{}, false
	}
	out, _, code, err := runTool(e.ctx, "btrfs", []string{"filesystem", "show"}, "")
	if err != nil || code != 0 {
		return btrfsInfo{}, false
	}
	fm, _, _, _ := runTool(e.ctx, "findmnt", []string{"-rn", "-t", "btrfs", "-o", "SOURCE,TARGET"}, "")
	return findBtrfs(out, fm, name)
}

// BtrfsUUID finds a Btrfs filesystem by its UUID. btrfs reads every block
// device to find one that is not mounted.
func (e linuxStorageEnv) BtrfsUUID(uuid string) (btrfsInfo, bool) {
	if findTool("btrfs") == "" || !fsUUIDRe.MatchString(uuid) {
		return btrfsInfo{}, false
	}
	out, _, code, err := runTool(e.ctx, "btrfs", []string{"filesystem", "show", uuid}, "")
	if err != nil || code != 0 {
		return btrfsInfo{}, false
	}
	fm, _, _, _ := runTool(e.ctx, "findmnt", []string{"-rn", "-t", "btrfs", "-o", "SOURCE,TARGET"}, "")
	return findBtrfsBy(out, fm, func(_ string, u string) bool { return strings.EqualFold(u, uuid) })
}

// BlockTree lists every block device as lsblk shows it, each whole disk
// with its /dev/disk/by-id name.
func (e linuxStorageEnv) BlockTree() ([]blockDev, error) {
	out, stderr, code, err := runTool(e.ctx, "lsblk", lsblkTreeArgs, "")
	if err != nil || code != 0 {
		out, stderr, code, err = runTool(e.ctx, "lsblk", lsblkTreeArgsOld, "")
	}
	if err != nil || code != 0 {
		return nil, fmt.Errorf("lsblk: %s", toolFailure(stderr, code, err))
	}
	tree, err := parseLsblkTree(out)
	if err != nil {
		return nil, err
	}
	links := readByIDLinks("/dev/disk/by-id")
	for i := range tree {
		tree[i].ByID = pickByID(tree[i].Path, links)
	}
	return tree, nil
}

func (e linuxStorageEnv) Mounts() []procMount {
	raw, _ := os.ReadFile("/proc/mounts")
	return parseProcMounts(string(raw))
}

// findBtrfs picks filesystem name out of `btrfs filesystem show` output.
func findBtrfs(showOut, findmntOut, name string) (btrfsInfo, bool) {
	return findBtrfsBy(showOut, findmntOut, func(n, _ string) bool { return n == name })
}

// findBtrfsBy picks the filesystem match accepts by name and UUID out of
// `btrfs filesystem show` output.
func findBtrfsBy(showOut, findmntOut string, match func(name, uuid string) bool) (btrfsInfo, bool) {
	pools, _ := parseBtrfsShow(showOut)
	assignBtrfsMountpoints(pools, findmntOut)
	var uuids []string
	for _, line := range strings.Split(showOut, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Label:") {
			u := ""
			if m := btrfsUUIDRe.FindStringSubmatch(line); m != nil {
				u = m[1]
			}
			uuids = append(uuids, u)
		}
	}
	for i, p := range pools {
		if i >= len(uuids) || !match(p.Name, uuids[i]) {
			continue
		}
		info := btrfsInfo{UUID: uuids[i], Mountpoint: p.Mountpoint, Incomplete: p.State == "degraded"}
		for _, m := range p.Members {
			if m.State == "faulted" {
				if btrfsDevidNumRe.MatchString(m.Path) {
					info.Missing = append(info.Missing, m.Path)
				}
				continue
			}
			info.Devices = append(info.Devices, m.Path)
		}
		return info, true
	}
	return btrfsInfo{}, false
}

func (e linuxStorageEnv) VG(name string) (vgInfo, bool) {
	if findTool("vgs") == "" {
		return vgInfo{}, false
	}
	if _, _, code, err := runTool(e.ctx, "vgs", []string{"--noheadings", "-o", "vg_name", "--", name}, ""); err != nil || code != 0 {
		return vgInfo{}, false
	}
	var info vgInfo
	if out, _, code, err := runTool(e.ctx, "pvs", []string{"--noheadings", "-o", "pv_name,vg_name"}, ""); err == nil && code == 0 {
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[1] == name {
				info.PVs = append(info.PVs, f[0])
			}
		}
	}
	if out, _, code, err := runTool(e.ctx, "lvs", []string{"--noheadings", "-o", "lv_name,lv_path", "--", name}, ""); err == nil && code == 0 {
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) == 2 {
				info.LVs = append(info.LVs, lvInfo{Name: f[0], Path: f[1]})
			}
		}
	}
	return info, true
}

func (e linuxStorageEnv) MergerFS() []mergerFSMount {
	fstab, _ := os.ReadFile(fstabPath)
	mounts := parseMergerFSMounts(mergerFSProcMounts(), string(fstab))
	for i, m := range mounts {
		if !m.Mounted {
			continue
		}
		if x, err := readMergerFSXattr(m.Mountpoint); err == nil {
			if brs := parseMergerFSBranches(x); hasAbsoluteBranch(brs) {
				mounts[i].Branches = brs
			}
		}
	}
	return mounts
}

func (e linuxStorageEnv) ReadFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func (e linuxStorageEnv) Dir(path string) dirState {
	fi, err := os.Lstat(path)
	if err != nil {
		return dirState{}
	}
	st := dirState{Exists: true, IsDir: fi.IsDir(), NonemptyFile: fi.Mode().IsRegular() && fi.Size() > 0}
	if st.IsDir {
		entries, err := os.ReadDir(path)
		st.Empty = err == nil && len(entries) == 0
		st.Mounted = isMountpoint(path)
		if st.Mounted {
			resolved, err := filepath.EvalSymlinks(path)
			separate, checkErr := isSeparateMount(path)
			// Also for a folder that is unsafe already: how much it holds decides
			// whether a replacement is large enough.
			var fs unix.Statfs_t
			statErr := unix.Statfs(path, &fs)
			st.UnsafeBranch = err != nil || resolved != path || checkErr != nil || !separate || statErr != nil || fs.Flags&unix.ST_RDONLY != 0
			st.ReadOnly = fs.Flags&unix.ST_RDONLY != 0
			st.Capacity = int64(fs.Blocks) * int64(fs.Bsize)
			st.Used = int64(fs.Blocks-fs.Bfree) * int64(fs.Bsize)
		}
	}
	return st
}

// isMountpoint reports whether a filesystem is mounted at p.
func isMountpoint(p string) bool {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Fields(line); len(f) > 4 && unescapeMountPath(f[4]) == p {
			return true
		}
	}
	return false
}

// HasTool reports whether a program is installed, whether or not Diskyard
// runs it itself (mount runs mount.fuse and mergerfs).
func (e linuxStorageEnv) HasTool(name string) bool {
	for _, dir := range toolDirs {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

func (e linuxStorageEnv) Systemd() bool { return fileExists("/run/systemd/system") }

func (e linuxStorageEnv) MdadmConfPath() string {
	if fi, err := os.Stat("/etc/mdadm"); err == nil && fi.IsDir() {
		return "/etc/mdadm/mdadm.conf"
	}
	return "/etc/mdadm.conf"
}

func (e linuxStorageEnv) CheckWrite(path string) error { return refuseNixManaged(path) }

func (e linuxStorageEnv) NixOS() bool { return onNixOS() }

func (e linuxStorageEnv) SnapRAIDSyncReady() error {
	return preflightSnapRAIDSync(snapRAIDConfPath, findTool("snapraid") != "", isSeparateMount)
}

// --- execution ---

// storagePollInterval is how often a waiting step looks at a running scrub,
// check or reshape.
var storagePollInterval = 5 * time.Second

func runStorageStep(ctx context.Context, step domain.StorageStep, logOut io.Writer) error {
	if step.Op == "" {
		if step.Program == "snapraid" && len(step.Args) > 0 && step.Args[0] == "sync" {
			if findTool("snapraid") == "" {
				return errors.New("snapraid sync refused: snapraid is not installed")
			}
			err := runSnapRAIDSyncGuard(ctx, snapRAIDConfPath, DefaultSnapRAIDMaxDeleted, isSeparateMount,
				func(ctx context.Context) (string, string, int, error) {
					return runLongTool(ctx, "snapraid", []string{"diff"}, nil)
				}, logOut)
			if err != nil {
				return err
			}
		}
		// Whatever the plan says, a device that holds a filesystem is
		// never formatted: checked on the device itself, now.
		for _, dev := range mustBeBlank(step) {
			if err := mkfsTargetBlank(ctx, dev); err != nil {
				return err
			}
		}
		_, _ = fmt.Fprintf(logOut, "→ %s\n  $ %s %s\n", step.Description, step.Program, strings.Join(step.Args, " "))
		run := runLongTool
		if isMDRemove(step) {
			run = removeMDMember
		}
		out, stderr, code, err := run(ctx, step.Program, step.Args, logOut)
		if ctx.Err() == nil && err == nil && isBtrfsBalance(step) {
			if berr := btrfsBalanceOutcome(stderr, code); berr != nil {
				return berr
			}
		}
		if err != nil || code != 0 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if step.Program == "snapraid" && err == nil && snapRAIDBusy(out+"\n"+stderr, code) {
				return errSnapRAIDInUse
			}
			return fmt.Errorf("%s failed (exit %d): %s", step.Program, code, toolFailure(stderr, code, err))
		}
		return nil
	}
	_, _ = fmt.Fprintf(logOut, "→ %s\n", step.Description)
	switch step.Op {
	case "append", "remove", "replace":
		return editLines(step)
	case "mkdir":
		return makeEmptyDir(step.File)
	case "copy":
		raw, err := os.ReadFile(step.Text)
		if err != nil {
			return err
		}
		return writeAtomic(step.File, raw, 0o644)
	case "branches":
		return unix.Setxattr(filepath.Join(step.File, mergerfsControlFile), mergerfsBranchesAttr, []byte(step.Text), 0)
	case "rmdir":
		return removeEmptyDir(step.File)
	case "verifyview":
		return verifyPlacementView(step)
	case "checkempty":
		return checkPlacementEmpty(step.File)
	case "verifybind":
		return verifyPlacementBind(step.File, step.Text)
	case "await":
		return awaitStorage(ctx, step, logOut)
	case "result":
		return storageResult(ctx, step, logOut)
	}
	return fmt.Errorf("unknown storage step %q", step.Op)
}

// mdReleaseWait bounds how long a disk that was just marked failed may stay
// in use by its array.
var mdReleaseWait = 10 * time.Second

func isMDRemove(step domain.StorageStep) bool {
	return step.Program == "mdadm" && len(step.Args) == 3 && step.Args[1] == "--remove"
}

// removeMDMember takes a failed disk out of its array. When a check or a
// rebuild was running, md needs a moment to end it, and refuses until then.
// mdadm itself waits 50 ms. The log gets the last answer only.
func removeMDMember(ctx context.Context, tool string, args []string, logOut io.Writer) (string, string, int, error) {
	for end := time.Now().Add(mdReleaseWait); ; {
		out, stderr, code, err := runLongTool(ctx, tool, args, nil)
		if err != nil || code == 0 || !strings.Contains(stderr, "Device or resource busy") || !time.Now().Before(end) {
			_, _ = io.WriteString(logOut, out+stderr)
			return out, stderr, code, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func isBtrfsBalance(step domain.StorageStep) bool {
	return step.Program == "btrfs" && len(step.Args) > 1 && step.Args[0] == "balance" && step.Args[1] == "start"
}

// btrfsBalanceOutcome reads how `btrfs balance start` ended, from what it
// wrote to stderr: a balance stopped from elsewhere ends with exit 0, and
// one that ran out of room is said plainly. nil when it finished, or failed
// in some other way that the exit status reports.
func btrfsBalanceOutcome(stderr string, code int) error {
	switch {
	case strings.Contains(stderr, "No space left on device"):
		return errors.New("the balance ran out of space: Btrfs had no unallocated room to move the data into. " +
			"What earlier steps freed stays free. Delete files or add a disk, then balance again")
	case code == 0 && (strings.Contains(stderr, "balance canceled by user") || strings.Contains(stderr, "balance paused by user")):
		return errors.New("the balance was stopped before it finished")
	}
	return nil
}

// mustBeBlank names the devices that step formats or makes into a new array
// or vdev. mdadm --run and zpool -f skip those tools' own look at them.
func mustBeBlank(step domain.StorageStep) []string {
	args := step.Args
	switch {
	case strings.HasPrefix(step.Program, "mkfs."):
	case step.Program == "mdadm" && len(args) > 1 && args[0] == "--create":
		args = args[2:] // after the array itself
	case step.Program == "zpool" && len(args) > 0 && (args[0] == "create" || args[0] == "add"):
	default:
		return nil
	}
	var devs []string
	for _, a := range args {
		if strings.HasPrefix(a, "/dev/") {
			devs = append(devs, a)
		}
	}
	return devs
}

// mkfsTargetBlank refuses to format a device that carries a filesystem,
// array member, volume or swap signature, as blkid reads it from the device
// itself. A partition table alone is no refusal: a filesystem made on the
// whole disk replaces it, as planned.
var mkfsTargetBlank = func(ctx context.Context, dev string) error {
	out, stderr, code, err := runTool(ctx, "blkid", []string{"-p", "-o", "export", dev}, "")
	if err != nil {
		return fmt.Errorf("refusing to format %s: could not check that it is blank: %v", dev, err)
	}
	sig, err := blkidSignature(out, code)
	if err != nil {
		return fmt.Errorf("refusing to format %s: could not check that it is blank: %v %s", dev, err, strings.TrimSpace(stderr))
	}
	if sig != "" {
		return fmt.Errorf("refusing to format %s: it holds a %s signature now; nothing was formatted", dev, sig)
	}
	return nil
}

// editLines adds, removes or replaces whole lines of a system file such as
// /etc/fstab. Adding a line that is already there changes nothing, so a plan
// can run twice; replacing a line that is no longer there fails.
func editLines(step domain.StorageStep) error {
	raw, err := os.ReadFile(step.File)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(step.File); err == nil {
		mode = fi.Mode().Perm()
	}
	out, err := editText(string(raw), step)
	if err != nil {
		return err
	}
	if out == string(raw) {
		return nil
	}
	return writeAtomic(step.File, []byte(out), mode)
}

func editText(text string, step domain.StorageStep) (string, error) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}
	has := func(l string) int {
		return slices.IndexFunc(lines, func(x string) bool { return strings.TrimSpace(x) == strings.TrimSpace(l) })
	}
	switch step.Op {
	case "append":
		for _, l := range strings.Split(step.Text, "\n") {
			if has(l) < 0 {
				lines = append(lines, l)
			}
		}
	case "remove":
		lines = slices.DeleteFunc(lines, func(x string) bool { return strings.TrimSpace(x) == strings.TrimSpace(step.Text) })
	case "replace":
		i := has(step.Text)
		switch {
		case i >= 0:
			lines[i] = step.NewText
		case has(step.NewText) >= 0:
		default:
			return "", fmt.Errorf("%s changed since the plan was made: %q is no longer there", step.File, step.Text)
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// makeEmptyDir creates a mount point, refusing one that holds files or has
// something mounted on it: a mount there would hide them.
func makeEmptyDir(p string) error {
	parent, err := RealPath(filepath.Dir(p))
	if err != nil {
		return err
	}
	real := filepath.Join(parent, filepath.Base(p))
	fi, err := os.Lstat(real)
	beforeHold(real)
	if errors.Is(err, os.ErrNotExist) {
		fd, err := walkDirNoFollow(real, unix.O_PATH, 0o755)
		if err != nil {
			return &os.PathError{Op: "mkdir", Path: p, Err: err}
		}
		return unix.Close(fd)
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s exists and is not a folder", p)
	}
	if isMountpoint(p) {
		return fmt.Errorf("something is already mounted at %s", p)
	}
	dir, err := holdDir(real, p)
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := os.ReadDir(heldPath(dir))
	if err != nil {
		return heldErr(dir, err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("%s is not empty", p)
	}
	return nil
}

// ZFS writes the time a scrub took as 02:03:04 or, after a day, as
// "1 days 02:03:04".
var zpoolScrubRe = regexp.MustCompile(`scrub repaired (\S+) in (?:\d+ days )?\S+ with (\d+) errors`)

// awaitStorage waits for a ZFS scrub or an md check or reshape to end and
// reports what it found. A scrub or check that found errors fails the step.
func awaitStorage(ctx context.Context, step domain.StorageStep, logOut io.Writer) error {
	what := ""
	if len(step.Args) > 0 {
		what = step.Args[0]
	}
	tick := time.NewTicker(storagePollInterval)
	defer tick.Stop()
	for {
		switch step.Program {
		case "zpool":
			out, stderr, code, err := runTool(ctx, "zpool", []string{"status", step.Text}, "")
			if err != nil || code != 0 {
				return fmt.Errorf("zpool status %s: %s", step.Text, toolFailure(stderr, code, err))
			}
			if done, err := zpoolScanResult(out, logOut); done {
				return err
			}
		case "mdadm":
			if !domain.MDArrayNameRe.MatchString(step.Text) {
				return fmt.Errorf("invalid md array %q", step.Text)
			}
			if done, err := mdSyncResult("/sys/block/"+step.Text+"/md", what, logOut); done {
				return err
			}
		default:
			return fmt.Errorf("cannot wait for %s", step.Program)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// zpoolScanResult reads the scan line of `zpool status`: done once no scrub
// or resilver is in progress.
func zpoolScanResult(out string, logOut io.Writer) (bool, error) {
	if strings.Contains(out, "in progress") {
		return false, nil
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "scan:") {
			continue
		}
		if strings.Contains(line, "canceled") {
			return true, errors.New("the scrub was cancelled")
		}
		m := zpoolScrubRe.FindStringSubmatch(line)
		if m == nil {
			return true, fmt.Errorf("unexpected zpool status: %s", line)
		}
		_, _ = fmt.Fprintf(logOut, "Result: scrub repaired %s with %s errors\n", m[1], m[2])
		if m[2] != "0" {
			return true, fmt.Errorf("scrub found %s errors it could not repair", m[2])
		}
		if m[1] != "0B" && m[1] != "0" {
			return true, fmt.Errorf("scrub repaired %s of damaged data: check the pool's disks", m[1])
		}
		return true, nil
	}
	return true, errors.New("zpool status shows no scrub")
}

// mdSyncResult is done once the array is idle; a check reports the blocks
// whose copies disagree.
func mdSyncResult(sys, what string, logOut io.Writer) (bool, error) {
	action := readSys(sys + "/sync_action")
	if action == "" {
		return true, errors.New("the array is gone")
	}
	if action != "idle" {
		return false, nil
	}
	if what != "check" {
		_, _ = fmt.Fprintln(logOut, "Result: the array is in sync")
		return true, nil
	}
	n, _ := strconv.ParseInt(readSys(sys+"/mismatch_cnt"), 10, 64)
	if readSys(sys+"/last_sync_action") != "check" {
		return true, errors.New("the check did not run to the end")
	}
	_, _ = fmt.Fprintf(logOut, "Result: check found %d mismatched sectors\n", n)
	if n > 0 {
		return true, fmt.Errorf("the check found %d sectors whose copies disagree", n)
	}
	return true, nil
}

var btrfsScrubCountRe = regexp.MustCompile(`(?m)^\s*(read_errors|csum_errors|verify_errors|super_errors|malloc_errors|uncorrectable_errors|unverified_errors|corrected_errors):\s*(\d+)`)

// storageResult reports what a Btrfs or SnapRAID scrub found, and fails when
// it found errors.
func storageResult(ctx context.Context, step domain.StorageStep, logOut io.Writer) error {
	switch step.Program {
	case "btrfs":
		out, stderr, code, err := runTool(ctx, "btrfs", []string{"scrub", "status", "-R", step.File}, "")
		if err != nil || code != 0 {
			return fmt.Errorf("btrfs scrub status: %s", toolFailure(stderr, code, err))
		}
		return btrfsScrubResult(out, logOut)
	case "snapraid":
		out, stderr, code, err := runLongTool(ctx, "snapraid", []string{"status"}, nil)
		if err != nil {
			return err
		}
		st := parseSnapRAIDStatus(out, code)
		if st.ErrorCount == 0 && code != 0 {
			return fmt.Errorf("cannot tell whether errors are left: snapraid status: %s", toolFailure(stderr, code, nil))
		}
		_, _ = fmt.Fprintf(logOut, "Result: %d errors in the array\n", st.ErrorCount)
		if st.ErrorCount > 0 {
			return fmt.Errorf("SnapRAID reports %d errors: run Fix", st.ErrorCount)
		}
		return nil
	}
	return fmt.Errorf("no result for %s", step.Program)
}

func btrfsScrubResult(out string, logOut io.Writer) error {
	counts := map[string]int64{}
	for _, m := range btrfsScrubCountRe.FindAllStringSubmatch(out, -1) {
		counts[m[1]], _ = strconv.ParseInt(m[2], 10, 64)
	}
	if strings.Contains(out, "aborted") || strings.Contains(out, "interrupted") {
		return errors.New("the scrub did not finish")
	}
	found := counts["read_errors"] + counts["csum_errors"] + counts["verify_errors"] + counts["super_errors"]
	_, _ = fmt.Fprintf(logOut, "Result: scrub found %d errors, corrected %d, %d uncorrectable\n", found, counts["corrected_errors"], counts["uncorrectable_errors"])
	if counts["uncorrectable_errors"] > 0 {
		return fmt.Errorf("scrub found %d errors it could not correct", counts["uncorrectable_errors"])
	}
	if found > 0 {
		return fmt.Errorf("scrub found and corrected %d errors: check the filesystem's disks", found)
	}
	return nil
}
