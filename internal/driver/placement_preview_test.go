package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
)

func TestPlacementPreview(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	p := domain.PlacementRule{ClientPath: "/srv/import", Direction: "to_secondary", Primary: domain.PlacementTier{Directories: []string{a}}, Secondary: &domain.PlacementTier{Directories: []string{b}}}
	file := func(dir, name string, size int64) *os.File {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size << 20); err != nil {
			t.Fatal(err)
		}
		return f
	}
	file(a, "closed", 10).Close()
	held := file(a, "open", 4)
	defer held.Close()
	file(a, "link", 2).Close()
	if err := os.Link(a+"/link", a+"/alias"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(a+"/empty", 0700); err != nil {
		t.Fatal(err)
	}
	file(b, "archive", 8).Close()
	scan := func() *domain.PlacementPreview {
		busy, err := busyPlacementFiles(context.Background(), []string{"/proc/self/fd"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		v, err := scanPlacement(context.Background(), p, func(path string, fd int) (string, int64, error) { return path, 1 << 30, nil }, busy)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := scan()
	if len(v.Branches) != 2 || v.Branches[0].Files != 4 || v.Branches[0].LogicalBytes != 18<<20 || v.Branches[1].Files != 1 {
		t.Fatalf("branch counts %+v", v.Branches)
	}
	if !v.Complete || len(v.Blockers) != 0 || v.NextWrite != "primary" || v.EligibleFiles != 1 || v.EligibleBytes != 10<<20 || v.EmptyDirectories != 1 || len(v.Skipped) != 2 || v.Skipped[0].Count+v.Skipped[1].Count != 3 {
		t.Fatalf("%+v", v)
	}
	p.Primary.ReserveBytes = 1 << 30
	if v = scan(); v.NextWrite != "secondary" {
		t.Fatalf("overflow %+v", v)
	}
	p.Direction = "to_primary"
	p.RecoveryTargetBytes = 2 << 30
	if v = scan(); v.NextWrite != "blocked" || v.EligibleBytes != 8<<20 || len(v.Blockers) == 0 {
		t.Fatalf("reverse %+v", v)
	}
	p.Direction = "to_secondary"
	p.RecoveryTargetBytes = 0
	file(b, "closed", 10).Close()
	if v = scan(); len(v.Blockers) != 1 || v.Blockers[0].Code != "conflict" || v.EligibleFiles != 0 {
		t.Fatalf("duplicate %+v", v)
	}
	if err := os.Symlink("/etc", a+"/outside"); err != nil {
		t.Fatal(err)
	}
	if v = scan(); len(v.Skipped) != 3 {
		t.Fatalf("symlink %+v", v)
	}
	if err := os.Mkdir(b+"/empty", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(b+"/empty", 0755); err != nil {
		t.Fatal(err)
	}
	if v = scan(); v.Blockers[0].Count != 2 {
		t.Fatalf("directory permissions %+v", v)
	}
	p.Primary.Directories = []string{a + "/outside"}
	if v = scan(); v.Complete || v.NextWrite != "blocked" {
		t.Fatalf("unsafe root %+v", v)
	}
}

func TestPlacementCannotExecute(t *testing.T) {
	m := NewMock()
	r := domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: &domain.PlacementRule{ClientPath: "/srv/view", Primary: domain.PlacementTier{Directories: []string{"/mnt/fast"}}, Direction: "off"}}}
	plan, err := m.PlanStorageOp(context.Background(), r)
	if err != nil || plan.Placement == nil || plan.PlanID != "" || plan.ConfirmPhrase != "" || plan.ExpiresAt != "" || len(plan.Steps) > 0 {
		t.Fatalf("%+v %v", plan, err)
	}
	if _, err = m.StartStoragePlan(context.Background(), domain.ExecutePlanRequest{}); err == nil {
		t.Fatal("executable preview")
	}
	r.Devices = []string{"/dev/sda"}
	if _, err = m.PlanStorageOp(context.Background(), r); err == nil {
		t.Fatal("mixed request")
	}
}

func TestPlacementPreviewRejectsUnreadableTreeAndSplitCapacity(t *testing.T) {
	src, a, b := t.TempDir(), t.TempDir(), t.TempDir()
	p := domain.PlacementRule{ClientPath: "/srv/view", Direction: "to_secondary", Primary: domain.PlacementTier{Directories: []string{src}}, Secondary: &domain.PlacementTier{Directories: []string{a, b}}}
	scan := func() *domain.PlacementPreview {
		v, err := scanPlacement(context.Background(), p, func(path string, _ int) (string, int64, error) { return path, 8, nil }, map[fileKey]string{})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if err := os.WriteFile(src+"/large", []byte("123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	v := scan()
	if len(v.Blockers) != 1 || v.Blockers[0].Code != "insufficient_space" {
		t.Fatalf("split space: %+v", v)
	}
	if os.Geteuid() == 0 {
		return
	}
	if err := os.Mkdir(src+"/denied", 0000); err != nil {
		t.Fatal(err)
	}
	v = scan()
	if v.Complete || len(v.Blockers) == 0 || v.Blockers[0].Code != "unreadable" {
		t.Fatalf("partial scan %+v", v)
	}
}

func TestPlacementRejectsUnverifiedLinuxMount(t *testing.T) {
	r := domain.StorageOpRequest{Kind: "placement", Action: "preview", Placement: &domain.PlacementRequest{Proposed: &domain.PlacementRule{ClientPath: "/srv/view", Primary: domain.PlacementTier{Directories: []string{t.TempDir() + "/absent"}}, Direction: "off"}}}
	plan, err := NewLinux().PlanStorageOp(context.Background(), r)
	if err != nil || plan.Placement == nil || plan.Placement.Complete || plan.Placement.NextWrite != "blocked" || plan.PlanID != "" {
		t.Fatalf("%+v %v", plan, err)
	}
}
