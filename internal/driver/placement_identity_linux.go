package driver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// Placement identity observation: reading what is under a directory right now,
// so the agent can compare it with what an admin approved. The comparison
// itself is pure and lives in internal/domain; everything here is reading.
//
// Because kernel names move when devices are added or renumbered, identity is
// taken from the filesystem's own id and the hardware ids of the devices under
// it. So these are the reads that give those facts: the mount table for the
// mount and subtree a path is on, stat and statfs for the directory itself and
// whether it takes writes, lsblk for the device tree and the ids udev holds,
// blkid for the superblock, and each pool's own tool for which devices it is
// built from. Nothing here reads a file's contents, loads a module or wakes a
// sleeping disk.

// identityEnv is how observation reaches the machine. The roots, the file reads
// and the command runner are handed to it, so a test can replay recorded
// command output and fixture files instead of real storage.
type identityEnv struct {
	procRoot string // usually /proc
	sysRoot  string // usually /sys
	byIDDir  string // usually /dev/disk/by-id
	has      func(tool string) bool
	run      toolRunner
	readFile func(path string) ([]byte, error)
	stat     func(path string) (unix.Stat_t, error)
	statfs   func(path string) (unix.Statfs_t, error)
	resolve  func(path string) (string, error) // a /dev/... symlink to what it points at
	byID     func() map[string]string          // by-id link -> kernel device path
}

// linuxIdentityEnv reaches the real machine through the same tools and paths the
// storage inventory uses.
func linuxIdentityEnv() identityEnv {
	return identityEnv{
		procRoot: "/proc",
		sysRoot:  "/sys",
		byIDDir:  "/dev/disk/by-id",
		has:      func(tool string) bool { return findTool(tool) != "" },
		run:      runTool,
		// A folder a maintenance window covers is read beneath its cover
		// (placement_cover_linux.go): the window changes nothing about where
		// it is stored.
		readFile: func(path string) ([]byte, error) {
			data, err := os.ReadFile(path)
			if err == nil && filepath.Base(path) == "mountinfo" {
				data = []byte(mountinfoWithoutCovers(string(data)))
			}
			return data, err
		},
		stat: func(path string) (unix.Stat_t, error) {
			var st unix.Stat_t
			return st, unix.Stat(placementDirPath(path), &st)
		},
		statfs: func(path string) (unix.Statfs_t, error) {
			var st unix.Statfs_t
			return st, unix.Statfs(placementDirPath(path), &st)
		},
		resolve: filepath.EvalSymlinks,
		byID:    func() map[string]string { return readByIDLinks("/dev/disk/by-id") },
	}
}

