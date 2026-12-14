package driver

// A placement view is the mergerfs mount an SSD-first folder rule puts in
// front of its physical branches: clients keep using the rule's client path,
// a new file goes to the first branch whose tier still has its reserve free,
// and every existing file is edited where it already is. Everything here is
// pure: the caller passes the rule, the installed mergerfs version and the
// machine's mount table, so the same code can be used to plan, to activate
// and to explain a refusal.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"diskyard/internal/domain"
)

// mergerfsVersionFloor is the first mergerfs release that can hold a
// different free-space floor per branch. mergerfs 2.31.0 (2020-09-30) lists
// "per branch minfreespace" in its release notes
// (https://github.com/trapexit/mergerfs/releases/tag/2.31.0, from PR #821),
// and its man page documents the branch form under "branches": "The values
// are set by prepending an = at the end of a branch designation and using
// commas as delimiters. Example: /mnt/drive=RW,1234", where the value after
// the comma is the branch's own minfreespace. Older mergerfs knows only the
// single global minfreespace option, so a rule that asks for different
// reserves in its two tiers cannot be enforced there and is refused rather
// than approximated.
var mergerfsVersionFloor = mergerfsVer{major: 2, minor: 31, patch: 0}

// placementFSNamePrefix fronts the rule id in fsname= so the mount is
// recognisable in findmnt output and cannot be mistaken for a pool.
const placementFSNamePrefix = "placement-"

// placementBranch is one directory of a view, in the order mergerfs walks it,
// with the free-space floor of the tier it belongs to and the mount point it
// sits on.
type placementBranch struct {
	Dir     string
	Tier    string
	Reserve int64
	Mount   string
	// NoCreate tags the branch NC: mergerfs leaves it out of every create
	// policy, so no new file or folder lands there, while the files already
	// on it can still be read, changed and removed (man mergerfs, "branch
	// mode"). A draining rule's departing tier is NC.
	NoCreate bool
}

// placementView is the complete mount: what to write in /etc/fstab, what to
// hand mount(8), and the unit systemd starts.
type placementView struct {
	Name       string // fsname=, derived from the rule id
	ClientPath string
	Branches   []placementBranch
	BranchSpec string // fstab "file system" field: the branches, in order
	Options    []string
	// perBranchFloors is set when the tiers want different free-space floors,
	// which only the per-branch form "dir=MODE,bytes" can say.
	perBranchFloors bool
}

// branchSpec writes the branches in order the way fstab and the control file
// take them: with a mode and floor each when the floors differ per tier,
// otherwise as plain directories, an NC branch tagged as such.
func (v placementView) branchSpec() string {
	spec := make([]string, len(v.Branches))
	for i, b := range v.Branches {
		mode := "RW"
		if b.NoCreate {
			mode = "NC"
		}
		switch {
		case v.perBranchFloors:
			spec[i] = fmt.Sprintf("%s=%s,%d", b.Dir, mode, b.Reserve)
		case b.NoCreate:
			spec[i] = b.Dir + "=NC"
		default:
			spec[i] = b.Dir
		}
	}
	return strings.Join(spec, ":")
}

// branchModes is what the view's control file must report for it: every
// branch in order with its mode, "dir=RW" or "dir=NC".
func (v placementView) branchModes() []string {
	out := make([]string, len(v.Branches))
	for i, b := range v.Branches {
		out[i] = b.Dir + "=RW"
		if b.NoCreate {
			out[i] = b.Dir + "=NC"
		}
	}
	return out
}

// fstabLine is the /etc/fstab line that mounts the view at boot, in the same
// shape as mergerfsLine writes for a pool.
func (v placementView) fstabLine() string {
	return fmt.Sprintf("%s %s fuse.mergerfs %s 0 0", v.BranchSpec, v.ClientPath, strings.Join(v.Options, ","))
}

