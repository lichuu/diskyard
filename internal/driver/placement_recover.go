//go:build linux

package driver

// What diskyardd does at start about moves a crash or a power cut stopped
// half way: every rule's handoff journal is reconciled with the mover's own
// rules (NextHandoffAction), before any request is served and before a
// maintenance window left behind is given back, so a handoff is finished or
// undone while the folder is still closed where it was closed.
//
// The agent has no database: the saved rules live with the web server. So
// each run of the mover leaves, beside the rule's journal, the rule as the
// plan bound it (rule.json): its branches, their approved directory inodes
// and whether parity covers them. That is what a restart opens the branches
// from, by handle, checked against those inodes and against the filesystem
// each record names, exactly as a run would.
//
// Nothing a client can see changes unless nothing else can reach the
// branches (the check-only access gate): a restart with the view open only
// does what touches the journal and the mover's private area (discarding a
// partial copy, recording a rename the crash did not record, releasing a
// verified recovery copy), and leaves a published handoff whose original is
// still to be retired for the next run. A branch that is not mounted yet,
// or is not its approved directory, is not touched at all.
//
// What is left unresolved, and why, is written beside the journal
// (unresolved.json) and read back by the placement watch, so it shows as a
// storage problem until a run or a later start resolves it; both rewrite it.
// Running this twice does nothing the first run did not: a finished handoff
// is no longer in the journal.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"diskyard/internal/domain"
)

const (
	placementRuleFile       = "rule.json"
	placementUnresolvedFile = "unresolved.json"
)

// placementRecoveryRule is what the agent keeps of a rule beside its
// journal: enough to open its branches again after a restart.
type placementRecoveryRule struct {
	RuleID    string               `json:"ruleId"`
	Revision  int64                `json:"revision"`
	Rule      domain.PlacementRule `json:"rule"`
	DirInodes map[string]uint64    `json:"dirInodes,omitempty"`
	// Filesystems is the UUID each branch's filesystem had.
	Filesystems map[string]string `json:"filesystems,omitempty"`
	Parity      bool              `json:"parity"`
}

// placementUnresolved is the record of handoffs that need review or wait for
// the next run.
type placementUnresolved struct {
	At    string   `json:"at"`
	Lines []string `json:"lines"`
}

// savePlacementRecoveryRule records the run's rule beside its journal,
// durably, before the run starts any handoff.
func savePlacementRecoveryRule(job placementMoveJob) error {
	if job.JournalDir == "" {
		return errors.New("the run has no journal directory")
	}
	return writePlacementState(job.JournalDir, placementRuleFile, placementRecoveryRule{
		RuleID: job.RuleID, Revision: job.Revision, Rule: job.Rule, DirInodes: job.DirInodes, Filesystems: job.Filesystems, Parity: job.Parity,
	})
}

func loadPlacementRecoveryRule(dir string) (placementMoveJob, error) {
	raw, err := os.ReadFile(filepath.Join(dir, placementRuleFile))
	if err != nil {
		return placementMoveJob{}, err
	}
	var r placementRecoveryRule
	if err := json.Unmarshal(raw, &r); err != nil {
		return placementMoveJob{}, fmt.Errorf("%s is damaged: %w", placementRuleFile, err)
	}
	if err := r.Rule.Validate(); err != nil {
		return placementMoveJob{}, fmt.Errorf("%s holds no usable rule: %w", placementRuleFile, err)
	}
	return placementMoveJob{RuleID: r.RuleID, Revision: r.Revision, Rule: r.Rule, DirInodes: r.DirInodes, Filesystems: r.Filesystems, Parity: r.Parity, JournalDir: dir}, nil
}

