package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// Browsing and restoring a backup snapshot.
//
// Every restore, beside the original or over it, first restores into a
// fresh folder Diskyard creates itself (root-owned, mode 0700) in the
// destination, so the backup engine never writes through a folder a share user could
// have swapped for a symlink. Both folders are held open from the check to the
// end, because the folders above them can be swapped too. The result is then
// moved into place with rename, which never follows a symlink either:
//
//   - beside the original: <dest>/diskyard-restore-<time>-<rand>/<name>
//   - over the original: the current <name> is renamed to
//     "<name>.before-restore-<time>" and kept, and the backup's copy takes
//     its place. Nothing is deleted.
//
// A failed or canceled restore removes the fresh folder, and so leaves no
// half-restored copy behind.

func (h *LinuxHost) ListBackupFiles(ctx context.Context, repo string, creds domain.RepoCredentials, engineName, snapshotID, dir string) (domain.BackupFilesResponse, error) {
	res := domain.BackupFilesResponse{Path: dir, Files: []domain.SnapshotFile{}}
	if err := domain.ValidateBackupSnapshotID(snapshotID); err != nil {
		return res, err
	}
	if err := domain.ValidateBackupPath(dir); err != nil {
		return res, err
	}
	r, _, _, err := openToRead(engineName, repo, creds)
	if err != nil {
		return res, err
	}
	defer r.Close()
	list := r.List
	if rustic, ok := r.(*rusticRepo); ok {
		list = rustic.browse
	}
	found, isDir := dir == "/", true
	err = list(ctx, snapshotID, dir, func(n snapshotEntry) bool {
		if n.Path == dir {
			found, isDir = true, n.Kind == entryDir
			return isDir
		}
		if path.Dir(n.Path) != dir {
			return true
		}
		if len(res.Files) >= domain.MaxBackupFiles {
			res.Truncated = true
			return false
		}
		res.Files = append(res.Files, n.file())
		return true
	})
	if err != nil {
		return res, err
	}
	if !found {
		return res, fmt.Errorf("%s is not in snapshot %s", dir, snapshotID)
	}
	if !isDir {
		return res, fmt.Errorf("%s is a file, not a folder", dir)
	}
	domain.SortSnapshotFiles(res.Files)
	return res, nil
}

// backupNodeExists reports whether p is in the snapshot.
func backupNodeExists(ctx context.Context, r engineRepo, snap, p string) (bool, error) {
	found := false
	err := r.List(ctx, snap, p, func(n snapshotEntry) bool {
		if n.Path == p {
			found = true
			return false
		}
		return true
	})
	return found, err
}

// checkRestoreDest refuses a destination that is missing, not a folder, or
// a symlink. The agent has already checked that it is inside the share
// roots once its parent folders are resolved.
func checkRestoreDest(dir string) (os.FileInfo, error) {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the destination folder %s does not exist", dir)
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("the destination %s is a symlink; choose the folder it points to", dir)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("the destination %s is not a folder", dir)
	}
	return fi, nil
}

// holdRestoreDest opens the destination. The folders above it are resolved
// here once and checked as the agent has done, for the folder that is opened.
func (h *LinuxHost) holdRestoreDest(dir string) (*os.File, os.FileInfo, error) {
	if _, err := checkRestoreDest(dir); err != nil {
		return nil, nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return nil, nil, err
	}
	real := filepath.Join(parent, filepath.Base(dir))
	if err := h.checkShareRoots(dir, real); err != nil {
		return nil, nil, err
	}
	beforeHold(real)
	dest, err := holdDir(real, dir)
	if err != nil {
		return nil, nil, err
	}
	info, err := dest.Stat()
	if err != nil {
		_ = dest.Close()
		return nil, nil, err
	}
	return dest, info, nil
}

