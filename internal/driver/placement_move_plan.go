//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
)

// kind=placement action=move: a confirmed, single-use plan that runs one
// mover pass for a saved, active rule as a storage operation in diskyardd.
// The plan binds the rule's id and revision and the approved identity of
// every branch; both are read again when the plan is taken and again when
// the step starts, so a rule edited since, or a disk swapped in at the same
// path, refuses the run instead of moving files onto it.

// SavedPlacementRule is a saved rule as the store holds it: the policy, its
// revision and state, and the storage approved at activation.
type SavedPlacementRule struct {
	ID       string
	Revision int64
	State    string
	Rule     domain.PlacementRule
	Approved []domain.ApprovedAssignment
}

// PlacementRuleSource reads one saved rule by id. diskyardd has no database
// of its own: whoever holds the saved rules gives it this. Without one, move
// plans are refused.
type PlacementRuleSource func(ctx context.Context, id string) (SavedPlacementRule, error)

// placementHostState is what a host needs to plan and run moves: where saved
// rules come from, and the private directory unfinished handoffs are
// journaled in.
type placementHostState struct {
	rules    PlacementRuleSource
	stateDir string
	// grants are the moves the server asked this agent to plan, by rule id:
	// the saved rule as the server resolved it, and the window it may hold.
	grants *sync.Map
	// held reports whether an operation of a rule is running.
	held func(ruleID string) bool
}

// placementGrant is one planned move's saved rule and maintenance window.
type placementGrant struct {
	saved    SavedPlacementRule
	target   PlacementGateTarget
	approval PlacementGateApproval
}

// window reports whether the server granted a maintenance window with an
// admin's consent, rather than only the saved rule (an unattended move).
func (g placementGrant) window() bool { return g.approval.DisconnectClients }

// grantPlacementMove remembers what the server resolved for a move request,
// so the plan and the run read the rule the server read. It refuses a request
// that does not carry the saved rule, the window and the admin's consent.
func (h *LinuxHost) grantPlacementMove(req domain.StorageOpRequest) error {
	q := req.Placement
	if q != nil && q.Unattended && !q.DisconnectClients {
		// Nothing is closed and nobody disconnected: the saved rule is all an
		// unattended run needs, and its gate is the check-only one. A window
		// an admin consented to for a planned manual move stays as it was.
		if q.Saved == nil {
			return errors.New("move works on the saved rule as the server recorded it, and this request carries none")
		}
		g, _ := h.placement.grant(q.RuleID)
		g.saved = SavedPlacementRule{ID: q.RuleID, Revision: q.Revision, State: q.Saved.State, Rule: q.Saved.Rule, Approved: q.Saved.ApprovedAssignments}
		h.placement.grants.Store(q.RuleID, g)
		return nil
	}
	if q == nil || q.Saved == nil || q.Window == nil {
		return errors.New("move works on the saved rule and the shares as the server recorded them, and this request carries none")
	}
	var shares []string
	for _, sh := range q.Window.Shares {
		if gateUnder(sh.Path, q.Saved.Rule.ClientPath) {
			shares = append(shares, sh.Name)
		}
	}
	if !q.DisconnectClients {
		what := "no share is at or under it"
		if len(shares) > 0 {
			what = "the clients of " + strings.Join(shares, ", ") + " are disconnected"
		}
		return fmt.Errorf("moving files closes %s for the length of the run (%s). Confirm that before a move is planned", q.Saved.Rule.ClientPath, what)
	}
	at, err := time.Parse(time.RFC3339Nano, q.Window.ApprovedAt)
	_, offset := at.Zone()
	if err != nil || offset <= -24*60*60 || offset >= 24*60*60 || q.Window.ApprovedBy == "" {
		return errors.New("the move's consent does not say who gave it or when")
	}
	g := placementGrant{
		saved: SavedPlacementRule{ID: q.RuleID, Revision: q.Revision, State: q.Saved.State, Rule: q.Saved.Rule, Approved: q.Saved.ApprovedAssignments},
		target: PlacementGateTarget{
			Rule:   PlacementActivationRecord{ID: q.RuleID, State: q.Saved.State, Rule: q.Saved.Rule},
			Config: q.Window.Config, Shares: q.Window.Shares,
		},
		approval: PlacementGateApproval{
			RuleID: q.RuleID, ClientPath: q.Saved.Rule.ClientPath, Shares: shares,
			DisconnectClients: true, StopNFSv3Exports: q.StopNFSv3Exports,
			ApprovedBy: q.Window.ApprovedBy, ApprovedAt: at,
		},
	}
	if q.Unattended {
		// A scheduled run's window is its job's standing consent; it is kept
		// apart from a manual move planned for the same rule, which keeps its
		// own.
		main, _ := h.placement.grant(q.RuleID)
		main.saved = g.saved
		h.placement.grants.Store(q.RuleID, main)
		h.placement.grants.Store(scheduledGrantKey(q.RuleID), g)
		return nil
	}
	h.placement.grants.Store(q.RuleID, g)
	return nil
}

