//go:build linux

package driver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// "Safe movement" steps 2, 3 and 5 for one file: the handoff of one finished
// file from a branch of one tier to a branch of the other, and the
// reconciliation that finishes or undoes a handoff a crash cut short.
//
// Every step that changes a name is preceded by a journal record that says
// what is about to happen, and every rename is flushed before the next record
// is written. Nothing is ever deleted by pathname: a staged file is removed
// only while the source is still authoritative, and an original only after
// its copy has been published and verified, and then only when it is the
// exact inode that was retired. A save that fails stops the handoff where it
// is and keeps every copy.
//
// Each branch gets a private area at its root, .diskyard-placement, owned by
// the agent with mode 0700: staging/ holds copies being made on the
// destination filesystem, recovery/ holds originals retired on the source
// filesystem. Each file there is named by its handoff's operation id, so the
// journal never needs to record a path for it. The preview scanner passes
// over the area. mergerfs has no option to hide a name (2.40.2), so through
// the view clients see an empty-looking directory they cannot enter.

const (
	placementPrivateName  = ".diskyard-placement"
	placementStagingName  = "staging"
	placementRecoveryName = "recovery"
)

// placementSide is one branch directory of a rule, held open by handle for
// the length of a run.
type placementSide struct {
	dir      string // as the rule names it
	tier     string
	reserve  int64
	fd       int
	dev      uint64
	fsid     string // the filesystem's UUID, "" when not known
	mnt      uint64
	staging  int // -1 when the private area is not there (read-only open)
	recovery int
}

