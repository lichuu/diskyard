package driver

// Taking over disks that already hold files, without formatting them.
//
// adopt_disk works in two stages. readonly mounts one filesystem by its UUID
// at a folder, read-only and without replaying its journal or log, and
// writes nothing: not to the disk, not to /etc/fstab. The person looks at
// their files. readwrite, a separate plan, mounts the same filesystem
// read-write from a new /etc/fstab line, so it is mounted at every boot and
// can join a mergerfs pool or a SnapRAID array as it is. release_disk takes
// either stage back. A SnapRAID array keeps such a disk's files when the
// request names it in Keep; a data disk that holds files is never formatted.

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"diskyard/internal/domain"
)

// procMount is one line of /proc/mounts.
type procMount struct {
	Source, Target, FSType string
	Options                []string
}

func (m procMount) readOnly() bool { return slices.Contains(m.Options, "ro") }

// parseProcMounts reads /proc/mounts.
func parseProcMounts(raw string) []procMount {
	var out []procMount
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		out = append(out, procMount{Source: unescapeMountPath(f[0]), Target: unescapeMountPath(f[1]), FSType: f[2], Options: strings.Split(f[3], ",")})
	}
	return out
}

// containerSignatures are signatures that hold no files themselves: swap,
// and the members of pools, arrays, volume groups and encrypted volumes.
var containerSignatures = map[string]bool{
	"": true, "swap": true, "zfs_member": true, "linux_raid_member": true, "LVM2_member": true, "crypto_LUKS": true,
	"bcache": true, "ddf_raid_member": true, "isw_raid_member": true,
}

// holdsFiles reports whether a signature is a filesystem that may hold files.
func holdsFiles(fstype string) bool { return !containerSignatures[fstype] }

// adoptableFS are the filesystems Diskyard takes over as they are.
var adoptableFS = map[string]bool{"btrfs": true, "xfs": true, "ext4": true}

// adoptReadOnlyOptions mount a filesystem without writing to it: read-only,
// and without replaying the journal or log, which a read-only mount of a
// filesystem that was not shut down cleanly would otherwise write.
var adoptReadOnlyOptions = map[string]string{
	"btrfs": "ro,rescue=nologreplay",
	"xfs":   "ro,norecovery",
	"ext4":  "ro,noload",
}

var fsUUIDRe = regexp.MustCompile(`^[0-9A-Fa-f][0-9A-Fa-f-]{3,63}$`)

// filesystemsOn lists the filesystems that hold files on a disk: the disk
// itself or its partitions.
func filesystemsOn(d blockDev) []blockDev {
	var out []blockDev
	if holdsFiles(d.FSType) {
		out = append(out, d)
	}
	for _, c := range d.Children {
		if c.Type == "part" && holdsFiles(c.FSType) {
			out = append(out, c)
		}
	}
	return out
}

// systemUse names the system mount or swap on any device of d, "" when the
// system does not run from it.
func systemUse(d blockDev) string {
	for _, mp := range d.Mountpoints {
		if mp == "[SWAP]" || systemMounts[mp] || strings.HasPrefix(mp, "/boot/") {
			return mp
		}
	}
	for _, c := range d.Children {
		if s := systemUse(c); s != "" {
			return s
		}
	}
	return ""
}

func walkTree(nodes []blockDev, fn func(n blockDev)) {
	for _, n := range nodes {
		fn(n)
		walkTree(n.Children, fn)
	}
}

// topDiskOf finds the whole disk in tree that path is, or is on.
func topDiskOf(tree []blockDev, path string) (blockDev, bool) {
	for _, n := range tree {
		if treeContainsPath(n, path) {
			return n, true
		}
	}
	return blockDev{}, false
}

// adoptFS is a filesystem a plan takes over, as the machine shows it now.
type adoptFS struct {
	fs      blockDev   // the device the filesystem is on
	disk    blockDev   // the whole disk that device is on
	members []blockDev // every device that carries the filesystem (several for multi-device Btrfs)
	mounts  []string   // where it is mounted now
	name    string     // its label, or its device's name
}

