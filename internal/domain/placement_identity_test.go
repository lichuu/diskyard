package domain_test

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// The fixtures are made-up values shaped like real output: a Btrfs RAID1 pair
// (one filesystem uuid, one device per disk) and a single-disk ext4, the two
// shapes the checker has to tell apart.
const (
	tiB        = int64(1) << 40
	btrfsUUID  = "8c1f4b6a-2d7e-4c11-9f0a-7be0c2d41a55"
	ext4UUID   = "b7f2e9c4-51ab-4d8e-a1d0-9e2f6c4b8a31"
	otherUUID  = "0d3a7761-11aa-44bb-88cc-2f5e9a6b1c02"
	serialA    = "WD-WXA1A22B3C4D"
	serialB    = "WD-WXA1A22B3C4E"
	serialSwap = "WD-WXA1A22B3C9Z"
	singleUUID = "2f6c1d8a-7b3e-4a55-9c11-64e8d2b0f77a"
)

// btrfsPair is the approved assignment for a directory that is its own mount:
// a Btrfs RAID1 across two disks.
func btrfsPair() (domain.ApprovedAssignment, domain.ObservedAssignment) {
	approved := domain.ApprovedAssignment{
		DirPath:     "/srv/imports",
		MountPoint:  "/srv/imports",
		MountSource: "/dev/sdb1",
		FSType:      "btrfs",
		FSUUID:      btrfsUUID,
		FSLabel:     "nas",
		Dataset:     "/imports",
		DatasetID:   "257",
		PoolKind:    "btrfs",
		PoolName:    "nas",
		PoolID:      btrfsUUID,
		Members: []domain.AssignmentMember{
			{KernelName: "sdb1", DevicePath: "/dev/sdb1", ByID: "ata-WDC_WD80EFZZ_sn-a", WWN: "0x50014ee2b5a0a001", Serial: serialA, SizeBytes: 8 * tiB},
			{KernelName: "sdc1", DevicePath: "/dev/sdc1", ByID: "ata-WDC_WD80EFZZ_sn-b", WWN: "0x50014ee2b5a0a002", Serial: serialB, SizeBytes: 8 * tiB},
		},
		DirDevice: 2049,
		DirInode:  1326448,
	}
	observed := domain.ObservedAssignment{ApprovedAssignment: approved}
	observed.Found = true
	observed.OwnMount = true
	return approved, observed
}

// singleExt4 is the approved assignment for an ext4 on one disk.
func singleExt4() (domain.ApprovedAssignment, domain.ObservedAssignment) {
	approved := domain.ApprovedAssignment{
		DirPath:     "/mnt/data",
		MountPoint:  "/mnt/data",
		MountSource: "/dev/sdd1",
		FSType:      "ext4",
		FSUUID:      singleUUID,
		PoolKind:    "single",
		Members: []domain.AssignmentMember{
			{KernelName: "sdd1", DevicePath: "/dev/sdd1", ByID: "ata-QEMU_HARDDISK_disk-d", Serial: "disk-d", SizeBytes: 16 * tiB},
		},
		DirDevice: 2051,
		DirInode:  128,
	}
	observed := domain.ObservedAssignment{ApprovedAssignment: approved}
	observed.Found = true
	observed.OwnMount = true
	return approved, observed
}

// zfsDataset is the approved assignment for a directory that is a ZFS dataset
// mount: identity is the dataset GUID, and the pool's devices are the disks
// the zpool is built from.
func zfsDataset() (domain.ApprovedAssignment, domain.ObservedAssignment) {
	approved := domain.ApprovedAssignment{
		DirPath:     "/tank/media",
		MountPoint:  "/tank/media",
		MountSource: "tank/media",
		FSType:      "zfs",
		FSUUID:      "1234567890123456789",
		PoolName:    "tank",
		Dataset:     "tank/media",
		DatasetID:   "1234567890123456789",
		PoolKind:    "zfs",
		PoolID:      "9876543210987654321",
		Members: []domain.AssignmentMember{
			{KernelName: "sda", DevicePath: "/dev/sda", ByID: "ata-WDC_WD80EFZZ_sn-a", Serial: serialA, SizeBytes: 8 * tiB},
			{KernelName: "sdb", DevicePath: "/dev/sdb", ByID: "ata-WDC_WD80EFZZ_sn-b", Serial: serialB, SizeBytes: 8 * tiB},
		},
		DirInode: 32,
	}
	observed := domain.ObservedAssignment{ApprovedAssignment: approved}
	observed.Found = true
	observed.OwnMount = true
	return approved, observed
}

