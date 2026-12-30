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

// heldPath reaches a held folder by a path in this process, whatever its own
// path leads to by now.
func heldPath(dir *os.File) string { return fmt.Sprintf("/proc/self/fd/%d", dir.Fd()) }

// openHeldRoot opens a held folder as an os.Root.
func openHeldRoot(dir *os.File) (*os.Root, error) {
	root, err := os.OpenRoot(heldPath(dir))
	var pe *os.PathError
	if errors.As(err, &pe) {
		pe.Path = dir.Name()
	}
	return root, err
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

// btrfsSnapDestroy is BTRFS_IOC_SNAP_DESTROY, _IOW(0x94, 15, ...).
const btrfsSnapDestroy = 1<<30 | unsafe.Sizeof(btrfsVolArgs{})<<16 | 0x94<<8 | 15

// destroySubvolume removes the subvolume name in the held folder dir. It asks
// the kernel, as `btrfs subvolume delete` does, because that command first
// turns the path it is given into a real one and then follows links in it.
// A variable so tests can stand in for the kernel.
var destroySubvolume = func(dir *os.File, name string) error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return err
	}
	if fs.Type != unix.BTRFS_SUPER_MAGIC {
		return errors.New("not a btrfs filesystem")
	}
	var args btrfsVolArgs
	if len(name) >= len(args.name) {
		return unix.ENAMETOOLONG
	}
	copy(args.name[:], name)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, dir.Fd(), btrfsSnapDestroy, uintptr(unsafe.Pointer(&args))); errno != 0 {
		return errno
	}
	return nil
}
