package driver

// Operating an active placement rule without moving a file: draining it (new
// files go to one tier only) and detaching it (the view goes away and the
// folder is served straight from the one location that holds its files).
// Pause and resume change only the saved rule's state and are never planned.
//
// Both plans start from the saved rule as the server recorded it and check it
// against the machine before anything else: the view of exactly this rule is
// mounted at the client path, /etc/fstab holds exactly the line it was
// mounted from, its control file serves exactly the recorded branches in the
// recorded modes, and every branch is still the storage its activation
// approved. Anything else is refused in plain words; nothing is fixed quietly.
//
// What detach leaves at the client path. Before activation the client path
// was an empty folder and every file reached through the view lives in a
// branch directory. Taking the view away would show that empty folder and
// hide every file, which "Preserve access to all existing files. Reject a
// policy change that would hide one." forbids. So detach does not leave an
// empty folder: it mounts the one branch directory that holds the files at
// the client path (a bind mount written into /etc/fstab in place of the
// view's line), and verifies afterwards that the client path is that
// directory. Clients keep the same path and see the same files.
//
// A bind mount shows one directory. Detach is therefore refused whenever
// anything at all (a file, a folder, a link) is on any other branch: those
// names would no longer be visible at the client path. The refusal names
// them. There is no option to detach anyway and leave the folder split: the
// specification rejects any policy change that would hide a file, and the
// files on the other branch would be hidden, so the only way on is to drain
// the rule to the tier that stays and empty the other one first.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// placementOperateEnv is what draining and detaching need beyond activation:
// the view's own report of its branches, a read-only look at what a branch
// directory holds, and the agent's handoff journal for the rule.
type placementOperateEnv interface {
	placementActivateEnv
	// placementLiveBranches is what the control file of the view mounted at
	// clientPath reports: its branches as mergerfs prints them.
	placementLiveBranches(clientPath string) ([]string, error)
	// placementDirContents walks one branch directory without following a
	// link or crossing into another mount, and changes nothing.
	placementDirContents(dir string) placementContents
	// placementHandoffs lists the rule's handoffs the journal has not seen
	// finished, and its records that cannot be read.
	placementHandoffs(ruleID string) ([]HandoffRecord, []CorruptHandoff, error)
}

// placementContents is what a read-only walk found under one directory.
type placementContents struct {
	Entries  int      // every name under the directory, folders included
	Files    int      // regular files among them
	Bytes    int64    // their size
	Examples []string // up to placementExamples relative paths, files and other non-folders first
	Problem  string   // why the walk could not finish; "" when it did
}

const placementExamples = 10

// describe says what a branch still holds, naming up to ten entries.
func (c placementContents) describe() string {
	what := fmt.Sprintf("%d files (%s)", c.Files, sizeText(c.Bytes))
	if other := c.Entries - c.Files; other > 0 {
		what += fmt.Sprintf(" and %d other entries", other)
	}
	if len(c.Examples) > 0 {
		what += ": " + strings.Join(c.Examples, ", ")
		if c.Entries > len(c.Examples) {
			what += fmt.Sprintf(" and %d more", c.Entries-len(c.Examples))
		}
	}
	return what
}

func sizeText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// operatedPlacement is a saved rule whose live view was found exactly as
// recorded.
type operatedPlacement struct {
	saved domain.SavedPlacement
	id    string
	view  placementView // the view as it is mounted now, in the recorded state
	env   placementOperateEnv
}

