package system

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/model"
)

func TestValidateSnapshots(t *testing.T) {
	ok := SnapshotConfig{Share: "media", Keep: SnapshotKeep{Hourly: 24}}
	if err := ValidateSnapshots([]SnapshotConfig{ok}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		list []SnapshotConfig
		want string
	}{
		{[]SnapshotConfig{{Share: "a b", Keep: SnapshotKeep{Hourly: 1}}}, "not a share name"},
		{[]SnapshotConfig{{Share: "media"}}, "at least one period"},
		{[]SnapshotConfig{{Share: "media", Keep: SnapshotKeep{Daily: -1, Hourly: 1}}}, "keep.daily must be 0 to 1000"},
		{[]SnapshotConfig{{Share: "media", Keep: SnapshotKeep{Daily: 1001}}}, "keep.daily"},
		{[]SnapshotConfig{{Share: "media", Keep: SnapshotKeep{Daily: 1}, At: "24:00"}}, "HH:MM"},
		{[]SnapshotConfig{{Share: "media", Keep: SnapshotKeep{Daily: 1}, Weekday: "monday"}}, "weekday"},
		{[]SnapshotConfig{{Share: "media", Keep: SnapshotKeep{Daily: 1}, DayOfMonth: 31}}, "day_of_month"},
		{[]SnapshotConfig{ok, {Share: "Media", Keep: SnapshotKeep{Daily: 1}}}, "listed twice"},
	} {
		if err := ValidateSnapshots(tc.list); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc.list, err)
		}
	}
	c := SnapshotConfig{Keep: SnapshotKeep{Monthly: 1, Frequent: 2}}
	if got := c.Periods(); len(got) != 2 || got[0] != model.SnapFrequent || got[1] != model.SnapMonthly {
		t.Errorf("periods %v", got)
	}
	if c.TimeOfDay() != "00:00" || c.Day() != "sun" || c.MonthDay() != 1 {
		t.Error("defaults")
	}
	cfg := Config{Snapshots: []SnapshotConfig{ok}}
	if e, found := cfg.SnapshotEntry("MEDIA"); !found || e.Share != "media" {
		t.Error("entry ignores case")
	}
}

func TestParseMountinfo(t *testing.T) {
	data := `22 1 0:21 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
40 22 0:45 / /tank rw,noatime shared:20 - zfs tank rw,xattr
41 40 0:46 / /tank/my\040media rw,noatime shared:21 - zfs tank/my\040media rw,xattr
50 22 0:50 /@data /srv/data rw,relatime shared:30 master:2 - btrfs /dev/vdb rw,space_cache=v2
broken line
`
	mounts := parseMountinfo(data)
	if len(mounts) != 4 {
		t.Fatalf("%+v", mounts)
	}
	if m := mounts[2]; m.mountPoint != "/tank/my media" || m.source != "tank/my media" || m.fstype != "zfs" || m.dev != "0:46" {
		t.Errorf("%+v", m)
	}
	if m := mounts[3]; m.root != "/@data" || m.fstype != "btrfs" {
		t.Errorf("optional fields: %+v", m)
	}
	dev := func(major, minor uint64) uint64 { return major<<8 | minor }
	if m, ok := mountOf(mounts, dev(0, 46), "/tank/my media/sub"); !ok || m.source != "tank/my media" {
		t.Errorf("below a mount: %+v", m)
	}
	if m, ok := mountOf(mounts, dev(0, 45), "/tank"); !ok || m.mountPoint != "/tank" {
		t.Errorf("at a mount: %+v", m)
	}
	if _, ok := mountOf(mounts, dev(0, 99), "/tank"); ok {
		t.Error("unknown device")
	}
	if devString(0x10302) != "259:2" || devString(dev(1, 2)) != "1:2" {
		t.Error("dev")
	}
}

func TestParseZFS(t *testing.T) {
	list, err := parseZFSList("tank/media\t500\t400\t0\t100\t/tank/media\thidden\ntank/docs\t10\t10\t1048576\t0\tlegacy\tvisible\n")
	if err != nil || len(list) != 2 || list[0].referenced != 400 || list[0].bysnaps != 100 || list[1].refquota != 1048576 || list[1].mountpoint != "legacy" || list[0].snapdir != "hidden" {
		t.Errorf("%+v %v", list, err)
	}
	if _, err := parseZFSList("tank\t1\t2\n"); err == nil {
		t.Error("short line")
	}
	if _, err := parseZFSList("tank\t1\t2\t-\t0\t/tank\thidden\n"); err == nil {
		t.Error("not a number")
	}
	out := "tank/media@diskyard-hourly_2026-07-16_10.00.00Z\t1784196000\t4096\t400\n" +
		"tank/media@autosnap_x\t1784190000\t0\t400\n" +
		"tank/media/child@y\t1784190000\t0\t400\n"
	snaps, err := parseZFSSnapshots("tank/media", out)
	if err != nil || len(snaps) != 2 || snaps[0].Name != "autosnap_x" || *snaps[1].UsedBytes != 4096 ||
		!snaps[1].Created.Equal(time.Unix(1784196000, 0)) {
		t.Errorf("%+v %v", snaps, err)
	}
	if snaps, err := parseZFSSnapshots("tank/media", ""); err != nil || snaps == nil || len(snaps) != 0 {
		t.Errorf("none: %v %v", snaps, err)
	}
}

