package storage

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"diskyard/internal/system"
)

// Disk guidance: the commands that replace a pool's member with a new disk,
// or add a disk to a pool, written out for a person to run. diskyard never
// runs them; there is no route, tool or button that does.
//
// The commands are built only from the storage report and the disk the
// person picks. Every device path, pool name and mount point in them comes
// from the report and passes a strict pattern (devPathRe, byIDRe,
// SafeMountpoint, the pool kinds' name rules) that holds nothing a shell
// expands, so no value is quoted by hand and anything else is refused.
//
// Each generator names the documentation its sequence follows. A case the
// documentation does not settle is left out and says so, rather than
// guessed.

// Guide is one sequence of steps.
type Guide struct {
	Action string  `json:"action"` // "replace" or "add"
	Pool   PoolRef `json:"pool"`
	// Member is the member being replaced, as the report names it; "" for
	// add.
	Member string `json:"member,omitempty"`
	// Disks are the new disks' names ("sdk").
	Disks []string `json:"disks"`
	// Supported is false when diskyard has no worked-out sequence for this
	// case; Summary then says why and Docs where to read on, and Steps is
	// empty.
	Supported bool   `json:"supported"`
	Summary   string `json:"summary"`
	Steps     []Step `json:"steps"` // never null
	// Docs name the upstream documentation the steps follow, in words.
	Docs []string `json:"docs"` // never null
}

// Step is one thing to do. Command is one line to paste into a root shell,
// Line is a line to put in a file (File names it); a step can have neither
// (something done by hand, like plugging a disk in). Warning is shown
// before the command: what it destroys or what cannot be undone.
type Step struct {
	Text     string `json:"text"`
	Command  string `json:"command,omitempty"`
	File     string `json:"file,omitempty"`
	Line     string `json:"line,omitempty"`
	Warning  string `json:"warning,omitempty"`
	Optional bool   `json:"optional,omitempty"`
}

// Candidate is a disk the person can pick as the new disk, or one that is
// not offered and why.
type Candidate struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	ByID      string `json:"byId"`
	SizeBytes *int64 `json:"sizeBytes"`
	Model     string `json:"model"`
	Serial    string `json:"serial"`
	Offered   bool   `json:"offered"`
	// Reason says why a disk is not offered; "" when it is.
	Reason string `json:"reason"`
}

// GuideRequest asks for one sequence.
type GuideRequest struct {
	Action string   // "replace" or "add"
	Kind   string   // the pool's kind; "" finds the pool by name alone
	Pool   string   // the pool's name
	Member string   // for replace: the member's name, as the report gives it
	Disks  []string // the new disks' names or paths
}

// GuideError is a request diskyard refuses: no such pool or member, a disk
// that is not offered, the wrong number of disks.
type GuideError struct{ Msg string }

func (e *GuideError) Error() string { return e.Msg }

func refuse(format string, a ...any) error { return &GuideError{Msg: fmt.Sprintf(format, a...)} }

// IsGuideError reports whether err is a refused request rather than a
// failure to read the host.
func IsGuideError(err error) bool {
	var g *GuideError
	return errors.As(err, &g)
}

// FindPool finds a pool by kind and name, or by name alone when it is the
// only pool of that name.
func FindPool(rep Report, kind, name string) (*Pool, error) {
	var found *Pool
	for i := range rep.Pools {
		p := &rep.Pools[i]
		if p.Name != name || (kind != "" && p.Kind != kind) {
			continue
		}
		if found != nil {
			return nil, refuse("more than one pool is called %s; give its kind too, for example zfs:%s", name, name)
		}
		found = p
	}
	if found == nil {
		return nil, refuse("there is no pool called %s; diskyard storage lists them", name)
	}
	return found, nil
}

func findMember(p *Pool, name string) (*Member, error) {
	var found *Member
	for i := range p.Members {
		m := &p.Members[i]
		if m.Name == name || (m.Path != "" && m.Path == name) {
			if found != nil && m.State == "missing" && found.State == "missing" {
				// mdadm's missing slots are all called "missing"; any one
				// stands for them.
				continue
			}
			if found != nil {
				return nil, refuse("The name %s fits more than one member of %s", name, p.Name)
			}
			found = m
		}
	}
	if found == nil {
		return nil, refuse("Pool %s has no member called %s", p.Name, name)
	}
	return found, nil
}

// ReplaceNeeded reports whether a member is one the Storage page offers to
// replace: failed, failing, missing, with I/O or checksum errors, or on a
// disk SMART says is failing or that has reallocated or pending sectors or
// media errors (the disk warnings of disks.go).
func ReplaceNeeded(rep Report, p Pool, m Member) bool {
	switch m.State {
	case "failed", "missing", "offline", "degraded":
		return true
	}
	if deref(m.ReadErrors)+deref(m.WriteErrors)+deref(m.ChecksumErrors)+deref(m.FlushErrors)+deref(m.GenerationErrors) > 0 {
		return true
	}
	if d := diskByName(rep, m.Disk); d != nil && d.Health != nil {
		h := d.Health
		return h.Status == "failing" || deref(h.ReallocatedSectors) > 0 || deref(h.PendingSectors) > 0 || deref(h.MediaErrors) > 0
	}
	return false
}

func diskByName(rep Report, name string) *Disk {
	if name == "" {
		return nil
	}
	for i := range rep.Disks {
		if rep.Disks[i].Name == name || rep.Disks[i].Path == name || (rep.Disks[i].ByID != "" && rep.Disks[i].ByID == name) {
			return &rep.Disks[i]
		}
	}
	return nil
}

// neededBytes is the smallest a new disk may be: the old member's disk,
// else the smallest disk of the pool's other data members; nil when no size
// is known. Replacing with a smaller disk fails for every kind here (zpool
// replace, mdadm, btrfs replace all need at least the old size).
func neededBytes(rep Report, p *Pool, m *Member) *int64 {
	if m != nil {
		if d := diskByName(rep, m.Disk); d != nil && d.SizeBytes != nil {
			return d.SizeBytes
		}
	}
	var least *int64
	for _, o := range p.Members {
		if o.Role != "data" && o.Role != "parity" {
			continue
		}
		if m != nil && p.Kind == "zfs" && o.Group != m.Group {
			continue
		}
		if d := diskByName(rep, o.Disk); d != nil && d.SizeBytes != nil && (least == nil || *d.SizeBytes < *least) {
			least = d.SizeBytes
		}
	}
	return least
}