// operatedPlacement checks the saved rule a drain or detach works on against
// the machine and returns the view it found.
func (b *planBuilder) operatedPlacement() (operatedPlacement, error) {
	q := b.req.Placement
	if q == nil || q.Saved == nil {
		return operatedPlacement{}, fmt.Errorf("%s works on the saved rule as the server recorded it, and this request carries none", b.req.Action)
	}
	op := operatedPlacement{saved: *q.Saved, id: q.RuleID}
	switch op.saved.State {
	case "active", "paused", "draining":
	default:
		return op, fmt.Errorf("rule %s is recorded %s: it has no view to %s", op.id, orNone(op.saved.State, "in no state"), b.req.Action)
	}
	if op.saved.State == "draining" && op.saved.KeepTier != "primary" && op.saved.KeepTier != "secondary" {
		return op, fmt.Errorf("rule %s is recorded draining without the tier it keeps, so its view cannot be checked", op.id)
	}
	rule := op.saved.Rule
	if err := rule.Validate(); err != nil {
		return op, err
	}
	env, ok := b.env.(placementActivateEnv)
	if !ok {
		return op, errors.New("this machine cannot read the storage under a directory, so a placement view cannot be checked before it is changed")
	}
	view, err := placementViewFor(rule, op.id, env.placementMergerFSVersion(), env.placementMountTable())
	if err != nil {
		return op, err
	}
	if op.saved.State == "draining" {
		view = placementDrainView(view, op.saved.KeepTier)
	}
	op.view = view

	// The view of exactly this rule is mounted at the client path.
	m := placementMountRow(env.placementMountTable(), view.ClientPath)
	switch {
	case m == nil:
		return op, fmt.Errorf("rule %s is recorded %s but no view is mounted at %s: bring the view back before changing it", op.id, op.saved.State, view.ClientPath)
	case m.fsType != "fuse.mergerfs" && m.fsType != "mergerfs":
		return op, fmt.Errorf("%s is mounted as %s, not as the view of rule %s", view.ClientPath, m.fsType, op.id)
	case m.source != view.Name:
		return op, fmt.Errorf("the mount at %s names itself %s, not %s", view.ClientPath, m.source, view.Name)
	}
	// /etc/fstab mounts it from exactly the line the rule's view is made of.
	if !hasLine(b.env.ReadFile(fstabPath), view.fstabLine()) {
		have := fstabLine(b.env.ReadFile(fstabPath), view.ClientPath)
		return op, fmt.Errorf("/etc/fstab does not mount %s the way rule %s is recorded (%s); found: %s", view.ClientPath, op.id, op.saved.State, orNone(have, "no line for it"))
	}

	oenv, ok := b.env.(placementOperateEnv)
	if !ok {
		return op, errors.New("this machine cannot read what a placement view serves, so it cannot be changed safely")
	}
	op.env = oenv
	live, err := oenv.placementLiveBranches(view.ClientPath)
	if err := placementViewBranchesProblem(view.ClientPath, view.branchModes(), live, err); err != nil {
		return op, err
	}
	// Every branch is still the storage its activation approved: a disk
	// swapped in at the same path would make "empty" and "holds the files"
	// statements about the wrong disk.
	for _, br := range view.Branches {
		i := slices.IndexFunc(op.saved.ApprovedAssignments, func(a domain.ApprovedAssignment) bool { return a.DirPath == br.Dir })
		if i < 0 {
			return op, fmt.Errorf("rule %s has no approved storage recorded for its %s branch %s", op.id, br.Tier, br.Dir)
		}
		obs, err := oenv.observePlacementDir(br.Dir)
		if err != nil {
			return op, fmt.Errorf("the %s branch %s: cannot read the storage under it: %w", br.Tier, br.Dir, err)
		}
		if v := domain.CompareAssignment(op.saved.ApprovedAssignments[i], obs); v.Kind != domain.VerdictSame {
			return op, fmt.Errorf("the %s branch %s is not the approved storage (%s): %s", br.Tier, br.Dir, v.Kind, v.Reason)
		}
	}
	return op, nil
}

// placementDrainView is the view with every branch outside keepTier tagged
// NC: new files and folders can only be made on the kept tier, and the files
// already on the departing tier stay readable and editable where they are.
func placementDrainView(v placementView, keepTier string) placementView {
	v.Branches = slices.Clone(v.Branches)
	for i := range v.Branches {
		v.Branches[i].NoCreate = v.Branches[i].Tier != keepTier
	}
	v.BranchSpec = v.branchSpec()
	return v
}