// makeRestoreFolder makes and opens the fresh folder in dest. Whoever may
// write to dest can put another one in its place before it is opened; that
// one is refused, because its owner could swap what is restored into it.
func makeRestoreFolder(dest *os.File, prefix string) (*os.File, error) {
	made, err := os.MkdirTemp(heldPath(dest), prefix)
	if err != nil {
		return nil, heldErr(dest, err)
	}
	name := filepath.Base(made)
	beforeHold(filepath.Join(dest.Name(), name))
	work, err := holdSubdir(dest, name)
	if err != nil {
		return nil, err
	}
	var before, after unix.Stat_t
	fd, root := int(work.Fd()), os.Geteuid()
	err = unix.Fstat(fd, &before)
	if err == nil && int(before.Uid) != root {
		// A disk without owners, or a server that maps root to another
		// account, shows every folder like this and does not change it.
		_ = unix.Fchown(fd, root, -1)
		if err = unix.Fstat(fd, &after); err == nil && int(after.Uid) == root {
			err = errRestoreFolderSwapped
		}
	}
	if err == nil {
		if before.Mode&0o077 != 0 {
			// Not the mode it was made with: a disk without modes, or an older
			// folder of root's that others may write to. Close it before
			// looking whether it is empty.
			_ = unix.Fchmod(fd, before.Mode&0o7700)
		}
		if _, rerr := work.Readdirnames(1); !errors.Is(rerr, io.EOF) {
			err = cmp.Or(rerr, errRestoreFolderSwapped)
		}
	}
	if err != nil {
		_ = work.Close()
		return nil, fmt.Errorf("%s: %w", work.Name(), err)
	}
	return work, nil
}

var syncfs = unix.Syncfs // a variable so a test can let the disk refuse

// syncRestored writes the file system of the folder dir to its disk: what a
// restore reports as done must be there after a power cut. dir has been open
// since before the restore, so a write the disk refused meanwhile shows too.
func syncRestored(dir *os.File) error {
	if err := syncfs(int(dir.Fd())); err != nil {
		return fmt.Errorf("the restored files could not be written to the disk: %w", err)
	}
	return nil
}

var errRestoreFolderSwapped = errors.New("somebody put another folder in the place of the new restore folder; nothing was restored")

// removeRestoreFolder removes work and all in it from dest.
func removeRestoreFolder(dest, work *os.File) {
	if root, err := openHeldRoot(work); err == nil {
		entries, _ := os.ReadDir(heldPath(work))
		for _, e := range entries {
			_ = root.RemoveAll(e.Name())
		}
		_ = root.Close()
	}
	_ = unix.Unlinkat(int(dest.Fd()), filepath.Base(work.Name()), unix.AT_REMOVEDIR)
}

