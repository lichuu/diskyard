package driver

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
)

// Storage plans are built here, once, for the real host and the mock alike:
// buildStoragePlan reads what it needs to know about the machine through
// storageEnv and refuses anything unsafe. LinuxHost reads the real machine;
// MockHost answers from its in-memory inventory.

// stablePath is the name a plan gives the disk: its /dev/disk/by-id link,
// which stays the same when the kernel names disks in another order.
func (d blockDev) stablePath() string {
	if d.ByID != "" {
		return d.ByID
	}
	return d.Path
}

type zfsPoolInfo struct {
	Mountpoint string
	Members    []domain.PoolMember // leaf devices as `zpool status -P` names them
	Vdevs      []string            // mirror-0, raidz1-0, ...
}

// allLike reports whether the pool is made of nothing but vdevs of layout
// with n disks each. Then zpool add -f skips no warning about redundancy.
func (p zfsPoolInfo) allLike(layout string, n int) bool {
	return len(p.Vdevs) > 0 && len(p.Members) == n*len(p.Vdevs) &&
		!slices.ContainsFunc(p.Vdevs, func(v string) bool { return !strings.HasPrefix(v, layout+"-") })
}

type mdMember struct {
	Dev   string // /dev/sdb1
	State string // in_sync | faulty | spare | ...
}

type mdArrayInfo struct {
	Dev           string // /dev/md100
	Level         string // raid1 | raid5 | ...
	RaidDisks     int
	Degraded      int
	ComponentSize int64 // bytes each member gives the array
	UUID          string
	SyncAction    string
	Members       []mdMember
}

// copiesToSpare is how many members the whole array can lose. Not known for
// raid10, where it depends on which ones; there the kernel keeps the last.
func (a mdArrayInfo) copiesToSpare() (n int, known bool) {
	switch a.Level {
	case "raid1":
		return a.RaidDisks - 1, true
	case "raid4", "raid5":
		return 1, true
	case "raid6":
		return 2, true
	}
	return 0, false
}

type btrfsInfo struct {
	UUID       string
	Devices    []string // present devices
	Missing    []string // devids of missing devices
	Mountpoint string   // "" when not mounted
	// Incomplete: btrfs says devices are missing, whether or not it names them.
	Incomplete bool
}

type vgInfo struct {
	PVs []string
	LVs []lvInfo
}

var errNoDevice = errors.New("no such device")

type lvInfo struct {
	Name, Path string
}

type dirState struct {
	NonemptyFile                                bool
	Exists, IsDir, Empty, Mounted, UnsafeBranch bool
	// ReadOnly: what is mounted here is mounted read-only.
	ReadOnly bool
	Capacity int64
	Used     int64 // bytes in use on the filesystem holding it
}

// storageEnv is what planning needs to know about the machine.
type storageEnv interface {
	// Disk returns the block device at path (symlinks resolved) with
	// everything built on it. It fails with errNoDevice when there is none.
	Disk(path string) (blockDev, error)
	// ZFSMembers names every disk and partition (kernel names) in an
	// imported ZFS pool, with the pool.
	ZFSMembers() map[string]string
	ZFSPool(name string) (zfsPoolInfo, bool)
	ZFSImportable() []string
	MDArray(name string) (mdArrayInfo, bool)
	// MDExamineUUID is the array UUID in an md member's superblock.
	MDExamineUUID(dev string) string
	Btrfs(name string) (btrfsInfo, bool)
	VG(name string) (vgInfo, bool)
	MergerFS() []mergerFSMount
	// ReadFile returns a file's text, "" when it does not exist.
	ReadFile(path string) string
	Dir(path string) dirState
	HasTool(name string) bool
	// Systemd reports whether systemd runs the machine: mounts are then
	// started as systemd units so a FUSE daemon such as mergerfs belongs to
	// its mount unit, not to diskyardd.
	Systemd() bool
	MdadmConfPath() string
	SnapRAIDSyncReady() error
	// Activity is the scrub, resilver, resync or similar the pool is busy
	// with now, nil when it is idle.
	Activity(kind, pool string) *domain.PoolActivity
	// BlockTree lists every block device with what is built on it, as
	// lsblk shows it, filesystem UUIDs included.
	BlockTree() ([]blockDev, error)
	// Mounts lists what is mounted now, as /proc/mounts shows it.
	Mounts() []procMount
	// BtrfsUUID finds a Btrfs filesystem by its UUID, mounted or not.
	BtrfsUUID(uuid string) (btrfsInfo, bool)
	// CheckWrite refuses a system file that a plan must not write because
	// the machine's configuration makes it, as on NixOS.
	CheckWrite(path string) error
	NixOS() bool
}

const (
	fstabPath          = "/etc/fstab"
	snapRAIDContentDir = "/var/snapraid"
	storagePlanTTL     = 10 * time.Minute
)

// loopDisksAllowed lets loop devices stand in for disks. Only tests that run
// real tools on loop devices set it; a NAS never builds a pool on one.
var loopDisksAllowed = false

// virtualDiskRe matches block devices that are never physical disks.
var virtualDiskRe = regexp.MustCompile(`^(loop|ram|zram|zd|nbd|sr|md|dm-|fd)`)

// planIDs hands out the UUIDs a plan gives new filesystems and arrays. When a
// plan is checked again before it runs, the same UUIDs are handed out again,
// so an unchanged machine gives the same plan.
type planIDs struct {
	replay []string
	used   []string
	// disks are the disks the request names, as they were found.
	disks []diskIdentity
}

// diskIdentity is what tells a disk from another one that has its device name
// now: its serial number and size, and what is on it.
type diskIdentity struct {
	Serial, Type, FSType, UUID string
	Size                       int64
	Parts                      []diskIdentity
}

func identityOf(d blockDev) diskIdentity {
	id := diskIdentity{Serial: d.Serial, Type: d.Type, FSType: d.FSType, UUID: d.UUID, Size: d.Size}
	for _, c := range d.Children {
		id.Parts = append(id.Parts, identityOf(c))
	}
	return id
}

func (p *planIDs) uuid() string {
	var id string
	if len(p.used) < len(p.replay) {
		id = p.replay[len(p.used)]
	} else {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		b[6] = b[6]&0x0f | 0x40
		b[8] = b[8]&0x3f | 0x80
		h := hex.EncodeToString(b)
		id = h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	}
	p.used = append(p.used, id)
	return id
}

// mdUUID writes a UUID the way mdadm.conf does: four groups of 8 hex digits.
func mdUUID(u string) string {
	h := strings.ReplaceAll(u, "-", "")
	return h[0:8] + ":" + h[8:16] + ":" + h[16:24] + ":" + h[24:32]
}

// storagePlans keeps planned operations until they are executed or expire.
// A plan runs only as it was shown: before it runs it is built again from the
// same request against the machine as it is now, and refused if anything in
// it would differ.
type storagePlans struct {
	mu    sync.Mutex
	plans map[string]storedPlan
	now   func() time.Time
}

type storedPlan struct {
	plan    domain.StoragePlan
	req     domain.StorageOpRequest
	ids     []string
	disks   []diskIdentity
	expires time.Time
}

func newStoragePlans() *storagePlans {
	return &storagePlans{plans: map[string]storedPlan{}, now: time.Now}
}

func (s *storagePlans) make(env storageEnv, req domain.StorageOpRequest) (domain.StoragePlan, error) {
	if err := req.Validate(); err != nil {
		return domain.StoragePlan{}, err
	}
	ids := &planIDs{}
	plan, err := buildStoragePlan(env, req, ids)
	if err != nil {
		return domain.StoragePlan{}, err
	}
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	plan.PlanID = hex.EncodeToString(idBytes)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, p := range s.plans {
		if now.After(p.expires) {
			delete(s.plans, id)
		}
	}
	exp := now.Add(storagePlanTTL)
	plan.ExpiresAt = exp.UTC().Format(time.RFC3339)
	s.plans[plan.PlanID] = storedPlan{plan: plan, req: req, ids: ids.used, disks: ids.disks, expires: exp}
	return plan, nil
}

// take hands out a confirmed plan for execution, once. It refuses a plan that
// expired or that would not be the same if it were made now.
func (s *storagePlans) take(env storageEnv, req domain.ExecutePlanRequest) (domain.StoragePlan, error) {
	sp, err := s.takeStored(env, req)
	return sp.plan, err
}

// peek returns the request a confirmed plan was made from, without taking
// the plan.
func (s *storagePlans) peek(req domain.ExecutePlanRequest) (domain.StorageOpRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sp, ok := s.plans[req.PlanID]
	if !ok {
		return domain.StorageOpRequest{}, errors.New("storage plan not found or expired: plan it again")
	}
	if req.ConfirmPhrase != sp.plan.ConfirmPhrase {
		return domain.StorageOpRequest{}, fmt.Errorf("confirmation phrase mismatch: type %q to proceed", sp.plan.ConfirmPhrase)
	}
	return sp.req, nil
}

func (s *storagePlans) takeStored(env storageEnv, req domain.ExecutePlanRequest) (storedPlan, error) {
	s.mu.Lock()
	sp, ok := s.plans[req.PlanID]
	if !ok {
		s.mu.Unlock()
		return storedPlan{}, errors.New("storage plan not found or expired: plan it again")
	}
	if req.ConfirmPhrase != sp.plan.ConfirmPhrase {
		s.mu.Unlock()
		return storedPlan{}, fmt.Errorf("confirmation phrase mismatch: type %q to proceed", sp.plan.ConfirmPhrase)
	}
	delete(s.plans, req.PlanID)
	expired := s.now().After(sp.expires)
	s.mu.Unlock()
	if expired {
		return storedPlan{}, fmt.Errorf("storage plan expired %s ago: plan it again", s.now().Sub(sp.expires).Round(time.Second))
	}
	ids := &planIDs{replay: sp.ids}
	again, err := buildStoragePlan(env, sp.req, ids)
	if err != nil {
		return storedPlan{}, fmt.Errorf("storage plan no longer safe to run: %w", err)
	}
	if !reflect.DeepEqual(again.Steps, sp.plan.Steps) || !reflect.DeepEqual(again.Disks, sp.plan.Disks) ||
		!reflect.DeepEqual(again.Undo, sp.plan.Undo) || !reflect.DeepEqual(ids.disks, sp.disks) ||
		!sameApprovedStorage(sp.plan.ApprovedAssignments, again.ApprovedAssignments) {
		return storedPlan{}, errors.New("the disks or pools changed since this plan was made: plan it again")
	}
	return sp, nil
}

// sameApprovedStorage says whether the storage read under each branch is still
// what the plan showed. The steps name folders only, so another disk mounted
// at the same place leaves them unchanged. Storage that cannot be told apart
// by id is let through: a plan accepts it too.
func sameApprovedStorage(shown, now []domain.ApprovedAssignment) bool {
	if len(shown) != len(now) {
		return false
	}
	for i, a := range shown {
		v := domain.CompareAssignment(a, domain.ObservedAssignment{ApprovedAssignment: now[i], Found: true, OwnMount: true})
		if v.Kind != domain.VerdictSame && v.Kind != domain.VerdictAmbiguous {
			return false
		}
	}
	return true
}

