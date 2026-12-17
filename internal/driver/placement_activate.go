package driver

// Activating a saved placement rule puts its mergerfs view in front of the
// rule's branches at the client path. The plan is only handed out after the
// machine has been read through: every branch directory is observed and taken
// as the rule's approved assignment, the client path must be free, and the
// mount itself is built by placementViewFor, which refuses anything a plain
// mergerfs could not mount. The last step checks the mounted view against the
// plan; if any step fails the plan takes back what it already did.

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"diskyard/internal/domain"
)

// placementStateDraft is the store's state a saved rule rests in until an
// activation of it has run and verified. The driver names it only to report
// rules a restart left half-activated; the state itself lives in the store.
const placementStateDraft = "draft"

// placementActivateEnv is what activation needs to know beyond storageEnv:
// what sits under a directory (the same reading the later identity checks
// use), the machine's mounts, the mergerfs it has, and its own root disk.
// A machine that cannot answer these gets no activation plan rather than an
// unverified one.
type placementActivateEnv interface {
	// observePlacementDir reads the storage under a directory: its mount,
	// filesystem id, pool state and directory handle.
	observePlacementDir(dirPath string) (domain.ObservedAssignment, error)
	// placementMountTable is the text of /proc/mounts.
	placementMountTable() string
	// placementMergerFSVersion is what `mergerfs --version` says, or the
	// package version for a build that reports no version of its own.
	placementMergerFSVersion() string
	// placementRootDevice is the device number of the machine's own root
	// filesystem: storage a placement tier must never be.
	placementRootDevice() (uint64, error)
	// placementPools lists the mergerfs pools that show dirs, other than the
	// rule's view at clientPath named fsname ("" for any placement view).
	placementPools(dirs []string, clientPath, fsname string) ([]placementPool, error)
}

func (e linuxStorageEnv) observePlacementDir(dirPath string) (domain.ObservedAssignment, error) {
	return observeAssignment(e.ctx, dirPath, linuxIdentityEnv())
}

// placementFilesystemID is the UUID of the filesystem a directory is on now,
// as an approved assignment records it.
func (e linuxStorageEnv) placementFilesystemID(dirPath string) (string, error) {
	obs, err := e.observePlacementDir(dirPath)
	if err != nil {
		return "", fmt.Errorf("cannot read the storage under %s: %w", dirPath, err)
	}
	return orNone(obs.FSUUID, obs.DatasetID), nil
}

func (e linuxStorageEnv) placementMountTable() string { return e.ReadFile("/proc/mounts") }

func (e linuxStorageEnv) placementMergerFSVersion() string {
	return mergerFSVersionForPlanning(e.ctx, runTool, e.HasTool)
}

func (e linuxStorageEnv) placementRootDevice() (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat("/", &st); err != nil {
		return 0, fmt.Errorf("cannot read the machine's own disk: %w", err)
	}
	return uint64(st.Dev), nil
}

// mergerFSVersionForPlanning asks mergerfs its version and, for builds that
// report none of their own (Debian's prints "mergerfs vunknown"), asks the
// package manager what it installed. When neither answers, the returned text
// stays unparseable and placementViewFor blocks rules whose tiers want
// different free-space floors, instead of guessing.
func mergerFSVersionForPlanning(ctx context.Context, run toolRunner, has func(string) bool) string {
	out := ""
	if has("mergerfs") {
		stdout, stderr, _, _ := run(ctx, "mergerfs", []string{"--version"}, "")
		out = strings.TrimSpace(stdout)
		if out == "" {
			out = strings.TrimSpace(stderr)
		}
		if _, known := parseMergerFSVersion(out); known {
			return out
		}
	}
	// Each form is written so the line names mergerfs and carries a version,
	// which is what parseMergerFSVersion reads.
	for _, q := range []struct {
		tool string
		args []string
	}{
		{"dpkg-query", []string{"-W", "-f=${Version} mergerfs", "mergerfs"}},
		{"pacman", []string{"-Q", "mergerfs"}},
		{"rpm", []string{"-q", "--qf", "%{VERSION} mergerfs", "mergerfs"}},
	} {
		if !has(q.tool) {
			continue
		}
		stdout, _, code, err := run(ctx, q.tool, q.args, "")
		if err != nil || code != 0 {
			continue
		}
		if _, known := parseMergerFSVersion(stdout); known {
			return strings.TrimSpace(stdout)
		}
	}
	return out
}