// Candidates lists every disk and whether it can be the new disk for this
// pool (and member, for replace): it must be in no pool, hold nothing lsblk
// shows (no partitions, filesystem or other signature, nothing mounted),
// not be failing, and be at least as large as the disk it replaces.
func Candidates(rep Report, kind, pool, member string) ([]Candidate, error) {
	p, err := FindPool(rep, kind, pool)
	if err != nil {
		return nil, err
	}
	var m *Member
	if member != "" {
		if m, err = findMember(p, member); err != nil {
			return nil, err
		}
	}
	need := neededBytes(rep, p, m)
	out := []Candidate{}
	for _, d := range rep.Disks {
		c := Candidate{Name: d.Name, Path: d.Path, ByID: d.ByID, SizeBytes: d.SizeBytes, Model: d.Model, Serial: d.Serial}
		switch {
		case len(d.Pools) > 0:
			c.Reason = "in " + poolRefText(d.Pools)
		case d.Holds != "":
			c.Reason = "holds " + d.Holds
		case d.Health != nil && d.Health.Status == "failing":
			c.Reason = "SMART says it is failing"
		case d.SizeBytes == nil:
			c.Reason = "its size is unknown"
		case need != nil && *d.SizeBytes < *need:
			c.Reason = "smaller than the disk it replaces (" + bytesText(*need) + ")"
			if m == nil {
				c.Reason = "smaller than the pool's disks (" + bytesText(*need) + ")"
			}
		case !devPathRe.MatchString(d.Path):
			c.Reason = "its device path has characters diskyard does not put in a command"
		default:
			c.Offered = true
		}
		out = append(out, c)
	}
	return out, nil
}

func poolRefText(refs []PoolRef) string {
	var s []string
	for _, r := range refs {
		s = append(s, kindName(r.Kind)+" "+r.Name)
	}
	return listText(s)
}

func kindName(kind string) string {
	switch kind {
	case "zfs":
		return "ZFS pool"
	case "mdadm":
		return "mdadm array"
	case "snapraid":
		return "SnapRAID array"
	case "mergerfs":
		return "mergerfs pool"
	case "btrfs":
		return "Btrfs filesystem"
	case "lvm":
		return "LVM volume group"
	}
	return kind
}

// bytesText is a size in decimal units, as disks are sold.
func bytesText(n int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB", "PB"}
	f := float64(n)
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return strconv.FormatFloat(f, 'f', 1, 64) + " " + units[i]
}

// BuildGuide writes out one sequence. A request diskyard refuses (no such
// pool, member or disk, a disk that is not offered) is a *GuideError; a case
// with no worked-out sequence is a Guide with Supported false.
func BuildGuide(rep Report, req GuideRequest) (Guide, error) {
	p, err := FindPool(rep, req.Kind, req.Pool)
	if err != nil {
		return Guide{}, err
	}
	g := Guide{Action: req.Action, Pool: PoolRef{Kind: p.Kind, Name: p.Name}, Steps: []Step{}, Docs: []string{}, Disks: []string{}}
	// LVM, and replacing a mergerfs branch, have no worked-out steps
	// whatever the disk: say so before one is picked.
	diskless := len(req.Disks) == 0 && (p.Kind == "lvm" || (p.Kind == "mergerfs" && req.Action == "replace"))
	var m *Member
	switch req.Action {
	case "replace":
		if m, err = findMember(p, req.Member); err != nil {
			return Guide{}, err
		}
		g.Member = m.Name
		if len(req.Disks) != 1 && !diskless {
			return Guide{}, refuse("give one new disk")
		}
	case "add":
		if len(req.Disks) == 0 && !diskless {
			return Guide{}, refuse("give the new disk")
		}
	default:
		return Guide{}, refuse("%q is not replace or add", req.Action)
	}
	cands, err := Candidates(rep, p.Kind, p.Name, g.Member)
	if err != nil {
		return Guide{}, err
	}
	var disks []Disk
	for _, want := range req.Disks {
		var c *Candidate
		for i := range cands {
			if cands[i].Name == want || cands[i].Path == want || (cands[i].ByID != "" && cands[i].ByID == want) {
				c = &cands[i]
			}
		}
		if c == nil {
			return Guide{}, refuse("there is no disk %s", want)
		}
		if !c.Offered {
			return Guide{}, refuse("Disk %s cannot be the new disk: %s", c.Name, c.Reason)
		}
		for _, d := range disks {
			if d.Name == c.Name {
				return Guide{}, refuse("Disk %s is given twice", c.Name)
			}
		}
		disks = append(disks, *diskByName(rep, c.Name))
		g.Disks = append(g.Disks, c.Name)
	}
	gen := map[string]func(*Guide, Report, *Pool, *Member, []Disk) error{
		"replace:zfs": zfsReplace, "add:zfs": zfsAdd,
		"replace:mdadm": mdReplace, "add:mdadm": mdAdd,
		"replace:btrfs": btrfsReplace, "add:btrfs": btrfsAdd,
		"replace:snapraid": snapraidReplace, "add:snapraid": snapraidAdd,
		"replace:mergerfs": mergerfsReplace, "add:mergerfs": mergerfsAdd,
		"replace:lvm": lvmGuide, "add:lvm": lvmGuide,
	}[req.Action+":"+p.Kind]
	if gen == nil {
		return Guide{}, refuse("diskyard has no guidance for %s pools", p.Kind)
	}
	g.Supported = true
	if err := gen(&g, rep, p, m, disks); err != nil {
		return Guide{}, err
	}
	if !g.Supported {
		g.Steps = []Step{}
	}
	return g, nil
}

func (g *Guide) step(s Step) { g.Steps = append(g.Steps, s) }

func (g *Guide) unsupported(summary string, docs ...string) error {
	g.Supported, g.Summary, g.Docs = false, summary, append([]string{}, docs...)
	return nil
}

// diskText names a disk the way a person finds it in the case.
func diskText(d Disk) string {
	var s []string
	if d.SizeBytes != nil {
		s = append(s, bytesText(*d.SizeBytes))
	}
	if d.Model != "" {
		s = append(s, d.Model)
	}
	if d.Serial != "" {
		s = append(s, "serial "+d.Serial)
	}
	if len(s) == 0 {
		return d.Name
	}
	return d.Name + " (" + strings.Join(s, ", ") + ")"
}

// stablePath is a disk's /dev/disk/by-id name, which does not change when
// disks are added or moved; its /dev path when udev gives none.
func stablePath(d Disk) (string, error) {
	if byIDRe.MatchString(d.ByID) {
		return d.ByID, nil
	}
	return kernelPath(d)
}

func kernelPath(d Disk) (string, error) {
	if devPathRe.MatchString(d.Path) {
		return d.Path, nil
	}
	return "", refuse("Disk %s has a device path diskyard does not put in a command", d.Name)
}

// partPath is partition n of a disk: /dev/sdk1, /dev/nvme0n1p1.
func partPath(disk string, n string) (string, error) {
	p := disk + n
	if last := disk[len(disk)-1]; last >= '0' && last <= '9' {
		p = disk + "p" + n
	}
	if !devPathRe.MatchString(p) {
		return "", refuse("Path %s is not a device path diskyard puts in a command", p)
	}
	return p, nil
}