// hasLine reports whether text holds line as a whole line.
func hasLine(text, line string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == strings.TrimSpace(line) {
			return true
		}
	}
	return false
}

// --- drain ---

// drainPlacement builds the plan that sends every new file of a rule to the
// kept tier: the view's fstab line and its running branches are rewritten
// with the departing tier tagged NC, then the view must report exactly that.
// It moves nothing; it says what is still on the departing tier.
func (b *planBuilder) drainPlacement() error {
	op, err := b.operatedPlacement()
	if err != nil {
		return err
	}
	keep := b.req.Placement.KeepTier
	switch {
	case op.saved.State == "draining":
		return fmt.Errorf("rule %s is already draining to its %s tier", op.id, op.saved.KeepTier)
	case op.saved.Rule.Secondary == nil:
		return fmt.Errorf("rule %s has one tier, so there is nothing to drain", op.id)
	}
	from := op.view
	to := placementDrainView(from, keep)

	b.plan.Summary = fmt.Sprintf("Send every new file in %s to the %s tier; nothing is moved", from.ClientPath, keep)
	b.op(domain.StorageStep{Description: "Mount " + from.ClientPath + " at boot with only the " + keep + " tier taking new files", Op: "replace", File: fstabPath, Text: from.fstabLine(), NewText: to.fstabLine()})
	if b.env.Systemd() {
		b.run("Have systemd read /etc/fstab again", "systemctl", "daemon-reload")
	}
	b.op(domain.StorageStep{Description: "Stop new files landing outside the " + keep + " tier in the running view", Op: "branches", File: from.ClientPath, Text: to.BranchSpec})
	b.op(domain.StorageStep{
		Description: "Check the view at " + from.ClientPath + " serves its branches with only the " + keep + " tier taking new files",
		Op:          "verifyview", File: from.ClientPath, Text: from.Name, NewText: strings.Join(to.branchModes(), ":"),
	})
	b.plan.Undo = []domain.StorageStep{
		{Description: "Let every tier take new files again in the running view", Op: "branches", File: from.ClientPath, Text: from.BranchSpec},
		{Description: "Mount " + from.ClientPath + " at boot as before", Op: "replace", File: fstabPath, Text: to.fstabLine(), NewText: from.fstabLine()},
	}
	if b.env.Systemd() {
		b.plan.Undo = append(b.plan.Undo, domain.StorageStep{Description: "Have systemd read /etc/fstab again", Program: "systemctl", Args: []string{"daemon-reload"}})
	}
	b.plan.Undo = append(b.plan.Undo, domain.StorageStep{
		Description: "Check the view at " + from.ClientPath + " is back as it was",
		Op:          "verifyview", File: from.ClientPath, Text: from.Name, NewText: strings.Join(from.branchModes(), ":"),
	})
	b.plan.ConfirmPhrase = "drain " + from.ClientPath

	// What the departing tier still holds, read without changing anything.
	b.warn("This plan moves no file. Files already on the departing tier stay there, readable and editable, until they are moved.")
	for _, br := range to.Branches {
		if !br.NoCreate {
			continue
		}
		c := op.env.placementDirContents(br.Dir)
		switch {
		case c.Problem != "":
			b.warn("The %s branch %s could not be read through, so what it still holds is unknown: %s", br.Tier, br.Dir, c.Problem)
		case c.Entries == 0:
			b.warn("The %s branch %s holds nothing.", br.Tier, br.Dir)
		default:
			b.warn("The %s branch %s still holds %s.", br.Tier, br.Dir, c.describe())
		}
	}
	return nil
}

// --- detach ---