// text reads a file the kernel or a pool tool wrote, or "" when it is not
// there. Reading a procfs or sysfs file touches no disk.
func (env identityEnv) text(path string) string {
	b, err := env.readFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// sysDiskText reads one of a whole disk's identity files from sysfs, such as
// its serial or WWN. lsblk takes these from udev; sysfs still has them for a
// device udev has not tagged, and one with nothing to say reads empty.
func (env identityEnv) sysDiskText(disk, file string) string {
	if env.sysRoot == "" || disk == "" {
		return ""
	}
	return strings.TrimSpace(env.text(filepath.Join(env.sysRoot, "block", disk, "device", file)))
}

// runIf runs a tool when it is installed, and says why it could not.
func (env identityEnv) runIf(ctx context.Context, tool string, args ...string) (string, error) {
	if !env.has(tool) {
		return "", errors.New(tool + " is not installed")
	}
	stdout, stderr, code, err := env.run(ctx, tool, args, "")
	if err != nil || code != 0 {
		return "", errors.New(firstNonEmpty(errText(err), stderr, tool+" failed"))
	}
	return stdout, nil
}

// ObserveAssignment reports what storage is under dirPath right now: the mount
// holding it, the filesystem or dataset and its own id, the subtree inside it,
// and the devices of the pool it belongs to by hardware id. Compare the result
// with an approved assignment using domain.CompareAssignment, which answers
// whether it is still the approved storage.
//
// A directory that is not there is an answer, not an error: the result says so
// and the comparison calls it missing. A returned error means the machine could
// not be read at all.
func (h *LinuxHost) ObserveAssignment(ctx context.Context, dirPath string) (domain.ObservedAssignment, error) {
	return observeAssignment(ctx, dirPath, linuxIdentityEnv())
}

func observeAssignment(ctx context.Context, dirPath string, env identityEnv) (domain.ObservedAssignment, error) {
	dir := filepath.Clean(dirPath)
	out := domain.ObservedAssignment{ApprovedAssignment: domain.ApprovedAssignment{DirPath: dir}}
	st, err := env.stat(dir)
	if err != nil {
		// Nothing approved can be sitting on a folder that is not there.
		return out, nil
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		out.Problem = dir + " is not a directory"
		return out, nil
	}
	out.Found = true
	out.DirDevice = uint64(st.Dev)
	out.DirInode = st.Ino

	m := mountHolding(parseMountinfo(env.text(filepath.Join(env.procRoot, "self", "mountinfo"))), dir)
	if m == nil {
		out.Problem = "the mount table has no entry holding " + dir
		return out, nil
	}
	out.MountPoint = m.point
	out.MountSource = m.source
	out.OwnMount = m.point == dir
	out.FSType = m.fsType
	// The kernel's own answer on whether this path takes writes.
	stfs, err := env.statfs(dir)
	if err != nil {
		out.Problem = "cannot read the mount state of " + dir + ": " + err.Error()
		return out, nil
	}
	out.ReadOnly = stfs.Flags&unix.ST_RDONLY != 0

	tree, err := identityBlockTree(ctx, env)
	if err != nil {
		out.Problem = err.Error()
		return out, nil
	}
	ix := indexDevices(tree)

	if out.FSType == "zfs" {
		// A ZFS mount names its dataset rather than a device, and the dataset's
		// GUID is its identity; zpool says which devices hold the pool.
		observeZFSAssignment(ctx, env, ix, &out)
		return out, nil
	}

	// A mount names its device however it was given at mount time, so both the
	// link and what it points at are looked up.
	src := out.MountSource
	if strings.HasPrefix(src, "/dev/") {
		if real, rerr := env.resolve(src); rerr == nil {
			src = real
		}
	}
	node := ix.find(src, out.MountSource)
	if node == nil {
		// Network mounts, fuse, and any source that is not a device the kernel
		// lists: there is no hardware identity to confirm, so nothing may call
		// this the approved storage.
		out.Problem = "the filesystem at " + out.MountPoint + " is not on a block device this machine can name"
		return out, nil
	}
	out.FSUUID, out.FSLabel = assignmentFSInfo(ctx, env, node.Path, node.UUID, node.Label)
	if out.FSType == "btrfs" && m.root != "/" {
		// A Btrfs mount says which subvolume it exposes, and that is the
		// subtree the directory is bound to. Its number is what a renamed or
		// promoted snapshot changes, where the path alone does not. A
		// whole-filesystem mount (root "/", subvolume 5) has no subtree.
		out.Dataset = m.root
		out.DatasetID = btrfsSubvolID(m.super)
	}

	switch {
	case out.FSType == "btrfs":
		// A Btrfs filesystem is its own pool: its members are its devices, and
		// btrfs is the only tool that lists them all and says which are gone.
		out.PoolKind = "btrfs"
		out.PoolID = out.FSUUID
		if !out.OwnMount {
			// A subvolume below the mount is a filesystem tree of its own, with
			// its own device number. Neither the mount nor the folder's inode
			// says which one it is (a snapshot keeps every inode number), so
			// another subvolume put in its place could not be told apart.
			top, err := env.stat(out.MountPoint)
			if err != nil {
				out.Problem = "cannot read the mount point " + out.MountPoint + ": " + err.Error()
				return out, nil
			}
			if top.Dev != st.Dev {
				out.Problem = "it is in a Btrfs subvolume that is not mounted itself, so a snapshot put in its place could not be told apart; mount that subvolume and use the mounted folder"
				return out, nil
			}
		}
		observeBtrfsMembers(ctx, env, ix, &out, src)
	case node.Type == "lvm":
		out.PoolKind = "lvm"
		observeLVMMembers(ctx, env, ix, &out, node)
	case ix.raidAncestor(node.Path) != nil:
		// The filesystem may be on the array or on a partition of it; either way
		// the array's own members are what the pool is built from.
		out.PoolKind = "mdadm"
		observeMDMembers(ctx, env, ix, &out, node)
	default:
		out.PoolKind = "single"
		mem := identityMember(env, ix, node.Path)
		if mem.Absent {
			out.Problem = "the device " + node.Path + " the filesystem is mounted from is not in the device list"
			return out, nil
		}
		out.Members = []domain.AssignmentMember{mem}
	}
	// A device carrying the same uuid is only a mystery while the pool can
	// account for all of its own devices. While it reports one gone, a device
	// still wearing that uuid is what a missing member looks like, and the
	// member being gone is reported on its own.
	if !out.PoolDegraded {
		out.Clones = cloneDevices(ix, node.Path, out.Members, out.FSType, out.FSUUID)
	}
	return out, nil
}

// mountHolding returns the deepest mount containing dir, which is the
// filesystem dir is really on. Bind mounts and subvolume mounts are mounts of
// their own, so they win over the filesystem below them.
func mountHolding(mounts []mountEntry, dir string) *mountEntry {
	var best *mountEntry
	for i := range mounts {
		if !pathUnder(dir, mounts[i].point) {
			continue
		}
		// The last of several mounts on one point is the one on top.
		if best == nil || len(mounts[i].point) >= len(best.point) {
			best = &mounts[i]
		}
	}
	return best
}

// assignmentLsblkArgs asks lsblk for the device tree with each filesystem's
// uuid. The inventory's column list leaves the uuid out because it reports
// devices rather than mounts; here the uuid is the point. Mount points are left
// out too, since the mount table is the authority on those. lsblk reads all of
// this from udev and the kernel, so no idle disk wakes.
var assignmentLsblkArgs = []string{"-J", "-b", "-o", "NAME,PATH,TYPE,SIZE,SERIAL,UUID,FSTYPE,LABEL"}

func identityBlockTree(ctx context.Context, env identityEnv) ([]blockDev, error) {
	out, err := env.runIf(ctx, "lsblk", assignmentLsblkArgs...)
	if err != nil {
		return nil, errors.New("cannot read the device tree: " + err.Error())
	}
	tree, err := parseLsblkTree(out)
	if err != nil {
		return nil, errors.New("cannot read lsblk output: " + err.Error())
	}
	return tree, nil
}

// deviceIndex looks an lsblk node up by its path and walks back up to the
// device it sits on. lsblk nests each device under the ones holding it, so a
// partition, array member, logical volume or encrypted mapping leads to the
// physical disk it is on.
type deviceIndex struct {
	tree   []blockDev
	byPath map[string]*blockDev
	parent map[string]string
}

func indexDevices(tree []blockDev) deviceIndex {
	ix := deviceIndex{tree: tree, byPath: map[string]*blockDev{}, parent: map[string]string{}}
	var walk func(devs []blockDev, parent string)
	walk = func(devs []blockDev, parent string) {
		for i := range devs {
			d := &devs[i]
			if _, seen := ix.byPath[d.Path]; !seen {
				ix.byPath[d.Path] = d
				ix.parent[d.Path] = parent
			}
			walk(d.Children, d.Path)
		}
	}
	walk(tree, "")
	return ix
}

// find returns the first path that names a device, or nil.
func (ix deviceIndex) find(paths ...string) *blockDev {
	for _, p := range paths {
		if d := ix.byPath[p]; d != nil {
			return d
		}
	}
	return nil
}

// topmost returns the outermost device the path leads to: the physical disk, or
// the array or volume itself when the machine's list does not show what it is
// on.
func (ix deviceIndex) topmost(path string) *blockDev {
	cur := ix.byPath[path]
	for cur != nil {
		up := ix.byPath[ix.parent[cur.Path]]
		if up == nil {
			return cur
		}
		cur = up
	}
	return nil
}

// raidAncestor returns the md array a device belongs to, which is the device
// itself or the device it is a partition of.
func (ix deviceIndex) raidAncestor(path string) *blockDev {
	var best *blockDev
	for cur := ix.byPath[path]; cur != nil; cur = ix.byPath[ix.parent[cur.Path]] {
		if strings.HasPrefix(cur.Type, "raid") {
			best = cur
		}
	}
	return best
}

var btrfsSubvolRe = regexp.MustCompile(`(?:^|,)subvolid=(\d+)`)

// btrfsSubvolID returns the subvolume number a mount exposed, from the mount's
// own options. Empty for the filesystem tree itself (number 5), which is not a
// subvolume.
func btrfsSubvolID(superOpts string) string {
	m := btrfsSubvolRe.FindStringSubmatch(superOpts)
	if m == nil {
		return ""
	}
	if n, err := strconv.ParseInt(m[1], 10, 64); err != nil || n == 5 {
		return ""
	}
	return m[1]
}

// assignmentFSInfo reads a filesystem's own uuid and label from its superblock,
// the same order lookupBlockUUID uses, through the given runner. A superblock
// is the only answer that cannot be out of date: lsblk and udev show what they
// recorded last, so a disk reformatted since then would still look like the
// approved one, and a device udev has not tagged at all says nothing there.
// Either value falls back to what the device list holds when the superblock
// does not carry it.
func assignmentFSInfo(ctx context.Context, env identityEnv, dev, fallbackUUID, fallbackLabel string) (string, string) {
	uuid, label := strings.TrimSpace(fallbackUUID), strings.TrimSpace(fallbackLabel)
	out, err := env.runIf(ctx, "blkid", "-p", "-o", "export", "-s", "UUID", "-s", "LABEL", dev)
	if err != nil {
		return uuid, label
	}
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || value == "" {
			continue
		}
		switch key {
		case "UUID":
			uuid = value
		case "LABEL":
			label = value
		}
	}
	return uuid, label
}

