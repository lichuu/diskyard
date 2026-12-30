//go:build linux

package driver

// Letting recovery copies go on storage SnapRAID covers.
//
// A move onto a SnapRAID data disk keeps the original in recovery storage:
// until a sync has read the new place, a failed disk would take the only
// copy. After a sync diskyardd ran, and before a rule's next move (the sync
// may have been started elsewhere), every kept copy is looked at again and
// goes only on SnapRAID's own word that it holds the moved file:
//
//   - its list of files, from the content file, has the destination at the
//     size, modification time and inode of the file that was moved;
//   - its status, read after that list, says nothing is left to sync and no
//     block is bad. The exit status says nothing here: a sync that was
//     interrupted exits 0 and lists files it has no parity for;
//   - the destination still has the SHA-256 recorded before the original was
//     retired.
//
// A file a client changed or deleted since it moved no longer matches. That
// is ordinary use of the folder, not a fault, so it never holds up the rule.
// Its recovery copy is kept for placementKeepReplaced, in case the change
// was not one anybody meant, and then goes once the array is synced, with
// the changed file covered.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// placementKeepReplaced is how long the recovery copy of a file that was
// changed or deleted at its new place is kept.
const placementKeepReplaced = 7 * 24 * time.Hour

// snapRAIDFile is one file as SnapRAID's content file records it.
type snapRAIDFile struct {
	size, mtime int64
	inode       uint64
}

// snapRAIDCoverage is what a finished sync covers, of the paths asked about.
type snapRAIDCoverage map[string]snapRAIDFile

func (c snapRAIDCoverage) covers(path string, id HandoffFileID) bool {
	f, ok := c[path]
	return ok && f.size == id.Size && f.mtime == id.ModTime && f.inode == id.Inode
}

// snapRAIDLog runs a read-only snapraid command and hands each line of its
// machine-readable log to line. The log goes to stderr and the listing for
// people, which holds file names as they are, is thrown away, so no file
// name can pass for a line of the log.
type snapRAIDLog func(ctx context.Context, command string, line func(string)) error

func runSnapRAIDLog(ctx context.Context, command string, line func(string)) error {
	p := findTool("snapraid")
	if p == "" {
		return errors.New("snapraid is not installed")
	}
	cmd := &toolCmd{Cmd: exec.CommandContext(ctx, p, "--log", ">&2", command)}
	cmd.Env = []string{"LC_ALL=C", "PATH=" + toolPath}
	cmd.WaitDelay = 30 * time.Second
	errOut, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var tail string
	r := bufio.NewReader(errOut)
	for {
		s, err := r.ReadString('\n')
		if s = strings.TrimRight(s, "\r\n"); s != "" {
			line(s)
			tail = s
		}
		if err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("snapraid %s: %w: %s", command, err, tail)
	}
	return nil
}

