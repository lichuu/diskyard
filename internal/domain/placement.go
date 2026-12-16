package domain

import (
	"bytes"
	"encoding/json"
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

// PlacementRequest carries one placement action and exactly the data that
// action takes. Actions on a saved rule work on the stored rule and its
// revision; no action takes a caller-supplied file list or paths to delete,
// so unknown fields are rejected when the request is decoded.
type PlacementRequest struct {
	// Proposed is the rule to preview or activate; only those actions take it.
	Proposed *PlacementRule `json:"proposed,omitempty"`
	// RuleID and Revision name the saved rule an action works on and the
	// revision it was read at, so a stale request is refused.
	RuleID   string `json:"ruleId,omitempty"`
	Revision int64  `json:"revision,omitempty"`
	// KeepTier is the tier drain keeps files on; only drain takes it.
	KeepTier string `json:"keepTier,omitempty"`
	// Saved is the stored rule a drain, detach or move works on, as the
	// server read it from its own records after resolving RuleID and
	// Revision. A caller never supplies it: the server refuses a request that
	// carries one, and the agent checks it against the mounted view before it
	// plans anything.
	Saved *SavedPlacement `json:"saved,omitempty"`
	// DisconnectClients is the admin's consent, for a move, that the folder
	// is closed for the length of the run and the clients of the shares at
	// or under it are disconnected. StopNFSv3Exports adds consent to withdraw
	// an export served over NFSv3, whose unsent client writes nobody can see.
	DisconnectClients bool `json:"disconnectClients,omitempty"`
	StopNFSv3Exports  bool `json:"stopNfsv3Exports,omitempty"`
	// Window is what a move needs to close the folder and reopen it: the
	// shares as the server last applied them and who consented. Like Saved,
	// the server fills it in and refuses a request that carries one.
	Window *PlacementWindow `json:"window,omitempty"`
	// Unattended asks for a move nobody watches, as a scheduled job runs
	// one: it never closes the folder, withdraws a share or disconnects a
	// client, so it takes no consent and no window. It runs only while
	// nothing at all can reach the rule's branches; otherwise it is skipped
	// and changes nothing.
	Unattended bool `json:"unattended,omitempty"`
	// MinAgeHours limits an unattended move to files unchanged for at least
	// that long, except while the fast tier is under its reserve: then the
	// oldest files move first, whatever their age, until it is back at its
	// recovery target.
	MinAgeHours int `json:"minAgeHours,omitempty"`
}

// MaxPlacementMinAgeHours bounds MinAgeHours to ten years.
const MaxPlacementMinAgeHours = 24 * 3650

// PlacementWindow is the server's own record for one maintenance window.
type PlacementWindow struct {
	Config     SystemConfig `json:"config"`
	Shares     []Share      `json:"shares"`
	ApprovedBy string       `json:"approvedBy"`
	ApprovedAt string       `json:"approvedAt"`
}

// SavedPlacement is a saved rule as the store holds it: the policy, the state
// it is recorded in, the tier a draining rule keeps, and the storage its
// activation verified under each branch directory.
type SavedPlacement struct {
	State               string               `json:"state" enum:"draft,active,paused,draining"`
	Rule                PlacementRule        `json:"rule"`
	KeepTier            string               `json:"keepTier,omitempty"`
	ApprovedAssignments []ApprovedAssignment `json:"approvedAssignments,omitempty"`
}

// UnmarshalJSON decodes a placement request strictly: any field it does not
// have (a file list, paths to delete, anything else) is an error, not a
// silently ignored key.
func (q *PlacementRequest) UnmarshalJSON(data []byte) error {
	type placementRequest PlacementRequest // a plain type, so this decode does not recurse
	var v placementRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("placement settings: %w", err)
	}
	*q = PlacementRequest(v)
	return nil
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
	// Warnings say what other pools over the directories mean for the rule.
	Warnings []string `json:"warnings"`
}

func (p PlacementRule) Paths() []string {
	paths := append([]string{p.ClientPath}, p.Primary.Directories...)
	if p.Secondary != nil {
		paths = append(paths, p.Secondary.Directories...)
	}
	return paths
}