// identityMember names the device at path by hardware id, traced through
// whatever partitions, arrays, volumes or mappings lead to it. A path the
// machine no longer lists comes back marked absent, which is how a pool with a
// member gone looks.
func identityMember(env identityEnv, ix deviceIndex, path string) domain.AssignmentMember {
	clean := strings.TrimSpace(path)
	node := ix.find(clean)
	if node == nil && strings.HasPrefix(clean, "/dev/") {
		if real, err := env.resolve(clean); err == nil {
			node = ix.find(real)
		}
	}
	if node == nil {
		return domain.AssignmentMember{
			KernelName: filepath.Base(strings.TrimSuffix(clean, "/")),
			DevicePath: clean,
			Absent:     true,
		}
	}
	m := domain.AssignmentMember{KernelName: node.Name, DevicePath: node.Path}
	// The stable ids and the capacity belong to the whole disk, not to the
	// partition or volume on it.
	if disk := ix.topmost(node.Path); disk != nil && disk.Type == "disk" {
		m.ByID = pickByID(disk.Path, env.byID())
		m.Serial = firstNonEmpty(disk.Serial, env.sysDiskText(disk.Name, "serial"))
		m.WWN = env.sysDiskText(disk.Name, "wwid")
		m.SizeBytes = disk.Size
	}
	return m
}

