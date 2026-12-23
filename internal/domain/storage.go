package domain

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var PoolNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,62}$`)

// StorageReport is the full inventory of physical disks and storage pools.
type StorageReport struct {
	Disks     []Disk   `json:"disks"`
	Pools     []Pool   `json:"pools"`
	Problems  []string `json:"problems"`
	CheckedAt string   `json:"checkedAt"`
}

// Disk describes a physical block device and its SMART health.
type Disk struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	ByID       string `json:"byId,omitempty"` // stable /dev/disk/by-id path for the whole disk
	Model      string `json:"model,omitempty"`
	Serial     string `json:"serial,omitempty"`
	Transport  string `json:"transport,omitempty"` // sata | nvme | sas | usb | ...
	SizeBytes  int64  `json:"sizeBytes"`
	Rotational bool   `json:"rotational"`
	TempC      *int   `json:"tempC,omitempty"`
	// MaxTempC is the hottest the drive has ever been, by its own record.
	MaxTempC *int `json:"maxTempC,omitempty"`
	// TempWarnC and TempCriticalC are the limits an NVMe drive states for
	// itself. Nil when it states none.
	TempWarnC     *int   `json:"tempWarnC,omitempty"`
	TempCriticalC *int   `json:"tempCriticalC,omitempty"`
	PowerHours    *int   `json:"powerHours,omitempty"`
	Health        string `json:"health"` // ok | warning | failing | asleep | unknown
	// HealthNote says in plain words why Health is not ok (or why it could
	// not be read).
	HealthNote string `json:"healthNote,omitempty"`
	// LastHealth is the health read the last time the disk was awake; set
	// only while Health is "asleep".
	LastHealth string `json:"lastHealth,omitempty"`

	// SMART early warnings. Nil means the drive does not report the value.
	ReallocatedSectors   *int64 `json:"reallocatedSectors,omitempty"`   // ATA 5 or the SCSI grown defect list
	PendingSectors       *int64 `json:"pendingSectors,omitempty"`       // ATA 197
	OfflineUncorrectable *int64 `json:"offlineUncorrectable,omitempty"` // ATA 198
	MediaErrors          *int64 `json:"mediaErrors,omitempty"`          // NVMe media and data integrity errors
	// UncorrectableErrors and LinkErrors count over the drive's whole life and
	// never go down; the alerts watch them for growth. Uncorrectable errors
	// beyond the count a user acknowledged make Health a warning (see
	// JudgeUncorrectableErrors); link errors mostly come from a cable and
	// never change Health.
	UncorrectableErrors *int64 `json:"uncorrectableErrors,omitempty"` // ATA 187
	// UncorrectableErrorsAcknowledged is the count of uncorrectable errors a
	// user acknowledged for this drive (by serial); nil when none was.
	UncorrectableErrorsAcknowledged *int64 `json:"uncorrectableErrorsAcknowledged,omitempty"`
	LinkErrors                      *int64 `json:"linkErrors,omitempty"`     // ATA 199, interface CRC errors
	PercentageUsed                  *int   `json:"percentageUsed,omitempty"` // NVMe share of rated endurance used
	AvailableSpare                  *int   `json:"availableSpare,omitempty"` // NVMe spare capacity left, percent
	AvailableSpareThreshold         *int   `json:"availableSpareThreshold,omitempty"`
	// LastSelfTest is the result of the most recent SMART self-test in
	// smartctl's words, for example "Completed without error".
	LastSelfTest       string `json:"lastSelfTest,omitempty"`
	LastSelfTestPassed *bool  `json:"lastSelfTestPassed,omitempty"`

	// InUseBy names what uses the disk when it is not free: "the operating
	// system", "ZFS pool tank", "swap", "mounted at /srv/x", ...
	InUseBy string `json:"inUseBy,omitempty"`
	// Available is true only for a whole disk that nothing uses (no
	// partitions, filesystem or other signature, no pool, mount or swap),
	// that is writable and not failing. Only such a disk is offered for a
	// new pool, an added or replacement disk, or a wipe.
	Available bool `json:"available"`
	// HasFiles is true for a disk that is not the system's and carries a
	// filesystem that may hold files, mounted or not. Such a disk is never
	// offered as blank: its files can be taken over as they are
	// (adopt_disk) or kept as a SnapRAID data disk, and only a wipe of its
	// own erases them.
	HasFiles bool `json:"hasFiles,omitempty"`
	// Filesystems are the filesystems on the disk or its partitions that
	// hold files, for taking them over.
	Filesystems []DiskFilesystem `json:"filesystems,omitempty"`
}

// DiskFilesystem is one filesystem that holds files, on a disk or one of
// its partitions.
type DiskFilesystem struct {
	Device    string `json:"device"` // /dev/sdb1, or the disk itself
	FSType    string `json:"fsType"` // btrfs | xfs | ext4 | ...
	Label     string `json:"label,omitempty"`
	UUID      string `json:"uuid,omitempty"`
	SizeBytes int64  `json:"sizeBytes"`
	// Mountpoint is where it is mounted now, "" when it is not.
	Mountpoint string `json:"mountpoint,omitempty"`
	// ReadOnly: mounted read-only, as the first stage of adopt_disk leaves it.
	ReadOnly bool `json:"readOnly,omitempty"`
	// InFstab: /etc/fstab mounts it at Mountpoint at every boot.
	InFstab bool `json:"inFstab,omitempty"`
	// Adoptable: Diskyard can take this kind of filesystem over (Btrfs,
	// XFS, ext4).
	Adoptable bool `json:"adoptable,omitempty"`
}

// SMART verdicts passed to JudgeDiskHealth.
const (
	SMARTPassed  = "passed"
	SMARTFailed  = "failed"
	SMARTUnknown = ""
)

// NVMePercentageUsedWarn is the share of rated write endurance from which an
// NVMe drive is reported as a warning.
const NVMePercentageUsedWarn = 90

// JudgeDiskHealth sets d.Health and d.HealthNote from the drive's overall
// SMART verdict and the early-warning counters already on d:
//
//   - failing: the drive says it is failing, or (NVMe) its spare capacity is
//     below the drive's own threshold;
//   - warning: reallocated, pending or offline-uncorrectable sectors, media
//     errors, endurance at NVMePercentageUsedWarn % or more, or a failed
//     last self-test. These come long before the overall verdict fails;
//   - ok: the drive answered a health check and shows none of the above;
//   - unknown: no verdict and no warning sign.
//
// It never sets "asleep"; the caller does when the drive was not read.
// Uncorrectable errors are left to JudgeUncorrectableErrors, which needs the
// count a user acknowledged.
func JudgeDiskHealth(d *Disk, verdict string) {
	var failing []string
	if verdict == SMARTFailed {
		failing = append(failing, "the drive reports it is failing its SMART health check")
	}
	if d.AvailableSpare != nil && d.AvailableSpareThreshold != nil && *d.AvailableSpareThreshold > 0 && *d.AvailableSpare < *d.AvailableSpareThreshold {
		failing = append(failing, fmt.Sprintf("spare capacity is %d%%, below the drive's threshold of %d%%", *d.AvailableSpare, *d.AvailableSpareThreshold))
	}
	warns := EarlyWarnings(*d)
	switch {
	case len(failing) > 0:
		d.Health = "failing"
		d.HealthNote = sentence(append(failing, warns...))
	case len(warns) > 0:
		d.Health = "warning"
		d.HealthNote = sentence(warns)
	case verdict == SMARTPassed:
		d.Health = "ok"
		d.HealthNote = ""
	default:
		d.Health = "unknown"
		if d.HealthNote == "" {
			d.HealthNote = "SMART health could not be read"
		}
	}
}

// EarlyWarnings lists the signs that make a drive a warning in
// JudgeDiskHealth, in words: reallocated, pending or offline-uncorrectable
// sectors, media errors, worn endurance or a failed last self-test.
// Uncorrectable errors are not among them.
func EarlyWarnings(d Disk) []string {
	var warns []string
	count := func(p *int64, one, many string) {
		if p != nil && *p > 0 {
			w := many
			if *p == 1 {
				w = one
			}
			warns = append(warns, fmt.Sprintf("%d %s", *p, w))
		}
	}
	count(d.ReallocatedSectors, "reallocated sector", "reallocated sectors")
	count(d.PendingSectors, "pending sector", "pending sectors")
	count(d.OfflineUncorrectable, "uncorrectable sector", "uncorrectable sectors")
	count(d.MediaErrors, "media error", "media errors")
	if d.PercentageUsed != nil && *d.PercentageUsed >= NVMePercentageUsedWarn {
		warns = append(warns, fmt.Sprintf("%d%% of its rated write endurance used", *d.PercentageUsed))
	}
	if d.LastSelfTestPassed != nil && !*d.LastSelfTestPassed {
		warns = append(warns, "last self-test failed ("+d.LastSelfTest+")")
	}
	return warns
}

// UnacknowledgedUncorrectable is how many uncorrectable errors (ATA 187) the
// drive reports beyond the count a user acknowledged; 0 when it reports none.
func UnacknowledgedUncorrectable(d Disk) int64 {
	if d.UncorrectableErrors == nil {
		return 0
	}
	n := *d.UncorrectableErrors
	if d.UncorrectableErrorsAcknowledged != nil {
		n -= *d.UncorrectableErrorsAcknowledged
	}
	return max(n, 0)
}

// JudgeUncorrectableErrors records the count of uncorrectable errors a user
// acknowledged for d (nil: none) and, while the drive reports more than that,
// adds them to its health: an ok (or unread) drive becomes a warning, and the
// count joins the note of one already warning or failing. A sleeping drive's
// last reading is judged the same way. Once acknowledged, the count no longer
// changes the health; an increase over it does again.
//
// The count never goes down, so it raises no alert of its own: the alerts
// report its growth.
func JudgeUncorrectableErrors(d *Disk, acknowledged *int64) {
	d.UncorrectableErrorsAcknowledged = acknowledged
	if UnacknowledgedUncorrectable(*d) == 0 {
		return
	}
	sign := fmt.Sprintf("%d reported uncorrectable errors", *d.UncorrectableErrors)
	if *d.UncorrectableErrors == 1 {
		sign = "1 reported uncorrectable error"
	}
	health := &d.Health
	if d.Health == "asleep" {
		health = &d.LastHealth
	}
	switch *health {
	case "ok", "unknown", "":
		*health = "warning"
		d.HealthNote = sentence([]string{sign})
	case "warning", "failing":
		d.HealthNote = sentence([]string{strings.TrimSuffix(d.HealthNote, "."), sign})
	}
}

func sentence(parts []string) string {
	s := strings.Join(parts, "; ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// Pool describes a ZFS pool, Btrfs filesystem, mdadm array, LVM VG, SnapRAID array, or mergerfs pool.
type Pool struct {
	Kind       string `json:"kind"` // zfs | btrfs | mdadm | lvm | snapraid | mergerfs
	Name       string `json:"name"`
	State      string `json:"state"` // online | degraded | faulted | scrubbing
	Mountpoint string `json:"mountpoint,omitempty"`
	SizeBytes  int64  `json:"sizeBytes"`
	UsedBytes  int64  `json:"usedBytes"`
	FreeBytes  int64  `json:"freeBytes"`
	Layout     string `json:"layout,omitempty"` // mirror | raidz1 | raidz2 | raid1 | linear | parity | union
	LastScrub  string `json:"lastScrub,omitempty"`
	// Activity is a scrub, resilver, resync or similar running now, read
	// from the machine.
	Activity *PoolActivity `json:"activity,omitempty"`
	Members  []PoolMember  `json:"members"`
	// FullInSeconds is how long until the pool is full at the rate its kept
	// usage shows (PoolFullIn). The console sets it from its history; absent
	// when the history does not say.
	FullInSeconds *int64 `json:"fullInSeconds,omitempty"`
	// Allocation is how a mounted Btrfs filesystem's disks are divided into
	// chunks; absent for other kinds.
	Allocation *BtrfsAllocation `json:"allocation,omitempty"`
	CanScrub   bool             `json:"canScrub"`
	CanSync    bool             `json:"canSync"`
	CanModify  bool             `json:"canModify"`
}

// PoolMember is one disk/vdev inside a pool.
type PoolMember struct {
	Name     string `json:"name"`
	Path     string `json:"path,omitempty"`
	State    string `json:"state"` // online | degraded | faulted | offline | spare
	ReadErr  int64  `json:"readErr"`
	WriteErr int64  `json:"writeErr"`
	CksumErr int64  `json:"cksumErr"`
}

// StorageOpRequest asks the privileged agent to plan (and optionally execute)
// a real storage operation instead of printing copy-paste bash commands.
type StorageOpRequest struct {
	Placement *PlacementRequest `json:"placement,omitempty"`
	// create_pool | add_disk | attach_disk | replace_disk | readd_disk |
	// remove_disk | wipe_disk | scrub_pool | balance_pool | sync_array |
	// fix_array | destroy_pool | export_pool | import_pool | adopt_disk |
	// release_disk
	Action string `json:"action"`
	Kind   string `json:"kind"` // zfs | btrfs | mdadm | lvm | snapraid | mergerfs | disk
	Pool   string `json:"pool,omitempty"`
	// Layout is one of StorageLayouts(action, kind); empty picks the first.
	Layout        string   `json:"layout,omitempty"`
	TargetMember  string   `json:"targetMember,omitempty"`
	TargetMembers []string `json:"targetMembers,omitempty"` // paired in order with replacement devices
	Branches      []string `json:"branches,omitempty"`      // mounted filesystems to pool without formatting
	Devices       []string `json:"devices,omitempty"`
	// ParityDevices are the parity disks of a new SnapRAID array.
	ParityDevices []string `json:"parityDevices,omitempty"`
	// Keep names the Devices of a new SnapRAID array whose filesystem and
	// files are kept as they are: each must hold one filesystem, mounted
	// read-write and listed in /etc/fstab. Every other data disk is
	// formatted, and a disk that holds files is refused unless it is kept.
	Keep []string `json:"keep,omitempty"`
	// Compression is the Btrfs compress= option written to /etc/fstab when
	// an adopted Btrfs disk is put to use (adopt_disk readwrite), such as
	// zstd:3; empty writes none.
	Compression string `json:"compression,omitempty"`
	// Filesystem made on a new mdadm array, LVM volume or SnapRAID/mergerfs
	// disk: ext4 (default) or xfs.
	Filesystem string `json:"filesystem,omitempty"`
	Mountpoint string `json:"mountpoint,omitempty"`
}

// StoragePlan is an exact, inspectable execution plan with typed confirmation.
type StoragePlan struct {
	Placement     *PlacementPreview `json:"placement,omitempty"`
	PlanID        string            `json:"planId"`
	Action        string            `json:"action"`
	Kind          string            `json:"kind"`
	Pool          string            `json:"pool,omitempty"`
	Summary       string            `json:"summary"`
	Destructive   bool              `json:"destructive"`
	ConfirmPhrase string            `json:"confirmPhrase"`
	Warnings      []string          `json:"warnings"`
	Steps         []StorageStep     `json:"steps"`
	// Mountpoints are the folders this plan creates, mounts, unmounts or
	// removes; the console refuses a plan that takes away a share's folder.
	Mountpoints []string `json:"mountpoints,omitempty"`
	// Undo steps take back what this plan already did when one of its steps
	// failed or the run was stopped. The runner runs them in order after a
	// failed run, keeps going when one of them cannot be done, and reports
	// what is left undone without changing the failure. A plan that cannot
	// be taken back step by step leaves this empty.
	Undo []StorageStep `json:"undo,omitempty"`
	// ApprovedAssignments is the storage a placement activation read under
	// each branch directory and records as approved; only activation plans
	// carry it. The caller persists it with the rule when the run ends
	// verified: later identity checks compare against it.
	ApprovedAssignments []ApprovedAssignment `json:"approvedAssignments,omitempty"`
	// Disks says what the plan does to each disk it names, when it formats
	// some and keeps others: a new SnapRAID array lists every data and
	// parity disk here.
	Disks []PlanDisk `json:"disks,omitempty"`
	// ExpiresAt is when the plan can no longer be executed (RFC 3339).
	ExpiresAt string `json:"expiresAt"`
}

// PlanDisk is one disk a plan formats or keeps, named the way its label
// names it.
type PlanDisk struct {
	Device    string `json:"device"`
	Model     string `json:"model,omitempty"`
	Serial    string `json:"serial,omitempty"`
	SizeBytes int64  `json:"sizeBytes"`
	Role      string `json:"role"` // data | parity
	// Fate is "kept" (its filesystem and files stay as they are) or
	// "erased" (it is formatted).
	Fate       string `json:"fate"`
	Mountpoint string `json:"mountpoint,omitempty"`
}

// StorageStep is one concrete step in a StoragePlan: a program run with Args,
// or (Op set) a change diskyardd makes itself:
//
//	append   add the line(s) Text to File, each unless already there
//	remove   remove the line Text from File
//	replace  replace the line Text in File with NewText
//	mkdir    create File as an empty directory (refused if it holds anything)
//	copy     copy the file Text to File
//	branches change the branches of the mergerfs pool mounted at File (Text: "+>/path" or "-/path")
//	await    wait for the scrub, resilver, check or rebuild of pool Text (Program: zpool | mdadm) to end and report what it found
//	result   report what the Btrfs scrub of File found
//	rmdir    remove File when it is an empty directory; one that is not there is nothing to take back
//	verifyview check that a placement view is really mounted at File: Text is the fsname it must carry, NewText the branch directories it must show, joined with ":"
type StorageStep struct {
	Description string   `json:"description"`
	Program     string   `json:"program,omitempty"`
	Args        []string `json:"args,omitempty"`
	Op          string   `json:"op,omitempty"`
	File        string   `json:"file,omitempty"`
	Text        string   `json:"text,omitempty"`
	NewText     string   `json:"newText,omitempty"`
	// Cancel is the command (program first) that stops what this step set
	// going when the run is cancelled.
	Cancel []string `json:"cancel,omitempty"`
}

// ExecutePlanRequest executes a previously generated StoragePlan after user confirmation.
type ExecutePlanRequest struct {
	PlanID        string `json:"planId"`
	ConfirmPhrase string `json:"confirmPhrase"`
}

// storageOp says what one action takes for one kind of pool.
type storageOp struct {
	layouts  []string // allowed layouts; the first is the default. nil: no layout.
	min, max int      // number of Devices (max 0: no limit)
	target   bool     // TargetMember required
	optTgt   bool     // TargetMember (a SnapRAID data disk name) allowed
	branch   bool     // TargetMember is a mergerfs branch folder
	parity   bool     // ParityDevices required
	fs       bool     // Filesystem allowed
	mount    bool     // Mountpoint allowed
	noPool   bool     // no Pool name
}

var storageOps = map[string]map[string]storageOp{
	"create_pool": {
		"zfs":      {layouts: []string{"mirror", "single", "raidz1", "raidz2", "raidz3"}, min: 1, mount: true},
		"btrfs":    {layouts: []string{"raid1", "single", "raid1c3", "raid1c4", "raid10"}, min: 1, mount: true},
		"mdadm":    {layouts: []string{"raid1", "raid5", "raid6", "raid10"}, min: 2, fs: true, mount: true},
		"lvm":      {layouts: []string{"linear"}, min: 1, fs: true, mount: true},
		"mergerfs": {mount: true},
		"snapraid": {min: 1, parity: true, fs: true, mount: true},
	},
	"add_disk": {
		"zfs":      {layouts: []string{"mirror", "single", "raidz1", "raidz2", "raidz3"}, min: 1},
		"btrfs":    {min: 1},
		"mdadm":    {layouts: []string{"grow", "spare"}, min: 1, max: 1},
		"lvm":      {min: 1},
		"snapraid": {min: 1, max: 1, fs: true},
		"mergerfs": {min: 1, max: 1, fs: true},
	},
	"attach_disk":  {"zfs": {min: 1, max: 1, target: true}},
	"replace_disk": {"zfs": {min: 1, max: 1, target: true}, "btrfs": {min: 1, max: 1, target: true}, "mdadm": {min: 1, max: 1, target: true}, "snapraid": {min: 1, max: 1, target: true, fs: true}},
	"readd_disk":   {"mdadm": {min: 1, max: 1}},
	"remove_disk":  {"mergerfs": {branch: true}},
	"wipe_disk":    {"disk": {min: 1, max: 1, noPool: true}},
	"scrub_pool":   {"zfs": {}, "btrfs": {mount: true}, "mdadm": {}, "snapraid": {}},
	// balance_pool moves the data out of mostly empty Btrfs data chunks, so
	// their space is unallocated again. It takes nothing but the pool: the
	// filters are the plan's own.
	"balance_pool": {"btrfs": {}},
	"sync_array":   {"snapraid": {}},
	"fix_array":    {"snapraid": {optTgt: true}},
	"destroy_pool": {"zfs": {}, "btrfs": {}, "mdadm": {}, "lvm": {}, "mergerfs": {}},
	"export_pool":  {"zfs": {}},
	"import_pool":  {"zfs": {}},
	// adopt_disk takes over a filesystem that already holds files, without
	// formatting it: readonly mounts it read-only without replaying its
	// journal and writes nothing; readwrite then mounts it for use at every
	// boot. release_disk takes either back.
	"adopt_disk":   {"disk": {layouts: []string{"readonly", "readwrite"}, min: 1, max: 1, noPool: true, mount: true}},
	"release_disk": {"disk": {min: 1, max: 1, noPool: true, mount: true}},
}

// BtrfsCompressionRe is the compress= values an adopted Btrfs disk may be
// mounted with.
var BtrfsCompressionRe = regexp.MustCompile(`^(zstd(:([1-9]|1[0-5]))?|zlib(:[1-9])?|lzo)$`)

// StorageLayouts lists the layouts an action accepts for a kind of pool, the
// default first; nil when the action takes no layout.
func StorageLayouts(action, kind string) []string {
	return append([]string(nil), storageOps[action][kind].layouts...)
}

var (
	// MDArrayNameRe: Diskyard names md arrays by their kernel name, the name
	// /proc/mdstat shows, so the name a job or plan uses never changes.
	MDArrayNameRe = regexp.MustCompile(`^md[0-9]{1,4}$`)
	// SnapRAIDDiskNameRe: a SnapRAID data disk name.
	SnapRAIDDiskNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)
	zfsReservedNameRe  = regexp.MustCompile(`^(mirror|raidz|draid|spare|log|cache|special|dedup)|^c[0-9]`)
)

// Validate checks a StorageOpRequest before planning: every field against an
// allow-list for its action and kind, so nothing a caller sends can reach a
// storage tool as an option.
func (r *StorageOpRequest) Validate() error {
	if r.Kind == "placement" || r.Placement != nil {
		return r.validatePlacement()
	}
	kinds, ok := storageOps[r.Action]
	if !ok {
		return fmt.Errorf("unsupported storage action %q", r.Action)
	}
	op, ok := kinds[r.Kind]
	if !ok {
		switch r.Kind {
		case "zfs", "btrfs", "mdadm", "lvm", "snapraid", "mergerfs", "disk":
			return fmt.Errorf("%s is not supported for %s", r.Action, r.Kind)
		}
		return fmt.Errorf("unsupported storage kind %q", r.Kind)
	}
	if op.noPool {
		if r.Pool != "" {
			return fmt.Errorf("%s takes no pool", r.Action)
		}
	} else if err := validatePoolName(r.Kind, r.Pool); err != nil {
		return err
	}
	if op.layouts == nil {
		if r.Layout != "" {
			return fmt.Errorf("%s %s takes no layout", r.Action, r.Kind)
		}
	} else if r.Layout != "" && !slices.Contains(op.layouts, r.Layout) {
		return fmt.Errorf("layout %q is not one of %s for %s %s", r.Layout, strings.Join(op.layouts, ", "), r.Action, r.Kind)
	}
	if len(r.TargetMembers) != 0 {
		if r.Kind != "snapraid" || r.Action != "replace_disk" || r.TargetMember != "" || len(r.TargetMembers) != 2 || r.TargetMembers[0] == r.TargetMembers[1] {
			return errors.New("targetMembers requires two distinct SnapRAID data disks and no targetMember")
		}
		for _, name := range r.TargetMembers {
			if !SnapRAIDDiskNameRe.MatchString(name) {
				return fmt.Errorf("invalid SnapRAID disk %q", name)
			}
		}
		op.min, op.max, op.target = 2, 2, false
	}
	if len(r.Branches) > 0 {
		if r.Kind != "mergerfs" || (r.Action != "create_pool" && r.Action != "add_disk") || (r.Action == "add_disk" && len(r.Branches) != 1) {
			return errors.New("branches requires mergerfs creation or adding one existing mount")
		}
		op.min, op.max, op.fs = 0, 0, false
		for _, br := range r.Branches {
			if ValidateAbsPath(br) != nil || br == "/" || filepath.Clean(br) != br || strings.ContainsAny(br, " \t\r\n\\#:,=*?[]{}'\"") {
				return fmt.Errorf("invalid mergerfs branch %q", br)
			}
		}
	}
	if len(r.Keep) > 0 {
		if r.Kind != "snapraid" || r.Action != "create_pool" {
			return errors.New("keep is only valid for create_pool snapraid")
		}
		kept := map[string]bool{}
		for _, k := range r.Keep {
			if !slices.Contains(r.Devices, k) {
				return fmt.Errorf("kept disk %s is not one of the data devices", k)
			}
			if kept[k] {
				return fmt.Errorf("device %s is kept twice", k)
			}
			kept[k] = true
		}
	}
	if r.Compression != "" {
		if r.Action != "adopt_disk" || r.Layout != "readwrite" {
			return errors.New("compression is only valid for adopt_disk readwrite")
		}
		if !BtrfsCompressionRe.MatchString(r.Compression) {
			return fmt.Errorf("compression must be zstd, zstd:1 to zstd:15, zlib, zlib:1 to zlib:9 or lzo, not %q", r.Compression)
		}
	}
	if r.Action == "adopt_disk" && (r.Layout == "" || r.Layout == "readonly") && r.Mountpoint == "" {
		return errors.New("adopt_disk needs the folder to show the files at (mountpoint)")
	}
	if r.Kind == "mergerfs" && r.Action == "create_pool" && (len(r.Branches) == 0 || r.Mountpoint == "") {
		return errors.New("mergerfs requires existing mounted branches and a mountpoint")
	}
	if len(r.Devices) < op.min {
		return fmt.Errorf("%s %s needs at least %d device(s)", r.Action, r.Kind, op.min)
	}
	if (op.max > 0 && len(r.Devices) > op.max) || (op.min == 0 && len(r.Devices) > 0) {
		return fmt.Errorf("%s %s takes at most %d device(s)", r.Action, r.Kind, max(op.max, 0))
	}
	if op.parity {
		if len(r.ParityDevices) < 1 || len(r.ParityDevices) > 6 {
			return errors.New("a SnapRAID array needs 1 to 6 parity devices")
		}
	} else if len(r.ParityDevices) > 0 {
		return fmt.Errorf("parityDevices is only valid for create_pool snapraid")
	}
	seen := map[string]bool{}
	for _, dev := range append(append([]string(nil), r.Devices...), r.ParityDevices...) {
		if !DevPathRe.MatchString(dev) {
			return fmt.Errorf("invalid device path %q", dev)
		}
		if seen[dev] {
			return fmt.Errorf("device %s is named twice", dev)
		}
		seen[dev] = true
	}
	switch {
	case op.branch:
		if err := ValidateAbsPath(r.TargetMember); err != nil || r.TargetMember == "/" || strings.ContainsAny(r.TargetMember, " \t\n\\#:,=") {
			return fmt.Errorf("invalid branch %q", r.TargetMember)
		}
	case op.target:
		if err := validateTargetMember(r.TargetMember); err != nil {
			return err
		}
	case op.optTgt && r.TargetMember != "":
		if !SnapRAIDDiskNameRe.MatchString(r.TargetMember) {
			return fmt.Errorf("invalid data disk name %q", r.TargetMember)
		}
	case r.TargetMember != "":
		return fmt.Errorf("targetMember is not valid for %s", r.Action)
	}
	if r.Filesystem != "" {
		if !op.fs {
			return fmt.Errorf("filesystem is not valid for %s %s", r.Action, r.Kind)
		}
		if r.Filesystem != "ext4" && r.Filesystem != "xfs" {
			return fmt.Errorf("filesystem must be ext4 or xfs, not %q", r.Filesystem)
		}
	}
	if r.Mountpoint != "" {
		if !op.mount {
			return fmt.Errorf("mountpoint is not valid for %s %s", r.Action, r.Kind)
		}
		if err := ValidateAbsPath(r.Mountpoint); err != nil {
			return fmt.Errorf("mountpoint: %w", err)
		}
		if r.Mountpoint == "/" || strings.ContainsAny(r.Mountpoint, " \t\n\\#\"'") {
			return fmt.Errorf("mountpoint %q cannot be used", r.Mountpoint)
		}
	}
	return nil
}

func validatePoolName(kind, name string) error {
	if !PoolNameRe.MatchString(name) {
		return fmt.Errorf("invalid pool name %q", name)
	}
	switch kind {
	case "mdadm":
		if !MDArrayNameRe.MatchString(name) {
			return fmt.Errorf("an mdadm array is named md and a number (md0 to md9999), not %q", name)
		}
	case "zfs":
		if zfsReservedNameRe.MatchString(name) {
			return fmt.Errorf("%q is a name ZFS reserves", name)
		}
	}
	return nil
}

// TargetMemberRe matches the pool member names the storage tools accept as the
// disk to replace: a device path (/dev/...), a bare vdev or device name (sdb,
// ata-WDC_...), a ZFS vdev GUID or a Btrfs devid. It never starts with "-", so
// it cannot be read as an option by zpool, btrfs or mdadm.
var TargetMemberRe = regexp.MustCompile(`^[A-Za-z0-9_/][A-Za-z0-9._:/+-]{0,254}$`)

func validateTargetMember(m string) error {
	if m == "" {
		return errors.New("replace_disk requires targetMember")
	}
	if !TargetMemberRe.MatchString(m) {
		return fmt.Errorf("invalid targetMember %q", m)
	}
	if strings.HasPrefix(m, "/") && !DevPathRe.MatchString(m) {
		return fmt.Errorf("targetMember %q must be a /dev path", m)
	}
	for _, part := range strings.Split(m, "/") {
		if part == ".." {
			return fmt.Errorf("invalid targetMember %q", m)
		}
	}
	return nil
}

// CheckStoragePlanAgainstShares refuses a plan that would mount a new pool
// outside the share roots, or destroy or export the pool a share is on.
func CheckStoragePlanAgainstShares(plan StoragePlan, roots []string, shares []Share) error {
	if len(plan.Mountpoints) == 0 {
		return nil
	}
	under := func(dir, p string) bool {
		dir, p = filepath.Clean(dir), filepath.Clean(p)
		return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
	}
	inRoots := func(mp string) error {
		for _, r := range roots {
			// At a root or below it: on a machine that does other work
			// too, the roots are exactly the NAS mount folders.
			if under(r, mp) {
				return nil
			}
		}
		return fmt.Errorf("mountpoint %s is outside the share roots (%s)", mp, strings.Join(roots, ", "))
	}
	switch plan.Action {
	case "create_pool":
		return inRoots(plan.Mountpoints[len(plan.Mountpoints)-1])
	case "adopt_disk":
		// An adopted disk's files show only in a folder under a share root,
		// in both stages.
		for _, mp := range plan.Mountpoints {
			if err := inRoots(mp); err != nil {
				return err
			}
		}
	case "destroy_pool", "export_pool", "release_disk":
		for _, mp := range plan.Mountpoints {
			for _, sh := range shares {
				if under(mp, sh.Path) {
					return fmt.Errorf("share %q is on %s: remove the share first", sh.Name, mp)
				}
			}
		}
	}
	return nil
}
