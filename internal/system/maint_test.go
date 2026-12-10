package system

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPoolNameValidators(t *testing.T) {
	for _, n := range []string{"tank", "Tank2", "a", "pool_1.x:y-z", "snapraid", strings.Repeat("a", 200)} {
		if !ValidZFSPoolName(n) {
			t.Errorf("zfs %q refused", n)
		}
	}
	for _, n := range []string{"", "1tank", "-tank", "tank pool", "tank/fs", "../etc", "tank;rm", "tank\n", "mirror", "mirror1",
		"raidz2x", "draid", "spare", "logs", "c0", "c1t0d0", "tank$", "tank`id`", "--force", "-F", strings.Repeat("a", 201), "tänk", "tank\x00"} {
		if ValidZFSPoolName(n) {
			t.Errorf("zfs %q allowed", n)
		}
	}
	for _, n := range []string{"md0", "md127", "md_home", "md_d0"} {
		if !ValidMDName(n) {
			t.Errorf("md %q refused", n)
		}
	}
	for _, n := range []string{"", "md", "md/0", "md0/../sda", "/dev/md0", "md-0", "mdx", "md0 ", "md1234567", "md_", "md_a/b", "sda", "md_" + strings.Repeat("a", 33)} {
		if ValidMDName(n) {
			t.Errorf("md %q allowed", n)
		}
	}
	if ValidPoolName(PoolSnapRAID, "tank") || !ValidPoolName(PoolSnapRAID, "snapraid") || ValidPoolName("mergerfs", "x") {
		t.Error("ValidPoolName")
	}
}