// scheduledGrantKey is where a scheduled run's window is kept; rule ids
// never contain "#".
func scheduledGrantKey(ruleID string) string { return ruleID + "#scheduled" }

func (s placementHostState) grant(ruleID string) (placementGrant, bool) {
	if s.grants == nil {
		return placementGrant{}, false
	}
	v, ok := s.grants.Load(ruleID)
	if !ok {
		return placementGrant{}, false
	}
	return v.(placementGrant), true
}

// UsePlacementRules gives the host the saved placement rules. Call it once,
// before the host serves requests.
func (h *LinuxHost) UsePlacementRules(src PlacementRuleSource) { h.placement.rules = src }

func (h *LinuxHost) storageEnv(ctx context.Context) linuxStorageEnv {
	return linuxStorageEnv{ctx: ctx, placement: h.placement, stateDir: h.placement.stateDir}
}

const (
	placementStateActive = "active"
	// placementMoveOp is the step that runs one mover pass; its Text is the
	// placementMoveSpec the plan bound, as JSON.
	placementMoveOp = "placementmove"
	// placementJournalsDir holds one journal directory per rule, under the
	// agent's state directory.
	placementJournalsDir = "placement-handoffs"
)

// placementMoveEnv is what planning a move needs beyond activation's reading
// of the storage under a directory.
type placementMoveEnv interface {
	placementActivateEnv
	savedPlacementRule(id string) (SavedPlacementRule, error)
	placementJournalDir(ruleID string) (string, error)
	// placementSnapRAIDConf is /etc/snapraid.conf, "" when there is none.
	placementSnapRAIDConf() (string, error)
	// placementBlockedHandoffs looks at the rule's unfinished handoffs
	// without changing anything and says which would block new work.
	placementBlockedHandoffs(job placementMoveJob) (blocked []string, awaitingParity int, err error)
}

func (e linuxStorageEnv) savedPlacementRule(id string) (SavedPlacementRule, error) {
	if e.placement.rules == nil {
		if g, ok := e.placement.grant(id); ok {
			return g.saved, nil
		}
		return SavedPlacementRule{}, errors.New("this agent cannot read saved placement rules, so it cannot move files for one")
	}
	return e.placement.rules(e.ctx, id)
}

func (e linuxStorageEnv) placementJournalDir(ruleID string) (string, error) {
	if e.placement.stateDir == "" {
		return "", errors.New("this agent keeps no state directory, so a move it started could not be finished or undone after a crash; nothing is moved")
	}
	if !placementIDRe.MatchString(ruleID) {
		return "", fmt.Errorf("rule id %q cannot name a journal", ruleID)
	}
	return filepath.Join(e.placement.stateDir, placementJournalsDir, ruleID), nil
}