// detachPlacement builds the plan that takes a rule's view away and serves
// the client path straight from the one branch directory holding everything
// the view showed. See the top of this file for why that is the only safe
// shape, and what is refused.
func (b *planBuilder) detachPlacement() error {
	op, err := b.operatedPlacement()
	if err != nil {
		return err
	}
	view := op.view

	// No handoff of this rule is unfinished, unreadable, or keeping a
	// recovery copy: the files it names would be stranded or hidden.
	unfinished, corrupt, err := op.env.placementHandoffs(op.id)
	if err != nil {
		return fmt.Errorf("cannot read rule %s's handoff journal, so an unfinished move cannot be ruled out: %w", op.id, err)
	}
	var held []string
	for _, c := range corrupt {
		held = append(held, fmt.Sprintf("an unreadable journal record %s holds %s", filepath.Base(c.File), orNone(c.Path, "an unknown path")))
	}
	for _, r := range unfinished {
		switch r.Phase {
		case PhaseRetired:
			held = append(held, fmt.Sprintf("%s still has its recovery copy kept (handoff %s)", r.RelPath, r.OpID))
		default:
			held = append(held, fmt.Sprintf("the handoff of %s is %s, not finished (handoff %s)", r.RelPath, r.Phase, r.OpID))
		}
	}
	if len(held) > 0 {
		return fmt.Errorf("rule %s cannot be detached while its moves are not settled: %s", op.id, strings.Join(held, "; "))
	}

	// Which one directory will be the client path afterwards: the only
	// branch that holds anything, from the kept tier when draining.
	contents := make([]placementContents, len(view.Branches))
	for i, br := range view.Branches {
		contents[i] = op.env.placementDirContents(br.Dir)
		if contents[i].Problem != "" {
			return fmt.Errorf("the %s branch %s could not be read through, so it cannot be shown to hold nothing a detach would hide: %s", br.Tier, br.Dir, contents[i].Problem)
		}
	}
	stay := -1
	for i, br := range view.Branches {
		if op.saved.State == "draining" && br.Tier != op.saved.KeepTier {
			continue
		}
		if stay < 0 || (contents[stay].Entries == 0 && contents[i].Entries > 0) {
			stay = i
		}
	}
	if stay < 0 {
		return fmt.Errorf("rule %s keeps its %s tier, which has no branch", op.id, op.saved.KeepTier)
	}
	keep := view.Branches[stay]
	var hidden []string
	for i, br := range view.Branches {
		if i != stay && contents[i].Entries > 0 {
			hidden = append(hidden, fmt.Sprintf("the %s branch %s holds %s", br.Tier, br.Dir, contents[i].describe()))
		}
	}
	if len(hidden) > 0 {
		next := "drain the rule to the tier that stays and move these files there first"
		if op.saved.State == "draining" {
			next = "move these files to the " + op.saved.KeepTier + " tier first"
		}
		return fmt.Errorf("detaching would leave only %s at %s, and these would no longer be visible there: %s. Every existing file must stay reachable: %s",
			keep.Dir, view.ClientPath, strings.Join(hidden, "; "), next)
	}

	bind := placementBindLine(keep, view.ClientPath)
	stop := domain.StorageStep{Description: "Take the view off " + view.ClientPath, Program: "umount", Args: []string{view.ClientPath}}
	start := domain.StorageStep{Description: "Mount " + view.ClientPath, Program: "mount", Args: []string{view.ClientPath}}
	if b.env.Systemd() {
		stop.Program, stop.Args = "systemctl", []string{"stop", view.mountUnit()}
		start.Program, start.Args = "systemctl", []string{"start", view.mountUnit()}
	}
	reload := func() {
		if b.env.Systemd() {
			b.run("Have systemd read /etc/fstab again", "systemctl", "daemon-reload")
		}
	}

	b.plan.Summary = fmt.Sprintf("Take the placement view off %s and serve it straight from %s", view.ClientPath, keep.Dir)
	// The mover keeps an empty working folder on each branch between runs.
	// With no view there is no mover: it goes, so the departing branches are
	// truly empty and the folder that stays shows only the user's files. A
	// working folder still holding a file was counted above and refused.
	for _, br := range view.Branches {
		area := filepath.Join(br.Dir, placementPrivateName)
		if !b.env.Dir(area).Exists {
			continue
		}
		for _, sub := range []string{placementStagingName, placementRecoveryName, ""} {
			b.op(domain.StorageStep{Description: "Remove the mover's empty working folder from " + br.Dir, Op: "rmdir", File: filepath.Join(area, sub)})
		}
	}
	b.op(stop)
	for i, br := range view.Branches {
		if i != stay {
			b.op(domain.StorageStep{Description: "Check the " + br.Tier + " branch " + br.Dir + " still holds nothing", Op: "checkempty", File: br.Dir})
		}
	}
	b.op(domain.StorageStep{Description: "Check nothing was written into the folder under the view", Op: "checkempty", File: view.ClientPath})
	b.op(domain.StorageStep{Description: "Mount " + keep.Dir + " at " + view.ClientPath + " at boot instead of the view", Op: "replace", File: fstabPath, Text: view.fstabLine(), NewText: bind})
	reload()
	start.Description = "Mount " + keep.Dir + " at " + view.ClientPath
	b.op(start)
	b.op(domain.StorageStep{Description: "Check " + view.ClientPath + " shows " + keep.Dir, Op: "verifybind", File: view.ClientPath, Text: keep.Dir})

	undoStart := start
	undoStart.Description = "Put the view back on " + view.ClientPath
	undoStop := stop
	undoStop.Description = "Take " + keep.Dir + " off " + view.ClientPath + " if it was mounted there"
	b.plan.Undo = []domain.StorageStep{
		undoStop,
		{Description: "Mount the view at " + view.ClientPath + " at boot again", Op: "replace", File: fstabPath, Text: bind, NewText: view.fstabLine()},
	}
	if b.env.Systemd() {
		b.plan.Undo = append(b.plan.Undo, domain.StorageStep{Description: "Have systemd read /etc/fstab again", Program: "systemctl", Args: []string{"daemon-reload"}})
	}
	b.plan.Undo = append(b.plan.Undo, undoStart, domain.StorageStep{
		Description: "Check the view at " + view.ClientPath + " is back as it was",
		Op:          "verifyview", File: view.ClientPath, Text: view.Name, NewText: strings.Join(view.branchModes(), ":"),
	})
	b.plan.Mountpoints = []string{view.ClientPath}
	b.plan.ConfirmPhrase = "detach " + view.ClientPath
	b.warn("After this, %s is %s mounted in its place: the same files at the same path, with no placement. New files go to %s only.", view.ClientPath, keep.Dir, keep.Dir)
	b.warn("A view that is busy (a file open through it) is not taken off: the plan stops and puts everything back. Close what holds it first.")
	for i, br := range view.Branches {
		if i != stay {
			b.warn("The %s branch %s is left as it is, empty.", br.Tier, br.Dir)
		}
	}
	return nil
}