var (
	// zfsVdevRe is a device as zpool status names it: a short name
	// (sdb, ata-..., a by-id name), a path, or the number ZFS shows for a
	// device that is gone.
	zfsVdevRe = regexp.MustCompile(`^(?:/dev/[A-Za-z0-9/._:+-]{1,200}|[A-Za-z0-9][A-Za-z0-9._:+-]{0,200})$`)
	// zfsGroupRe is a top-level vdev's name: raidz1-0, mirror-2.
	zfsGroupRe = regexp.MustCompile(`^(?:mirror|raidz[123]?)-[0-9]{1,4}$`)
	// snapraidNameRe is a SnapRAID data disk's name.
	snapraidNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	partNumRe      = regexp.MustCompile(`^[0-9]{1,3}$`)
)

func zfsPoolArg(p *Pool) (string, error) {
	if !system.ValidZFSPoolName(p.Name) {
		return "", refuse("pool name %s is not one diskyard puts in a command", p.Name)
	}
	return p.Name, nil
}

// zfsReplace replaces one device of a ZFS pool.
//
// Source: zpool-replace(8), zpool-offline(8), zpool-status(8),
// https://openzfs.github.io/openzfs-docs/man/master/8/zpool-replace.8.html
// "zpool replace [-fsw] pool device [new-device]: Replaces device with
// new-device. This is equivalent to attaching new-device, waiting for it to
// resilver, and then detaching device." The new device must be at least as
// large as the smallest device of its vdev. The device is named as zpool
// status shows it, a gone device by the number zpool status shows. -f is
// left out: it overrides the check that the new disk is not in use, and
// diskyard only offers blank disks. Stable names: the OpenZFS FAQ, "Selecting
// /dev/ names when creating a pool (Linux)", recommends /dev/disk/by-id.
func zfsReplace(g *Guide, rep Report, p *Pool, m *Member, disks []Disk) error {
	g.Docs = []string{"the zpool-replace(8) manual page", "the zpool-offline(8) manual page", "the OpenZFS FAQ on selecting /dev/ names"}
	pool, err := zfsPoolArg(p)
	if err != nil {
		return err
	}
	if m.Role != "data" {
		return g.unsupported(fmt.Sprintf("%s is a %s device; diskyard only writes out the replacement of data devices. A cache or log device is removed with zpool remove and added again with zpool add.", m.Name, m.Role),
			"the zpool-remove(8) manual page", "the zpool-add(8) manual page")
	}
	if !zfsVdevRe.MatchString(m.Name) {
		return refuse("member %s has a name diskyard does not put in a command", m.Name)
	}
	gone := m.State == "missing" || m.State == "failed"
	if m.Group == "" && gone {
		return g.unsupported(fmt.Sprintf("%s is a vdev of its own, with no second copy: what was on it cannot be rebuilt, so there is nothing to replace it with. Restore the files from a backup.", m.Name),
			"the zpool-status(8) manual page")
	}
	newDisk, err := stablePath(disks[0])
	if err != nil {
		return err
	}
	g.Summary = fmt.Sprintf("Replace %s in ZFS pool %s with %s. ZFS copies the data onto the new disk (resilvering) while the pool stays in use.", m.Name, pool, diskText(disks[0]))
	g.step(Step{Text: fmt.Sprintf("Connect the new disk, %s, and check its serial number on the label.", diskText(disks[0]))})
	if !gone && m.State != "offline" {
		g.step(Step{Optional: true,
			Text:    "Only if you must take the old disk out before the new one can be connected (no free port): take it out of use first. The pool runs without that copy until the resilver ends.",
			Command: "zpool offline " + pool + " " + m.Name})
	}
	g.step(Step{Text: "Replace the old device with the new disk. Resilvering starts at once.",
		Command: "zpool replace " + pool + " " + m.Name + " " + newDisk,
		Warning: "This erases " + disks[0].Name + ": ZFS writes a new partition table and label on it."})
	g.step(Step{Text: "Follow the resilver. Run this until it says the resilver finished with 0 errors and the pool is ONLINE; the Storage page shows it too.",
		Command: "zpool status " + pool})
	old := "the old disk"
	if d := diskByName(rep, m.Disk); d != nil {
		old = "the old disk, " + diskText(*d) + ","
	}
	g.step(Step{Text: "When the resilver has finished, " + old + " is no longer part of the pool and can be removed."})
	return nil
}

// zfsAdd grows a ZFS pool.
//
// Sources: zpool-add(8), zpool-attach(8), zpool-remove(8),
// https://openzfs.github.io/openzfs-docs/man/master/8/zpool-add.8.html
// "-n Displays the configuration that would be used without actually adding
// the vdevs." zpool add refuses a vdev whose redundancy differs from the
// pool's unless -f is given; -f is never generated. zpool-remove(8): a
// top-level vdev cannot be removed when the pool has a raidz or draid vdev.
// zpool-attach(8): "zpool attach pool device new_device" turns a single disk
// into a mirror; "zpool attach pool raidz-vdev new_device" expands a raidz
// vdev (feature raidz_expansion, OpenZFS 2.3), and old blocks keep their
// old data-to-parity ratio.
func zfsAdd(g *Guide, rep Report, p *Pool, _ *Member, disks []Disk) error {
	pool, err := zfsPoolArg(p)
	if err != nil {
		return err
	}
	var paths []string
	for _, d := range disks {
		s, err := stablePath(d)
		if err != nil {
			return err
		}
		paths = append(paths, s)
	}
	groups := map[string]bool{}
	var data []Member
	for _, m := range p.Members {
		if m.Role == "data" {
			data = append(data, m)
			groups[m.Group] = true
		}
	}
	switch p.Layout {
	case "mirror":
		g.Docs = []string{"the zpool-add(8) manual page", "the zpool-remove(8) manual page"}
		if len(disks) != 2 {
			return refuse("a pool of mirrors grows by a new mirror of two disks; pick two disks of about the same size")
		}
		args := pool + " mirror " + strings.Join(paths, " ")
		g.Summary = fmt.Sprintf("Add a mirror of %s and %s to ZFS pool %s. New writes are spread over all mirrors; data already written stays where it is.", diskText(disks[0]), diskText(disks[1]), pool)
		g.step(Step{Text: "Connect both disks and check their serial numbers."})
		g.step(Step{Text: "See what the pool would look like. This changes nothing; the new mirror should show at the same level as the others.", Command: "zpool add -n " + args})
		g.step(Step{Text: "Add the mirror.", Command: "zpool add " + args,
			Warning: "This erases both disks. While the pool has only mirrors, zpool remove can take the mirror out again later; once it has a raidz vdev it cannot."})
		g.step(Step{Text: "Check the new layout and size.", Command: "zpool list -v " + pool})
	case "disk":
		g.Docs = []string{"the zpool-attach(8) manual page"}
		if len(data) != 1 {
			return g.unsupported("This pool stripes data over several single disks with no second copy. Adding another single disk adds space but no redundancy, and attaching a mirror to each disk is a choice per disk; diskyard does not write either out.", "the zpool-add(8) manual page", "the zpool-attach(8) manual page")
		}
		if len(disks) != 1 {
			return refuse("pick one disk to mirror %s", data[0].Name)
		}
		if !zfsVdevRe.MatchString(data[0].Name) {
			return refuse("member %s has a name diskyard does not put in a command", data[0].Name)
		}
		g.Summary = fmt.Sprintf("Turn ZFS pool %s's single disk into a mirror with %s. It adds no space; the pool then survives one disk failing.", pool, diskText(disks[0]))
		g.step(Step{Text: "Connect the new disk and check its serial number."})
		g.step(Step{Text: "Attach it to the existing disk. ZFS copies the data onto it (resilvering).", Command: "zpool attach " + pool + " " + data[0].Name + " " + paths[0],
			Warning: "This erases " + disks[0].Name + "."})
		g.step(Step{Text: "Follow the resilver until the pool is ONLINE with both disks in a mirror.", Command: "zpool status " + pool})
	case "raidz1", "raidz2", "raidz3":
		g.Docs = []string{"the zpool-attach(8) manual page", "the zpoolprops(7) manual page, feature raidz_expansion"}
		if len(groups) != 1 {
			return g.unsupported("This pool has more than one raidz vdev; expanding one of them, or adding another, is a choice diskyard does not write out.", "the zpool-attach(8) manual page", "the zpool-add(8) manual page")
		}
		group := data[0].Group
		if !zfsGroupRe.MatchString(group) {
			return refuse("vdev %s has a name diskyard does not put in a command", group)
		}
		if len(disks) != 1 {
			return refuse("a raidz vdev is expanded one disk at a time; pick one disk")
		}
		g.Summary = fmt.Sprintf("Expand %s of ZFS pool %s with %s. This needs OpenZFS 2.3 or later. Data already written keeps its old ratio of data to parity until it is rewritten, so the pool shows less free space than a new vdev of the same width would.", group, pool, diskText(disks[0]))
		g.step(Step{Text: "Check that this ZFS can expand raidz: it must say enabled or active. If it says disabled, or the property is unknown, stop here.",
			Command: "zpool get feature@raidz_expansion " + pool})
		g.step(Step{Text: "Connect the new disk and check its serial number."})
		g.step(Step{Text: "Attach it to the raidz vdev. The expansion runs in the background; the pool stays in use.",
			Command: "zpool attach " + pool + " " + group + " " + paths[0],
			Warning: "This erases " + disks[0].Name + ", and cannot be undone: a disk cannot be taken out of a raidz vdev again."})
		g.step(Step{Text: "Follow the expansion until it says it has finished.", Command: "zpool status " + pool})
	default:
		return g.unsupported("diskyard has no worked-out way to grow a pool laid out like this one ("+layoutText(p.Layout)+").", "the zpool-add(8) manual page", "the zpool-attach(8) manual page")
	}
	return nil
}