// readSnapRAIDCoverage asks SnapRAID which of the wanted paths its last sync
// covers. It is an error, and nothing is covered, unless SnapRAID says
// outright that the whole array is synced without a bad block.
func readSnapRAIDCoverage(ctx context.Context, run snapRAIDLog, want map[string]bool) (snapRAIDCoverage, error) {
	disks := map[string]string{}
	cov := snapRAIDCoverage{}
	err := run(ctx, "list", func(s string) {
		f := strings.Split(s, ":")
		switch {
		case f[0] == "data" && len(f) >= 3:
			disks[f[1]] = filepath.Clean(snapRAIDUnescape(strings.Join(f[2:], ":")))
		case f[0] == "file" && len(f) == 7:
			root, ok := disks[f[1]]
			path := filepath.Join(root, snapRAIDUnescape(f[2]))
			if !ok || !want[path] {
				return
			}
			size, err1 := strconv.ParseInt(f[3], 10, 64)
			sec, err2 := strconv.ParseInt(f[4], 10, 64)
			nsec, err3 := strconv.ParseInt(f[5], 10, 64)
			ino, err4 := strconv.ParseUint(f[6], 10, 64)
			if errors.Join(err1, err2, err3, err4) == nil && nsec >= 0 {
				cov[path] = snapRAIDFile{size: size, mtime: sec*int64(time.Second) + nsec, inode: ino}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	// After the list: what it named is covered only if nothing is left now.
	unsynced, bad := "", ""
	err = run(ctx, "status", func(s string) {
		if v, ok := strings.CutPrefix(s, "summary:has_unsynced:"); ok {
			unsynced = v
		}
		if v, ok := strings.CutPrefix(s, "summary:has_bad:"); ok {
			bad, _, _ = strings.Cut(v, ":")
		}
	})
	switch {
	case err != nil:
		return nil, err
	case unsynced == "" || bad == "":
		return nil, errors.New("this version of snapraid does not say whether the array is synced")
	case unsynced != "0":
		return nil, fmt.Errorf("the last sync did not finish: %s blocks have no parity yet", unsynced)
	case bad != "0":
		return nil, fmt.Errorf("SnapRAID knows of %s bad blocks", bad)
	}
	return cov, nil
}

// snapRAIDUnescape undoes the log's escaping of a name.
func snapRAIDUnescape(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\d`, ":", `\n`, "\n", `\r`, "\r").Replace(s)
}

// placementParityRelease is what one look at a rule's kept copies did.
type placementParityRelease struct {
	released int
	bytes    int64
	waiting  int      // not covered yet
	replaced int      // changed or deleted since the move, kept for a while
	review   []string // copies that are not what the record says
}

// placementParityDeps are what the release needs from the machine.
type placementParityDeps struct {
	run snapRAIDLog
	// fsid is the lasting identity of the filesystem under a directory.
	fsid func(dir string) (string, error)
	now  func() time.Time
	// hold reserves the rule, or says why it cannot; nil when the caller is
	// the rule's own operation.
	hold func() (release func(), why string)
}

// releaseCoveredCopies goes through one rule's retired handoffs and removes
// the recovery copies a sync has made unnecessary. It touches only the
// mover's private areas and its journal, so the folder stays open. Any
// doubt, about the array, a branch or a file, keeps the copy.
func releaseCoveredCopies(ctx context.Context, dir string, deps placementParityDeps) (placementParityRelease, error) {
	var out placementParityRelease
	if deps.hold != nil {
		// Most rules keep no copies. Only one may work on the journal of one
		// that does: this, or a move.
		journal, err := ReadHandoffJournal(dir)
		if err != nil {
			return out, err
		}
		if !slices.ContainsFunc(journal.Unfinished(), func(r HandoffRecord) bool { return r.Phase == PhaseRetired }) {
			return out, nil
		}
		release, why := deps.hold()
		if why != "" {
			return out, errors.New(why)
		}
		defer release()
	}
	journal, err := OpenHandoffJournal(dir)
	if err != nil {
		return out, err
	}
	var retired []HandoffRecord
	for _, rec := range journal.Unfinished() {
		if rec.Phase == PhaseRetired {
			retired = append(retired, rec)
		}
	}
	if len(retired) == 0 {
		return out, nil
	}
	out.waiting = len(retired)
	job, err := loadPlacementRecoveryRule(dir)
	if err != nil {
		return out, err
	}
	branches, err := placementViewBranches(job.Rule)
	if err != nil {
		return out, err
	}
	m := &placementMover{ruleID: job.RuleID, ruleRev: job.Revision, journal: journal, parity: true, shared: true}
	defer m.closeSides()
	for _, b := range branches {
		s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, job.DirInodes[b.Dir], false)
		if err != nil {
			return out, err
		}
		m.sides = append(m.sides, s)
		if s.fsid, err = deps.fsid(b.Dir); err != nil {
			return out, err
		}
	}
	want := map[string]bool{}
	for _, rec := range retired {
		want[filepath.Join(rec.DstDirectory, rec.RelPath)] = true
	}
	cov, err := readSnapRAIDCoverage(ctx, deps.run, want)
	if err != nil {
		return out, err
	}
	for _, rec := range retired {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if err := m.releaseCovered(ctx, rec, cov, deps.now(), &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (m *placementMover) releaseCovered(ctx context.Context, rec HandoffRecord, cov snapRAIDCoverage, now time.Time, out *placementParityRelease) error {
	rec = m.rebase(rec)
	src, dst := m.sideFor(rec.SrcDirectory, rec.SrcFilesystem, rec.SrcFilesystemID), m.sideFor(rec.DstDirectory, rec.DstFilesystem, rec.DstFilesystemID)
	review := func(why string) {
		out.waiting--
		out.review = append(out.review, fmt.Sprintf("%s (handoff %s): %s; every copy is kept", rec.RelPath, rec.OpID, why))
	}
	if rec.RuleID != m.ruleID || src == nil || dst == nil {
		review("the filesystems it was moved between are not the ones there now")
		return nil
	}
	path := filepath.Join(rec.DstDirectory, rec.RelPath)
	st, there, err := dst.stat(rec.RelPath)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", path, err)
	}
	if !there || !isHandoffFile(&st, rec.Staged) {
		// Changed or deleted through the folder since it moved.
		settled := !there || cov.covers(path, handoffIDOf(&st))
		if rec.RetiredAt == 0 || !settled || now.Sub(time.Unix(rec.RetiredAt, 0)) < placementKeepReplaced {
			out.waiting--
			out.replaced++
			return nil
		}
	} else {
		if !cov.covers(path, rec.Staged) {
			return nil // not synced yet, or excluded from the array
		}
		why, err := m.verify(ctx, rec, dst)
		if err != nil {
			return err
		}
		if why != "" {
			out.waiting--
			out.review = append(out.review, why)
			return nil
		}
	}
	why, err := m.release(rec, src)
	if err != nil {
		return err
	}
	out.waiting--
	if why != "" {
		out.review = append(out.review, why)
		return nil
	}
	out.released++
	out.bytes += rec.Source.Size
	return nil
}

func (r placementParityRelease) write(w io.Writer) {
	if r.released > 0 {
		_, _ = fmt.Fprintf(w, "  %d moved files are covered by parity: their recovery copies (%d bytes) were removed\n", r.released, r.bytes)
	}
	if r.waiting > 0 {
		_, _ = fmt.Fprintf(w, "  %d moved files are not covered by parity yet, or are excluded from it: their recovery copies are kept\n", r.waiting)
	}
	if r.replaced > 0 {
		_, _ = fmt.Fprintf(w, "  %d files changed or were deleted since they moved: the copies from before are kept for 7 days\n", r.replaced)
	}
	for _, line := range r.review {
		_, _ = fmt.Fprintf(w, "  kept for review: %s\n", line)
	}
}

// releaseCoveredMoves looks at the kept copies of one rule, or of every rule
// when ruleID is empty. It never fails the work it runs after: a copy kept
// too long costs space, and the next sync tries again. hold reserves a rule
// for the caller; nil when the caller's operation holds it already.
func (h *LinuxHost) releaseCoveredMoves(ctx context.Context, ruleID string, w io.Writer, hold func(ruleID string) (func(), string)) {
	if h.placement.stateDir == "" {
		return
	}
	root := filepath.Join(h.placement.stateDir, placementJournalsDir)
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("placement moves: cannot list the journals in %s: %v", root, err)
		}
		return
	}
	env := h.storageEnv(ctx)
	deps := placementParityDeps{run: runSnapRAIDLog, now: time.Now, fsid: env.placementFilesystemID}
	for _, e := range entries {
		if !e.IsDir() || !placementIDRe.MatchString(e.Name()) || (ruleID != "" && e.Name() != ruleID) {
			continue
		}
		if hold != nil {
			deps.hold = func() (func(), string) { return hold(e.Name()) }
		}
		r, err := releaseCoveredCopies(ctx, filepath.Join(root, e.Name()), deps)
		r.write(w)
		if err != nil {
			_, _ = fmt.Fprintf(w, "  recovery copies of moved files are kept: %v\n", err)
		}
	}
}
