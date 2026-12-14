package driver

import (
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// The machine the rule is written for: an SSD and an array, one pool each,
// plus a merged view nothing may be built on.
const placementTestMounts = `proc /proc proc rw,nosuid 0 0
/dev/nvme0n1 /mnt/fast ext4 rw,noatime 0 2
/dev/sda1 /mnt/array ext4 rw,noatime 0 2
ssd-pool /srv/pool fuse.mergerfs rw,allow_other 0 0
/dev/sdc1 /srv/other xfs rw,noatime 0 2
`

func placementTestRule() domain.PlacementRule {
	return domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 16 << 20},
		Secondary:  &domain.PlacementTier{Directories: []string{"/mnt/array/imports"}, ReserveBytes: 16 << 20},
		Direction:  "to_secondary",
	}
}

func TestPlacementViewEqualReservesUseOneFloor(t *testing.T) {
	v, err := placementViewFor(placementTestRule(), "01RULE", "mergerfs v2.40.2", placementTestMounts)
	if err != nil {
		t.Fatalf("placementViewFor: %v", err)
	}
	if v.BranchSpec != "/mnt/fast/imports:/mnt/array/imports" {
		t.Errorf("branch spec: %q", v.BranchSpec)
	}
	want := "allow_other,category.create=ff,minfreespace=16777216,moveonenospc=false,fsname=placement-01RULE,nofail," +
		"x-systemd.requires-mounts-for=/mnt/fast,x-systemd.requires-mounts-for=/mnt/array"
	if got := strings.Join(v.Options, ","); got != want {
		t.Errorf("options:\n got %s\nwant %s", got, want)
	}
	wantLine := "/mnt/fast/imports:/mnt/array/imports /srv/imports fuse.mergerfs " + want + " 0 0"
	if got := v.fstabLine(); got != wantLine {
		t.Errorf("fstab line:\n got %s\nwant %s", got, wantLine)
	}
	wantArgs := []string{"mount", "-t", "fuse.mergerfs", "-o", want,
		"/mnt/fast/imports:/mnt/array/imports", "/srv/imports"}
	if strings.Join(v.mountArgs(), "\x00") != strings.Join(wantArgs, "\x00") {
		t.Errorf("mount args: %q", v.mountArgs())
	}
	if got := v.mountUnit(); got != "srv-imports.mount" {
		t.Errorf("mount unit: %s", got)
	}
	for i, b := range v.Branches {
		if b.Tier != []string{"primary", "secondary"}[i] {
			t.Errorf("branch %d tier: %s", i, b.Tier)
		}
	}
}

func TestPlacementViewDifferentReservesNeedBranchFloors(t *testing.T) {
	rule := placementTestRule()
	rule.Secondary.ReserveBytes = 8 << 20

	// 2.31.0 is the first release with a per-branch floor.
	for _, out := range []string{"mergerfs v2.31.0", "mergerfs v2.40.2", "mergerfs version: 2.38.0"} {
		v, err := placementViewFor(rule, "01RULE", out, placementTestMounts)
		if err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		if v.BranchSpec != "/mnt/fast/imports=RW,16777216:/mnt/array/imports=RW,8388608" {
			t.Errorf("%s: branch spec %q", out, v.BranchSpec)
		}
		if strings.Contains(strings.Join(v.Options, ","), "minfreespace=") {
			t.Errorf("%s: a global floor would override nothing and hide the per-branch ones: %v", out, v.Options)
		}
	}

	for _, tc := range []struct{ out, want string }{
		{"mergerfs v2.30.1", "cannot hold a different free-space floor per branch"},
		{"mergerfs vunknown", "activation is blocked"},
		{"", "activation is blocked"},
	} {
		if _, err := placementViewFor(rule, "01RULE", tc.out, placementTestMounts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("version %q: err = %v, want it to say %q", tc.out, err, tc.want)
		}
	}

	// The same rule with one floor everywhere needs nothing new.
	rule.Secondary.ReserveBytes = rule.Primary.ReserveBytes
	if _, err := placementViewFor(rule, "01RULE", "mergerfs vunknown", placementTestMounts); err != nil {
		t.Errorf("equal reserves on an unknown version: %v", err)
	}
}

func TestPlacementViewRefusesToStack(t *testing.T) {
	for _, dir := range []string{"/srv/pool/media", "/srv/pool"} {
		rule := domain.PlacementRule{
			ClientPath: "/srv/imports",
			Primary:    domain.PlacementTier{Directories: []string{dir}, ReserveBytes: 1 << 20},
			Direction:  "off",
		}
		_, err := placementViewFor(rule, "01RULE", "mergerfs v2.40.2", placementTestMounts)
		if err == nil || !strings.Contains(err.Error(), "a view cannot be built on another view") {
			t.Errorf("branch %s inside a merged view: err = %v", dir, err)
		}
	}
	// A branch on a plain filesystem is fine, and two branches on one
	// filesystem ask for that mount once.
	rule := domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary: domain.PlacementTier{Directories: []string{
			"/mnt/fast/imports", "/mnt/fast/imports2", "/srv/other/imports"}, ReserveBytes: 0},
		Direction: "off",
	}
	v, err := placementViewFor(rule, "01RULE", "mergerfs v2.40.2", placementTestMounts)
	if err != nil {
		t.Fatalf("plain branches: %v", err)
	}
	if got := strings.Count(strings.Join(v.Options, ","), "x-systemd.requires-mounts-for="); got != 2 {
		t.Errorf("wanted one requirement per branch filesystem, got %d: %v", got, v.Options)
	}
}

