//go:build linux

package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/sys/unix"
)

// "Safe movement" step 2: stage one file privately on the destination
// filesystem and prove the copy before anything visible changes. This
// file only copies and verifies. Publishing, retiring the source and
// journaling belong to the caller, which owns both directory handles and
// keeps the source authoritative until it publishes.

// ErrPlacementSourceChanged means the source changed while it was being
// copied or verified. The staged file was discarded; the source is still
// authoritative.
var ErrPlacementSourceChanged = errors.New("placement: source changed during copy")

// placementCopyChunk is the read/write granularity of the data copy.
// shortcut: one 1 MiB hop through user space at a time; switch to
// copy_file_range per extent if large files ever need more throughput.
const placementCopyChunk = 1 << 20

// placementCopyHook runs between copy chunks. Tests inject a source
// change, a write failure and a cancellation. Always nil in production.
var placementCopyHook func() error

// PlacementFileIdentity identifies a file by the facts a staged copy is
// proved against: its filesystem, inode, size and change times.
type PlacementFileIdentity struct {
	Dev   uint64
	Ino   uint64
	Size  int64
	Mtime unix.Timespec
	Ctime unix.Timespec
}

// PlacementCopyResult reports a staged copy that passed verification.
type PlacementCopyResult struct {
	Source PlacementFileIdentity
	Staged PlacementFileIdentity
	Size   int64
	SHA256 string
}

// copySnapshot is the whole stat of a file, kept comparable.
type copySnapshot struct {
	dev, ino uint64
	size     int64
	mode     uint32 // st_mode, file type included
	uid, gid uint32
	nlink    uint64
	atim     unix.Timespec
	mtim     unix.Timespec
	ctim     unix.Timespec
}

func (s copySnapshot) perm() uint32 { return s.mode & 07777 }

func (s copySnapshot) identity() PlacementFileIdentity {
	return PlacementFileIdentity{Dev: s.dev, Ino: s.ino, Size: s.size, Mtime: s.mtim, Ctime: s.ctim}
}

// sameSource reports two stats of the source describing the same file
// with the same contents: device, inode, size, mtime, ctime. A read
// only moves atime, so a read of the source never looks like a change.
func (s copySnapshot) sameSource(o copySnapshot) bool {
	return s.dev == o.dev && s.ino == o.ino && s.size == o.size && s.mtim == o.mtim && s.ctim == o.ctim
}

func snapshotFile(fd int, what string) (copySnapshot, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return copySnapshot{}, fmt.Errorf("stat %s: %w", what, err)
	}
	return copySnapshot{
		dev: uint64(st.Dev), ino: st.Ino, size: st.Size, mode: st.Mode,
		uid: st.Uid, gid: st.Gid, nlink: uint64(st.Nlink),
		atim: st.Atim, mtim: st.Mtim, ctim: st.Ctim,
	}, nil
}