// placementActions are the actions a placement request may ask for. Every
// one has a strict shape here; whether it can run yet is the planner's call.
// Pause and resume change only the saved rule's state, so they are never a
// storage plan; resume is its own action rather than activate on a paused
// rule, because activate builds a new view and a paused rule already has one.
var placementActions = map[string]bool{
	"preview": true, "activate": true, "move": true, "pause": true, "resume": true, "drain": true, "detach": true,
}

func (r StorageOpRequest) validatePlacement() error {
	switch {
	case r.Kind != "placement":
		return errors.New("placement data is only valid for kind placement")
	case r.Placement == nil:
		return errors.New("a placement request needs placement settings")
	}
	if r.Pool != "" || r.Layout != "" || len(r.Devices)+len(r.ParityDevices)+len(r.Branches)+len(r.TargetMembers)+len(r.Keep) > 0 || r.TargetMember != "" || r.Compression != "" || r.Filesystem != "" || r.Mountpoint != "" {
		return errors.New("placement cannot include disk operation fields")
	}
	switch {
	case r.Action == "":
		return errors.New("placement needs an action")
	case !placementActions[r.Action]:
		return fmt.Errorf("%q is not a placement action", r.Action)
	}
	q := r.Placement
	if q.Revision < 0 {
		return errors.New("a rule revision must be above zero")
	}
	switch r.Action {
	case "preview", "activate":
		if q.Proposed == nil {
			return fmt.Errorf("%s needs a proposed rule", r.Action)
		}
		if (q.RuleID != "") != (q.Revision != 0) {
			return errors.New("changing a saved rule needs the ruleId and its revision")
		}
	default: // move, pause, resume, drain, detach: the saved rule, read at its revision.
		if q.RuleID == "" || q.Revision == 0 {
			return fmt.Errorf("%s needs the saved rule's id and revision", r.Action)
		}
		if q.Proposed != nil {
			return errors.New("proposed is only valid for preview and activate")
		}
	}
	if q.KeepTier != "" && r.Action != "drain" {
		return errors.New("keepTier is only valid for drain")
	}
	if r.Action == "drain" && q.KeepTier != "primary" && q.KeepTier != "secondary" {
		return errors.New("drain needs keepTier to be primary or secondary")
	}
	if (q.DisconnectClients || q.StopNFSv3Exports || q.Window != nil || q.Unattended || q.MinAgeHours != 0) && r.Action != "move" {
		return errors.New("disconnectClients, stopNfsv3Exports, window, unattended and minAgeHours are only valid for move")
	}
	if q.Unattended && !q.DisconnectClients && (q.StopNFSv3Exports || q.Window != nil) {
		return errors.New("an unattended move that does not close the folder disconnects nobody, so it takes no stopNfsv3Exports or window")
	}
	if q.MinAgeHours != 0 && !q.Unattended {
		return errors.New("minAgeHours is only valid for an unattended move")
	}
	if q.MinAgeHours < 0 || q.MinAgeHours > MaxPlacementMinAgeHours {
		return fmt.Errorf("minAgeHours must be 0 to %d", MaxPlacementMinAgeHours)
	}
	if q.Saved != nil {
		switch r.Action {
		case "move", "drain", "detach":
		default:
			return fmt.Errorf("%s does not work on a resolved saved rule", r.Action)
		}
		if err := q.Saved.Rule.Validate(); err != nil {
			return fmt.Errorf("saved rule: %w", err)
		}
	}
	if q.Proposed != nil {
		return q.Proposed.Validate()
	}
	return nil
}

// Validate checks one rule on its own: direction and tiers, the thresholds
// each tier asks its pool for, and that no two roots it names (the client
// path or any branch) overlap or nest. It is the shared gate for proposals
// and for rules saved to the store.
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
		if tier == nil {
			continue
		}
		if len(tier.Directories) == 0 {
			return errors.New("each tier needs at least one directory")
		}
		// A rule with two tiers leaves free space on both on purpose; a
		// single fixed tier may state no floor at all.
		if p.Secondary != nil && tier.ReserveBytes <= 0 {
			return errors.New("each tier needs a reserve above zero")
		}
		if p.Secondary == nil && tier.ReserveBytes < 0 {
			return errors.New("a tier reserve cannot be negative")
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
