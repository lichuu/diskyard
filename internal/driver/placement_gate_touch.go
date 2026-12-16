//go:build linux

package driver

// Moving the change time of the folder's directories forward when a window
// ends, so NFS clients drop what they cached while it was closed.
//
// While a window is held the folder shows an empty directory: the rule's
// view serves the agent's empty directory, and a pool over the disks finds
// the cover on each covered directory. An NFS client that looks then may cache an
// empty listing of the folder, or that a name in it or in one of its
// subdirectories does not exist. The Linux client keeps such a result for as
// long as the directory's change attribute stays the one it last saw. nfsd
// derives that attribute from the ctime for a filesystem without a version
// counter of its own, which is the case for mergerfs, and mergerfs reports
// the ctime of a branch directory. The window changes nothing in the
// directories the clients had looked at, so their ctime and the client's
// cache stay as they were, and the client could go on reporting a file
// missing indefinitely (measured on kernel 6.12 with mergerfs 2.40.2, ext4
// and Btrfs: still missing after 4 minutes). Opening a file is enough: the
// client asks for the name only, not for the directory's attributes, and
// keeps "no such file" under the attributes of the real directory it already
// has. A client that lists the folder meanwhile fetches the empty one's
// attributes, and so notices the change by itself later.
//
// So the ctime of the directories is moved forward: fchown(fd, -1, -1) on a
// directory changes the ctime and nothing else (chown_common in fs/open.c
// asks for ATTR_CTIME only, and drops the setuid and setgid bits only on
// files that are not directories). Mode, owner, ACLs, mtime and atime stay.
// The ctime it sets is the current time, later than anything a client saw
// before the window, so a client that compares sees a change. Clients look
// again once their attribute cache for the directory expires (Linux:
// acdirmin to acdirmax, 30 to 60 s by default) and then read the folder
// afresh.
//
// Order. Each of the rule's directories is touched first beneath its cover
// and while the view is still closed, through the agent's own handles: no
// client can read the new ctime while the folder still looks empty, so none
// can cache "empty" under it. (Were the covers left by a crash not taken on
// at the start, this touch reaches a cover instead; the second one still
// reaches the directories.) Once everything is shown again, and the shares
// are published, the directories are touched once more, this time with every
// directory below them. The second touch catches a request that was under
// way when the folder came back: one that read the empty folder just before
// and the directory's attributes just after (an NFSv3 reply carries both).
// The Linux client takes the directory's change attribute as it was before
// it sends a lookup or listing, and keeps the result only while that stays
// so; any ctime set once the files are back is therefore never one an empty
// result was cached under, which is why the subdirectories can be touched
// after the folder is shown and need not lengthen the time it is closed.
//
// Subdirectories. A client that held a handle of a subdirectory may have
// looked up a name in it during the window and been told it does not exist;
// it caches that under the subdirectory's own change attribute in the same
// way. So every directory below the rule's directories is touched too: a
// walk by handle that follows no symbolic link, stays on the filesystem
// (openat2 with RESOLVE_NO_XDEV refuses any mount point, binds included),
// skips the agent's private area at the root of each branch, and stops after
// placementTouchLimit. It reads no file and no file's attributes, and reads
// the listings with O_NOATIME: each directory costs an open, its listing and
// an fchown. With the directories in the cache (a move has usually just
// listed the same trees) 100,000 directories took 0.3 s on Btrfs; the inodes it
// dirties are written back later as usual. On a cold spinning disk each
// listing may need a seek: then the limit stops the walk, and the log says
// so. The folder is open again by then; the walk only delays the end of
// release.
//
// Only when it matters: nothing is touched when no NFS export can show the
// folder, that is when none of the rule's own shares is exported over NFS
// and no export the NFS server serves lies at, above or below the client path or
// the place a kept pool shows the folder. When that cannot be told the
// directories are touched anyway.
//
// After a crash or a reboot the window is put back from its record by the
// same restore, so the same is done. After a reboot the covers are gone but
// a client may still hold its cache.
//
// A failure here never keeps the folder closed or fails the move: it is
// logged and written to the audit log.
//
// SMB clients did not need this in any test: they asked again within a
// second.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"time"

	"golang.org/x/sys/unix"
)

// placementTouchLimit bounds the walk below the rule's directories.
const placementTouchLimit = time.Minute

// nfsMayShow says whether an NFS client may have seen the folder closed and
// may see it again.
func (g *placementGate) nfsMayShow(ctx context.Context, rec placementGateRecord) bool {
	for _, sh := range rec.Shares {
		if sh.NFS.Enabled && gateUnder(sh.Path, rec.ClientPath) {
			return true
		}
	}
	_, exports, err := g.host.liveShares(ctx, false, true)
	if err != nil {
		return true
	}
	shown := []string{rec.ClientPath}
	for _, p := range rec.Pools {
		shown = append(shown, p.Shown...)
	}
	for _, e := range exports {
		for _, s := range shown {
			if gateUnder(e, s) || gateUnder(s, e) {
				return true
			}
		}
	}
	return false
}

// touchBeneath touches the rule's directories while the folder is still
// closed. Failures are logged, not returned.
func (g *placementGate) touchBeneath(rec placementGateRecord) {
	if err := g.host.touchDirs(rec.Branches); err != nil {
		g.touchFailed(rec, err)
	}
}

