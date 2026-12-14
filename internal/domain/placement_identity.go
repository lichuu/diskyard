package domain

import (
	"fmt"
	"strings"
)

// Placement identity. An approved assignment records what an admin accepted a
// directory in a placement tier to sit on; an observed assignment is the same
// set of facts read from the machine again. CompareAssignment answers one
// question: is the storage underneath that directory still the approved
// storage?
//
// Kernel names are never identity. The disk called sdb1 in one boot can be
// sdc1 in the next, and md or device-mapper names move as things assemble, so
// identity comes from the filesystem's own UUID or dataset id plus the stable
// hardware ids of the devices holding it — a by-id name or WWN, a serial, and
// a capacity cross-check. A device name, a serial, a pool label or a
// filesystem UUID on its own never settles it. Anything that cannot be
// confirmed is not the same storage.

// ApprovedAssignment is the approved storage under one directory: which
// filesystem or dataset, which pool, which devices, and the directory itself.
type ApprovedAssignment struct {
	// DirPath is the directory in the placement tier, e.g. /srv/imports.
	DirPath string `json:"dirPath"`
	// MountPoint is the mount the directory was on when it was approved:
	// DirPath itself where the directory is its own mount, or the mount point
	// of the filesystem holding it where it is a folder or subvolume inside
	// one. MountSource is what that mount names its source, such as
	// /dev/sdb1, /dev/md1p1 or tank/data.
	MountPoint  string `json:"mountPoint,omitempty"`
	MountSource string `json:"mountSource,omitempty"`
	// FSType and FSUUID name the filesystem: ext4, xfs, btrfs or zfs, with
	// the filesystem UUID, or for ZFS the dataset's own GUID. A filesystem
	// that reports no UUID cannot be confirmed as the approved one.
	FSType string `json:"fsType,omitempty"`
	FSUUID string `json:"fsUuid,omitempty"`
	// FSLabel and PoolName are names a person gave. They are kept so a report
	// can show them; they never decide identity.
	FSLabel  string `json:"fsLabel,omitempty"`
	PoolName string `json:"poolName,omitempty"`
	// Dataset is the part of the filesystem the directory is bound to: a
	// Btrfs subvolume path, a ZFS dataset, or an LVM volume. DatasetID is its
	// unchanging id: a Btrfs subvolume number, a ZFS GUID, an LVM UUID.
	Dataset   string `json:"dataset,omitempty"`
	DatasetID string `json:"datasetId,omitempty"`
	// PoolKind is single, btrfs, zms, mdadm or lvm. PoolID is the pool's own
	// id: an md array UUID, a volume group UUID, a ZFS pool GUID.
	PoolKind string `json:"poolKind,omitempty"`
	PoolID   string `json:"poolId,omitempty"`
	// Members are the devices the pool is built from.
	Members []AssignmentMember `json:"members,omitempty"`
	// DirDevice and DirInode pin the directory by handle. Only DirInode
	// answers "is this the approved folder": the kernel numbers DirDevice per
	// mount, and that number changes on every remount.
	DirDevice uint64 `json:"dirDevice,omitempty"`
	DirInode  uint64 `json:"dirInode,omitempty"`
}