func TestParseSubvolInfo(t *testing.T) {
	buf := make([]byte, btrfsSubvolInfoSize)
	le := binary.LittleEndian
	le.PutUint64(buf[0:], 258)
	le.PutUint64(buf[288:], btrfsSubvolRdonly)
	copy(buf[296:], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00})
	le.PutUint64(buf[392:], 1784196000)
	le.PutUint32(buf[400:], 5)
	info := parseSubvolInfo(buf)
	if info.id != 258 || !info.readOnly || info.uuid != "11223344-5566-7788-99aa-bbccddeeff00" || info.parentUUID != "" ||
		!info.otime.Equal(time.Unix(1784196000, 5)) {
		t.Errorf("%+v", info)
	}
}

func TestCheckVolumeCommand(t *testing.T) {
	zfs, btrfs := "/usr/sbin/zfs", "/usr/bin/btrfs"
	snap := model.SnapshotName(model.SnapHourly, time.Date(2026, 7, 16, 10, 0, 0, 0, time.UTC))
	allowed := [][]string{
		{zfs, "list", "-Hp", "-o", zfsListProps, "tank"},
		{zfs, "list", "-Hp", "-t", "snapshot", "-d", "1", "-o", zfsSnapProps, "tank/media"},
		{zfs, "create", "tank/media"},
		{zfs, "create", "-o", "refquota=1073741824", "tank/media"},
		{zfs, "set", "refquota=none", "tank/media"},
		{zfs, "set", "refquota=1048576", "tank/media"},
		{zfs, "snapshot", "tank/media@" + snap},
		{zfs, "destroy", "tank/media@" + snap},
		{zfs, "destroy", "tank/media"},
		{btrfs, "subvolume", "create", "/srv/data"},
		{btrfs, "subvolume", "snapshot", "-r", "/srv/data", "/srv/data/.snapshots/" + snap},
		{btrfs, "subvolume", "delete", "/srv/data/.snapshots/" + snap},
		{btrfs, "subvolume", "delete", "/srv/data"},
		{btrfs, "qgroup", "limit", "none", "/srv/data"},
		{btrfs, "qgroup", "limit", "2097152", "/srv/data"},
	}
	for _, a := range allowed {
		if err := CheckVolumeCommand(a[0], a[1:]); err != nil {
			t.Errorf("%v: %v", a, err)
		}
	}
	refused := [][]string{
		{"/tmp/zfs", "list", "-Hp", "-o", zfsListProps, "tank"},
		{"/usr/sbin/zpool", "list"},
		{zfs, "create", "tank"},                       // a pool
		{zfs, "create", "-p", "tank/a/b"},             // -p
		{zfs, "create", "-o", "refquota=1", "tank/a"}, // below 1 MiB
		{zfs, "create", "-o", "mountpoint=/etc", "tank/a"},
		{zfs, "set", "refquota=01048576", "tank/media"},
		{zfs, "set", "quota=none", "tank/media"},
		{zfs, "snapshot", "tank/media@before-upgrade"},
		{zfs, "snapshot", "-r", "tank/media@" + snap},
		{zfs, "destroy", "tank/media@autosnap_x"},
		{zfs, "destroy", "tank/media@" + snap + "%" + snap},
		{zfs, "destroy", "-r", "tank/media"},
		{zfs, "destroy", "tank"},
		{zfs, "destroy", "tank/me dia"},
		{zfs, "rollback", "tank/media@" + snap},
		{btrfs, "subvolume", "create", "relative"},
		{btrfs, "subvolume", "create", "/srv/../etc"},
		{btrfs, "subvolume", "create", "/"},
		{btrfs, "subvolume", "snapshot", "/srv/data", "/srv/data/.snapshots/" + snap},
		{btrfs, "subvolume", "snapshot", "-r", "/srv/data", "/srv/data/.snapshots/x"},
		{btrfs, "subvolume", "snapshot", "-r", "/srv/data", "/srv/other/.snapshots/" + snap},
		{btrfs, "subvolume", "delete", "/srv/data/.snapshots/42"},
		{btrfs, "subvolume", "delete", "-c", "/srv/data"},
		{btrfs, "quota", "enable", "/srv"},
		{btrfs, "qgroup", "limit", "1", "/srv/data"},
	}
	for _, a := range refused {
		if err := CheckVolumeCommand(a[0], a[1:]); err == nil {
			t.Errorf("%v allowed", a)
		}
	}
}