// mountArgs mounts the view the way fstab describes it.
func (v placementView) mountArgs() []string {
	return []string{"mount", "-t", "fuse.mergerfs", "-o", strings.Join(v.Options, ","), v.BranchSpec, v.ClientPath}
}

// mountUnit is the systemd unit for the client path.
func (v placementView) mountUnit() string {
	return systemdUnitPath(v.ClientPath) + ".mount"
}

// placementViewFor builds the mount for a rule: the branches in order
// (primary directories, then secondary), each with its tier's reserve, over
// mount points that hold them, on the installed mergerfs. mountTable is the
// text of /proc/mounts; mergerfsVersion is the output of `mergerfs --version`.
func placementViewFor(rule domain.PlacementRule, ruleID, mergerfsVersion, mountTable string) (placementView, error) {
	v := placementView{}
	if !placementIDRe.MatchString(ruleID) {
		return v, fmt.Errorf("placement rule id %q cannot be used as a mount name", ruleID)
	}
	v.Name = placementFSNamePrefix + ruleID
	cp, err := placementPath(rule.ClientPath, "client path")
	if err != nil {
		return v, err
	}
	v.ClientPath = cp
	v.Branches, err = placementViewBranches(rule)
	if err != nil {
		return v, err
	}
	for i, b := range v.Branches {
		if b.Dir == cp || strings.HasPrefix(cp, b.Dir+"/") || strings.HasPrefix(b.Dir, cp+"/") {
			return v, fmt.Errorf("the %s branch %s and the client path %s overlap", b.Tier, b.Dir, cp)
		}
		mp, ftype, ok := mountTableFind(mountTable, b.Dir)
		if !ok {
			return v, fmt.Errorf("cannot tell where the %s branch %s is mounted", b.Tier, b.Dir)
		}
		if ftype == "fuse.mergerfs" || ftype == "mergerfs" {
			return v, fmt.Errorf("the %s branch %s is inside the merged view %s: a view cannot be built on another view", b.Tier, b.Dir, mp)
		}
		v.Branches[i].Mount = mp
	}

	// One floor for every branch is the ordinary global minfreespace; a
	// different one per tier is only what a per-branch floor can express.
	floors := placementFloors(v.Branches)
	perBranch := len(floors) > 1
	v.perBranchFloors = perBranch
	opts := []string{"allow_other", "category.create=ff"}
	if perBranch {
		ver, known := parseMergerFSVersion(mergerfsVersion)
		switch {
		case !known:
			line, _, _ := strings.Cut(strings.TrimSpace(mergerfsVersion), "\n")
			return v, fmt.Errorf("cannot read a mergerfs version out of %q: it is unknown whether mergerfs can hold a different free-space floor per tier, so activation is blocked", line)
		case !ver.atLeast(mergerfsVersionFloor):
			return v, fmt.Errorf("mergerfs %s cannot hold a different free-space floor per branch (needs %s or newer), and this rule asks for floors of %s bytes",
				ver, mergerfsVersionFloor, strings.Join(floors, ", "))
		}
	} else {
		opts = append(opts, "minfreespace="+floors[0])
	}
	// Files are edited where they are and a full branch returns ENOSPC to the
	// client with its partial file left in place: mergerfs must not move a
	// file out from under a write.
	opts = append(opts, "moveonenospc=false", "fsname="+v.Name, "nofail")
	for _, mp := range placementMountUnits(v.Branches) {
		opts = append(opts, "x-systemd.requires-mounts-for="+mp)
	}
	v.BranchSpec = v.branchSpec()
	v.Options = opts
	return v, nil
}

