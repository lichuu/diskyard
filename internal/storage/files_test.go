package storage

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func mdPools(t *testing.T, file string) []Pool {
	t.Helper()
	pools, src := probeMD(MapFS{Files: map[string]string{mdstatPath: fixture(t, file)}}, nil)
	if !src.Available || src.Error != "" {
		t.Fatalf("source = %+v", src)
	}
	return pools
}

func mdMembers(ms []Member) []string {
	var out []string
	for _, m := range ms {
		out = append(out, fmt.Sprintf("%s %s %s %s", m.Name, m.Path, m.Role, m.State))
	}
	return out
}

func TestMDRaid1Healthy(t *testing.T) {
	pools := mdPools(t, "mdstat_raid1.txt")
	if len(pools) != 1 {
		t.Fatalf("%d pools", len(pools))
	}
	p := pools[0]
	if p.Name != "md0" || p.Kind != "mdadm" || p.State != "healthy" || *p.SizeBytes != 976630464*1024 || p.LastCheck != nil {
		t.Errorf("pool = %+v", p)
	}
	if p.Summary != "Healthy: all 2 members are in sync." || len(p.problems) != 0 {
		t.Errorf("summary %q problems %q", p.Summary, p.problems)
	}
	if got := mdMembers(p.Members); !slices.Equal(got, []string{"sdb1 /dev/sdb1 data healthy", "sda1 /dev/sda1 data healthy"}) {
		t.Errorf("members = %q", got)
	}
	if p.Members[0].ReadErrors != nil {
		t.Error("mdstat has no error counts; they must be null")
	}
}

func TestMDRaid5Rebuilding(t *testing.T) {
	p := mdPools(t, "mdstat_raid5_rebuild.txt")[0]
	if p.State != "degraded" {
		t.Errorf("state = %q", p.State)
	}
	want := []string{"sdf1 /dev/sdf1 data rebuilding", "sde1 /dev/sde1 data healthy", "sdd1 /dev/sdd1 data healthy", "sdc1 /dev/sdc1 data healthy"}
	if got := mdMembers(p.Members); !slices.Equal(got, want) {
		t.Errorf("members = %q", got)
	}
	c := p.LastCheck
	if c == nil || c.Kind != "rebuild" || !c.InProgress || *c.PercentDone != 28.3 || c.FinishedAt != nil || c.Errors != nil {
		t.Errorf("lastCheck = %+v", c)
	}
	if p.Summary != "Degraded and rebuilding (28.3% done); leave it running and do not remove any disk." {
		t.Errorf("summary = %q", p.Summary)
	}
	if !slices.Equal(p.problems, []string{"mdadm array md1 is degraded and rebuilding (28.3% done); leave it running and do not remove any disk."}) {
		t.Errorf("problems = %q", p.problems)
	}
}

func TestMDRaid5Degraded(t *testing.T) {
	p := mdPools(t, "mdstat_raid5_degraded.txt")[0]
	if p.State != "degraded" || p.LastCheck != nil {
		t.Errorf("pool = %+v", p)
	}
	if p.Members[0].State != "failed" {
		t.Errorf("members = %q", mdMembers(p.Members))
	}
	if !slices.Equal(p.problems, []string{"mdadm array md1 is degraded: 1 of 4 members is missing; add a replacement disk to the array."}) {
		t.Errorf("problems = %q", p.problems)
	}
}

func TestMDInactive(t *testing.T) {
	p := mdPools(t, "mdstat_inactive.txt")[0]
	if p.Name != "md127" || p.State != "failed" || p.SizeBytes != nil {
		t.Errorf("pool = %+v", p)
	}
	if got := mdMembers(p.Members); !slices.Equal(got, []string{"sdh1 /dev/sdh1 data unknown", "sdg1 /dev/sdg1 data unknown"}) {
		t.Errorf("members = %q", got)
	}
	if len(p.problems) != 1 || !strings.Contains(p.problems[0], "md127 is inactive") {
		t.Errorf("problems = %q", p.problems)
	}
}

func TestMDCheckRaid0AndPending(t *testing.T) {
	pools := mdPools(t, "mdstat_check.txt")
	if len(pools) != 3 {
		t.Fatalf("%d pools", len(pools))
	}
	md0, md2, md3 := pools[0], pools[1], pools[2]
	if md0.State != "healthy" || md0.LastCheck == nil || md0.LastCheck.Kind != "check" || *md0.LastCheck.PercentDone != 47.5 {
		t.Errorf("md0 = %+v %+v", md0, md0.LastCheck)
	}
	if md0.Summary != "Healthy: all 2 members are in sync; a check is running (47.5% done)." {
		t.Errorf("md0 summary = %q", md0.Summary)
	}
	if md2.State != "healthy" || !strings.Contains(md2.Summary, "no redundancy (raid0)") || len(md2.Members) != 2 {
		t.Errorf("md2 = %+v", md2)
	}
	if md3.State != "healthy" || md3.LastCheck == nil || md3.LastCheck.Kind != "sync" || md3.LastCheck.PercentDone != nil || !md3.LastCheck.InProgress {
		t.Errorf("md3 = %+v %+v", md3, md3.LastCheck)
	}
	for _, p := range pools {
		if len(p.problems) != 0 {
			t.Errorf("%s problems = %q", p.Name, p.problems)
		}
	}
}

