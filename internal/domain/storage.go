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
	ByID       string `json:"byId,omitempty"`
	Model      string `json:"model,omitempty"`
	Serial     string `json:"serial,omitempty"`
	Transport  string `json:"transport,omitempty"` // sata | nvme | sas | usb
	SizeBytes  int64  `json:"sizeBytes"`
	Rotational bool   `json:"rotational"`
	TempC      *int   `json:"tempC,omitempty"`
	PowerHours *int   `json:"powerHours,omitempty"`
	Health     string `json:"health"` // ok | warning | failing | asleep | unknown
	InUseBy    string `json:"inUseBy,omitempty"`
	Available  bool   `json:"available"`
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