// touchShown touches the rule's directories and every directory below them
// once the folder is shown again. Failures are logged, not returned.
func (g *placementGate) touchShown(ctx context.Context, rec placementGateRecord) {
	limit := g.touchLimit
	if limit <= 0 {
		limit = placementTouchLimit
	}
	start := g.now()
	n, complete, err := g.host.touchTrees(ctx, rec.Branches, limit)
	took := g.now().Sub(start).Round(time.Millisecond)
	if !complete && err == nil {
		err = fmt.Errorf("stopped after %s with %d directories touched; the rest keep their change time", took, n)
	}
	if err != nil {
		g.touchFailed(rec, err)
		return
	}
	log.Printf("placement maintenance window: moved the change time of %d directories of %s forward in %s, so NFS clients read the folder afresh", n, rec.ClientPath, took)
}

func (g *placementGate) touchFailed(rec placementGateRecord, err error) {
	err = fmt.Errorf("NFS clients that looked while the folder was closed may report it empty, or files in it missing, until they read it afresh: moving the change time of its directories forward failed: %w", err)
	log.Printf("placement maintenance window of %s: %v", rec.ClientPath, err)
	g.audit("client caches not refreshed", rec, err)
}

// --- the real machine ---

// touchDir moves the change time of the directory open at fd forward.
func touchDir(fd int) error { return unix.Fchown(fd, -1, -1) }

func (linuxGateHost) touchDirs(dirs []string) error {
	var errs []error
	for _, d := range dirs {
		fd, err := openPlacementDir(d)
		if err == nil {
			err = touchDir(fd)
			_ = unix.Close(fd)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d, err))
		}
	}
	return errors.Join(errs...)
}

func (linuxGateHost) touchTrees(ctx context.Context, dirs []string, limit time.Duration) (int, bool, error) {
	return touchPlacementTrees(ctx, dirs, time.Now().Add(limit))
}

// touchPlacementTrees touches each of dirs and every directory below it on
// the same filesystem, until deadline. complete is false when it stopped
// early; errors on single directories do not stop it.
func touchPlacementTrees(ctx context.Context, dirs []string, deadline time.Time) (n int, complete bool, err error) {
	w := &dirToucher{ctx: ctx, deadline: deadline}
	for _, d := range dirs {
		fd, err := openPlacementDir(d)
		if err != nil {
			w.fail(d, err)
			continue
		}
		w.tree(fd, d, true)
		_ = unix.Close(fd)
	}
	return w.n, !w.stopped, errors.Join(w.errs...)
}

type dirToucher struct {
	ctx      context.Context
	deadline time.Time
	n        int
	stopped  bool
	errs     []error
}

func (w *dirToucher) fail(path string, err error) {
	if len(w.errs) < 8 {
		w.errs = append(w.errs, fmt.Errorf("%s: %w", path, err))
	} else if len(w.errs) == 8 {
		w.errs = append(w.errs, errors.New("further errors not listed"))
	}
}

func (w *dirToucher) stop() bool {
	if !w.stopped && (w.ctx.Err() != nil || (w.n%256 == 0 && time.Now().After(w.deadline))) {
		w.stopped = true
	}
	return w.stopped
}

// tree touches the directory open at fd, a handle of its own, then the ones
// below it. top says fd is one of the rule's directories, whose private area
// is passed over.
func (w *dirToucher) tree(fd int, path string, top bool) {
	if w.stop() {
		return
	}
	if err := touchDir(fd); err != nil {
		w.fail(path, err)
	}
	w.n++
	// Reading the listing leaves its access time alone where the agent may
	// say so (it owns the directory, or is root).
	if fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); err == nil {
		_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl|unix.O_NOATIME)
	}
	buf := make([]byte, 32<<10)
	for {
		nb, err := unix.ReadDirent(fd, buf)
		if err != nil {
			w.fail(path, err)
			return
		}
		if nb == 0 {
			return
		}
		for _, e := range parseDirents(buf[:nb]) {
			if e.name == "." || e.name == ".." || (top && e.name == placementPrivateName) {
				continue
			}
			if e.typ == unix.DT_UNKNOWN {
				var st unix.Stat_t
				if err := unix.Fstatat(fd, e.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
					continue // gone meanwhile
				}
				if st.Mode&unix.S_IFMT == unix.S_IFDIR {
					e.typ = unix.DT_DIR
				}
			}
			if e.typ != unix.DT_DIR {
				continue
			}
			child, err := unix.Openat2(fd, e.name, &unix.OpenHow{
				Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
				Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS,
			})
			switch {
			case errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR):
				continue // a mount point, or gone or replaced meanwhile
			case err != nil:
				w.fail(path+"/"+e.name, err)
				continue
			}
			w.tree(child, path+"/"+e.name, false)
			_ = unix.Close(child)
			if w.stopped {
				return
			}
		}
	}
}

type dirent struct {
	name string
	typ  uint8
}

// parseDirents reads the linux_dirent64 records getdents64 put in buf.
func parseDirents(buf []byte) []dirent {
	var out []dirent
	for len(buf) >= 19 {
		reclen := int(binary.NativeEndian.Uint16(buf[16:18]))
		if reclen < 19 || reclen > len(buf) {
			break
		}
		name := buf[19:reclen]
		if i := bytes.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		out = append(out, dirent{name: string(name), typ: buf[18]})
		buf = buf[reclen:]
	}
	return out
}