func layoutText(l string) string {
	if l == "" {
		return "unknown"
	}
	return l
}

func mdArg(p *Pool) (string, error) {
	if !system.ValidMDName(p.Name) {
		return "", refuse("array name %s is not one diskyard puts in a command", p.Name)
	}
	return "/dev/" + p.Name, nil
}

func mdRedundant(level string) bool {
	switch level {
	case "raid1", "raid4", "raid5", "raid6", "raid10":
		return true
	}
	return false
}

// mdLayoutCopy works out whether the array's members are partitions and,
// if so, the steps that give the new disk the same partitions as a healthy
// member's disk, and the new member's path.
//
// Source: the Linux RAID wiki, "Replacing a failed drive"
// (https://archive.kernel.org/oldwiki/raid.wiki.kernel.org/index.php/Replacing_a_failed_drive)
// and sgdisk(8): "-R, --replicate=second_device_filename: Replicate the main
// device's partition table on the specified second device", then "-G,
// --randomize-guids" so the two disks' GUIDs differ. For an MBR (dos) table,
// sfdisk(8): "sfdisk -d /dev/sda > sda.dump; sfdisk /dev/sdb < sda.dump",
// shown as one pipe.
func mdLayoutCopy(g *Guide, rep Report, p *Pool, skip *Member, nd Disk) (string, error) {
	newPath, err := kernelPath(nd)
	if err != nil {
		return "", err
	}
	var good *Member
	for i := range p.Members {
		o := &p.Members[i]
		if o != skip && o.State == "healthy" && o.Role == "data" && o.Disk != "" {
			good = o
			break
		}
	}
	if good == nil {
		return "", refuse("Array %s has no healthy member to copy the layout from", p.Name)
	}
	if good.Name == good.Disk {
		return newPath, nil // whole disks
	}
	gd := diskByName(rep, good.Disk)
	num := strings.TrimPrefix(strings.TrimPrefix(good.Name, good.Disk), "p")
	if gd == nil || !partNumRe.MatchString(num) {
		return "", refuse("cannot tell which partition of %s member %s is", good.Disk, good.Name)
	}
	goodPath, err := kernelPath(*gd)
	if err != nil {
		return "", err
	}
	switch gd.PartTable {
	case "gpt":
		g.step(Step{Text: fmt.Sprintf("Copy %s's partition table to the new disk (sgdisk is in the gdisk package).", gd.Name),
			Command: "sgdisk --replicate=" + newPath + " " + goodPath,
			Warning: fmt.Sprintf("This overwrites %s's partition table. Mind the order: the disk after --replicate= is the one overwritten, so swapping the two wipes %s.", nd.Name, gd.Name)})
		g.step(Step{Text: "Give the copy its own disk and partition GUIDs.", Command: "sgdisk -G " + newPath})
	case "dos":
		g.step(Step{Text: fmt.Sprintf("Copy %s's partition table to the new disk.", gd.Name),
			Command: "sfdisk -d " + goodPath + " | sfdisk " + newPath,
			Warning: fmt.Sprintf("This overwrites %s's partition table. Mind the order: the disk after the | is the one overwritten.", nd.Name)})
	default:
		g.step(Step{Text: fmt.Sprintf("Partition the new disk like %s: diskyard cannot tell its partition table type, so it writes no command for this.", gd.Name)})
	}
	return partPath(newPath, num)
}