func (s *placementSide) close() {
	for _, fd := range []int{s.fd, s.staging, s.recovery} {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

// openPlacementSide opens a branch directory without following links. With
// wantInode set it must be the approved directory. With create it also makes
// the private area if it is not there; without, a missing private area is
// simply absent.
func openPlacementSide(dir, tier string, reserve int64, wantInode uint64, create bool) (*placementSide, error) {
	fd, err := openPlacementDir(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot open the %s branch %s: %w", tier, dir, err)
	}
	s := &placementSide{dir: dir, tier: tier, reserve: reserve, fd: fd, staging: -1, recovery: -1}
	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &stx); err != nil || stx.Mask&unix.STATX_MNT_ID == 0 {
		s.close()
		return nil, fmt.Errorf("cannot tell which mount the %s branch %s is on: %v", tier, dir, err)
	}
	s.dev, s.mnt = unix.Mkdev(stx.Dev_major, stx.Dev_minor), stx.Mnt_id
	if wantInode != 0 && stx.Ino != wantInode {
		s.close()
		return nil, fmt.Errorf("the %s branch %s is not the approved directory (inode %d, approved %d)", tier, dir, stx.Ino, wantInode)
	}
	priv, err := s.privateDir(fd, placementPrivateName, create)
	if err != nil || priv < 0 {
		if err != nil {
			s.close()
		}
		return s, err
	}
	defer unix.Close(priv)
	if s.staging, err = s.privateDir(priv, placementStagingName, create); err == nil {
		s.recovery, err = s.privateDir(priv, placementRecoveryName, create)
	}
	if err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// privateDir opens (and with create, makes) one directory of the private
// area. It must be a real directory on the branch's own mount, owned by
// this process's user, readable by nobody else: anything else under that
// name was not made by the mover, and nothing is staged into it.
func (s *placementSide) privateDir(parent int, name string, create bool) (int, error) {
	if create {
		switch err := unix.Mkdirat(parent, name, 0o700); {
		case err == nil:
			if err := unix.Fsync(parent); err != nil {
				return -1, fmt.Errorf("flush %s in %s: %w", name, s.dir, err)
			}
		case err != unix.EEXIST:
			return -1, fmt.Errorf("cannot make the private area %s in %s: %w", name, s.dir, err)
		}
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err == unix.ENOENT && !create {
		return -1, nil
	}
	if err != nil {
		return -1, fmt.Errorf("%s in %s is not the mover's private directory: %w", name, s.dir, err)
	}
	if err := s.checkPrivate(fd, name); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func (s *placementSide) checkPrivate(fd int, name string) error {
	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &stx); err != nil {
		return fmt.Errorf("cannot check %s in %s: %w", name, s.dir, err)
	}
	if stx.Mnt_id != s.mnt || unix.Mkdev(stx.Dev_major, stx.Dev_minor) != s.dev {
		return fmt.Errorf("%s in %s is on another mount", name, s.dir)
	}
	if err := privateShape(stx.Mode, stx.Uid); err != nil {
		return fmt.Errorf("%s in %s %s, so the mover did not make it; move it away and plan again", name, s.dir, err)
	}
	return nil
}

func privateShape(mode uint16, uid uint32) error {
	switch {
	case mode&unix.S_IFMT != unix.S_IFDIR:
		return errors.New("is not a directory")
	case int(uid) != unix.Geteuid():
		return fmt.Errorf("belongs to uid %d", uid)
	case mode&0o7777 != 0o700:
		return fmt.Errorf("has mode %04o, not 0700", mode&0o7777)
	}
	return nil
}

// checkPlacementPrivateEntry is the scanner's check of the private area at a
// branch root: present, it must have the shape the mover gives it.
func checkPlacementPrivateEntry(dirfd int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	return privateShape(uint16(st.Mode), st.Uid)
}

// splitPlacementPath checks a relative path a handoff may name and splits it
// into its directories and its file name. The private area is never one.
func splitPlacementPath(rel string) ([]string, string, error) {
	if err := checkHandoffPath(rel); err != nil {
		return nil, "", err
	}
	parts := strings.Split(rel, "/")
	if parts[0] == placementPrivateName {
		return nil, "", fmt.Errorf("path %q is inside the mover's private area", rel)
	}
	return parts[:len(parts)-1], parts[len(parts)-1], nil
}

// dupFolder gives a second descriptor of an open folder. unix.Dup would give
// one that every program started meanwhile inherits, and that keeps the disk
// busy for as long as the program runs.
func dupFolder(fd int) (int, error) {
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
}

// openParent opens the directory holding rel under the branch, one name at a
// time, never following a link and never leaving the branch's mount. A part
// that is not there is ENOENT.
func (s *placementSide) openParent(rel string) (int, string, error) {
	dirs, base, err := splitPlacementPath(rel)
	if err != nil {
		return -1, "", err
	}
	cur, err := dupFolder(s.fd)
	if err != nil {
		return -1, "", err
	}
	for _, d := range dirs {
		next, err := s.openChildDir(cur, d)
		_ = unix.Close(cur)
		if err != nil {
			return -1, "", err
		}
		cur = next
	}
	return cur, base, nil
}

func (s *placementSide) openChildDir(parent int, name string) (int, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_MNT_ID, &stx); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if stx.Mnt_id != s.mnt || unix.Mkdev(stx.Dev_major, stx.Dev_minor) != s.dev {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("%s in %s is another mount", name, s.dir)
	}
	return fd, nil
}

// stat reads what is under rel on this branch: ok false when nothing is.
func (s *placementSide) stat(rel string) (unix.Stat_t, bool, error) {
	var st unix.Stat_t
	parent, base, err := s.openParent(rel)
	if isGone(err) {
		return st, false, nil
	}
	if err != nil {
		return st, false, err
	}
	defer unix.Close(parent)
	err = unix.Fstatat(parent, base, &st, unix.AT_SYMLINK_NOFOLLOW)
	if isGone(err) {
		return st, false, nil
	}
	return st, err == nil, err
}

// isGone: the name, or a directory on the way to it, is not there.
func isGone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR)
}

// hasRoom reports whether size more bytes still leave the branch's reserve
// free, counting what ordinary writers can use and a margin for the
// directories a publish may make.
func (s *placementSide) hasRoom(size int64) (bool, error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(s.fd, &fs); err != nil {
		return false, fmt.Errorf("cannot read the free space of %s: %w", s.dir, err)
	}
	if fs.Flags&unix.ST_RDONLY != 0 {
		return false, fmt.Errorf("%s is mounted read-only", s.dir)
	}
	bs := fs.Bsize
	free := int64(fs.Bavail) * bs
	need := (size+bs-1)/bs*bs + 16*bs
	return free-need >= s.reserve, nil
}

// freeBytes is what ordinary writers can still use on the branch.
func (s *placementSide) freeBytes() (int64, error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(s.fd, &fs); err != nil {
		return 0, err
	}
	return int64(fs.Bavail) * fs.Bsize, nil
}

// --- file identity ---

func handoffIDOf(st *unix.Stat_t) HandoffFileID {
	return HandoffFileID{Device: uint64(st.Dev), Inode: st.Ino, Size: st.Size, ModTime: st.Mtim.Nano()}
}

func handoffIDFrom(p PlacementFileIdentity) HandoffFileID {
	return HandoffFileID{Device: p.Dev, Inode: p.Ino, Size: p.Size, ModTime: p.Mtime.Nano()}
}

