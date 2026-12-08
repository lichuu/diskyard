package system

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"diskyard/internal/model"
)

// HostVolumes is Volumes on a real host: the mount table, statfs and the
// unprivileged Btrfs ioctls to read; zfs and btrfs, in the shapes
// CheckVolumeCommand allows, to change.
type HostVolumes struct{}

// Filesystem magic numbers (statfs f_type).
const (
	zfsMagic   = 0x2fc12fc1
	btrfsMagic = 0x9123683e
)

// btrfsSubvolIno is the inode number of every Btrfs subvolume's top
// directory (BTRFS_FIRST_FREE_OBJECTID).
const btrfsSubvolIno = 256

// mountEntry is one line of /proc/self/mountinfo.
type mountEntry struct {
	dev        string // major:minor
	root       string
	mountPoint string
	fstype     string
	source     string
}

// unescapeMount undoes the octal escapes the kernel writes for space, tab,
// newline and backslash in a mount table field.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseMountinfo reads /proc/self/mountinfo. A line it cannot read is
// skipped: the kernel writes this file, and one odd line must not hide
// every other mount.
func parseMountinfo(data string) []mountEntry {
	var out []mountEntry
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		sep := -1
		for i := 6; i < len(f); i++ {
			if f[i] == "-" {
				sep = i
				break
			}
		}
		if len(f) < 7 || sep < 0 || sep+2 >= len(f) {
			continue
		}
		out = append(out, mountEntry{dev: f[2], root: unescapeMount(f[3]), mountPoint: unescapeMount(f[4]),
			fstype: f[sep+1], source: unescapeMount(f[sep+2])})
	}
	return out
}

func devString(dev uint64) string {
	major := (dev>>8)&0xfff | (dev>>32)&^uint64(0xfff)
	minor := dev&0xff | (dev>>12)&^uint64(0xff)
	return fmt.Sprintf("%d:%d", major, minor)
}

// mountOf finds the mount the folder at path (with device dev) is on: the
// one with the same device whose mount point is path, or else the longest
// mount point above path. ok is false when none matches.
func mountOf(mounts []mountEntry, dev uint64, path string) (m mountEntry, ok bool) {
	d := devString(dev)
	best := -1
	for _, e := range mounts {
		if e.dev != d {
			continue
		}
		if e.mountPoint == path {
			return e, true
		}
		if (e.mountPoint == "/" || strings.HasPrefix(path, e.mountPoint+"/")) && len(e.mountPoint) > best {
			m, best, ok = e, len(e.mountPoint), true
		}
	}
	return m, ok
}

func readMounts() ([]mountEntry, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("could not read the mount table: %w", err)
	}
	return parseMountinfo(string(data)), nil
}

func (h HostVolumes) Inspect(ctx context.Context, path string) (Volume, error) {
	v := Volume{Path: path, Kind: KindDirectory}
	st, err := statDir(path)
	if err != nil {
		return v, fmt.Errorf("could not look at %s: %w", path, err)
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return v, fmt.Errorf("could not look at the filesystem of %s: %w", path, err)
	}
	switch uint32(fs.Type) {
	case zfsMagic:
		v.Filesystem = "zfs"
		mounts, err := readMounts()
		if err != nil {
			return v, err
		}
		m, ok := mountOf(mounts, st.Dev, path)
		if !ok || m.fstype != "zfs" {
			return v, fmt.Errorf("%s is on ZFS, but no ZFS mount in the mount table holds it", path)
		}
		v.Dataset = m.source
		v.DatasetTop = m.mountPoint == path
		v.LimitReason = fmt.Sprintf("%s is a folder inside ZFS dataset %s, not a dataset of its own, so it has no limit of its own.", path, m.source)
		if m.mountPoint != path {
			return v, nil
		}
		if !ValidDatasetName(m.source) || !strings.Contains(m.source, "/") {
			v.LimitReason = fmt.Sprintf("%s is the top of ZFS dataset %s, which diskyard does not change: it handles child datasets whose names are letters, digits and _ . : -.", path, m.source)
			if !strings.Contains(m.source, "/") {
				v.LimitReason = fmt.Sprintf("%s is the top of pool %s itself; diskyard limits and snapshots only datasets inside a pool.", path, m.source)
			}
			return v, nil
		}
		v.Kind = KindDataset
		return v, h.zfsSizes(ctx, &v)
	case btrfsMagic:
		v.Filesystem = "btrfs"
		v.LimitReason = fmt.Sprintf("%s is a folder on Btrfs, not a subvolume of its own, so it has no limit of its own.", path)
		if st.Ino != btrfsSubvolIno {
			return v, nil
		}
		v.Kind = KindSubvolume
		return v, btrfsInspect(&v)
	}
	if mounts, err := readMounts(); err == nil {
		if m, ok := mountOf(mounts, st.Dev, path); ok {
			v.Filesystem = m.fstype
		}
	}
	v.LimitReason = fmt.Sprintf("%s is a plain folder, so it has no limit of its own; a limit needs a ZFS dataset or a Btrfs subvolume with quotas.", path)
	return v, nil
}

