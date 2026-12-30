package driver

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Share users can rename a folder they can write to, or one below it, and put
// a link in its place at any moment. Work on such a folder therefore goes
// through a held one: an *os.File opened once, without following a link, on
// the path that was checked. Its Name is the path people know it by, for
// messages.

// holdDir opens the folder at real, a path without links, under name.
func holdDir(real, name string) (*os.File, error) {
	fd, err := openDirNoFollow(real)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// holdSubdir opens the folder name in dir; a link there is refused.
func holdSubdir(dir *os.File, name string) (*os.File, error) {
	full := filepath.Join(dir.Name(), name)
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: full, Err: err}
	}
	return os.NewFile(uintptr(fd), full), nil
}

// holdBelow opens the folder at rel below dir as walkDirAt does.
func holdBelow(dir *os.File, rel string, last int, mkdir uint32) (*os.File, error) {
	full := filepath.Join(dir.Name(), rel)
	fd, err := walkDirAt(int(dir.Fd()), rel, last, mkdir)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: full, Err: err}
	}
	return os.NewFile(uintptr(fd), full), nil
}

// beforeHold is called with a path that has been checked and is opened next.
// A variable so tests can swap the folder at that moment.
var beforeHold = func(string) {}

// heldPath reaches a held folder by a path in this process, whatever its own
// path leads to by now.
func heldPath(dir *os.File) string { return fmt.Sprintf("/proc/self/fd/%d", dir.Fd()) }

// openHeldRoot opens a held folder as an os.Root.
func openHeldRoot(dir *os.File) (*os.Root, error) {
	root, err := os.OpenRoot(heldPath(dir))
	return root, heldErr(dir, err)
}

// heldErr puts dir's own path into an error about its heldPath.
func heldErr(dir *os.File, err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		pe.Path = strings.Replace(pe.Path, heldPath(dir), dir.Name(), 1)
	}
	return err
}

// heldArg is the path at which a command finds the i-th folder of its
// exec.Cmd.ExtraFiles.
func heldArg(i int) string { return fmt.Sprintf("/proc/self/fd/%d", 3+i) }

// heldNames puts the folders' own paths back into what a command that was
// given them as heldArg prints.
func heldNames(held []*os.File) *strings.Replacer {
	var pairs []string
	for i, dir := range held {
		pairs = append(pairs, heldArg(i), dir.Name())
	}
	return strings.NewReplacer(pairs...)
}

// heldNamesWriter does the same for output as it comes, a line at a time.
type heldNamesWriter struct {
	w     io.Writer
	names *strings.Replacer
	rest  []byte
}

func (h *heldNamesWriter) Write(p []byte) (int, error) {
	h.rest = append(h.rest, p...)
	end := bytes.LastIndexByte(h.rest, '\n') + 1
	if end == 0 {
		return len(p), nil
	}
	_, err := h.names.WriteString(h.w, string(h.rest[:end]))
	h.rest = append(h.rest[:0], h.rest[end:]...)
	return len(p), err
}

// flush writes a last line that did not end, once the command has.
func (h *heldNamesWriter) flush() {
	_, _ = h.names.WriteString(h.w, string(h.rest))
	h.rest = nil
}

// btrfsVolArgs is struct btrfs_ioctl_vol_args of linux/btrfs.h.
type btrfsVolArgs struct {
	fd   int64
	name [4088]byte
}

// btrfsVolArgsV2 is struct btrfs_ioctl_vol_args_v2.
type btrfsVolArgsV2 struct {
	fd             int64
	transid, flags uint64
	unused         [4]uint64
	name           [4040]byte
}

const (
	// btrfsSnapDestroy is BTRFS_IOC_SNAP_DESTROY, _IOW(0x94, 15, ...).
	btrfsSnapDestroy = 1<<30 | unsafe.Sizeof(btrfsVolArgs{})<<16 | 0x94<<8 | 15
	// btrfsSnapCreateV2 is BTRFS_IOC_SNAP_CREATE_V2, _IOW(0x94, 23, ...).
	btrfsSnapCreateV2 = 1<<30 | unsafe.Sizeof(btrfsVolArgsV2{})<<16 | 0x94<<8 | 23
	// btrfsSubvolReadonly is BTRFS_SUBVOL_RDONLY.
	btrfsSubvolReadonly = 1 << 1
	// btrfsSubvolInode is the inode number of every subvolume's top folder.
	btrfsSubvolInode = 256
)

var errNotSubvolume = errors.New("not a Btrfs subvolume")

// btrfsIoctl asks the kernel to work on a name in the held folder dir.
func btrfsIoctl(dir *os.File, req uintptr, args unsafe.Pointer) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, dir.Fd(), req, uintptr(args))
	switch errno {
	case 0:
		return nil
	case unix.EINVAL:
		return errNotSubvolume
	}
	return errno
}

func wantBtrfs(dir *os.File) error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return err
	}
	if fs.Type != unix.BTRFS_SUPER_MAGIC {
		return errors.New("not a Btrfs filesystem")
	}
	return nil
}

// Snapshots in a held folder are made and removed by the kernel, as the btrfs
// command has it do, because that command takes paths: it first turns the one
// to delete into a real path and then follows links in it, and it puts a new
// snapshot inside a folder that has the name already, or that a link of that
// name leads to. Variables so tests can stand in for the kernel.
var (
	// destroySubvolume removes the subvolume name in dir.
	destroySubvolume = func(dir *os.File, name string) error {
		var args btrfsVolArgs
		if len(name) >= len(args.name) {
			return unix.ENAMETOOLONG
		}
		if err := wantBtrfs(dir); err != nil {
			return err
		}
		copy(args.name[:], name)
		return btrfsIoctl(dir, btrfsSnapDestroy, unsafe.Pointer(&args))
	}

	// snapshotSubvolume makes the read-only snapshot name of share in dir.
	snapshotSubvolume = func(share, dir *os.File, name string) error {
		args := btrfsVolArgsV2{fd: int64(share.Fd()), flags: btrfsSubvolReadonly}
		if len(name) >= len(args.name) {
			return unix.ENAMETOOLONG
		}
		if err := wantBtrfs(share); err != nil {
			return err
		}
		// Older kernels snapshot the subvolume a plain folder is in.
		var st unix.Stat_t
		if err := unix.Fstat(int(share.Fd()), &st); err != nil {
			return err
		}
		if st.Ino != btrfsSubvolInode {
			return errNotSubvolume
		}
		copy(args.name[:], name)
		return btrfsIoctl(dir, btrfsSnapCreateV2, unsafe.Pointer(&args))
	}
)
