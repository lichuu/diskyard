//go:build linux

package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
		return nil, fmt.Errorf("nothing is moved while something else can reach the branches: %s", accessInTheWay(rep))
	}
	return func() error { return nil }, nil
}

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

func (m *placementMover) sideFor(dir string, dev uint64) *placementSide {
	for _, s := range m.sides {
		if s.dir == dir && s.dev == dev {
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
		if m.skipAwaiting && m.parity && rec.Phase == PhaseRetired {
			out.awaiting = append(out.awaiting, rec)
			continue
		}
		if err := m.reconcileOne(ctx, rec, act, &out); err != nil {
			return out, err
		}
	}
	// A crash between recording a release and removing the recovery copy
	// leaves a released record, which Unfinished does not list, and a file
	// named by its operation id in recovery.
	for _, s := range m.sides {
		if s.recovery < 0 || !act {
			continue
		}
		names, err := readDirNames(s.recovery)
		if err != nil {
			return out, fmt.Errorf("cannot list the recovery area of %s: %w", s.dir, err)
		}
		for _, name := range names {
			if rec, ok := m.journal.Get(name); ok && rec.Phase == PhaseReleased && m.sideFor(rec.SrcDirectory, rec.SrcFilesystem) == s {
				if err := m.reconcileOne(ctx, rec, act, &out); err != nil {
					return out, err
				}
			}
		}
	}
	return out, nil
}

func (m *placementMover) reconcileOne(ctx context.Context, rec HandoffRecord, act bool, out *placementReconcile) error {
	block := func(why string) { out.blocked = append(out.blocked, why) }
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		src, dst := m.sideFor(rec.SrcDirectory, rec.SrcFilesystem), m.sideFor(rec.DstDirectory, rec.DstFilesystem)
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
			rec, blocked, err = m.retire(ctx, rec, src, parent, base)
			_ = unix.Close(parent)
			if err == nil && blocked == "" {
				continue
			}
		case ActionRecordRetired:
			var st unix.Stat_t
			if err := unix.Fstatat(src.recovery, rec.OpID, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				block(fmt.Sprintf("%s (handoff %s): the recovery copy cannot be read again (%v); every copy is kept for review", rec.RelPath, rec.OpID, err))
				return nil
			}
			next, err := m.journal.Advance(rec.OpID, PhaseRetired, func(r *HandoffRecord) { r.Recovery = handoffIDOf(&st) })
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

func readDirNames(fd int) ([]string, error) {
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, err
	}
	d := os.NewFile(uintptr(dup), "recovery")
	defer d.Close()
	if _, err := d.Seek(0, 0); err != nil {
		return nil, err
	}
	return d.Readdirnames(-1)
}

// --- a run ---

// placementMoveJob is one run for one saved rule, as the plan bound it.
type placementMoveJob struct {
	RuleID   string
	Revision int64
	Rule     domain.PlacementRule
	// DirInodes pins every branch to the directory approved at activation.
	DirInodes map[string]uint64
	// Parity: SnapRAID covers a branch, so recovery copies are kept.
	Parity     bool
	JournalDir string
}

// placementMoveDeps are what a run needs from the machine.
type placementMoveDeps struct {
	access exclusiveAccess
	probe  placementProbe
	busy   func(context.Context) (map[fileKey]string, error)
	// journal opens the rule's journal; nil opens it in JournalDir.
	journal func(dir string) (*HandoffJournal, error)
	fault   func(point string)
}

// PlacementMoveReport is what one run did, with each kind of byte apart:
// pending still waits on the source tier; copied was staged and verified;
// verified stands published and checked at its destination; awaiting parity
// keeps its recovery copy until a sync covers it; reclaimed was actually
// given back on the source tier.
type PlacementMoveReport struct {
	Direction           string                    `json:"direction"`
	MovedFiles          int                       `json:"movedFiles"`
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
	// Stopped says why the run ended before every eligible file was tried.
	Stopped string `json:"stopped,omitempty"`
}

func (r *PlacementMoveReport) String() string {
	s := fmt.Sprintf("moved %d files; pending %d files (%d bytes); copied %d bytes; verified %d bytes; awaiting parity %d files (%d bytes); reclaimed %d bytes",
		r.MovedFiles, r.PendingFiles, r.PendingBytes, r.CopiedBytes, r.VerifiedBytes, r.AwaitingParityFiles, r.AwaitingParityBytes, r.ReclaimedBytes)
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
func runPlacementMove(ctx context.Context, job placementMoveJob, deps placementMoveDeps) (*PlacementMoveReport, error) {
	rep := &PlacementMoveReport{Direction: job.Rule.Direction, Skipped: []domain.PlacementFinding{}, Blocked: []string{}}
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
	// Giving access back can fail (a view that will not reopen): the run
	// reports it, since a folder left closed is not a finished move.
	defer func() {
		if rerr := release(); rerr != nil {
			rep.Blocked = append(rep.Blocked, "access to the folder was not given back: "+rerr.Error())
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
			rep.Blocked = append(rep.Blocked, "the list of moves that need review could not be saved: "+err.Error())
		}
	}()
	m := &placementMover{ruleID: job.RuleID, ruleRev: job.Revision, journal: journal, parity: job.Parity, busy: deps.busy, fault: deps.fault}
	defer func() {
		for _, s := range m.sides {
			s.close()
		}
	}()
	for _, b := range branches {
		s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, job.DirInodes[b.Dir], true)
		if err != nil {
			return rep, err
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
	if !preview.Complete || len(preview.Blockers) > 0 {
		var why []string
		for _, f := range preview.Blockers {
			why = append(why, fmt.Sprintf("%s (%s)", f.Code, strings.Join(f.Examples, ", ")))
		}
		return rep, fmt.Errorf("the scan blocks this move: %s", strings.Join(why, "; "))
	}
	rep.Skipped = append(rep.Skipped, preview.Skipped...)
	for _, c := range cands {
		rep.PendingFiles++
		rep.PendingBytes += c.size
	}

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
