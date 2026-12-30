package domain

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// StorageOperation is a confirmed storage plan that diskyardd carries out in
// its own time, not inside the request that confirmed it: a closed browser,
// a proxy timeout or a restart of the web service does not stop it.
type StorageOperation struct {
	ID      string `json:"id"`
	Action  string `json:"action"`
	Kind    string `json:"kind"`
	Pool    string `json:"pool,omitempty"`
	Summary string `json:"summary"`
	// Devices are the disks the operation writes to or takes from a pool.
	Devices []string `json:"devices,omitempty"`
	// Pools are the keys of every pool a multi-pool operation (a placement
	// move) reserves, in the same form poolKey builds for single-pool ones,
	// so any operation touching one of them waits.
	Pools []string `json:"pools,omitempty"`
	// Status: running | ok | failed | stopped | interrupted.
	Status     string `json:"status"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
	// Step is what the running step does; StepIndex counts from 1.
	Step      string `json:"step,omitempty"`
	StepIndex int    `json:"stepIndex,omitempty"`
	StepCount int    `json:"stepCount"`
	// Progress of the running step, as the tool or the kernel reports it.
	Progress *Progress `json:"progress,omitempty"`
	// Result says what the operation found or why it failed.
	Result string `json:"result,omitempty"`
	// Log is the operation's output (the end of it when it is long); only
	// filled when one operation is read.
	Log string `json:"log,omitempty"`
	// Steps are the plan's steps, for diskyardd to carry on after it restarts.
	Steps []StorageStep `json:"steps,omitempty"`
	// Placement names the saved folder rule an activation operation carried
	// out: which rule, at the revision it was read at, with the approved
	// storage under each branch directory. The web records the rule active
	// once the operation ends ok; carrying it on the record lets that finish
	// after a diskyardd restart or a web process that was down while it ran.
	Placement *OperationPlacement `json:"placement,omitempty"`
}

// OperationPlacement is the placement activation a storage operation carried
// out, as planned.
type OperationPlacement struct {
	RuleID      string               `json:"ruleId"`
	Revision    int64                `json:"revision"`
	Assignments []ApprovedAssignment `json:"assignments"`
	// Action is what the operation did to the rule: activate (also when
	// empty, for records made before the others existed), drain or detach.
	Action   string `json:"action,omitempty"`
	KeepTier string `json:"keepTier,omitempty"`
}

// Progress is how far a long storage task has got.
type Progress struct {
	// Percent done, 0 to 100; nil when the tool does not say.
	Percent *float64 `json:"percent,omitempty"`
	// ETA is the time left in the tool's words ("1h 12m").
	ETA string `json:"eta,omitempty"`
	// Detail is a short line in plain words ("12.3 GiB of 40 GiB checked").
	Detail string `json:"detail,omitempty"`
}

// PoolActivity is work the kernel or the pool's tool is doing on a pool now:
// a scrub, a resilver, an md resync, recovery, check or reshape, a Btrfs
// balance or device replace. It is read from the machine every time, so it is
// right after Diskyard restarts.
type PoolActivity struct {
	// What: scrub | resilver | resync | recovery | check | repair | reshape |
	// balance | replace.
	What string `json:"what"`
	Progress
}

// Label is the activity in plain words with its progress, e.g.
// "Scrub: 45.6% done, 1h 2m left".
func (a PoolActivity) Label() string {
	names := map[string]string{"scrub": "Scrub", "resilver": "Resilver", "resync": "Resync", "recovery": "Rebuild",
		"check": "Check", "repair": "Repair", "reshape": "Reshape", "balance": "Balance", "replace": "Disk replace"}
	s := names[a.What]
	if s == "" {
		s = a.What
	}
	var parts []string
	if a.Percent != nil {
		parts = append(parts, fmt.Sprintf("%.1f%% done", *a.Percent))
	}
	if a.ETA != "" {
		parts = append(parts, a.ETA+" left")
	}
	if len(parts) == 0 {
		return s + " running"
	}
	return s + ": " + strings.Join(parts, ", ")
}

// PlacementPoolResolver names the storage a placement directory lives on:
// the kind and name of the pool it is on, and the devices backing that pool.
// The caller answers it from its storage report; a nil resolver, or a
// directory it cannot answer for, reserves nothing for that tier.
type PlacementPoolResolver func(dir string) (kind, name string, devices []string)

// StorageOpTarget names the pools and disks a plan works on, for refusing a
// second operation on them while one runs. A placement operation reserves
// every pool and device both of its tiers live on, which is what
// placementPools resolves, and its rule and folder; other kinds name their
// pool and disks directly.
func StorageOpTarget(req StorageOpRequest, placementPools PlacementPoolResolver) (pools []string, devices []string) {
	devices = append(append([]string(nil), req.Devices...), req.ParityDevices...)
	if req.Action != "remove_disk" && strings.HasPrefix(req.TargetMember, "/dev/") {
		devices = append(devices, req.TargetMember)
	}
	if p := poolKey(req.Kind, req.Pool); p != "" {
		pools = append(pools, p)
	}
	var rule *PlacementRule
	if req.Kind == "placement" && req.Placement != nil {
		rule = req.Placement.Proposed
		if rule == nil && req.Placement.Saved != nil {
			rule = &req.Placement.Saved.Rule
		}
	}
	if rule != nil && placementPools != nil {
		tiers := [][]string{rule.Primary.Directories}
		if rule.Secondary != nil {
			tiers = append(tiers, rule.Secondary.Directories)
		}
		for _, tier := range tiers {
			for _, dir := range tier {
				kind, name, devs := placementPools(dir)
				if p := poolKey(kind, name); p != "" && !slices.Contains(pools, p) {
					pools = append(pools, p)
				}
				for _, d := range devs {
					if !slices.Contains(devices, d) {
						devices = append(devices, d)
					}
				}
			}
		}
	}
	// The first is the one a refusal names, so the folder comes before the rule.
	if req.Kind == "placement" && req.Placement != nil && req.Placement.RuleID != "" {
		if rule != nil {
			pools = append(pools, PlacementFolderKey(rule.ClientPath))
		}
		pools = append(pools, PlacementRuleKey(req.Placement.RuleID))
	}
	return pools, devices
}

// PlacementRuleKey is what every operation of a folder rule reserves beside
// its storage: a drain or detach must not run beside a move of the same rule.
func PlacementRuleKey(id string) string { return "rule:" + id }

// PlacementFolderKey is the same for the folder the rule's view is mounted
// at, which a mergerfs operation can also change.
func PlacementFolderKey(clientPath string) string { return "folder:" + filepath.Clean(clientPath) }

// poolKey: one key per pool. A SnapRAID array and the mergerfs pools over its
// disks share disks and /etc/snapraid.conf, so they count as one.
func poolKey(kind, pool string) string {
	switch kind {
	case "snapraid", "mergerfs":
		return "array"
	// A placement operation names its pools explicitly, in Pools.
	case "disk", "placement", "":
		return ""
	}
	return kind + ":" + pool
}

// ErrStorageBusy is the reason of a refusal that passes by itself: other work
// holds the pool, array or disk now. A scheduled scrub or sync waits for it
// and tries again; every other refusal stands.
var ErrStorageBusy = errors.New("the storage is busy")

type storageBusyError struct{ msg string }

func (e storageBusyError) Error() string        { return e.msg }
func (e storageBusyError) Is(target error) bool { return target == ErrStorageBusy }

// StorageBusy is a refusal with message msg because the storage is busy:
// errors.Is(err, ErrStorageBusy) holds for it.
func StorageBusy(msg string) error { return storageBusyError{msg: msg} }

// StorageOpConflict returns, in plain words, why op can't start while the
// running operations run: they work on the same pool or the same disk.
// devName maps a device path to the disk's kernel name, so a by-id path and
// /dev/sdb are the same disk.
func StorageOpConflict(running []StorageOperation, req StorageOpRequest, devName func(string) string, placementPools PlacementPoolResolver) string {
	pools, devs := StorageOpTarget(req, placementPools)
	return StorageReservationConflict(running, pools, devs, devName)
}

// StorageReservationConflict is StorageOpConflict for an operation that
// names the pool keys and devices it reserves itself, as a placement move
// does from its rule's approved storage.
func StorageReservationConflict(running []StorageOperation, pools, devs []string, devName func(string) string) string {
	if devName == nil {
		devName = filepath.Base
	}
	mine := map[string]bool{}
	for _, d := range devs {
		mine[devName(d)] = true
	}
	minePools := map[string]bool{}
	for _, p := range pools {
		minePools[p] = true
	}
	for _, o := range running {
		if o.Status != "running" {
			continue
		}
		busy := ""
		for _, p := range append(runningPoolKeys(o), o.Pools...) {
			if minePools[p] {
				busy = poolBusyName(o, p)
				break
			}
		}
		for _, d := range o.Devices {
			if busy == "" && mine[devName(d)] {
				busy = "disk " + d
			}
		}
		if busy != "" {
			return fmt.Sprintf("%s is busy: %q is running (started %s). Wait for it to finish or stop it first.", busy, o.Summary, o.StartedAt)
		}
	}
	return ""
}

// runningPoolKeys lists the pool keys a single-pool running operation holds.
func runningPoolKeys(o StorageOperation) []string {
	if p := poolKey(o.Kind, o.Pool); p != "" {
		return []string{p}
	}
	return nil
}

// poolBusyName says, in plain words, which pool of a running operation an
// operation is waiting for. key is the matched poolKey or Pools entry.
func poolBusyName(o StorageOperation, key string) string {
	if key == "array" {
		return "the SnapRAID array"
	}
	name := o.Pool
	if kind, n, found := strings.Cut(key, ":"); found {
		switch kind {
		case "folder":
			return "folder " + n
		case "rule":
			return "folder rule " + n
		}
		name = n
	}
	if name == "" {
		return "the SnapRAID array"
	}
	return "pool " + name
}