// buildStoragePlan turns a validated request into the exact steps that carry
// it out, after checking it against the machine.
func buildStoragePlan(env storageEnv, req domain.StorageOpRequest, ids *planIDs) (domain.StoragePlan, error) {
	b := &planBuilder{env: env, req: req, ids: ids, plan: domain.StoragePlan{
		Action: req.Action, Kind: req.Kind, Pool: req.Pool, Warnings: []string{}, Steps: []domain.StorageStep{},
	}}
	if b.req.Layout == "" {
		if l := domain.StorageLayouts(req.Action, req.Kind); len(l) > 0 {
			b.req.Layout = l[0]
		}
	}
	if b.req.Filesystem == "" {
		b.req.Filesystem = "ext4"
	}
	var err error
	switch req.Action {
	case "wipe_disk":
		err = b.wipe()
	case "create_pool":
		err = b.create()
	case "add_disk":
		err = b.add()
	case "attach_disk":
		err = b.attach()
	case "replace_disk":
		err = b.replace()
	case "readd_disk":
		err = b.readd()
	case "remove_disk":
		err = b.removeBranch()
	case "scrub_pool":
		err = b.scrub()
	case "balance_pool":
		err = b.balance()
	case "activate":
		err = b.activatePlacement()
	case "drain":
		err = b.drainPlacement()
	case "detach":
		err = b.detachPlacement()
	case "move":
		err = b.movePlacement()
	case "sync_array":
		err = b.sync()
	case "fix_array":
		err = b.fix()
	case "destroy_pool":
		err = b.destroy()
	case "export_pool", "import_pool":
		err = b.exportImport()
	case "adopt_disk":
		err = b.adopt()
	case "release_disk":
		err = b.release()
	default:
		err = fmt.Errorf("unsupported storage plan action %q", req.Action)
	}
	if err == nil {
		err = checkPlanFiles(env, b.plan)
	}
	if err != nil {
		return domain.StoragePlan{}, err
	}
	return b.plan, nil
}

type planBuilder struct {
	env  storageEnv
	req  domain.StorageOpRequest
	ids  *planIDs
	plan domain.StoragePlan
	// claimed holds kernel names of disks this plan already uses, and
	// mountpoints it already takes.
	claimed []string
}

func (b *planBuilder) run(desc, prog string, args ...string) {
	b.plan.Steps = append(b.plan.Steps, domain.StorageStep{Description: desc, Program: prog, Args: args})
}

func (b *planBuilder) op(st domain.StorageStep) {
	b.plan.Steps = append(b.plan.Steps, st)
}

func (b *planBuilder) warn(format string, a ...any) {
	b.plan.Warnings = append(b.plan.Warnings, fmt.Sprintf(format, a...))
}

func (b *planBuilder) need(tools ...string) error {
	for _, t := range tools {
		if !b.env.HasTool(t) {
			return fmt.Errorf("%s is not installed on this machine", t)
		}
	}
	return nil
}

// --- disk checks ---

// systemVG refuses a volume group that holds the running system: its root,
// /boot, /usr, /var or swap. Such a group is the machine's own (on a Proxmox
// host it also holds every guest's disk), so Diskyard changes nothing in it.
func (b *planBuilder) systemVG(name string, vg vgInfo) error {
	for _, lv := range vg.LVs {
		d, err := b.env.Disk(lv.Path)
		if err != nil {
			continue
		}
		if mp := systemUse(d); mp != "" {
			return fmt.Errorf("volume group %s holds the running system (%s is %s): Diskyard does not change it", name, lv.Path, mp)
		}
	}
	return nil
}

// inUse says why a disk can't be touched at all: it, or something built on
// it, is mounted, swap, part of a running array or volume group, or in an
// imported ZFS pool. "" when nothing uses it.
func (b *planBuilder) inUse(d blockDev) string {
	zfs := b.env.ZFSMembers()
	var why string
	var walk func(n blockDev, top bool)
	walk = func(n blockDev, top bool) {
		if why != "" {
			return
		}
		for _, mp := range n.Mountpoints {
			switch {
			case mp == "":
			case mp == "[SWAP]":
				why = fmt.Sprintf("%s is swap space in use", n.Path)
				return
			case mp == "/" || mp == "/boot" || strings.HasPrefix(mp, "/boot/") || mp == "/efi" || mp == "/usr" || mp == "/var":
				why = fmt.Sprintf("%s holds the running system (%s)", n.Path, mp)
				return
			default:
				why = fmt.Sprintf("%s is mounted at %s", n.Path, mp)
				return
			}
		}
		if pool, ok := zfs[n.Name]; ok {
			why = fmt.Sprintf("%s is in ZFS pool %s", n.Path, pool)
			return
		}
		if !top && n.Type != "part" {
			why = fmt.Sprintf("%s is in use by %s (%s)", d.Path, n.Path, n.Type)
			return
		}
		for _, c := range n.Children {
			walk(c, false)
		}
	}
	walk(d, true)
	return why
}

// disk looks up a device the request names, and refuses anything that is
// not a whole physical disk or that this plan already uses.
func (b *planBuilder) disk(path string) (blockDev, error) {
	d, err := b.env.Disk(path)
	if err != nil {
		return blockDev{}, fmt.Errorf("%s: %w", path, err)
	}
	whole := d.Type == "disk" || (loopDisksAllowed && d.Type == "loop")
	if !whole || (virtualDiskRe.MatchString(d.Name) && !(loopDisksAllowed && d.Type == "loop")) {
		return blockDev{}, fmt.Errorf("%s is not a whole physical disk (%s %s)", path, d.Type, d.Name)
	}
	if d.Size <= 0 {
		return blockDev{}, fmt.Errorf("%s has no media (size 0)", path)
	}
	if d.RO {
		return blockDev{}, fmt.Errorf("%s is read-only", path)
	}
	if slices.Contains(b.claimed, d.Name) {
		return blockDev{}, fmt.Errorf("%s is named twice", path)
	}
	b.claimed = append(b.claimed, d.Name)
	b.ids.disks = append(b.ids.disks, identityOf(d))
	return d, nil
}

// newDisk is a disk that may join a pool: whole, used by nothing and blank.
// Diskyard never forces a tool past its own check that a disk holds data: a
// disk with old signatures must be wiped first, with its own plan.
func (b *planBuilder) newDisk(path string) (blockDev, error) {
	d, err := b.disk(path)
	if err != nil {
		return d, err
	}
	if why := b.inUse(d); why != "" {
		return d, fmt.Errorf("%s can't be used: %s", path, why)
	}
	if len(d.Children) > 0 {
		return d, fmt.Errorf("%s has partitions: wipe it first if its data is no longer needed", path)
	}
	if d.FSType != "" {
		return d, fmt.Errorf("%s holds a %s signature: wipe it first if its data is no longer needed", path, d.FSType)
	}
	return d, nil
}

func (b *planBuilder) newDisks(paths []string) ([]blockDev, error) {
	out := make([]blockDev, 0, len(paths))
	for _, p := range paths {
		d, err := b.newDisk(p)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// diskSizes are the smallest and the largest size of ds. A mirror or a
// layout with parity uses the smallest of every disk.
func diskSizes(ds []blockDev) (small, large int64) {
	small, large = ds[0].Size, ds[0].Size
	for _, d := range ds {
		small, large = min(small, d.Size), max(large, d.Size)
	}
	return small, large
}

// zfsUnequal is how much ZFS uses of each disk of a mirror or raidz whose
// disks differ in size. It takes them (above 16 MiB) only with -f.
func zfsUnequal(layout string, ds []blockDev) (int64, bool) {
	small, large := diskSizes(ds)
	return small, layout != "single" && large-small > 16<<20
}

func stablePaths(ds []blockDev) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.stablePath()
	}
	return out
}

func minDisks(layout string, n int, mins map[string]int) error {
	if m, ok := mins[layout]; ok && n < m {
		return fmt.Errorf("a %s layout needs at least %d disks", layout, m)
	}
	return nil
}

// --- mountpoints and persistence ---