func (e linuxStorageEnv) placementSnapRAIDConf() (string, error) {
	raw, err := os.ReadFile(snapRAIDConfPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(raw), err
}

func (e linuxStorageEnv) placementBlockedHandoffs(job placementMoveJob) ([]string, int, error) {
	if _, err := os.Stat(job.JournalDir); errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil // no run ever started: nothing to reconcile
	}
	if e.placement.held != nil && e.placement.held(job.RuleID) {
		// The files change under the records while a move runs. The plan is
		// made again when it is confirmed, which waits for that move.
		return nil, 0, nil
	}
	journal, err := ReadHandoffJournal(job.JournalDir)
	if err != nil {
		return nil, 0, err
	}
	if len(journal.Unfinished()) == 0 && len(journal.Corrupt()) == 0 {
		return nil, 0, nil
	}
	branches, err := placementViewBranches(job.Rule)
	if err != nil {
		return nil, 0, err
	}
	m := &placementMover{ruleID: job.RuleID, ruleRev: job.Revision, journal: journal, parity: job.Parity}
	defer func() {
		for _, s := range m.sides {
			s.close()
		}
	}()
	for _, b := range branches {
		s, err := openPlacementSide(b.Dir, b.Tier, b.Reserve, job.DirInodes[b.Dir], false)
		if err != nil {
			return nil, 0, err
		}
		s.fsid = job.Filesystems[b.Dir]
		m.sides = append(m.sides, s)
	}
	rr, err := m.reconcile(e.ctx, false)
	return rr.blocked, len(rr.awaiting), err
}

// placementMoveSpec is what a move plan binds: the rule at one revision, the
// approved identity of every branch, whether parity keeps recovery copies,
// and the storage the operation reserves.
type placementMoveSpec struct {
	RuleID    string                `json:"ruleId"`
	Revision  int64                 `json:"revision"`
	Direction string                `json:"direction"`
	Branches  []placementMoveBranch `json:"branches"`
	Parity    bool                  `json:"parity"`
	Pools     []string              `json:"pools,omitempty"`
	Devices   []string              `json:"devices,omitempty"`
	// Unattended: the run closes nothing and disconnects nobody; it goes
	// ahead only if nothing else can reach the branches, and is otherwise
	// skipped. MinAgeHours limits it to files unchanged that long, except
	// to relieve a fast branch under its reserve.
	Unattended  bool `json:"unattended,omitempty"`
	MinAgeHours int  `json:"minAgeHours,omitempty"`
	// CloseFolder: an unattended run whose job carries a person's standing
	// consent closes the folder through the window, as a manual move does,
	// once it has seen there is something to move.
	CloseFolder bool `json:"closeFolder,omitempty"`
}

type placementMoveBranch struct {
	Tier       string `json:"tier"`
	Dir        string `json:"dir"`
	Filesystem string `json:"filesystem"`
	DirInode   uint64 `json:"dirInode"`
	Reserve    int64  `json:"reserveBytes"`
}

// checkPlacementMove reads the saved rule and the storage under each of its
// branches, and returns what a move plan binds, or in plain words why the
// rule cannot move files now.
func checkPlacementMove(env placementMoveEnv, ruleID string, revision int64) (SavedPlacementRule, placementMoveSpec, error) {
	var spec placementMoveSpec
	saved, err := env.savedPlacementRule(ruleID)
	if err != nil {
		return saved, spec, err
	}
	switch {
	case saved.ID != ruleID:
		return saved, spec, fmt.Errorf("asked for rule %s, read rule %s", ruleID, saved.ID)
	case saved.Revision != revision:
		return saved, spec, fmt.Errorf("rule %s is at revision %d now, not %d: read it again and plan again", ruleID, saved.Revision, revision)
	case saved.State != placementStateActive:
		return saved, spec, fmt.Errorf("rule %s is %s: only an active rule moves files", ruleID, saved.State)
	}
	if err := saved.Rule.Validate(); err != nil {
		return saved, spec, err
	}
	from, _, err := placementMoveTiers(saved.Rule)
	if err != nil {
		return saved, spec, err
	}
	branches, err := placementViewBranches(saved.Rule)
	if err != nil {
		return saved, spec, err
	}
	conf, confErr := env.placementSnapRAIDConf()
	spec = placementMoveSpec{RuleID: saved.ID, Revision: saved.Revision, Direction: saved.Rule.Direction}
	var covered, uncovered string // a source branch under SnapRAID, a destination that is not
	for _, b := range branches {
		i := slices.IndexFunc(saved.Approved, func(a domain.ApprovedAssignment) bool { return a.DirPath == b.Dir })
		if i < 0 {
			return saved, spec, fmt.Errorf("rule %s has no approved storage recorded for its %s branch %s: activate it again", ruleID, b.Tier, b.Dir)
		}
		approved := saved.Approved[i]
		obs, err := env.observePlacementDir(b.Dir)
		if err != nil {
			return saved, spec, fmt.Errorf("the %s branch %s: cannot read the storage under it: %w", b.Tier, b.Dir, err)
		}
		if v := domain.CompareAssignment(approved, obs); v.Kind != domain.VerdictSame {
			return saved, spec, fmt.Errorf("the %s branch %s is not its approved storage (%s): %s", b.Tier, b.Dir, v.Kind, v.Reason)
		}
		spec.Branches = append(spec.Branches, placementMoveBranch{
			Tier: b.Tier, Dir: b.Dir, Filesystem: orNone(approved.FSUUID, approved.DatasetID), DirInode: approved.DirInode, Reserve: b.Reserve,
		})
		if key := placementPoolKey(approved); key != "" && !slices.Contains(spec.Pools, key) {
			spec.Pools = append(spec.Pools, key)
		}
		for _, d := range placementDevices(approved) {
			if !slices.Contains(spec.Devices, d) {
				spec.Devices = append(spec.Devices, d)
			}
		}
		// A recovery copy is released only on an answer: unreadable SnapRAID
		// settings count as parity.
		if confErr != nil || placementUnderSnapRAID(conf, b.Dir) {
			spec.Parity = true
		}
		if confErr == nil {
			switch under := placementUnderSnapRAID(conf, b.Dir); {
			case b.Tier == from && under:
				covered = b.Dir
			case b.Tier != from && !under:
				uncovered = b.Dir
			}
		}
	}
	if covered != "" && uncovered != "" {
		return saved, spec, fmt.Errorf("SnapRAID protects %s but not %s: files moved there would lose their parity protection, so this rule cannot move files in this direction", covered, uncovered)
	}
	if spec.Parity && !slices.Contains(spec.Pools, "array") {
		spec.Pools = append(spec.Pools, "array")
	}
	return saved, spec, nil
}

