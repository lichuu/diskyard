//go:build linux

package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// One run of a rule's mover: reconcile what an earlier run left, then hand
// the scan's eligible files over one at a time, under exclusive access.

// checkOnlyAccess is the least a gate can be: it looks once, with
// CheckExclusiveAccess, and refuses unless nothing at all can reach the
// directories. It takes nothing offline and holds nothing back afterwards, so
// it only ever lets a move run on directories nobody is using (an unmounted
// view, no export, no open handle). The real gate that withdraws access for a
// window and gives it back is separate work.
type checkOnlyAccess struct {
	check func(ctx context.Context, dirs []string) (*AccessReport, error)
	dirs  []string
}

// forDirs is the same gate for one run's branch directories.
func (a checkOnlyAccess) forDirs(dirs []string) exclusiveAccess {
	a.dirs = dirs
	return a
}

func (a checkOnlyAccess) Acquire(ctx context.Context) (func() error, error) {
	dirs := a.dirs
	rep, err := a.check(ctx, dirs)
	if err != nil {
		return nil, fmt.Errorf("cannot tell what else can reach %s, so nothing is moved: %w", strings.Join(dirs, ", "), err)
	}
	if !rep.Exclusive {
		return nil, fmt.Errorf("%w: nothing is moved while something else can reach the branches: %s", ErrPlacementFolderInUse, accessInTheWay(rep))
	}
	return func() error { return nil }, nil
}

// ErrPlacementFolderInUse is the check-only gate's refusal: something can
// still reach the rule's branches, so the run changed nothing.
var ErrPlacementFolderInUse = errors.New("the folder is in use")

// ErrPlacementNothingToMove: a run that would close the folder found no file
// it may move and no earlier handoff to finish, so it closed nothing.
var ErrPlacementNothingToMove = errors.New("nothing to move")