// placementBindLine is the /etc/fstab line that mounts one branch directory
// at the client path after a detach, once the branch's own mount is up.
func placementBindLine(br placementBranch, clientPath string) string {
	return fmt.Sprintf("%s %s none bind,nofail,x-systemd.requires-mounts-for=%s 0 0", br.Dir, clientPath, br.Mount)
}

// --- the steps a detach runs ---

// checkPlacementEmpty fails unless dir holds nothing at all.
func checkPlacementEmpty(dir string) error {
	c := readPlacementContents(dir)
	switch {
	case c.Problem != "":
		return fmt.Errorf("%s could not be read through: %s", dir, c.Problem)
	case c.Entries > 0:
		return fmt.Errorf("%s holds %s, which the detach would hide", dir, c.describe())
	}
	return nil
}

// verifyPlacementBind checks the client path is now the branch directory
// itself, mounted in place: the same directory on the same filesystem, not
// a view and not the empty folder under it.
func verifyPlacementBind(clientPath, dir string) error {
	mi, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("cannot read the mount table: %w", err)
	}
	return placementBindProblem(string(mi), clientPath, dir, unix.Stat)
}

func placementBindProblem(mountinfo, clientPath, dir string, stat func(string, *unix.Stat_t) error) error {
	clean := filepath.Clean(clientPath)
	var found *mountEntry
	for _, m := range parseMountinfo(mountinfo) {
		if m.point == clean {
			m := m
			found = &m // the last mount at a path is the one on top
		}
	}
	switch {
	case found == nil:
		return fmt.Errorf("nothing is mounted at %s, so it shows an empty folder instead of %s", clean, dir)
	case found.fsType == "fuse.mergerfs" || found.fsType == "mergerfs":
		return fmt.Errorf("%s is still a merged view (%s), not %s", clean, found.source, dir)
	}
	var a, b unix.Stat_t
	if err := stat(clean, &a); err != nil {
		return fmt.Errorf("cannot read %s: %w", clean, err)
	}
	if err := stat(dir, &b); err != nil {
		return fmt.Errorf("cannot read %s: %w", dir, err)
	}
	if a.Dev != b.Dev || a.Ino != b.Ino {
		return fmt.Errorf("%s does not show %s: it is another folder (device %d inode %d, not device %d inode %d)", clean, dir, a.Dev, a.Ino, b.Dev, b.Ino)
	}
	return nil
}

