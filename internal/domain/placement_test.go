package domain_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func validPlacementRule() domain.PlacementRule {
	return domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/archive/imports"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	}
}

func placementReq(action string, q *domain.PlacementRequest) domain.StorageOpRequest {
	return domain.StorageOpRequest{Kind: "placement", Action: action, Placement: q}
}

func proposedReq(rule domain.PlacementRule) *domain.PlacementRequest {
	return &domain.PlacementRequest{Proposed: &rule}
}

func TestPlacementActionShapes(t *testing.T) {
	mutate := func(q *domain.PlacementRequest, f func(*domain.PlacementRequest)) *domain.PlacementRequest {
		f(q)
		return q
	}
	saveRule := func(q *domain.PlacementRequest) { q.RuleID, q.Revision = "8f3a", 3 }
	savedRule := func() *domain.PlacementRequest { return &domain.PlacementRequest{RuleID: "8f3a", Revision: 3} }
	cases := []struct {
		name    string
		req     domain.StorageOpRequest
		wantErr string
	}{
		{name: "preview new rule", req: placementReq("preview", proposedReq(validPlacementRule()))},
		{name: "preview fixed folder", req: placementReq("preview", proposedReq(domain.PlacementRule{ClientPath: "/srv/media", Primary: domain.PlacementTier{Directories: []string{"/mnt/direct/media"}}, Direction: "off"}))},
		{name: "preview edit", req: placementReq("preview", mutate(proposedReq(validPlacementRule()), saveRule))},
		{name: "activate new rule", req: placementReq("activate", proposedReq(validPlacementRule()))},
		{name: "activate edit", req: placementReq("activate", mutate(proposedReq(validPlacementRule()), saveRule))},
		{name: "move", req: placementReq("move", savedRule())},
		{name: "pause", req: placementReq("pause", savedRule())},
		{name: "drain keeps primary", req: placementReq("drain", mutate(&domain.PlacementRequest{}, func(q *domain.PlacementRequest) { saveRule(q); q.KeepTier = "primary" }))},
		{name: "drain keeps secondary", req: placementReq("drain", mutate(&domain.PlacementRequest{}, func(q *domain.PlacementRequest) { saveRule(q); q.KeepTier = "secondary" }))},
		{name: "detach", req: placementReq("detach", savedRule())},
		{name: "resume", req: placementReq("resume", savedRule())},
		{name: "resume without id or revision", req: placementReq("resume", &domain.PlacementRequest{}), wantErr: "resume needs the saved rule's id and revision"},
		{name: "resume with a proposed rule", req: placementReq("resume", mutate(savedRule(), func(q *domain.PlacementRequest) { q.Proposed = &domain.PlacementRule{} })), wantErr: "proposed is only valid for preview and activate"},
		{name: "detach with the resolved rule", req: placementReq("detach", mutate(savedRule(), func(q *domain.PlacementRequest) {
			q.Saved = &domain.SavedPlacement{State: "active", Rule: validPlacementRule()}
		}))},
		{name: "pause with a resolved rule", req: placementReq("pause", mutate(savedRule(), func(q *domain.PlacementRequest) {
			q.Saved = &domain.SavedPlacement{State: "active", Rule: validPlacementRule()}
		})), wantErr: "pause does not work on a resolved saved rule"},
		{name: "preview with a resolved rule", req: placementReq("preview", mutate(proposedReq(validPlacementRule()), func(q *domain.PlacementRequest) {
			q.Saved = &domain.SavedPlacement{State: "active", Rule: validPlacementRule()}
		})), wantErr: "preview does not work on a resolved saved rule"},
		{name: "detach with an invalid resolved rule", req: placementReq("detach", mutate(savedRule(), func(q *domain.PlacementRequest) {
			q.Saved = &domain.SavedPlacement{State: "active", Rule: domain.PlacementRule{ClientPath: "/srv/x", Direction: "sideways"}}
		})), wantErr: "saved rule: invalid placement direction"},
		{name: "unknown action", req: placementReq("shrink", savedRule()), wantErr: `"shrink" is not a placement action`},
		{name: "no action", req: placementReq("", proposedReq(validPlacementRule())), wantErr: "placement needs an action"},
		{name: "placement without settings", req: domain.StorageOpRequest{Kind: "placement", Action: "preview"}, wantErr: "a placement request needs placement settings"},
		{name: "placement data on a disk kind", req: domain.StorageOpRequest{Kind: "zfs", Action: "scrub_pool", Pool: "tank", Placement: &domain.PlacementRequest{}}, wantErr: "placement data is only valid for kind placement"},
		{name: "preview without a proposed rule", req: placementReq("preview", &domain.PlacementRequest{}), wantErr: "preview needs a proposed rule"},
		{name: "activate without a proposed rule", req: placementReq("activate", &domain.PlacementRequest{}), wantErr: "activate needs a proposed rule"},
		{name: "preview with a rule id but no revision", req: placementReq("preview", mutate(proposedReq(validPlacementRule()), func(q *domain.PlacementRequest) { q.RuleID = "8f3a" })), wantErr: "changing a saved rule needs the ruleId and its revision"},
		{name: "preview with a revision but no rule id", req: placementReq("preview", mutate(proposedReq(validPlacementRule()), func(q *domain.PlacementRequest) { q.Revision = 3 })), wantErr: "changing a saved rule needs the ruleId and its revision"},
		{name: "negative revision", req: placementReq("move", mutate(&domain.PlacementRequest{}, func(q *domain.PlacementRequest) { q.RuleID, q.Revision = "8f3a", -1 })), wantErr: "a rule revision must be above zero"},
		{name: "move without id or revision", req: placementReq("move", &domain.PlacementRequest{}), wantErr: "move needs the saved rule's id and revision"},
		{name: "pause without id or revision", req: placementReq("pause", &domain.PlacementRequest{}), wantErr: "pause needs the saved rule's id and revision"},
		{name: "detach without a revision", req: placementReq("detach", &domain.PlacementRequest{RuleID: "8f3a"}), wantErr: "detach needs the saved rule's id and revision"},
		{name: "move with a proposed rule", req: placementReq("move", mutate(&domain.PlacementRequest{}, func(q *domain.PlacementRequest) { saveRule(q); q.Proposed = &domain.PlacementRule{} })), wantErr: "proposed is only valid for preview and activate"},
		{name: "pause names a kept tier", req: placementReq("pause", mutate(&domain.PlacementRequest{}, func(q *domain.PlacementRequest) { saveRule(q); q.KeepTier = "primary" })), wantErr: "keepTier is only valid for drain"},
		{name: "drain without a kept tier", req: placementReq("drain", mutate(&domain.PlacementRequest{}, saveRule)), wantErr: "drain needs keepTier to be primary or secondary"},
		{name: "drain with an unknown kept tier", req: placementReq("drain", mutate(&domain.PlacementRequest{}, func(q *domain.PlacementRequest) { saveRule(q); q.KeepTier = "tertiary" })), wantErr: "drain needs keepTier to be primary or secondary"},
		{name: "mixed disk fields", req: func() domain.StorageOpRequest {
			r := placementReq("preview", proposedReq(validPlacementRule()))
			r.Pool = "fast"
			return r
		}(), wantErr: "placement cannot include disk operation fields"},
		{name: "mixed device fields", req: func() domain.StorageOpRequest {
			r := placementReq("move", mutate(&domain.PlacementRequest{}, saveRule))
			r.Devices = []string{"/dev/sda"}
			return r
		}(), wantErr: "placement cannot include disk operation fields"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestPlacementRuleValidation(t *testing.T) {
	type edit struct {
		name    string
		f       func(*domain.PlacementRule)
		wantErr string
	}
	edits := []edit{
		{name: "unknown direction", f: func(p *domain.PlacementRule) { p.Direction = "sideways" }, wantErr: "invalid placement direction"},
		{name: "empty direction", f: func(p *domain.PlacementRule) { p.Direction = "" }, wantErr: "invalid placement direction"},
		{name: "movement without a second tier", f: func(p *domain.PlacementRule) { p.Secondary = nil }, wantErr: "movement requires two tiers"},
		{name: "zero reserve on secondary", f: func(p *domain.PlacementRule) { p.Secondary.ReserveBytes = 0 }, wantErr: "each tier needs a reserve above zero"},
		{name: "negative reserve on secondary", f: func(p *domain.PlacementRule) { p.Secondary.ReserveBytes = -1 }, wantErr: "each tier needs a reserve above zero"},
		{name: "zero reserve on primary", f: func(p *domain.PlacementRule) { p.Primary.ReserveBytes = 0 }, wantErr: "each tier needs a reserve above zero"},
		{name: "negative reserve on a fixed tier", f: func(p *domain.PlacementRule) {
			p.Secondary, p.Direction = nil, "off"
			p.Primary.ReserveBytes = -1
		}, wantErr: "a tier reserve cannot be negative"},
		{name: "reverse without a recovery target", f: func(p *domain.PlacementRule) { p.Direction = "to_primary" }, wantErr: "recovery target must exceed primary reserve"},
		{name: "recovery target equal to the reserve", f: func(p *domain.PlacementRule) {
			p.Direction, p.RecoveryTargetBytes = "to_primary", 16<<20
		}, wantErr: "recovery target must exceed primary reserve"},
		{name: "recovery target below the reserve", f: func(p *domain.PlacementRule) { p.RecoveryTargetBytes = 1 << 20 }, wantErr: "recovery target must exceed primary reserve"},
		{name: "reverse with a recovery target above the reserve", f: func(p *domain.PlacementRule) {
			p.Direction, p.RecoveryTargetBytes = "to_primary", 32<<20
		}},
		{name: "primary without directories", f: func(p *domain.PlacementRule) { p.Primary.Directories = nil }, wantErr: "each tier needs at least one directory"},
		{name: "secondary without directories", f: func(p *domain.PlacementRule) { p.Secondary.Directories = []string{} }, wantErr: "each tier needs at least one directory"},
		{name: "relative directory", f: func(p *domain.PlacementRule) { p.Primary.Directories = []string{"fast/imports"} }, wantErr: `must be a clean absolute path, got "fast/imports"`},
		{name: "unclean directory", f: func(p *domain.PlacementRule) { p.Primary.Directories = []string{"/mnt/fast//imports"} }, wantErr: `must be a clean absolute path, got "/mnt/fast//imports"`},
		{name: "directory named twice", f: func(p *domain.PlacementRule) {
			p.Primary.Directories = []string{"/mnt/fast/imports", "/mnt/fast/imports"}
		}, wantErr: "overlapping placement paths /mnt/fast/imports and /mnt/fast/imports"},
		{name: "secondary is the primary branch", f: func(p *domain.PlacementRule) { p.Secondary.Directories = []string{"/mnt/fast/imports"} }, wantErr: "overlapping placement paths /mnt/fast/imports and /mnt/fast/imports"},
		{name: "branch nested inside a branch", f: func(p *domain.PlacementRule) { p.Secondary.Directories = []string{"/mnt/fast/imports/sub"} }, wantErr: "overlapping placement paths /mnt/fast/imports and /mnt/fast/imports/sub"},
		{name: "client path inside a branch", f: func(p *domain.PlacementRule) { p.ClientPath = "/mnt/fast/imports/sub" }, wantErr: "overlapping placement paths /mnt/fast/imports/sub and /mnt/fast/imports"},
		{name: "branch inside the client path", f: func(p *domain.PlacementRule) { p.Secondary.Directories = []string{"/srv/imports/archive"} }, wantErr: "overlapping placement paths /srv/imports and /srv/imports/archive"},
		{name: "filesystem root as a branch", f: func(p *domain.PlacementRule) { p.Primary.Directories = []string{"/"} }, wantErr: "cannot use the filesystem root"},
		{name: "two branches of one tier", f: func(p *domain.PlacementRule) {
			p.Primary.Directories = []string{"/mnt/fast/imports", "/mnt/fast2/imports"}
		}},
		{name: "branch beside the client path", f: func(p *domain.PlacementRule) { p.Secondary.Directories = []string{"/srv2/archive"} }},
		{name: "too many directories", f: func(p *domain.PlacementRule) {
			dirs := make([]string, 258)
			for i := range dirs {
				dirs[i] = fmt.Sprintf("/mnt/fast/d%d", i)
			}
			p.Primary.Directories = dirs
		}, wantErr: "too many placement directories"},
	}
	for _, e := range edits {
		t.Run(e.name, func(t *testing.T) {
			rule := validPlacementRule()
			e.f(&rule)
			req := placementReq("preview", proposedReq(rule))
			err := req.Validate()
			if e.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != e.wantErr {
				t.Fatalf("got %v, want %q", err, e.wantErr)
			}
		})
	}
}

func TestPlacementRequestDecodesStrictly(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{name: "spec preview example", body: `{"kind":"placement","action":"preview","placement":{"proposed":{"clientPath":"/srv/imports","primary":{"directories":["/mnt/fast/imports"],"reserveBytes":16777216},"secondary":{"directories":["/mnt/archive/imports"],"reserveBytes":16777216},"direction":"to_secondary"}}}`},
		{name: "caller file list", body: `{"kind":"placement","action":"preview","placement":{"proposed":{"clientPath":"/srv/imports","primary":{"directories":["/mnt/fast/imports"],"reserveBytes":16777216},"direction":"off"},"files":["a.mkv"]}}`, wantErr: `placement settings: json: unknown field "files"`},
		{name: "paths to delete", body: `{"kind":"placement","action":"move","placement":{"ruleId":"8f3a","revision":3,"deletePaths":["/srv/imports/a.mkv"]}}`, wantErr: `placement settings: json: unknown field "deletePaths"`},
		{name: "unknown key inside the proposed rule", body: `{"kind":"placement","action":"preview","placement":{"proposed":{"clientPath":"/srv/imports","primary":{"directories":["/mnt/fast/imports"],"reserveBytes":0},"direction":"off","keepFiles":false}}}`, wantErr: `placement settings: json: unknown field "keepFiles"`},
		{name: "action moved inside placement", body: `{"kind":"placement","placement":{"action":"move","ruleId":"8f3a","revision":3}}`, wantErr: `placement settings: json: unknown field "action"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req domain.StorageOpRequest
			err := json.Unmarshal([]byte(tc.body), &req)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if vErr := req.Validate(); vErr != nil {
				t.Fatalf("validate: %v", vErr)
			}
		})
	}
}

// An unattended move takes no consent and no window, and only it takes a
// minimum age.
func TestPlacementUnattendedMoveRequest(t *testing.T) {
	move := func(q domain.PlacementRequest) domain.StorageOpRequest {
		q.RuleID, q.Revision = "r1", 2
		return domain.StorageOpRequest{Kind: "placement", Action: "move", Placement: &q}
	}
	for name, tc := range map[string]struct {
		req domain.StorageOpRequest
		ok  bool
	}{
		"unattended":                 {move(domain.PlacementRequest{Unattended: true}), true},
		"unattended with an age":     {move(domain.PlacementRequest{Unattended: true, MinAgeHours: 24}), true},
		"unattended with consent":    {move(domain.PlacementRequest{Unattended: true, DisconnectClients: true}), true},
		"closing, with nfsv3":        {move(domain.PlacementRequest{Unattended: true, DisconnectClients: true, StopNFSv3Exports: true, MinAgeHours: 24}), true},
		"unattended with nfsv3":      {move(domain.PlacementRequest{Unattended: true, StopNFSv3Exports: true}), false},
		"unattended with a window":   {move(domain.PlacementRequest{Unattended: true, Window: &domain.PlacementWindow{}}), false},
		"an age on a manual move":    {move(domain.PlacementRequest{MinAgeHours: 24}), false},
		"a negative age":             {move(domain.PlacementRequest{Unattended: true, MinAgeHours: -1}), false},
		"an age past ten years":      {move(domain.PlacementRequest{Unattended: true, MinAgeHours: domain.MaxPlacementMinAgeHours + 1}), false},
		"unattended on another verb": {domain.StorageOpRequest{Kind: "placement", Action: "detach", Placement: &domain.PlacementRequest{RuleID: "r1", Revision: 2, Unattended: true}}, false},
	} {
		if err := tc.req.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