// accessInTheWay names, briefly, what kept a report from being exclusive.
func accessInTheWay(rep *AccessReport) string {
	var out []string
	for _, c := range []struct {
		name string
		cat  *AccessCategory
	}{{"processes", &rep.Processes}, {"mounts", &rep.Mounts}, {"block devices", &rep.Block}, {"Samba", &rep.Samba}, {"NFS", &rep.NFS}} {
		if c.cat.Status == AccessClear {
			continue
		}
		var who []string
		for i, it := range c.cat.Items {
			if i == 3 {
				who = append(who, fmt.Sprintf("and %d more", len(c.cat.Items)-3))
				break
			}
			who = append(who, strings.TrimSpace(strings.Join([]string{it.Kind, it.Command, it.Path, it.MountPoint, it.Client, it.Share, it.Export}, " ")))
		}
		line := c.name + " " + string(c.cat.Status)
		if len(who) > 0 {
			line += " (" + strings.Join(who, "; ") + ")"
		}
		if c.cat.Reason != "" {
			line += ": " + c.cat.Reason
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return "the access check did not say why"
	}
	return strings.Join(out, "; ")
}

// placementBusyNow lists every regular file a process holds open or a loop
// device is backed by.
func placementBusyNow(ctx context.Context) (map[fileKey]string, error) {
	procs, _ := filepath.Glob("/proc/[0-9]*/fd")
	loops, _ := filepath.Glob("/sys/block/loop*/loop/backing_file")
	if len(procs) == 0 {
		return nil, errors.New("cannot list the machine's processes")
	}
	return busyPlacementFiles(ctx, procs, loops)
}

// --- reconciliation ---

// placementReconcile is what reconciliation found and did.
type placementReconcile struct {
	blocked []string
	// deferred: handoffs left for the next run because finishing them would
	// change a name clients can see while they can still reach the folder.
	deferred  []string
	awaiting  []HandoffRecord // verified and retired, recovery kept for parity
	finished  int
	verified  int64
	reclaimed int64
}

// rebase gives a record from before a restart the device numbers its
// filesystems have now. It does so only where the record and the open branch
// carry the same filesystem UUID; inode, size and time still have to match.
func (m *placementMover) rebase(rec HandoffRecord) HandoffRecord {
	for _, s := range m.sides {
		if s.fsid == "" {
			continue
		}
		if s.dir == rec.SrcDirectory && s.fsid == rec.SrcFilesystemID {
			rec.SrcFilesystem, rec.Source.Device = s.dev, s.dev
			if rec.Recovery.Device != 0 {
				rec.Recovery.Device = s.dev
			}
		}
		if s.dir == rec.DstDirectory && s.fsid == rec.DstFilesystemID {
			rec.DstFilesystem = s.dev
			if rec.Staged.Device != 0 {
				rec.Staged.Device = s.dev
			}
		}
	}
	return rec
}

func (m *placementMover) closeSides() {
	for _, s := range m.sides {
		s.close()
	}
}

// A reused device number cannot establish identity after a reboot.
// Only journals without a persistent identity may rely on the number alone.
func (m *placementMover) sideFor(dir string, dev uint64, fsid string) *placementSide {
	for _, s := range m.sides {
		if s.dir == dir && s.dev == dev && (fsid == "" || s.fsid == fsid) {
			return s
		}
	}
	return nil
}

// observe looks at the four files of a handoff, by identity and, where the
// record has one, by SHA-256.
func (m *placementMover) observe(ctx context.Context, rec HandoffRecord, src, dst *placementSide) (HandoffObservation, error) {
	var obs HandoffObservation
	at := func(s *placementSide, id HandoffFileID) (HandoffFileStatus, error) {
		parent, base, err := s.openParent(rec.RelPath)
		if isGone(err) {
			return HandoffFileStatus{}, nil
		}
		if err != nil {
			return HandoffFileStatus{}, err
		}
		defer unix.Close(parent)
		return matchFile(ctx, parent, base, id, rec.SHA256)
	}
	var err error
	if obs.Source, err = at(src, rec.Source); err != nil {
		return obs, err
	}
	if obs.Published, err = at(dst, rec.Staged); err != nil {
		return obs, err
	}
	if obs.Staged, err = matchFile(ctx, dst.staging, rec.OpID, rec.Staged, rec.SHA256); err != nil {
		return obs, err
	}
	recovered := rec.Recovery
	if recovered.Inode == 0 {
		recovered = rec.Source // a rename keeps the inode
	}
	obs.Recovery, err = matchFile(ctx, src.recovery, rec.OpID, recovered, rec.SHA256)
	return obs, err
}

func describeHandoff(rec HandoffRecord, obs HandoffObservation) string {
	word := func(f HandoffFileStatus) string {
		switch {
		case f.Matches:
			return "as recorded"
		case f.Exists:
			return "a different file"
		}
		return "not there"
	}
	return fmt.Sprintf("%s (handoff %s, %s): source %s, staged copy %s, destination %s, recovery copy %s; every copy is kept for review",
		rec.RelPath, rec.OpID, rec.Phase, word(obs.Source), word(obs.Staged), word(obs.Published), word(obs.Recovery))
}

// reconcile walks the journal's unfinished handoffs before any new work. For
// each it looks at the files, asks NextHandoffAction, and does exactly that,
// again until the handoff is finished, waits on parity or is blocked. With
// act false it only looks: what would block is reported and nothing changes.
func (m *placementMover) reconcile(ctx context.Context, act bool) (placementReconcile, error) {
	var out placementReconcile
	for _, c := range m.journal.Corrupt() {
		out.blocked = append(out.blocked, fmt.Sprintf("%s: the journal record %s cannot be used (%s); it is kept for review",
			orNone(c.Path, "an unknown path"), c.File, c.Problem))
	}
	for _, rec := range m.journal.Unfinished() {
		// Copies kept for parity wait on a sync, not on this pass: they are
		// looked at after one (placement_parity.go). Reading them here would
		// hash every file moved since, and a file a client changed since it
		// moved would stop the whole rule.
		if m.parity && rec.Phase == PhaseRetired {
			out.awaiting = append(out.awaiting, rec)
			continue
		}
		if err := m.reconcileOne(ctx, rec, act, &out); err != nil {
			return out, err
		}
	}
	// A crash after a release is recorded and before the record is forgotten
	// leaves a released record, which Unfinished does not list: with its
	// recovery copy still there, or, after the copy went, with nothing but the
	// record. Either way only the private area changes: the exact retired copy
	// goes, then the record. A side whose private area is not open is left
	// alone, since its recovery copy may be on a filesystem not mounted now.
	if act {
		for _, rec := range m.journal.Released() {
			rec = m.rebase(rec)
			if s := m.sideFor(rec.SrcDirectory, rec.SrcFilesystem, rec.SrcFilesystemID); s != nil && s.recovery < 0 {
				continue
			}
			if err := m.reconcileOne(ctx, rec, act, &out); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

// A killed process can leave a visible rename before either directory
// was flushed. Repeat both flushes before recording the rename as durable.
func (s *placementSide) flushObservedRename(rel string, private int) error {
	parent, _, err := s.openParent(rel)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	if err := unix.Fsync(parent); err != nil {
		return err
	}
	return unix.Fsync(private)
}

func (m *placementMover) reconcileOne(ctx context.Context, rec HandoffRecord, act bool, out *placementReconcile) error {
	block := func(why string) { out.blocked = append(out.blocked, why) }
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec = m.rebase(rec)
		src, dst := m.sideFor(rec.SrcDirectory, rec.SrcFilesystem, rec.SrcFilesystemID), m.sideFor(rec.DstDirectory, rec.DstFilesystem, rec.DstFilesystemID)
		if rec.RuleID != m.ruleID || src == nil || dst == nil {
			block(fmt.Sprintf("%s (handoff %s): it was started between %s and %s, which are not this rule's branches on the same filesystems now; every copy is kept for review",
				rec.RelPath, rec.OpID, rec.SrcDirectory, rec.DstDirectory))
			return nil
		}
		obs, err := m.observe(ctx, rec, src, dst)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			block(fmt.Sprintf("%s (handoff %s): its files cannot be read (%v); every copy is kept for review", rec.RelPath, rec.OpID, err))
			return nil
		}
		action := NextHandoffAction(rec, obs)
		if !act {
			switch {
			case action == ActionKeepAndBlock:
				block(describeHandoff(rec, obs))
			case action == ActionVerifyAndRelease && m.parity:
				out.awaiting = append(out.awaiting, rec)
			}
			return nil
		}
		var blocked string
		switch action {
		case ActionDiscardStaging:
			if rec.Phase != PhaseAborted {
				next, err := m.journal.Advance(rec.OpID, PhaseAborted, nil)
				if err != nil {
					return persistErr(rec.RelPath, "is left where it is", err)
				}
				rec = next
			}
			if blocked, err = discardStaging(rec, dst); err == nil && blocked == "" {
				if err = m.journal.Forget(rec.OpID); err != nil {
					return persistErr(rec.RelPath, "is left where it is", err)
				}
				out.finished++
				return nil
			}
		case ActionRecordPublished:
			if err := dst.flushObservedRename(rec.RelPath, dst.staging); err != nil {
				return fmt.Errorf("cannot flush publication of %s: %w", rec.RelPath, err)
			}
			next, err := m.journal.Advance(rec.OpID, PhasePublished, nil)
			if err != nil {
				return persistErr(rec.RelPath, "was published", err)
			}
			rec = next
			continue
		case ActionFinishRetirement:
			if m.shared {
				out.deferred = append(out.deferred, fmt.Sprintf("%s (handoff %s): its copy is published on %s and the original is still on %s; the original is retired by the next move of the rule, when nothing else can reach the folder",
					rec.RelPath, rec.OpID, dst.dir, src.dir))
				return nil
			}
			parent, base, perr := src.openParent(rec.RelPath)
			if perr != nil {
				block(fmt.Sprintf("%s (handoff %s): the folder of the original cannot be opened (%v); every copy is kept for review", rec.RelPath, rec.OpID, perr))
				return nil
			}
			rec, blocked, err = m.retire(ctx, rec, src, dst, parent, base)
			_ = unix.Close(parent)
			if err == nil && blocked == "" {
				continue
			}
		case ActionRecordRetired:
			if err := src.flushObservedRename(rec.RelPath, src.recovery); err != nil {
				return fmt.Errorf("cannot flush retirement of %s: %w", rec.RelPath, err)
			}
			var st unix.Stat_t
			if err := unix.Fstatat(src.recovery, rec.OpID, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				block(fmt.Sprintf("%s (handoff %s): the recovery copy cannot be read again (%v); every copy is kept for review", rec.RelPath, rec.OpID, err))
				return nil
			}
			next, err := m.journal.Advance(rec.OpID, PhaseRetired, func(r *HandoffRecord) {
				r.Recovery = handoffIDOf(&st)
				r.RetiredAt = time.Now().Unix()
			})
			if err != nil {
				return persistErr(rec.RelPath, "was retired", err)
			}
			rec = next
			continue
		case ActionVerifyAndRelease:
			if blocked, err = m.verify(ctx, rec, dst); err == nil && blocked == "" {
				out.verified += rec.Source.Size
				if m.parity {
					out.awaiting = append(out.awaiting, rec)
					return nil
				}
				if blocked, err = m.release(rec, src); err == nil && blocked == "" {
					out.reclaimed += rec.Source.Size
					out.finished++
					return nil
				}
			}
		case ActionNothingLeft:
			if blocked, err = m.dropRecovery(rec, src); err == nil && blocked == "" {
				out.reclaimed += rec.Source.Size
				out.finished++
				return nil
			}
		default:
			block(describeHandoff(rec, obs))
			return nil
		}
		if err != nil {
			return err
		}
		block(blocked)
		return nil
	}
}

// --- a run ---

// placementMoveJob is one run for one saved rule, as the plan bound it.
type placementMoveJob struct {
	RuleID   string
	Revision int64
	Rule     domain.PlacementRule
	// DirInodes pins every branch to the directory approved at activation.
	DirInodes map[string]uint64
	// Filesystems is the UUID of the filesystem each branch is on, as the
	// plan checked it.
	Filesystems map[string]string
	// Parity: SnapRAID covers a branch, so recovery copies are kept.
	Parity     bool
	JournalDir string
	// MinAge: only files unchanged for this long move, except to relieve a
	// fast branch under its reserve (pressure relief). Zero moves every
	// eligible file.
	MinAge time.Duration
}

// placementMoveDeps are what a run needs from the machine.
type placementMoveDeps struct {
	access exclusiveAccess
	probe  placementProbe
	busy   func(context.Context) (map[fileKey]string, error)
	// journal opens the rule's journal; nil opens it in JournalDir.
	journal func(dir string) (*HandoffJournal, error)
	fault   func(point string)
	// free reads the bytes ordinary writers can still use on a branch; nil
	// asks the filesystem.
	free func(s *placementSide) (int64, error)
	// closes: access closes the folder to its clients. The run first checks,
	// without it, that there is something to move, and reports how long the
	// folder was closed.
	closes bool
	// recallSettle bounds the wait for files to close after a recall of
	// NFSv4 delegations; zero is placementRecallSettle.
	recallSettle time.Duration
}

// PlacementMoveReport is what one run did, with each kind of byte apart:
// pending still waits on the source tier; copied was staged and verified;
// verified stands published and checked at its destination; awaiting parity
// keeps its recovery copy until a sync covers it; reclaimed was actually
// given back on the source tier.
type PlacementMoveReport struct {
	Direction           string                    `json:"direction"`
	MovedFiles          int                       `json:"movedFiles"`
	MovedBytes          int64                     `json:"movedBytes"`
	PendingFiles        int                       `json:"pendingFiles"`
	PendingBytes        int64                     `json:"pendingBytes"`
	CopiedBytes         int64                     `json:"copiedBytes"`
	VerifiedBytes       int64                     `json:"verifiedBytes"`
	AwaitingParityFiles int                       `json:"awaitingParityFiles"`
	AwaitingParityBytes int64                     `json:"awaitingParityBytes"`
	ReclaimedBytes      int64                     `json:"reclaimedBytes"`
	ReconciledHandoffs  int                       `json:"reconciledHandoffs"`
	Skipped             []domain.PlacementFinding `json:"skipped"`
	Blocked             []string                  `json:"blocked"`
	// PressureRelief: a fast branch was under its reserve, so files younger
	// than the minimum age moved too, oldest first, until it was back at its
	// recovery target.
	PressureRelief bool `json:"pressureRelief,omitempty"`
	// Stopped says why the run ended before every eligible file was tried.
	Stopped string `json:"stopped,omitempty"`
	// ClosedMs is how long the folder was closed to its clients, for a run
	// that closes it.
	ClosedMs int64 `json:"closedMs,omitempty"`
}

func (r *PlacementMoveReport) String() string {
	s := fmt.Sprintf("moved %d files (%d bytes); pending %d files (%d bytes); copied %d bytes; verified %d bytes; awaiting parity %d files (%d bytes); reclaimed %d bytes",
		r.MovedFiles, r.MovedBytes, r.PendingFiles, r.PendingBytes, r.CopiedBytes, r.VerifiedBytes, r.AwaitingParityFiles, r.AwaitingParityBytes, r.ReclaimedBytes)
	if r.PressureRelief {
		s += "; the fast tier was under its reserve, so newer files moved too, oldest first"
	}
	if r.ReconciledHandoffs > 0 {
		s += fmt.Sprintf("; finished %d earlier handoffs", r.ReconciledHandoffs)
	}
	for _, f := range r.Skipped {
		s += fmt.Sprintf("; skipped %d %s", f.Count, f.Code)
	}
	if len(r.Blocked) > 0 {
		s += fmt.Sprintf("; %d blocked", len(r.Blocked))
	}
	if r.Stopped != "" {
		s += "; stopped: " + r.Stopped
	}
	return s
}

// placementMoveTiers is the tier a rule moves from and the one it moves to.
func placementMoveTiers(rule domain.PlacementRule) (string, string, error) {
	if rule.Secondary == nil {
		return "", "", errors.New("the rule has one tier, so there is nowhere to move files")
	}
	switch rule.Direction {
	case "to_secondary":
		return "primary", "secondary", nil
	case "to_primary":
		return "secondary", "primary", nil
	}
	return "", "", fmt.Errorf("the rule's direction is %q, so it moves no files", rule.Direction)
}

// runPlacementMove runs one rule's mover: it takes exclusive access to every
// branch, reconciles the rule's journal and stops if anything is left
// blocked, scans, and hands each eligible file over, never filling a
// destination past its reserve. Cancelling stops it at the next boundary a
// restart can recover from.
func runPlacementMove(ctx context.Context, job placementMoveJob, deps placementMoveDeps) (rep *PlacementMoveReport, runErr error) {
	rep = &PlacementMoveReport{Direction: job.Rule.Direction, Skipped: []domain.PlacementFinding{}, Blocked: []string{}}
	from, to, err := placementMoveTiers(job.Rule)
	if err != nil {
		return rep, err
	}
	branches, err := placementViewBranches(job.Rule)
	if err != nil {
		return rep, err
	}
	dirs := make([]string, len(branches))
	for i, b := range branches {
		dirs[i] = b.Dir
	}
	if deps.closes {
		// Closing the folder disconnects people: not for nothing.
		some, err := placementWorkWaits(ctx, job, deps, branches, from)
		if err != nil {
			return rep, err
		}
		if !some {
			return rep, ErrPlacementNothingToMove
		}
	}
	access := deps.access
	if byDirs, ok := access.(interface {
		forDirs([]string) exclusiveAccess
	}); ok {
		access = byDirs.forDirs(dirs)
	}
	release, err := access.Acquire(ctx)
	if err != nil {
		return rep, err
	}
	closedAt := time.Now()
	// Giving access back can fail (a view that will not reopen): the run
	// reports it, since a folder left closed is not a finished move.
	defer func() {
		rerr := release()
		if deps.closes {
			rep.ClosedMs = time.Since(closedAt).Milliseconds()
		}
		if rerr != nil {
			failure := fmt.Errorf("access to the folder was not given back: %w", rerr)
			rep.Blocked = append(rep.Blocked, failure.Error())
			runErr = errors.Join(runErr, failure)
		}
	}()

	open := deps.journal
	if open == nil {
		open = OpenHandoffJournal
	}
	journal, err := open(job.JournalDir)
	if err != nil {
		return rep, fmt.Errorf("cannot open the handoff journal of rule %s: %w", job.RuleID, err)
	}
	// A restart finds the branches of an unfinished handoff here, before
	// any server has told it about the rule (placement_recover.go).
	if err := savePlacementRecoveryRule(job); err != nil {
		return rep, fmt.Errorf("cannot record the branches of rule %s for recovery after a crash, so nothing is moved: %w", job.RuleID, err)
	}
	// What this run leaves for review is what the storage problems show.
	var unresolved []string
	defer func() {
		if err := notePlacementUnresolved(job.JournalDir, unresolved); err != nil {
			failure := fmt.Errorf("the list of moves that need review could not be saved: %w", err)
			rep.Blocked = append(rep.Blocked, failure.Error())
			runErr = errors.Join(runErr, failure)
		}
	}()
	m := &placementMover{ruleID: job.RuleID, ruleRev: job.Revision, journal: journal, parity: job.Parity, busy: deps.busy, fault: deps.fault}
	defer m.closeSides()
	for _, b := range branches {
		s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, job.DirInodes[b.Dir], true)
		if err != nil {
			return rep, err
		}
		s.fsid = job.Filesystems[b.Dir]
		if to == "primary" && b.Tier == to {
			// Files come back to the fast tier only down to its recovery
			// target, as the preview says, so new writes still find room.
			s.reserve = max(s.reserve, job.Rule.RecoveryTargetBytes)
		}
		m.sides = append(m.sides, s)
	}

	rr, err := m.reconcile(ctx, true)
	rep.ReconciledHandoffs = rr.finished
	rep.VerifiedBytes += rr.verified
	rep.ReclaimedBytes += rr.reclaimed
	rep.AwaitingParityFiles += len(rr.awaiting)
	for _, a := range rr.awaiting {
		rep.AwaitingParityBytes += a.Source.Size
	}
	rep.Blocked = append(rep.Blocked, rr.blocked...)
	unresolved = append(unresolved, rr.blocked...)
	if err != nil {
		return rep, err
	}
	if len(rep.Blocked) > 0 {
		return rep, fmt.Errorf("%d earlier handoffs need review before any new file moves: %s", len(rep.Blocked), strings.Join(rep.Blocked, "; "))
	}

	busy, err := deps.busy(ctx)
	if err != nil {
		return rep, fmt.Errorf("cannot tell which files are open, so nothing is moved: %w", err)
	}
	preview, cands, err := scanPlacementCandidates(ctx, job.Rule, deps.probe, busy)
	if err != nil {
		return rep, err
	}
	if err := scanBlocks(preview); err != nil {
		return rep, err
	}
	rep.Skipped = append(rep.Skipped, preview.Skipped...)
	for _, c := range cands {
		rep.PendingFiles++
		rep.PendingBytes += c.size
	}
	// Oldest first: what a pressure run moves before it reaches its target,
	// and what a run that fills its destination has moved by then.
	slices.SortStableFunc(cands, func(a, b placementCandidate) int { return cmp.Compare(a.mtime, b.mtime) })
	free := deps.free
	if free == nil {
		free = (*placementSide).freeBytes
	}
	relieving, err := m.pressure(job, from, free)
	if err != nil {
		return rep, err
	}
	rep.PressureRelief = len(relieving) > 0
	newest := time.Now().Add(-job.MinAge).UnixNano()

	full := map[*placementSide]bool{}
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			rep.Stopped = "cancelled before " + c.rel
			return rep, err
		}
		i := slices.IndexFunc(m.sides, func(s *placementSide) bool { return s.dir == c.dir })
		if i < 0 || m.sides[i].tier != from {
			continue
		}
		src := m.sides[i]
		if job.MinAge > 0 && c.mtime > newest {
			// Newer than the minimum age: it moves only while its branch is
			// still short of its recovery target.
			target, under := relieving[src]
			if under {
				n, err := free(src)
				if err != nil {
					return rep, fmt.Errorf("cannot read the free space of %s: %w", src.dir, err)
				}
				if under = n < target; !under {
					delete(relieving, src)
				}
			}
			if !under {
				finding(&rep.Skipped, "too_new", c.rel)
				continue
			}
		}
		var res handoffResult
		for {
			j := slices.IndexFunc(m.sides, func(s *placementSide) bool { return s.tier == to && !full[s] })
			if j < 0 {
				rep.Stopped = fmt.Sprintf("the %s tier has no room left above its reserve", to)
				return rep, nil
			}
			dst := m.sides[j]
			res, err = m.moveOne(ctx, src, dst, c)
			if res.copied {
				rep.CopiedBytes += c.size
			}
			if err != nil {
				if ctx.Err() != nil {
					rep.Stopped = "cancelled during " + c.rel + "; it stays on " + src.dir
				}
				return rep, err
			}
			if res.skip != "destination_full" {
				break
			}
			full[dst] = true
		}
		switch {
		case res.blocked != "":
			rep.Blocked = append(rep.Blocked, res.blocked)
			unresolved = append(unresolved, res.blocked)
			rep.Stopped = "a handoff needs review"
			return rep, fmt.Errorf("the move stopped: %s", res.blocked)
		case res.skip != "":
			finding(&rep.Skipped, res.skip, c.rel)
		case res.retired:
			rep.MovedFiles++
			rep.MovedBytes += c.size
			rep.PendingFiles--
			rep.PendingBytes -= c.size
			rep.VerifiedBytes += c.size
			if m.parity {
				rep.AwaitingParityFiles++
				rep.AwaitingParityBytes += c.size
				continue
			}
			blocked, err := m.release(res.rec, src)
			if err != nil {
				return rep, err
			}
			if blocked != "" {
				rep.Blocked = append(rep.Blocked, blocked)
				unresolved = append(unresolved, blocked)
				rep.Stopped = "a handoff needs review"
				return rep, fmt.Errorf("the move stopped: %s", blocked)
			}
			rep.ReclaimedBytes += c.size
		}
	}
	return rep, nil
}