// --- reading the machine ---

func (e linuxStorageEnv) placementLiveBranches(clientPath string) ([]string, error) {
	return mergerfsBranchEntries(clientPath)
}

func (e linuxStorageEnv) placementDirContents(dir string) placementContents {
	return readPlacementContents(dir)
}

// placementJournalDir is where the agent keeps one rule's handoff journal:
// its own directory under the agent's private state directory, since a
// journal belongs to one rule.
func placementJournalDir(stateDir, ruleID string) string {
	return filepath.Join(stateDir, "placement-handoffs", ruleID)
}

func (e linuxStorageEnv) placementHandoffs(ruleID string) ([]HandoffRecord, []CorruptHandoff, error) {
	if e.stateDir == "" {
		return nil, nil, errors.New("this agent keeps no state directory")
	}
	if !placementIDRe.MatchString(ruleID) {
		return nil, nil, fmt.Errorf("rule id %q cannot name a journal", ruleID)
	}
	dir := placementJournalDir(e.stateDir, ruleID)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil // no move of this rule ever started
	} else if err != nil {
		return nil, nil, err
	}
	j, err := OpenHandoffJournal(dir)
	if err != nil {
		return nil, nil, err
	}
	return j.Unfinished(), j.Corrupt(), nil
}

// readPlacementContents walks dir read-only, relative to directory handles,
// never following a link and never descending into another mount (whose
// mount point it counts as an entry). Names are read in sorted order so the
// same tree gives the same examples.
func readPlacementContents(dir string) placementContents {
	var c placementContents
	fd, err := openDirNoFollow(dir)
	if err != nil {
		c.Problem = err.Error()
		return c
	}
	var root unix.Stat_t
	if err := unix.Fstat(fd, &root); err != nil {
		unix.Close(fd)
		c.Problem = err.Error()
		return c
	}
	var folders []string
	var walk func(fd int, rel string)
	walk = func(fd int, rel string) {
		f := os.NewFile(uintptr(fd), rel)
		defer f.Close()
		names, err := f.Readdirnames(-1)
		if err != nil {
			c.Problem = fmt.Sprintf("%s: %v", filepath.Join(dir, rel), err)
			return
		}
		slices.Sort(names)
		for _, name := range names {
			if c.Problem != "" {
				return
			}
			path := filepath.Join(rel, name)
			c.Entries++
			var st unix.Stat_t
			if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				c.Problem = fmt.Sprintf("%s: %v", filepath.Join(dir, path), err)
				return
			}
			if rel == "" && name == placementPrivateName && emptyPlacementArea(fd, name) {
				// The mover's own working folder, holding nothing: not a
				// file of the user's, and detach removes it.
				c.Entries--
				continue
			}
			switch {
			case st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Dev == root.Dev:
				folders = append(folders, path+"/")
				child, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err != nil {
					c.Problem = fmt.Sprintf("%s: %v", filepath.Join(dir, path), err)
					return
				}
				walk(child, path)
			case st.Mode&unix.S_IFMT == unix.S_IFDIR:
				// Another filesystem is mounted here; what it holds is its own.
				if len(c.Examples) < placementExamples {
					c.Examples = append(c.Examples, path+"/ (a mount)")
				}
			default:
				if st.Mode&unix.S_IFMT == unix.S_IFREG {
					c.Files++
					c.Bytes += st.Size
				}
				if len(c.Examples) < placementExamples {
					c.Examples = append(c.Examples, path)
				}
			}
		}
	}
	walk(fd, "")
	for _, f := range folders {
		if len(c.Examples) >= placementExamples {
			break
		}
		c.Examples = append(c.Examples, f)
	}
	return c
}

