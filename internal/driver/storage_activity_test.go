package driver

import (
	"context"
	"testing"

	"diskyard/internal/domain"
)

func pctOf(a *domain.PoolActivity) float64 {
	if a == nil || a.Percent == nil {
		return -1
	}
	return *a.Percent
}

func TestZpoolActivity(t *testing.T) {
	t.Parallel()
	scrub := `  pool: tank
 state: ONLINE
  scan: scrub in progress since Sun Jul 25 16:07:49 2021
	1.11G scanned at 568M/s, 1.02G issued at 522M/s, 2.20G total
	0B repaired, 46.36% done, 00:00:02 to go
config:
`
	a := zpoolActivity(scrub)
	if a == nil || a.What != "scrub" || pctOf(a) != 46.4 || a.ETA != "2s" || a.Detail != "1.02G of 2.20G checked" {
		t.Fatalf("scrub: %+v", a)
	}
	resilver := `  scan: resilver in progress since Fri Dec 11 10:00:00 2026
	3.11T scanned at 177M/s, 1.02T issued at 58.1M/s, 3.28T total
	1.01T resilvered, 31.06% done, 1 days 02:03:04 to go
`
	if a := zpoolActivity(resilver); a == nil || a.What != "resilver" || pctOf(a) != 31.1 || a.ETA != "1d 2h" {
		t.Fatalf("resilver: %+v", a)
	}
	// The forms of cmd/zpool/zpool_main.c since OpenZFS 0.8.
	for _, c := range []struct{ out, what, eta, detail string }{
		// 2.2 and later
		{"  scan: scrub in progress since Sun Jul 25 16:07:49 2021\n\t1.11T / 2.20T scanned at 568M/s, 1.02T / 2.20T issued at 522M/s\n\t0B repaired, 46.36% done, 00:39:27 to go\n", "scrub", "39m", "1.02T of 2.20T checked"},
		{"  scan: scrub in progress since Sun Jul 25 16:07:49 2021\n\t1.11G / 2.20T scanned, 0B / 2.20T issued\n\t0B repaired, 0.00% done, no estimated completion time\n", "scrub", "", "0B of 2.20T checked"},
		// A sequential resilver names the vdev, behind the last scrub.
		{"  scan: scrub repaired 0B in 00:00:01 with 0 errors on Sun Jul 25 16:07:50 2021\n  scan: resilver (mirror-0) in progress since Mon Jul 26 10:00:00 2021\n\t1.11G / 2.20G scanned at 568M/s, 1.02G / 2.20G issued at 522M/s\n\t1.02G resilvered, 46.36% done, 00:00:02 to go\n", "resilver", "2s", "1.02G of 2.20G checked"},
		{"  scan: resilver (draid1:4d:6c:0s-0) in progress since Mon Jul 26 10:00:00 2021\n\t1.11G scanned at 568M/s, 1.02G issued 522M/s, 2.20G total\n\t1.02G resilvered, 46.36% done, 00:00:02 to go\n", "resilver", "2s", "1.02G of 2.20G checked"},
		// 0.7
		{"  scan: scrub in progress since Sun Jul 25 16:07:49 2021\n\t1.02T scanned out of 2.20T at 522M/s, 0h39m to go\n\t0B repaired, 46.36% done\n", "scrub", "", "1.02T of 2.20T checked"},
	} {
		a := zpoolActivity(c.out)
		if a == nil || a.What != c.what || a.Percent == nil || a.ETA != c.eta || a.Detail != c.detail {
			t.Errorf("%q: %+v", c.out, a)
		}
	}
	for _, idle := range []string{
		"  scan: scrub repaired 0B in 00:00:01 with 0 errors on Sun Jul 25 16:07:50 2021\n",
		"  scan: scrub paused since Sun Jul 25 16:07:49 2021\n",
		"  scan: none requested\n",
	} {
		if a := zpoolActivity(idle); a != nil {
			t.Fatalf("%q: %+v", idle, a)
		}
	}
}

func TestMDActivity(t *testing.T) {
	t.Parallel()
	files := map[string]string{"sync_action": "resync\n", "sync_completed": "262144 / 1048576\n", "sync_speed": "1024\n"}
	read := func(f string) string { return files[f] }
	a := mdActivity(read)
	// 786432 sectors left at 1 MiB/s: 384 s.
	if a == nil || a.What != "resync" || pctOf(a) != 25 || a.ETA != "6m" {
		t.Fatalf("resync: %+v", a)
	}
	files["sync_action"] = "recover\n"
	if a := mdActivity(read); a == nil || a.What != "recovery" {
		t.Fatalf("recovery: %+v", a)
	}
	files["sync_completed"] = "delayed\n"
	if a := mdActivity(read); a == nil || a.Percent != nil || a.Detail == "" {
		t.Fatalf("delayed: %+v", a)
	}
	files["sync_action"] = "idle\n"
	if a := mdActivity(read); a != nil {
		t.Fatalf("idle: %+v", a)
	}
}