func (h *LinuxHost) RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, creds domain.RepoCredentials, logOut io.Writer) (summary string, err error) {
	if err := req.Validate(); err != nil {
		return "", err
	}
	dest, destInfo, err := h.holdRestoreDest(req.TargetDir)
	if err != nil {
		return "", err
	}
	defer dest.Close()
	r, engine, instead, err := openToRead(req.Engine, req.Repo, creds)
	if err != nil {
		return "", err
	}
	defer r.Close()
	if logOut == nil {
		logOut = io.Discard
	}
	logOut = &maskingWriter{w: logOut, mask: r.Mask}
	if instead != "" {
		_, _ = fmt.Fprintln(logOut, instead)
		defer func() {
			if err == nil {
				summary += ". " + instead
			}
		}()
	}

	if req.Path != "" {
		ok, err := backupNodeExists(ctx, r, req.SnapshotID, req.Path)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%s is not in snapshot %s", req.Path, req.SnapshotID)
		}
	}
	name := filepath.Base(req.Path)
	if req.InPlace {
		// rename cannot move a mount point; its contents can be restored one by one.
		if cur, err := os.Lstat(filepath.Join(heldPath(dest), name)); err == nil && cur.IsDir() && !sameDevice(cur, destInfo) {
			return "", fmt.Errorf("%s is a separate filesystem (a mount point), so it cannot be swapped as a whole; restore the folders and files inside it instead, or restore it into a new folder", req.Path)
		}
	}

	stamp := time.Now().UTC().Format("20060102-150405")
	prefix := "diskyard-restore-" + stamp + "-"
	if req.InPlace {
		prefix = ".diskyard-restore-" + stamp + "-"
	}
	work, err := makeRestoreFolder(dest, prefix)
	if err != nil {
		return "", err
	}
	defer work.Close()
	done := false
	defer func() {
		if !done {
			removeRestoreFolder(dest, work)
			_, _ = fmt.Fprintf(logOut, "Removed the unfinished restore folder %s\n", work.Name())
		}
	}()

	_, _ = fmt.Fprintf(logOut, "Restoring %s from snapshot %s\n", orWhole(req.Path), req.SnapshotID)
	if err := r.Restore(ctx, req.SnapshotID, req.Path, work, false, logOut); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("restore stopped: %w", ctx.Err())
		}
		return "", err
	}
	if err := fillFolders(ctx, r, req, dest, work, logOut); err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if req.Path == "" {
		if err := matchFolder(heldPath(work), destInfo); err != nil {
			return "", heldErr(work, err)
		}
		if err := syncRestored(work); err != nil {
			return "", err
		}
		done = true
		return fmt.Sprintf("Restored snapshot %s into %s", req.SnapshotID, work.Name()), nil
	}
	// The folder in work that the engine put the item in.
	from, err := holdBelow(work, filepath.Dir(req.Path), unix.O_PATH, 0)
	if err == nil {
		defer from.Close()
		_, err = os.Lstat(filepath.Join(heldPath(from), name))
	}
	if err != nil {
		return "", fmt.Errorf("%s restored nothing for %s", engine.Program(), req.Path)
	}

	if !req.InPlace {
		if err := hoist(work, from, req.Path); err != nil {
			return "", err
		}
		if err := matchFolder(heldPath(work), destInfo); err != nil {
			return "", heldErr(work, err)
		}
		if err := syncRestored(work); err != nil {
			return "", err
		}
		done = true
		return fmt.Sprintf("Restored %s from snapshot %s into %s", req.Path, req.SnapshotID, filepath.Join(work.Name(), name)), nil
	}

	// Over the original: keep the current version beside it, then swap.
	if err := syncRestored(work); err != nil {
		return "", err
	}
	kept, err := keepBeforeRestore(dest, name, stamp)
	if err != nil {
		return "", fmt.Errorf("could not move the current %s aside: %w", req.Path, err)
	}
	if kept != "" {
		_, _ = fmt.Fprintf(logOut, "Moved the current %s to %s\n", req.Path, kept)
	}
	if err := renameRestoreExclusive(from, name, dest, name); err != nil {
		if kept != "" {
			if rollbackErr := renameRestoreExclusive(dest, filepath.Base(kept), dest, name); rollbackErr != nil {
				return "", fmt.Errorf("could not put the restored copy in place: %w. Could not undo the move to %s: %w", err, kept, rollbackErr)
			}
		}
		return "", fmt.Errorf("could not put the restored copy in place: %w", err)
	}
	done = true
	removeRestoreFolder(dest, work) // only the empty folders the engine made on the way remain
	_ = dest.Sync()                 // the new names; the files are on the disk already
	if kept != "" {
		return fmt.Sprintf("Restored %s from snapshot %s over the original; the previous version is kept as %s", req.Path, req.SnapshotID, kept), nil
	}
	return fmt.Sprintf("Restored %s from snapshot %s to its original place", req.Path, req.SnapshotID), nil
}

// fillFolders gives the restored folders whose owner and mode the snapshot
// does not hold those of the folder that is there now, with its ACL. Rustic
// stores the backed-up folder itself, and the ones above it, as root's with
// mode 0755: restored like that, a private share would be open to every
// account of the machine. A folder that is not there now stays closed to
// all but root. The snapshot of a backup by restic has nothing to fill.
func fillFolders(ctx context.Context, r engineRepo, req domain.BackupRestoreRequest, dest, work *os.File, logOut io.Writer) error {
	filler := &folderFiller{logOut: logOut}
	if req.Path != "" && filepath.Dir(req.Path) == dest.Name() {
		filler.dest = dest
	}
	var fill func(dir string) error
	fill = func(dir string) error {
		var below []string
		self := dir == "/"
		err := r.List(ctx, req.SnapshotID, dir, func(n snapshotEntry) bool {
			if n.Path == dir {
				self = n.unrecorded()
				return self
			}
			if path.Dir(n.Path) == dir && n.unrecorded() {
				below = append(below, n.Path)
			}
			return true
		})
		// Only a backed-up folder itself can hold such a name, and nothing
		// below that one needs filling.
		if err != nil && !errors.Is(err, errNameNotUTF8) {
			return err
		}
		if !self {
			return nil
		}
		if dir != "/" {
			restored, err := holdBelow(work, dir, unix.O_PATH, 0)
			if err == nil {
				err = heldErr(restored, filler.likeCurrentFolder(heldPath(restored), dir))
				_ = restored.Close()
			}
			if err != nil {
				return fmt.Errorf("setting the owner and mode of the restored %s: %w", dir, err)
			}
		}
		for _, b := range below {
			if err := fill(b); err != nil {
				return err
			}
		}
		return nil
	}
	top := req.Path
	if top == "" {
		top = "/"
	}
	return fill(top)
}