// adoptTarget finds the one filesystem the request names (a partition, or a
// disk that holds one) and refuses what can't be taken over safely: a disk
// the system runs from, a filesystem that is not Btrfs, XFS or ext4, one
// whose UUID several unrelated devices carry, and a member of a Btrfs
// filesystem with devices missing.
func (b *planBuilder) adoptTarget(path string) (adoptFS, error) {
	d, err := b.env.Disk(path)
	if err != nil {
		return adoptFS{}, fmt.Errorf("%s: %w", path, err)
	}
	tree, err := b.env.BlockTree()
	if err != nil {
		return adoptFS{}, fmt.Errorf("listing the disks: %w", err)
	}
	top, ok := topDiskOf(tree, d.Path)
	whole := top.Type == "disk" || (loopDisksAllowed && top.Type == "loop")
	if !ok || !whole || (virtualDiskRe.MatchString(top.Name) && !(loopDisksAllowed && top.Type == "loop")) {
		return adoptFS{}, fmt.Errorf("%s is not on a physical disk", path)
	}
	if mp := systemUse(top); mp != "" {
		return adoptFS{}, fmt.Errorf("%s is on the disk the system runs from (%s): Diskyard does not take it over", path, mp)
	}
	var fs blockDev
	switch {
	case d.Path == top.Path:
		found := filesystemsOn(top)
		if len(found) == 0 {
			return adoptFS{}, fmt.Errorf("%s holds no filesystem with files", path)
		}
		if len(found) > 1 {
			var parts []string
			for _, f := range found {
				parts = append(parts, f.Path)
			}
			return adoptFS{}, fmt.Errorf("%s has %d filesystems (%s): name the partition to take over", path, len(found), strings.Join(parts, ", "))
		}
		fs = found[0]
	case d.Type == "part" && slices.ContainsFunc(top.Children, func(c blockDev) bool { return c.Path == d.Path }):
		fs, _ = findMockBlockDev(top.Children, d.Path)
	default:
		return adoptFS{}, fmt.Errorf("%s is not a disk or a partition (%s)", path, d.Type)
	}
	if !adoptableFS[fs.FSType] {
		what := fs.FSType
		if what == "" {
			what = "no filesystem"
		}
		return adoptFS{}, fmt.Errorf("%s holds %s: Diskyard takes over Btrfs, XFS and ext4 filesystems", fs.Path, what)
	}
	if !fsUUIDRe.MatchString(fs.UUID) {
		return adoptFS{}, fmt.Errorf("%s has no filesystem UUID to mount it by", fs.Path)
	}
	a := adoptFS{fs: fs, disk: top, name: fs.Label}
	if a.name == "" || !fstabSafe(a.name) {
		a.name = fs.Name
	}
	walkTree(tree, func(n blockDev) {
		if n.UUID == fs.UUID && n.FSType == fs.FSType {
			a.members = append(a.members, n)
			for _, mp := range n.Mountpoints {
				if mp != "" && mp != "[SWAP]" && !slices.Contains(a.mounts, mp) {
					a.mounts = append(a.mounts, mp)
				}
			}
		}
	})
	if fs.FSType == "btrfs" {
		info, ok := b.env.BtrfsUUID(fs.UUID)
		if !ok {
			return adoptFS{}, fmt.Errorf("btrfs does not list the filesystem on %s (UUID %s)", fs.Path, fs.UUID)
		}
		if info.Incomplete || len(info.Missing) > 0 {
			return adoptFS{}, fmt.Errorf("%s is one of the disks of Btrfs filesystem %s and some of its disks are missing: connect every disk first", fs.Path, a.name)
		}
		for _, m := range a.members {
			if t, ok := topDiskOf(tree, m.Path); ok && systemUse(t) != "" {
				return adoptFS{}, fmt.Errorf("Btrfs filesystem %s also lives on the disk the system runs from (%s)", a.name, m.Path)
			}
		}
	} else if len(a.members) > 1 {
		var paths []string
		for _, m := range a.members {
			paths = append(paths, m.Path)
		}
		return adoptFS{}, fmt.Errorf("%d devices carry filesystem UUID %s (%s), as a copied disk does: mounting by UUID could pick the wrong one", len(paths), fs.UUID, strings.Join(paths, ", "))
	}
	// /proc/mounts as well: a mount lsblk has not caught up with yet.
	for _, m := range b.env.Mounts() {
		if slices.ContainsFunc(a.members, func(n blockDev) bool { return n.Path == m.Source }) && !slices.Contains(a.mounts, m.Target) {
			a.mounts = append(a.mounts, m.Target)
		}
	}
	slices.Sort(a.mounts)
	return a, nil
}