// mdReplace replaces a member of an mdadm array.
//
// Source: mdadm(8) (https://man7.org/linux/man-pages/man8/mdadm.8.html),
// MANAGE MODE: "--fail", "--remove" ("the word detached ... causes all
// devices that are no longer connected to the system to be removed"),
// "--add", and "--replace ... --with" (hot replace: the old member stays in
// the array until the new one is in sync, then is marked faulty). The Linux
// RAID wiki, "Replacing a failed drive".
func mdReplace(g *Guide, rep Report, p *Pool, m *Member, disks []Disk) error {
	g.Docs = []string{"the mdadm(8) manual page, manage mode", "the Linux RAID wiki page Replacing a failed drive"}
	md, err := mdArg(p)
	if err != nil {
		return err
	}
	if !mdRedundant(p.Layout) {
		return g.unsupported(fmt.Sprintf("%s is %s, which keeps no second copy: a failed member cannot be rebuilt. Restore the files from a backup.", p.Name, layoutText(p.Layout)), "the mdadm(8) manual page")
	}
	if p.LastCheck != nil && p.LastCheck.InProgress && p.LastCheck.Kind != "check" {
		return g.unsupported(fmt.Sprintf("%s is rebuilding or reshaping; wait for that to finish before replacing a member.", p.Name), "the mdadm(8) manual page")
	}
	oldPath := ""
	if m.State != "missing" {
		if !devPathRe.MatchString(m.Path) {
			return refuse("member %s has a path diskyard does not put in a command", m.Name)
		}
		oldPath = m.Path
	}
	g.Summary = fmt.Sprintf("Replace %s in mdadm array %s with %s. The array rebuilds onto the new disk while it stays in use.", m.Name, md, diskText(disks[0]))
	g.step(Step{Text: fmt.Sprintf("Connect the new disk, %s, and check its serial number on the label.", diskText(disks[0]))})
	switch m.State {
	case "missing":
		g.step(Step{Text: "Clear the slot of the member that is gone from the array.", Command: "mdadm --manage " + md + " --remove detached"})
	case "failed":
		g.step(Step{Text: "Take the failed member out of the array.", Command: "mdadm --manage " + md + " --remove " + oldPath})
	}
	newMember, err := mdLayoutCopy(g, rep, p, m, disks[0])
	if err != nil {
		return err
	}
	if m.State == "missing" || m.State == "failed" {
		g.step(Step{Text: "Add the new member. The rebuild starts at once.", Command: "mdadm --manage " + md + " --add " + newMember})
	} else {
		g.step(Step{Text: "Add the new member as a spare.", Command: "mdadm --manage " + md + " --add " + newMember})
		g.step(Step{Text: "Copy the old member onto it while the old one stays in the array, so the array keeps its redundancy throughout.",
			Command: "mdadm --manage " + md + " --replace " + oldPath + " --with " + newMember})
	}
	after, err := mdSiblings(g, rep, p, m, disks[0])
	if err != nil {
		return err
	}
	g.step(Step{Text: "Follow the rebuild: the array's line shows recovery and a percentage until it ends with every member up ([UU...]).", Command: "cat /proc/mdstat"})
	if m.State != "missing" && m.State != "failed" {
		g.step(Step{Text: "When it has finished, the old member is marked faulty; take it out of the array.", Command: "mdadm --manage " + md + " --remove " + oldPath})
	}
	for _, s := range after {
		g.step(s)
	}
	g.step(Step{Text: "If the old disk held a boot loader, install it on the new disk as well. Then the old disk can be removed."})
	return nil
}

// mdSiblings writes the steps for the other mdadm arrays that keep a member
// on the same disks as this one (a small boot array beside the data array,
// say). The new disk has just been given the same partitions, and once it
// holds them it is no longer a blank disk diskyard offers, so a second
// sequence could never be asked for: the other arrays are dealt with here.
// It returns the steps that come after the rebuild.
//
// Which arrays those are is read from the healthy member's disk, the one
// the partitions were copied from, so it works when the old disk is gone.
// Source: mdadm(8), MANAGE MODE, as for mdReplace: a member added to an
// array with nothing missing waits as a spare and takes over when a member
// fails or is removed.
func mdSiblings(g *Guide, rep Report, p *Pool, m *Member, nd Disk) ([]Step, error) {
	var good *Member
	for i := range p.Members {
		o := &p.Members[i]
		if o != m && o.State == "healthy" && o.Role == "data" && o.Disk != "" {
			good = o
			break
		}
	}
	if good == nil || good.Name == good.Disk {
		return nil, nil // whole disks: no other array shares them
	}
	newPath, err := kernelPath(nd)
	if err != nil {
		return nil, err
	}
	var after []Step
	for i := range rep.Pools {
		q := &rep.Pools[i]
		if q.Kind != "mdadm" || q.Name == p.Name {
			continue
		}
		var ref, old *Member
		for j := range q.Members {
			o := &q.Members[j]
			switch {
			case o.Disk == "" || o.Name == o.Disk:
			case o.Disk == good.Disk:
				ref = o
			case o.Disk == m.Disk:
				old = o
			}
		}
		if ref == nil {
			continue
		}
		num := strings.TrimPrefix(strings.TrimPrefix(ref.Name, ref.Disk), "p")
		if !partNumRe.MatchString(num) {
			return nil, refuse("cannot tell which partition of %s member %s is", ref.Disk, ref.Name)
		}
		if !mdRedundant(q.Layout) {
			g.step(Step{Text: fmt.Sprintf("Array %s is on the same disks (%s) and is %s, which keeps no second copy; diskyard writes no steps for it. If it lost a member with the old disk, restore it from a backup.", q.Name, ref.Name, layoutText(q.Layout))})
			continue
		}
		md, err := mdArg(q)
		if err != nil {
			return nil, err
		}
		part, err := partPath(newPath, num)
		if err != nil {
			return nil, err
		}
		if old != nil && !devPathRe.MatchString(old.Path) {
			return nil, refuse("member %s has a path diskyard does not put in a command", old.Name)
		}
		switch {
		case old == nil:
			g.step(Step{Text: fmt.Sprintf("Array %s is on the same disks (%s). Give it the new disk's matching partition as well. If %s lost a member with the old disk, its rebuild starts at once; if not, the partition waits as a spare.", q.Name, ref.Name, q.Name),
				Command: "mdadm --manage " + md + " --add " + part})
		case old.State == "failed":
			g.step(Step{Text: fmt.Sprintf("Array %s is on the same disks. Take its failed member out as well.", q.Name), Command: "mdadm --manage " + md + " --remove " + old.Path})
			g.step(Step{Text: fmt.Sprintf("Give %s the new disk's matching partition. Its rebuild starts at once.", q.Name), Command: "mdadm --manage " + md + " --add " + part})
		default:
			g.step(Step{Text: fmt.Sprintf("Array %s still has a working member on the old disk (%s). Give it the new disk's matching partition as a spare.", q.Name, old.Name),
				Command: "mdadm --manage " + md + " --add " + part})
			g.step(Step{Text: fmt.Sprintf("Copy %s's member on the old disk onto it, so that array keeps its redundancy too.", q.Name),
				Command: "mdadm --manage " + md + " --replace " + old.Path + " --with " + part})
			after = append(after, Step{Text: fmt.Sprintf("When %s has finished as well, take its old member out.", q.Name), Command: "mdadm --manage " + md + " --remove " + old.Path})
		}
	}
	return after, nil
}

