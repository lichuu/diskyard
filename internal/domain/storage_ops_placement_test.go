package domain_test

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func placementOpRule() *domain.PlacementRule {
	return &domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 1 << 30},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/archive/imports", "/mnt/archive2/imports"}, ReserveBytes: 1 << 30},
		Direction:  "to_secondary",
	}
}

func placementOpReq() domain.StorageOpRequest {
	return domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: placementOpRule()}}
}

// resolvePlacement answers the resolver from a fixed two-pool machine: the
// fast ZFS pool and an archive mergerfs view (part of the SnapRAID array).
func resolvePlacement(dir string) (string, string, []string) {
	switch {
	case strings.HasPrefix(dir, "/mnt/fast/"):
		return "zfs", "fast", []string{"/dev/nvme0n1"}
	case strings.HasPrefix(dir, "/mnt/archive/"), strings.HasPrefix(dir, "/mnt/archive2/"):
		return "mergerfs", "archive", []string{"/dev/sda1"}
	}
	return "", "", nil
}

func TestStorageOpTargetPlacement(t *testing.T) {
	pools, devices := domain.StorageOpTarget(placementOpReq(), resolvePlacement)
	wantPools := []string{"zfs:fast", "array"}
	wantDevices := []string{"/dev/nvme0n1", "/dev/sda1"} // two archive branches share one device
	if strings.Join(pools, ",") != strings.Join(wantPools, ",") {
		t.Fatalf("pools %v, want %v", pools, wantPools)
	}
	if strings.Join(devices, ",") != strings.Join(wantDevices, ",") {
		t.Fatalf("devices %v, want %v", devices, wantDevices)
	}
	if p, d := domain.StorageOpTarget(placementOpReq(), nil); len(p) != 0 || len(d) != 0 {
		t.Fatalf("without a resolver a placement names nothing: %v %v", p, d)
	}
	// A saved-rule placement that carries no rule reserves the rule alone.
	if p, d := domain.StorageOpTarget(domain.StorageOpRequest{Kind: "placement", Action: "pause", Placement: &domain.PlacementRequest{RuleID: "x", Revision: 1}}, resolvePlacement); strings.Join(p, ",") != "rule:x" || len(d) != 0 {
		t.Fatalf("saved-rule placement %v %v, want its rule", p, d)
	}
	// Once the server has resolved the saved rule, a drain or detach reserves
	// the same storage as the rule's preview, and the folder and the rule.
	wantPools = append(wantPools, "folder:/srv/imports", "rule:x")
	detach := domain.StorageOpRequest{Kind: "placement", Action: "detach", Placement: &domain.PlacementRequest{RuleID: "x", Revision: 1,
		Saved: &domain.SavedPlacement{State: "active", Rule: *placementOpRule()}}}
	if p, d := domain.StorageOpTarget(detach, resolvePlacement); strings.Join(p, ",") != strings.Join(wantPools, ",") || strings.Join(d, ",") != strings.Join(wantDevices, ",") {
		t.Fatalf("resolved detach reserves %v %v, want %v %v", p, d, wantPools, wantDevices)
	}
}

func TestStorageOpTargetUnchangedForDiskKinds(t *testing.T) {
	req := domain.StorageOpRequest{Kind: "zfs", Action: "replace_disk", Pool: "tank", Devices: []string{"/dev/sdb"}, TargetMember: "/dev/sdc"}
	pools, devices := domain.StorageOpTarget(req, resolvePlacement)
	if len(pools) != 1 || pools[0] != "zfs:tank" {
		t.Fatalf("pools %v", pools)
	}
	if strings.Join(devices, ",") != "/dev/sdb,/dev/sdc" {
		t.Fatalf("devices %v", devices)
	}
	req = domain.StorageOpRequest{Kind: "snapraid", Action: "create_pool", Pool: "array", ParityDevices: []string{"/dev/sdz"}}
	if pools, _ := domain.StorageOpTarget(req, resolvePlacement); len(pools) != 1 || pools[0] != "array" {
		t.Fatalf("snapraid pools %v", pools)
	}
}

func runningOp(kind, pool string, pools, devices []string) domain.StorageOperation {
	return domain.StorageOperation{Kind: kind, Pool: pool, Pools: pools, Devices: devices, Summary: "work in progress", Status: "running", StartedAt: "2026-12-14T08:00:00Z"}
}

