package domain_test

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestAdoptRequestsAreAllowListed(t *testing.T) {
	ok := []domain.StorageOpRequest{
		{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Mountpoint: "/mnt/disk1"},
		{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Layout: "readonly", Mountpoint: "/mnt/disk1"},
		{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Layout: "readwrite"},
		{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Layout: "readwrite", Compression: "zstd:3"},
		{Action: "release_disk", Kind: "disk", Devices: []string{"/dev/sdb"}},
		{Action: "create_pool", Kind: "snapraid", Pool: "array", Devices: []string{"/dev/sdb", "/dev/sdc"}, Keep: []string{"/dev/sdb"}, ParityDevices: []string{"/dev/sdd"}},
	}
	for i, r := range ok {
		if err := r.Validate(); err != nil {
			t.Errorf("%d: %v", i, err)
		}
	}
	for _, c := range []struct {
		req  domain.StorageOpRequest
		want string
	}{
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}}, "needs the folder"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Layout: "mirror", Mountpoint: "/mnt/x"}, "layout"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Pool: "x", Devices: []string{"/dev/sdb1"}, Mountpoint: "/mnt/x"}, "takes no pool"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1", "/dev/sdc1"}, Mountpoint: "/mnt/x"}, "at most 1"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Mountpoint: "/mnt/a b"}, "cannot be used"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "btrfs", Pool: "x", Devices: []string{"/dev/sdb1"}, Mountpoint: "/mnt/x"}, "not supported"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Layout: "readwrite", Compression: "zstd,degraded"}, "compression must be"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Layout: "readwrite", Compression: "zstd:16"}, "compression must be"},
		{domain.StorageOpRequest{Action: "adopt_disk", Kind: "disk", Devices: []string{"/dev/sdb1"}, Mountpoint: "/mnt/x", Compression: "zstd"}, "only valid for adopt_disk readwrite"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "a", Devices: []string{"/dev/sdb"}, Keep: []string{"/dev/sdc"}, ParityDevices: []string{"/dev/sdd"}}, "not one of the data devices"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "snapraid", Pool: "a", Devices: []string{"/dev/sdb"}, Keep: []string{"/dev/sdb", "/dev/sdb"}, ParityDevices: []string{"/dev/sdd"}}, "kept twice"},
		{domain.StorageOpRequest{Action: "create_pool", Kind: "btrfs", Pool: "a", Devices: []string{"/dev/sdb"}, Keep: []string{"/dev/sdb"}}, "only valid for create_pool snapraid"},
		{domain.StorageOpRequest{Kind: "placement", Action: "preview", Keep: []string{"/dev/sdb"}, Placement: &domain.PlacementRequest{Proposed: placementOpRule()}}, "disk operation fields"},
	} {
		if err := c.req.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: got %v, want %q", c.req, err, c.want)
		}
	}
}

func TestAdoptedDisksShowOnlyUnderShareRoots(t *testing.T) {
	roots := []string{"/srv", "/mnt"}
	look := domain.StoragePlan{Action: "adopt_disk", Mountpoints: []string{"/mnt/disk1"}}
	if err := domain.CheckStoragePlanAgainstShares(look, roots, nil); err != nil {
		t.Fatal(err)
	}
	// A share root may itself be where the disk shows: a machine that does
	// other work too lists exactly its NAS mount folders as roots.
	look.Mountpoints = []string{"/mnt/disk1"}
	if err := domain.CheckStoragePlanAgainstShares(look, []string{"/mnt/disk1", "/mnt/user"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, mp := range []string{"/mnt/disk2", "/mnt", "/mnt/disk1x"} {
		look.Mountpoints = []string{mp}
		if err := domain.CheckStoragePlanAgainstShares(look, []string{"/mnt/disk1", "/mnt/user"}, nil); err == nil {
			t.Errorf("%s was accepted with only /mnt/disk1 and /mnt/user as roots", mp)
		}
	}
	for _, mp := range []string{"/opt/disk1", "/etc"} {
		look.Mountpoints = []string{mp}
		if err := domain.CheckStoragePlanAgainstShares(look, roots, nil); err == nil || !strings.Contains(err.Error(), "outside the share roots") {
			t.Errorf("%s: %v", mp, err)
		}
	}
	release := domain.StoragePlan{Action: "release_disk", Mountpoints: []string{"/mnt/disk1"}}
	shares := []domain.Share{{Name: "photos", Path: "/mnt/disk1/photos"}}
	if err := domain.CheckStoragePlanAgainstShares(release, roots, shares); err == nil || !strings.Contains(err.Error(), `share "photos" is on /mnt/disk1`) {
		t.Errorf("a share's disk was released: %v", err)
	}
}