func TestCompareAssignment(t *testing.T) {
	tests := []struct {
		name        string
		approved    domain.ApprovedAssignment
		observed    domain.ObservedAssignment
		want        domain.VerdictKind
		wantContain []string
	}{
		{
			name:     "identical facts are the same storage",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment { _, o := btrfsPair(); return o }(),
			want:     domain.VerdictSame,
			wantContain: []string{
				"/srv/imports", btrfsUUID, serialA, serialB,
			},
		},
		{
			name:     "devices renumbered and reordered are still the same",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				// Same disks, names moved: sdb1 became nvme1n1p1 and the
				// order the pool reports them in flipped.
				o.Members = []domain.AssignmentMember{
					{KernelName: "nvme1n1p1", DevicePath: "/dev/nvme1n1p1", ByID: "ata-WDC_WD80EFZZ_sn-b", WWN: "0x50014ee2b5a0a002", Serial: serialB, SizeBytes: 8 * tiB},
					{KernelName: "nvme0n1p1", DevicePath: "/dev/nvme0n1p1", ByID: "ata-WDC_WD80EFZZ_sn-a", WWN: "0x50014ee2b5a0a001", Serial: serialA, SizeBytes: 8 * tiB},
				}
				o.MountSource = "/dev/nvme0n1p1"
				o.DirDevice = 2055 // device numbers are per mount and change on remount
				return o
			}(),
			want: domain.VerdictSame,
			wantContain: []string{
				"sdb1 is now nvme0n1p1", "sdc1 is now nvme1n1p1", btrfsUUID,
			},
		},
		{
			name:     "md0 becoming md127 is still the same",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.Members[0].KernelName = "md127p1"
				o.Members[0].DevicePath = "/dev/md127p1"
				o.MountSource = "/dev/md127p1"
				return o
			}(),
			want:        domain.VerdictSame,
			wantContain: []string{"sdb1 is now md127p1"},
		},
		{
			name:     "a relabelled pool is still the same",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.PoolName = "nas2"
				o.FSLabel = "old-nas"
				return o
			}(),
			want: domain.VerdictSame,
		},
		{
			name:     "a single disk under a new kernel name is the same",
			approved: func() domain.ApprovedAssignment { a, _ := singleExt4(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := singleExt4()
				o.Members[0].KernelName = "sde1"
				o.Members[0].DevicePath = "/dev/sde1"
				o.MountSource = "/dev/sde1"
				return o
			}(),
			want:        domain.VerdictSame,
			wantContain: []string{"sdd1 is now sde1", singleUUID},
		},
		{
			name:     "no filesystem under the directory is missing",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: domain.ObservedAssignment{ApprovedAssignment: domain.ApprovedAssignment{DirPath: "/srv/imports"}},
			want:     domain.VerdictMissing,
			wantContain: []string{
				"/srv/imports", btrfsUUID,
			},
		},
		{
			name:     "btrfs where ext4 was approved is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := singleExt4(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := singleExt4()
				o.FSType = "btrfs"
				o.FSUUID = btrfsUUID
				o.PoolKind = "btrfs"
				o.PoolName = "nas"
				return o
			}(),
			want: domain.VerdictWrong,
			wantContain: []string{
				"btrfs", "ext4", btrfsUUID, singleUUID,
			},
		},
		{
			name:     "a different filesystem of the same type is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := singleExt4(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := singleExt4()
				o.FSUUID = otherUUID
				o.Members[0] = domain.AssignmentMember{KernelName: "sdd1", DevicePath: "/dev/sdd1", ByID: "ata-QEMU_HARDDISK_disk-e", Serial: "disk-e", SizeBytes: 16 * tiB}
				return o
			}(),
			want:        domain.VerdictWrong,
			wantContain: []string{otherUUID, singleUUID, "disk-e"},
		},
		{
			name:     "the same kernel name with a new uuid is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := singleExt4(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := singleExt4()
				// Nothing about the device changed; the filesystem was
				// reformatted, so only the uuid says so.
				o.FSUUID = otherUUID
				return o
			}(),
			want:        domain.VerdictWrong,
			wantContain: []string{otherUUID, singleUUID, "/dev/sdd1"},
		},
		{
			name:     "another subvolume of the approved filesystem is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.Dataset = "/backup"
				o.DatasetID = "258"
				return o
			}(),
			want:        domain.VerdictWrong,
			wantContain: []string{"/backup", "/imports", "258", "257"},
		},
		{
			name:     "another dataset of the approved pool is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := zfsDataset(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := zfsDataset()
				o.FSUUID = "777000111222333444"
				o.Dataset = "tank/scratch"
				o.DatasetID = "777000111222333444"
				o.MountSource = "tank/scratch"
				return o
			}(),
			want:        domain.VerdictWrong,
			wantContain: []string{"tank/scratch", "tank/media", "dataset"},
		},
		{
			name:     "a ZFS dataset under new device names is the same",
			approved: func() domain.ApprovedAssignment { a, _ := zfsDataset(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := zfsDataset()
				o.Members[0].KernelName = "sdb"
				o.Members[0].DevicePath = "/dev/sdb"
				o.Members[1].KernelName = "sda"
				o.Members[1].DevicePath = "/dev/sda"
				return o
			}(),
			want:        domain.VerdictSame,
			wantContain: []string{"tank/media", "sda is now sdb"},
		},
		{
			name:     "zfs where btrfs was approved is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.FSType = "zfs"
				return o
			}(),
			want:        domain.VerdictWrong,
			wantContain: []string{"zfs", "btrfs"},
		},
		{
			name:     "two devices with the same filesystem uuid are ambiguous",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.Clones = []string{"/dev/sdd1"}
				return o
			}(),
			want:        domain.VerdictAmbiguous,
			wantContain: []string{"/dev/sdd1", btrfsUUID, "copy"},
		},
		{
			name: "a missing pool member is degraded",
			approved: func() domain.ApprovedAssignment {
				a, _ := btrfsPair()
				a.Members = append(a.Members, domain.AssignmentMember{
					KernelName: "sdd1", DevicePath: "/dev/sdd1",
					ByID: "ata-WDC_WD80EFZZ_sn-c", Serial: "WD-WXA1A22B3C4F", SizeBytes: 8 * tiB,
				})
				return a
			}(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				return o
			}(),
			want:        domain.VerdictDegraded,
			wantContain: []string{"1 of its devices gone", "2 of 3 present", "WD-WXA1A22B3C4F"},
		},
		{
			name:     "a pool reporting its own device missing is degraded",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.PoolDegraded = true
				o.Members = append(o.Members, domain.AssignmentMember{KernelName: "missing", DevicePath: "missing (devid 3)", Absent: true})
				return o
			}(),
			want:        domain.VerdictDegraded,
			wantContain: []string{"one of its own devices missing"},
		},
		{
			name:        "the approved filesystem read-only is read-only",
			approved:    func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed:    func() domain.ObservedAssignment { _, o := btrfsPair(); o.ReadOnly = true; return o }(),
			want:        domain.VerdictReadOnly,
			wantContain: []string{"read-only", "/srv/imports", btrfsUUID},
		},
		{
			name:     "the directory on the filesystem above it is not-mounted",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				// The array never mounted: the directory is a plain folder on
				// the root filesystem now.
				o.FSType = "ext4"
				o.FSUUID = "11111111-2222-3333-4444-555555555555"
				o.MountPoint = "/"
				o.MountSource = "/dev/nvme0n1p3"
				o.PoolKind = "single"
				o.PoolName = ""
				o.PoolID = ""
				o.Dataset = ""
				o.DatasetID = ""
				o.OwnMount = false
				o.Members = []domain.AssignmentMember{{KernelName: "nvme0n1p3", DevicePath: "/dev/nvme0n1p3", Serial: "OSDISK", SizeBytes: 931 * tiB}}
				o.DirDevice = 66313
				o.DirInode = 393216
				return o
			}(),
			want:        domain.VerdictNotMounted,
			wantContain: []string{"/srv/imports", btrfsUUID},
		},
		{
			name: "a folder inside the approved filesystem is the same",
			approved: func() domain.ApprovedAssignment {
				a, _ := btrfsPair()
				a.DirPath = "/srv/imports/2026"
				a.MountPoint = "/srv/imports"
				return a
			}(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.DirPath = "/srv/imports/2026"
				o.MountPoint = "/srv/imports"
				o.OwnMount = false
				return o
			}(),
			want: domain.VerdictSame,
		},
		{
			name:     "a replaced disk in the same filesystem is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				// Btrfs still reports the same filesystem uuid: only the
				// device identity says the mirror was rebuilt onto a new disk.
				o.Members[1] = domain.AssignmentMember{KernelName: "sdc1", DevicePath: "/dev/sdc1", ByID: "ata-WDC_WD80EFZZ_sn-z", WWN: "0x50014ee2b5a0a009", Serial: serialSwap, SizeBytes: 8 * tiB}
				return o
			}(),
			want:        domain.VerdictWrong,
			wantContain: []string{serialSwap, serialB, "not a device of the approved btrfs pool"},
		},
		{
			name:     "a machine that could not be read answers nothing",
			approved: func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := btrfsPair()
				o.Problem = "btrfs is not installed"
				return o
			}(),
			want:        domain.VerdictAmbiguous,
			wantContain: []string{"could not be checked", "btrfs is not installed"},
		},
		{
			name:     "a device with no stable id is ambiguous",
			approved: func() domain.ApprovedAssignment { a, _ := singleExt4(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := singleExt4()
				o.Members = []domain.AssignmentMember{{KernelName: "sdd1", DevicePath: "/dev/sdd1", SizeBytes: 16 * tiB}}
				return o
			}(),
			want:        domain.VerdictAmbiguous,
			wantContain: []string{"/dev/sdd1", "no by-id name, WWN or serial"},
		},
		{
			name:        "a filesystem with no uuid is ambiguous",
			approved:    func() domain.ApprovedAssignment { a, _ := singleExt4(); return a }(),
			observed:    func() domain.ObservedAssignment { _, o := singleExt4(); o.FSUUID = ""; return o }(),
			want:        domain.VerdictAmbiguous,
			wantContain: []string{"no filesystem uuid"},
		},
		{
			name:     "the same device id at another capacity is wrong",
			approved: func() domain.ApprovedAssignment { a, _ := singleExt4(); return a }(),
			observed: func() domain.ObservedAssignment {
				_, o := singleExt4()
				o.Members[0].SizeBytes = 8 * tiB
				return o
			}(),
			want:        domain.VerdictWrong,
			wantContain: []string{"8.0 TiB", "16.0 TiB"},
		},
		{
			name:        "another directory with the same filesystem is wrong",
			approved:    func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed:    func() domain.ObservedAssignment { _, o := btrfsPair(); o.DirInode = 987654; return o }(),
			want:        domain.VerdictWrong,
			wantContain: []string{"inode 987654", "inode 1326448"},
		},
		{
			name:        "comparing two different directories answers nothing",
			approved:    func() domain.ApprovedAssignment { a, _ := btrfsPair(); return a }(),
			observed:    func() domain.ObservedAssignment { _, o := btrfsPair(); o.DirPath = "/srv/other"; return o }(),
			want:        domain.VerdictAmbiguous,
			wantContain: []string{"/srv/imports", "/srv/other"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.CompareAssignment(tc.approved, tc.observed)
			if got.Kind != tc.want {
				t.Fatalf("verdict = %q, want %q\nreason: %s", got.Kind, tc.want, got.Reason)
			}
			if got.Reason == "" {
				t.Fatal("verdict has no reason")
			}
			if got.Expected == "" || got.Observed == "" {
				t.Fatalf("verdict must summarize both sides, got expected %q observed %q", got.Expected, got.Observed)
			}
			for _, want := range tc.wantContain {
				if !strings.Contains(got.Reason, want) {
					t.Errorf("reason does not name %q:\n%s", want, got.Reason)
				}
			}
		})
	}
}