// zfsDataset is one line of zfs list.
type zfsDataset struct {
	name                                string
	used, referenced, refquota, bysnaps int64
	mountpoint, snapdir                 string
}

func parseZFSList(out string) ([]zfsDataset, error) {
	var list []zfsDataset
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 7 {
			return nil, fmt.Errorf("zfs list printed a line diskyard cannot read: %q", line)
		}
		var nums [4]int64
		for i := range nums {
			n, err := strconv.ParseInt(f[i+1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("zfs list printed a size diskyard cannot read: %q", f[i+1])
			}
			nums[i] = n
		}
		list = append(list, zfsDataset{name: f[0], used: nums[0], referenced: nums[1], refquota: nums[2], bysnaps: nums[3], mountpoint: f[5], snapdir: f[6]})
	}
	return list, nil
}

func zfsGet(ctx context.Context, ds string) (zfsDataset, error) {
	out, err := runVolumeOK(ctx, "zfs", "list", "-Hp", "-o", zfsListProps, ds)
	if err != nil {
		return zfsDataset{}, err
	}
	list, err := parseZFSList(out)
	if err != nil {
		return zfsDataset{}, err
	}
	if len(list) != 1 || list[0].name != ds {
		return zfsDataset{}, fmt.Errorf("zfs list did not describe %s", ds)
	}
	return list[0], nil
}

func (h HostVolumes) zfsSizes(ctx context.Context, v *Volume) error {
	d, err := zfsGet(ctx, v.Dataset)
	if err != nil {
		return err
	}
	v.UsedBytes = i64p(d.referenced)
	v.SnapshotsBytes = i64p(d.bysnaps)
	v.SnapDir = d.snapdir
	if d.refquota > 0 {
		v.LimitBytes = i64p(d.refquota)
	}
	v.CanLimit, v.LimitReason = true, ""
	return nil
}

func (h HostVolumes) Options(ctx context.Context, path string) ([]FolderOption, error) {
	parent, name := filepath.Dir(path), filepath.Base(path)
	pv, err := h.Inspect(ctx, parent)
	if err != nil {
		return nil, err
	}
	ds := FolderOption{Kind: KindDataset}
	sv := FolderOption{Kind: KindSubvolume}
	switch pv.Filesystem {
	case "zfs":
		sv.Reason = fmt.Sprintf("%s is on ZFS, not Btrfs.", parent)
		switch {
		case !pv.DatasetTop:
			ds.Reason = fmt.Sprintf("%s is a folder inside ZFS dataset %s, not the top of a dataset, so a dataset made here would not be mounted at %s; make the new folder directly in the folder of a dataset.", parent, pv.Dataset, path)
		case !ValidDatasetName(pv.Dataset):
			ds.Reason = fmt.Sprintf("diskyard does not make datasets under %s: it handles dataset names of letters, digits and _ . : - only.", pv.Dataset)
		case !ValidDatasetComponent(name):
			ds.Reason = fmt.Sprintf("%q cannot be part of a dataset's name; for a dataset, name the folder with letters, digits and _ . : - only, starting with a letter or digit.", name)
		case VolumeToolPath("zfs") == "":
			ds.Reason = "The zfs command is not installed."
		default:
			child := pv.Dataset + "/" + name
			d, err := zfsGet(ctx, pv.Dataset)
			if err != nil {
				return nil, err
			}
			if d.mountpoint != parent {
				ds.Reason = fmt.Sprintf("Dataset %s is mounted at %s by its mountpoint property %q, so a child dataset would not be mounted at %s.", pv.Dataset, parent, d.mountpoint, path)
				break
			}
			if _, err := zfsGet(ctx, child); err == nil {
				ds.Reason = fmt.Sprintf("Dataset %s exists already, mounted somewhere else; pick another name.", child)
				break
			}
			ds.Available, ds.CanLimit, ds.Dataset = true, true, child
		}
	case "btrfs":
		ds.Reason = fmt.Sprintf("%s is on Btrfs, not ZFS.", parent)
		if VolumeToolPath("btrfs") == "" {
			sv.Reason = "The btrfs command is not installed."
			break
		}
		sv.Available = true
		quotas, err := btrfsQuotas(parent)
		if err != nil {
			return nil, err
		}
		sv.CanLimit = quotas
		if !quotas {
			sv.LimitReason = btrfsNoQuotas(parent)
		}
	default:
		fs := pv.Filesystem
		if fs == "" {
			fs = "a filesystem diskyard could not tell"
		}
		ds.Reason = fmt.Sprintf("%s is on %s, not ZFS.", parent, fs)
		sv.Reason = fmt.Sprintf("%s is on %s, not Btrfs.", parent, fs)
	}
	if !ds.Available && ds.LimitReason == "" {
		ds.LimitReason = ds.Reason
	}
	if !sv.Available && sv.LimitReason == "" {
		sv.LimitReason = sv.Reason
	}
	return []FolderOption{ds, sv}, nil
}