// activatePlacement builds the plan that activates a saved rule: put its view
// over its branches at the client path, keep it mounted at boot, and check
// afterwards that the view is really the one the plan described.
func (b *planBuilder) activatePlacement() error {
	if b.req.Placement == nil || b.req.Placement.Proposed == nil {
		return errors.New("activation needs the rule it activates")
	}
	q := b.req.Placement
	if q.RuleID == "" || q.Revision < 1 {
		return errors.New("activation works on a saved rule: give the rule id and the revision it was read at")
	}
	rule := *q.Proposed
	if err := rule.Validate(); err != nil {
		return err
	}
	env, ok := b.env.(placementActivateEnv)
	if !ok {
		return errors.New("this machine cannot read the storage under a directory, so a placement cannot be verified before it is put in front of its branches")
	}
	if err := b.freeMountpoint(rule.ClientPath); err != nil {
		return err
	}
	branches, err := placementViewBranches(rule)
	if err != nil {
		return err
	}
	rootDevice, err := env.placementRootDevice()
	if err != nil {
		return err
	}
	approved := make([]domain.ApprovedAssignment, 0, len(branches))
	tiers := make([]string, 0, len(branches))
	for _, br := range branches {
		obs, err := env.observePlacementDir(br.Dir)
		if err != nil {
			return fmt.Errorf("the %s branch %s: cannot read the storage under it: %w", br.Tier, br.Dir, err)
		}
		a, err := placementApproveBranch(obs, br.Tier, br.Dir, rootDevice)
		if err != nil {
			return err
		}
		for i, prev := range approved {
			// One tier is one ordered list of directories on one logical pool:
			// branches of the same tier may sit on the same storage. Two tiers
			// may not: the rule would move files between two folders on one
			// filesystem, which is not placement.
			if tiers[i] == br.Tier {
				continue
			}
			if samePlacementStorage(a, prev) {
				return fmt.Errorf("the %s branch %s is the same storage as the %s branch %s: each tier needs storage of its own", br.Tier, br.Dir, tiers[i], prev.DirPath)
			}
		}
		approved = append(approved, a)
		tiers = append(tiers, br.Tier)
	}
	view, err := placementViewFor(rule, q.RuleID, env.placementMergerFSVersion(), env.placementMountTable())
	if err != nil {
		return err
	}

	b.plan.Summary = fmt.Sprintf("Start using fast and slow storage for %s", view.ClientPath)
	b.persistMounts([]string{view.fstabLine()}, []string{view.ClientPath})
	want := make([]string, len(view.Branches))
	for i, br := range view.Branches {
		want[i] = br.Dir
	}
	b.op(domain.StorageStep{
		Description: "Check the view at " + view.ClientPath + " is mounted from exactly its branches",
		Op:          "verifyview",
		File:        view.ClientPath,
		Text:        view.Name,
		NewText:     strings.Join(want, ":"),
	})

	undo := domain.StorageStep{
		Description: "Take the view off " + view.ClientPath,
		Program:     "umount",
		Args:        []string{view.ClientPath},
	}
	if b.env.Systemd() {
		undo = domain.StorageStep{
			Description: "Take the view off " + view.ClientPath,
			Program:     "systemctl",
			Args:        []string{"stop", view.mountUnit()},
		}
	}
	b.plan.Undo = []domain.StorageStep{
		undo,
		{Description: "Stop mounting " + view.ClientPath + " at boot", Op: "remove", File: fstabPath, Text: view.fstabLine()},
		{Description: "Remove the folder made at " + view.ClientPath, Op: "rmdir", File: view.ClientPath},
	}
	if b.env.Dir(view.ClientPath).Exists {
		// The folder was already there; taking it back would remove what the
		// plan did not make. (Only an empty folder was accepted here.)
		b.plan.Undo = b.plan.Undo[:len(b.plan.Undo)-1]
	}
	pools, err := env.placementPools(want, view.ClientPath, view.Name)
	if err != nil {
		return err
	}
	for _, w := range placementPoolWarnings(pools, true, false) {
		b.warn("%s", w)
	}
	b.plan.ConfirmPhrase = "activate " + view.ClientPath
	b.plan.ApprovedAssignments = approved
	return nil
}

// samePlacementStorage says whether two approved branches sit on one
// filesystem or pool: the same device number, or the filesystem's own UUID,
// or the pool's own id. Btrfs subvolumes and ZFS datasets of one filesystem
// or pool are separate devices, so the device number alone misses them; the
// ids the storage names itself are what settles it. A branch the machine
// could not fully name carries no id, and only the device number can match.
func samePlacementStorage(a, b domain.ApprovedAssignment) bool {
	if a.DirDevice == b.DirDevice {
		return true
	}
	if a.FSUUID != "" && strings.EqualFold(a.FSUUID, b.FSUUID) {
		return true
	}
	return a.PoolID != "" && strings.EqualFold(a.PoolID, b.PoolID)
}

