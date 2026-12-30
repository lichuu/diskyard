package driver

import (
	"context"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// btrfsSubvolInfo is struct btrfs_ioctl_get_subvol_info_args of linux/btrfs.h.
type btrfsSubvolInfo struct {
	treeID                        uint64
	name                          [256]byte
	parentID, dirID               uint64
	generation, flags             uint64
	uuid, parentUUID, recvUUID    [16]byte
	ctransID, otransID            uint64
	stransID, rtransID            uint64
	ctime, otime, sendTime, rtime btrfsTimespec
	_                             [8]uint64
}

type btrfsTimespec struct {
	sec  uint64
	nsec uint32
	_    uint32
}

// btrfsGetSubvolInfo is BTRFS_IOC_GET_SUBVOL_INFO, _IOR(0x94, 60, ...), in
// Linux since 4.18.
const btrfsGetSubvolInfo = 2<<30 | unsafe.Sizeof(btrfsSubvolInfo{})<<16 | 0x94<<8 | 60

// readBtrfsCreationTime asks the kernel when the subvolume at path was made.
// A variable so tests can stand in for the kernel.
var readBtrfsCreationTime = func(path string) (time.Time, bool) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return time.Time{}, false
	}
	defer unix.Close(fd)
	// For a plain folder the kernel answers with the subvolume around it, and
	// a pooled (FUSE) path is not Btrfs itself.
	var fs unix.Statfs_t
	var st unix.Stat_t
	if unix.Fstatfs(fd, &fs) != nil || fs.Type != unix.BTRFS_SUPER_MAGIC ||
		unix.Fstat(fd, &st) != nil || st.Ino != btrfsSubvolRootIno {
		return time.Time{}, false
	}
	var info btrfsSubvolInfo
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), btrfsGetSubvolInfo, uintptr(unsafe.Pointer(&info))); errno != 0 || info.otime.sec == 0 {
		return time.Time{}, false
	}
	// Whole seconds, as `btrfs subvolume show` prints: snapshots made in the
	// same second keep sorting by name, and retention deletes by that order.
	return time.Unix(int64(info.otime.sec), 0), true
}

// btrfsSnapshotTime is when the snapshot de in dir was made. The folder's own
// mtime is the share's mtime at that moment, so Btrfs is asked first: the
// kernel, then the btrfs command, which costs a process for each snapshot.
func btrfsSnapshotTime(ctx context.Context, dir *os.File, de os.DirEntry, haveBtrfs bool) time.Time {
	if haveBtrfs {
		if at, ok := readBtrfsCreationTime(filepath.Join(heldPath(dir), de.Name())); ok {
			return at
		}
		if out, _, code, err := runToolHeld(ctx, "btrfs", []string{"subvolume", "show", filepath.Join(heldArg(0), de.Name())}, "", dir); err == nil && code == 0 {
			if at, ok := parseBtrfsCreationTime(out); ok {
				return at
			}
		}
	}
	if info, _ := de.Info(); info != nil {
		return info.ModTime()
	}
	return time.Time{}
}