// btrfsNoQuotas says why a subvolume on the filesystem of path cannot have a
// limit.
func btrfsNoQuotas(path string) string {
	return fmt.Sprintf("Btrfs quotas are off on the filesystem of %s, and diskyard never turns them on: on a large filesystem they slow writes, snapshots and deletes. Turn them on yourself (btrfs quota enable on its mount point) to set limits.", path)
}

func (h HostVolumes) Create(ctx context.Context, kind, path string, limit *int64) error {
	switch kind {
	case KindDataset:
		parent := filepath.Dir(path)
		pv, err := h.Inspect(ctx, parent)
		if err != nil {
			return err
		}
		ds := pv.Dataset + "/" + filepath.Base(path)
		args := []string{"create", ds}
		if limit != nil {
			args = []string{"create", "-o", "refquota=" + strconv.FormatInt(*limit, 10), ds}
		}
		_, err = runVolumeOK(ctx, "zfs", args...)
		return err
	case KindSubvolume:
		_, err := runVolumeOK(ctx, "btrfs", "subvolume", "create", path)
		return err
	}
	return fmt.Errorf("cannot make a %s", kind)
}

// Remove takes away a dataset or subvolume just made, and only an empty
// one: a folder that holds anything is left alone.
func (h HostVolumes) Remove(ctx context.Context, kind, path string) error {
	v, err := h.Inspect(ctx, path)
	if err != nil {
		return err
	}
	if v.Kind != kind {
		return fmt.Errorf("%s is not a %s", path, kind)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(1)
	_ = f.Close()
	if !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("%s is no longer empty (%s), so it is left as it is", path, names[0])
		}
		return err
	}
	if kind == KindDataset {
		_, err = runVolumeOK(ctx, "zfs", "destroy", v.Dataset)
		return err
	}
	_, err = runVolumeOK(ctx, "btrfs", "subvolume", "delete", path)
	return err
}

func (h HostVolumes) SetLimit(ctx context.Context, v Volume, limit *int64) error {
	value := "none"
	if limit != nil {
		value = strconv.FormatInt(*limit, 10)
	}
	switch v.Kind {
	case KindDataset:
		_, err := runVolumeOK(ctx, "zfs", "set", "refquota="+value, v.Dataset)
		return err
	case KindSubvolume:
		_, err := runVolumeOK(ctx, "btrfs", "qgroup", "limit", value, v.Path)
		return err
	}
	return errors.New(v.LimitReason)
}

func parseZFSSnapshots(ds, out string) ([]VolumeSnapshot, error) {
	list := []VolumeSnapshot{}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("zfs list printed a line diskyard cannot read: %q", line)
		}
		d, name, ok := strings.Cut(f[0], "@")
		if !ok || d != ds {
			continue
		}
		var nums [3]int64
		for i := range nums {
			n, err := strconv.ParseInt(f[i+1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("zfs list printed a number diskyard cannot read: %q", f[i+1])
			}
			nums[i] = n
		}
		t := time.Unix(nums[0], 0).UTC()
		list = append(list, VolumeSnapshot{Name: name, Created: &t, UsedBytes: i64p(nums[1]), ReferencedBytes: i64p(nums[2])})
	}
	sortSnapshots(list)
	return list, nil
}

// sortSnapshots orders snapshots oldest first, by name where the time is
// the same or unknown.
func sortSnapshots(list []VolumeSnapshot) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		switch {
		case a.Created != nil && b.Created != nil && !a.Created.Equal(*b.Created):
			return a.Created.Before(*b.Created)
		case (a.Created == nil) != (b.Created == nil):
			return a.Created == nil
		}
		return a.Name < b.Name
	})
}