// fstabLine finds the active /etc/fstab line that mounts at mp.
func fstabLine(fstab, mp string) string {
	for _, line := range strings.Split(fstab, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && !strings.HasPrefix(f[0], "#") && filepath.Clean(unescapeMountPath(f[1])) == mp {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// fstabLineFor finds the active /etc/fstab line whose source is src.
func fstabLineFor(fstab, src string) string {
	for _, line := range strings.Split(fstab, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == src {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// freeMountpoint checks that a new pool or disk can be mounted at mp.
func (b *planBuilder) freeMountpoint(mp string) error {
	if slices.Contains(b.claimed, mp) {
		return fmt.Errorf("%s is used twice", mp)
	}
	st := b.env.Dir(mp)
	switch {
	case st.Mounted:
		return fmt.Errorf("something is already mounted at %s", mp)
	case st.Exists && !st.IsDir:
		return fmt.Errorf("%s exists and is not a folder", mp)
	case st.Exists && !st.Empty:
		return fmt.Errorf("%s is not empty: a pool mounted there would hide its files", mp)
	}
	if l := fstabLine(b.env.ReadFile(fstabPath), mp); l != "" {
		return fmt.Errorf("/etc/fstab already mounts something at %s: %s", mp, l)
	}
	for _, m := range b.env.MergerFS() {
		if m.Mountpoint == mp {
			return fmt.Errorf("mergerfs pool %s already uses %s", m.Name, mp)
		}
	}
	b.claimed = append(b.claimed, mp)
	return nil
}

// nextDiskDir picks the first /mnt/<prefix>N that is free.
func (b *planBuilder) nextDiskDir(prefix string, conf snapRAIDConf) (string, int) {
	for n := 1; ; n++ {
		mp := fmt.Sprintf("/mnt/%s%d", prefix, n)
		used := false
		for _, d := range append(append([]snapRAIDDisk(nil), conf.Data...), conf.Parity...) {
			// A parity may be split over several files.
			for _, p := range splitSnapRAIDParityPaths(d.Path) {
				if strings.HasPrefix(p+"/", mp+"/") {
					used = true
				}
			}
		}
		if !used && b.freeMountpoint(mp) == nil {
			return mp, n
		}
	}
}

// systemdUnitPath escapes a path the way `systemd-escape --path` does.
func systemdUnitPath(p string) string {
	p = strings.Trim(p, "/")
	if p == "" {
		return "-"
	}
	var sb strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '/':
			sb.WriteByte('-')
		case c == '.' && (i == 0 || p[i-1] == '/'):
			fmt.Fprintf(&sb, `\x%02x`, c)
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ':', c == '_', c == '.':
			sb.WriteByte(c)
		default:
			fmt.Fprintf(&sb, `\x%02x`, c)
		}
	}
	return sb.String()
}

// fstabSafe reports whether s can be written as one /etc/fstab field.
func fstabSafe(s string) bool {
	return s != "" && !strings.ContainsAny(s, " \t\n\\#")
}

// persistMounts records each mount in /etc/fstab (by filesystem UUID, with
// nofail so a missing disk never stops the machine from booting) and mounts
// it the way the machine will at boot.
func (b *planBuilder) persistMounts(lines []string, mps []string) {
	for _, mp := range mps {
		b.op(domain.StorageStep{Description: "Create the mount point", Op: "mkdir", File: mp})
	}
	b.op(domain.StorageStep{Description: "Mount it at every boot", Op: "append", File: fstabPath, Text: strings.Join(lines, "\n")})
	b.mountAll(mps)
	b.plan.Mountpoints = append(b.plan.Mountpoints, mps...)
}

func (b *planBuilder) mountAll(mps []string) {
	if b.env.Systemd() {
		b.run("Have systemd read /etc/fstab again", "systemctl", "daemon-reload")
		for _, mp := range mps {
			b.run("Mount "+mp, "systemctl", "start", systemdUnitPath(mp)+".mount")
		}
		return
	}
	for _, mp := range mps {
		b.run("Mount "+mp, "mount", mp)
	}
}

func (b *planBuilder) unmount(mp string) {
	if b.env.Systemd() && fstabLine(b.env.ReadFile(fstabPath), mp) != "" {
		b.run("Unmount "+mp, "systemctl", "stop", systemdUnitPath(mp)+".mount")
		return
	}
	b.run("Unmount "+mp, "umount", mp)
}

// forget removes mp's /etc/fstab line, if there is one.
func (b *planBuilder) forget(mp string) {
	line := fstabLine(b.env.ReadFile(fstabPath), mp)
	if line == "" {
		return
	}
	b.op(domain.StorageStep{Description: "Stop mounting " + mp + " at boot", Op: "remove", File: fstabPath, Text: line})
	if b.env.Systemd() {
		b.run("Have systemd read /etc/fstab again", "systemctl", "daemon-reload")
	}
}

// mkfs formats dev with a filesystem of the given UUID, returning the
// /etc/fstab line that mounts it at mp.
func (b *planBuilder) mkfs(dev, fs, uuid, mp string, parity bool) string {
	if fs == "xfs" {
		b.run("Make an XFS filesystem on "+dev, "mkfs.xfs", "-q", "-m", "uuid="+uuid, dev)
		b.publish(dev)
		return fmt.Sprintf("UUID=%s %s xfs defaults,nofail 0 2", uuid, mp)
	}
	args := []string{"-q", "-U", uuid}
	if parity {
		// Parity must hold as much as the largest data disk: reserve nothing.
		args = append(args, "-m", "0", "-T", "largefile4")
	}
	b.run("Make an ext4 filesystem on "+dev, "mkfs.ext4", append(args, dev)...)
	b.publish(dev)
	return fmt.Sprintf("UUID=%s %s ext4 defaults,nofail 0 2", uuid, mp)
}

// publish makes udev read the new filesystem on devs again and waits for
// it. Systemd mounts by UUID and fails the mount ("a dependency job
// failed") while udev still describes the device as it was before the
// format.
func (b *planBuilder) publish(devs ...string) {
	if b.env.Systemd() {
		b.run("Publish the new filesystem UUID", "udevadm", append([]string{"trigger", "--action=change", "--settle"}, devs...)...)
	}
}

func (b *planBuilder) mountpoint(def string) (string, error) {
	mp := b.req.Mountpoint
	if mp == "" {
		mp = def
	}
	if !fstabSafe(mp) {
		return "", fmt.Errorf("mountpoint %q can't be written to /etc/fstab", mp)
	}
	return mp, b.freeMountpoint(mp)
}

// --- actions ---

func (b *planBuilder) wipe() error {
	d, err := b.disk(b.req.Devices[0])
	if err != nil {
		return err
	}
	if why := b.inUse(d); why != "" {
		return fmt.Errorf("%s can't be wiped: %s", b.req.Devices[0], why)
	}
	b.plan.Destructive = true
	b.plan.Summary = fmt.Sprintf("Wipe all filesystem and partition signatures on %s", d.Path)
	b.plan.ConfirmPhrase = "wipe " + d.Name
	b.warn("All existing data and partition tables on %s will be permanently destroyed.", d.Path)
	var parts []string
	for _, c := range d.Children {
		if c.Type == "part" {
			parts = append(parts, c.Path)
		}
	}
	if len(parts) > 0 {
		// Erasing only the partition table leaves the old ZFS labels, RAID
		// superblocks and filesystems in place, and they come back as soon as
		// a partition is made at the same offset again.
		b.run("Erase signatures inside each partition", "wipefs", append([]string{"-a"}, parts...)...)
	}
	b.run("Erase filesystem and partition signatures", "wipefs", "-a", d.stablePath())
	return nil
}

func (b *planBuilder) create() error {
	if b.req.Kind == "mergerfs" {
		return b.existingBranches()
	}
	r := b.req
	b.plan.Destructive = true
	b.plan.ConfirmPhrase = "create " + r.Pool
	b.warn("Target disks will be formatted and all existing data on them erased.")
	switch r.Kind {
	case "zfs":
		return b.createZFS()
	case "btrfs":
		return b.createBtrfs()
	case "mdadm":
		return b.createMD()
	case "lvm":
		return b.createLVM()
	case "snapraid":
		return b.createSnapRAID()
	}
	return fmt.Errorf("create_pool unsupported for %s", r.Kind)
}

var zfsMinDisks = map[string]int{"mirror": 2, "raidz1": 3, "raidz2": 4, "raidz3": 5}

func (b *planBuilder) createZFS() error {
	r := b.req
	if err := b.need("zpool"); err != nil {
		return err
	}
	if _, ok := b.env.ZFSPool(r.Pool); ok || slices.Contains(b.env.ZFSImportable(), r.Pool) {
		return fmt.Errorf("a ZFS pool named %s already exists", r.Pool)
	}
	if r.Layout == "single" && len(r.Devices) != 1 {
		return errors.New("a single-disk pool takes exactly one disk; pick mirror or raidz for more")
	}
	if err := minDisks(r.Layout, len(r.Devices), zfsMinDisks); err != nil {
		return err
	}
	disks, err := b.newDisks(r.Devices)
	if err != nil {
		return err
	}
	mp, err := b.mountpoint("/mnt/" + r.Pool)
	if err != nil {
		return err
	}
	b.plan.Summary = fmt.Sprintf("Create ZFS pool %q (%s) across %d disk(s), mounted at %s", r.Pool, r.Layout, len(disks), mp)
	args := []string{"create"}
	if small, unequal := zfsUnequal(r.Layout, disks); unequal {
		// newDisk has seen that the disks are blank, which -f skips too.
		args = append(args, "-f")
		b.warn("The disks differ in size: ZFS uses only %s of each.", sizeText(small))
	}
	args = append(args, "-o", "ashift=12", "-O", "compression=lz4", "-O", "acltype=posixacl", "-O", "xattr=sa", "-m", mp, r.Pool)
	if r.Layout != "single" {
		args = append(args, r.Layout)
	}
	b.run("Create the ZFS pool from the disks' /dev/disk/by-id names, which survive a reboot", "zpool", append(args, stablePaths(disks)...)...)
	b.plan.Mountpoints = []string{mp}
	b.byIDWarning(disks)
	b.nixosPoolWarning()
	if r.Layout == "single" {
		b.warn("A single-disk pool has no second copy: attach a disk later to make it a mirror.")
	}
	return nil
}

// nixosPoolWarning: NixOS imports only the ZFS pools its configuration names.
func (b *planBuilder) nixosPoolWarning() {
	if b.env.NixOS() {
		b.warn("NixOS imports %[1]s at boot only if its configuration names it: add %[1]q to boot.zfs.extraPools.", b.req.Pool)
	}
}

func (b *planBuilder) byIDWarning(disks []blockDev) {
	for _, d := range disks {
		if d.ByID == "" {
			b.warn("%s has no /dev/disk/by-id name; it is used by its kernel name, which can change between boots.", d.Path)
		}
	}
}

var btrfsMinDisks = map[string]int{"raid1": 2, "raid1c3": 3, "raid1c4": 4, "raid10": 4}

func (b *planBuilder) createBtrfs() error {
	r := b.req
	if err := b.need("mkfs.btrfs", "btrfs", "mount"); err != nil {
		return err
	}
	if _, ok := b.env.Btrfs(r.Pool); ok {
		return fmt.Errorf("a Btrfs filesystem labelled %s already exists", r.Pool)
	}
	if err := minDisks(r.Layout, len(r.Devices), btrfsMinDisks); err != nil {
		return err
	}
	disks, err := b.newDisks(r.Devices)
	if err != nil {
		return err
	}
	mp, err := b.mountpoint("/mnt/" + r.Pool)
	if err != nil {
		return err
	}
	uuid := b.ids.uuid()
	b.plan.Summary = fmt.Sprintf("Create Btrfs filesystem %q (%s) across %d disk(s), mounted at %s", r.Pool, r.Layout, len(disks), mp)
	args := []string{"-L", r.Pool, "-U", uuid, "-d", r.Layout}
	if r.Layout != "single" {
		args = append(args, "-m", r.Layout)
	}
	b.run("Format the Btrfs filesystem", "mkfs.btrfs", append(args, stablePaths(disks)...)...)
	b.publish(stablePaths(disks)...)
	b.persistMounts([]string{fmt.Sprintf("UUID=%s %s btrfs defaults,nofail 0 0", uuid, mp)}, []string{mp})
	if r.Layout == "single" {
		b.warn("The single profile keeps one copy of your data: a failed disk loses files.")
	}
	return nil
}

var mdMinDisks = map[string]int{"raid1": 2, "raid5": 3, "raid6": 4, "raid10": 4}

func (b *planBuilder) createMD() error {
	r := b.req
	if err := b.need("mdadm", "mkfs."+r.Filesystem, "mount"); err != nil {
		return err
	}
	if _, ok := b.env.MDArray(r.Pool); ok || b.env.Dir("/dev/"+r.Pool).Exists {
		return fmt.Errorf("an md array %s already exists", r.Pool)
	}
	conf := b.env.MdadmConfPath()
	if mdConfLine(b.env.ReadFile(conf), "/dev/"+r.Pool, "") != "" {
		return fmt.Errorf("%s already names an array /dev/%s: pick another name", conf, r.Pool)
	}
	if err := minDisks(r.Layout, len(r.Devices), mdMinDisks); err != nil {
		return err
	}
	disks, err := b.newDisks(r.Devices)
	if err != nil {
		return err
	}
	mp, err := b.mountpoint("/mnt/" + r.Pool)
	if err != nil {
		return err
	}
	arr := "/dev/" + r.Pool
	arrUUID, fsUUID := mdUUID(b.ids.uuid()), b.ids.uuid()
	b.plan.Summary = fmt.Sprintf("Create mdadm %s array %s across %d disk(s) with %s, mounted at %s", r.Layout, r.Pool, len(disks), r.Filesystem, mp)
	args := []string{"--create", arr, "--metadata=1.2", "--bitmap=internal", "--level=" + strings.TrimPrefix(r.Layout, "raid"),
		fmt.Sprintf("--raid-devices=%d", len(disks)), "--uuid=" + arrUUID}
	if small, large := diskSizes(disks); large-small > large/200 {
		// mdadm asks before it takes disks that differ by more than 1%, and
		// nobody is there to answer. newDisk has seen that they are blank.
		args = append(args, "--run")
		b.warn("The disks differ in size: the array uses only %s of each.", sizeText(small))
	}
	b.run("Create the RAID array", "mdadm", append(args, stablePaths(disks)...)...)
	b.run("Erase anything left inside the new array", "wipefs", "-a", arr)
	line := b.mkfs(arr, r.Filesystem, fsUUID, mp, false)
	b.op(domain.StorageStep{Description: "Record the array so it keeps its name at boot", Op: "append", File: conf,
		Text: fmt.Sprintf("ARRAY %s metadata=1.2 UUID=%s", arr, arrUUID)})
	b.initramfs()
	b.persistMounts([]string{line}, []string{mp})
	return nil
}

// initramfs updates the initramfs where the distribution keeps a copy of
// mdadm.conf in it, so arrays are assembled under their recorded names.
func (b *planBuilder) initramfs() {
	if b.env.HasTool("update-initramfs") {
		b.run("Copy the array list into the initramfs", "update-initramfs", "-u")
	}
}

// mdConfLine finds the ARRAY line of mdadm.conf for dev or uuid.
func mdConfLine(conf, dev, uuid string) string {
	for _, line := range strings.Split(conf, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "ARRAY" {
			continue
		}
		if f[1] == dev {
			return strings.TrimSpace(line)
		}
		if uuid != "" && slices.Contains(f[2:], "UUID="+uuid) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

func (b *planBuilder) createLVM() error {
	if b.env.Systemd() {
		if err := b.need("udevadm"); err != nil {
			return err
		}
	}
	r := b.req
	if err := b.need("pvcreate", "vgcreate", "lvcreate", "mkfs."+r.Filesystem, "mount"); err != nil {
		return err
	}
	if _, ok := b.env.VG(r.Pool); ok {
		return fmt.Errorf("a volume group %s already exists", r.Pool)
	}
	disks, err := b.newDisks(r.Devices)
	if err != nil {
		return err
	}
	mp, err := b.mountpoint("/mnt/" + r.Pool)
	if err != nil {
		return err
	}
	lv := "/dev/" + r.Pool + "/data"
	b.plan.Summary = fmt.Sprintf("Create LVM volume group %s on %d disk(s) with one %s volume mounted at %s", r.Pool, len(disks), r.Filesystem, mp)
	devs := stablePaths(disks)
	b.run("Make the disks LVM physical volumes", "pvcreate", devs...)
	b.run("Create the volume group", "vgcreate", append([]string{r.Pool}, devs...)...)
	b.run("Create one logical volume over all of it", "lvcreate", "--wipesignatures", "n", "-l", "100%FREE", "-n", "data", r.Pool)
	b.run("Erase anything left inside the new volume", "wipefs", "-a", lv)
	line := b.mkfs(lv, r.Filesystem, b.ids.uuid(), mp, false)
	b.persistMounts([]string{line}, []string{mp})
	if len(disks) > 1 {
		b.warn("A linear volume group keeps one copy of your data: a failed disk loses the volume.")
	}
	return nil
}

func (b *planBuilder) snapRAIDConf() (snapRAIDConf, string) {
	raw := b.env.ReadFile(snapRAIDConfPath)
	return parseSnapRAIDConf(raw), raw
}

// createSnapRAID builds the mixed-disk array: each data disk and parity disk
// gets its own filesystem, mounted at /mnt/diskN and /mnt/parityN, SnapRAID
// protects the data disks with the parity disks, and mergerfs joins the data
// disks into one folder. A data disk the request keeps is not formatted: its
// filesystem stays mounted where /etc/fstab mounts it, files and all. A data
// disk that holds files and is not kept is refused, here, from the disks as
// they are when the plan is made and again when it runs.
func (b *planBuilder) createSnapRAID() error {
	r := b.req
	if err := b.need("snapraid", "mergerfs", "mkfs."+r.Filesystem, "mount"); err != nil {
		return err
	}
	conf, _ := b.snapRAIDConf()
	if len(conf.Data) > 0 || len(conf.Parity) > 0 {
		return fmt.Errorf("%s already configures a SnapRAID array; this machine can have one", snapRAIDConfPath)
	}
	if b.env.Dir(snapRAIDContentDir + "/snapraid.content").Exists {
		return fmt.Errorf("%s/snapraid.content is left from an old array: move it away first", snapRAIDContentDir)
	}
	type member struct {
		d  blockDev
		mp string // a kept disk's mount point
	}
	var data []member
	for _, dev := range r.Devices {
		var m member
		var err error
		if slices.Contains(r.Keep, dev) {
			m.d, m.mp, err = b.keptMember(dev)
		} else {
			m.d, err = b.formattedMember(dev, "data")
		}
		if err != nil {
			return err
		}
		data = append(data, m)
	}
	var parity []blockDev
	for _, dev := range r.ParityDevices {
		p, err := b.formattedMember(dev, "parity")
		if err != nil {
			return err
		}
		parity = append(parity, p)
	}
	var largest int64
	for _, d := range data {
		largest = max(largest, d.d.Size)
	}
	for _, p := range parity {
		if p.Size < largest {
			return fmt.Errorf("parity disk %s (%d bytes) is smaller than the largest data disk (%d bytes): parity must be at least as large", p.Path, p.Size, largest)
		}
	}
	// Kept disks already in one mergerfs pool stay joined there; a new pool
	// joins the data disks otherwise.
	var joined *mergerFSMount
	for _, m := range b.env.MergerFS() {
		if slices.ContainsFunc(data, func(d member) bool { return d.mp != "" && slices.Contains(m.Branches, d.mp) }) {
			if joined != nil {
				return fmt.Errorf("the kept disks are in two mergerfs pools, %s and %s: SnapRAID protects the disks of one", joined.Name, m.Name)
			}
			joined = &m
		}
	}
	poolMP := ""
	if joined != nil {
		for _, d := range data {
			if d.mp == "" || !slices.Contains(joined.Branches, d.mp) {
				what := d.mp
				if what == "" {
					what = d.d.Path
				}
				return fmt.Errorf("mergerfs pool %s joins some of these disks but not %s: add it to the pool first", joined.Name, what)
			}
		}
		if r.Mountpoint != "" && filepath.Clean(r.Mountpoint) != joined.Mountpoint {
			return fmt.Errorf("the disks are already joined at %s, not %s", joined.Mountpoint, r.Mountpoint)
		}
	} else {
		var err error
		if poolMP, err = b.mountpoint("/srv/" + r.Pool); err != nil {
			return err
		}
	}
	var lines, mps, dataDirs, names []string
	confText := []string{"# SnapRAID array made by Diskyard"}
	var contents, dataLines []string
	contents = append(contents, "content "+snapRAIDContentDir+"/snapraid.content")
	smallest := int64(0)
	kept, erased := 0, 0
	for i, d := range data {
		mp, name := d.mp, ""
		if mp != "" {
			name = filepath.Base(mp)
			if !domain.SnapRAIDDiskNameRe.MatchString(name) || slices.Contains(names, name) {
				name = fmt.Sprintf("d%d", i+1)
			}
			b.plan.Disks = append(b.plan.Disks, planDisk(d.d, "data", "kept", mp))
			kept++
		} else {
			var n int
			mp, n = b.nextDiskDir("disk", conf)
			name = fmt.Sprintf("d%d", n)
			lines = append(lines, b.mkfs(d.d.stablePath(), r.Filesystem, b.ids.uuid(), mp, false))
			mps = append(mps, mp)
			b.plan.Disks = append(b.plan.Disks, planDisk(d.d, "data", "erased", mp))
			erased++
		}
		if slices.Contains(names, name) {
			return fmt.Errorf("two data disks would be named %s", name)
		}
		names = append(names, name)
		dataDirs = append(dataDirs, mp)
		dataLines = append(dataLines, fmt.Sprintf("data %s %s/", name, mp))
		contents = append(contents, "content "+mp+"/snapraid.content")
		if smallest == 0 || d.d.Size < smallest {
			smallest = d.d.Size
		}
	}
	for i, p := range parity {
		mp, _ := b.nextDiskDir("parity", conf)
		lines = append(lines, b.mkfs(p.stablePath(), r.Filesystem, b.ids.uuid(), mp, true))
		mps = append(mps, mp)
		key := "parity"
		if i > 0 {
			key = fmt.Sprintf("%d-parity", i+1)
		}
		confText = append(confText, fmt.Sprintf("%s %s/snapraid.%s", key, mp, key))
		b.plan.Disks = append(b.plan.Disks, planDisk(p, "parity", "erased", mp))
		erased++
	}
	confText = append(confText, contents...)
	confText = append(confText, dataLines...)
	confText = append(confText, "exclude *.unrecoverable", "exclude /lost+found/", "exclude /tmp/")
	b.persistMounts(lines, mps)
	if !b.env.Dir(snapRAIDContentDir).Exists {
		b.op(domain.StorageStep{Description: "Create the folder for SnapRAID's own content file", Op: "mkdir", File: snapRAIDContentDir})
	}
	b.op(domain.StorageStep{Description: "Configure SnapRAID", Op: "append", File: snapRAIDConfPath, Text: strings.Join(confText, "\n")})
	if joined == nil {
		b.persistMounts([]string{mergerfsLine(r.Pool, poolMP, dataDirs, smallest)}, []string{poolMP})
		b.plan.Summary = fmt.Sprintf("Create a SnapRAID array of %d data and %d parity disk(s), joined by mergerfs at %s", len(data), len(parity), poolMP)
	} else {
		b.plan.Summary = fmt.Sprintf("Create a SnapRAID array of %d data and %d parity disk(s); mergerfs pool %s already joins them at %s", len(data), len(parity), joined.Name, joined.Mountpoint)
	}
	// Every disk, by what happens to it, before anything else.
	var notes []string
	if kept > 0 {
		notes = append(notes, fmt.Sprintf("%d disk(s) kept as is: their files stay. %d disk(s) ERASED: everything on them is lost.", kept, erased))
	} else {
		notes = append(notes, "Target disks will be formatted and all existing data on them erased.")
	}
	for _, d := range b.plan.Disks {
		if d.Fate == "kept" {
			notes = append(notes, fmt.Sprintf("Kept as is, data disk at %s: %s", d.Mountpoint, diskWords(d)))
		} else {
			notes = append(notes, fmt.Sprintf("ERASED, %s disk: %s", d.Role, diskWords(d)))
		}
	}
	b.plan.Warnings = append(notes, "Run Sync once files are on the array: until then SnapRAID protects nothing.")
	if kept > 0 {
		b.warn("The first Sync reads every file on the kept disks and takes hours on large disks. Start it when you are ready.")
	}
	if len(data) == 1 {
		b.warn("With one data disk the pool is that disk alone; add data disks later as you need room.")
	}
	return nil
}

// mergerfsLine is the /etc/fstab line that mounts a mergerfs pool at boot:
// only once every branch disk is mounted, so it never joins the empty
// folders a missing disk leaves behind on the system disk.
func mergerfsLine(name, mp string, branches []string, smallest int64) string {
	opts := []string{"allow_other", "cache.files=off", "category.create=mfs", "moveonenospc=true",
		"minfreespace=" + mergerfsMinFree(smallest), "fsname=" + name, "nofail"}
	for _, br := range branches {
		opts = append(opts, "x-systemd.requires-mounts-for="+br)
	}
	return fmt.Sprintf("%s %s fuse.mergerfs %s 0 0", strings.Join(branches, ":"), mp, strings.Join(opts, ","))
}

// mergerfsMinFree keeps new files off a disk with less than 5% of the
// smallest disk free, at most 20G.
func mergerfsMinFree(smallest int64) string {
	m := smallest / 20 >> 20
	if m > 20*1024 || m <= 0 {
		return "20G"
	}
	return fmt.Sprintf("%dM", max(m, 1))
}

func (b *planBuilder) add() error {
	if len(b.req.Branches) > 0 {
		return b.existingBranches()
	}
	r := b.req
	b.plan.Destructive = true
	b.plan.ConfirmPhrase = "add to " + r.Pool
	b.warn("Added disk(s) will be formatted and joined into %s.", r.Pool)
	switch r.Kind {
	case "zfs":
		pool, ok := b.env.ZFSPool(r.Pool)
		if !ok {
			return fmt.Errorf("no imported ZFS pool %s", r.Pool)
		}
		if err := minDisks(r.Layout, len(r.Devices), zfsMinDisks); err != nil {
			return err
		}
		disks, err := b.newDisks(r.Devices)
		if err != nil {
			return err
		}
		b.plan.Summary = fmt.Sprintf("Add a %s vdev of %d disk(s) to ZFS pool %s", r.Layout, len(disks), r.Pool)
		args := []string{"add"}
		if small, unequal := zfsUnequal(r.Layout, disks); unequal && pool.allLike(r.Layout, len(disks)) {
			args = append(args, "-f")
			b.warn("The disks differ in size: ZFS uses only %s of each.", sizeText(small))
		}
		args = append(args, r.Pool)
		if r.Layout != "single" {
			args = append(args, r.Layout)
		}
		b.run("Add the disks to the pool", "zpool", append(args, stablePaths(disks)...)...)
		b.byIDWarning(disks)
		if len(pool.Members) == 1 {
			b.warn("To turn a single-disk pool into a mirror, attach the disk instead: adding it makes a stripe with no second copy.")
		}
		b.warn("ZFS refuses to add a vdev with less redundancy than the pool has. A vdev can't be removed again from a pool with raidz.")
		b.plan.Mountpoints = []string{pool.Mountpoint}
		return nil
	case "btrfs":
		fs, ok := b.env.Btrfs(r.Pool)
		if !ok {
			return fmt.Errorf("no Btrfs filesystem %s", r.Pool)
		}
		if fs.Mountpoint == "" {
			return fmt.Errorf("Btrfs filesystem %s is not mounted: mount it first", r.Pool)
		}
		disks, err := b.newDisks(r.Devices)
		if err != nil {
			return err
		}
		b.plan.Summary = fmt.Sprintf("Add %d disk(s) to Btrfs filesystem %s at %s", len(disks), r.Pool, fs.Mountpoint)
		b.run("Add the disks to the filesystem", "btrfs", append(append([]string{"device", "add"}, stablePaths(disks)...), fs.Mountpoint)...)
		b.warn("Existing data stays where it is; new data spreads over every disk. Run a balance later to spread the old data too.")
		return nil
	case "mdadm":
		return b.addMD()
	case "lvm":
		vg, ok := b.env.VG(r.Pool)
		if !ok {
			return fmt.Errorf("no volume group %s", r.Pool)
		}
		if err := b.systemVG(r.Pool, vg); err != nil {
			return err
		}
		disks, err := b.newDisks(r.Devices)
		if err != nil {
			return err
		}
		devs := stablePaths(disks)
		b.plan.Summary = fmt.Sprintf("Add %d disk(s) to volume group %s", len(disks), r.Pool)
		b.run("Make the disks LVM physical volumes", "pvcreate", devs...)
		b.run("Add them to the volume group", "vgextend", append([]string{r.Pool}, devs...)...)
		for _, lv := range vg.LVs {
			if lv.Name == "data" {
				b.run("Grow the volume and its filesystem into the new space", "lvextend", "--resizefs", "-l", "+100%FREE", lv.Path)
				return nil
			}
		}
		b.warn("The new space is free in the volume group; no volume was grown.")
		return nil
	case "snapraid", "mergerfs":
		return b.addArrayDisk()
	}
	return fmt.Errorf("add_disk unsupported for %s", r.Kind)
}

func (b *planBuilder) addMD() error {
	r := b.req
	arr, ok := b.env.MDArray(r.Pool)
	if !ok {
		return fmt.Errorf("no md array %s", r.Pool)
	}
	d, err := b.newDisk(r.Devices[0])
	if err != nil {
		return err
	}
	if arr.ComponentSize > 0 && d.Size < arr.ComponentSize {
		return fmt.Errorf("%s (%d bytes) is smaller than the array's members (%d bytes)", d.Path, d.Size, arr.ComponentSize)
	}
	dev := d.stablePath()
	if arr.Degraded > 0 {
		b.plan.Summary = fmt.Sprintf("Rebuild degraded array %s onto %s", r.Pool, dev)
		b.run("Add the disk; the array rebuilds onto it", "mdadm", arr.Dev, "--add", dev)
		b.warn("The rebuild runs in the background; the array has no spare copy until it ends.")
		return nil
	}
	if r.Layout == "spare" {
		b.plan.Summary = fmt.Sprintf("Add %s to array %s as a hot spare", dev, r.Pool)
		b.run("Add the disk as a spare", "mdadm", arr.Dev, "--add", dev)
		return nil
	}
	switch arr.Level {
	case "raid1", "raid5", "raid6":
	default:
		return fmt.Errorf("Diskyard grows raid1, raid5 and raid6 arrays, not %s; add the disk as a spare instead", arr.Level)
	}
	b.plan.Summary = fmt.Sprintf("Grow array %s (%s) from %d to %d disks with %s", r.Pool, arr.Level, arr.RaidDisks, arr.RaidDisks+1, dev)
	b.run("Add the disk", "mdadm", arr.Dev, "--add", dev)
	b.run("Make it an active member", "mdadm", "--grow", arr.Dev, fmt.Sprintf("--raid-devices=%d", arr.RaidDisks+1))
	if arr.Level == "raid1" {
		b.warn("A raid1 array gains another copy, not room.")
		return nil
	}
	b.op(domain.StorageStep{Description: "Wait for the array to reshape onto the new disk", Op: "await", Program: "mdadm", Args: []string{"reshape"}, Text: r.Pool})
	top, err := b.env.Disk(arr.Dev)
	if err == nil && top.FSType != "" {
		mp := firstMount(top)
		switch {
		case top.FSType == "ext4":
			b.run("Grow the filesystem into the new room", "resize2fs", arr.Dev)
		case top.FSType == "xfs" && mp != "":
			b.run("Grow the filesystem into the new room", "xfs_growfs", mp)
		default:
			b.warn("The %s filesystem on %s is not grown; grow it yourself once the reshape ends.", top.FSType, arr.Dev)
		}
	}
	b.warn("A reshape takes hours on large disks; the plan waits until it ends.")
	return nil
}

func firstMount(d blockDev) string {
	for _, mp := range d.Mountpoints {
		if strings.HasPrefix(mp, "/") {
			return mp
		}
	}
	return ""
}

// snapRAIDDiskMarker is the file that tells a new data disk from an empty or
// unmounted one.
const snapRAIDDiskMarker = ".snapraid-disk"

// addArrayDisk formats a new disk, mounts it at the next /mnt/diskN and adds
// it as a branch to the mergerfs pool (kind mergerfs) or as a data disk to
// the SnapRAID array and to every mergerfs pool over its disks (kind snapraid).
func (b *planBuilder) addArrayDisk() error {
	r := b.req
	if err := b.need("mkfs."+r.Filesystem, "mount"); err != nil {
		return err
	}
	conf, _ := b.snapRAIDConf()
	var pools []mergerFSMount
	if r.Kind == "snapraid" {
		if len(conf.Data) == 0 {
			return fmt.Errorf("%s configures no SnapRAID array", snapRAIDConfPath)
		}
		for _, m := range b.env.MergerFS() {
			for _, d := range conf.Data {
				if slices.Contains(m.Branches, d.Path) {
					pools = append(pools, m)
					break
				}
			}
		}
	} else {
		m, err := b.mergerfsPool(r.Pool)
		if err != nil {
			return err
		}
		pools = append(pools, m)
	}
	d, err := b.newDisk(r.Devices[0])
	if err != nil {
		return err
	}
	mp, n := b.nextDiskDir("disk", conf)
	b.plan.Summary = fmt.Sprintf("Add %s to %s as %s", d.stablePath(), r.Pool, mp)
	line := b.mkfs(d.stablePath(), r.Filesystem, b.ids.uuid(), mp, false)
	b.persistMounts([]string{line}, []string{mp})
	if r.Kind == "snapraid" {
		name := fmt.Sprintf("d%d", n)
		for _, dd := range conf.Data {
			if dd.Name == name {
				return fmt.Errorf("%s already has a data disk %s", snapRAIDConfPath, name)
			}
		}
		// Sync refuses an empty data disk, which is what a disk that was wiped
		// or not mounted looks like. A new XFS disk is empty too, so it gets a
		// file that disappears with the filesystem.
		b.op(domain.StorageStep{Description: "Mark it as a SnapRAID data disk", Op: "append", File: mp + "/" + snapRAIDDiskMarker, Text: "SnapRAID data disk " + name})
		b.op(domain.StorageStep{Description: "Add it to the SnapRAID array", Op: "append", File: snapRAIDConfPath, Text: fmt.Sprintf("data %s %s/", name, mp)})
		for _, p := range conf.Parity {
			if st := b.env.Dir(filepath.Dir(p.Path)); st.Exists {
				if pd, err := b.env.Disk(p.Path); err == nil && pd.Size < d.Size {
					b.warn("%s is larger than parity disk %s: parity can only cover as much data as it holds.", d.Path, p.Name)
				}
			}
		}
		b.warn("The new disk is protected after the next Sync.")
	}
	for _, m := range pools {
		b.addBranch(m, mp)
	}
	return nil
}

func (b *planBuilder) mergerfsPool(name string) (mergerFSMount, error) {
	for _, m := range b.env.MergerFS() {
		if m.Name == name {
			return m, nil
		}
	}
	return mergerFSMount{}, fmt.Errorf("no mergerfs pool %s", name)
}

// addBranch adds a branch to a running mergerfs pool and to its /etc/fstab
// line, so the change lasts.
func (b *planBuilder) addBranch(m mergerFSMount, branch string) {
	if m.Mounted {
		b.op(domain.StorageStep{Description: "Add " + branch + " to the mergerfs pool at " + m.Mountpoint, Op: "branches", File: m.Mountpoint, Text: "+>" + branch})
	}
	b.rewriteMergerfsLine(m, func(brs []string) []string { return append(brs, branch) }, "x-systemd.requires-mounts-for="+branch, "")
}

func (b *planBuilder) rewriteMergerfsLine(m mergerFSMount, edit func([]string) []string, addOpt, dropOpt string) {
	line := fstabLine(b.env.ReadFile(fstabPath), m.Mountpoint)
	f := strings.Fields(line)
	if len(f) < 4 || (f[2] != "fuse.mergerfs" && f[2] != "mergerfs") {
		b.warn("/etc/fstab does not mount the pool at %s, so this change lasts only until it is mounted again.", m.Mountpoint)
		return
	}
	brs := strings.Split(f[0], ":")
	for _, br := range brs {
		if hasGlobMeta(br) {
			b.warn("/etc/fstab lists the pool's branches as %s; check that it still matches the disks you want.", f[0])
			return
		}
	}
	f[0] = strings.Join(edit(brs), ":")
	opts := strings.Split(f[3], ",")
	if dropOpt != "" {
		opts = slices.DeleteFunc(opts, func(o string) bool { return o == dropOpt })
	}
	if addOpt != "" && !slices.Contains(opts, addOpt) {
		opts = append(opts, addOpt)
	}
	f[3] = strings.Join(opts, ",")
	b.op(domain.StorageStep{Description: "Keep the new branch list in /etc/fstab", Op: "replace", File: fstabPath, Text: line, NewText: strings.Join(f, " ")})
}

func (b *planBuilder) attach() error {
	r := b.req
	pool, ok := b.env.ZFSPool(r.Pool)
	if !ok {
		return fmt.Errorf("no imported ZFS pool %s", r.Pool)
	}
	target, size, err := b.zfsMember(pool, r.TargetMember, true)
	if err != nil {
		return err
	}
	d, err := b.newDisk(r.Devices[0])
	if err != nil {
		return err
	}
	if size > 0 && d.Size < size {
		return fmt.Errorf("%s (%d bytes) is smaller than %s (%d bytes)", d.Path, d.Size, target, size)
	}
	b.plan.Destructive = true
	b.plan.ConfirmPhrase = "attach to " + r.Pool
	b.warn("%s will be overwritten with a copy of %s.", d.Path, target)
	if strings.HasPrefix(target, "raidz") {
		b.plan.Summary = fmt.Sprintf("Expand %s in ZFS pool %s with %s", target, r.Pool, d.stablePath())
		b.warn("A raidz expansion can't be undone: the disk never leaves the vdev again. It needs OpenZFS 2.3 or later.")
	} else {
		b.plan.Summary = fmt.Sprintf("Mirror %s in ZFS pool %s onto %s", target, r.Pool, d.stablePath())
	}
	b.run("Attach the disk", "zpool", "attach", r.Pool, target, d.stablePath())
	b.byIDWarning([]blockDev{d})
	return nil
}

var zfsRaidzVdevRe = regexp.MustCompile(`^raidz[1-3]-[0-9]+$`)

// zfsMember finds the pool member (or, with vdevs, the raidz vdev) a request
// names, returning the name zpool knows it by and its size when known.
func (b *planBuilder) zfsMember(pool zfsPoolInfo, name string, vdevs bool) (string, int64, error) {
	if vdevs && zfsRaidzVdevRe.MatchString(name) && slices.Contains(pool.Vdevs, name) {
		return name, 0, nil
	}
	for _, m := range pool.Members {
		if m.Path == name || m.Name == name {
			var size int64
			if strings.HasPrefix(m.Path, "/dev/") {
				if d, err := b.env.Disk(m.Path); err == nil {
					size = d.Size
				}
			}
			return m.Path, size, nil
		}
	}
	return "", 0, fmt.Errorf("%s is not a member of pool %s", name, b.req.Pool)
}

func (b *planBuilder) replace() error {
	r := b.req
	b.plan.Destructive = true
	b.plan.ConfirmPhrase = "replace " + r.TargetMember
	switch r.Kind {
	case "zfs":
		pool, ok := b.env.ZFSPool(r.Pool)
		if !ok {
			return fmt.Errorf("no imported ZFS pool %s", r.Pool)
		}
		target, size, err := b.zfsMember(pool, r.TargetMember, false)
		if err != nil {
			return err
		}
		d, err := b.newDisk(r.Devices[0])
		if err != nil {
			return err
		}
		if size > 0 && d.Size < size {
			return fmt.Errorf("%s (%d bytes) is smaller than %s (%d bytes)", d.Path, d.Size, target, size)
		}
		b.plan.Summary = fmt.Sprintf("Replace %s in ZFS pool %s with %s", target, r.Pool, d.stablePath())
		b.warn("Replacement disk %s will be overwritten with resilvered data.", d.Path)
		b.run("Replace the member; ZFS resilvers onto the new disk", "zpool", "replace", r.Pool, target, d.stablePath())
		b.byIDWarning([]blockDev{d})
		return nil
	case "btrfs":
		return b.replaceBtrfs()
	case "mdadm":
		return b.replaceMD()
	case "snapraid":
		return b.replaceSnapRAID()
	}
	return fmt.Errorf("replace_disk unsupported for %s", r.Kind)
}

var btrfsDevidNumRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

func (b *planBuilder) replaceBtrfs() error {
	r := b.req
	fs, ok := b.env.Btrfs(r.Pool)
	if !ok {
		return fmt.Errorf("no Btrfs filesystem %s", r.Pool)
	}
	target := r.TargetMember
	var size int64
	switch {
	case btrfsDevidNumRe.MatchString(target):
		if !slices.Contains(fs.Missing, target) {
			return fmt.Errorf("devid %s is not a missing device of %s", target, r.Pool)
		}
	case slices.Contains(fs.Devices, target):
		if d, err := b.env.Disk(target); err == nil {
			size = d.Size
		}
	default:
		return fmt.Errorf("%s is not a device of Btrfs filesystem %s: name its path or, when it is missing, its devid", target, r.Pool)
	}
	d, err := b.newDisk(r.Devices[0])
	if err != nil {
		return err
	}
	if size > 0 && d.Size < size {
		return fmt.Errorf("%s (%d bytes) is smaller than %s (%d bytes)", d.Path, d.Size, target, size)
	}
	mp := fs.Mountpoint
	if mp == "" {
		mp = mountpointOf(b.env.ReadFile(fstabPath), "UUID="+fs.UUID)
		if mp == "" || len(fs.Missing) == 0 {
			return fmt.Errorf("Btrfs filesystem %s is not mounted: mount it first", r.Pool)
		}
		b.run("Mount the filesystem without its missing disk", "mount", "-o", "degraded", mp)
	}
	b.plan.Summary = fmt.Sprintf("Replace %s in Btrfs filesystem %s with %s", target, r.Pool, d.stablePath())
	b.warn("Replacement disk %s will be overwritten.", d.Path)
	b.run("Copy the data onto the new disk", "btrfs", "replace", "start", "-B", target, d.stablePath(), mp)
	if len(fs.Missing) > 0 {
		b.warn("Data written while the filesystem was degraded may have a single copy; run a balance afterwards to restore the second copy.")
	}
	return nil
}

func mountpointOf(fstab, src string) string {
	if f := strings.Fields(fstabLineFor(fstab, src)); len(f) >= 2 {
		return f[1]
	}
	return ""
}

func (b *planBuilder) replaceMD() error {
	r := b.req
	arr, ok := b.env.MDArray(r.Pool)
	if !ok {
		return fmt.Errorf("no md array %s", r.Pool)
	}
	if arr.Level == "raid0" || arr.Level == "linear" {
		return fmt.Errorf("%s array %s keeps no second copy to rebuild from", arr.Level, r.Pool)
	}
	d, err := b.newDisk(r.Devices[0])
	if err != nil {
		return err
	}
	if arr.ComponentSize > 0 && d.Size < arr.ComponentSize {
		return fmt.Errorf("%s (%d bytes) is smaller than the array's members (%d bytes)", d.Path, d.Size, arr.ComponentSize)
	}
	var member *mdMember
	if strings.HasPrefix(r.TargetMember, "/dev/") {
		want := r.TargetMember
		if t, err := b.env.Disk(want); err == nil {
			want = t.Path
		}
		for i := range arr.Members {
			if arr.Members[i].Dev == want {
				member = &arr.Members[i]
			}
		}
	}
	if member == nil && arr.Degraded == 0 {
		return fmt.Errorf("%s is not a member of %s", r.TargetMember, r.Pool)
	}
	// Marking a disk failed takes effect at once, and mdadm before 4.3 does
	// it even when the array stops for good.
	if spare, known := arr.copiesToSpare(); known && member != nil && strings.Contains(member.State, "in_sync") && arr.Degraded >= spare {
		return fmt.Errorf("array %s has a disk missing or still rebuilding and would lose its data without %s: wait until the rebuild is done, or first add a disk for the missing one", r.Pool, r.TargetMember)
	}
	b.plan.Summary = fmt.Sprintf("Replace %s in array %s with %s", r.TargetMember, r.Pool, d.stablePath())
	b.warn("Replacement disk %s will be overwritten with rebuilt data.", d.Path)
	if member != nil {
		if member.State != "faulty" {
			b.run("Mark the old member failed", "mdadm", arr.Dev, "--fail", member.Dev)
		}
		b.run("Remove the old member", "mdadm", arr.Dev, "--remove", member.Dev)
	} else {
		b.warn("%s is no longer in the array; the new disk takes its place.", r.TargetMember)
	}
	b.run("Add the new disk; the array rebuilds onto it", "mdadm", arr.Dev, "--add", d.stablePath())
	return nil
}

// Prepare all replacements before asking SnapRAID to reconstruct them together.
// A sync would discard the recovery point. Leave it to the operator after verification.
func (b *planBuilder) replaceSnapRAID() error {
	r := b.req
	if err := b.need("snapraid", "mkfs."+r.Filesystem, "mount"); err != nil {
		return err
	}
	conf, _ := b.snapRAIDConf()
	targets := r.TargetMembers
	if len(targets) == 0 {
		targets = []string{r.TargetMember}
	}
	if len(targets) > len(conf.Parity) {
		return errors.New("not enough parity disks to recover the requested members")
	}
	for _, p := range conf.Parity {
		for _, part := range splitSnapRAIDParityPaths(p.Path) {
			if !b.env.Dir(filepath.Dir(part)).Mounted {
				return fmt.Errorf("parity disk %s is not mounted", p.Name)
			}
			if !b.env.Dir(part).NonemptyFile {
				return fmt.Errorf("parity file %s is missing or empty", part)
			}
		}
	}
	disks := make([]snapRAIDDisk, len(targets))
	for _, d := range conf.Data {
		i := slices.Index(targets, d.Name)
		if i < 0 && len(targets) == 1 && targets[0] == d.Path {
			i = 0
		}
		if i < 0 {
			if !b.env.Dir(d.Path).Mounted {
				return fmt.Errorf("missing data disk %s must be recovered together", d.Name)
			}
			continue
		}
		if disks[i].Name != "" || !domain.SnapRAIDDiskNameRe.MatchString(d.Name) || !fstabSafe(d.Path) || d.Path == "/" {
			return fmt.Errorf("unsafe or ambiguous data disk %q", d.Name)
		}
		disks[i] = d
	}
	replacements, err := b.newDisks(r.Devices)
	if err != nil {
		return err
	}
	var names, mappings, filters []string
	for i, d := range disks {
		if d.Name == "" {
			return fmt.Errorf("%s is not a SnapRAID data disk", targets[i])
		}
		mp := d.Path
		if slices.Contains(b.plan.Mountpoints, mp) {
			return fmt.Errorf("duplicate mount point %s", mp)
		}
		st := b.env.Dir(mp)
		if st.Exists && (!st.IsDir || (!st.Mounted && !st.Empty)) {
			return fmt.Errorf("%s is not an empty mount point", mp)
		}
		if st.Mounted {
			// SnapRAID rebuilds files, so a smaller disk will do if they fit.
			// The new filesystem needs some of the disk for itself.
			if d := replacements[i]; st.Used > d.Size/100*97 {
				return fmt.Errorf("%s (%d bytes) is too small for the files on %s (%d bytes)", d.Path, d.Size, targets[i], st.Used)
			}
			b.unmount(mp)
		}
		device := replacements[i].stablePath()
		names = append(names, d.Name)
		mappings = append(mappings, d.Name+" on "+device)
		filters = append(filters, "-d", d.Name)
		line := b.mkfs(device, r.Filesystem, b.ids.uuid(), mp, false)
		if old := fstabLine(b.env.ReadFile(fstabPath), mp); old != "" {
			b.op(domain.StorageStep{Description: "Mount the replacement at " + mp + " at boot", Op: "replace", File: fstabPath, Text: old, NewText: line})
		} else {
			b.op(domain.StorageStep{Description: "Mount the replacement at " + mp + " at boot", Op: "append", File: fstabPath, Text: line})
		}
		if !st.Exists {
			b.op(domain.StorageStep{Description: "Create the mount point", Op: "mkdir", File: mp})
		}
		b.plan.Mountpoints = append(b.plan.Mountpoints, mp)
	}
	b.plan.ConfirmPhrase = "replace " + strings.Join(names, " ")
	b.plan.Summary = "Recover " + strings.Join(mappings, " and ") + " from SnapRAID parity"
	b.warn("The replacement disks will be formatted. Changes since the last sync may be lost. Verify the recovered files before syncing again.")
	b.mountAll(b.plan.Mountpoints)
	b.run("Rebuild files from parity", "snapraid", append([]string{"fix"}, filters...)...)
	b.run("Check rebuilt files", "snapraid", append([]string{"check"}, filters...)...)
	var source string
	for _, c := range conf.Content {
		if !slices.Contains(b.plan.Mountpoints, filepath.Dir(c)) && b.env.Dir(c).NonemptyFile {
			source = c
			break
		}
	}
	if source == "" {
		return errors.New("no surviving SnapRAID content file found")
	}
	for _, c := range conf.Content {
		if slices.Contains(b.plan.Mountpoints, filepath.Dir(c)) {
			b.op(domain.StorageStep{Description: "Restore the SnapRAID content file", Op: "copy", File: c, Text: source})
		}
	}
	for _, pool := range b.env.MergerFS() {
		if !pool.Mounted && slices.ContainsFunc(pool.Branches, func(br string) bool { return slices.Contains(b.plan.Mountpoints, br) }) && fstabLine(b.env.ReadFile(fstabPath), pool.Mountpoint) != "" {
			b.mountAll([]string{pool.Mountpoint})
		}
	}
	return nil
}

func (b *planBuilder) readd() error {
	r := b.req
	arr, ok := b.env.MDArray(r.Pool)
	if !ok {
		return fmt.Errorf("no md array %s", r.Pool)
	}
	if arr.Degraded == 0 {
		return fmt.Errorf("array %s is not missing a member", r.Pool)
	}
	d, err := b.env.Disk(r.Devices[0])
	if err != nil {
		return err
	}
	if d.Type != "disk" && d.Type != "part" && !(loopDisksAllowed && d.Type == "loop") {
		return fmt.Errorf("%s is not a disk or partition", d.Path)
	}
	if d.RO {
		return fmt.Errorf("%s is read-only", d.Path)
	}
	if why := b.inUse(d); why != "" {
		return fmt.Errorf("%s can't be used: %s", d.Path, why)
	}
	if d.FSType != "linux_raid_member" || arr.UUID == "" || b.env.MDExamineUUID(d.Path) != arr.UUID {
		return fmt.Errorf("%s was not a member of %s; add a blank disk instead", d.Path, r.Pool)
	}
	b.plan.Destructive = true
	b.plan.ConfirmPhrase = "re-add to " + r.Pool
	b.plan.Summary = fmt.Sprintf("Put former member %s back into array %s", d.Path, r.Pool)
	b.warn("The array brings %s up to date; with a write-intent bitmap only what changed is copied.", d.Path)
	b.run("Re-add the member", "mdadm", arr.Dev, "--re-add", d.Path)
	return nil
}

func (b *planBuilder) removeBranch() error {
	r := b.req
	m, err := b.mergerfsPool(r.Pool)
	if err != nil {
		return err
	}
	if !slices.Contains(m.Branches, r.TargetMember) {
		return fmt.Errorf("%s is not a branch of mergerfs pool %s", r.TargetMember, r.Pool)
	}
	if len(m.Branches) < 2 {
		return errors.New("a mergerfs pool needs at least one branch")
	}
	b.plan.ConfirmPhrase = "remove from " + r.Pool
	b.plan.Summary = fmt.Sprintf("Take %s out of mergerfs pool %s", r.TargetMember, r.Pool)
	b.warn("The files on %s stay on the disk but no longer show in %s.", r.TargetMember, m.Mountpoint)
	if m.Mounted {
		b.op(domain.StorageStep{Description: "Remove the branch from the running pool", Op: "branches", File: m.Mountpoint, Text: "-" + r.TargetMember})
	}
	b.rewriteMergerfsLine(m, func(brs []string) []string {
		// The line may give a branch a mode ("/mnt/disk1=RW") and end it with
		// a slash; the pool's own list has neither.
		return slices.DeleteFunc(brs, func(s string) bool {
			p := parseMergerFSBranches(s)
			return len(p) == 1 && filepath.Clean(p[0]) == filepath.Clean(r.TargetMember)
		})
	}, "", "x-systemd.requires-mounts-for="+r.TargetMember)
	return nil
}

func (b *planBuilder) scrub() error {
	r := b.req
	b.plan.Summary = fmt.Sprintf("Scrub %s pool %s and report what it finds", r.Kind, r.Pool)
	b.plan.ConfirmPhrase = "scrub " + r.Pool
	if a := b.env.Activity(r.Kind, r.Pool); a != nil {
		return domain.StorageBusy(fmt.Sprintf("pool %s is busy (%s): wait for it to finish before you scrub it", r.Pool, a.Label()))
	}
	switch r.Kind {
	case "zfs":
		if _, ok := b.env.ZFSPool(r.Pool); !ok {
			return fmt.Errorf("no imported ZFS pool %s", r.Pool)
		}
		stop := []string{"zpool", "scrub", "-s", r.Pool}
		b.plan.Steps = append(b.plan.Steps,
			domain.StorageStep{Description: "Start the ZFS scrub", Program: "zpool", Args: []string{"scrub", r.Pool}, Cancel: stop},
			domain.StorageStep{Description: "Wait for the scrub to finish", Op: "await", Program: "zpool", Args: []string{"scrub"}, Text: r.Pool, Cancel: stop})
	case "btrfs":
		fs, ok := b.env.Btrfs(r.Pool)
		if !ok {
			return fmt.Errorf("no Btrfs filesystem %s", r.Pool)
		}
		if fs.Mountpoint == "" {
			return fmt.Errorf("Btrfs filesystem %s is not mounted: mount it first", r.Pool)
		}
		// The filesystem is scrubbed where it is mounted, whatever folder
		// the request named.
		mp := fs.Mountpoint
		b.plan.Steps = append(b.plan.Steps,
			domain.StorageStep{Description: "Scrub the Btrfs filesystem", Program: "btrfs", Args: []string{"scrub", "start", "-B", mp}, Cancel: []string{"btrfs", "scrub", "cancel", mp}},
			domain.StorageStep{Description: "Report what the scrub found", Op: "result", Program: "btrfs", File: mp})
	case "mdadm":
		arr, ok := b.env.MDArray(r.Pool)
		if !ok {
			return fmt.Errorf("no md array %s", r.Pool)
		}
		stop := []string{"mdadm", "--action=idle", arr.Dev}
		b.plan.Steps = append(b.plan.Steps,
			domain.StorageStep{Description: "Start an array check", Program: "mdadm", Args: []string{"--action=check", arr.Dev}, Cancel: stop},
			domain.StorageStep{Description: "Wait for the check to finish", Op: "await", Program: "mdadm", Args: []string{"check"}, Text: r.Pool, Cancel: stop})
	case "snapraid":
		if err := b.need("snapraid"); err != nil {
			return err
		}
		b.plan.Steps = append(b.plan.Steps,
			domain.StorageStep{Description: "Scrub 10% of the array, oldest blocks first", Program: "snapraid", Args: []string{"scrub", "-p", "10", "-o", "10"}},
			domain.StorageStep{Description: "Report what the scrub found", Op: "result", Program: "snapraid"})
	}
	return nil
}

// btrfsBalanceUsage is how full, in percent, the data chunks a balance
// empties may be, in the order it takes them. 0 frees chunks that hold
// nothing and needs no room to do it; each later step moves the data of
// fuller chunks into room the earlier ones made. Past a quarter full a chunk
// is not mostly empty, and moving it would cost more than it frees.
var btrfsBalanceUsage = []int{0, 10, 25}

// balance frees space a Btrfs filesystem holds in mostly empty data chunks:
// only data chunks, only the nearly empty ones, never metadata. Each step is
// a balance of its own, so what one frees stays freed if a later one fails.
func (b *planBuilder) balance() error {
	r := b.req
	b.plan.Summary = fmt.Sprintf("Free unallocated space on Btrfs pool %s: move the data out of mostly empty data chunks", r.Pool)
	b.plan.ConfirmPhrase = "balance " + r.Pool
	if a := b.env.Activity(r.Kind, r.Pool); a != nil {
		return domain.StorageBusy(fmt.Sprintf("pool %s is busy (%s): wait for it to finish before you balance it", r.Pool, a.Label()))
	}
	fs, ok := b.env.Btrfs(r.Pool)
	if !ok {
		return fmt.Errorf("no Btrfs filesystem %s", r.Pool)
	}
	if fs.Mountpoint == "" {
		return fmt.Errorf("Btrfs filesystem %s is not mounted: mount it first", r.Pool)
	}
	if fs.Incomplete {
		return fmt.Errorf("Btrfs filesystem %s is missing devices: replace the missing disk before you balance it", r.Pool)
	}
	mp := fs.Mountpoint
	stop := []string{"btrfs", "balance", "cancel", mp}
	for _, pct := range btrfsBalanceUsage {
		desc := "Free the data chunks that hold nothing"
		if pct > 0 {
			desc = fmt.Sprintf("Move the data out of data chunks at most %d%% full", pct)
		}
		b.op(domain.StorageStep{Description: desc, Program: "btrfs", Args: []string{"balance", "start", fmt.Sprintf("-dusage=%d", pct), mp}, Cancel: stop})
	}
	return nil
}

func (b *planBuilder) sync() error {
	if err := b.env.SnapRAIDSyncReady(); err != nil {
		return err
	}
	b.plan.Summary = "Update SnapRAID parity"
	b.plan.ConfirmPhrase = "sync " + b.req.Pool
	b.run("Bring parity up to date with the files on the data disks", "snapraid", "sync")
	return nil
}

func (b *planBuilder) fix() error {
	r := b.req
	if err := b.need("snapraid"); err != nil {
		return err
	}
	b.plan.ConfirmPhrase = "fix " + r.Pool
	if r.TargetMember != "" {
		conf, _ := b.snapRAIDConf()
		if !slices.ContainsFunc(conf.Data, func(d snapRAIDDisk) bool { return d.Name == r.TargetMember }) {
			return fmt.Errorf("%s is not a data disk of the SnapRAID array", r.TargetMember)
		}
		b.plan.Summary = fmt.Sprintf("Rebuild missing and damaged files on data disk %s from parity", r.TargetMember)
		b.run("Rebuild the disk's files from parity", "snapraid", "fix", "-d", r.TargetMember)
		b.run("Check the rebuilt files", "snapraid", "check", "-d", r.TargetMember)
		return nil
	}
	b.plan.Summary = "Repair the blocks the last scrub found damaged"
	b.run("Repair the blocks marked bad", "snapraid", "-e", "fix")
	b.run("Scrub the repaired blocks again", "snapraid", "-p", "bad", "scrub")
	b.op(domain.StorageStep{Description: "Report what is left", Op: "result", Program: "snapraid"})
	return nil
}

func (b *planBuilder) destroy() error {
	r := b.req
	b.plan.Destructive = true
	b.plan.ConfirmPhrase = "destroy " + r.Pool
	switch r.Kind {
	case "zfs":
		pool, ok := b.env.ZFSPool(r.Pool)
		if !ok {
			return fmt.Errorf("no imported ZFS pool %s", r.Pool)
		}
		b.plan.Summary = fmt.Sprintf("Destroy ZFS pool %s and every file on it", r.Pool)
		b.warn("Every dataset, snapshot and file in %s is destroyed.", r.Pool)
		b.run("Destroy the pool", "zpool", "destroy", r.Pool)
		if pool.Mountpoint != "" {
			b.plan.Mountpoints = []string{pool.Mountpoint}
		}
	case "btrfs":
		fs, ok := b.env.Btrfs(r.Pool)
		if !ok {
			return fmt.Errorf("no Btrfs filesystem %s", r.Pool)
		}
		mp := fs.Mountpoint
		if mp == "" {
			mp = mountpointOf(b.env.ReadFile(fstabPath), "UUID="+fs.UUID)
		}
		b.plan.Summary = fmt.Sprintf("Destroy Btrfs filesystem %s and every file on it", r.Pool)
		b.warn("Every file on %s is destroyed.", r.Pool)
		if fs.Mountpoint != "" {
			b.unmount(fs.Mountpoint)
		}
		if mp != "" {
			b.forget(mp)
			b.plan.Mountpoints = []string{mp}
		}
		for _, dev := range fs.Devices {
			if why := b.inUseOther(dev, fs.Mountpoint); why != "" {
				return fmt.Errorf("%s can't be wiped: %s", dev, why)
			}
		}
		b.run("Erase the filesystem from its disks", "wipefs", append([]string{"-a"}, fs.Devices...)...)
	case "mdadm":
		arr, ok := b.env.MDArray(r.Pool)
		if !ok {
			return fmt.Errorf("no md array %s", r.Pool)
		}
		top, err := b.env.Disk(arr.Dev)
		if err != nil {
			return fmt.Errorf("cannot check what uses %s: %w", arr.Dev, err)
		}
		if why := b.inUseOther(arr.Dev, firstMount(top)); why != "" {
			return fmt.Errorf("%s can't be stopped: %s", arr.Dev, why)
		}
		b.plan.Summary = fmt.Sprintf("Destroy md array %s and every file on it", r.Pool)
		b.warn("Every file on %s is destroyed.", r.Pool)
		mp := firstMount(top)
		if mp == "" && top.FSType != "" {
			mp = mountpointOf(b.env.ReadFile(fstabPath), "UUID="+b.fsUUID(arr.Dev))
		}
		if firstMount(top) != "" {
			b.unmount(mp)
		}
		if mp != "" {
			b.forget(mp)
			b.plan.Mountpoints = []string{mp}
		}
		b.run("Stop the array", "mdadm", "--stop", arr.Dev)
		conf := b.env.MdadmConfPath()
		if line := mdConfLine(b.env.ReadFile(conf), arr.Dev, arr.UUID); line != "" {
			b.op(domain.StorageStep{Description: "Forget the array in " + conf, Op: "remove", File: conf, Text: line})
			b.initramfs()
		}
		var devs []string
		for _, m := range arr.Members {
			devs = append(devs, m.Dev)
		}
		if len(devs) > 0 {
			b.run("Erase the RAID superblocks from the members", "wipefs", append([]string{"-a"}, devs...)...)
		}
	case "lvm":
		vg, ok := b.env.VG(r.Pool)
		if !ok {
			return fmt.Errorf("no volume group %s", r.Pool)
		}
		if err := b.systemVG(r.Pool, vg); err != nil {
			return err
		}
		b.plan.Summary = fmt.Sprintf("Destroy volume group %s and every volume in it", r.Pool)
		b.warn("Every logical volume in %s and every file on them is destroyed.", r.Pool)
		for _, lv := range vg.LVs {
			d, err := b.env.Disk(lv.Path)
			if errors.Is(err, errNoDevice) {
				continue // not active, so nothing can use it
			}
			if err != nil {
				return fmt.Errorf("cannot check what uses %s: %w", lv.Path, err)
			}
			if why := b.inUseOther(lv.Path, firstMount(d)); why != "" {
				return fmt.Errorf("%s can't be removed: %s", lv.Path, why)
			}
			if mp := firstMount(d); mp != "" {
				b.unmount(mp)
				b.forget(mp)
				b.plan.Mountpoints = append(b.plan.Mountpoints, mp)
			} else if d.FSType != "" {
				if mp := mountpointOf(b.env.ReadFile(fstabPath), "UUID="+b.fsUUID(lv.Path)); mp != "" {
					b.forget(mp)
					b.plan.Mountpoints = append(b.plan.Mountpoints, mp)
				}
			}
		}
		// vgremove asks before it removes volumes; the typed confirmation is
		// the answer.
		b.run("Remove the volume group and its volumes", "vgremove", "--yes", r.Pool)
		if len(vg.PVs) > 0 {
			b.run("Erase the LVM labels from the disks", "pvremove", vg.PVs...)
		}
	case "mergerfs":
		m, err := b.mergerfsPool(r.Pool)
		if err != nil {
			return err
		}
		b.plan.Destructive = false
		b.plan.ConfirmPhrase = "remove " + r.Pool
		b.plan.Summary = fmt.Sprintf("Remove mergerfs pool %s; the files stay on its disks", r.Pool)
		if m.Mounted {
			b.unmount(m.Mountpoint)
		}
		b.forget(m.Mountpoint)
		b.plan.Mountpoints = []string{m.Mountpoint}
	}
	return nil
}

// fsUUID is the UUID of the filesystem on dev, "" when unknown.
func (b *planBuilder) fsUUID(dev string) string {
	if d, err := b.env.Disk(dev); err == nil {
		return d.UUID
	}
	return ""
}

// inUseOther is inUse for a device the plan takes apart itself: its own
// mount (which the plan unmounts first) doesn't count.
func (b *planBuilder) inUseOther(dev, ownMount string) string {
	d, err := b.env.Disk(dev)
	if err != nil {
		return "cannot check what uses it: " + err.Error()
	}
	var walk func(n *blockDev)
	walk = func(n *blockDev) {
		n.Mountpoints = slices.DeleteFunc(slices.Clone(n.Mountpoints), func(mp string) bool { return mp == ownMount })
		for i := range n.Children {
			walk(&n.Children[i])
		}
	}
	walk(&d)
	children := d.Children
	d.Children = nil
	if why := b.inUse(d); why != "" {
		return why
	}
	for _, c := range children {
		if why := b.inUse(c); why != "" {
			return why
		}
	}
	return ""
}

func (b *planBuilder) exportImport() error {
	r := b.req
	if r.Action == "export_pool" {
		pool, ok := b.env.ZFSPool(r.Pool)
		if !ok {
			return fmt.Errorf("no imported ZFS pool %s", r.Pool)
		}
		b.plan.ConfirmPhrase = "export " + r.Pool
		b.plan.Summary = fmt.Sprintf("Export ZFS pool %s so its disks can be moved", r.Pool)
		b.warn("The pool's files are unavailable until it is imported again.")
		b.run("Export the pool", "zpool", "export", r.Pool)
		if pool.Mountpoint != "" {
			b.plan.Mountpoints = []string{pool.Mountpoint}
		}
		return nil
	}
	if !slices.Contains(b.env.ZFSImportable(), r.Pool) {
		return fmt.Errorf("no exported ZFS pool %s is found on this machine's disks", r.Pool)
	}
	b.plan.ConfirmPhrase = "import " + r.Pool
	b.plan.Summary = fmt.Sprintf("Import ZFS pool %s", r.Pool)
	if b.env.Dir("/dev/disk/by-id").Exists {
		b.run("Import the pool by its disks' /dev/disk/by-id names", "zpool", "import", "-d", "/dev/disk/by-id", r.Pool)
	} else {
		b.run("Import the pool", "zpool", "import", r.Pool)
	}
	b.nixosPoolWarning()
	return nil
}