func TestMaintInstance(t *testing.T) {
	for _, s := range []string{"zfs-scrub-tank", "mdadm-check-md0", "snapraid-sync-snapraid", "snapraid-scrub-snapraid", "zfs-scrub-a-b"} {
		k, o, n, err := ParseMaintInstance(s)
		if err != nil || MaintInstance(k, o, n) != s {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{"", "zfs", "zfs-scrub", "zfs-check-tank", "mdadm-check-tank", "snapraid-sync-tank", "zfs-scrub-../x", "ext4-scrub-x", "zfs-scrub-tank pool"} {
		if _, _, _, err := ParseMaintInstance(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestCheckMaintCommand(t *testing.T) {
	ok := [][]string{
		{"/usr/sbin/zpool", "scrub", "tank"},
		{"/sbin/zpool", "scrub", "-s", "tank"},
		{"/usr/sbin/zpool", "status", "-p", "tank"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "diff"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "sync"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "scrub", "-p", "8", "-o", "10"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "scrub", "-p", "100", "-o", "0"},
	}
	for _, c := range ok {
		if err := CheckMaintCommand(c[0], c[1:]); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
	bad := [][]string{
		{"/usr/sbin/zpool", "clear", "tank"},
		{"/usr/sbin/zpool", "scrub", "-e", "tank"},
		{"/usr/sbin/zpool", "scrub", "tank", "other"},
		{"/usr/sbin/zpool", "scrub", "-F"},
		{"/usr/sbin/zpool", "scrub", "--", "tank"},
		{"/usr/sbin/zpool", "import", "-F", "tank"},
		{"/usr/sbin/zpool", "scrub", "mirror"},
		{"/tmp/zpool", "scrub", "tank"},
		{"zpool", "scrub", "tank"},
		{"/usr/sbin/../sbin/zpool", "scrub", "tank"},
		{"/usr/sbin/zfs", "scrub", "tank"},
		{"/usr/bin/snapraid", "sync"},
		{"/usr/bin/snapraid", "-c", "/tmp/x.conf", "sync"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "fix"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "sync", "--force-empty"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "sync", "-F"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "scrub", "-p", "0", "-o", "10"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "scrub", "-p", "08", "-o", "10"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "scrub", "-p", "8", "-o", "-1"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "scrub", "-p", "new"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "touch"},
		{"/usr/bin/snapraid", "-c", "/etc/snapraid.conf", "status"},
	}
	for _, c := range bad {
		if err := CheckMaintCommand(c[0], c[1:]); err == nil {
			t.Errorf("%v allowed", c)
		}
	}
}

func TestMDSyncActionConfined(t *testing.T) {
	root := t.TempDir()
	dev := filepath.Join(root, "sys/devices/virtual/block/md0/md")
	_ = os.MkdirAll(dev, 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys/block"), 0o755)
	if err := os.Symlink("../devices/virtual/block/md0", filepath.Join(root, "sys/block/md0")); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"sync_action", "mismatch_cnt", "degraded"} {
		_ = os.WriteFile(filepath.Join(dev, a), []byte("idle\n"), 0o644)
	}
	if err := WriteMDSyncAction(root, "md0", "check"); err != nil {
		t.Fatal(err)
	}
	if got, _ := ReadMDAttr(root, "md0", "sync_action"); got != "check" {
		t.Errorf("got %q", got)
	}
	for _, a := range []string{"repair", "check\nrepair", "frozen", "recover", ""} {
		if err := WriteMDSyncAction(root, "md0", a); err == nil {
			t.Errorf("wrote %q", a)
		}
	}
	if got, _ := ReadMDAttr(root, "md0", "sync_action"); got != "check" {
		t.Errorf("changed to %q", got)
	}
	for _, n := range []string{"../md0", "md0/..", "sda", "/sys/block/md0", "md1"} {
		if err := WriteMDSyncAction(root, n, "idle"); err == nil {
			t.Errorf("wrote to %q", n)
		}
	}
	if _, err := ReadMDAttr(root, "md0", "../../../../etc/passwd"); err == nil {
		t.Error("read outside the attributes")
	}
	// No sync_action (raid0): reported, never created.
	_ = os.MkdirAll(filepath.Join(root, "sys/block/md1/md"), 0o755)
	if err := WriteMDSyncAction(root, "md1", "check"); err == nil {
		t.Error("created sync_action")
	}
	if _, err := os.Stat(filepath.Join(root, "sys/block/md1/md/sync_action")); err == nil {
		t.Error("file created")
	}
	// A link that leads out of /sys, or to another array, is refused.
	outside := filepath.Join(root, "etc")
	_ = os.MkdirAll(filepath.Join(outside, "md"), 0o755)
	_ = os.WriteFile(filepath.Join(outside, "md", "sync_action"), []byte("idle"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "sys/block/md2"), 0o755)
	_ = os.Symlink(filepath.Join(outside, "md"), filepath.Join(root, "sys/block/md2/md"))
	if err := WriteMDSyncAction(root, "md2", "check"); err == nil {
		t.Error("followed a link out of /sys")
	}
	_ = os.MkdirAll(filepath.Join(root, "sys/block/md3"), 0o755)
	_ = os.Symlink(dev, filepath.Join(root, "sys/block/md3/md"))
	if err := WriteMDSyncAction(root, "md3", "check"); err == nil {
		t.Error("followed a link to another array")
	}
	if err := WriteMDSyncAction(root, "md0", "idle"); err != nil || strings.Contains(err2s(err), root) {
		t.Error(err)
	}
}

func err2s(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestValidateMaintenance(t *testing.T) {
	n := func(v int) *int { return &v }
	good := []MaintenanceConfig{
		{Pool: "tank", Operation: OpScrub, Schedule: JobSchedule{At: "03:00", DayOfMonth: 1}},
		{Pool: "md0", Operation: OpCheck, Schedule: JobSchedule{At: "04:00", Days: []string{"sun"}}},
		{Pool: "snapraid", Operation: OpSync, Schedule: JobSchedule{At: "01:30"}, MaxDeleted: n(10), MaxUpdated: n(0)},
		{Pool: "snapraid", Operation: OpScrub, Schedule: JobSchedule{At: "05:00", Days: []string{"sat"}}, ScrubPercent: n(12), ScrubOlderThanDays: n(0)},
		// Does not fit: reported at run time, not here.
		{Pool: "tank", Operation: OpCheck, Schedule: JobSchedule{At: "03:00"}},
	}
	if err := ValidateMaintenance(good); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		m    MaintenanceConfig
		want string
	}{
		{MaintenanceConfig{Pool: "../x", Operation: OpScrub, Schedule: JobSchedule{At: "03:00"}}, "must be a ZFS pool"},
		{MaintenanceConfig{Pool: "tank", Operation: "repair", Schedule: JobSchedule{At: "03:00"}}, "operation must be"},
		{MaintenanceConfig{Pool: "tank", Operation: OpScrub}, "schedule"},
		{MaintenanceConfig{Pool: "tank", Operation: OpScrub, Schedule: JobSchedule{At: "03:00"}, ScrubPercent: n(8)}, "only to a scrub of snapraid"},
		{MaintenanceConfig{Pool: "snapraid", Operation: OpScrub, Schedule: JobSchedule{At: "03:00"}, ScrubPercent: n(101)}, "1 to 100"},
		{MaintenanceConfig{Pool: "snapraid", Operation: OpScrub, Schedule: JobSchedule{At: "03:00"}, ScrubOlderThanDays: n(-1)}, "0 to 3650"},
		{MaintenanceConfig{Pool: "snapraid", Operation: OpScrub, Schedule: JobSchedule{At: "03:00"}, MaxDeleted: n(1)}, "only to a sync"},
		{MaintenanceConfig{Pool: "snapraid", Operation: OpSync, Schedule: JobSchedule{At: "03:00"}, MaxUpdated: n(-5)}, "max_updated must be"},
	} {
		err := ValidateMaintenance([]MaintenanceConfig{tc.m})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.m, err, tc.want)
		}
	}
	dup := []MaintenanceConfig{good[0], good[0]}
	if err := ValidateMaintenance(dup); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("dup: %v", err)
	}
	if m := (MaintenanceConfig{}); m.Percent() != 8 || m.OlderThanDays() != 10 || m.Deleted() != 50 || m.Updated() != 500 {
		t.Error("defaults")
	}
}