func (h HostVolumes) Snapshots(ctx context.Context, v Volume) ([]VolumeSnapshot, error) {
	switch v.Kind {
	case KindDataset:
		out, err := runVolumeOK(ctx, "zfs", "list", "-Hp", "-t", "snapshot", "-d", "1", "-o", zfsSnapProps, v.Dataset)
		if err != nil {
			return nil, err
		}
		return parseZFSSnapshots(v.Dataset, out)
	case KindSubvolume:
		return btrfsSnapshots(v)
	}
	return nil, errors.New(NotSnapshottable(v))
}

func (h HostVolumes) Snapshot(ctx context.Context, v Volume, name string) error {
	switch v.Kind {
	case KindDataset:
		_, err := runVolumeOK(ctx, "zfs", "snapshot", v.Dataset+"@"+name)
		return err
	case KindSubvolume:
		dir := filepath.Join(v.Path, model.BtrfsSnapDir)
		if err := btrfsSnapDir(v.Path); err != nil {
			return err
		}
		if fileExists(filepath.Join(dir, name)) {
			return fmt.Errorf("%s exists already", filepath.Join(dir, name))
		}
		_, err := runVolumeOK(ctx, "btrfs", "subvolume", "snapshot", "-r", v.Path, filepath.Join(dir, name))
		return err
	}
	return errors.New(NotSnapshottable(v))
}

func (h HostVolumes) DeleteSnapshot(ctx context.Context, v Volume, name string) error {
	switch v.Kind {
	case KindDataset:
		_, err := runVolumeOK(ctx, "zfs", "destroy", v.Dataset+"@"+name)
		return err
	case KindSubvolume:
		// Only a snapshot of this very subvolume, in its own directory.
		list, err := btrfsSnapshots(v)
		if err != nil {
			return err
		}
		for _, s := range list {
			if s.Name == name {
				_, err := runVolumeOK(ctx, "btrfs", "subvolume", "delete", filepath.Join(v.Path, model.BtrfsSnapDir, name))
				return err
			}
		}
		return fmt.Errorf("%s has no snapshot called %s", v.Path, name)
	}
	return errors.New(NotSnapshottable(v))
}

// btrfsSnapDir makes the subvolume's .snapshots directory when it is
// missing (owned by root, 0755) and refuses one that is not a directory
// of the subvolume itself.
func btrfsSnapDir(path string) error {
	dir := filepath.Join(path, model.BtrfsSnapDir)
	if err := syscall.Mkdir(dir, 0o755); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("could not make %s: %w", dir, err)
	}
	if _, err := statDir(dir); err != nil {
		return fmt.Errorf("%s cannot hold snapshots: %w", dir, err)
	}
	return nil
}

// --- Btrfs, read through ioctls every user may make ---

const (
	// BTRFS_IOC_GET_SUBVOL_INFO, _IOR(0x94, 60, 504 bytes): since Linux
	// 4.18, allowed to every user.
	btrfsIocGetSubvolInfo = 0x81f8943c
	btrfsSubvolInfoSize   = 504
	// BTRFS_IOC_FS_INFO, _IOR(0x94, 31, 1024 bytes).
	btrfsIocFSInfo  = 0x8400941f
	btrfsFSInfoSize = 1024
	// BTRFS_ROOT_SUBVOL_RDONLY in the root item's flags, which is what
	// GET_SUBVOL_INFO returns (not BTRFS_SUBVOL_RDONLY, 1 << 1, the flag
	// of the snapshot-creating ioctls).
	btrfsSubvolRdonly = 1 << 0
)

// btrfsSubvolInfo is what diskyard reads of struct
// btrfs_ioctl_get_subvol_info_args.
type btrfsSubvolInfo struct {
	id         uint64
	uuid       string
	parentUUID string
	readOnly   bool
	otime      time.Time
}

func ioctl(fd int, req uintptr, buf []byte) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&buf[0])))
	if e != 0 {
		return e
	}
	return nil
}