// placementPoolKey is the reservation key other storage operations use for
// the pool a branch is on; a plain disk has none, only its device.
func placementPoolKey(a domain.ApprovedAssignment) string {
	switch a.PoolKind {
	case "zfs", "btrfs", "mdadm", "lvm":
		if a.PoolName != "" {
			return a.PoolKind + ":" + a.PoolName
		}
	}
	return ""
}

func placementDevices(a domain.ApprovedAssignment) []string {
	var out []string
	for _, m := range a.Members {
		if m.DevicePath != "" && !m.Absent {
			out = append(out, m.DevicePath)
		}
	}
	if len(out) == 0 && strings.HasPrefix(a.MountSource, "/dev/") {
		out = append(out, a.MountSource)
	}
	return out
}

// placementUnderSnapRAID reports whether a SnapRAID data disk holds dir.
func placementUnderSnapRAID(conf, dir string) bool {
	for _, d := range parseSnapRAIDConf(conf).Data {
		p := filepath.Clean(d.Path)
		if dir == p || strings.HasPrefix(dir, strings.TrimSuffix(p, "/")+"/") {
			return true
		}
	}
	return false
}

func (spec placementMoveSpec) job(saved SavedPlacementRule, journalDir string) placementMoveJob {
	inodes, filesystems := map[string]uint64{}, map[string]string{}
	for _, b := range spec.Branches {
		inodes[b.Dir], filesystems[b.Dir] = b.DirInode, b.Filesystem
	}
	return placementMoveJob{RuleID: saved.ID, Revision: saved.Revision, Rule: saved.Rule, DirInodes: inodes, Filesystems: filesystems, Parity: spec.Parity, JournalDir: journalDir,
		MinAge: time.Duration(spec.MinAgeHours) * time.Hour}
}