// poolDevice is one device as a pool tool named it: a path, or a slot the pool
// says it has and that holds nothing.
type poolDevice struct {
	path string
	name string
	gone bool
}

// membersFromPoolNames names each device a pool reported.
func membersFromPoolNames(env identityEnv, ix deviceIndex, names []poolDevice) []domain.AssignmentMember {
	out := make([]domain.AssignmentMember, 0, len(names))
	for _, n := range names {
		if n.gone {
			out = append(out, domain.AssignmentMember{KernelName: n.name, DevicePath: n.name, Absent: true})
			continue
		}
		out = append(out, identityMember(env, ix, n.path))
	}
	return out
}

// observeBtrfsMembers fills in the devices of the Btrfs filesystem out is on,
// from `btrfs filesystem show`, which is the only thing that lists every
// device of a Btrfs filesystem and says which of them are missing. It takes a
// mount point, and refuses a folder inside one.
func observeBtrfsMembers(ctx context.Context, env identityEnv, ix deviceIndex, out *domain.ObservedAssignment, src string) {
	stdout, err := env.runIf(ctx, "btrfs", "filesystem", "show", out.MountPoint)
	if err != nil {
		out.Problem = "cannot read the Btrfs filesystem: " + err.Error()
		return
	}
	pools, _ := parseBtrfsShow(stdout)
	pool := btrfsPoolFor(pools, src, out.MountSource)
	if pool == nil {
		out.Problem = "`btrfs filesystem show` did not report a filesystem for " + out.MountPoint
		return
	}
	out.PoolName = pool.Name
	out.PoolDegraded = pool.State == "degraded"
	names := make([]poolDevice, 0, len(pool.Members))
	for _, m := range pool.Members {
		if m.Path == "" || m.State == "faulted" {
			names = append(names, poolDevice{name: firstNonEmpty(m.Name, "a missing device of the filesystem"), gone: true})
			continue
		}
		names = append(names, poolDevice{path: m.Path})
	}
	out.Members = membersFromPoolNames(env, ix, names)
}