func TestMDInline(t *testing.T) {
	// RAID6 that lost three members, RAID1 with a failed member already
	// replaced by a spare, RAID0 with a failed member.
	text := "Personalities : [raid6] [raid1] [raid0]\n" +
		"md5 : active raid6 sda[0] sdb[1] sdc[2](F) sdd[3](F) sde[4](F) sdf[5]\n" +
		"      1000 blocks super 1.2 level 6, 512k chunk, algorithm 2 [6/3] [UU___U]\n\n" +
		"md6 : active raid1 sdg[2] sdh[1] sdi[0](F) sdj[3](S)\n" +
		"      1000 blocks super 1.2 [2/2] [UU]\n\n" +
		"md7 : active raid0 sdk[0] sdl[1](F)\n" +
		"      1000 blocks super 1.2 512k chunks\n\n" +
		"unused devices: <none>\n"
	pools, _ := probeMD(MapFS{Files: map[string]string{mdstatPath: text}}, []mountEntry{{"/dev/md6", "/srv/six", "ext4"}})
	if len(pools) != 3 {
		t.Fatalf("%d pools", len(pools))
	}
	if pools[0].State != "failed" || !strings.Contains(pools[0].Summary, "3 of 6 members are missing, more than raid6 can lose") {
		t.Errorf("md5 = %q %q", pools[0].State, pools[0].Summary)
	}
	md6 := pools[1]
	if md6.State != "healthy" || md6.Mountpoint != "/srv/six" || len(md6.problems) != 1 || !strings.Contains(md6.problems[0], "failed member sdi") {
		t.Errorf("md6 = %+v", md6)
	}
	if got := mdMembers(md6.Members); got[3] != "sdj /dev/sdj spare spare" {
		t.Errorf("md6 members = %q", got)
	}
	if pools[2].State != "failed" {
		t.Errorf("md7 = %+v", pools[2])
	}
}

func TestMDMissingFile(t *testing.T) {
	pools, src := probeMD(MapFS{}, nil)
	if len(pools) != 0 || pools == nil || src.Available || src.Error != "" {
		t.Errorf("pools %v source %+v", pools, src)
	}
}

func TestSnapraid(t *testing.T) {
	pools, src := probeSnapraid(MapFS{Files: map[string]string{snapraidConf: fixture(t, "snapraid.conf")}})
	if !src.Available || src.Error != "" || len(pools) != 1 {
		t.Fatalf("pools %v source %+v", pools, src)
	}
	p := pools[0]
	if p.Kind != "snapraid" || p.State != "unknown" || !strings.Contains(p.Summary, "only reads the SnapRAID configuration") || p.LastCheck != nil {
		t.Errorf("pool = %+v", p)
	}
	want := []string{
		"parity /mnt/parity1/snapraid.parity parity unknown",
		"2-parity /mnt/parity2/snapraid.2-parity parity unknown",
		"d1 /mnt/disk1/ data unknown",
		"d2 /mnt/disk2/ data unknown",
		"d3 /mnt/disk3/ data unknown",
	}
	if got := mdMembers(p.Members); !slices.Equal(got, want) {
		t.Errorf("members:\n%s", strings.Join(got, "\n"))
	}
	if len(p.problems) != 0 {
		t.Errorf("problems = %q", p.problems)
	}

	m, _ := parseSnapraidConf("3-parity /p3/a,/p4/b\nz-parity /pz\n6-parity /p6\n7-parity /p7\ndisk old /mnt/old\ndata\ndata onlyname\nparity\n  # indented comment\ndata d9 /mnt/with space/\n")
	got := mdMembers(m)
	wantM := []string{
		"3-parity /p3/a,/p4/b parity unknown",
		"z-parity /pz parity unknown",
		"6-parity /p6 parity unknown",
		"old /mnt/old data unknown",
		"d9 /mnt/with space/ data unknown",
	}
	if !slices.Equal(got, wantM) {
		t.Errorf("odd config:\n%s", strings.Join(got, "\n"))
	}

	pools, src = probeSnapraid(MapFS{})
	if len(pools) != 0 || src.Available {
		t.Errorf("no config: pools %v source %+v", pools, src)
	}
}

func TestMergerfs(t *testing.T) {
	mounts := parseMounts(fixture(t, "mounts.txt"))
	pools, src := probeMergerfs(mounts, nil)
	if !src.Available || src.Error != "" || len(pools) != 2 {
		t.Fatalf("pools %v source %+v", pools, src)
	}
	a, b := pools[0], pools[1]
	if a.Name != "/mnt/storage" || a.Mountpoint != "/mnt/storage" || a.State != "unknown" || a.SizeBytes != nil {
		t.Errorf("first = %+v", a)
	}
	if got := mdMembers(a.Members); !slices.Equal(got, []string{"disk1  branch unknown", "disk2  branch unknown"}) {
		t.Errorf("first branches = %q", got)
	}
	if b.Mountpoint != "/mnt/fast pool" {
		t.Errorf("second mountpoint = %q", b.Mountpoint)
	}
	if got := mdMembers(b.Members); !slices.Equal(got, []string{"/mnt/ssd*  branch unknown", "/mnt/old disk  branch unknown"}) {
		t.Errorf("second branches = %q", got)
	}

	pools, src = probeMergerfs(parseMounts("proc /proc proc rw 0 0\n"), nil)
	if len(pools) != 0 || src.Available {
		t.Errorf("no mergerfs: %v %+v", pools, src)
	}
}

func TestUnescapeMount(t *testing.T) {
	for in, want := range map[string]string{
		`/a\040b`: "/a b", `/a\134b`: `/a\b`, `/a\011`: "/a\t", `/a\04`: `/a\04`, `\`: `\`, `/a\999`: `/a\999`, `/plain`: "/plain",
	} {
		if got := unescapeMount(in); got != want {
			t.Errorf("unescapeMount(%q) = %q, want %q", in, got, want)
		}
	}
}