// pressure lists the fast branches a run relieves, each with the free space
// it relieves them to: a run with a minimum age, moving off the fast tier,
// whose branch has less free than its reserve. It moves newer files, oldest
// first, until the branch has the rule's recovery target free (its reserve
// when the rule sets none). Under parity nothing is reclaimed until a sync,
// so moving newer files would relieve nothing, and none move.
func (m *placementMover) pressure(job placementMoveJob, from string, free func(*placementSide) (int64, error)) (map[*placementSide]int64, error) {
	out := map[*placementSide]int64{}
	if job.MinAge <= 0 || from != "primary" || m.parity {
		return out, nil
	}
	for _, s := range m.sides {
		if s.tier != "primary" {
			continue
		}
		n, err := free(s)
		if err != nil {
			return nil, fmt.Errorf("cannot read the free space of %s: %w", s.dir, err)
		}
		if n < s.reserve {
			out[s] = max(s.reserve, job.Rule.RecoveryTargetBytes)
		}
	}
	return out, nil
}

// scanBlocks is the scan's refusal of a move, or nil.
func scanBlocks(preview *domain.PlacementPreview) error {
	if preview.Complete && len(preview.Blockers) == 0 {
		return nil
	}
	var why []string
	for _, f := range preview.Blockers {
		why = append(why, fmt.Sprintf("%s (%s)", f.Code, strings.Join(f.Examples, ", ")))
	}
	return fmt.Errorf("the scan blocks this move: %s", strings.Join(why, "; "))
}

