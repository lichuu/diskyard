package storage

import (
	"fmt"
	"strings"
	"testing"
)

const tb = int64(1000 * 1000 * 1000 * 1000)

func gdisk(name string, size int64, pools ...PoolRef) Disk {
	d := Disk{Name: name, Path: "/dev/" + name, SizeBytes: ptr(size), Model: "TEST-MODEL", Serial: "TEST-" + strings.ToUpper(name),
		ByID: "/dev/disk/by-id/ata-TEST-MODEL_TEST-" + strings.ToUpper(name), Pools: append([]PoolRef{}, pools...), PartTable: "gpt"}
	return d
}

// guideReport is a host with one pool of each kind and three blank disks:
// sdx (8 TB), sdy (8 TB) and sdz (2 TB, too small for most).
func guideReport() Report {
	tank := PoolRef{Kind: "zfs", Name: "tank"}
	single := PoolRef{Kind: "zfs", Name: "solo"}
	rz := PoolRef{Kind: "zfs", Name: "vault"}
	md0 := PoolRef{Kind: "mdadm", Name: "md0"}
	md1 := PoolRef{Kind: "mdadm", Name: "md1"}
	srv := PoolRef{Kind: "btrfs", Name: "srv"}
	sr := PoolRef{Kind: "snapraid", Name: "snapraid"}
	mfs := PoolRef{Kind: "mergerfs", Name: "/mnt/storage"}
	vg := PoolRef{Kind: "lvm", Name: "vg0"}
	return Report{
		Disks: []Disk{
			gdisk("sda", 8*tb, tank), gdisk("sdb", 8*tb, tank),
			gdisk("sdc", 4*tb, single),
			gdisk("sdd", 4*tb, rz), gdisk("sde", 4*tb, rz), gdisk("sdf", 4*tb, rz),
			gdisk("sdg", 4*tb, md0), gdisk("sdh", 4*tb, md0),
			gdisk("sdi", 4*tb, md1), gdisk("sdj", 4*tb, md1), gdisk("sdk", 4*tb, md1),
			gdisk("sdl", 4*tb, srv), gdisk("sdm", 4*tb, srv),
			gdisk("sdn", 6*tb, sr, mfs), gdisk("sdo", 6*tb, sr, mfs), gdisk("sdp", 8*tb, sr),
			gdisk("sdq", 4*tb, vg),
			gdisk("sdx", 8*tb), gdisk("sdy", 8*tb), gdisk("sdz", 2*tb),
		},
		Pools: []Pool{
			{Kind: "zfs", Name: "tank", State: "degraded", Layout: "mirror", Members: []Member{
				{Name: "ata-TEST-MODEL_TEST-SDA", Disk: "sda", Group: "mirror-0", Role: "data", State: "healthy"},
				{Name: "ata-TEST-MODEL_TEST-SDB", Disk: "sdb", Group: "mirror-0", Role: "data", State: "failed", ChecksumErrors: ptr(int64(40))},
			}},
			{Kind: "zfs", Name: "solo", State: "healthy", Layout: "disk", Members: []Member{
				{Name: "sdc", Disk: "sdc", Role: "data", State: "healthy"},
			}},
			{Kind: "zfs", Name: "vault", State: "degraded", Layout: "raidz1", Members: []Member{
				{Name: "sdd", Disk: "sdd", Group: "raidz1-0", Role: "data", State: "healthy"},
				{Name: "sde", Disk: "sde", Group: "raidz1-0", Role: "data", State: "healthy"},
				{Name: "9876543210123456789", Group: "raidz1-0", Role: "data", State: "missing"},
				{Name: "sdf", Disk: "sdf", Role: "cache", State: "healthy"},
			}},
			{Kind: "mdadm", Name: "md0", State: "degraded", Layout: "raid1", Members: []Member{
				{Name: "sdg1", Path: "/dev/sdg1", Disk: "sdg", Role: "data", State: "healthy"},
				{Name: "sdh1", Path: "/dev/sdh1", Disk: "sdh", Role: "data", State: "failed"},
			}},
			{Kind: "mdadm", Name: "md1", State: "degraded", Layout: "raid5", Mountpoint: "/srv/media", Members: []Member{
				{Name: "sdi", Path: "/dev/sdi", Disk: "sdi", Role: "data", State: "healthy"},
				{Name: "sdj", Path: "/dev/sdj", Disk: "sdj", Role: "data", State: "healthy"},
				{Name: "sdk", Path: "/dev/sdk", Disk: "sdk", Role: "data", State: "healthy"},
			}},
			{Kind: "btrfs", Name: "srv", State: "degraded", Profile: "raid1", Mountpoint: "/srv", Members: []Member{
				{Name: "sdl", Path: "/dev/sdl", Disk: "sdl", Devid: ptr(int64(1)), Role: "data", State: "healthy", ReadErrors: ptr(int64(12))},
				{Name: "devid 2", Devid: ptr(int64(2)), Role: "data", State: "missing"},
				{Name: "sdm", Path: "/dev/sdm", Disk: "sdm", Devid: ptr(int64(3)), Role: "data", State: "healthy"},
			}},
			{Kind: "snapraid", Name: "snapraid", State: "unknown", Members: []Member{
				{Name: "parity", Path: "/mnt/parity1/snapraid.parity", Disk: "sdp", Role: "parity", State: "unknown"},
				{Name: "d1", Path: "/mnt/disk1/", Disk: "sdn", Role: "data", State: "unknown"},
				{Name: "d2", Path: "/mnt/disk2/", Disk: "sdo", Role: "data", State: "unknown"},
			}},
			{Kind: "mergerfs", Name: "/mnt/storage", Mountpoint: "/mnt/storage", State: "unknown", Members: []Member{
				{Name: "/mnt/disk1", Disk: "sdn", Role: "branch", State: "unknown"},
				{Name: "/mnt/disk2", Disk: "sdo", Role: "branch", State: "unknown"},
			}},
			{Kind: "lvm", Name: "vg0", State: "healthy", Members: []Member{
				{Name: "sdq1", Path: "/dev/sdq1", Disk: "sdq", Role: "data", State: "healthy"},
			}},
		},
	}
}

