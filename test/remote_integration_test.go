//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/render"
)

// awkwardRemotes are valid by model.Validate and exercise what could trip
// systemd's unit parser or its unit naming: spaces and dashes in the folder
// here, a share name with spaces and $, a domain, an IPv6 NFS server, the
// export "/", each version, and both start modes.
func awkwardRemotes() []model.Remote {
	return []model.Remote{
		{Protocol: model.RemoteSMB, Server: "nas.example.com", Share: "Team Files", Subfolder: "2024/Q1 reports",
			MountPoint: "/srv/Team Files-2024", User: "alice@example.com", Domain: "EXAMPLE", Owner: "alice", Group: "users", Version: "3.02"},
		{Protocol: model.RemoteSMB, Server: "192.0.2.7", Share: "admin$", MountPoint: "/srv/a_b.c+d@e",
			User: "backup", Owner: "nobody", Group: "users", ReadOnly: true, OnDemand: true},
		{Protocol: model.RemoteNFS, Server: "2001:db8::10", Export: "/", MountPoint: "/mnt/x/y/z", Version: "4.2"},
		{Protocol: model.RemoteNFS, Server: "files.example.com", Export: "/export/media+old", MountPoint: "/mnt/.media",
			ReadOnly: true, AllowExec: true, OnDemand: true, Version: "3"},
	}
}

// The escaping matches systemd-escape --path, and systemd-analyze verify
// accepts every generated unit without a word. Both tools come with
// systemd, which test/integration.sh installs; without it the test is
// skipped, saying so.
func TestRemoteUnitsVerify(t *testing.T) {
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze is not installed in this image")
	}
	escape, err := exec.LookPath("systemd-escape")
	if err != nil {
		t.Fatal("systemd-analyze is installed but systemd-escape is not")
	}
	dir := t.TempDir()
	var units []string
	for _, r := range awkwardRemotes() {
		if err := r.Validate(); err != nil {
			t.Fatalf("%s: %v", r.MountPoint, err)
		}
		out, err := exec.Command(escape, "--path", r.MountPoint).Output()
		if err != nil {
			t.Fatalf("systemd-escape --path %q: %v", r.MountPoint, err)
		}
		if want := strings.TrimSpace(string(out)); r.UnitName() != want {
			t.Errorf("%q escapes to %q, systemd-escape says %q", r.MountPoint, r.UnitName(), want)
		}
		spec := render.RemoteMountSpec{}
		if r.Protocol == model.RemoteSMB {
			spec = render.RemoteMountSpec{UID: 1001, GID: 100, Credentials: "/var/lib/diskyard/secrets/remote-0123456789abcdef"}
		}
		write := func(name, text string) {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			units = append(units, filepath.Join(dir, name))
		}
		write(r.UnitName()+".mount", render.RemoteMountUnit(&r, spec))
		if r.OnDemand {
			write(r.UnitName()+".automount", render.RemoteAutomountUnit(&r))
		}
	}
	// verify exits 0 on a line it ignores ("Failed to parse ..."), so any
	// output at all is a failure. Without a running systemd it reads the
	// files only.
	out, err := exec.Command(analyze, append([]string{"verify"}, units...)...).CombinedOutput()
	if err != nil || len(strings.TrimSpace(string(out))) > 0 {
		t.Fatalf("systemd-analyze verify: %v\n%s", err, out)
	}
	t.Logf("systemd-analyze verify accepted %d units", len(units))
}