// movePlacement plans one mover pass for a saved, active rule whose branches
// are still their approved storage and whose earlier handoffs left nothing
// blocked.
func (b *planBuilder) movePlacement() error {
	q := b.req.Placement
	env, ok := b.env.(placementMoveEnv)
	if !ok {
		return errors.New("this machine cannot read saved placement rules and the storage under them, so it cannot move files")
	}
	saved, spec, err := checkPlacementMove(env, q.RuleID, q.Revision)
	if err != nil {
		return err
	}
	journalDir, err := env.placementJournalDir(saved.ID)
	if err != nil {
		return err
	}
	blocked, awaiting, err := env.placementBlockedHandoffs(spec.job(saved, journalDir))
	if err != nil {
		return fmt.Errorf("cannot read what earlier moves of rule %s left: %w", saved.ID, err)
	}
	if len(blocked) > 0 {
		return fmt.Errorf("rule %s has %d handoffs that need review before any new file moves: %s", saved.ID, len(blocked), strings.Join(blocked, "; "))
	}
	from, to, _ := placementMoveTiers(saved.Rule)
	spec.Unattended, spec.MinAgeHours = q.Unattended, q.MinAgeHours
	spec.CloseFolder = q.Unattended && q.DisconnectClients
	text, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	b.plan.Summary = fmt.Sprintf("Move finished files in %s from %s to %s storage", saved.Rule.ClientPath, tierWord(from), tierWord(to))
	b.op(domain.StorageStep{Description: b.plan.Summary, Op: placementMoveOp, File: saved.ID, Text: string(text)})
	if spec.Unattended && spec.MinAgeHours > 0 {
		b.warn("Only files unchanged for %d hours move, unless the fast tier is under its reserve: then the oldest move first until it is back at its recovery target.", spec.MinAgeHours)
	}
	switch {
	case spec.Unattended && !spec.CloseFolder:
		b.warn("Nothing is closed and nobody is disconnected: the run goes ahead only while nothing at all can reach the folder's branches, and otherwise is skipped without changing anything.")
	case spec.CloseFolder:
		b.warn("The folder is closed only if there is something to move. Then new opens fail, files already open are given two minutes to finish, and the shares at or under it are withdrawn and their clients disconnected. Nothing is killed; if something stays open the run changes nothing, puts everything back and is skipped.")
	default:
		b.warn("The folder is closed for the length of the run: new opens fail, files already open are given two minutes to finish, then the shares at or under it are withdrawn and their clients disconnected. Nothing is killed; if something stays open the run changes nothing and puts everything back.")
	}
	b.warn("Each file is copied to the %s tier, verified, published without replacing anything, and only then is the original retired.", to)
	if spec.Parity {
		b.warn("SnapRAID covers a branch of this rule: every original is kept in recovery storage on its own disk until a sync covers its new place, so the space comes back after the next sync.")
	}
	if awaiting > 0 {
		b.warn("%d earlier handoffs still keep their recovery copies until a SnapRAID sync covers them.", awaiting)
	}
	dirs := make([]string, 0, len(spec.Branches))
	for _, br := range spec.Branches {
		dirs = append(dirs, br.Dir)
	}
	pools, err := env.placementPools(dirs, saved.Rule.ClientPath, placementFSNamePrefix+saved.ID)
	if err != nil {
		return err
	}
	for _, w := range placementPoolWarnings(pools, false, spec.Unattended && !spec.CloseFolder) {
		b.warn("%s", w)
	}
	b.plan.ConfirmPhrase = "move " + saved.Rule.ClientPath
	return nil
}

// tierWord is how people say a tier: fast for primary, slow for secondary.
func tierWord(tier string) string {
	if tier == "secondary" {
		return "slow"
	}
	return "fast"
}

// planReservation is the storage a plan reserves beyond its request: for a
// placement move, every pool and device both tiers are on; for a change of a
// mergerfs pool, its folder, since a rule's view is one too.
func planReservation(plan domain.StoragePlan) (pools, devices []string) {
	if plan.Kind == "mergerfs" {
		for _, mp := range plan.Mountpoints {
			pools = append(pools, domain.PlacementFolderKey(mp))
		}
	}
	for _, st := range plan.Steps {
		if st.Op == "branches" && plan.Kind != "placement" {
			if key := domain.PlacementFolderKey(st.File); !slices.Contains(pools, key) {
				pools = append(pools, key)
			}
			continue
		}
		if st.Op != placementMoveOp {
			continue
		}
		var spec placementMoveSpec
		if json.Unmarshal([]byte(st.Text), &spec) != nil {
			continue
		}
		pools = append(pools, spec.Pools...)
		devices = append(devices, spec.Devices...)
	}
	return pools, devices
}