func commands(g Guide) []string {
	var out []string
	for _, s := range g.Steps {
		switch {
		case s.Command != "":
			out = append(out, s.Command)
		case s.Line != "":
			out = append(out, s.File+": "+s.Line)
		}
	}
	return out
}

// TestGuideCommands holds every sequence diskyard writes out, command for
// command.
func TestGuideCommands(t *testing.T) {
	const x, y = "/dev/disk/by-id/ata-TEST-MODEL_TEST-SDX", "/dev/disk/by-id/ata-TEST-MODEL_TEST-SDY"
	cases := []struct {
		name string
		req  GuideRequest
		want []string
	}{
		{"zfs replace failed mirror member", GuideRequest{Action: "replace", Pool: "tank", Member: "ata-TEST-MODEL_TEST-SDB", Disks: []string{"sdx"}}, []string{
			"zpool replace tank ata-TEST-MODEL_TEST-SDB " + x,
			"zpool status tank",
		}},
		{"zfs replace healthy member, offline offered", GuideRequest{Action: "replace", Pool: "tank", Member: "ata-TEST-MODEL_TEST-SDA", Disks: []string{"sdx"}}, []string{
			"zpool offline tank ata-TEST-MODEL_TEST-SDA",
			"zpool replace tank ata-TEST-MODEL_TEST-SDA " + x,
			"zpool status tank",
		}},
		{"zfs replace missing raidz member by number", GuideRequest{Action: "replace", Kind: "zfs", Pool: "vault", Member: "9876543210123456789", Disks: []string{"sdx"}}, []string{
			"zpool replace vault 9876543210123456789 " + x,
			"zpool status vault",
		}},
		{"zfs add mirror", GuideRequest{Action: "add", Pool: "tank", Disks: []string{"sdx", "sdy"}}, []string{
			"zpool add -n tank mirror " + x + " " + y,
			"zpool add tank mirror " + x + " " + y,
			"zpool list -v tank",
		}},
		{"zfs attach to single disk", GuideRequest{Action: "add", Pool: "solo", Disks: []string{"sdx"}}, []string{
			"zpool attach solo sdc " + x,
			"zpool status solo",
		}},
		{"zfs raidz expansion", GuideRequest{Action: "add", Pool: "vault", Disks: []string{"sdx"}}, []string{
			"zpool get feature@raidz_expansion vault",
			"zpool attach vault raidz1-0 " + x,
			"zpool status vault",
		}},
		{"mdadm replace failed partition member", GuideRequest{Action: "replace", Pool: "md0", Member: "sdh1", Disks: []string{"sdx"}}, []string{
			"mdadm --manage /dev/md0 --remove /dev/sdh1",
			"sgdisk --replicate=/dev/sdx /dev/sdg",
			"sgdisk -G /dev/sdx",
			"mdadm --manage /dev/md0 --add /dev/sdx1",
			"cat /proc/mdstat",
		}},
		{"mdadm hot replace of a healthy member", GuideRequest{Action: "replace", Pool: "md1", Member: "sdj", Disks: []string{"sdx"}}, []string{
			"mdadm --manage /dev/md1 --add /dev/sdx",
			"mdadm --manage /dev/md1 --replace /dev/sdj --with /dev/sdx",
			"cat /proc/mdstat",
			"mdadm --manage /dev/md1 --remove /dev/sdj",
		}},
		{"mdadm grow raid1", GuideRequest{Action: "add", Pool: "md0", Disks: []string{"sdx"}}, nil}, // md0 has a failed member
		{"mdadm grow raid5", GuideRequest{Action: "add", Pool: "md1", Disks: []string{"sdx"}}, []string{
			"mdadm --manage /dev/md1 --add /dev/sdx",
			"mdadm --grow /dev/md1 --raid-devices=4",
			"cat /proc/mdstat",
			"resize2fs /dev/md1",
			"xfs_growfs /srv/media",
		}},
		{"btrfs replace missing device", GuideRequest{Action: "replace", Pool: "srv", Member: "devid 2", Disks: []string{"sdx"}}, []string{
			"mount -o degraded /dev/sdl /srv",
			"btrfs replace start 2 " + x + " /srv",
			"btrfs replace status /srv",
			"btrfs balance start -dconvert=raid1,soft -mconvert=raid1,soft /srv",
			"btrfs filesystem resize 2:max /srv",
		}},
		{"btrfs replace failing device", GuideRequest{Action: "replace", Pool: "srv", Member: "sdl", Disks: []string{"sdx"}}, []string{
			"btrfs replace start -r /dev/sdl " + x + " /srv",
			"btrfs replace status /srv",
			"btrfs filesystem resize 1:max /srv",
		}},
		{"snapraid recover data disk", GuideRequest{Action: "replace", Pool: "snapraid", Member: "d2", Disks: []string{"sdx"}}, []string{
			"/etc/snapraid.conf: data d2 /mnt/disk2/",
			"snapraid -d d2 -l fix.log fix",
			"snapraid -d d2 -a check",
			"snapraid sync",
		}},
		{"snapraid recover parity disk", GuideRequest{Action: "replace", Pool: "snapraid", Member: "parity", Disks: []string{"sdx"}}, []string{
			"/etc/snapraid.conf: parity /mnt/parity1/snapraid.parity",
			"snapraid -d parity -l fix.log fix",
			"snapraid sync",
		}},
		{"snapraid add data disk", GuideRequest{Action: "add", Pool: "snapraid", Disks: []string{"sdx"}}, []string{
			"/etc/snapraid.conf: data d3 /mnt/d3/",
			"snapraid sync",
		}},
		{"mergerfs add branch", GuideRequest{Action: "add", Pool: "/mnt/storage", Disks: []string{"sdx"}}, []string{
			"/etc/fstab: /mnt/disk1:/mnt/disk2:/mnt/disk3",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, err := BuildGuide(guideReport(), c.req)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == nil {
				if g.Supported {
					t.Errorf("supported: %v", commands(g))
				}
				return
			}
			if !g.Supported || g.Summary == "" || len(g.Docs) == 0 {
				t.Errorf("guide %+v", g)
			}
			if got := commands(g); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			// Every step that destroys something says so before its command.
			for _, s := range g.Steps {
				destroys := strings.Contains(s.Command, "replace ") && !strings.Contains(s.Command, "status") ||
					strings.HasPrefix(s.Command, "zpool add tank") || strings.HasPrefix(s.Command, "zpool attach") ||
					strings.HasPrefix(s.Command, "sgdisk --replicate") || strings.HasPrefix(s.Command, "btrfs device add")
				if destroys && s.Warning == "" && !strings.Contains(s.Command, "--replace") {
					t.Errorf("%q has no warning", s.Command)
				}
			}
		})
	}
}

