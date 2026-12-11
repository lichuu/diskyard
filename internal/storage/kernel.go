package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"syscall"
	"unsafe"
)

// Kernel answers what no file says and a tool would need more for than the
// packaged service's sandbox allows: each call is one system call that
// needs no capability and opens no device node. An FS that is also a Kernel
// is asked; with one that is not, or that fails, the report does without
// (see probeBtrfs, probeMergerfs and probeSnapraid).
type Kernel interface {
	// BtrfsDevices names the device behind each of the device ids of the
	// Btrfs filesystem mounted at mountpoint, as "/dev/sdb1". An id with
	// no device (a missing one) is left out.
	BtrfsDevices(mountpoint string, devids []int64) (map[int64]string, error)
	// Xattr reads one extended attribute of a file.
	Xattr(path, name string) (string, error)
	// Space is statfs: the filesystem's size, what is used and what is free
	// to its users, in bytes.
	Space(path string) (size, used, free int64, err error)
	// Device is the id of the filesystem a path is on (stat's st_dev). Two
	// paths with the same id are on the same mounted filesystem.
	Device(path string) (uint64, error)
}

// btrfsIocDevInfo is BTRFS_IOC_DEV_INFO, _IOWR(0x94, 30, struct
// btrfs_ioctl_dev_info_args): the device id in the first eight bytes going
// in, and the device's path in the last 1024 of the 4096 coming out
// (linux/btrfs.h). The kernel asks for no capability (fs/btrfs/ioctl.c
// btrfs_ioctl_dev_info).
const (
	btrfsIocDevInfo    = 0xd000941e
	btrfsDevInfoSize   = 4096
	btrfsDevInfoPathAt = 3072
)

func (OSFS) BtrfsDevices(mountpoint string, devids []int64) (map[int64]string, error) {
	fd, err := syscall.Open(mountpoint, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.Close(fd) }()
	out := map[int64]string{}
	for _, id := range devids {
		var args [btrfsDevInfoSize]byte
		binary.NativeEndian.PutUint64(args[:8], uint64(id))
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), btrfsIocDevInfo, uintptr(unsafe.Pointer(&args[0])))
		if errno == syscall.ENODEV {
			continue
		}
		if errno != 0 {
			return nil, errno
		}
		path := args[btrfsDevInfoPathAt:]
		if i := bytes.IndexByte(path, 0); i >= 0 {
			path = path[:i]
		}
		if len(path) > 0 {
			out[id] = string(path)
		}
	}
	return out, nil
}

func (OSFS) Xattr(path, name string) (string, error) {
	buf := make([]byte, 64<<10)
	n, err := syscall.Getxattr(path, name, buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

func (OSFS) Space(path string) (size, used, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, 0, err
	}
	unit := int64(st.Frsize)
	if unit <= 0 {
		unit = int64(st.Bsize)
	}
	size = int64(st.Blocks) * unit
	return size, size - int64(st.Bfree)*unit, int64(st.Bavail) * unit, nil
}

func (OSFS) Device(path string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Dev), nil
}

// MapFS answers from its maps, and errors.ErrUnsupported for what they do
// not hold, so a test that sets none of them reads as an FS that is no
// Kernel. Device gives a path's entry in Errs first.

func (m MapFS) BtrfsDevices(mountpoint string, devids []int64) (map[int64]string, error) {
	all, ok := m.BtrfsDevs[mountpoint]
	if !ok {
		return nil, errors.ErrUnsupported
	}
	out := map[int64]string{}
	for _, id := range devids {
		if name, ok := all[id]; ok {
			out[id] = name
		}
	}
	return out, nil
}

func (m MapFS) Xattr(path, name string) (string, error) {
	v, ok := m.Xattrs[path+" "+name]
	if !ok {
		return "", errors.ErrUnsupported
	}
	return v, nil
}

func (m MapFS) Space(path string) (size, used, free int64, err error) {
	v, ok := m.Spaces[path]
	if !ok {
		return 0, 0, 0, errors.ErrUnsupported
	}
	return v[0], v[1], v[2], nil
}

func (m MapFS) Device(path string) (uint64, error) {
	if err, ok := m.Errs[path]; ok {
		return 0, err
	}
	v, ok := m.Devices[path]
	if !ok {
		return 0, errors.ErrUnsupported
	}
	return v, nil
}

// onRootFilesystem says whether dir is on the filesystem mounted at "/":
// what a mount point looks like when nothing is mounted on it. It walks up
// while the parent is on the same filesystem, as the SnapRAID sync guard
// does (internal/maint). known is false when a directory could not be read
// for a reason other than not being there.
func onRootFilesystem(k Kernel, dir string) (onRoot, known bool) {
	for dir != "/" && dir != "." && dir != "" {
		parent := parentDir(dir)
		a, err := k.Device(dir)
		if err != nil {
			return false, false
		}
		b, err := k.Device(parent)
		if err != nil {
			return false, false
		}
		if a != b {
			return false, true
		}
		dir = parent
	}
	return dir == "/", true
}

// parentDir is the directory above a clean absolute path.
func parentDir(p string) string {
	for len(p) > 1 && p[len(p)-1] == '/' {
		p = p[:len(p)-1]
	}
	i := bytes.LastIndexByte([]byte(p), '/')
	if i <= 0 {
		return "/"
	}
	return p[:i]
}