// restoreXattr are the calls likeCurrentFolder makes to read and set ACLs
// and to close a folder to root; tests replace them. They follow a link,
// which is what the heldPath of a folder is.
var restoreXattr = struct {
	remove func(path, attr string) error
	get    func(path, attr string, dest []byte) (int, error)
	set    func(path, attr string, data []byte, flags int) error
	lchown func(path string, uid, gid int) error
}{unix.Removexattr, unix.Getxattr, unix.Setxattr, os.Chown}

// noACLs recognizes a file system that holds no ACLs, or does not show
// them: ENOTSUP (EOPNOTSUPP) where it cannot hold one, and ENOSYS from a
// mergerfs pool mounted with xattr=nosys.
func noACLs(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)
}

// folderFiller sets the owner, mode and ACL of restored folders, and says
// once in the log when the destination cannot hold an ACL.
type folderFiller struct {
	logOut     io.Writer
	aclLeftOut bool
	dest       *os.File // the folder the current ones are in, when that is the destination
}

// holdCurrent opens the current folder p, for its owner, mode and ACL. A link
// anywhere on the way is refused: who may write above p could lend the
// restored folder the rights of another one.
func (f *folderFiller) holdCurrent(p string) (*os.File, error) {
	if f.dest != nil {
		return holdBelow(f.dest, strings.TrimPrefix(p, f.dest.Name()), unix.O_PATH, 0)
	}
	fd, err := walkDirNoFollow(p, unix.O_PATH, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), p), nil
}

// likeCurrentFolder gives the restored folder dir the owner, mode and ACL
// of the folder current, or closes it to all but root. Where dir cannot
// hold the ACL it gets the owner and mode alone, unless those would let in
// someone the ACL keeps out: then only root can open it.
func (f *folderFiller) likeCurrentFolder(dir, current string) error {
	// An ACL it inherited from the destination.
	for _, attr := range []string{xattrACLAccess, xattrACLDefault} {
		if err := restoreXattr.remove(dir, attr); err != nil && !errors.Is(err, unix.ENODATA) && !noACLs(err) {
			return err
		}
	}
	cur, err := f.holdCurrent(current)
	var fi os.FileInfo
	if err == nil {
		defer cur.Close()
		fi, err = cur.Stat()
	}
	if err != nil {
		_, _ = fmt.Fprintf(f.logOut, "The backup does not hold the owner and permissions of %s; only root can open the restored folder until you set them\n", current)
		return os.Chmod(dir, 0o700)
	}
	if err := matchFolder(dir, fi); err != nil {
		return err
	}
	for _, attr := range []string{xattrACLAccess, xattrACLDefault} {
		buf := make([]byte, 64<<10)
		n, err := restoreXattr.get(heldPath(cur), attr, buf)
		if errors.Is(err, unix.ENODATA) || noACLs(err) {
			continue
		}
		if err != nil {
			return err
		}
		err = restoreXattr.set(dir, attr, buf[:n], 0)
		if err != nil && !noACLs(err) {
			return err
		}
		if err == nil {
			continue
		}
		if !f.aclLeftOut {
			f.aclLeftOut = true
			_, _ = fmt.Fprintf(f.logOut, "The destination cannot hold ACLs: restored folders get the owner and mode of the current ones without their ACL\n")
		}
		// Only the access ACL says who may open the folder; a default
		// ACL is for what is made in it later.
		if attr == xattrACLAccess && modeWiderThanACL(fi.Mode(), buf[:n]) {
			if err := restoreXattr.lchown(dir, 0, 0); err != nil {
				return err
			}
			if err := os.Chmod(dir, 0o700); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(f.logOut, "Without its ACL the mode of %s would let in more than the current folder does; only root can open the restored folder until you set its permissions\n", current)
			return nil
		}
	}
	_, _ = fmt.Fprintf(f.logOut, "The backup does not hold the owner and permissions of %s; the restored folder has those of the current one\n", current)
	return nil
}