func TestPlacementViewRefusesUnusableInput(t *testing.T) {
	for _, tc := range []struct{ name, client, dir, id, want string }{
		{"space in a branch", "/srv/imports", "/mnt/fast/my files", "01RULE", "/etc/fstab"},
		{"tab in the client path", "/srv/im\tports", "/mnt/fast/imports", "01RULE", "/etc/fstab"},
		{"newline in the client path", "/srv/im\nports", "/mnt/fast/imports", "01RULE", "/etc/fstab"},
		{"backslash in a branch", "/srv/imports", `/mnt/fast/a\b`, "01RULE", "/etc/fstab"},
		{"hash in a branch", "/srv/imports", "/mnt/fast/a#b", "01RULE", "/etc/fstab"},
		{"colon in a branch", "/srv/imports", "/mnt/fast/a:b", "01RULE", "mergerfs reads"},
		{"equals in a branch", "/srv/imports", "/mnt/fast/a=b", "01RULE", "mergerfs reads"},
		{"relative branch", "/srv/imports", "mnt/fast/imports", "01RULE", "not absolute"},
		{"root as the client path", "/", "/mnt/fast/imports", "01RULE", "filesystem root"},
		{"rule id with a space", "/srv/imports", "/mnt/fast/imports", "rule 1", "mount name"},
		{"branch on an unknown mount", "/srv/imports", "/mnt/other/imports", "01RULE", "cannot tell where"},
		{"client path on a branch", "/mnt/fast/imports/in", "/mnt/fast/imports", "01RULE", "overlap"},
	} {
		rule := domain.PlacementRule{
			ClientPath: tc.client,
			Primary:    domain.PlacementTier{Directories: []string{tc.dir}, ReserveBytes: 1 << 20},
			Direction:  "off",
		}
		if _, err := placementViewFor(rule, tc.id, "mergerfs v2.40.2", placementTestMounts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to say %q", tc.name, err, tc.want)
		}
	}
	if _, err := placementViewFor(domain.PlacementRule{ClientPath: "/srv/imports", Direction: "off"}, "01RULE", "mergerfs v2.40.2", placementTestMounts); err == nil {
		t.Error("a rule with no branches was accepted")
	}
}

func TestParseMergerFSVersion(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want string // "" means no version in it
	}{
		{"mergerfs v2.40.2\n\nhttps://github.com/trapexit/mergerfs\n", "2.40.2"},
		{"mergerfs v2.31.0", "2.31.0"},
		{"mergerfs version: 2.38.0\n", "2.38.0"},
		{"mergerfs vunknown\n\nISC License\n\nCopyright 2023, Antonio SJ Musumeci\n", ""},
		{"", ""},
		{"mergerfs v2.40\n", "2.40.0"},
	} {
		v, known := parseMergerFSVersion(tc.out)
		if got := v.String(); known != (tc.want != "") || known && got != tc.want {
			t.Errorf("parseMergerFSVersion(%q) = %s,%v want %s", tc.out, got, known, tc.want)
		}
	}
	if !(mergerfsVer{2, 31, 0}).atLeast(mergerfsVersionFloor) || (mergerfsVer{2, 30, 9}).atLeast(mergerfsVersionFloor) {
		t.Error("the per-branch floor version does not compare right")
	}
}

func TestMountTableFind(t *testing.T) {
	table := placementTestMounts + "/dev/sdd1 /mnt/fast/imports btrfs rw 0 0\n/dev/root / ext4 rw 0 1\n"
	for _, tc := range []struct{ path, mp, ftype string }{
		{"/mnt/fast/imports", "/mnt/fast/imports", "btrfs"},
		{"/mnt/fast/imports/x", "/mnt/fast/imports", "btrfs"},
		{"/mnt/fast", "/mnt/fast", "ext4"},
		{"/mnt/fast/other", "/mnt/fast", "ext4"},
		{"/etc/hosts", "/", "ext4"},
	} {
		mp, ftype, ok := mountTableFind(table, tc.path)
		if !ok || mp != tc.mp || ftype != tc.ftype {
			t.Errorf("%s: %s %s %v, want %s %s", tc.path, mp, ftype, ok, tc.mp, tc.ftype)
		}
	}
	if _, _, ok := mountTableFind("", "/mnt/fast/imports"); ok {
		t.Error("an empty mount table claims to know where anything is")
	}
}