func TestStorageOpConflictPlacement(t *testing.T) {
	placement := placementOpReq()
	busy := func(o domain.StorageOperation) string {
		return ` is busy: "work in progress" is running (started 2026-12-14T08:00:00Z). Wait for it to finish or stop it first.`
	}
	cases := []struct {
		name    string
		running []domain.StorageOperation
		req     domain.StorageOpRequest
		want    string
	}{
		{
			name:    "placement waits for a scrub of its primary pool",
			running: []domain.StorageOperation{runningOp("zfs", "fast", nil, nil)},
			req:     placement,
			want:    "pool fast" + busy(runningOp("zfs", "fast", nil, nil)),
		},
		{
			name:    "placement waits for a sync of the array holding its secondary",
			running: []domain.StorageOperation{runningOp("snapraid", "array", nil, nil)},
			req:     placement,
			want:    "the SnapRAID array" + busy(runningOp("snapraid", "array", nil, nil)),
		},
		{
			name:    "placement waits for a disk a tier lives on",
			running: []domain.StorageOperation{runningOp("zfs", "tank", nil, []string{"/dev/nvme0n1"})},
			req:     placement,
			want:    "disk /dev/nvme0n1" + busy(runningOp("zfs", "tank", nil, []string{"/dev/nvme0n1"})),
		},
		{
			name:    "a running placement holds every pool it reserved",
			running: []domain.StorageOperation{runningOp("placement", "", []string{"zfs:fast", "array"}, nil)},
			req:     domain.StorageOpRequest{Kind: "zfs", Action: "scrub_pool", Pool: "fast"},
			want:    "pool fast" + busy(runningOp("placement", "", []string{"zfs:fast"}, nil)),
		},
		{
			name:    "a running placement holds every device it reserved",
			running: []domain.StorageOperation{runningOp("placement", "", []string{"zfs:fast"}, []string{"/dev/sda1"})},
			req:     domain.StorageOpRequest{Kind: "btrfs", Action: "scrub_pool", Pool: "photos", Devices: []string{"/dev/sda1"}},
			want:    "disk /dev/sda1" + busy(runningOp("placement", "", nil, []string{"/dev/sda1"})),
		},
		{
			name:    "a placement on other storage may start",
			running: []domain.StorageOperation{runningOp("zfs", "backup", nil, []string{"/dev/sdd"})},
			req:     placement,
		},
		{
			name:    "two placements that share nothing may run together",
			running: []domain.StorageOperation{runningOp("placement", "", []string{"zfs:backup"}, []string{"/dev/sdd"})},
			req:     placement,
		},
		{
			name:    "a drain waits for a move of its folder",
			running: []domain.StorageOperation{runningOp("placement", "", []string{"folder:/srv/imports", "rule:r1", "zfs:fast"}, nil)},
			req: domain.StorageOpRequest{Kind: "placement", Action: "drain", Placement: &domain.PlacementRequest{RuleID: "r1", Revision: 1, KeepTier: "primary",
				Saved: &domain.SavedPlacement{State: "active", Rule: domain.PlacementRule{ClientPath: "/srv/imports"}}}},
			want: "folder /srv/imports" + busy(domain.StorageOperation{}),
		},
		{
			name:    "a rule whose folder is not known waits by its id",
			running: []domain.StorageOperation{runningOp("placement", "", []string{"rule:r1"}, nil)},
			req:     domain.StorageOpRequest{Kind: "placement", Action: "drain", Placement: &domain.PlacementRequest{RuleID: "r1", Revision: 1}},
			want:    "folder rule r1" + busy(domain.StorageOperation{}),
		},
		{
			name:    "a finished placement reserves nothing",
			running: []domain.StorageOperation{{Kind: "placement", Pools: []string{"zfs:fast"}, Summary: "done", Status: "ok", StartedAt: "2026-12-14T08:00:00Z"}},
			req:     domain.StorageOpRequest{Kind: "zfs", Action: "scrub_pool", Pool: "fast"},
		},
		{
			name:    "unrelated kinds keep not conflicting",
			running: []domain.StorageOperation{runningOp("zfs", "backup", nil, nil)},
			req:     domain.StorageOpRequest{Kind: "btrfs", Action: "scrub_pool", Pool: "photos"},
		},
		{
			name:    "same pool still conflicts",
			running: []domain.StorageOperation{runningOp("zfs", "tank", nil, nil)},
			req:     domain.StorageOpRequest{Kind: "zfs", Action: "scrub_pool", Pool: "tank"},
			want:    "pool tank" + busy(runningOp("zfs", "tank", nil, nil)),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.StorageOpConflict(tc.running, tc.req, nil, resolvePlacement)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStorageOpConflictPlacementResolvesByDiskIdentity(t *testing.T) {
	// The resolver names the disk by its by-id path; the running operation
	// knows it as /dev/sdb. devName maps them to one name.
	devName := func(p string) string {
		if p == "/dev/disk/by-id/ata-123" {
			return "sdb"
		}
		return strings.TrimPrefix(p, "/dev/")
	}
	resolve := func(string) (string, string, []string) { return "", "", []string{"/dev/disk/by-id/ata-123"} }
	running := []domain.StorageOperation{runningOp("mdadm", "md0", nil, []string{"/dev/sdb"})}
	got := domain.StorageOpConflict(running, placementOpReq(), devName, resolve)
	if want := "disk /dev/sdb" + ` is busy: "work in progress" is running (started 2026-12-14T08:00:00Z). Wait for it to finish or stop it first.`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