// volumeHost is a fake host with pool tank at /mnt/tank, a folder inside
// it, Btrfs at /mnt/btr without quotas, and ext4 everywhere else.
func volumeHost(t *testing.T) (*System, *FakeVolumes) {
	t.Helper()
	sys := folderHost(t)
	fv := sys.Volumes.(*FakeVolumes)
	for _, d := range []string{"mnt/tank/plain", "mnt/btr"} {
		if err := os.MkdirAll(filepath.Join(fv.Root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	err := WriteFakeVolumes(fv.File, FakeVolumeData{
		Datasets: []FakeDataset{{Name: "tank", Mountpoint: "/mnt/tank"}},
		Btrfs:    []FakeBtrfs{{Mountpoint: "/mnt/btr"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sys, fv
}

func TestFolderOptionsAndCreate(t *testing.T) {
	sys, _ := volumeHost(t)
	ctx := context.Background()
	opts, err := sys.FolderOptions(ctx, "/mnt/tank/media")
	if err != nil || len(opts) != 3 || !opts[0].Available || !opts[1].Available || opts[1].Dataset != "tank/media" || opts[2].Available {
		t.Fatalf("%+v %v", opts, err)
	}
	opts, _ = sys.FolderOptions(ctx, "/mnt/tank/plain/x")
	if opts[1].Available || !strings.Contains(opts[1].Reason, "not the top of a dataset") {
		t.Errorf("inside a dataset: %+v", opts[1])
	}
	opts, _ = sys.FolderOptions(ctx, "/mnt/btr/data")
	if opts[1].Available || !opts[2].Available || opts[2].CanLimit || !strings.Contains(opts[2].LimitReason, "To set limits, turn them on") {
		t.Errorf("btrfs: %+v", opts)
	}
	if _, err := sys.FolderOptions(ctx, "/mnt/tank/plain"); err == nil {
		t.Error("existing folder")
	}

	limit := int64(1 << 30)
	if err := sys.CreateVolumeFolder(ctx, KindDataset, "/mnt/tank/media", "users", "2775", &limit); err != nil {
		t.Fatal(err)
	}
	v, err := sys.InspectFolder(ctx, "/mnt/tank/media")
	if err != nil || v.Kind != KindDataset || v.Dataset != "tank/media" || v.LimitBytes == nil || *v.LimitBytes != limit {
		t.Errorf("%+v %v", v, err)
	}
	if m := modeOf(t, sys, "/mnt/tank/media"); m.Perm() != 0o775 || m&os.ModeSetgid == 0 {
		t.Errorf("mode %v", m)
	}
	wantInput(t, sys.CreateVolumeFolder(ctx, KindSubvolume, "/mnt/btr/data", "users", "2775", &limit), "To set limits, turn them on")
	wantInput(t, sys.CreateVolumeFolder(ctx, KindDataset, "/mnt/btr/data", "users", "2775", nil), "not ZFS")
	tiny := int64(1000)
	wantInput(t, sys.CreateVolumeFolder(ctx, KindDataset, "/mnt/tank/x", "users", "2775", &tiny), "from 1 MiB")
	if err := sys.CreateVolumeFolder(ctx, KindSubvolume, "/mnt/btr/data", "users", "2775", nil); err != nil {
		t.Fatal(err)
	}
	v, _ = sys.InspectFolder(ctx, "/mnt/btr/data")
	if v.Kind != KindSubvolume || v.CanLimit || !strings.Contains(v.LimitReason, "quotas") {
		t.Errorf("subvolume %+v", v)
	}
	wantInput(t, sys.SetVolumeLimit(ctx, "/mnt/btr/data", &limit), "quotas")
	if err := sys.SetVolumeLimit(ctx, "/mnt/tank/media", nil); err != nil {
		t.Fatal(err)
	}
	if v, _ := sys.InspectFolder(ctx, "/mnt/tank/media"); v.LimitBytes != nil {
		t.Errorf("limit cleared: %+v", v)
	}
	wantInput(t, sys.SetVolumeLimit(ctx, "/mnt/tank/plain", &limit), "not a dataset of its own")
}

func TestSnapshotsOnFake(t *testing.T) {
	sys, _ := volumeHost(t)
	ctx := context.Background()
	if err := sys.CreateVolumeFolder(ctx, KindDataset, "/mnt/tank/media", "users", "2775", nil); err != nil {
		t.Fatal(err)
	}
	v, _ := sys.InspectFolder(ctx, "/mnt/tank/media")
	name := model.SnapshotName(model.SnapManual, time.Now())
	wantInput(t, sys.TakeSnapshot(ctx, v, "before-upgrade"), "not a snapshot name")
	if err := sys.TakeSnapshot(ctx, v, name); err != nil {
		t.Fatal(err)
	}
	list, err := sys.ListSnapshots(ctx, v)
	if err != nil || len(list) != 1 || list[0].Name != name {
		t.Fatalf("%+v %v", list, err)
	}
	wantInput(t, sys.RemoveSnapshot(ctx, v, "autosnap_x"), "wasn't made by diskyard")
	if err := sys.RemoveSnapshot(ctx, v, name); err != nil {
		t.Fatal(err)
	}
	plain, _ := sys.InspectFolder(ctx, "/mnt/tank/plain")
	if _, err := sys.ListSnapshots(ctx, plain); err == nil || !strings.Contains(err.Error(), "not a dataset of its own") {
		t.Errorf("plain: %v", err)
	}
	if msg := NotSnapshottable(Volume{Path: "/mnt/x", Filesystem: "ext4"}); !strings.Contains(msg, "plain folder on ext4") {
		t.Error(msg)
	}
}