// placementWorkWaits tells whether a run has anything to do: an earlier
// handoff to finish, or a file on the source tier that is old enough or may
// move to relieve a fast branch under its reserve. It changes nothing, not
// even the private areas, so it runs before the folder closes; the run scans
// again once it has the folder to itself.
//
// When nothing is due but files that would be are open, and the window can
// recall NFSv4 delegations (delegationRecaller), it asks for those on them
// back and looks again: nfsd keeps a delegated file open for a client that
// has closed it, so without the recall a run would find nothing idle and
// never close the folder. A file an application has open stays open, and
// stays busy. The recall writes nothing and fails nothing.
func placementWorkWaits(ctx context.Context, job placementMoveJob, deps placementMoveDeps, branches []placementBranch, from string) (bool, error) {
	open := deps.journal
	if open == nil {
		open = OpenHandoffJournal
	}
	journal, err := open(job.JournalDir)
	if err != nil {
		return false, fmt.Errorf("cannot open the handoff journal of rule %s: %w", job.RuleID, err)
	}
	if !journal.Empty() && !(job.Parity && journal.OnlyRetired()) {
		return true, nil
	}
	busy, err := deps.busy(ctx)
	if err != nil {
		return false, fmt.Errorf("cannot tell which files are open, so nothing is moved: %w", err)
	}
	preview, cands, err := scanPlacementCandidates(ctx, job.Rule, deps.probe, busy)
	if err != nil {
		return false, err
	}
	if err := scanBlocks(preview); err != nil {
		return false, err
	}
	due, err := placementDueFiles(job, deps, branches, from, cands)
	if err != nil || len(due) > 0 {
		return len(due) > 0, err
	}
	rc, ok := deps.access.(delegationRecaller)
	if !ok {
		return false, nil
	}

	// The files that would be due were they not open.
	_, all, err := scanPlacementCandidates(ctx, job.Rule, deps.probe, map[fileKey]string{})
	if err != nil {
		return false, err
	}
	all = slices.DeleteFunc(all, func(c placementCandidate) bool { return busy[fileKey{c.dev, c.ino}] != "open" })
	held, err := placementDueFiles(job, deps, branches, from, all)
	if err != nil || len(held) == 0 {
		return false, err
	}
	files := make([]placementBranchFile, len(held))
	for i, c := range held {
		files[i] = placementBranchFile{c.dir, c.rel}
	}
	if !rc.recallIdle(ctx, files) {
		return false, nil
	}
	// nfsd closes a file once its delegation is back, and mergerfs the
	// branch file a moment later.
	settle := deps.recallSettle
	if settle <= 0 {
		settle = placementRecallSettle
	}
	deadline := time.Now().Add(settle)
	for {
		if busy, err = deps.busy(ctx); err != nil {
			return false, fmt.Errorf("cannot tell which files are open, so nothing is moved: %w", err)
		}
		if !slices.ContainsFunc(held, func(c placementCandidate) bool { return busy[fileKey{c.dev, c.ino}] != "" }) || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(settle / 20):
		}
	}
	preview, cands, err = scanPlacementCandidates(ctx, job.Rule, deps.probe, busy)
	if err != nil {
		return false, err
	}
	if err := scanBlocks(preview); err != nil {
		return false, err
	}
	due, err = placementDueFiles(job, deps, branches, from, cands)
	return len(due) > 0, err
}