// mdAdd grows an mdadm array by one disk.
//
// Source: mdadm(8), GROW MODE: "--raid-devices: ... the number of active
// devices in the array"; a device added with --add first becomes a spare,
// and --grow --raid-devices=N+1 makes it active. For RAID 5 and 6 the
// reshape may ask for --backup-file, which must be on a device outside the
// array. The filesystem is grown afterwards: resize2fs(8), xfs_growfs(8).
func mdAdd(g *Guide, rep Report, p *Pool, _ *Member, disks []Disk) error {
	g.Docs = []string{"the mdadm(8) manual page, grow mode", "the resize2fs(8) and xfs_growfs(8) manual pages"}
	md, err := mdArg(p)
	if err != nil {
		return err
	}
	if len(disks) != 1 {
		return refuse("an mdadm array grows one disk at a time; pick one disk")
	}
	active := 0
	for _, o := range p.Members {
		switch {
		case o.State == "missing" || o.State == "failed":
			return g.unsupported(fmt.Sprintf("%s has a failed or missing member; replace that first.", p.Name), "the mdadm(8) manual page")
		case o.Role == "data":
			active++
		}
	}
	if p.LastCheck != nil && p.LastCheck.InProgress {
		return g.unsupported(fmt.Sprintf("%s is busy (a %s is running); wait for it to finish.", p.Name, p.LastCheck.Kind), "the mdadm(8) manual page")
	}
	switch p.Layout {
	case "raid1", "raid5", "raid6":
	default:
		return g.unsupported(fmt.Sprintf("diskyard has no worked-out way to grow a %s array.", layoutText(p.Layout)), "the mdadm(8) manual page, grow mode")
	}
	g.step(Step{Text: fmt.Sprintf("Connect the new disk, %s, and check its serial number.", diskText(disks[0]))})
	newMember, err := mdLayoutCopy(g, rep, p, nil, disks[0])
	if err != nil {
		return err
	}
	n := strconv.Itoa(active + 1)
	g.step(Step{Text: "Add it to the array. Until the next step it is a hot spare.", Command: "mdadm --manage " + md + " --add " + newMember})
	if p.Layout == "raid1" {
		g.Summary = fmt.Sprintf("Make %s a %s-way mirror with %s. It adds no space: every member keeps a full copy. (Leave out the second command to keep the disk as a hot spare instead.)", md, n, diskText(disks[0]))
		g.step(Step{Text: "Make it an active member. The array copies the data onto it.", Command: "mdadm --grow " + md + " --raid-devices=" + n})
		g.step(Step{Text: "Follow the copy until every member is up.", Command: "cat /proc/mdstat"})
		return nil
	}
	g.Summary = fmt.Sprintf("Grow %s from %d to %s members with %s. The reshape rewrites the whole array and takes many hours; the array stays in use.", md, active, n, diskText(disks[0]))
	g.step(Step{Text: "Make it an active member and start the reshape. If mdadm asks for a backup file, run it again with --backup-file= and a path on a disk outside the array.",
		Command: "mdadm --grow " + md + " --raid-devices=" + n,
		Warning: "Do not stop the array or power off during the reshape."})
	g.step(Step{Text: "Follow the reshape until it has finished.", Command: "cat /proc/mdstat"})
	g.step(Step{Optional: true, Text: "Then grow the filesystem, if it is ext4 and sits directly on the array (not on LVM or a partition of it).", Command: "resize2fs " + md})
	if SafeMountpoint(p.Mountpoint) && p.Mountpoint != "" {
		g.step(Step{Optional: true, Text: "Or, if it is XFS.", Command: "xfs_growfs " + p.Mountpoint})
	}
	return nil
}

// btrfsProfiles splits the pool's profile text into its data and metadata
// profiles; "" when it is mid-conversion or not known.
func btrfsProfiles(s string) (data, meta string) {
	known := func(p string) bool {
		switch p {
		case "single", "dup", "raid0", "raid1", "raid1c3", "raid1c4", "raid10", "raid5", "raid6":
			return true
		}
		return false
	}
	if known(s) {
		return s, s
	}
	if d, m, ok := strings.Cut(s, ", "); ok {
		d, m = strings.TrimPrefix(d, "data "), strings.TrimPrefix(m, "metadata ")
		if known(d) && known(m) {
			return d, m
		}
	}
	return "", ""
}

func btrfsMountArg(p *Pool) (string, error) {
	if p.Mountpoint == "" {
		return "", refuse("Btrfs filesystem %s is not mounted; diskyard only writes out steps for a mounted one", p.Name)
	}
	if !SafeMountpoint(p.Mountpoint) {
		return "", refuse("Btrfs filesystem %s is mounted at a path diskyard does not put in a command", p.Name)
	}
	return p.Mountpoint, nil
}

// btrfsReplace replaces one device of a Btrfs filesystem.
//
// Sources: btrfs-replace(8)
// (https://btrfs.readthedocs.io/en/latest/btrfs-replace.html): "btrfs
// replace start [options] <srcdev>|<devid> <targetdev> <path>"; "-r: only
// read from <srcdev> if no other zero-defect mirror exists"; a missing
// device is named by its devid; the target must be at least as large as the
// source, and is resized with "btrfs filesystem resize <devid>:max <path>"
// when larger. Volume management
// (https://btrfs.readthedocs.io/en/latest/Volume-management.html) and
// mount options ("degraded"): a filesystem with a missing device mounts
// only with -o degraded, and while degraded new chunks may be written with
// the single profile, converted back with "btrfs balance start
// -dconvert=<profile>,soft -mconvert=<profile>,soft" (btrfs-balance(8),
// "soft" skips chunks already in the target profile). btrfs replace is the
// documented way; device add plus device remove missing is slower and is
// not written out.
func btrfsReplace(g *Guide, rep Report, p *Pool, m *Member, disks []Disk) error {
	g.Docs = []string{"the btrfs-replace(8) manual page", "the Btrfs documentation, Volume management", "the btrfs-balance(8) manual page"}
	mount, err := btrfsMountArg(p)
	if err != nil {
		return err
	}
	data, meta := btrfsProfiles(p.Profile)
	redundant := data != "" && data != "single" && data != "raid0" && data != "dup" && meta != "single" && meta != "raid0" && meta != "dup"
	if m.Devid == nil {
		return refuse("member %s has no device id", m.Name)
	}
	devid := strconv.FormatInt(*m.Devid, 10)
	newPath, err := stablePath(disks[0])
	if err != nil {
		return err
	}
	g.Summary = fmt.Sprintf("Replace %s in Btrfs filesystem %s with %s. Btrfs copies the data onto the new disk while the filesystem stays in use.", m.Name, p.Name, diskText(disks[0]))
	g.step(Step{Text: fmt.Sprintf("Connect the new disk, %s, and check its serial number on the label.", diskText(disks[0]))})
	if m.State == "missing" {
		if !redundant {
			return g.unsupported(fmt.Sprintf("%s keeps one copy of its data (%s), so what was on the missing device is gone; reconnect it if you can, otherwise restore from a backup.", p.Name, layoutText(p.Profile)),
				"the Btrfs documentation, Volume management")
		}
		var present string
		for _, o := range p.Members {
			if o.State != "missing" && devPathRe.MatchString(o.Path) {
				present = o.Path
				break
			}
		}
		if present != "" {
			g.step(Step{Optional: true,
				Text:    "Only if the filesystem is no longer mounted (after a reboot it does not mount on its own while a device is missing): mount it degraded first.",
				Command: "mount -o degraded " + present + " " + mount})
		}
		g.step(Step{Text: "Replace the missing device, by its id, with the new disk. The copy runs in the background.",
			Command: "btrfs replace start " + devid + " " + newPath + " " + mount,
			Warning: "This erases " + disks[0].Name + "."})
	} else {
		if !devPathRe.MatchString(m.Path) {
			return refuse("member %s has a path diskyard does not put in a command", m.Name)
		}
		cmd := "btrfs replace start "
		text := "Replace the old device with the new disk. The copy runs in the background."
		if redundant {
			cmd += "-r "
			text = "Replace the old device with the new disk, reading from the other copy where there is one (-r), as the old disk may give errors. The copy runs in the background."
		}
		g.step(Step{Text: text, Command: cmd + m.Path + " " + newPath + " " + mount, Warning: "This erases " + disks[0].Name + "."})
	}
	g.step(Step{Text: "Follow the copy until it says finished.", Command: "btrfs replace status " + mount})
	if m.State == "missing" {
		g.step(Step{Text: "While it ran degraded, Btrfs may have written new data with one copy only. This converts any such chunks back; it skips the ones already right.",
			Command: "btrfs balance start -dconvert=" + data + ",soft -mconvert=" + meta + ",soft " + mount})
	}
	g.step(Step{Optional: true, Text: "If the new disk is larger than the old one, let Btrfs use all of it.", Command: "btrfs filesystem resize " + devid + ":max " + mount})
	return nil
}