// placementApproveBranch confirms one branch directory is storage in its own
// right: a real mount of its own or a folder on one, writable, with no pool
// device gone, carrying an id the machine can name, and not the machine's own
// disk. This is the first time the rule's storage is seen, so what is checked
// here becomes the record later identity checks compare against; anything that
// cannot be named is refused rather than recorded.
func placementApproveBranch(obs domain.ObservedAssignment, tier, dir string, rootDevice uint64) (domain.ApprovedAssignment, error) {
	switch {
	case obs.Problem != "":
		return domain.ApprovedAssignment{}, fmt.Errorf("the %s branch %s: %s", tier, dir, obs.Problem)
	case !obs.Found:
		return domain.ApprovedAssignment{}, fmt.Errorf("the %s branch %s is not a folder that is there", tier, dir)
	case obs.MountPoint == "":
		return domain.ApprovedAssignment{}, fmt.Errorf("the %s branch %s is not on a mount of its own", tier, dir)
	case obs.FSUUID == "" && obs.DatasetID == "":
		return domain.ApprovedAssignment{}, fmt.Errorf("the filesystem under the %s branch %s names no id of its own, so it cannot be recorded as approved storage", tier, dir)
	case obs.DirDevice == rootDevice:
		return domain.ApprovedAssignment{}, fmt.Errorf("the %s branch %s is on the machine's own disk: a placement tier needs storage of its own", tier, dir)
	case obs.ReadOnly:
		return domain.ApprovedAssignment{}, fmt.Errorf("the %s branch %s is mounted read-only", tier, dir)
	case obs.PoolDegraded:
		return domain.ApprovedAssignment{}, fmt.Errorf("the pool under the %s branch %s reports one of its devices gone", tier, dir)
	case len(obs.Clones) > 0:
		return domain.ApprovedAssignment{}, fmt.Errorf("the filesystem under the %s branch %s is also on %s: one cannot be told from the other", tier, dir, strings.Join(obs.Clones, ", "))
	}
	for _, m := range obs.Members {
		if m.Absent {
			return domain.ApprovedAssignment{}, fmt.Errorf("the pool under the %s branch %s is missing a device", tier, dir)
		}
	}
	return obs.ApprovedAssignment, nil
}

// --- the verification and undo steps ---

// verifyPlacementView checks a finished activation against the machine: the
// mount at the client path must be a mergerfs view carrying the rule's
// fsname, and its control file must list exactly the branches the plan built
// it from. The view must really be there — nothing short of it counts.
func verifyPlacementView(step domain.StorageStep) error {
	mi, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("cannot read the mount table: %w", err)
	}
	if err := placementViewMountProblem(string(mi), step.File, step.Text); err != nil {
		return err
	}
	got, err := mergerfsBranchEntries(step.File)
	return placementViewBranchesProblem(step.File, strings.Split(step.NewText, ":"), got, err)
}

// placementViewBranchesProblem compares the branches a view reported with the
// ones the plan built it from: same directories, same order, nothing else.
// A wanted "dir=MODE" also needs the branch in that mode; a plain directory
// is compared by directory only. got may carry modes and floors as the
// control file prints them ("/mnt/a=RW,1234").
func placementViewBranchesProblem(clientPath string, want, got []string, readErr error) error {
	if readErr != nil {
		return fmt.Errorf("the view at %s does not answer through its control file, so it is not serving: %w", clientPath, readErr)
	}
	seen := make([]string, len(got))
	for i, g := range got {
		dir, rest, _ := strings.Cut(g, "=")
		mode, _, _ := strings.Cut(rest, ",")
		seen[i] = dir
		if i < len(want) && strings.Contains(want[i], "=") {
			seen[i] = dir + "=" + orNone(mode, "RW")
		}
	}
	if !slices.Equal(seen, want) {
		return fmt.Errorf("the view at %s shows branches %s; the plan built it from %s", clientPath, strings.Join(seen, ", "), strings.Join(want, ", "))
	}
	return nil
}