// btrfsPoolFor picks the pool a mount belongs to: the one holding a device the
// mount names, or the only one there is.
func btrfsPoolFor(pools []domain.Pool, paths ...string) *domain.Pool {
	for i := range pools {
		for _, m := range pools[i].Members {
			for _, p := range paths {
				if m.Path != "" && m.Path == p {
					return &pools[i]
				}
			}
		}
	}
	if len(pools) == 1 {
		return &pools[0]
	}
	return nil
}

// observeMDMembers fills in the devices of the md array the filesystem is on,
// from /proc/mdstat, which lists every member and marks the ones that failed.
func observeMDMembers(ctx context.Context, env identityEnv, ix deviceIndex, out *domain.ObservedAssignment, node *blockDev) {
	array := ix.raidAncestor(node.Path)
	if array == nil {
		out.Problem = "cannot tell which md array " + node.Path + " belongs to"
		return
	}
	out.PoolName = array.Name
	pools, _ := parseMDStat(env.text(filepath.Join(env.procRoot, "mdstat")))
	var md *domain.Pool
	for i := range pools {
		if pools[i].Name == array.Name {
			md = &pools[i]
			break
		}
	}
	if md == nil {
		out.Problem = "/proc/mdstat has no entry for " + array.Name
		return
	}
	out.PoolDegraded = md.State == "degraded"
	names := make([]poolDevice, 0, len(md.Members))
	for _, m := range md.Members {
		if m.Path == "" || m.State == "faulted" {
			names = append(names, poolDevice{name: firstNonEmpty(m.Name, "a failed device of "+array.Name), gone: true})
			continue
		}
		names = append(names, poolDevice{path: m.Path})
		// Each member carries the array's own uuid in its RAID superblock, so
		// one of them says the array is the approved one even where a member
		// was rebuilt and the filesystem kept its uuid.
		if out.PoolID == "" && m.State == "online" {
			out.PoolID = assignmentPoolUUID(ctx, env, m.Path)
		}
	}
	out.Members = membersFromPoolNames(env, ix, names)
}

