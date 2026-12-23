package driver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// fakeNixOS makes a store and an /etc like NixOS's in a temporary folder and
// returns the folder. Files link through etc/static into the store.
func fakeNixOS(t *testing.T, tag bool) string {
	t.Helper()
	dir := t.TempDir()
	oldTag, oldStore := nixosTag, nixStore
	t.Cleanup(func() { nixosTag, nixStore = oldTag, oldStore })
	nixosTag, nixStore = filepath.Join(dir, "etc/NIXOS"), filepath.Join(dir, "store")
	for _, d := range []string{"store/abc-etc", "etc/samba"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "store/abc-etc/smb.conf"), []byte("[global]\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "store/abc-etc"), filepath.Join(dir, "etc/static")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "etc/static/smb.conf"), filepath.Join(dir, "etc/samba/smb.conf")); err != nil {
		t.Fatal(err)
	}
	if tag {
		if err := os.WriteFile(nixosTag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestNixManagedFilesAreNotReplaced(t *testing.T) {
	dir := fakeNixOS(t, false)
	link := filepath.Join(dir, "etc/samba/smb.conf")
	if err := writeAtomic(link, []byte("x"), 0o644); err == nil || !strings.Contains(err.Error(), link+" is made by the NixOS configuration") {
		t.Fatalf("a link into the store was written: %v", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link is gone: %v %v", fi, err)
	}
	plain := filepath.Join(dir, "etc/samba/diskyard.conf")
	if err := writeAtomic(plain, []byte("x"), 0o644); err != nil {
		t.Fatalf("a file of Diskyard's own was refused: %v", err)
	}
	if nixManaged("/etc/fstab") {
		t.Fatal("/etc/fstab counts as made by NixOS on another system")
	}
}

func TestNixOSMakesFstabEvenAsAPlainFile(t *testing.T) {
	fakeNixOS(t, true)
	for path, option := range map[string]string{
		"/etc/fstab": "fileSystems", "/etc/mdadm.conf": "boot.swraid.mdadmConf", "/etc/samba/smb.conf": "services.samba.settings",
	} {
		if err := refuseNixManaged(path); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), option) {
			t.Errorf("%s: %v", path, err)
		}
	}
	for _, path := range []string{"/etc/samba/diskyard.conf", "/etc/exports.d/diskyard.exports"} {
		if err := refuseNixManaged(path); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestSetupSambaIncludeOnNixOS(t *testing.T) {
	dir := fakeNixOS(t, true)
	cfg := domain.SystemConfig{SambaMain: filepath.Join(dir, "etc/samba/smb.conf"), SambaInclude: "/etc/samba/diskyard.conf"}
	h := &LinuxHost{}
	err := h.SetupSambaInclude(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), `services.samba.settings.GLOBAL.include = "/etc/samba/diskyard.conf"`) {
		t.Fatalf("setup: %v", err)
	}
	// With the include set in the configuration there is nothing to do.
	conf := "[global]\n[GLOBAL]\ninclude=/etc/samba/diskyard.conf\n"
	store := filepath.Join(dir, "store/abc-etc/smb.conf")
	if err := os.Remove(store); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store, []byte(conf), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := h.SetupSambaInclude(context.Background(), cfg); err != nil {
		t.Fatalf("setup with the include there: %v", err)
	}
}

func TestStoragePlansOnNixOS(t *testing.T) {
	disks := []string{"/dev/sdb", "/dev/sdc", "/dev/sdd"}
	for _, r := range []domain.StorageOpRequest{
		{Action: "create_pool", Kind: "btrfs", Pool: "tank", Devices: disks[:1], Layout: "single"},
		{Action: "create_pool", Kind: "mdadm", Pool: "md100", Devices: disks[:2], Layout: "raid1"},
		{Action: "create_pool", Kind: "lvm", Pool: "vg0", Devices: disks[:1]},
		{Action: "create_pool", Kind: "snapraid", Pool: "pool", Devices: disks[:2], ParityDevices: disks[2:]},
	} {
		e := newFakeEnv()
		if _, err := buildStoragePlan(e, r, &planIDs{}); err != nil {
			t.Fatalf("%s elsewhere: %v", r.Kind, err)
		}
		e.nixos = true
		if _, err := buildStoragePlan(e, r, &planIDs{}); err == nil || !strings.Contains(err.Error(), "NixOS") {
			t.Errorf("%s on NixOS: %v", r.Kind, err)
		}
	}
	// ZFS keeps its mounts in the pool: allowed, but NixOS must know it.
	e := newFakeEnv()
	e.nixos = true
	p, err := buildStoragePlan(e, domain.StorageOpRequest{Action: "create_pool", Kind: "zfs", Pool: "tank", Devices: disks[:2], Layout: "mirror"}, &planIDs{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "boot.zfs.extraPools") }) {
		t.Errorf("no word about boot.zfs.extraPools: %q", p.Warnings)
	}
}

func TestAccountsMadeByNixOS(t *testing.T) {
	h := &LinuxHost{DeclarativeUsers: true}
	err := h.CreateUser(context.Background(), "nosuchperson", "a-long-password")
	if err == nil || !strings.Contains(err.Error(), `users.users."nosuchperson" = { isNormalUser = true;`) {
		t.Fatalf("create user: %v", err)
	}
	own, err := h.currentUnraidOwnership(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !own.UserExists && !strings.Contains(own.Problem, "uid = 99;") {
		t.Errorf("owner: %+v", own)
	}
	users := []domain.UnraidUser{{Name: "ann", UID: 1001}, {Name: "sam"}}
	why := h.missingAccounts(users, map[string]int{"sam": 1002})
	if !strings.Contains(why, `users.users."ann"`) || !strings.Contains(why, "uid = 1001;") || strings.Contains(why, "sam") {
		t.Errorf("missing accounts: %q", why)
	}
	if why := h.missingAccounts(users[1:], map[string]int{"sam": 1002}); why != "" {
		t.Errorf("an account that exists is missing: %q", why)
	}
	if why := (&LinuxHost{}).missingAccounts(users, nil); why != "" {
		t.Errorf("on another system: %q", why)
	}
}

func TestNologinShellExists(t *testing.T) {
	dir := t.TempDir()
	nixos := filepath.Join(dir, "sw/bin/nologin")
	if err := os.MkdirAll(filepath.Dir(nixos), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nixos, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	usual := filepath.Join(dir, "usr/sbin/nologin")
	if got := firstNologin([]string{usual, nixos}); got != nixos {
		t.Errorf("got %s", got)
	}
	if got := firstNologin([]string{usual}); got != usual {
		t.Errorf("with none installed: %s", got)
	}
}
