package render

import (
	"strings"
	"testing"

	"diskyard/internal/model"
)

// The golden units are named as systemd names them, so test/package-check.sh
// and test/remote-units.sh can hand them to systemd-analyze verify as they
// are.
var remoteExamples = []struct {
	r    model.Remote
	spec RemoteMountSpec
}{
	// SMB, read-write, connected at start-up, a domain and a version.
	{model.Remote{Protocol: model.RemoteSMB, Server: "nas.example.com", Share: "Photos", Subfolder: "2024",
		MountPoint: "/srv/photos", Version: "3.1.1", User: "alice", Domain: "EXAMPLE", Owner: "alice", Group: "users"},
		RemoteMountSpec{UID: 1001, GID: 100, Credentials: "/var/lib/diskyard/secrets/remote-0123456789abcdef"}},
	// NFS, read-write: hard.
	{model.Remote{Protocol: model.RemoteNFS, Server: "192.0.2.10", Export: "/export/media", MountPoint: "/srv/media"}, RemoteMountSpec{}},
	// NFS, read-only, programs allowed, connected when first used.
	{model.Remote{Protocol: model.RemoteNFS, Server: "2001:db8::10", Export: "/archive", MountPoint: "/srv/archive",
		ReadOnly: true, AllowExec: true, OnDemand: true, Version: "4.2"}, RemoteMountSpec{}},
}

func TestRemoteUnitsGolden(t *testing.T) {
	for _, e := range remoteExamples {
		if err := e.r.Validate(); err != nil {
			t.Fatal(err)
		}
		name := e.r.UnitName()
		golden(t, "units/"+name+".mount", RemoteMountUnit(&e.r, e.spec))
		if e.r.OnDemand {
			golden(t, "units/"+name+".automount", RemoteAutomountUnit(&e.r))
		}
	}
}

func TestRemoteOptions(t *testing.T) {
	smb := remoteExamples[0]
	got := RemoteOptions(&smb.r, smb.spec)
	want := "credentials=/var/lib/diskyard/secrets/remote-0123456789abcdef,uid=1001,forceuid,gid=100,forcegid,file_mode=0664,dir_mode=0775,vers=3.1.1,rw,nosuid,nodev,noexec,soft,_netdev,nofail"
	if got != want {
		t.Errorf("smb:\n%s\nwant\n%s", got, want)
	}
	for _, e := range remoteExamples {
		o := RemoteOptions(&e.r, e.spec)
		for _, must := range []string{"nosuid", "nodev", "_netdev", "nofail"} {
			if !strings.Contains(","+o+",", ","+must+",") {
				t.Errorf("%s: no %s in %s", e.r.MountPoint, must, o)
			}
		}
		if strings.Contains(o, "password") || strings.Contains(o, "user=") {
			t.Errorf("%s: a secret or user name in the options: %s", e.r.MountPoint, o)
		}
	}
	rw, ro := remoteExamples[1], remoteExamples[2]
	if o := RemoteOptions(&rw.r, rw.spec); !strings.Contains(o, ",hard,") || !strings.Contains(o, ",noexec,") {
		t.Errorf("nfs rw: %s", o)
	}
	if o := RemoteOptions(&ro.r, ro.spec); !strings.Contains(o, ",soft,") || !strings.Contains(o, ",exec,") || !strings.Contains(o, "vers=4.2,ro,") {
		t.Errorf("nfs ro: %s", o)
	}
	// An on-demand mount is started by its automount unit, not at boot.
	if u := RemoteMountUnit(&ro.r, ro.spec); strings.Contains(u, "[Install]") {
		t.Errorf("an on-demand mount unit is enabled:\n%s", u)
	}
	for _, e := range remoteExamples {
		if u := RemoteMountUnit(&e.r, e.spec); !strings.HasPrefix(u, RemoteHeader+"\n") {
			t.Errorf("no header:\n%s", u)
		}
	}
}

func TestRemoteCredentials(t *testing.T) {
	if got := RemoteCredentials("alice", "p, w=d", ""); got != "username=alice\npassword=p, w=d\n" {
		t.Errorf("%q", got)
	}
	if got := RemoteCredentials("alice", "x", "EXAMPLE"); got != "username=alice\npassword=x\ndomain=EXAMPLE\n" {
		t.Errorf("%q", got)
	}
}