// runPlacementMoveStep runs the step a confirmed move plan carries, in
// diskyardd: the rule and its storage are checked once more against what the
// plan bound, then one mover pass runs and its report goes to the log.
func (h *LinuxHost) runPlacementMoveStep(ctx context.Context, step domain.StorageStep, log io.Writer) error {
	_, _ = fmt.Fprintf(log, "→ %s\n", step.Description)
	var want placementMoveSpec
	if err := json.Unmarshal([]byte(step.Text), &want); err != nil {
		return fmt.Errorf("the move step cannot be read: %w", err)
	}
	env := h.storageEnv(ctx)
	saved, spec, err := checkPlacementMove(env, want.RuleID, want.Revision)
	if err != nil {
		return fmt.Errorf("nothing was moved: %w", err)
	}
	// How the run may reach the folder is the plan's own; the rest is read
	// again from the machine.
	spec.Unattended, spec.MinAgeHours, spec.CloseFolder = want.Unattended, want.MinAgeHours, want.CloseFolder
	if !reflect.DeepEqual(spec, want) {
		return errors.New("nothing was moved: the rule's storage changed since this plan was made; plan it again")
	}
	journalDir, err := env.placementJournalDir(saved.ID)
	if err != nil {
		return err
	}
	if spec.Parity {
		// A sync run outside Diskyard may have covered earlier moves.
		h.releaseCoveredMoves(ctx, saved.ID, log, nil)
	}
	rep, err := runPlacementMove(ctx, spec.job(saved, journalDir), placementMoveDeps{
		access: h.placementMoveAccess(saved.ID, spec.Unattended, spec.CloseFolder),
		closes: spec.CloseFolder,
		probe:  func(path string, fd int) (string, int64, error) { return placementMount(ctx, path, fd) },
		busy:   placementBusyNow,
	})
	return reportPlacementMove(log, spec.Unattended, rep, err)
}

// placementMoveAccess is the gate a run takes. The folder is closed for the
// run through the real window when the server granted one with a person's
// consent: for a manual move, the consent given for it; for a scheduled run
// that closes the folder, its job's standing consent, kept apart. Without
// such a window the run only goes ahead when nothing at all can reach the
// branches.
func (h *LinuxHost) placementMoveAccess(ruleID string, unattended, closeFolder bool) exclusiveAccess {
	key := ruleID
	if unattended {
		key = scheduledGrantKey(ruleID)
	}
	if g, ok := h.placement.grant(key); ok && g.window() && (!unattended || closeFolder) {
		return h.placementWindow(g.target, g.approval)
	}
	return checkOnlyAccess{check: NewAccessObserver().CheckExclusiveAccess}
}

// reportPlacementMove writes a run's outcome to the step's log, its last
// line starting "Result: ", after the report as JSON on a line starting
// "Report: ". An unattended run that found the folder in use
// changed nothing and is skipped, not failed: it tries again next time.
func reportPlacementMove(log io.Writer, unattended bool, rep *PlacementMoveReport, err error) error {
	if unattended && errors.Is(err, ErrPlacementFolderInUse) {
		_, _ = fmt.Fprintf(log, "Result: skipped, folder in use: %s\n", strings.TrimPrefix(err.Error(), ErrPlacementFolderInUse.Error()+": "))
		return nil
	}
	if unattended && errors.Is(err, ErrPlacementNothingToMove) {
		_, _ = fmt.Fprintln(log, "Result: nothing to move; the folder was not closed")
		return nil
	}
	// A window that gave up waiting for an open file and put everything
	// back changed nothing: a scheduled run is skipped and tries next time.
	var refused *PlacementGateRefusal
	if unattended && errors.As(err, &refused) && refused.Busy && refused.RestoreErr == nil {
		_, _ = fmt.Fprintf(log, "Result: skipped, a file was still open: %s\n", refused.Error())
		return nil
	}
	for _, b := range rep.Blocked {
		_, _ = fmt.Fprintf(log, "  kept for review: %s\n", b)
	}
	// The report as data, for a job that counts what its runs moved.
	if raw, jerr := json.Marshal(rep); jerr == nil {
		_, _ = fmt.Fprintf(log, "Report: %s\n", raw)
	}
	_, _ = fmt.Fprintf(log, "Result: %s\n", rep)
	return err
}