// notePlacementUnresolved writes the lines that need review beside the
// journal, or removes the note when there are none.
func notePlacementUnresolved(dir string, lines []string) error {
	if dir == "" {
		return nil
	}
	if len(lines) == 0 {
		err := os.Remove(filepath.Join(dir, placementUnresolvedFile))
		if err == nil {
			return syncDir(dir)
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return writePlacementState(dir, placementUnresolvedFile, placementUnresolved{At: time.Now().UTC().Format(time.RFC3339), Lines: lines})
}

// placementUnresolvedLines reads a rule's note: nil when there is none. A
// note that cannot be read says so, since what it held is unknown.
func placementUnresolvedLines(stateDir, ruleID string) []string {
	if stateDir == "" || !placementIDRe.MatchString(ruleID) {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(placementJournalDir(stateDir, ruleID), placementUnresolvedFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var n placementUnresolved
	if err == nil {
		err = json.Unmarshal(raw, &n)
	}
	if err != nil {
		return []string{fmt.Sprintf("the list of interrupted moves that need review cannot be read (%v)", err)}
	}
	return n.Lines
}

// writePlacementState writes one small file in dir so that after a crash it
// is the old file or the new one: a flushed temporary file, renamed, and the
// directory flushed.
func writePlacementState(dir, name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	final := filepath.Join(dir, name)
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(raw, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

// placementRecovery is what a start did about one rule's journal.
type placementRecovery struct {
	RuleID   string
	Finished int
	// Unresolved names every handoff left as it was, and why.
	Unresolved []string
}

// placementRecoverDeps are what recovery needs from the machine.
type placementRecoverDeps struct {
	// check is the check-only gate's look at who else can reach directories.
	check func(ctx context.Context, dirs []string) (*AccessReport, error)
	// fsid is the UUID of the filesystem under a directory now; nil, or an
	// error, leaves records to match by device number alone.
	fsid func(dir string) (string, error)
	// journal opens a rule's journal; nil opens it on disk.
	journal func(dir string) (*HandoffJournal, error)
}

// recoverPlacementHandoffs reconciles every rule's journal under stateDir,
// writes each rule's note, and says what it did.
func recoverPlacementHandoffs(ctx context.Context, stateDir string, deps placementRecoverDeps) []placementRecovery {
	root := filepath.Join(stateDir, placementJournalsDir)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil // no move ever started here
	}
	if err != nil {
		log.Printf("placement moves: cannot list the journals in %s, so moves a crash stopped stay as they are: %v", root, err)
		return nil
	}
	var out []placementRecovery
	for _, e := range entries {
		if !e.IsDir() || !placementIDRe.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		r := recoverPlacementRule(ctx, dir, e.Name(), deps)
		if err := notePlacementUnresolved(dir, r.Unresolved); err != nil {
			log.Printf("placement moves: rule %s: cannot record what needs review: %v", r.RuleID, err)
		}
		out = append(out, r)
	}
	return out
}

func recoverPlacementRule(ctx context.Context, dir, ruleID string, deps placementRecoverDeps) placementRecovery {
	r := placementRecovery{RuleID: ruleID}
	left := func(format string, a ...any) placementRecovery {
		r.Unresolved = append(r.Unresolved, fmt.Sprintf(format, a...))
		return r
	}
	open := deps.journal
	if open == nil {
		open = OpenHandoffJournal
	}
	journal, err := open(dir)
	if err != nil {
		return left("the record of its interrupted moves cannot be read (%v); nothing was changed", err)
	}
	if journal.Empty() {
		return r
	}
	job, err := loadPlacementRecoveryRule(dir)
	if err == nil && job.RuleID != ruleID {
		err = fmt.Errorf("%s names rule %s", placementRuleFile, job.RuleID)
	}
	if err != nil {
		return left("%d interrupted moves wait, but the agent's record of the rule's branches cannot be used (%v); nothing was changed, and the next move of the rule finishes them", journal.Len(), err)
	}
	branches, err := placementViewBranches(job.Rule)
	if err != nil {
		return left("%d interrupted moves wait, but the rule's branches cannot be read (%v); nothing was changed", journal.Len(), err)
	}
	dirs := make([]string, len(branches))
	for i, b := range branches {
		dirs[i] = b.Dir
	}
	// Names clients see change only while nothing else can reach the
	// branches; a check that fails counts as something can.
	shared := true
	if deps.check != nil {
		if rep, err := deps.check(ctx, dirs); err == nil && rep.Exclusive {
			shared = false
		}
	}
	m := &placementMover{ruleID: job.RuleID, ruleRev: job.Revision, journal: journal, parity: job.Parity, shared: shared}
	defer func() {
		for _, s := range m.sides {
			s.close()
		}
	}()
	for _, b := range branches {
		// Without create: a start makes nothing on a branch, least of all
		// on an empty mount point whose filesystem is not mounted yet.
		s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, job.DirInodes[b.Dir], false)
		if err != nil {
			return left("%d interrupted moves wait: %v; nothing was changed, and the next move of the rule finishes them", journal.Len(), err)
		}
		if deps.fsid != nil {
			s.fsid, _ = deps.fsid(b.Dir)
		}
		m.sides = append(m.sides, s)
	}
	rr, err := m.reconcile(ctx, true)
	r.Finished = rr.finished
	r.Unresolved = append(r.Unresolved, rr.blocked...)
	r.Unresolved = append(r.Unresolved, rr.deferred...)
	if err != nil {
		r.Unresolved = append(r.Unresolved, fmt.Sprintf("finishing the interrupted moves stopped (%v); every copy is kept", err))
	}
	return r
}

// recoverPlacementMoves runs at start, before diskyardd serves anything and
// before a maintenance window left behind is given back.
func (h *LinuxHost) recoverPlacementMoves(ctx context.Context) {
	if h.placement.stateDir == "" {
		return
	}
	for _, r := range recoverPlacementHandoffs(ctx, h.placement.stateDir, placementRecoverDeps{
		check: NewAccessObserver().CheckExclusiveAccess,
		fsid:  h.storageEnv(ctx).placementFilesystemID,
	}) {
		if r.Finished > 0 {
			log.Printf("placement moves: rule %s: finished or undone %d moves a restart interrupted", r.RuleID, r.Finished)
		}
		for _, line := range r.Unresolved {
			log.Printf("placement moves: rule %s: left for review: %s", r.RuleID, line)
		}
	}
}