// assignmentPoolUUID reads a device's RAID member uuid, which identifies the
// array rather than the filesystem on it.
func assignmentPoolUUID(ctx context.Context, env identityEnv, dev string) string {
	out, err := env.runIf(ctx, "blkid", "-p", "-s", "UUID", "-o", "value", dev)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// assignmentLVMArgs asks lvm for the volumes with the ids that do not change
// when a volume group is renamed or a device renumbered, and for each volume's
// health, which is how a missing physical volume shows.
var assignmentLVMArgs = []string{"--reportformat", "json", "--units", "b", "--nosuffix", "-o", "lv_name,vg_name,lv_uuid,vg_uuid,lv_health_status"}

// observeLVMMembers fills in the volume group a logical volume belongs to, the
// volume itself, and the physical volumes the group is built from.
func observeLVMMembers(ctx context.Context, env identityEnv, ix deviceIndex, out *domain.ObservedAssignment, node *blockDev) {
	lvs, err := env.runIf(ctx, "lvs", assignmentLVMArgs...)
	if err != nil {
		out.Problem = "cannot read logical volumes: " + err.Error()
		return
	}
	var lv map[string]string
	for _, row := range lvmReportRows(lvs, "lv") {
		if lvmDeviceName(row["vg_name"], row["lv_name"]) == node.Name {
			lv = row
			break
		}
	}
	if lv == nil {
		out.Problem = "lvs did not report the volume " + node.Name + " the filesystem is mounted from"
		return
	}
	out.PoolName = lv["vg_name"]
	out.PoolID = firstNonEmpty(lv["vg_uuid"])
	out.Dataset = lv["vg_name"] + "/" + lv["lv_name"]
	out.DatasetID = firstNonEmpty(lv["lv_uuid"])
	out.PoolDegraded = firstNonEmpty(lv["lv_health_status"]) != ""
	pvs, err := env.runIf(ctx, "pvs", lvmPVArgs...)
	if err != nil {
		out.Problem = "cannot read physical volumes: " + err.Error()
		return
	}
	var names []poolDevice
	for _, row := range lvmReportRows(pvs, "pv") {
		if row["vg_name"] != out.PoolName {
			continue
		}
		if p := firstNonEmpty(row["pv_name"]); p != "" && p != "[unknown]" {
			names = append(names, poolDevice{path: p})
		} else {
			names = append(names, poolDevice{name: "a physical volume of " + out.PoolName, gone: true})
		}
	}
	if len(names) == 0 {
		out.Problem = "pvs reported no physical volumes in volume group " + out.PoolName
		return
	}
	out.Members = membersFromPoolNames(env, ix, names)
}

// lvmDeviceName is the device-mapper name lvm gives a volume, which is what the
// kernel and lsblk call it. Lvm escapes a dash in a name as a double dash.
func lvmDeviceName(vg, lv string) string {
	escape := func(s string) string { return strings.ReplaceAll(s, "-", "--") }
	return escape(vg) + "-" + escape(lv)
}

// lvmReportRows reads one report section of lvm's JSON output.
func lvmReportRows(out, key string) []map[string]string {
	var doc struct {
		Report []map[string][]map[string]string `json:"report"`
	}
	if json.Unmarshal([]byte(out), &doc) != nil {
		return nil
	}
	var rows []map[string]string
	for _, r := range doc.Report {
		rows = append(rows, r[key]...)
	}
	return rows
}

// observeZFSAssignment fills in a ZFS mount. A ZFS mount names a dataset rather
// than a device, and the dataset's own GUID is what identifies it: a received
// copy has a different one, so it cannot be mistaken for the original. The
// pool's devices and health come from zpool.
func observeZFSAssignment(ctx context.Context, env identityEnv, ix deviceIndex, out *domain.ObservedAssignment) {
	out.PoolKind = "zfs"
	out.Dataset = firstNonEmpty(out.MountSource)
	out.PoolName = out.Dataset
	if i := strings.Index(out.Dataset, "/"); i > 0 {
		out.PoolName = out.Dataset[:i]
	}
	pool := out.PoolName
	list, err := env.runIf(ctx, "zpool", "list", "-Hp", "-o", "name,guid,health")
	if err != nil {
		out.Problem = "cannot read zfs pools: " + err.Error()
		return
	}
	var guids [][2]string // pool name and guid, for the duplicate check below
	for _, line := range strings.Split(list, "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 3 {
			continue
		}
		name, guid, health := firstNonEmpty(f[0]), firstNonEmpty(f[1]), firstNonEmpty(f[2])
		if name == "" || guid == "" || name == "name" {
			continue
		}
		guids = append(guids, [2]string{name, guid})
		if name != pool {
			continue
		}
		out.PoolID = guid
		out.PoolDegraded = !strings.EqualFold(health, "ONLINE")
	}
	if out.PoolID == "" {
		out.Problem = "zpool list has no entry for pool " + pool
		return
	}
	// A pool imported twice carries its guid twice, and then nothing can say
	// which copy the mount is on.
	for _, g := range guids {
		if g[0] != pool && g[1] == out.PoolID {
			out.Clones = append(out.Clones, g[0])
		}
	}
	ds, err := env.runIf(ctx, "zfs", "list", "-Hp", "-o", "name,guid")
	if err != nil {
		out.Problem = "cannot read zfs datasets: " + err.Error()
		return
	}
	for _, line := range strings.Split(ds, "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 2 && firstNonEmpty(f[0]) == out.Dataset {
			out.FSUUID = firstNonEmpty(f[1])
			out.DatasetID = out.FSUUID
			break
		}
	}
	if out.FSUUID == "" {
		out.Problem = "zfs list has no entry for dataset " + out.Dataset
		return
	}
	status, err := env.runIf(ctx, "zpool", "status", "-P", pool)
	if err != nil {
		out.Problem = "cannot read pool " + pool + ": " + err.Error()
		return
	}
	zpool := &domain.Pool{Kind: "zfs", Name: pool, State: "online"}
	parseZPoolStatus(zpool, status)
	if zpool.State == "degraded" {
		out.PoolDegraded = true
	}
	names := make([]poolDevice, 0, len(zpool.Members))
	for _, m := range zpool.Members {
		if m.Path == "" || m.State != "online" {
			names = append(names, poolDevice{name: firstNonEmpty(m.Name, "a missing device of "+pool), gone: true})
			continue
		}
		names = append(names, poolDevice{path: m.Path})
	}
	out.Members = membersFromPoolNames(env, ix, names)
}