// btrfsAdd adds a device to a Btrfs filesystem.
//
// Sources: btrfs-device(8) (https://btrfs.readthedocs.io/en/latest/btrfs-device.html):
// "btrfs device add [options] <device> [<device>...] <path>", which refuses
// a device with a filesystem on it unless -f (never generated); Volume
// management: after adding, "btrfs balance start" spreads existing data
// over the new device, and converting profiles is "btrfs balance start
// -dconvert=raid1 -mconvert=raid1 <path>" (btrfs-balance(8)). A balance
// without filters asks for --full-balance.
func btrfsAdd(g *Guide, rep Report, p *Pool, _ *Member, disks []Disk) error {
	g.Docs = []string{"the btrfs-device(8) manual page", "the btrfs-balance(8) manual page", "the Btrfs documentation, Volume management"}
	mount, err := btrfsMountArg(p)
	if err != nil {
		return err
	}
	var paths, names []string
	for _, d := range disks {
		s, err := stablePath(d)
		if err != nil {
			return err
		}
		paths, names = append(paths, s), append(names, diskText(d))
	}
	for _, o := range p.Members {
		if o.State == "missing" {
			return g.unsupported(fmt.Sprintf("%s has a missing device; replace that first.", p.Name), "the btrfs-replace(8) manual page")
		}
	}
	data, meta := btrfsProfiles(p.Profile)
	g.Summary = fmt.Sprintf("Add %s to Btrfs filesystem %s. The space is usable at once.", listText(names), p.Name)
	g.step(Step{Text: "Connect the new disk and check its serial number."})
	g.step(Step{Text: "Add it to the filesystem.", Command: "btrfs device add " + strings.Join(paths, " ") + " " + mount,
		Warning: "This erases " + listText(g.Disks) + "."})
	if (data == "single" || data == "dup") && (meta == "single" || meta == "dup") && len(p.Members)+len(disks) >= 2 {
		g.step(Step{Optional: true,
			Text:    "Now that there are two devices, you can keep two copies of everything (raid1), so the filesystem survives one disk failing. This rewrites all data and takes hours; the filesystem stays in use.",
			Command: "btrfs balance start -dconvert=raid1 -mconvert=raid1 " + mount})
	} else {
		g.step(Step{Optional: true,
			Text:    "Spread the data already written over the new device as well. Without it, only new writes use it. This rewrites all data and takes hours; the filesystem stays in use.",
			Command: "btrfs balance start --full-balance " + mount})
	}
	g.step(Step{Text: "Check the devices and space.", Command: "btrfs filesystem show " + mount})
	return nil
}

// snapraidDir is the directory a SnapRAID disk is mounted at: a data
// disk's path, a parity file's directory.
func snapraidDir(m *Member) (string, error) {
	dir := strings.TrimSuffix(m.Path, "/")
	if m.Role == "parity" {
		dir = path.Dir(m.Path)
	}
	if strings.Contains(m.Path, ",") || !SafeMountpoint(dir) || dir == "/" {
		return "", refuse("The path of SnapRAID disk %s, %s, is not one diskyard puts in a command", m.Name, m.Path)
	}
	return dir, nil
}

// snapraidReplace recovers a failed SnapRAID disk onto a new one.
//
// Source: the SnapRAID manual (https://www.snapraid.it/manual), "Recovering":
// stop syncs and scrubs; point the disk's data or parity option at the new
// disk ("update the appropriate parity option" for parity); "snapraid -d
// NAME -l fix.log fix", where a parity disk's name is "parity", "2-parity"
// and so on; optionally "snapraid -d NAME -a check"; then "snapraid sync",
// after which the fix cannot be run again. Mounting the new disk where the
// old one was keeps the configuration line unchanged.
func snapraidReplace(g *Guide, rep Report, p *Pool, m *Member, disks []Disk) error {
	g.Docs = []string{"the SnapRAID manual, section Recovering"}
	name := m.Name
	if m.Role == "parity" {
		if !parityKeyRe.MatchString(name) {
			return refuse("Name %s is not a parity name diskyard puts in a command", name)
		}
	} else if !snapraidNameRe.MatchString(name) {
		return refuse("Name %s is not a disk name diskyard puts in a command", name)
	}
	dir, err := snapraidDir(m)
	if err != nil {
		return err
	}
	key := "data " + name
	if m.Role == "parity" {
		key = name
	}
	g.Summary = fmt.Sprintf("Recover SnapRAID disk %s onto %s: SnapRAID rebuilds its files from parity and the other disks.", name, diskText(disks[0]))
	g.step(Step{Text: "Stop scheduled snapraid sync and scrub runs until this is done.",
		Warning: "A sync before the fix makes the lost files unrecoverable."})
	g.step(Step{Text: fmt.Sprintf("Partition and format the new disk, %s, with the filesystem your other SnapRAID disks use, and mount it at %s, where the old disk was (in /etc/fstab too, by UUID).", diskText(disks[0]), dir),
		Warning: "Formatting erases " + disks[0].Name + "."})
	g.step(Step{Text: "Its line in the SnapRAID configuration stays as it is.", File: snapraidConf, Line: key + " " + m.Path})
	g.step(Step{Text: "Rebuild the lost files onto the new disk. It takes a long time; fix.log lists what it did, and files it could not recover are renamed with .unrecoverable. You can run it again until the next sync.",
		Command: "snapraid -d " + name + " -l fix.log fix"})
	if m.Role != "parity" {
		g.step(Step{Optional: true, Text: "Check the recovered files against their hashes. This takes a long time too.", Command: "snapraid -d " + name + " -a check"})
	}
	g.step(Step{Text: "Bring parity up to date, then turn the scheduled runs back on.", Command: "snapraid sync",
		Warning: "After this the fix cannot be run again."})
	return nil
}

