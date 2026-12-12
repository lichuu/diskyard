package domain

import (
	"errors"
	"fmt"
	"regexp"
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
	PowerHours *int   `json:"powerHours,omitempty"`
	Health     string `json:"health"` // ok | warning | failing | asleep | unknown
	// HealthNote says in plain words why Health is not ok (or why it could
	// not be read).
	HealthNote string `json:"healthNote,omitempty"`
	// LastHealth is the health read the last time the disk was awake; set
	// only while Health is "asleep".
	LastHealth string `json:"lastHealth,omitempty"`

	// SMART early warnings. Nil means the drive does not report the value.
	ReallocatedSectors      *int64 `json:"reallocatedSectors,omitempty"`   // ATA 5 or the SCSI grown defect list
	PendingSectors          *int64 `json:"pendingSectors,omitempty"`       // ATA 197
	OfflineUncorrectable    *int64 `json:"offlineUncorrectable,omitempty"` // ATA 198
	MediaErrors             *int64 `json:"mediaErrors,omitempty"`          // NVMe media and data integrity errors
	PercentageUsed          *int   `json:"percentageUsed,omitempty"`       // NVMe share of rated endurance used
	AvailableSpare          *int   `json:"availableSpare,omitempty"`       // NVMe spare capacity left, percent
	AvailableSpareThreshold *int   `json:"availableSpareThreshold,omitempty"`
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
func JudgeDiskHealth(d *Disk, verdict string) {
	var failing, warns []string
	if verdict == SMARTFailed {
		failing = append(failing, "the drive reports it is failing its SMART health check")
	}
	if d.AvailableSpare != nil && d.AvailableSpareThreshold != nil && *d.AvailableSpareThreshold > 0 && *d.AvailableSpare < *d.AvailableSpareThreshold {
		failing = append(failing, fmt.Sprintf("spare capacity is %d%%, below the drive's threshold of %d%%", *d.AvailableSpare, *d.AvailableSpareThreshold))
	}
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

func sentence(parts []string) string {
	s := strings.Join(parts, "; ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// Pool describes a ZFS pool, Btrfs filesystem, mdadm array, LVM VG, SnapRAID array, or mergerfs pool.
type Pool struct {
	Kind       string       `json:"kind"` // zfs | btrfs | mdadm | lvm | snapraid | mergerfs
	Name       string       `json:"name"`
	State      string       `json:"state"` // online | degraded | faulted | scrubbing
	Mountpoint string       `json:"mountpoint,omitempty"`
	SizeBytes  int64        `json:"sizeBytes"`
	UsedBytes  int64        `json:"usedBytes"`
	FreeBytes  int64        `json:"freeBytes"`
	Layout     string       `json:"layout,omitempty"` // mirror | raidz1 | raidz2 | raid1 | linear | parity | union
	LastScrub  string       `json:"lastScrub,omitempty"`
	Members    []PoolMember `json:"members"`
	CanScrub   bool         `json:"canScrub"`
	CanSync    bool         `json:"canSync,omitempty"`
	CanModify  bool         `json:"canModify"`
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
	Action       string   `json:"action"` // create_pool | add_disk | replace_disk | wipe_disk | scrub_pool
	Kind         string   `json:"kind"`   // zfs | btrfs | mdadm | lvm | disk
	Pool         string   `json:"pool,omitempty"`
	Layout       string   `json:"layout,omitempty"` // mirror | raidz1 | raidz2 | raid1 | single
	TargetMember string   `json:"targetMember,omitempty"`
	Devices      []string `json:"devices,omitempty"`
	Mountpoint   string   `json:"mountpoint,omitempty"`
}

// StoragePlan is an exact, inspectable execution plan with typed confirmation.
type StoragePlan struct {
	PlanID        string        `json:"planId"`
	Action        string        `json:"action"`
	Kind          string        `json:"kind"`
	Summary       string        `json:"summary"`
	Destructive   bool          `json:"destructive"`
	ConfirmPhrase string        `json:"confirmPhrase"`
	Warnings      []string      `json:"warnings"`
	Steps         []StorageStep `json:"steps"`
}

// StorageStep is one concrete command in a StoragePlan.
type StorageStep struct {
	Description string   `json:"description"`
	Program     string   `json:"program"`
	Args        []string `json:"args"`
}

// ExecutePlanRequest executes a previously generated StoragePlan after user confirmation.
type ExecutePlanRequest struct {
	PlanID        string `json:"planId"`
	ConfirmPhrase string `json:"confirmPhrase"`
}

// Validate checks a StorageOpRequest before planning.
func (r *StorageOpRequest) Validate() error {
	switch r.Action {
	case "create_pool", "add_disk", "replace_disk", "wipe_disk", "scrub_pool", "sync_array":
	default:
		return fmt.Errorf("unsupported storage action %q", r.Action)
	}
	switch r.Kind {
	case "zfs", "btrfs", "mdadm", "lvm", "snapraid", "mergerfs", "disk":
	default:
		return fmt.Errorf("unsupported storage kind %q", r.Kind)
	}
	if r.Action != "wipe_disk" {
		if !PoolNameRe.MatchString(r.Pool) {
			return fmt.Errorf("invalid pool name %q", r.Pool)
		}
	}
	for _, dev := range r.Devices {
		if !DevPathRe.MatchString(dev) {
			return fmt.Errorf("invalid device path %q", dev)
		}
	}
	if r.Action == "replace_disk" {
		if err := validateTargetMember(r.TargetMember); err != nil {
			return err
		}
	} else if r.TargetMember != "" {
		return errors.New("targetMember is only valid for replace_disk")
	}
	if r.Action == "create_pool" && len(r.Devices) == 0 {
		return errors.New("create_pool requires at least one device")
	}
	if r.Action == "wipe_disk" && len(r.Devices) != 1 {
		return errors.New("wipe_disk requires exactly one device")
	}
	if r.Mountpoint != "" {
		if err := ValidateAbsPath(r.Mountpoint); err != nil {
			return fmt.Errorf("mountpoint: %w", err)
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