// cloneDevices names the devices carrying the same filesystem uuid as the one
// mounted, which is what a copied filesystem looks like. The mounted filesystem
// and the pool it is on are left out: btrfs and md name every member of a
// mirror with one filesystem uuid, so a mirror would otherwise look like copies
// of itself. The uuids are udev's: reading every superblock to be certain would
// wake every disk to confirm an answer the mounted device already gives.
func cloneDevices(ix deviceIndex, fsDev string, members []domain.AssignmentMember, fsType, uuid string) []string {
	if uuid == "" {
		return nil
	}
	own := map[string]bool{}
	note := func(path string) {
		own[path] = true
		if top := ix.topmost(path); top != nil {
			own[top.Path] = true
		}
	}
	note(fsDev)
	for _, m := range members {
		note(m.DevicePath)
	}
	var out []string
	seen := map[string]bool{}
	var walk func(devs []blockDev)
	walk = func(devs []blockDev) {
		for i := range devs {
			d := &devs[i]
			if !seen[d.Path] && strings.EqualFold(d.FSType, fsType) && strings.EqualFold(d.UUID, uuid) {
				seen[d.Path] = true
				top := ix.topmost(d.Path)
				if !own[d.Path] && (top == nil || !own[top.Path]) {
					out = append(out, d.Path)
				}
			}
			walk(d.Children)
		}
	}
	walk(ix.tree)
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
