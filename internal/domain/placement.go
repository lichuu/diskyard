package domain

import (
	"errors"
	"fmt"
	"strings"
)

type PlacementTier struct {
	Directories  []string `json:"directories"`
	ReserveBytes int64    `json:"reserveBytes"`
}

type PlacementRule struct {
	ClientPath          string         `json:"clientPath"`
	Primary             PlacementTier  `json:"primary"`
	Secondary           *PlacementTier `json:"secondary,omitempty"`
	Direction           string         `json:"direction" enum:"off,to_secondary,to_primary"`
	RecoveryTargetBytes int64          `json:"recoveryTargetBytes,omitempty"`
}

type PlacementRequest struct {
	Proposed PlacementRule `json:"proposed"`
}

type PlacementBranch struct {
	// Count each regular-file name, including hard links. This is logical size, not disk usage.
	Files        int    `json:"files"`
	LogicalBytes int64  `json:"logicalBytes"`
	Directory    string `json:"directory"`
	Tier         string `json:"tier"`
	Identity     string `json:"identity"`
	Redundancy   string `json:"redundancy"`
	FreeBytes    int64  `json:"freeBytes"`
}

type PlacementFinding struct {
	Code     string   `json:"code"`
	Count    int      `json:"count"`
	Examples []string `json:"examples"`
}

type PlacementPreview struct {
	Complete         bool               `json:"complete"`
	NextWrite        string             `json:"nextWrite"`
	Branches         []PlacementBranch  `json:"branches"`
	EligibleFiles    int                `json:"eligibleFiles"`
	EligibleBytes    int64              `json:"eligibleBytes"`
	EmptyDirectories int                `json:"emptyDirectories"`
	Skipped          []PlacementFinding `json:"skipped"`
	Blockers         []PlacementFinding `json:"blockers"`
}

func (p PlacementRule) Paths() []string {
	paths := append([]string{p.ClientPath}, p.Primary.Directories...)
	if p.Secondary != nil {
		paths = append(paths, p.Secondary.Directories...)
	}
	return paths
}

func (r StorageOpRequest) validatePlacement() error {
	if r.Kind != "placement" || r.Action != "preview" || r.Placement == nil {
		return errors.New("placement supports preview with a proposed rule only")
	}
	if r.Pool != "" || r.Layout != "" || len(r.Devices)+len(r.ParityDevices)+len(r.Branches)+len(r.TargetMembers) > 0 || r.TargetMember != "" || r.Filesystem != "" || r.Mountpoint != "" {
		return errors.New("placement cannot include disk operation fields")
	}
	return r.Placement.Proposed.Validate()
}

// Validate checks a placement policy on its own. It is the shared gate for
// preview proposals and for rules saved to the store.
func (p PlacementRule) Validate() error {
	switch p.Direction {
	case "off":
	case "to_primary", "to_secondary":
		if p.Secondary == nil {
			return errors.New("movement requires two tiers")
		}
	default:
		return errors.New("invalid placement direction")
	}
	if (p.Direction == "to_primary" || p.RecoveryTargetBytes != 0) && p.RecoveryTargetBytes <= p.Primary.ReserveBytes {
		return errors.New("recovery target must exceed primary reserve")
	}
	for _, tier := range []*PlacementTier{&p.Primary, p.Secondary} {
		if tier != nil && (len(tier.Directories) == 0 || tier.ReserveBytes < 0) {
			return errors.New("each tier needs directories and a nonnegative reserve")
		}
	}
	paths := p.Paths()
	if len(paths) > 257 {
		return errors.New("too many placement directories")
	}
	for i, path := range paths {
		if err := ValidateAbsPath(path); err != nil {
			return err
		}
		if path == "/" {
			return errors.New("cannot use the filesystem root")
		}
		for _, prev := range paths[:i] {
			if path == prev || strings.HasPrefix(path, prev+"/") || strings.HasPrefix(prev, path+"/") {
				return fmt.Errorf("overlapping placement paths %s and %s", prev, path)
			}
		}
	}
	return nil
}
