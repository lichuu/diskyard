//go:build linux

package driver

import "testing"

// A folder of a pool bind-mounted elsewhere is the same filesystem under
// another path, not a second pool: listed as one it had no branches and the
// Storage page and the alerts called it degraded.
func TestBindMountedPoolFolderIsNotAPool(t *testing.T) {
	procMounts := `/dev/sde1 /mnt/disk1 btrfs rw,relatime 0 0
user /mnt/user fuse.mergerfs rw,relatime,user_id=0,group_id=0,allow_other 0 0
user /mnt/media fuse.mergerfs rw,relatime,user_id=0,group_id=0,allow_other 0 0
/dev/sdh1 /mnt/downloads btrfs rw,relatime 0 0
`
	mountinfo := `90 30 8:65 / /mnt/disk1 rw,relatime shared:50 - btrfs /dev/sde1 rw
95 30 0:60 / /mnt/user rw,relatime shared:55 - fuse.mergerfs user rw,user_id=0,group_id=0,allow_other
96 30 0:60 /media /mnt/media rw,relatime shared:55 - fuse.mergerfs user rw,user_id=0,group_id=0,allow_other
97 30 8:113 /downloads /mnt/downloads rw,relatime shared:60 - btrfs /dev/sdh1 rw
`
	pools := parseMergerFSMounts(dropMergerFSSubdirBinds(procMounts, mountinfo), "")
	if len(pools) != 1 || pools[0].Mountpoint != "/mnt/user" {
		t.Fatalf("want only the pool at /mnt/user, got %+v", pools)
	}
	// Without mountinfo nothing is dropped.
	if got := parseMergerFSMounts(dropMergerFSSubdirBinds(procMounts, ""), ""); len(got) != 2 {
		t.Fatalf("with no mountinfo both lines stay, got %+v", got)
	}
}
