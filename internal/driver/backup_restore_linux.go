package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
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
// have swapped for a symlink. The result is then moved into place with
// rename, which never follows a symlink either:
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

func (h *LinuxHost) RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, creds domain.RepoCredentials, logOut io.Writer) (summary string, err error) {
	if err := req.Validate(); err != nil {
		return "", err
	}
	destInfo, err := checkRestoreDest(req.TargetDir)
	if err != nil {
		return "", err
	}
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
	if req.InPlace {
		// rename cannot move a mount point; its contents can be restored one by one.
		if cur, err := os.Lstat(req.Path); err == nil && cur.IsDir() && !sameDevice(cur, destInfo) {
			return "", fmt.Errorf("%s is a separate filesystem (a mount point), so it cannot be swapped as a whole; restore the folders and files inside it instead, or restore it into a new folder", req.Path)
		}
	}

	stamp := time.Now().UTC().Format("20060102-150405")
	prefix := "diskyard-restore-" + stamp + "-"
	if req.InPlace {
		prefix = ".diskyard-restore-" + stamp + "-"
	}
	work, err := os.MkdirTemp(req.TargetDir, prefix)
	if err != nil {
		return "", err
	}
	done := false
	defer func() {
		if !done {
			_ = os.RemoveAll(work)
			_, _ = fmt.Fprintf(logOut, "Removed the unfinished restore folder %s\n", work)
		}
	}()

	_, _ = fmt.Fprintf(logOut, "Restoring %s from snapshot %s\n", orWhole(req.Path), req.SnapshotID)
	if err := r.Restore(ctx, req.SnapshotID, req.Path, work, false, logOut); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("restore stopped: %w", ctx.Err())
		}
		return "", err
	}
	if err := fillFolders(ctx, r, req, work, logOut); err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	if req.Path == "" {
		if err := matchFolder(work, destInfo); err != nil {
			return "", err
		}
		done = true
		return fmt.Sprintf("Restored snapshot %s into %s", req.SnapshotID, work), nil
	}
	restored := filepath.Join(work, req.Path)
	if _, err := os.Lstat(restored); err != nil {
		return "", fmt.Errorf("%s restored nothing for %s", engine.Program(), req.Path)
	}
	name := filepath.Base(req.Path)

	if !req.InPlace {
		final := filepath.Join(work, name)
		if err := hoist(work, restored, final); err != nil {
			return "", err
		}
		if err := matchFolder(work, destInfo); err != nil {
			return "", err
		}
		done = true
		return fmt.Sprintf("Restored %s from snapshot %s into %s", req.Path, req.SnapshotID, final), nil
	}

	// Over the original: keep the current version beside it, then swap.
	kept, err := keepBeforeRestore(req.Path, stamp)
	if err != nil {
		return "", fmt.Errorf("could not move the current %s aside: %w", req.Path, err)
	}
	if kept != "" {
		_, _ = fmt.Fprintf(logOut, "Moved the current %s to %s\n", req.Path, kept)
	}
	if err := renameRestoreExclusive(restored, req.Path); err != nil {
		if kept != "" {
			if rollbackErr := renameRestoreExclusive(kept, req.Path); rollbackErr != nil {
				return "", fmt.Errorf("could not put the restored copy in place: %w. Could not undo the move to %s: %w", err, kept, rollbackErr)
			}
		}
		return "", fmt.Errorf("could not put the restored copy in place: %w", err)
	}
	done = true
	_ = os.RemoveAll(work) // only the empty folders the engine made on the way remain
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
func fillFolders(ctx context.Context, r engineRepo, req domain.BackupRestoreRequest, work string, logOut io.Writer) error {
	filler := &folderFiller{logOut: logOut}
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
			if err := filler.likeCurrentFolder(filepath.Join(work, dir), dir); err != nil {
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
// and to close a folder to root; tests replace them.
var restoreXattr = struct {
	remove func(path, attr string) error
	get    func(path, attr string, dest []byte) (int, error)
	set    func(path, attr string, data []byte, flags int) error
	lchown func(path string, uid, gid int) error
}{unix.Lremovexattr, unix.Lgetxattr, unix.Lsetxattr, os.Lchown}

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
	fi, err := os.Lstat(current)
	if err != nil || !fi.IsDir() {
		_, _ = fmt.Fprintf(f.logOut, "The backup does not hold the owner and permissions of %s; only root can open the restored folder until you set them\n", current)
		return os.Chmod(dir, 0o700)
	}
	if err := matchFolder(dir, fi); err != nil {
		return err
	}
	for _, attr := range []string{xattrACLAccess, xattrACLDefault} {
		buf := make([]byte, 64<<10)
		n, err := restoreXattr.get(current, attr, buf)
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

// hoist moves restored (work/<full path>) to final (work/<name>) and removes
// the empty folders the engine created on the way.
func hoist(work, restored, final string) error {
	if restored == final {
		return nil
	}
	tmp := filepath.Join(work, ".diskyard-move")
	if err := os.Rename(restored, tmp); err != nil {
		return err
	}
	for d := filepath.Dir(restored); d != work && len(d) > len(work); d = filepath.Dir(d) {
		if err := os.Remove(d); err != nil {
			return fmt.Errorf("tidying the restore folder: %w", err)
		}
	}
	return os.Rename(tmp, final)
}

// matchFolder gives the new restore folder the owner, group and mode of the
// folder it sits in, so whoever can open that folder can open the restore.
func matchFolder(dir string, like os.FileInfo) error {
	if st, ok := like.Sys().(*syscall.Stat_t); ok {
		if err := os.Lchown(dir, int(st.Uid), int(st.Gid)); err != nil {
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
func renameRestoreExclusive(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

func keepBeforeRestore(current, stamp string) (string, error) {
	p := current + ".before-restore-" + stamp
	for i := 1; i < 100; i++ {
		c := p
		if i > 1 {
			c = fmt.Sprintf("%s-%d", p, i)
		}
		err := renameRestoreExclusive(current, c)
		switch {
		case err == nil:
			return c, nil
		case errors.Is(err, os.ErrNotExist):
			return "", nil
		case !errors.Is(err, os.ErrExist):
			return "", err
		}
	}
	return "", fmt.Errorf("no free name next to %s", p)
}
