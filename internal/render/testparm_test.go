package render_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/render"
)

// sampleValue is a valid value for an allowed extra option.
func sampleValue(o domain.SMBOption) string {
	switch o.Kind {
	case domain.OptBoolean, domain.OptEnum:
		for _, v := range o.Values {
			if v != o.Default {
				return v
			}
		}
		return o.Values[0]
	case domain.OptInteger:
		return "10"
	case domain.OptPatterns:
		return "/desktop.ini/"
	}
	return ""
}

// featureShares covers every switch, field and allowed extra option.
func featureShares() []domain.Share {
	extras := map[string]string{}
	for _, o := range domain.SMBOptions() {
		if o.Name == "map acl inherit" || o.Name == "store dos attributes" {
			continue // written by the Windows ACLs switch on "everything"
		}
		extras[o.Name] = sampleValue(o)
	}
	users := map[string]string{"alice": domain.PermRW, "bob": domain.PermRO}
	return []domain.Share{
		{Name: "everything", Path: "/srv/everything", Comment: "All switches", SMB: domain.SMBConfig{
			Enabled: true, Browseable: false, Access: domain.AccessPrivate, Users: users,
			ForceUser: "alice", ForceGroup: "users", CreateMask: "0664", DirectoryMask: "0775",
			ForceCreateMode: "0660", ForceDirectoryMode: "0770",
			InvalidUsers: []string{"mallory", "@nogroup"}, HostsAllow: []string{"192.168.1.0/24", "EXCEPT", "192.168.1.9", "fe80::/10"},
			HostsDeny: []string{"0.0.0.0/0"}, VetoFiles: []string{".DS_Store", "*.tmp"}, ShowDotFiles: true,
			RecycleBin: true, WindowsACLs: true, Audit: true, PreviousVersions: true, PreviousVersionsBackend: "btrfs",
			Extra: extras,
		}},
		{Name: "zfsversions", Path: "/srv/zfsversions", SMB: domain.SMBConfig{
			Enabled: true, Browseable: true, Access: domain.AccessSecure, Users: map[string]string{"alice": domain.PermRW},
			PreviousVersions: true, PreviousVersionsBackend: "zfs", WindowsACLs: true,
		}},
		{Name: "timemachine", Path: "/srv/tm", SMB: domain.SMBConfig{
			Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW},
			TimeMachine: true, TimeMachineMaxGB: 500, WindowsACLs: true, Audit: true,
		}},
		{Name: "public", Path: "/srv/public", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}},
		{Name: "readonly", Path: "/srv/readonly", SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessReadOnly}},
	}
}

// TestRenderedSambaPassesTestparm feeds every generated section through
// the real testparm and checks each vfs module is installed. It runs where
// Samba is installed (the Debian containers of test/integration.sh; see
// test/render_testparm.sh) and is skipped elsewhere.
func TestRenderedSambaPassesTestparm(t *testing.T) {
	testparm, err := exec.LookPath("testparm")
	if err != nil {
		t.Skip("testparm is not installed")
	}
	shares := featureShares()
	for _, sh := range shares {
		if err := sh.Validate(); err != nil {
			t.Fatalf("sample share %s is invalid: %v", sh.Name, err)
		}
	}
	dir := t.TempDir()
	conf := filepath.Join(dir, "smb.conf")
	text := "[global]\n    server role = standalone server\n    map to guest = Bad User\n" + render.Samba(shares)
	if err := os.WriteFile(conf, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(testparm, "-s", conf).CombinedOutput()
	if err != nil {
		t.Fatalf("testparm refused the generated config: %v\n%s\n--- config ---\n%s", err, out, text)
	}
	for _, bad := range []string{"Unknown parameter", "unknown parameter", "Error loading", "set_variable_helper"} {
		if strings.Contains(string(out), bad) {
			t.Fatalf("testparm complained (%s):\n%s\n--- config ---\n%s", bad, out, text)
		}
	}
	for _, sh := range shares {
		if !strings.Contains(string(out), "["+sh.Name+"]") {
			t.Fatalf("testparm dropped share %s:\n%s", sh.Name, out)
		}
	}
	vfsDirs, _ := filepath.Glob("/usr/lib/*/samba/vfs")
	if len(vfsDirs) == 0 {
		t.Log("no samba vfs module folder found; module check skipped")
		return
	}
	for _, sh := range shares {
		for _, mod := range render.VFSModules(sh.SMB) {
			if _, err := os.Stat(filepath.Join(vfsDirs[0], mod+".so")); err != nil {
				t.Errorf("share %s loads vfs module %s, which the samba package does not install: %v", sh.Name, mod, err)
			}
		}
	}
}