// placementViewMountProblem says why the mount at clientPath is not the
// placement view named fsname, or "" when it is.
func placementViewMountProblem(mountinfo, clientPath, fsname string) error {
	clean := filepath.Clean(clientPath)
	for _, m := range parseMountinfo(mountinfo) {
		if m.point != clean {
			continue
		}
		switch {
		case m.fsType != "fuse.mergerfs" && m.fsType != "mergerfs":
			return fmt.Errorf("%s is mounted as %s, not as the mergerfs view the plan made", clean, m.fsType)
		case m.source != fsname:
			return fmt.Errorf("the mount at %s names itself %s, not %s", clean, orNone(m.source, "nothing"), fsname)
		}
		return nil
	}
	return fmt.Errorf("%s is not mounted: the view did not come up", clean)
}

func orNone(s, none string) string {
	if s == "" {
		return none
	}
	return s
}

// removeEmptyDir takes back a folder the plan made: an empty directory is
// removed, a missing one is nothing to take back, and a folder holding
// anything is left in place untouched — undo never deletes files.
func removeEmptyDir(p string) error {
	p = filepath.Clean(p)
	entries, err := os.ReadDir(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%s holds %d entries, so it is left in place", p, len(entries))
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// --- after a restart ---

// PlacementActivationRecord is one saved rule as a restart finds it: enough
// to compare its recorded state against what the machine is actually doing.
type PlacementActivationRecord struct {
	ID    string
	State string
	Rule  domain.PlacementRule
	// KeepTier is the tier a draining rule keeps; PlacementViewFindings
	// expects the other tier's branches to take no new files.
	KeepTier string
}

// PlacementActivationFindings compares saved rules against the mount table
// before any new activation runs through them. A rule still recorded draft
// whose view is mounted was left half-activated by an interruption; a rule
// recorded past draft whose view is not mounted is not serving anything.
// Neither may be treated as a working placement — the findings say what to
// undo or to bring back. mounts is the text of /proc/mounts.
func PlacementActivationFindings(rules []PlacementActivationRecord, mounts string) []string {
	var out []string
	for _, r := range rules {
		if r.ID == "" {
			continue
		}
		mounted := false
		if m := placementMountRow(mounts, r.Rule.ClientPath); m != nil {
			mounted = (m.fsType == "fuse.mergerfs" || m.fsType == "mergerfs") &&
				m.source == placementFSNamePrefix+r.ID
		}
		switch {
		case r.State == placementStateDraft && mounted:
			out = append(out, fmt.Sprintf(
				"rule %s is recorded %s but its view is mounted at %s: an activation was interrupted after the mount; undo it or bring the rule up before planning new work there",
				r.ID, r.State, r.Rule.ClientPath))
		case r.State != placementStateDraft && !mounted:
			out = append(out, fmt.Sprintf(
				"rule %s is recorded %s but no view is mounted at %s: the placement is not serving anything; remount it or move the rule back to draft",
				r.ID, r.State, r.Rule.ClientPath))
		}
	}
	return out
}

// placementMountRow returns the /proc/mounts row mounting exactly at path.
func placementMountRow(mounts, path string) *struct{ source, fsType string } {
	if path == "" {
		return nil
	}
	clean := filepath.Clean(path)
	for _, line := range strings.Split(mounts, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if unescapeMountPath(f[1]) == clean {
			return &struct{ source, fsType string }{source: f[0], fsType: f[2]}
		}
	}
	return nil
}

// --- what the demo machine says ---

func (e mockStorageEnv) observePlacementDir(dirPath string) (domain.ObservedAssignment, error) {
	dir := filepath.Clean(dirPath)
	out := domain.ObservedAssignment{ApprovedAssignment: domain.ApprovedAssignment{DirPath: dir}}
	if dir == "/" {
		out.Found, out.MountPoint, out.OwnMount = true, "/", true
		out.FSType, out.FSUUID = "ext4", demoIdentity("rootfs")
		out.DirDevice, out.DirInode = demoDevice("rootfs"), 2
		return out, nil
	}
	// Every pool mount of the demo machine, and each branch of a merged view
	// (they are separate mounts behind it), stands where a real mount would.
	type demoMount struct{ point, source, fsType, poolKind, poolName string }
	var ms []demoMount
	for _, p := range e.pools {
		switch p.Kind {
		case "mergerfs":
			for _, m := range p.Members {
				if m.Path != "" {
					ms = append(ms, demoMount{m.Path, "/dev/demo-" + m.Name, "ext4", "single", ""})
				}
			}
			if p.Mountpoint != "" {
				ms = append(ms, demoMount{p.Mountpoint, p.Name, "fuse.mergerfs", "mergerfs", p.Name})
			}
		case "zfs":
			if p.Mountpoint != "" {
				ms = append(ms, demoMount{p.Mountpoint, p.Name, "zfs", "zfs", p.Name})
			}
		default:
			if p.Mountpoint != "" {
				ms = append(ms, demoMount{p.Mountpoint, "/dev/demo-" + p.Name, "ext4", p.Kind, p.Name})
			}
		}
	}
	var best *demoMount
	for i := range ms {
		if ms[i].point == dir || strings.HasPrefix(dir, ms[i].point+"/") {
			if best == nil || len(ms[i].point) > len(best.point) {
				best = &ms[i]
			}
		}
	}
	if best == nil {
		return out, nil
	}
	out.Found, out.MountPoint, out.OwnMount = true, best.point, best.point == dir
	out.MountSource, out.FSType = best.source, best.fsType
	out.DirDevice, out.DirInode = demoDevice(best.point), 2
	switch {
	case best.fsType == "zfs":
		out.PoolKind, out.PoolName, out.Dataset, out.DatasetID = "zfs", best.poolName, best.poolName, demoIdentity("ds:"+best.poolName)
	case best.fsType == "fuse.mergerfs":
		// A view is a view of other storage; it is not storage of its own,
		// exactly as on the real machine.
		out.Problem = "the filesystem at " + best.point + " is not on a block device this machine can name"
		return out, nil
	default:
		out.FSUUID = demoIdentity("fs:" + best.point)
	}
	if best.poolName != "" {
		out.PoolKind, out.PoolName, out.PoolID = best.poolKind, best.poolName, demoIdentity("pool:"+best.poolName)
	}
	for _, p := range e.pools {
		if p.Name != best.poolName || p.Kind == "mergerfs" {
			continue
		}
		for _, m := range p.Members {
			out.Members = append(out.Members, domain.AssignmentMember{
				KernelName: filepath.Base(m.Path), DevicePath: m.Path,
				ByID: "/dev/disk/by-id/demo-" + m.Name, Serial: "DEMO-" + m.Name,
				SizeBytes: p.SizeBytes, Absent: m.State != "" && m.State != "online",
			})
		}
	}
	return out, nil
}

func (e mockStorageEnv) placementMountTable() string {
	var lines []string
	for _, p := range e.pools {
		switch p.Kind {
		case "mergerfs":
			for _, m := range p.Members {
				if m.Path != "" {
					lines = append(lines, fmt.Sprintf("/dev/demo-%s %s ext4 rw 0 0", m.Name, m.Path))
				}
			}
			if p.Mountpoint != "" {
				lines = append(lines, fmt.Sprintf("%s %s fuse.mergerfs rw 0 0", p.Name, p.Mountpoint))
			}
		case "zfs":
			if p.Mountpoint != "" {
				lines = append(lines, fmt.Sprintf("%s %s zfs rw 0 0", p.Name, p.Mountpoint))
			}
		default:
			if p.Mountpoint != "" {
				lines = append(lines, fmt.Sprintf("/dev/demo-%s %s ext4 rw 0 0", p.Name, p.Mountpoint))
			}
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func (e mockStorageEnv) placementMergerFSVersion() string { return "mergerfs v2.40.2 (demo build)" }

func (e mockStorageEnv) placementRootDevice() (uint64, error) { return demoDevice("rootfs"), nil }

// placementPools are the demo machine's mergerfs pools over dirs: it mounts
// no views, so any pool at the client path is the rule's own.
func (e mockStorageEnv) placementPools(dirs []string, clientPath, _ string) ([]placementPool, error) {
	var out []placementPool
	for _, p := range e.pools {
		if p.Kind != "mergerfs" || p.Mountpoint == clientPath {
			continue
		}
		var branches []string
		for _, mem := range p.Members {
			branches = append(branches, mem.Path)
		}
		if pool, ok := poolOver(p.Mountpoint, branches, dirs); ok {
			pool.Dev = demoDevice(p.Mountpoint)
			out = append(out, pool)
		}
	}
	return out, nil
}

// demoIdentity and demoDevice derive stable made-up ids for the demo machine
// from a seed, so the same mount gives the same identity every time.
func demoIdentity(seed string) string {
	v := demoHash(seed)
	return fmt.Sprintf("%08x-%04x-4c00-8000-%012x", uint32(v>>32), uint16(v>>16), v&0xffffffffff)
}

func demoDevice(seed string) uint64 { return demoHash(seed) % 1000000 }

func demoHash(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}