func TestGuideUnsupported(t *testing.T) {
	r := guideReport()
	// md0 with whole-disk members on a dos table, and with no partition
	// table known.
	cases := []struct {
		name string
		req  GuideRequest
		says string
	}{
		{"lvm", GuideRequest{Action: "replace", Pool: "vg0", Member: "sdq1", Disks: []string{"sdx"}}, "lvmraid(7)"},
		{"lvm add", GuideRequest{Action: "add", Pool: "vg0", Disks: []string{"sdx"}}, "LVM"},
		{"lvm before a disk is picked", GuideRequest{Action: "replace", Pool: "vg0", Member: "sdq1"}, "lvmraid(7)"},
		{"mergerfs before a disk is picked", GuideRequest{Action: "replace", Pool: "/mnt/storage", Member: "/mnt/disk1"}, "SnapRAID"},
		{"mergerfs replace with snapraid", GuideRequest{Action: "replace", Pool: "/mnt/storage", Member: "/mnt/disk2", Disks: []string{"sdx"}}, "SnapRAID"},
		{"zfs cache device", GuideRequest{Action: "replace", Pool: "vault", Member: "sdf", Disks: []string{"sdx"}}, "cache"},
		{"mdadm add with a failed member", GuideRequest{Action: "add", Pool: "md0", Disks: []string{"sdx"}}, "replace that first"},
		{"btrfs add with a missing device", GuideRequest{Action: "add", Pool: "srv", Disks: []string{"sdx"}}, "replace that first"},
	}
	for _, c := range cases {
		g, err := BuildGuide(r, c.req)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if g.Supported || len(g.Steps) != 0 || !strings.Contains(g.Summary+strings.Join(g.Docs, " "), c.says) {
			t.Errorf("%s: %+v", c.name, g)
		}
	}
}