// isHandoffFile: the stat describes the recorded file, unchanged. A name, a
// size or a time alone never does.
func isHandoffFile(st *unix.Stat_t, id HandoffFileID) bool {
	return id.Inode != 0 && st.Mode&unix.S_IFMT == unix.S_IFREG &&
		uint64(st.Dev) == id.Device && st.Ino == id.Inode && st.Size == id.Size && st.Mtim.Nano() == id.ModTime
}

func openNoATime(dirfd int, name string) (int, error) {
	// A FIFO can replace a scanned file before we open it. Reach the
	// caller's regular-file check without waiting for a writer.
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOCTTY
	fd, err := unix.Openat(dirfd, name, flags|unix.O_NOATIME, 0)
	if err == unix.EPERM {
		fd, err = unix.Openat(dirfd, name, flags, 0)
	}
	return fd, err
}

// matchFile reports whether name under dirfd is the recorded file: present,
// the same inode and size and time, and when sum is given, contents with that
// SHA-256. A file that is there but cannot be read is there and not a match.
func matchFile(ctx context.Context, dirfd int, name string, id HandoffFileID, sum string) (HandoffFileStatus, error) {
	var out HandoffFileStatus
	if dirfd < 0 {
		return out, nil
	}
	var st unix.Stat_t
	err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if isGone(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Exists = true
	if !isHandoffFile(&st, id) {
		return out, nil
	}
	if sum == "" {
		out.Matches = true
		return out, nil
	}
	fd, err := openNoATime(dirfd, name)
	if err != nil {
		return out, err
	}
	defer unix.Close(fd)
	var now unix.Stat_t
	if err := unix.Fstat(fd, &now); err != nil {
		return out, err
	}
	if now.Ino != st.Ino || now.Dev != st.Dev {
		return out, nil // swapped under us; not the file we looked at
	}
	got, err := hashFd(ctx, fd, now.Size)
	if err != nil {
		return out, err
	}
	out.Matches = hex.EncodeToString(got) == sum && isHandoffFile(&now, id)
	return out, nil
}

func newHandoffID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// --- the mover ---

// placementMover hands files over for one rule. It holds the rule's journal
// and every branch open, primary branches first, the order mergerfs looks a
// name up in.
type placementMover struct {
	ruleID  string
	ruleRev int64
	journal *HandoffJournal
	sides   []*placementSide
	// parity: a branch of the rule is covered by SnapRAID, so a recovery copy
	// is kept until a sync covers its destination (placement_parity.go).
	parity bool
	// busy lists the regular files some process holds open right now.
	busy func(context.Context) (map[fileKey]string, error)
	// fault runs at every named point of a handoff (placementFaultPoints).
	// Tests stop a move there the way a crash would. nil in production.
	fault func(point string)
	// shared: clients may still reach the branches, as at a restart with the
	// view open. Reconciliation then changes no name a client sees: a
	// handoff whose original still has to be retired waits for the next run.
	shared bool
}

// placementFaultPoints are the points a handoff passes, in order, when
// nothing goes wrong: before and after every journal write, the copy, the
// publish, each flush, the retirement, the verification and the release.
var placementFaultPoints = []string{
	"before journal planned", "after journal planned",
	"before copy", "after copy",
	"before journal copied", "after journal copied",
	"before publish", "after publish",
	"before fsync publish", "after fsync publish",
	"before journal published", "after journal published",
	"before retire", "after retire",
	"before fsync retire", "after fsync retire",
	"before journal retired", "after journal retired",
	"before verify", "after verify",
	"before journal released", "after journal released",
	"before release", "after release",
	"before forget", "after forget",
}

func (m *placementMover) at(point string) {
	if m.fault != nil {
		m.fault(point)
	}
}

// handoffResult is how one handoff ended when it did not stop the run.
type handoffResult struct {
	skip    string // the file stayed where it was, for this reason code
	blocked string // every copy is kept and the rule needs review
	copied  bool   // a verified copy was staged
	retired bool   // published, the original retired and the destination verified
	rec     HandoffRecord
}

// persistErr is a journal save that failed: the handoff stops where it is.
func persistErr(rel, what string, err error) error {
	return fmt.Errorf("could not record that %s %s, so the move stopped there and every copy of it is kept: %w", rel, what, err)
}

// moveOne hands one file over from src to dst. The candidate is what the
// scan saw; it is checked again here by handle. An error stops the run; a
// skip or a block says why this file did not move.
func (m *placementMover) moveOne(ctx context.Context, src, dst *placementSide, c placementCandidate) (handoffResult, error) {
	var res handoffResult
	if err := ctx.Err(); err != nil {
		return res, err
	}
	srcParent, base, err := src.openParent(c.rel)
	if isGone(err) {
		res.skip = "changed"
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("cannot open the folder of %s on %s: %w", c.rel, src.dir, err)
	}
	defer unix.Close(srcParent)

	// Still the closed, single-link, unchanged file the scan found.
	var st unix.Stat_t
	if err := unix.Fstatat(srcParent, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if isGone(err) {
			res.skip = "changed"
			return res, nil
		}
		return res, fmt.Errorf("cannot read %s on %s: %w", c.rel, src.dir, err)
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG, uint64(st.Dev) != src.dev:
		res.skip = "changed"
		return res, nil
	case st.Nlink != 1:
		res.skip = "hard_link"
		return res, nil
	case st.Ino != c.ino || st.Size != c.size || st.Mtim.Nano() != c.mtime:
		res.skip = "changed"
		return res, nil
	}
	busy, err := m.busy(ctx)
	if err != nil {
		return res, fmt.Errorf("cannot tell whether %s is open, so it is not moved: %w", c.rel, err)
	}
	if why := busy[fileKey{uint64(st.Dev), st.Ino}]; why != "" {
		res.skip = why
		return res, nil
	}
	if _, taken, err := dst.stat(c.rel); err != nil {
		return res, fmt.Errorf("cannot check %s on %s: %w", c.rel, dst.dir, err)
	} else if taken {
		res.skip = "destination_exists"
		return res, nil
	}
	if ok, err := dst.hasRoom(st.Size); err != nil {
		return res, err
	} else if !ok {
		res.skip = "destination_full"
		return res, nil
	}

	rec := HandoffRecord{
		OpID: newHandoffID(), RuleID: m.ruleID, RuleRev: m.ruleRev, RelPath: c.rel,
		SrcFilesystem: src.dev, SrcDirectory: src.dir, DstFilesystem: dst.dev, DstDirectory: dst.dir,
		SrcFilesystemID: src.fsid, DstFilesystemID: dst.fsid,
		Source: handoffIDOf(&st),
	}
	if m.journal.Awaits(c.rel) {
		res.skip = "awaiting_parity" // an earlier file of this name is still kept
		return res, nil
	}
	// Once more, right before the copy: the original could not be retired.
	if kept, err := nameProtected(srcParent, base); isGone(err) {
		res.skip = "changed"
		return res, nil
	} else if err != nil {
		return res, fmt.Errorf("cannot read %s on %s: %w", c.rel, src.dir, err)
	} else if kept {
		res.skip = "write_protected"
		return res, nil
	}
	if refused, err := dst.refusesNewNames(c.rel); err != nil {
		return res, fmt.Errorf("cannot check the folder of %s on %s: %w", c.rel, dst.dir, err)
	} else if refused {
		res.skip = "write_protected"
		return res, nil
	}
	m.at("before journal planned")
	if err := m.journal.Begin(rec); err != nil {
		return res, persistErr(c.rel, "is about to be copied", err)
	}
	m.at("after journal planned")
	res.rec = rec

	m.at("before copy")
	cp, err := PlacementCopy(ctx, srcParent, base, dst.staging, rec.OpID)
	if err == nil && handoffIDFrom(cp.Source) != rec.Source {
		err = fmt.Errorf("%w: %s is not the file that was checked", ErrPlacementSourceChanged, c.rel)
	}
	if err != nil {
		return m.abortBeforePublish(rec, dst, err)
	}
	m.at("after copy")
	res.copied = true

	m.at("before journal copied")
	rec, err = m.journal.Advance(rec.OpID, PhaseCopied, func(r *HandoffRecord) {
		r.SourceChangeTime = cp.Source.Ctime.Nano()
		r.Staged = handoffIDFrom(cp.Staged)
		r.SHA256 = cp.SHA256
	})
	if err != nil {
		return res, persistErr(c.rel, "was copied", err)
	}
	m.at("after journal copied")
	res.rec = rec
	if err := ctx.Err(); err != nil {
		return m.abortBeforePublish(rec, dst, err)
	}

	dstParent, made, err := makePlacementParents(src, dst, c.rel)
	if err != nil {
		return m.abortBeforePublish(rec, dst, fmt.Errorf("cannot make the folders of %s on %s: %w", c.rel, dst.dir, err))
	}
	defer unix.Close(dstParent)
	defer made.close()

	m.at("before publish")
	if err := unix.Renameat2(dst.staging, rec.OpID, dstParent, base, unix.RENAME_NOREPLACE); err != nil {
		if err == unix.EEXIST {
			err = errDestinationTaken
		} else {
			err = fmt.Errorf("cannot publish %s on %s without replacing anything: %w", c.rel, dst.dir, err)
		}
		return m.abortBeforePublish(rec, dst, err)
	}
	m.at("after publish")
	m.at("before fsync publish")
	if err := made.finish(dstParent, dst.staging); err != nil {
		return res, fmt.Errorf("%s was published on %s but could not be flushed; the move stopped and every copy is kept: %w", c.rel, dst.dir, err)
	}
	m.at("after fsync publish")
	m.at("before journal published")
	if rec, err = m.journal.Advance(rec.OpID, PhasePublished, nil); err != nil {
		return res, persistErr(c.rel, "was published", err)
	}
	m.at("after journal published")
	res.rec = rec

	if rec, res.blocked, err = m.retire(ctx, rec, src, dst, srcParent, base); err != nil || res.blocked != "" {
		return res, err
	}
	res.rec = rec
	if res.blocked, err = m.verify(ctx, rec, dst); err != nil || res.blocked != "" {
		return res, err
	}
	res.retired = true
	return res, nil
}

// errDestinationTaken: something appeared under the destination name while
// the copy was being made. It stays; the handoff does not.
var errDestinationTaken = errors.New("the destination name was taken during the move")

// abortBeforePublish stops a handoff while the source is still the only
// visible copy: record that it stops, remove the staging file this handoff
// wrote and nothing else, and forget it. The cause decides whether the file
// is skipped or the run stops.
func (m *placementMover) abortBeforePublish(rec HandoffRecord, dst *placementSide, cause error) (handoffResult, error) {
	res := handoffResult{rec: rec}
	m.at("before journal aborted")
	if _, err := m.journal.Advance(rec.OpID, PhaseAborted, nil); err != nil {
		return res, persistErr(rec.RelPath, "stopped before publication", err)
	}
	m.at("after journal aborted")
	m.at("before discard")
	if blocked, err := discardStaging(rec, dst); err != nil || blocked != "" {
		res.blocked = blocked
		return res, err
	}
	m.at("after discard")
	m.at("before forget")
	if err := m.journal.Forget(rec.OpID); err != nil {
		return res, persistErr(rec.RelPath, "was left where it is", err)
	}
	m.at("after forget")
	switch {
	case errors.Is(cause, ErrPlacementSourceChanged):
		res.skip = "changed"
	case errors.Is(cause, errDestinationTaken):
		res.skip = "destination_exists"
	case errors.Is(cause, unix.ENOSPC), errors.Is(cause, unix.EDQUOT):
		res.skip = "destination_full"
	case errors.Is(cause, unix.EPERM):
		// The destination folder can have got chattr +i during the copy.
		if refused, err := dst.refusesNewNames(rec.RelPath); err != nil || !refused {
			return res, cause
		}
		res.skip = "write_protected"
	default:
		return res, cause
	}
	return res, nil
}

// discardStaging removes this handoff's staging file. Once a staged identity
// is recorded only that exact file goes; before that the name alone, in the
// mover's own private area, identifies a partial copy.
func discardStaging(rec HandoffRecord, dst *placementSide) (string, error) {
	if dst.staging < 0 {
		return "", nil
	}
	var st unix.Stat_t
	switch err := unix.Fstatat(dst.staging, rec.OpID, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case isGone(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("cannot read the staged copy of %s: %w", rec.RelPath, err)
	}
	if rec.Staged.Inode != 0 && !isHandoffFile(&st, rec.Staged) {
		return fmt.Sprintf("%s: the staged copy is not the one recorded, so it is kept", rec.RelPath), nil
	}
	if err := unix.Unlinkat(dst.staging, rec.OpID, 0); err != nil && !isGone(err) {
		return "", fmt.Errorf("cannot remove the staged copy of %s: %w", rec.RelPath, err)
	}
	if err := unix.Fsync(dst.staging); err != nil {
		return "", fmt.Errorf("cannot flush the staging area of %s: %w", dst.dir, err)
	}
	return "", nil
}

// retire moves the exact original into the source filesystem's recovery
// area, after checking by handle that the name still leads to the inode and
// contents that were copied, and records it. Anything else blocks with both
// copies kept.
func (m *placementMover) retire(ctx context.Context, rec HandoffRecord, src, dst *placementSide, parent int, base string) (HandoffRecord, string, error) {
	m.at("before retire")
	fd, err := openNoATime(parent, base)
	if isGone(err) {
		return rec, fmt.Sprintf("%s: the original is no longer under its name on %s; the published copy and anything else are kept", rec.RelPath, src.dir), nil
	}
	if err != nil {
		return rec, "", fmt.Errorf("cannot open the original of %s to retire it: %w", rec.RelPath, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return rec, "", err
	}
	changed := fmt.Sprintf("%s: the file under that name on %s is not the one that was copied; both it and the published copy are kept", rec.RelPath, src.dir)
	if !isHandoffFile(&st, rec.Source) || st.Nlink != 1 {
		return rec, changed, nil
	}
	if kept, err := nameProtected(parent, base); err != nil {
		return rec, "", fmt.Errorf("cannot read the original of %s to retire it: %w", rec.RelPath, err)
	} else if kept {
		return rec, fmt.Sprintf("%s: the original on %s, or its folder, is write-protected (chattr +i or +a) and cannot be taken away; both copies are kept. Take the protection off with chattr -i -a, then move files again", rec.RelPath, src.dir), nil
	}
	sum, err := hashFd(ctx, fd, st.Size)
	if err != nil {
		return rec, "", fmt.Errorf("cannot read the original of %s again: %w", rec.RelPath, err)
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil {
		return rec, "", err
	}
	if after.Ctim != st.Ctim || hex.EncodeToString(sum) != rec.SHA256 {
		return rec, changed, nil
	}
	if rec.SourceChangeTime != 0 && after.Ctim.Nano() != rec.SourceChangeTime {
		// Something about the original changed since it was copied. Taking a
		// chattr flag off does that and loses nothing; a new mode, owner or
		// attribute is on the original alone.
		same, err := publishedLike(ctx, rec, dst, fd, &after)
		if err != nil {
			return rec, "", fmt.Errorf("cannot compare the original of %s with its published copy: %w", rec.RelPath, err)
		}
		if !same {
			return rec, changed, nil
		}
	}
	if err := unix.Renameat2(parent, base, src.recovery, rec.OpID, unix.RENAME_NOREPLACE); err != nil {
		return rec, "", fmt.Errorf("cannot retire the original of %s; both copies are kept: %w", rec.RelPath, err)
	}
	var moved unix.Stat_t
	if err := unix.Fstatat(src.recovery, rec.OpID, &moved, unix.AT_SYMLINK_NOFOLLOW); err != nil || moved.Ino != st.Ino || moved.Dev != st.Dev {
		// The name was pointed at another file between the check and the
		// rename: that file is not ours to retire. Put it back.
		if err := unix.Renameat2(src.recovery, rec.OpID, parent, base, unix.RENAME_NOREPLACE); err != nil {
			return rec, fmt.Sprintf("%s: the name was given to another file while the original was being retired; that file is kept in %s/%s/%s/%s", rec.RelPath, src.dir, placementPrivateName, placementRecoveryName, rec.OpID), nil
		}
		return rec, fmt.Sprintf("%s: the name was given to another file while the original was being retired; that file was put back and is kept", rec.RelPath), nil
	}
	m.at("after retire")
	m.at("before fsync retire")
	if err := unix.Fsync(parent); err != nil {
		return rec, "", fmt.Errorf("the original of %s was retired but its folder could not be flushed: %w", rec.RelPath, err)
	}
	if err := unix.Fsync(src.recovery); err != nil {
		return rec, "", fmt.Errorf("the original of %s was retired but the recovery area could not be flushed: %w", rec.RelPath, err)
	}
	m.at("after fsync retire")
	m.at("before journal retired")
	next, err := m.journal.Advance(rec.OpID, PhaseRetired, func(r *HandoffRecord) {
		r.Recovery = handoffIDOf(&moved)
		r.RetiredAt = time.Now().Unix()
	})
	if err != nil {
		return rec, "", persistErr(rec.RelPath, "was retired", err)
	}
	m.at("after journal retired")
	return next, "", nil
}

// publishedLike reports whether the published copy has the recorded contents
// and the owner, mode and extended attributes the original, open as fd, has
// now, and that the original did not change during the look.
func publishedLike(ctx context.Context, rec HandoffRecord, dst *placementSide, fd int, orig *unix.Stat_t) (bool, error) {
	parent, base, err := dst.openParent(rec.RelPath)
	if isGone(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(parent)
	got, err := matchFile(ctx, parent, base, rec.Staged, rec.SHA256)
	if err != nil || !got.Matches {
		return false, err
	}
	pub, err := openNoATime(parent, base)
	if err != nil {
		return false, err
	}
	defer unix.Close(pub)
	var st, now unix.Stat_t
	if err := unix.Fstat(pub, &st); err != nil {
		return false, err
	}
	if !isHandoffFile(&st, rec.Staged) || st.Mode != orig.Mode || st.Uid != orig.Uid || st.Gid != orig.Gid {
		return false, nil
	}
	want, err := xattrValues(fd)
	if err != nil {
		return false, err
	}
	have, err := xattrValues(pub)
	if err != nil {
		return false, err
	}
	if !maps.Equal(want, have) {
		return false, nil
	}
	if err := unix.Fstat(fd, &now); err != nil {
		return false, err
	}
	return now.Ctim == orig.Ctim, nil
}

// xattrValues reads every extended attribute, POSIX ACLs included.
func xattrValues(fd int) (map[string]string, error) {
	names, err := xattrNames(fd)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name := range names {
		n, err := unix.Fgetxattr(fd, name, nil)
		if err != nil {
			return nil, fmt.Errorf("get %s: %w", name, err)
		}
		val := make([]byte, n)
		if n > 0 {
			if n, err = unix.Fgetxattr(fd, name, val); err != nil {
				return nil, fmt.Errorf("get %s: %w", name, err)
			}
		}
		out[name] = string(val[:n])
	}
	return out, nil
}

// verify checks the published file by handle and contents, and that it is
// what a client sees under its name: the first branch, in the view's order,
// holding that name must be the destination.
func (m *placementMover) verify(ctx context.Context, rec HandoffRecord, dst *placementSide) (string, error) {
	m.at("before verify")
	parent, base, err := dst.openParent(rec.RelPath)
	if err != nil && !isGone(err) {
		return "", err
	}
	if err == nil {
		defer unix.Close(parent)
	} else {
		parent = -1
	}
	got, err := matchFile(ctx, parent, base, rec.Staged, rec.SHA256)
	if err != nil {
		return "", fmt.Errorf("cannot verify %s on %s: %w", rec.RelPath, dst.dir, err)
	}
	if !got.Matches {
		return fmt.Sprintf("%s: the published copy on %s is not the one that was verified; every copy is kept", rec.RelPath, dst.dir), nil
	}
	for _, s := range m.sides {
		_, there, err := s.stat(rec.RelPath)
		if err != nil {
			return "", fmt.Errorf("cannot check %s on %s: %w", rec.RelPath, s.dir, err)
		}
		if !there {
			continue
		}
		if s != dst {
			return fmt.Sprintf("%s: %s also holds that name and clients see that one, not the published copy; both are kept", rec.RelPath, s.dir), nil
		}
		break
	}
	m.at("after verify")
	return "", nil
}

// release lets the recovery copy go once the destination is verified: the
// decision is recorded first, then only the exact retired inode is removed.
func (m *placementMover) release(rec HandoffRecord, src *placementSide) (string, error) {
	m.at("before journal released")
	next, err := m.journal.Advance(rec.OpID, PhaseReleased, nil)
	if err != nil {
		return "", persistErr(rec.RelPath, "is verified at its destination", err)
	}
	m.at("after journal released")
	return m.dropRecovery(m.rebase(next), src)
}

// dropRecovery removes a released handoff's recovery copy, if it is still
// the exact retired file, and forgets the handoff.
func (m *placementMover) dropRecovery(rec HandoffRecord, src *placementSide) (string, error) {
	m.at("before release")
	if src.recovery >= 0 {
		var st unix.Stat_t
		switch err := unix.Fstatat(src.recovery, rec.OpID, &st, unix.AT_SYMLINK_NOFOLLOW); {
		case isGone(err):
		case err != nil:
			return "", fmt.Errorf("cannot read the recovery copy of %s: %w", rec.RelPath, err)
		case !isHandoffFile(&st, rec.Recovery):
			return fmt.Sprintf("%s: the recovery copy is not the retired original, so it is kept", rec.RelPath), nil
		default:
			if err := unix.Unlinkat(src.recovery, rec.OpID, 0); err != nil && !isGone(err) {
				return "", fmt.Errorf("cannot remove the recovery copy of %s: %w", rec.RelPath, err)
			}
			if err := unix.Fsync(src.recovery); err != nil {
				return "", fmt.Errorf("cannot flush the recovery area of %s: %w", src.dir, err)
			}
		}
	}
	m.at("after release")
	m.at("before forget")
	if err := m.journal.Forget(rec.OpID); err != nil {
		return "", persistErr(rec.RelPath, "was released", err)
	}
	m.at("after forget")
	return "", nil
}

// --- making the destination's folders ---

// madeDirs are folders a publish made on the destination, with the times of
// the source folders they copy; the times are set after the publish, which
// changes them.
type madeDirs struct {
	fds   []int
	times [][2]unix.Timespec
}

func (d *madeDirs) close() {
	for _, fd := range d.fds {
		_ = unix.Close(fd)
	}
}

// finish flushes what a publish changed: the destination folder, the
// staging area it left, and every folder it made, with the source times set.
func (d *madeDirs) finish(parent, staging int) error {
	for i := len(d.fds) - 1; i >= 0; i-- {
		t := d.times[i]
		if err := unix.UtimesNanoAt(d.fds[i], "", t[:], unix.AT_EMPTY_PATH); err != nil {
			return err
		}
		if err := unix.Fsync(d.fds[i]); err != nil {
			return err
		}
	}
	if err := unix.Fsync(parent); err != nil {
		return err
	}
	return unix.Fsync(staging)
}

// makePlacementParents opens the destination folder of rel, making each
// missing folder with the source folder's ownership, mode and extended
// attributes (ACLs included); its times follow in madeDirs.finish.
func makePlacementParents(src, dst *placementSide, rel string) (int, *madeDirs, error) {
	dirs, _, err := splitPlacementPath(rel)
	made := &madeDirs{}
	if err != nil {
		return -1, made, err
	}
	s, err := dupFolder(src.fd)
	if err != nil {
		return -1, made, err
	}
	d, err := dupFolder(dst.fd)
	if err != nil {
		_ = unix.Close(s)
		return -1, made, err
	}
	fail := func(err error) (int, *madeDirs, error) {
		_ = unix.Close(s)
		_ = unix.Close(d)
		made.close()
		return -1, &madeDirs{}, err
	}
	for _, name := range dirs {
		sn, err := src.openChildDir(s, name)
		if err != nil {
			return fail(err)
		}
		_ = unix.Close(s)
		s = sn
		dn, err := dst.openChildDir(d, name)
		if isGone(err) {
			if dn, err = makeDirLike(dst, d, name, s); err == nil {
				var st unix.Stat_t
				keep := -1
				if err = unix.Fstat(s, &st); err == nil {
					keep, err = dupFolder(dn)
				}
				if err != nil {
					_ = unix.Close(dn)
					return fail(err)
				}
				made.fds = append(made.fds, keep)
				made.times = append(made.times, [2]unix.Timespec{st.Atim, st.Mtim})
			}
		}
		if err != nil {
			return fail(err)
		}
		_ = unix.Close(d)
		d = dn
	}
	_ = unix.Close(s)
	return d, made, nil
}

// makeDirLike makes name under parent as a copy of the source folder srcFd:
// owner, mode bits and every extended attribute, and nothing it inherited
// that the source does not have.
func makeDirLike(dst *placementSide, parent int, name string, srcFd int) (int, error) {
	var st unix.Stat_t
	if err := unix.Fstat(srcFd, &st); err != nil {
		return -1, err
	}
	if err := unix.Mkdirat(parent, name, 0o700); err != nil {
		return -1, err
	}
	fd, err := dst.openChildDir(parent, name)
	if err != nil {
		return -1, err
	}
	err = matchXattrs(srcFd, fd)
	if err == nil {
		err = unix.Fchown(fd, int(st.Uid), int(st.Gid))
	}
	if err == nil {
		// After the chown, which clears setgid, and the ACL, which rewrites
		// the mode bits it encodes.
		err = unix.Fchmod(fd, st.Mode&0o7777)
	}
	if err == nil {
		err = unix.Fsync(fd)
	}
	if err == nil {
		err = unix.Fsync(parent)
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// matchXattrs gives dst exactly the extended attributes of src: copied, and
// any the new folder inherited (a default ACL) that src has not removed.
func matchXattrs(src, dst int) error {
	if err := copyXattrs(src, dst); err != nil {
		return err
	}
	want, err := xattrNames(src)
	if err != nil {
		return err
	}
	have, err := xattrNames(dst)
	if err != nil {
		return err
	}
	for name := range have {
		if !want[name] {
			if err := unix.Fremovexattr(dst, name); err != nil && err != unix.ENODATA {
				return fmt.Errorf("remove inherited %s: %w", name, err)
			}
		}
	}
	return nil
}

func xattrNames(fd int) (map[string]bool, error) {
	out := map[string]bool{}
	sz, err := unix.Flistxattr(fd, nil)
	if err == unix.EOPNOTSUPP {
		return out, nil
	}
	if err != nil || sz == 0 {
		return out, err
	}
	buf := make([]byte, sz)
	n, err := unix.Flistxattr(fd, buf)
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(string(buf[:n]), "\x00") {
		if name != "" && !isACLAlias(name) {
			out[name] = true
		}
	}
	return out, nil
}