// placementViewBranches lists the rule's directories in the order mergerfs
// should consider them: the primary tier first, then the secondary.
func placementViewBranches(rule domain.PlacementRule) ([]placementBranch, error) {
	var out []placementBranch
	add := func(tier string, t *domain.PlacementTier) error {
		if t.ReserveBytes < 0 {
			return fmt.Errorf("the %s tier's reserve must not be negative", tier)
		}
		for _, dir := range t.Directories {
			p, err := placementPath(dir, tier+" branch")
			if err != nil {
				return err
			}
			// ":" separates branches and "=" starts a branch's own options, so
			// neither can appear in a directory (man mergerfs, "branches").
			if strings.ContainsAny(p, ":=") {
				return fmt.Errorf("the %s branch %s cannot be used: mergerfs reads %q in a path as part of its own syntax", tier, p, ":=")
			}
			out = append(out, placementBranch{Dir: p, Tier: tier, Reserve: t.ReserveBytes})
		}
		return nil
	}
	if err := add("primary", &rule.Primary); err != nil {
		return nil, err
	}
	if rule.Secondary != nil {
		if err := add("secondary", rule.Secondary); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the placement rule has no branches")
	}
	return out, nil
}

// placementFloors are the view's free-space floors in bytes, in branch order,
// each once.
func placementFloors(branches []placementBranch) []string {
	var out []string
	for _, b := range branches {
		if f := strconv.FormatInt(b.Reserve, 10); !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// placementMountUnits are the branch mount points systemd has to have up
// before the view can be mounted, once each, in branch order.
func placementMountUnits(branches []placementBranch) []string {
	var out []string
	for _, b := range branches {
		if !slices.Contains(out, b.Mount) {
			out = append(out, b.Mount)
		}
	}
	return out
}

// placementIDRe is what a rule id must look like to be usable in a mount
// name: nothing a mount table or an fstab field would read differently.
var placementIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// placementPath checks one path of a rule for use in an fstab line.
func placementPath(p, what string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("the %s %q is not absolute", what, p)
	}
	if !fstabSafe(p) {
		return "", fmt.Errorf("the %s %q cannot be written in /etc/fstab", what, p)
	}
	c := filepath.Clean(p)
	if c == "/" {
		return "", fmt.Errorf("the %s is the filesystem root", what)
	}
	return c, nil
}

// mountTableFind returns the mount point path sits on and its filesystem type,
// from the text of /proc/mounts. The longest matching mount point wins, which
// is the one the kernel would use.
func mountTableFind(mountTable, path string) (mountPoint, fstype string, ok bool) {
	for _, line := range strings.Split(mountTable, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		mp := filepath.Clean(unescapeMountPath(f[1]))
		if mp != "/" && !strings.HasPrefix(path+"/", mp+"/") {
			continue
		}
		if !ok || len(mp) > len(mountPoint) {
			mountPoint, fstype, ok = mp, f[2], true
		}
	}
	return mountPoint, fstype, ok
}

// mergerfsVer is a mergerfs release.
type mergerfsVer struct{ major, minor, patch int }

func (v mergerfsVer) String() string {
	return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
}

func (v mergerfsVer) atLeast(o mergerfsVer) bool {
	return v.major > o.major ||
		(v.major == o.major && (v.minor > o.minor ||
			(v.minor == o.minor && v.patch >= o.patch)))
}

// mergerfsVersionRe finds a version in the "mergerfs v2.40.2" first line
// `mergerfs --version` prints.
var mergerfsVersionRe = regexp.MustCompile(`v?([0-9]+)\.([0-9]+)(?:\.([0-9]+))?`)

// parseMergerFSVersion reads the installed version. known is false when the
// output carries none: a distribution build that does not run `git describe`
// at build time reports "mergerfs vunknown", so on Debian trixie
// (mergerfs 2.40.2-5) it does. Callers must treat that as unknown rather
// than as an old version, which is why the check is only made when a rule
// genuinely needs per-branch floors.
func parseMergerFSVersion(out string) (v mergerfsVer, known bool) {
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(strings.ToLower(line), "mergerfs") {
			continue
		}
		m := mergerfsVersionRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		atol := func(s string) int { n, _ := strconv.Atoi(s); return n }
		return mergerfsVer{major: atol(m[1]), minor: atol(m[2]), patch: atol(m[3])}, true
	}
	return v, false
}