// fstabLinesFor finds the active /etc/fstab lines that mount the
// filesystem, by its UUID, label or any of its devices.
func (a adoptFS) fstabLines(fstab string) []string {
	srcs := []string{"UUID=" + a.fs.UUID, "/dev/disk/by-uuid/" + a.fs.UUID}
	if a.fs.Label != "" {
		srcs = append(srcs, "LABEL="+a.fs.Label, "/dev/disk/by-label/"+a.fs.Label)
	}
	for _, m := range a.members {
		srcs = append(srcs, m.Path)
	}
	var out []string
	for _, line := range strings.Split(fstab, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && !strings.HasPrefix(f[0], "#") && slices.Contains(srcs, f[0]) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

func (b *planBuilder) mountAt(mp string) (procMount, bool) {
	var found procMount
	ok := false
	for _, m := range b.env.Mounts() {
		if m.Target == mp {
			found, ok = m, true // the last one is the one on top
		}
	}
	return found, ok
}

func (b *planBuilder) adopt() error {
	r := b.req
	if err := b.need("mount", "umount"); err != nil {
		return err
	}
	a, err := b.adoptTarget(r.Devices[0])
	if err != nil {
		return err
	}
	b.claimed = append(b.claimed, a.disk.Name)
	desc := fmt.Sprintf("%s (%s, %s)", a.name, fsWords(a.fs.FSType), humanSize(a.fs.Size))
	if r.Layout == "readwrite" {
		return b.adoptReadWrite(a, desc)
	}
	if len(a.mounts) > 0 {
		return fmt.Errorf("%s is already mounted at %s", a.fs.Path, strings.Join(a.mounts, ", "))
	}
	if lines := a.fstabLines(b.env.ReadFile(fstabPath)); len(lines) > 0 {
		return fmt.Errorf("/etc/fstab already mounts %s: %s", a.fs.Path, lines[0])
	}
	mp := r.Mountpoint
	if !fstabSafe(mp) {
		return fmt.Errorf("mountpoint %q can't be written to /etc/fstab", mp)
	}
	existed := b.env.Dir(mp).Exists
	if err := b.freeMountpoint(mp); err != nil {
		return err
	}
	b.plan.Summary = fmt.Sprintf("Look at the files on %s at %s, read-only", desc, mp)
	b.plan.ConfirmPhrase = "look at " + a.name
	b.warn("Nothing is written to the disk: it is mounted read-only without replaying its journal, and nothing is added to /etc/fstab, so it is not mounted again after a restart.")
	b.warn("If the disk was not shut down cleanly, its newest changes may be missing from what you see. They are still on the disk.")
	// mkdir refuses a folder that holds anything when the plan runs, too.
	b.op(domain.StorageStep{Description: "Create the folder to show the files in", Op: "mkdir", File: mp})
	b.run("Mount "+a.fs.Path+" read-only, writing nothing to it", "mount", "-t", a.fs.FSType, "-o", adoptReadOnlyOptions[a.fs.FSType], "UUID="+a.fs.UUID, mp)
	b.plan.Mountpoints = []string{mp}
	b.plan.Undo = append(b.plan.Undo, domain.StorageStep{Description: "Unmount " + mp, Program: "umount", Args: []string{mp}})
	if !existed {
		b.plan.Undo = append(b.plan.Undo, domain.StorageStep{Description: "Remove the folder", Op: "rmdir", File: mp})
	}
	return nil
}

// adoptReadWrite puts a filesystem the first stage mounted read-only to use:
// it is mounted again, read-write, from a new /etc/fstab line.
func (b *planBuilder) adoptReadWrite(a adoptFS, desc string) error {
	r := b.req
	if r.Compression != "" && a.fs.FSType != "btrfs" {
		return fmt.Errorf("compression is a Btrfs option; %s holds %s", a.fs.Path, fsWords(a.fs.FSType))
	}
	if a.fs.RO || a.disk.RO {
		return fmt.Errorf("%s is a read-only device", a.fs.Path)
	}
	if len(a.mounts) == 0 {
		return fmt.Errorf("%s is not mounted: look at its files first (mount it read-only)", a.fs.Path)
	}
	if len(a.mounts) > 1 {
		return fmt.Errorf("%s is mounted at %s: unmount all but one first", a.fs.Path, strings.Join(a.mounts, ", "))
	}
	mp := a.mounts[0]
	if r.Mountpoint != "" && filepath.Clean(r.Mountpoint) != mp {
		return fmt.Errorf("%s is mounted at %s, not %s", a.fs.Path, mp, r.Mountpoint)
	}
	if !fstabSafe(mp) {
		return fmt.Errorf("mountpoint %q can't be written to /etc/fstab", mp)
	}
	fstab := b.env.ReadFile(fstabPath)
	if lines := a.fstabLines(fstab); len(lines) > 0 {
		return fmt.Errorf("/etc/fstab already mounts %s: %s", a.fs.Path, lines[0])
	}
	if l := fstabLine(fstab, mp); l != "" {
		return fmt.Errorf("/etc/fstab already mounts something at %s: %s", mp, l)
	}
	if m, ok := b.mountAt(mp); !ok || !m.readOnly() {
		return fmt.Errorf("%s is already mounted read-write at %s", a.fs.Path, mp)
	}
	opts, pass := "defaults,nofail", "2"
	if a.fs.FSType == "btrfs" {
		pass = "0"
		if r.Compression != "" {
			opts += ",compress=" + r.Compression
		}
	}
	line := fmt.Sprintf("UUID=%s %s %s %s 0 %s", a.fs.UUID, mp, a.fs.FSType, opts, pass)
	b.plan.Summary = fmt.Sprintf("Start using %s at %s: mount it read-write, at every boot", desc, mp)
	b.plan.ConfirmPhrase = "use " + a.name
	b.warn("This writes to the disk: the filesystem replays its journal and records that it was mounted.")
	b.warn("If you go back to a system that kept block-level parity over this disk (such as Unraid), that parity no longer matches it: run a full parity check there before you rely on it.")
	b.run("Unmount the read-only view", "umount", mp)
	b.op(domain.StorageStep{Description: "Mount it at every boot", Op: "append", File: fstabPath, Text: line})
	b.mountAll([]string{mp})
	b.plan.Mountpoints = []string{mp}
	b.plan.Undo = append(b.plan.Undo, domain.StorageStep{Description: "Stop mounting " + mp + " at boot", Op: "remove", File: fstabPath, Text: line})
	if b.env.Systemd() {
		b.plan.Undo = append(b.plan.Undo, domain.StorageStep{Description: "Have systemd read /etc/fstab again", Program: "systemctl", Args: []string{"daemon-reload"}})
	}
	b.plan.Undo = append(b.plan.Undo, domain.StorageStep{Description: "Unmount " + mp, Program: "umount", Args: []string{mp}})
	return nil
}

// release takes an adopted filesystem back: unmounted, and no longer in
// /etc/fstab. Its files stay on the disk.
func (b *planBuilder) release() error {
	r := b.req
	if err := b.need("umount"); err != nil {
		return err
	}
	a, err := b.adoptTarget(r.Devices[0])
	if err != nil {
		return err
	}
	fstab := b.env.ReadFile(fstabPath)
	lines := a.fstabLines(fstab)
	var mp string
	switch {
	case len(a.mounts) > 1:
		return fmt.Errorf("%s is mounted at %s: unmount all but one first", a.fs.Path, strings.Join(a.mounts, ", "))
	case len(a.mounts) == 1:
		mp = a.mounts[0]
	case len(lines) == 1:
		if f := strings.Fields(lines[0]); len(f) >= 2 {
			mp = filepath.Clean(unescapeMountPath(f[1]))
		}
	}
	if mp == "" {
		return fmt.Errorf("%s is not in use: there is nothing to unmount", a.fs.Path)
	}
	if r.Mountpoint != "" && filepath.Clean(r.Mountpoint) != mp {
		return fmt.Errorf("%s is at %s, not %s", a.fs.Path, mp, r.Mountpoint)
	}
	for _, m := range b.env.MergerFS() {
		for _, br := range m.Branches {
			if overlapMounts(br, mp) {
				return fmt.Errorf("%s is in mergerfs pool %s: remove it from the pool first", mp, m.Name)
			}
		}
	}
	conf, _ := b.snapRAIDConf()
	var used []string
	for _, d := range conf.Data {
		used = append(used, d.Path)
	}
	for _, p := range conf.Parity {
		used = append(used, splitSnapRAIDParityPaths(p.Path)...)
	}
	used = append(used, conf.Content...)
	for _, u := range used {
		if overlapMounts(filepath.Clean(u), mp) {
			return fmt.Errorf("%s is part of the SnapRAID array (%s)", mp, u)
		}
	}
	b.claimed = append(b.claimed, a.disk.Name)
	b.plan.Summary = fmt.Sprintf("Stop using %s: unmount %s. Its files stay on the disk", a.name, mp)
	b.plan.ConfirmPhrase = "unmount " + a.name
	if len(a.mounts) == 1 {
		b.unmount(mp)
	}
	for _, l := range lines {
		b.op(domain.StorageStep{Description: "Stop mounting it at boot", Op: "remove", File: fstabPath, Text: l})
	}
	if len(lines) > 0 && b.env.Systemd() {
		b.run("Have systemd read /etc/fstab again", "systemctl", "daemon-reload")
	}
	b.plan.Mountpoints = []string{mp}
	return nil
}

// keptMember is a SnapRAID data disk whose filesystem and files stay as they
// are: one filesystem, mounted read-write where /etc/fstab mounts it.
func (b *planBuilder) keptMember(path string) (blockDev, string, error) {
	d, err := b.disk(path)
	if err != nil {
		return d, "", err
	}
	if mp := systemUse(d); mp != "" {
		return d, "", fmt.Errorf("%s is the disk the system runs from (%s)", path, mp)
	}
	fss := filesystemsOn(d)
	if len(fss) != 1 {
		return d, "", fmt.Errorf("%s is kept as it is, so it must hold exactly one filesystem; it holds %d", path, len(fss))
	}
	fs := fss[0]
	if !adoptableFS[fs.FSType] {
		return d, "", fmt.Errorf("%s holds %s: a kept data disk must be Btrfs, XFS or ext4", path, fs.FSType)
	}
	if fs.FSType == "btrfs" {
		if info, ok := b.env.BtrfsUUID(fs.UUID); !ok || len(info.Devices) != 1 || info.Incomplete {
			return d, "", fmt.Errorf("%s is kept as it is, so its Btrfs filesystem must be on this disk alone", path)
		}
	}
	var mps []string
	for _, mp := range fs.Mountpoints {
		if mp != "" && mp != "[SWAP]" {
			mps = append(mps, mp)
		}
	}
	if len(mps) != 1 {
		return d, "", fmt.Errorf("%s is kept as it is, so its filesystem must be mounted once; it is mounted %d times", path, len(mps))
	}
	mp := mps[0]
	if m, ok := b.mountAt(mp); ok && m.readOnly() {
		return d, "", fmt.Errorf("%s is mounted read-only at %s: start using it first", path, mp)
	}
	if !fstabSafe(mp) || mp == "/" {
		return d, "", fmt.Errorf("%s is mounted at %q, which SnapRAID can't use", path, mp)
	}
	l := fstabLine(b.env.ReadFile(fstabPath), mp)
	if l == "" {
		return d, "", fmt.Errorf("%s is mounted at %s but /etc/fstab does not mount it there at boot", path, mp)
	}
	if f := strings.Fields(l); len(f) < 3 || (f[0] != "UUID="+fs.UUID && f[0] != fs.Path) {
		return d, "", fmt.Errorf("/etc/fstab mounts something else at %s: %s", mp, l)
	}
	for _, name := range []string{"snapraid.content", "snapraid.parity"} {
		if b.env.Dir(mp + "/" + name).Exists {
			return d, "", fmt.Errorf("%s/%s is left from an old SnapRAID array: move it away first", mp, name)
		}
	}
	if slices.Contains(b.claimed, mp) {
		return d, "", fmt.Errorf("%s is used twice", mp)
	}
	b.claimed = append(b.claimed, mp)
	return d, mp, nil
}

// formattedMember is a disk this plan formats. A disk that holds files is
// refused, whatever the request says: its files are only ever erased by a
// wipe of its own.
func (b *planBuilder) formattedMember(path, role string) (blockDev, error) {
	if d, err := b.env.Disk(path); err == nil {
		if fss := filesystemsOn(d); len(fss) > 0 {
			what := fsWords(fss[0].FSType)
			if fss[0].Label != "" {
				what += " " + fss[0].Label
			}
			if role == "data" {
				return d, fmt.Errorf("%s holds files (%s): it can only be kept as it is, never formatted", path, what)
			}
			return d, fmt.Errorf("%s holds files (%s): a parity disk is formatted, so wipe it first if they are no longer needed", path, what)
		}
	}
	return b.newDisk(path)
}

func planDisk(d blockDev, role, fate, mp string) domain.PlanDisk {
	return domain.PlanDisk{Device: d.stablePath(), Model: d.Model, Serial: d.Serial, SizeBytes: d.Size, Role: role, Fate: fate, Mountpoint: mp}
}

// diskWords names a disk the way its label does: model, size and serial.
func diskWords(d domain.PlanDisk) string {
	parts := []string{}
	if d.Model != "" {
		parts = append(parts, d.Model)
	}
	parts = append(parts, humanSize(d.SizeBytes))
	if d.Serial != "" {
		parts = append(parts, "serial "+d.Serial)
	}
	return strings.Join(parts, ", ") + " (" + d.Device + ")"
}

func fsWords(fstype string) string {
	switch fstype {
	case "btrfs":
		return "Btrfs"
	case "xfs":
		return "XFS"
	}
	return fstype
}

// humanSize writes bytes the way disk labels do (decimal units).
func humanSize(n int64) string {
	units := []string{"B", "kB", "MB", "GB", "TB", "PB"}
	f := float64(n)
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 || f >= 100 {
		return fmt.Sprintf("%.0f %s", f, units[i])
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// blkidSignature reads `blkid -p -o export` of one device: the type of
// filesystem, array member or volume on it, "" when it carries none.
func blkidSignature(out string, code int) (string, error) {
	switch code {
	case 2:
		return "", nil // nothing found
	case 0:
		return exportValue(out, "TYPE"), nil
	}
	return "", fmt.Errorf("blkid could not read it (exit %d)", code)
}