// modeWiderThanACL reports whether mode, applied without the access ACL
// acl, grants anyone more than the ACL does. With a mask the mode's group
// bits are the mask, which may be more than the owning group's entry
// allows. An ACL that cannot be read counts as wider.
func modeWiderThanACL(mode os.FileMode, acl []byte) bool {
	l, err := decodeACL(acl)
	if err != nil {
		return true
	}
	group := l.groupObj
	if l.hasMask {
		group &= l.mask
	}
	perm := uint16(mode.Perm())
	groupMode, otherMode := (perm>>3)&7, perm&7
	if (perm>>6)&^l.userObj != 0 || groupMode&^group != 0 || otherMode&^l.other != 0 {
		return true
	}
	for _, entry := range l.named {
		// Without its entry a named group member may get the "other"
		// bits. A named user could also be in the owning group.
		fallback := otherMode
		if entry.tag == aclTagUser {
			fallback |= groupMode
		}
		if !l.hasMask || fallback&^(entry.perm&l.mask) != 0 {
			return true
		}
	}
	return false
}

func orWhole(p string) string {
	if p == "" {
		return "the whole snapshot"
	}
	return p
}

// hoist moves the restored item p from the folder from (work/<path of p's
// folder>) up to work/<name> and removes the empty folders the engine created
// on the way.
func hoist(work, from *os.File, p string) error {
	if filepath.Dir(p) == "/" {
		return nil
	}
	const tmp = ".diskyard-move"
	rename := func(dir *os.File, old, name string) error {
		if err := unix.Renameat(int(dir.Fd()), old, int(work.Fd()), name); err != nil {
			return &os.LinkError{Op: "rename", Old: filepath.Join(dir.Name(), old), New: filepath.Join(work.Name(), name), Err: err}
		}
		return nil
	}
	if err := rename(from, filepath.Base(p), tmp); err != nil {
		return err
	}
	root, err := openHeldRoot(work)
	if err != nil {
		return err
	}
	defer root.Close()
	for d := filepath.Dir(p); d != "/"; d = filepath.Dir(d) {
		if err := root.Remove(d[1:]); err != nil {
			err = &os.PathError{Op: "remove", Path: filepath.Join(work.Name(), d), Err: errors.Unwrap(err)}
			return fmt.Errorf("tidying the restore folder: %w", err)
		}
	}
	return rename(work, tmp, filepath.Base(p))
}

// matchFolder gives the new restore folder the owner, group and mode of the
// folder it sits in, so whoever can open that folder can open the restore.
// dir is the heldPath of a folder or a path without links.
func matchFolder(dir string, like os.FileInfo) error {
	if st, ok := like.Sys().(*syscall.Stat_t); ok {
		if err := os.Chown(dir, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	return os.Chmod(dir, like.Mode()&(os.ModePerm|os.ModeSetgid|os.ModeSticky))
}

func sameDevice(a, b os.FileInfo) bool {
	sa, okA := a.Sys().(*syscall.Stat_t)
	sb, okB := b.Sys().(*syscall.Stat_t)
	return !okA || !okB || sa.Dev == sb.Dev
}

// Clients can save files between any two steps of an in-place restore,
// including during rollback. Never replace a name that has appeared.
func renameRestoreExclusive(from *os.File, old string, to *os.File, name string) error {
	return unix.Renameat2(int(from.Fd()), old, int(to.Fd()), name, unix.RENAME_NOREPLACE)
}

// keepBeforeRestore moves name in dest aside and returns its new path, "" when
// there is no such name.
func keepBeforeRestore(dest *os.File, name, stamp string) (string, error) {
	p := name + ".before-restore-" + stamp
	for i := 1; i < 100; i++ {
		c := p
		if i > 1 {
			c = fmt.Sprintf("%s-%d", p, i)
		}
		err := renameRestoreExclusive(dest, name, dest, c)
		switch {
		case err == nil:
			return filepath.Join(dest.Name(), c), nil
		case errors.Is(err, os.ErrNotExist):
			return "", nil
		case !errors.Is(err, os.ErrExist):
			return "", err
		}
	}
	return "", fmt.Errorf("no free name next to %s", filepath.Join(dest.Name(), p))
}