// PlacementCopy copies the file named name under srcDirFd to stageName
// in the staging directory stageDirFd (a private directory on the
// destination filesystem) and proves the staged copy before returning.
//
// Only a regular file with exactly one link is eligible; symlinks are
// never followed. Ownership, permissions including setuid/setgid/sticky,
// nanosecond timestamps, every extended attribute (POSIX ACLs included)
// and sparseness are preserved on the staged file. The source is
// snapshotted before the copy and re-checked after it, then both copies
// are hashed — the staged one through a reread with its page-cache pages
// dropped — and their metadata compared. On a source change the error
// wraps ErrPlacementSourceChanged; on any failure the staged file is
// discarded, the source is left untouched, and no result is returned.
func PlacementCopy(ctx context.Context, srcDirFd int, name string, stageDirFd int, stageName string) (res PlacementCopyResult, err error) {
	if !isBaseName(name) || !isBaseName(stageName) {
		return res, fmt.Errorf("not single file names: %q, %q", name, stageName)
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	// O_NOATIME: copying must not change the source, its access time
	// included. Only the owner or root may ask for it.
	srcFd, err := unix.Openat(srcDirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NOATIME, 0)
	if err == unix.EPERM {
		srcFd, err = unix.Openat(srcDirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		return res, fmt.Errorf("open source %q: %w", name, err)
	}
	defer unix.Close(srcFd)
	before, err := snapshotFile(srcFd, name)
	if err != nil {
		return res, err
	}
	if before.mode&unix.S_IFMT != unix.S_IFREG {
		return res, fmt.Errorf("%q is not a regular file", name)
	}
	if before.nlink != 1 {
		return res, fmt.Errorf("%q has %d links", name, before.nlink)
	}

	stageFd, err := unix.Openat(stageDirFd, stageName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return res, fmt.Errorf("create staged %q: %w", stageName, err)
	}
	defer unix.Close(stageFd)
	// Nothing half-made or unproven stays in the staging directory.
	defer func() {
		if err != nil {
			_ = unix.Unlinkat(stageDirFd, stageName, 0)
		}
	}()

	if err := copyFileData(ctx, srcFd, stageFd, before.size); err != nil {
		return res, fmt.Errorf("copy %q: %w", name, err)
	}

	// The source must not have moved under the copy.
	if now, serr := snapshotFile(srcFd, name); serr != nil {
		return res, serr
	} else if !now.sameSource(before) {
		return res, fmt.Errorf("%w: %s", ErrPlacementSourceChanged, name)
	}

	// Restore everything the hash read cannot change. Times come after
	// verification (reading the staged file would move its atime) and
	// before a final flush that persists them.
	if err := unix.Fchown(stageFd, int(before.uid), int(before.gid)); err != nil {
		return res, fmt.Errorf("restore ownership of %q: %w", stageName, err)
	}
	// A default ACL inherited from staging can grant access the source
	// never had when chmod restores the group bits. Remove it before chmod.
	if err := matchXattrs(srcFd, stageFd); err != nil {
		return res, fmt.Errorf("copy extended attributes of %q: %w", name, err)
	}
	// After the chown, which clears setuid/setgid, and after the ACL
	// xattr, which rewrites the mode bits it encodes.
	if err := unix.Fchmod(stageFd, before.perm()); err != nil {
		return res, fmt.Errorf("restore mode of %q: %w", stageName, err)
	}

	if err := unix.Fsync(stageFd); err != nil {
		return res, fmt.Errorf("flush staged %q: %w", stageName, err)
	}
	if err := unix.Fsync(stageDirFd); err != nil {
		return res, fmt.Errorf("flush staging directory: %w", err)
	}

	// Drop the staged pages so the hash below comes off the filesystem,
	// not from the cache we just wrote. If the drop fails the reread
	// still re-reads through a fresh read path; the source hash is a
	// separate pass either way.
	_ = unix.Fadvise(stageFd, 0, 0, unix.FADV_DONTNEED)
	stagedSum, err := hashFd(ctx, stageFd, before.size)
	if err != nil {
		return res, fmt.Errorf("hash staged %q: %w", stageName, err)
	}
	sourceSum, err := hashFd(ctx, srcFd, before.size)
	if err != nil {
		return res, fmt.Errorf("hash source %q: %w", name, err)
	}
	if !bytes.Equal(stagedSum, sourceSum) {
		return res, fmt.Errorf("staged copy of %q does not match the source contents", name)
	}

	// A last identity check catches a source change during hashing, and
	// the metadata comparison proves the staged file against the source
	// that is still there. The source's current atime plays no part:
	// reading it may legitimately move it.
	final, err := snapshotFile(srcFd, name)
	if err != nil {
		return res, err
	}
	if !final.sameSource(before) {
		return res, fmt.Errorf("%w: %s", ErrPlacementSourceChanged, name)
	}
	now, err := snapshotFile(stageFd, stageName)
	if err != nil {
		return res, err
	}
	if now.mode&unix.S_IFMT != unix.S_IFREG || now.nlink != 1 || now.perm() != final.perm() ||
		now.uid != final.uid || now.gid != final.gid || now.size != final.size {
		return res, fmt.Errorf("staged copy of %q does not match the source metadata", name)
	}

	times := [...]unix.Timespec{before.atim, before.mtim}
	if err := unix.UtimesNanoAt(stageFd, "", times[:], unix.AT_EMPTY_PATH); err != nil {
		return res, fmt.Errorf("restore times of %q: %w", stageName, err)
	}
	if err := unix.Fsync(stageFd); err != nil {
		return res, fmt.Errorf("flush staged times %q: %w", stageName, err)
	}
	if err := unix.Fsync(stageDirFd); err != nil {
		return res, fmt.Errorf("flush staging directory: %w", err)
	}

	// The staged file has not been read since, so its atime is still
	// the source's; the source mtime must not have moved either.
	if now, err = snapshotFile(stageFd, stageName); err != nil {
		return res, err
	}
	if final, err := snapshotFile(srcFd, name); err != nil {
		return res, err
	} else if now.mtim != final.mtim || now.atim != before.atim {
		return res, fmt.Errorf("staged copy of %q does not match the source times", name)
	}

	// The name must still lead to the file that was copied: a rename over
	// it, or a new file under the same name, is a different source.
	var entry unix.Stat_t
	if err := unix.Fstatat(srcDirFd, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return res, fmt.Errorf("%w: %s: %v", ErrPlacementSourceChanged, name, err)
	}
	if uint64(entry.Dev) != before.dev || entry.Ino != before.ino {
		return res, fmt.Errorf("%w: %s now names another file", ErrPlacementSourceChanged, name)
	}

	return PlacementCopyResult{
		Source: before.identity(),
		Staged: now.identity(),
		Size:   final.size,
		SHA256: hex.EncodeToString(stagedSum),
	}, nil
}

func isBaseName(name string) bool { return name != "" && !strings.ContainsRune(name, '/') }

// copyFileData copies the data extents of src to dst at the same
// offsets, leaving holes as holes, then sets the exact size. A
// filesystem that maps no extents (SEEK_DATA unsupported) is copied end
// to end.
func copyFileData(ctx context.Context, srcFd, dstFd int, size int64) error {
	buf := make([]byte, placementCopyChunk)
	var off int64
	for off < size {
		data, err := unix.Seek(srcFd, off, unix.SEEK_DATA)
		mapped := true
		if err != nil {
			if err == unix.ENXIO {
				break // trailing hole
			}
			if err != unix.EINVAL {
				return err
			}
			data, mapped = off, false
		}
		end := size
		if mapped {
			if end, err = unix.Seek(srcFd, data, unix.SEEK_HOLE); err != nil {
				return err
			}
			end = min(end, size)
		}
		if end <= data {
			return io.ErrUnexpectedEOF
		}
		for p := data; p < end; {
			if err := ctx.Err(); err != nil {
				return err
			}
			if placementCopyHook != nil {
				if err := placementCopyHook(); err != nil {
					return err
				}
			}
			// Stay inside the extent: reading past it returns the hole
			// as zeros and would materialize it on the write side.
			n, err := unix.Pread(srcFd, buf[:min(int64(len(buf)), end-p)], p)
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrUnexpectedEOF
			}
			if err := writeFull(dstFd, buf[:n], p); err != nil {
				return err
			}
			p += int64(n)
		}
		off = end
	}
	return unix.Ftruncate(dstFd, size)
}

func writeFull(fd int, p []byte, off int64) error {
	for len(p) > 0 {
		n, err := unix.Pwrite(fd, p, off)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p, off = p[n:], off+int64(n)
	}
	return nil
}

// copyXattrs copies every extended attribute of src, POSIX ACLs
// included. A staged copy that cannot carry one is not exact, so any
// failure stops the handoff.
func copyXattrs(srcFd, dstFd int) error {
	sz, err := unix.Flistxattr(srcFd, nil)
	if err == unix.EOPNOTSUPP { // filesystem without extended attributes
		return nil
	}
	if err != nil {
		return err
	}
	if sz == 0 {
		return nil
	}
	buf := make([]byte, sz)
	n, err := unix.Flistxattr(srcFd, buf)
	if err != nil {
		return err
	}
	for _, raw := range bytes.Split(buf[:n], []byte{0}) {
		name := string(raw)
		if name == "" || isACLAlias(name) {
			continue
		}
		vsz, err := unix.Fgetxattr(srcFd, name, nil)
		if err != nil {
			return fmt.Errorf("get %s: %w", name, err)
		}
		val := make([]byte, vsz)
		if vsz > 0 {
			vn, err := unix.Fgetxattr(srcFd, name, val)
			if err != nil {
				return fmt.Errorf("get %s: %w", name, err)
			}
			val = val[:vn]
		}
		if err := unix.Fsetxattr(dstFd, name, val, 0); err != nil {
			return fmt.Errorf("set %s: %w", name, err)
		}
	}
	return nil
}

// isACLAlias reports XFS's own names for the POSIX ACLs it also lists as
// system.posix_acl_access and system.posix_acl_default (root sees both). The
// system names carry the ACL to any filesystem; copying the alias would
// leave a meaningless trusted.* attribute on another one, and removing it
// on XFS removes the ACL itself.
func isACLAlias(name string) bool {
	return name == "trusted.SGI_ACL_FILE" || name == "trusted.SGI_ACL_DEFAULT"
}

func hashFd(ctx context.Context, fd int, size int64) ([]byte, error) {
	h := sha256.New()
	buf := make([]byte, placementCopyChunk)
	var off int64
	for off < size {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := unix.Pread(fd, buf, off)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrUnexpectedEOF
		}
		h.Write(buf[:n])
		off += int64(n)
	}
	return h.Sum(nil), nil
}