// TestCompareAssignmentIgnoresNames checks that no verdict rests on a kernel
// name, a serial, a pool label or a filesystem uuid alone.
func TestCompareAssignmentIgnoresNames(t *testing.T) {
	t.Run("kernel names alone do not make it the same", func(t *testing.T) {
		approved, _ := singleExt4()
		_, observed := singleExt4()
		// Same device path and kernel name, different filesystem: the name is
		// all they share.
		observed.FSUUID = otherUUID
		if got := domain.CompareAssignment(approved, observed); got.Kind != domain.VerdictWrong {
			t.Fatalf("verdict = %q, want wrong: %s", got.Kind, got.Reason)
		}
	})

	t.Run("a matching serial alone does not make it the same", func(t *testing.T) {
		approved, _ := btrfsPair()
		_, observed := btrfsPair()
		observed.FSUUID = otherUUID // same disks, reformatted filesystem
		if got := domain.CompareAssignment(approved, observed); got.Kind != domain.VerdictWrong {
			t.Fatalf("verdict = %q, want wrong: %s", got.Kind, got.Reason)
		}
	})

	t.Run("a matching filesystem uuid alone does not make it the same", func(t *testing.T) {
		approved, _ := btrfsPair()
		_, observed := btrfsPair()
		// The filesystem uuid matches and the mount is the same, but the
		// devices underneath are not the approved ones.
		observed.Members = observed.Members[:1]
		observed.Members[0] = domain.AssignmentMember{KernelName: "sdk1", DevicePath: "/dev/sdk1", ByID: "ata-OTHER_disk-k", Serial: "OTHER-SERIAL", SizeBytes: 8 * tiB}
		if got := domain.CompareAssignment(approved, observed); got.Kind != domain.VerdictWrong {
			t.Fatalf("verdict = %q, want wrong: %s", got.Kind, got.Reason)
		}
	})

	t.Run("a matching pool label alone does not make it the same", func(t *testing.T) {
		approved, _ := btrfsPair()
		_, observed := btrfsPair()
		observed.PoolName = approved.PoolName
		observed.FSUUID = otherUUID
		if got := domain.CompareAssignment(approved, observed); got.Kind != domain.VerdictWrong {
			t.Fatalf("verdict = %q, want wrong: %s", got.Kind, got.Reason)
		}
	})
}
