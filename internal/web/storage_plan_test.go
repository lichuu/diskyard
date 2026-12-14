package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
)

// The API refuses unsafe storage plans whatever the console shows.
func TestStoragePlanAPIRefusesUnsafePlans(t *testing.T) {
	t.Parallel()
	_, _, authMgr, h, _, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "stor", []string{"read", "storage:write", "shares:write"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doJSON(h, "POST", "/api/v1/shares", domain.Share{Name: "tank", Path: "/mnt/tank", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}}, nil, tok); rec.Code != http.StatusOK {
		t.Fatalf("share: %d %s", rec.Code, rec.Body.String())
	}
	refused := []struct {
		name string
		req  domain.StorageOpRequest
	}{
		{"wipe a disk in a ZFS pool", domain.StorageOpRequest{Action: "wipe_disk", Kind: "disk", Devices: []string{"/dev/sda"}}},
		{"build a pool on a disk in a ZFS pool", domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "new", Layout: "single", Devices: []string{"/dev/sdb"}}},
		{"an option as the layout", domain.StorageOpRequest{Action: "add_disk", Kind: "zfs", Pool: "tank", Layout: "-f", Devices: []string{"/dev/sdc"}}},
		{"a ZFS layout for Btrfs", domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "new", Layout: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"}}},
		{"a pool outside the share roots", domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "new", Layout: "mirror", Devices: []string{"/dev/sdc", "/dev/sdd"}, Mountpoint: "/opt/new"}},
		{"destroy the pool a share is on", domain.StorageOpRequest{Action: "destroy_pool", Kind: "zfs", Pool: "tank"}},
	}
	for _, c := range refused {
		if rec := doJSON(h, "POST", "/api/v1/storage/plan", c.req, nil, tok); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body.String())
		}
	}

	// A Btrfs mirror is mounted and recorded in /etc/fstab.
	rec := doJSON(h, "POST", "/api/v1/storage/plan", domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "media", Layout: "raid1", Devices: []string{"/dev/sdc", "/dev/sdd"}, Mountpoint: "/srv/films"}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("plan: %d %s", rec.Code, rec.Body.String())
	}
	var plan domain.StoragePlan
	_ = json.Unmarshal(rec.Body.Bytes(), &plan)
	var fstab bool
	for _, s := range plan.Steps {
		fstab = fstab || (s.Op == "append" && s.File == "/etc/fstab" && strings.Contains(s.Text, " /srv/films btrfs "))
	}
	if !fstab || plan.ExpiresAt == "" {
		t.Fatalf("plan does not persist the mount or never expires: %+v", plan)
	}
	rec = doJSON(h, "POST", "/api/v1/storage/execute", domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase}, nil, tok)
	if rec.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rec.Code, rec.Body.String())
	}
	var started struct {
		Operation domain.StorageOperation `json:"operation"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	if op := waitOp(t, h, tok, started.Operation.ID); op.Status != "ok" {
		t.Fatalf("create: %+v", op)
	}
	rec = doJSON(h, "GET", "/api/v1/storage", nil, nil, tok)
	var rep domain.StorageReport
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)
	found := false
	for _, p := range rep.Pools {
		found = found || (p.Kind == "btrfs" && p.Name == "media" && p.Mountpoint == "/srv/films" && p.Layout == "raid1")
	}
	if !found {
		t.Errorf("new pool not in the inventory as planned: %+v", rep.Pools)
	}
}

func TestPlacementPreviewAPI(t *testing.T) {
	_, _, auth, h, _, _ := setupSnapshotFilesTestServer(t, driver.NewMock())
	key := func(scope string) string {
		_, tok, err := auth.CreateAPIKey(context.Background(), scope, []string{scope})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	writer, reader := key("storage:write"), key("read")
	rule := domain.PlacementRule{ClientPath: "/srv/imports", Direction: "off", Primary: domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}}}
	req := domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: &rule}}
	call := func(token string, want int) domain.StoragePlan {
		rec := doJSON(h, "POST", "/api/v1/storage/plan", req, nil, token)
		if rec.Code != want {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var p domain.StoragePlan
		if want == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	call(reader, 403)
	p := call(writer, 200)
	if p.Placement == nil || p.PlanID != "" || p.ConfirmPhrase != "" || p.ExpiresAt != "" || len(p.Steps) != 0 {
		t.Fatalf("%+v", p)
	}
	req.Placement.Proposed.Primary.Directories = []string{"/etc"}
	call(writer, 400)
	rule.Primary.Directories = []string{"/mnt/fast/imports"} // Proposed points at rule
	req.Devices = []string{"/dev/sda"}
	call(writer, 400)
}