// placementRecallSettle bounds how long a run waits, after a recall, for the
// files to be closed.
const placementRecallSettle = 2 * time.Second

// placementBranchFile is a file of the rule's: rel under the branch dir.
type placementBranchFile struct{ dir, rel string }

// delegationRecaller is a window that can ask NFSv4 clients for their
// delegations on files back before it is taken (placement_gate_recall.go).
// It says whether a client was asked.
type delegationRecaller interface {
	recallIdle(ctx context.Context, files []placementBranchFile) bool
}

// placementDueFiles are the candidates a run would move now: on the source
// tier, and old enough or on a fast branch it relieves. It reads only.
func placementDueFiles(job placementMoveJob, deps placementMoveDeps, branches []placementBranch, from string, cands []placementCandidate) ([]placementCandidate, error) {
	onSource := map[string]bool{}
	for _, b := range branches {
		onSource[b.Dir] = b.Tier == from
	}
	newest := time.Now().Add(-job.MinAge).UnixNano()
	var due, young []placementCandidate
	for _, c := range cands {
		switch {
		case !onSource[c.dir]:
		case job.MinAge == 0 || c.mtime <= newest:
			due = append(due, c)
		default:
			young = append(young, c)
		}
	}
	if len(young) == 0 {
		return due, nil
	}
	m := &placementMover{parity: job.Parity}
	defer m.closeSides()
	for _, b := range branches {
		s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, job.DirInodes[b.Dir], false)
		if err != nil {
			return nil, err
		}
		m.sides = append(m.sides, s)
	}
	free := deps.free
	if free == nil {
		free = (*placementSide).freeBytes
	}
	relieving, err := m.pressure(job, from, free)
	if err != nil {
		return nil, err
	}
	for _, c := range young {
		if slices.ContainsFunc(m.sides, func(s *placementSide) bool { _, ok := relieving[s]; return ok && s.dir == c.dir }) {
			due = append(due, c)
		}
	}
	return due, nil
}