// snapraidAdd adds a data disk to a SnapRAID array.
//
// Source: the SnapRAID manual, "data NAME DIR": "You should use one option
// for each data disk"; disks can be added at any time, followed by a sync.
// The FAQ: every parity disk must be at least as large as the largest data
// disk. A new parity level ("2-parity" and so on, then "snapraid -F sync")
// is not written out here: its file path is a choice of the person's.
func snapraidAdd(g *Guide, rep Report, p *Pool, _ *Member, disks []Disk) error {
	g.Docs = []string{"the SnapRAID manual, options data and parity", "the SnapRAID FAQ"}
	if len(disks) != 1 {
		return refuse("pick one disk")
	}
	taken := map[string]bool{}
	var parent string
	var parity []int64
	for i := range p.Members {
		o := &p.Members[i]
		taken[o.Name] = true
		if o.Role == "parity" {
			if d := diskByName(rep, o.Disk); d != nil && d.SizeBytes != nil {
				parity = append(parity, *d.SizeBytes)
			}
			continue
		}
		if dir, err := snapraidDir(o); err == nil && parent == "" {
			parent = path.Dir(dir)
		}
	}
	if parent == "" || parent == "/" {
		parent = "/mnt"
	}
	name := ""
	for i := 1; i < 1000 && name == ""; i++ {
		if n := "d" + strconv.Itoa(i); !taken[n] {
			name = n
		}
	}
	dir := path.Join(parent, name)
	if !SafeMountpoint(dir) {
		return refuse("cannot make a mount point under %s", parent)
	}
	g.Summary = fmt.Sprintf("Add %s to the SnapRAID array as data disk %s.", diskText(disks[0]), name)
	for _, s := range parity {
		if disks[0].SizeBytes != nil && *disks[0].SizeBytes > s {
			g.step(Step{Text: "This disk is larger than a parity disk. Every parity disk must be at least as large as the largest data disk, so parity will not fit what this disk can hold.",
				Warning: "Replace the parity disk with a larger one first, or fill this disk no further than the parity disk's size."})
			break
		}
	}
	g.step(Step{Text: fmt.Sprintf("Partition and format the new disk, %s, with the filesystem your other SnapRAID disks use, and mount it at %s (or another empty directory; change the line below to match). Add it to /etc/fstab by UUID.", diskText(disks[0]), dir),
		Warning: "Formatting erases " + disks[0].Name + "."})
	g.step(Step{Text: "Add this line to the SnapRAID configuration, after the other data lines.", File: snapraidConf, Line: "data " + name + " " + dir + "/"})
	g.step(Step{Text: "Bring parity up to date with the new disk.", Command: "snapraid sync"})
	return nil
}

// mergerfsReplace: mergerfs keeps no second copy, so there is nothing to
// rebuild from. Source: the mergerfs documentation
// (https://trapexit.github.io/mergerfs/latest/), which describes it as a
// union filesystem with no redundancy; its runtime interface changes
// branches with setfattr, which does not last past a remount.
func mergerfsReplace(g *Guide, rep Report, p *Pool, m *Member, disks []Disk) error {
	for _, o := range rep.Pools {
		if o.Kind == "snapraid" {
			return g.unsupported(fmt.Sprintf("mergerfs keeps no copy of its own. If %s is also a SnapRAID disk, recover it with SnapRAID's steps (choose the SnapRAID array's member), then mount it where the old disk was so mergerfs finds it again.", m.Name),
				"the SnapRAID manual, section Recovering", "the mergerfs documentation")
		}
	}
	return g.unsupported("mergerfs keeps no copy of its own: the files on a failed branch are gone unless a backup has them. Copy what you can from the old disk, mount the new disk where the old one was, and restore the rest from a backup. diskyard writes no commands for this.",
		"the mergerfs documentation")
}

// mergerfsAdd: the branch list is in a line the person wrote (fstab or a
// unit), which diskyard does not edit and cannot see whole; the new branch
// list is shown for them to put there. Source: the mergerfs documentation,
// branches option ("a colon-delimited list of paths").
func mergerfsAdd(g *Guide, rep Report, p *Pool, _ *Member, disks []Disk) error {
	g.Docs = []string{"the mergerfs documentation, options branches and runtime interface"}
	if len(disks) != 1 {
		return refuse("pick one disk")
	}
	var branches []string
	parent := ""
	for _, o := range p.Members {
		b := o.Name
		if !SafeMountpoint(b) || strings.ContainsAny(b, ":=") {
			return g.unsupported("Some branches of this pool are written in a way diskyard does not reproduce (a glob or an option); add the new disk's mount point to the branch list yourself.", "the mergerfs documentation, option branches")
		}
		branches = append(branches, b)
		if parent == "" {
			parent = path.Dir(b)
		}
	}
	if parent == "" || parent == "/" {
		parent = "/mnt"
	}
	dir := ""
	for i := len(branches) + 1; i < 1000 && dir == ""; i++ {
		c := path.Join(parent, "disk"+strconv.Itoa(i))
		if !contains(branches, c) {
			dir = c
		}
	}
	g.Summary = fmt.Sprintf("Add %s to mergerfs pool %s as a new branch.", diskText(disks[0]), p.Name)
	g.step(Step{Text: fmt.Sprintf("Partition and format the new disk, %s, and mount it at %s (or another empty directory; change the list below to match). Add it to /etc/fstab by UUID.", diskText(disks[0]), dir),
		Warning: "Formatting erases " + disks[0].Name + "."})
	g.step(Step{Text: "In the line that mounts the pool (usually in /etc/fstab), make the branch list this. A change made at run time with setfattr does not last past a remount.",
		File: "/etc/fstab", Line: strings.Join(append(branches, dir), ":")})
	g.step(Step{Text: "Then unmount the pool and mount it again, when nothing is using it, so mergerfs reads the new list."})
	return nil
}

// lvmGuide: not worked out. lvmraid(7) DEVICE FAILURE (lvconvert --repair,
// lvconvert --replace), vgreduce(8) --removemissing (whose --force drops
// the logical volumes on the missing device) and pvmove(8) cover it, and the
// right sequence depends on each logical volume's layout.
func lvmGuide(g *Guide, rep Report, p *Pool, _ *Member, _ []Disk) error {
	return g.unsupported("diskyard does not write out LVM steps: what to run depends on each logical volume's layout, and the wrong command on a volume group with a missing disk drops data. Read these first.",
		"the lvmraid(7) manual page, section DEVICE FAILURE", "the vgextend(8), pvmove(8) and vgreduce(8) manual pages")
}