func TestBtrfsActivity(t *testing.T) {
	t.Parallel()
	scrub := `UUID:             2ac6a1d9-2b3d-4a2c-9f2e-6c3c1f0e9d11
Scrub started:    Thu Dec 10 10:00:00 2026
Status:           running
Duration:         0:00:12
Time left:        0:01:40
ETA:              Thu Dec 10 10:01:52 2026
Total to scrub:   10.00GiB
Bytes scrubbed:   1.20GiB  (12.00%)
Rate:             100.00MiB/s
Error summary:    no errors found
`
	if a := btrfsScrubActivity(scrub); a == nil || pctOf(a) != 12 || a.ETA != "1m" || a.Detail != "1.20GiB of 10.00GiB checked" {
		t.Fatalf("scrub: %+v", a)
	}
	old := "scrub status for 2ac6a1d9\n\tscrub started at Thu Dec 10 10:00:00 2026 and running for 00:00:12\n\ttotal bytes scrubbed: 1.20GiB with 0 errors\n"
	if a := btrfsScrubActivity(old); a == nil || a.What != "scrub" {
		t.Fatalf("old btrfs-progs: %+v", a)
	}
	if a := btrfsScrubActivity("Status:           finished\nDuration: 0:00:12\n"); a != nil {
		t.Fatalf("finished: %+v", a)
	}
	bal := "Balance on '/srv/btr' is running\n2 out of about 10 chunks balanced (3 considered),  80% left\n"
	if a := btrfsBalanceActivity(bal); a == nil || a.What != "balance" || pctOf(a) != 20 || a.Detail != "2 of about 10 chunks moved" {
		t.Fatalf("balance: %+v", a)
	}
	if a := btrfsBalanceActivity("No balance found on '/srv/btr'\n"); a != nil {
		t.Fatalf("no balance: %+v", a)
	}
	if a := btrfsReplaceActivity("45.2% done, 0 write errs, 0 uncorr. read errs\n"); a == nil || pctOf(a) != 45.2 {
		t.Fatalf("replace: %+v", a)
	}
	if a := btrfsReplaceActivity("Started on 10.Dec 10:00:00, finished on 10.Dec 10:05:00, 0 write errs, 0 uncorr. read errs\n"); a != nil {
		t.Fatalf("replace finished: %+v", a)
	}
}

func TestSnapraidProgress(t *testing.T) {
	t.Parallel()
	out := "Syncing...\nUsing 120 MiB of memory.\n 3%, 120 MB, 40 MB/s, 100 stripe/s, CPU 3%, 2:05 ETA\r 47%, 1880 MB, 80 MB/s, 300 stripe/s, CPU 4%, 0:12 ETA\r"
	p := snapraidProgress(out)
	if p == nil || p.Percent == nil || *p.Percent != 47 || p.ETA != "12m" || p.Detail != "1.9 GB done" {
		t.Fatalf("progress: %+v", p)
	}
	if snapraidProgress("Self test...\n") != nil {
		t.Fatal("no progress line yet")
	}
}

// The storage report shows what each pool is busy with, read from the
// machine: a ZFS resilver, an md resync, a Btrfs scrub.
func TestInventoryReportsPoolActivity(t *testing.T) {
	t.Parallel()
	f := &fakeProbe{
		tools: map[string]bool{"zpool": true, "btrfs": true, "findmnt": true},
		output: map[string]string{
			"zpool list -Hp -o name,size,alloc,free,health": "tank\t100\t50\t50\tDEGRADED\n",
			"zpool status -P tank":                          "  pool: tank\n state: DEGRADED\n  scan: resilver in progress since Fri Dec 11 10:00:00 2026\n\t3.11T scanned at 177M/s, 1.02T issued at 58.1M/s, 3.28T total\n\t1.01T resilvered, 31.06% done, 02:03:04 to go\nconfig:\n",
			"btrfs filesystem show":                         "Label: 'tbtr'  uuid: 2ac6a1d9-2b3d-4a2c-9f2e-6c3c1f0e9d11\n\tTotal devices 1 FS bytes used 1.00GiB\n\tdevid    1 size 10.00GiB used 2.00GiB path /dev/sdc\n",
			"findmnt -rn -t btrfs -o SOURCE,TARGET":         "/dev/sdc /srv/btr\n",
			"btrfs scrub status /srv/btr":                   "Status:           running\nTotal to scrub:   10.00GiB\nBytes scrubbed:   1.20GiB  (12.00%)\n",
		},
		files: map[string]string{
			"/proc/mdstat":                    "Personalities : [raid1]\nmd100 : active raid1 sdd[1] sde[0]\n      1048576 blocks super 1.2 [2/2] [UU]\n      [====>................]  resync = 25.0% (262144/1048576) finish=6.4min speed=1024K/sec\n\nunused devices: <none>\n",
			"/sys/block/md100/md/sync_action": "resync\n", "/sys/block/md100/md/sync_completed": "524288 / 2097152\n", "/sys/block/md100/md/sync_speed": "1024\n",
		},
	}
	var c inventoryCache
	rep := c.inspect(context.Background(), f.probe(), nil)
	got := map[string]*domain.PoolActivity{}
	for _, p := range rep.Pools {
		got[p.Kind+":"+p.Name] = p.Activity
	}
	if a := got["zfs:tank"]; a == nil || a.What != "resilver" || a.ETA != "2h 3m" {
		t.Errorf("zfs: %+v", a)
	}
	if a := got["mdadm:md100"]; a == nil || a.What != "resync" || pctOf(a) != 25 {
		t.Errorf("md: %+v", a)
	}
	if a := got["btrfs:tbtr"]; a == nil || a.What != "scrub" || pctOf(a) != 12 {
		t.Errorf("btrfs: %+v", a)
	}
}