func TestGuideNoRedundancyLeft(t *testing.T) {
	r := guideReport()
	r.Pools[1].Members[0].State = "failed"
	g, err := BuildGuide(r, GuideRequest{Action: "replace", Pool: "solo", Member: "sdc", Disks: []string{"sdx"}})
	if err != nil || g.Supported || !strings.Contains(g.Summary, "backup") {
		t.Errorf("%+v %v", g, err)
	}
	r = guideReport()
	r.Pools[5].Profile = "single"
	g, err = BuildGuide(r, GuideRequest{Action: "replace", Pool: "srv", Member: "devid 2", Disks: []string{"sdx"}})
	if err != nil || g.Supported || !strings.Contains(g.Summary, "one copy") {
		t.Errorf("%+v %v", g, err)
	}
	r = guideReport()
	r.Pools[3].Layout = "raid0"
	g, err = BuildGuide(r, GuideRequest{Action: "replace", Pool: "md0", Member: "sdh1", Disks: []string{"sdx"}})
	if err != nil || g.Supported {
		t.Errorf("%+v %v", g, err)
	}
}

func TestGuidePartitionTables(t *testing.T) {
	r := guideReport()
	r.Disks[6].PartTable = "dos"
	g, err := BuildGuide(r, GuideRequest{Action: "replace", Pool: "md0", Member: "sdh1", Disks: []string{"sdx"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := commands(g); got[1] != "sfdisk -d /dev/sdg | sfdisk /dev/sdx" || got[2] != "mdadm --manage /dev/md0 --add /dev/sdx1" {
		t.Errorf("%q", got)
	}
	r.Disks[6].PartTable = ""
	g, _ = BuildGuide(r, GuideRequest{Action: "replace", Pool: "md0", Member: "sdh1", Disks: []string{"sdx"}})
	if got := commands(g); len(got) != 3 || !strings.Contains(g.Steps[2].Text, "cannot tell its partition table") {
		t.Errorf("%q %+v", got, g.Steps)
	}
	// NVMe partitions take a p.
	r = guideReport()
	r.Disks = append(r.Disks, Disk{Name: "nvme1n1", Path: "/dev/nvme1n1", SizeBytes: ptr(8 * tb), Pools: []PoolRef{}})
	g, err = BuildGuide(r, GuideRequest{Action: "replace", Pool: "md0", Member: "sdh1", Disks: []string{"nvme1n1"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := commands(g); got[3] != "mdadm --manage /dev/md0 --add /dev/nvme1n1p1" {
		t.Errorf("%q", got)
	}
}

func TestGuideMissingMDSlot(t *testing.T) {
	r := guideReport()
	r.Pools[3].Members[1] = Member{Name: "missing", Role: "data", State: "missing"}
	g, err := BuildGuide(r, GuideRequest{Action: "replace", Pool: "md0", Member: "missing", Disks: []string{"sdx"}})
	if err != nil {
		t.Fatal(err)
	}
	want := "mdadm --manage /dev/md0 --remove detached\nsgdisk --replicate=/dev/sdx /dev/sdg\nsgdisk -G /dev/sdx\nmdadm --manage /dev/md0 --add /dev/sdx1\ncat /proc/mdstat"
	if got := strings.Join(commands(g), "\n"); got != want {
		t.Errorf("%s", got)
	}
}

// A disk that carries members of several arrays: the one sequence covers
// every array, since the new disk is no longer blank once it is partitioned.
func TestGuideMDSiblings(t *testing.T) {
	boot := func(r *Report, old Member) {
		ref := PoolRef{Kind: "mdadm", Name: "md9"}
		r.Disks[6].Pools = append(r.Disks[6].Pools, ref)
		r.Disks[7].Pools = append(r.Disks[7].Pools, ref)
		members := []Member{{Name: "sdg2", Path: "/dev/sdg2", Disk: "sdg", Role: "data", State: "healthy"}}
		if old.Name != "" {
			members = append(members, old)
		}
		r.Pools = append(r.Pools, Pool{Kind: "mdadm", Name: "md9", State: "healthy", Layout: "raid1", Members: members})
	}
	head := "mdadm --manage /dev/md0 --remove /dev/sdh1\nsgdisk --replicate=/dev/sdx /dev/sdg\nsgdisk -G /dev/sdx\nmdadm --manage /dev/md0 --add /dev/sdx1\n"
	for _, c := range []struct {
		name string
		old  Member
		want string
	}{
		{"the other array's member still works", Member{Name: "sdh2", Path: "/dev/sdh2", Disk: "sdh", Role: "data", State: "healthy"},
			head + "mdadm --manage /dev/md9 --add /dev/sdx2\nmdadm --manage /dev/md9 --replace /dev/sdh2 --with /dev/sdx2\ncat /proc/mdstat\nmdadm --manage /dev/md9 --remove /dev/sdh2"},
		{"the other array's member failed too", Member{Name: "sdh2", Path: "/dev/sdh2", Disk: "sdh", Role: "data", State: "failed"},
			head + "mdadm --manage /dev/md9 --remove /dev/sdh2\nmdadm --manage /dev/md9 --add /dev/sdx2\ncat /proc/mdstat"},
		{"the other array's member is gone", Member{Name: "missing", Role: "data", State: "missing"},
			head + "mdadm --manage /dev/md9 --add /dev/sdx2\ncat /proc/mdstat"},
	} {
		r := guideReport()
		boot(&r, c.old)
		g, err := BuildGuide(r, GuideRequest{Action: "replace", Pool: "md0", Member: "sdh1", Disks: []string{"sdx"}})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := strings.Join(commands(g), "\n"); got != c.want {
			t.Errorf("%s:\n%s", c.name, got)
		}
	}
	// An array with no second copy on the same disks gets no command.
	r := guideReport()
	boot(&r, Member{Name: "sdh2", Path: "/dev/sdh2", Disk: "sdh", Role: "data", State: "healthy"})
	r.Pools[len(r.Pools)-1].Layout = "raid0"
	g, err := BuildGuide(r, GuideRequest{Action: "replace", Pool: "md0", Member: "sdh1", Disks: []string{"sdx"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(commands(g), "\n"); strings.Contains(got, "md9") || !strings.Contains(fmt.Sprint(g.Steps), "keeps no second copy") {
		t.Errorf("%s\n%+v", got, g.Steps)
	}
	// Whole-disk members share their disks with no other array.
	g, err = BuildGuide(guideReport(), GuideRequest{Action: "replace", Pool: "md1", Member: "sdj", Disks: []string{"sdx"}})
	if err != nil || strings.Contains(strings.Join(commands(g), "\n"), "md0") {
		t.Errorf("%v %q", err, commands(g))
	}
}

// Refusals: no pool, no member, a disk that is not offered, a disk that
// is too small, a value that fails its pattern.
func TestGuideRefuses(t *testing.T) {
	r := guideReport()
	cases := []struct {
		req  GuideRequest
		says string
	}{
		{GuideRequest{Action: "replace", Pool: "nope", Member: "x", Disks: []string{"sdx"}}, "no pool called nope"},
		{GuideRequest{Action: "replace", Pool: "tank", Member: "sdq", Disks: []string{"sdx"}}, "Pool tank has no member called sdq"},
		{GuideRequest{Action: "replace", Pool: "tank", Member: "ata-TEST-MODEL_TEST-SDB", Disks: []string{"sda"}}, "in ZFS pool tank"},
		{GuideRequest{Action: "replace", Pool: "tank", Member: "ata-TEST-MODEL_TEST-SDB", Disks: []string{"sdz"}}, "smaller than the disk it replaces (8.0 TB)"},
		{GuideRequest{Action: "replace", Pool: "tank", Member: "ata-TEST-MODEL_TEST-SDB", Disks: []string{"sdw"}}, "no disk sdw"},
		{GuideRequest{Action: "replace", Pool: "tank", Member: "ata-TEST-MODEL_TEST-SDB", Disks: []string{"sdx", "sdy"}}, "one new disk"},
		{GuideRequest{Action: "add", Pool: "tank", Disks: []string{"sdx"}}, "two disks"},
		{GuideRequest{Action: "add", Pool: "tank", Disks: []string{"sdx", "sdx"}}, "given twice"},
		{GuideRequest{Action: "remove", Pool: "tank"}, "not replace or add"},
	}
	for _, c := range cases {
		_, err := BuildGuide(r, c.req)
		if err == nil || !IsGuideError(err) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%+v: %v", c.req, err)
		}
	}
	// Hostile values from the report never reach a command.
	hostile := []func(*Report){
		func(r *Report) { r.Pools[0].Members[1].Name = "sdb; reboot" },
		func(r *Report) { r.Pools[0].Name = "tank$(id)" },
		func(r *Report) { r.Disks[17].ByID, r.Disks[17].Path = "/dev/disk/by-id/a b", "/dev/sd x" },
		func(r *Report) { r.Pools[5].Mountpoint = "/srv/a b" },
		func(r *Report) { r.Pools[3].Name = "md0 --zero-superblock" },
	}
	reqs := []GuideRequest{
		{Action: "replace", Pool: "tank", Member: "sdb; reboot", Disks: []string{"sdx"}},
		{Action: "replace", Pool: "tank$(id)", Member: "ata-TEST-MODEL_TEST-SDB", Disks: []string{"sdx"}},
		{Action: "replace", Pool: "tank", Member: "ata-TEST-MODEL_TEST-SDB", Disks: []string{"sdx"}},
		{Action: "replace", Pool: "srv", Member: "devid 2", Disks: []string{"sdx"}},
		{Action: "replace", Pool: "md0 --zero-superblock", Member: "sdh1", Disks: []string{"sdx"}},
	}
	for i, h := range hostile {
		r := guideReport()
		h(&r)
		if g, err := BuildGuide(r, reqs[i]); err == nil {
			t.Errorf("%d: built %v", i, commands(g))
		}
	}
}

func TestCandidates(t *testing.T) {
	r := guideReport()
	r.Disks[18].Holds = "partition sdy1 (mounted at /backup)"
	cs, err := Candidates(r, "zfs", "tank", "ata-TEST-MODEL_TEST-SDB")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range cs {
		if c.Offered {
			got[c.Name] = "offered"
		} else {
			got[c.Name] = c.Reason
		}
	}
	if got["sdx"] != "offered" || got["sdy"] != "holds partition sdy1 (mounted at /backup)" || got["sdz"] != "smaller than the disk it replaces (8.0 TB)" || got["sda"] != "in ZFS pool tank" {
		t.Errorf("%v", got)
	}
	// A missing member has no disk: the smallest disk of its vdev sets the
	// size.
	cs, _ = Candidates(r, "zfs", "vault", "9876543210123456789")
	for _, c := range cs {
		if c.Name == "sdz" && c.Reason != "smaller than the disk it replaces (4.0 TB)" {
			t.Errorf("%+v", c)
		}
	}
}

// ReplaceNeeded is what puts "How to replace this disk" on a member.
func TestReplaceNeeded(t *testing.T) {
	r := guideReport()
	for _, c := range []struct {
		pool, member int
		want         bool
	}{{0, 0, false}, {0, 1, true}, {2, 2, true}, {5, 0, true}, {5, 2, false}} {
		p := r.Pools[c.pool]
		if got := ReplaceNeeded(r, p, p.Members[c.member]); got != c.want {
			t.Errorf("%s %s: %v", p.Name, p.Members[c.member].Name, got)
		}
	}
	r.Disks[0].Health = &Health{Status: "failing"}
	if !ReplaceNeeded(r, r.Pools[0], r.Pools[0].Members[0]) {
		t.Error("a member on a failing disk")
	}
}