// --- after a restart ---

// PlacementViewFindings compares every rule recorded past draft whose view is
// mounted with what the view's control file reports: the recorded branches,
// in order, in the modes the recorded state needs (every branch RW, or the
// departing tier NC for a draining rule). A view that serves anything else,
// or cannot say, is reported; a view that is not mounted at all is
// PlacementActivationFindings' to report. branches reads a view's control
// file, as mergerfsBranchEntries does.
func PlacementViewFindings(rules []PlacementActivationRecord, mounts string, branches func(clientPath string) ([]string, error)) []string {
	var out []string
	for _, r := range rules {
		if r.ID == "" || r.State == placementStateDraft {
			continue
		}
		m := placementMountRow(mounts, r.Rule.ClientPath)
		if m == nil || (m.fsType != "fuse.mergerfs" && m.fsType != "mergerfs") || m.source != placementFSNamePrefix+r.ID {
			continue
		}
		want, err := placementViewBranches(r.Rule)
		if err != nil {
			out = append(out, fmt.Sprintf("rule %s is recorded %s but its branches cannot be read from the record: %v", r.ID, r.State, err))
			continue
		}
		v := placementView{Branches: want}
		if r.State == "draining" {
			v = placementDrainView(v, r.KeepTier)
		}
		got, err := branches(r.Rule.ClientPath)
		if err := placementViewBranchesProblem(r.Rule.ClientPath, v.branchModes(), got, err); err != nil {
			out = append(out, fmt.Sprintf("rule %s is recorded %s but %v: the view is not serving what was recorded; put it back or plan the change again before new work runs there", r.ID, r.State, err))
		}
	}
	return out
}

// --- which placement actions are plans ---

// placementPlannable says whether a placement action is planned as a storage
// operation here. Pause and resume change only the saved rule's state, so
// they are saved on the rule and never planned; moving files is not built.
func placementPlannable(action string) error {
	switch action {
	case "preview", "activate", "drain", "detach", "move":
		return nil
	case "pause", "resume":
		return fmt.Errorf("%s changes no storage: it is saved on the folder rule, not planned", action)
	}
	return fmt.Errorf("%s is not available yet", action)
}

// emptyPlacementArea reports whether name under dirfd is the mover's working
// folder with nothing in it: a directory holding at most its empty staging
// and recovery folders. Anything else (a kept recovery copy, a staged file,
// a folder of that name someone else made) is not empty and is counted.
func emptyPlacementArea(dirfd int, name string) bool {
	fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return false
	}
	for _, sub := range names {
		if sub != placementStagingName && sub != placementRecoveryName {
			return false
		}
		sfd, err := unix.Openat(fd, sub, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return false
		}
		sf := os.NewFile(uintptr(sfd), sub)
		inside, err := sf.Readdirnames(1)
		sf.Close()
		if len(inside) > 0 || (err != nil && err != io.EOF) {
			return false
		}
	}
	return true
}