// AssignmentMember is one device of a pool, named by hardware ids.
type AssignmentMember struct {
	// KernelName and DevicePath are what the device was called at the time,
	// for reports. Identity uses the ids below.
	KernelName string `json:"kernelName,omitempty"`
	DevicePath string `json:"devicePath,omitempty"`
	// ByID is the /dev/disk/by-id name of the whole disk, or its WWN where
	// the machine has no by-id links. Serial and SizeBytes cross-check it.
	ByID      string `json:"byId,omitempty"`
	WWN       string `json:"wwn,omitempty"`
	Serial    string `json:"serial,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	// Absent marks a slot the pool says it has and that holds no device now,
	// such as a Btrfs or md member that has gone.
	Absent bool `json:"absent,omitempty"`
}

// ObservedAssignment is what the machine says about a directory right now: the
// same facts as an ApprovedAssignment, read again, plus what only a live
// system can say.
type ObservedAssignment struct {
	ApprovedAssignment
	// Found is true when the directory was read and the filesystem under it
	// was named at all.
	Found bool `json:"found"`
	// OwnMount is true when the directory is itself the mount point rather
	// than a folder inside a mount above it.
	OwnMount bool `json:"ownMount"`
	// ReadOnly is the mount's read-only state as the kernel reports it.
	ReadOnly bool `json:"readOnly"`
	// PoolDegraded is what the pool itself reports: a Btrfs, md, LVM or ZFS
	// pool missing one of its own devices.
	PoolDegraded bool `json:"poolDegraded,omitempty"`
	// Clones names other devices showing the same filesystem UUID as the one
	// found, which is what a copied filesystem looks like.
	Clones []string `json:"clones,omitempty"`
	// Problem says what could not be read, such as a directory that is not a
	// directory or a pool tool that is not installed. Anything the machine
	// cannot answer is not a confirmation, so a comparison of an assignment
	// with a problem is never the same storage.
	Problem string `json:"problem,omitempty"`
}

// VerdictKind answers "is this still the approved storage".
type VerdictKind string

const (
	// VerdictSame: the approved filesystem or dataset, on the approved
	// devices, whatever the kernel calls them now.
	VerdictSame VerdictKind = "same"
	// VerdictMissing: nothing could be read at all — no directory, or a
	// folder with no filesystem under it.
	VerdictMissing VerdictKind = "missing"
	// VerdictWrong: a different filesystem or device at the same path,
	// including one that was reformatted and a different subvolume.
	VerdictWrong VerdictKind = "wrong"
	// VerdictAmbiguous: the machine's facts do not single out one device, as
	// when two devices carry the same filesystem UUID.
	VerdictAmbiguous VerdictKind = "ambiguous"
	// VerdictDegraded: the approved pool with a member missing, holding less
	// redundancy than approved.
	VerdictDegraded VerdictKind = "degraded"
	// VerdictReadOnly: the approved storage, mounted read-only.
	VerdictReadOnly VerdictKind = "read-only"
	// VerdictNotMounted: the path is on the filesystem above it, so the
	// approved mount is not there at all.
	VerdictNotMounted VerdictKind = "not-mounted"
)

// Verdict is the answer with its reason in plain language, naming what was
// approved and what was found.
type Verdict struct {
	Kind   VerdictKind `json:"kind"`
	Reason string      `json:"reason"`
	// Expected and Observed are short identity summaries so a view can show
	// the two side by side without parsing Reason.
	Expected string `json:"expected,omitempty"`
	Observed string `json:"observed,omitempty"`
}

// CompareAssignment answers whether observed is the storage approved for a
// directory. Both sides are values; nothing here reaches out to the system, so
// the answer is reproducible from the two alone.
func CompareAssignment(approved ApprovedAssignment, observed ObservedAssignment) Verdict {
	expected := describeAssignment(approved)
	found := describeAssignment(observed.ApprovedAssignment)
	if observed.MountPoint != "" {
		found += " at " + observed.MountPoint
	}
	say := func(kind VerdictKind, format string, args ...any) Verdict {
		return Verdict{Kind: kind, Reason: fmt.Sprintf(format, args...), Expected: expected, Observed: found}
	}

	if a, b := approved.DirPath, observed.DirPath; a != "" && b != "" && a != b {
		return say(VerdictAmbiguous, "The approved assignment is for %s, which was compared with %s, so nothing can be said about either.", a, b)
	}
	if observed.Problem != "" {
		return say(VerdictAmbiguous, "The storage under %s could not be checked: %s. The approved %s is neither confirmed nor ruled out.", orNone(observed.DirPath, approved.DirPath), observed.Problem, expected)
	}
	if !observed.Found {
		return say(VerdictMissing, "%s holds no readable filesystem, so it cannot be the approved %s.", orNone(observed.DirPath, approved.DirPath), expected)
	}

	diff, unknown := filesystemDifference(approved, observed)
	if diff != "" || unknown != "" {
		if !observed.OwnMount {
			return say(VerdictNotMounted, "%s sits on %s, the filesystem above it, so the approved %s is not mounted there.", observed.DirPath, found, expected)
		}
		if unknown != "" {
			return say(VerdictAmbiguous, "What is mounted at %s cannot be matched with the approved %s: %s.", observed.MountPoint, expected, unknown)
		}
		return say(VerdictWrong, "%s is mounted at %s, which is not the approved %s: %s.", found, observed.MountPoint, expected, diff)
	}

	if len(observed.Clones) > 0 {
		return say(VerdictAmbiguous, "%s show the same %s uuid %s as %s, so one of them cannot be told from the approved filesystem. A copy looks exactly like the original.",
			quoteList(observed.Clones), fsName(observed.FSType), observed.FSUUID, observed.MountPoint)
	}
	if bare := devicesWithoutStableID(observed.Members); bare != "" {
		return say(VerdictAmbiguous, "%s is mounted at %s, but %s reports no by-id name, WWN or serial, so its hardware identity cannot be confirmed and a filesystem uuid on its own is not enough.",
			found, observed.MountPoint, bare)
	}
	if moved := resizedDevices(approved, observed); moved != "" {
		return say(VerdictWrong, "%s is mounted at %s, but %s — a device of another capacity is not the approved device.", found, observed.MountPoint, moved)
	}
	if extra := unexpectedDevices(approved, observed); extra != "" {
		return say(VerdictWrong, "%s is mounted at %s, but %s is not a device of the approved %s. Approved devices: %s. Found: %s.",
			found, observed.MountPoint, extra, poolName(approved.PoolKind), deviceList(approved.Members), deviceList(observed.Members))
	}
	if gone := missingDevices(approved, observed); gone != "" {
		present, missing, total := deviceCount(approved, observed)
		return say(VerdictDegraded, "%s is mounted at %s with %d of its devices gone (%s): %d of %d present, so it holds less redundancy than approved.",
			found, observed.MountPoint, missing, gone, present, total)
	}
	if observed.ReadOnly {
		return say(VerdictReadOnly, "%s is mounted at %s read-only, so nothing can be written to it or moved onto it.", found, observed.MountPoint)
	}
	if approved.DirInode != 0 && observed.DirInode != 0 && approved.DirInode != observed.DirInode {
		return say(VerdictWrong, "%s is mounted at %s, but the directory there is not the approved one: inode %d, approved inode %d.",
			found, observed.MountPoint, observed.DirInode, approved.DirInode)
	}

	reason := "Approved storage is mounted at " + observed.MountPoint + ": " + found + " on the approved devices"
	if renamed := renamedDevices(approved, observed); renamed != "" {
		reason += ", now under other kernel names (" + renamed + ")"
	}
	return say(VerdictSame, "%s.", reason)
}

// filesystemDifference compares what both sides say the filesystem is: its
// type, its own UUID or dataset GUID, and the subvolume or dataset inside it.
// It returns a description of the difference or, where one side has no value
// to compare, why no answer is possible. Pool and filesystem labels are names,
// so they are not compared.
func filesystemDifference(a ApprovedAssignment, o ObservedAssignment) (diff, unknown string) {
	if a.FSType == "" || o.FSType == "" {
		return "", "one side reports no filesystem type"
	}
	if !sameToken(a.FSType, o.FSType) {
		return "the filesystem type is " + fsName(o.FSType) + ", approved " + fsName(a.FSType), ""
	}
	if a.FSUUID == "" || o.FSUUID == "" {
		return "", "one side reports no filesystem uuid or dataset id"
	}
	if !sameToken(a.FSUUID, o.FSUUID) {
		return "the filesystem uuid is " + o.FSUUID + ", approved " + a.FSUUID, ""
	}
	if a.Dataset != o.Dataset || !sameToken(a.DatasetID, o.DatasetID) {
		return "the " + datasetKind(a) + " is " + datasetName(o.Dataset, o.DatasetID) + ", approved " + datasetName(a.Dataset, a.DatasetID), ""
	}
	return "", ""
}

// datasetKind names what kind of subtree a directory is bound to, for reasons.
func datasetKind(a ApprovedAssignment) string {
	switch a.PoolKind {
	case "zfs":
		return "dataset"
	case "lvm":
		return "volume"
	default:
		return "subvolume"
	}
}

// datasetName names a subvolume or dataset with its id, which is what the pool
// tools print and what an operator compares.
func datasetName(dataset, id string) string {
	switch {
	case dataset != "" && id != "":
		return dataset + " (" + id + ")"
	case dataset != "":
		return dataset
	default:
		return orNone(id)
	}
}

// sameToken compares identity values ignoring case: udev, blkid and the pool
// tools disagree about upper and lower case for some filesystems.
func sameToken(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// devicesWithoutStableID names the devices found that carry no stable id,
// which is why a filesystem uuid alone is never enough.
func devicesWithoutStableID(ms []AssignmentMember) string {
	var out []string
	for _, m := range ms {
		if m.Absent || memberIDs(m) != "" {
			continue
		}
		out = append(out, orNone(orNone(m.DevicePath, m.KernelName), "a device"))
	}
	return quoteList(out)
}

// resizedDevices names an approved device that is back with another capacity:
// the same hardware id, a different size.
func resizedDevices(a ApprovedAssignment, o ObservedAssignment) string {
	var out []string
	for _, want := range a.Members {
		i := findDeviceByUniqueID(o.Members, want)
		if i < 0 {
			continue
		}
		if got := o.Members[i]; want.SizeBytes != 0 && got.SizeBytes != 0 && want.SizeBytes != got.SizeBytes {
			out = append(out, describeDevice(got)+" now holds "+sizeText(got.SizeBytes)+", approved "+sizeText(want.SizeBytes))
		}
	}
	return quoteList(out)
}

// unexpectedDevices names a device the pool holds now that the approved pool
// does not: something was put in, not only taken out.
func unexpectedDevices(a ApprovedAssignment, o ObservedAssignment) string {
	var out []string
	for _, m := range o.Members {
		if m.Absent || findDevice(a.Members, m) >= 0 {
			continue
		}
		out = append(out, describeDevice(m))
	}
	return quoteList(out)
}

// missingDevices names an approved device the pool no longer holds.
func missingDevices(a ApprovedAssignment, o ObservedAssignment) string {
	var out []string
	for _, m := range a.Members {
		if findDevice(o.Members, m) < 0 {
			out = append(out, describeDevice(m))
		}
	}
	if len(out) == 0 && o.PoolDegraded {
		return "the pool reports one of its own devices missing"
	}
	return quoteList(out)
}

// deviceCount counts the pool as it stands: how many approved devices are
// there, how many are gone and how many the pool should have. A slot the pool
// itself reports as empty counts once, whether or not the approved list named
// it, so the numbers a reason quotes always add up.
func deviceCount(a ApprovedAssignment, o ObservedAssignment) (present, gone, total int) {
	for _, m := range a.Members {
		if findDevice(o.Members, m) >= 0 {
			present++
		} else {
			gone++
		}
	}
	if empty := emptySlots(o.Members); empty > gone {
		gone = empty
	}
	return present, gone, present + gone
}

func emptySlots(ms []AssignmentMember) int {
	var n int
	for _, m := range ms {
		if m.Absent {
			n++
		}
	}
	return n
}

// renamedDevices describes approved devices that are back under other kernel
// names, which changes nothing about what they are.
func renamedDevices(a ApprovedAssignment, o ObservedAssignment) string {
	var out []string
	for _, want := range a.Members {
		i := findDevice(o.Members, want)
		if i < 0 || want.KernelName == "" || o.Members[i].KernelName == "" {
			continue
		}
		if !sameToken(want.KernelName, o.Members[i].KernelName) {
			out = append(out, want.KernelName+" is now "+o.Members[i].KernelName)
		}
	}
	return quoteList(out)
}

// findDevice returns the index of the device that is the same hardware as
// want. Kernel names play no part, so a renumbered disk is still the disk it
// was, and a device that reports no ids at all is never matched.
func findDevice(list []AssignmentMember, want AssignmentMember) int {
	for i, m := range list {
		if !m.Absent && sameDevice(m, want) {
			return i
		}
	}
	return -1
}

// findDeviceByUniqueID matches on a shared unique id alone, ignoring
// capacity, so a size change can be reported as one.
func findDeviceByUniqueID(list []AssignmentMember, want AssignmentMember) int {
	for i, m := range list {
		if m.Absent {
			continue
		}
		if sameID(m.ByID, want.ByID) || sameID(m.WWN, want.WWN) || sameID(m.Serial, want.Serial) {
			return i
		}
	}
	return -1
}

// sameDevice reports two records as the same hardware when they share a by-id
// name, a WWN or a serial and agree on capacity. Agreeing on size alone is two
// different disks of one model.
func sameDevice(a, b AssignmentMember) bool {
	if a.SizeBytes != 0 && b.SizeBytes != 0 && a.SizeBytes != b.SizeBytes {
		return false
	}
	return sameID(a.ByID, b.ByID) || sameID(a.WWN, b.WWN) || sameID(a.Serial, b.Serial)
}

// sameID compares one kind of hardware id; a missing id never matches.
func sameID(a, b string) bool { return a != "" && b != "" && sameToken(a, b) }

// memberIDs joins a device's stable ids, for reasons.
func memberIDs(m AssignmentMember) string {
	var ids []string
	for _, s := range []string{m.ByID, m.WWN, m.Serial} {
		if s != "" {
			ids = append(ids, s)
		}
	}
	return strings.Join(ids, ", ")
}

func describeDevice(m AssignmentMember) string {
	name := orNone(orNone(m.DevicePath, m.KernelName), "a device")
	if m.Absent {
		return name + " (gone)"
	}
	if ids := memberIDs(m); ids != "" {
		return name + " (" + ids + ", " + sizeText(m.SizeBytes) + ")"
	}
	return name + " (no stable id)"
}

// describeAssignment summarizes an assignment as one plain line naming the
// filesystem, the pool and the devices, so a reason can quote it.
func describeAssignment(a ApprovedAssignment) string {
	s := fsName(a.FSType) + " " + orNone(a.FSUUID)
	if a.Dataset != "" || a.DatasetID != "" {
		s += " " + datasetKind(a) + " " + datasetName(a.Dataset, a.DatasetID)
	}
	// A lone device is not a pool worth naming.
	if a.PoolKind != "" && a.PoolKind != "single" && (a.PoolName != "" || a.PoolID != "") {
		s += " in " + poolName(a.PoolKind) + " " + orNone(a.PoolName, a.PoolID)
	}
	return s + " [" + deviceList(a.Members) + "]"
}

func deviceList(ms []AssignmentMember) string {
	if len(ms) == 0 {
		return "no devices"
	}
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, describeDevice(m))
	}
	return strings.Join(out, ", ")
}

// quoteList joins names into readable English.
func quoteList(s []string) string {
	switch len(s) {
	case 0:
		return ""
	case 1:
		return s[0]
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

func fsName(t string) string {
	if t == "" {
		return "no filesystem"
	}
	return t
}

func poolName(kind string) string {
	switch kind {
	case "", "single":
		return "single device"
	default:
		return kind + " pool"
	}
}

func orNone(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return "unknown"
}

// sizeText renders a capacity in the units an operator reads. internal/alerts
// is unexported there, and identity reasons need one.
func sizeText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