func formatUUID(b []byte) string {
	var zero [16]byte
	if string(b) == string(zero[:]) {
		return ""
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// parseSubvolInfo reads the fields diskyard uses from the ioctl's buffer:
// treeid at 0, flags at 288, uuid at 296, parent_uuid at 312, otime (u64
// seconds, u32 nanoseconds) at 392.
func parseSubvolInfo(buf []byte) btrfsSubvolInfo {
	le := binary.LittleEndian
	info := btrfsSubvolInfo{
		id:         le.Uint64(buf[0:8]),
		readOnly:   le.Uint64(buf[288:296])&btrfsSubvolRdonly != 0,
		uuid:       formatUUID(buf[296:312]),
		parentUUID: formatUUID(buf[312:328]),
	}
	if sec := le.Uint64(buf[392:400]); sec != 0 {
		info.otime = time.Unix(int64(sec), int64(le.Uint32(buf[400:404]))).UTC()
	}
	return info
}

func btrfsOpen(path string) (int, error) {
	return syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
}

func btrfsSubvol(path string) (btrfsSubvolInfo, error) {
	fd, err := btrfsOpen(path)
	if err != nil {
		return btrfsSubvolInfo{}, err
	}
	defer func() { _ = syscall.Close(fd) }()
	buf := make([]byte, btrfsSubvolInfoSize)
	if err := ioctl(fd, btrfsIocGetSubvolInfo, buf); err != nil {
		return btrfsSubvolInfo{}, fmt.Errorf("could not read the Btrfs subvolume %s: %w", path, err)
	}
	return parseSubvolInfo(buf), nil
}

// btrfsFSID returns the filesystem's uuid, which names it under
// /sys/fs/btrfs.
func btrfsFSID(path string) (string, error) {
	fd, err := btrfsOpen(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = syscall.Close(fd) }()
	buf := make([]byte, btrfsFSInfoSize)
	if err := ioctl(fd, btrfsIocFSInfo, buf); err != nil {
		return "", fmt.Errorf("could not read the Btrfs filesystem of %s: %w", path, err)
	}
	return formatUUID(buf[16:32]), nil
}

// btrfsQuotas reports whether quotas are on for the filesystem of path:
// the kernel lists quota groups in sysfs only then.
func btrfsQuotas(path string) (bool, error) {
	fsid, err := btrfsFSID(path)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(filepath.Join("/sys/fs/btrfs", fsid, "qgroups"))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	}
	return false, err
}

// qgroupValue reads one number of quota group 0/id.
func qgroupValue(fsid string, id uint64, name string) (int64, error) {
	data, err := os.ReadFile(filepath.Join("/sys/fs/btrfs", fsid, "qgroups", fmt.Sprintf("0_%d", id), name))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
}

func btrfsInspect(v *Volume) error {
	info, err := btrfsSubvol(v.Path)
	if err != nil {
		return err
	}
	v.SubvolumeID, v.UUID = info.id, info.uuid
	fsid, err := btrfsFSID(v.Path)
	if err != nil {
		return err
	}
	quotas, err := btrfsQuotas(v.Path)
	if err != nil {
		return err
	}
	v.Quotas = quotas
	if !quotas {
		v.LimitReason = btrfsNoQuotas(v.Path)
		return nil
	}
	if VolumeToolPath("btrfs") == "" {
		v.LimitReason = "The btrfs command is not installed."
	} else {
		v.CanLimit, v.LimitReason = true, ""
	}
	if n, err := qgroupValue(fsid, info.id, "referenced"); err == nil {
		v.UsedBytes = i64p(n)
	}
	flags, ferr := qgroupValue(fsid, info.id, "limit_flags")
	max, merr := qgroupValue(fsid, info.id, "max_referenced")
	if ferr == nil && merr == nil && flags&1 != 0 && max > 0 {
		v.LimitBytes = i64p(max)
	}
	return nil
}

// btrfsSnapshots lists the read-only snapshots of the subvolume in its
// .snapshots directory: the entries that are subvolumes made from it.
// Anything else there (snapper's numbered folders, other subvolumes) is
// not listed.
func btrfsSnapshots(v Volume) ([]VolumeSnapshot, error) {
	dir := filepath.Join(v.Path, model.BtrfsSnapDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []VolumeSnapshot{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not list %s: %w", dir, err)
	}
	var fsid string
	if v.Quotas {
		fsid, _ = btrfsFSID(v.Path)
	}
	list := []VolumeSnapshot{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		st, err := statDir(p)
		if err != nil || st.Ino != btrfsSubvolIno {
			continue
		}
		info, err := btrfsSubvol(p)
		if err != nil || v.UUID == "" || info.parentUUID != v.UUID || !info.readOnly {
			continue
		}
		s := VolumeSnapshot{Name: e.Name()}
		if !info.otime.IsZero() {
			t := info.otime
			s.Created = &t
		}
		if fsid != "" {
			if n, err := qgroupValue(fsid, info.id, "exclusive"); err == nil {
				s.UsedBytes = i64p(n)
			}
			if n, err := qgroupValue(fsid, info.id, "referenced"); err == nil {
				s.ReferencedBytes = i64p(n)
			}
		}
		list = append(list, s)
	}
	sortSnapshots(list)
	return list, nil
}
