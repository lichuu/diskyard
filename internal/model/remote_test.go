package model

import (
	"strings"
	"testing"
)

// The vectors are systemd-escape --path's own output (systemd 257),
// covering the rules systemd.unit(5) "STRING ESCAPING FOR INCLUSION IN UNIT
// NAMES" gives: / becomes -, runs of / and . components are dropped, bytes
// outside [A-Za-z0-9:_.] are \xNN in lower case, a leading . is escaped,
// and the root is "-".
func TestEscapeSystemdPath(t *testing.T) {
	for in, want := range map[string]string{
		"/srv/media":          "srv-media",
		"/tmp//waldi/foobar/": "tmp-waldi-foobar",
		"/srv/off-site":       `srv-off\x2dsite`,
		"/mnt/.hidden":        "mnt-.hidden",
		"/.hidden":            `\x2ehidden`,
		"/mnt/My Files":       `mnt-My\x20Files`,
		"/mnt/ä":              `mnt-\xc3\xa4`,
		"/srv/a_b:c":          "srv-a_b:c",
		"/":                   "-",
		"/srv/x+y@z":          `srv-x\x2by\x40z`,
		`/srv/back\slash`:     `srv-back\x5cslash`,
		"/./srv/./x":          "srv-x",
		"/srv/x/.":            "srv-x",
		"/srv/../x":           "",
		"srv/x":               "",
		"":                    "",
	} {
		if got := EscapeSystemdPath(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func goodSMB() Remote {
	return Remote{Protocol: RemoteSMB, Server: "nas.example.com", Share: "Photos", MountPoint: "/srv/old-photos",
		User: "alice", Owner: "alice", Group: "users"}
}

func goodNFS() Remote {
	return Remote{Protocol: RemoteNFS, Server: "192.0.2.10", Export: "/export/media", MountPoint: "/srv/media-nfs"}
}

func TestRemoteValidateAccepts(t *testing.T) {
	ok := []func(*Remote){
		func(r *Remote) {},
		func(r *Remote) { r.Share = "Team Files" },
		func(r *Remote) { r.Share = "admin$" },
		func(r *Remote) { r.Subfolder = "2024/Holiday pictures" },
		func(r *Remote) { r.Domain = "EXAMPLE" },
		func(r *Remote) { r.User = "alice@example.com" },
		func(r *Remote) { r.Version = "3.1.1" },
		func(r *Remote) { r.Server = "192.0.2.7" },
		func(r *Remote) { r.MountPoint = "/srv/Old Photos" },
		func(r *Remote) { r.Owner, r.Group = "nobody", "nogroup" },
	}
	for i, f := range ok {
		r := goodSMB()
		f(&r)
		if err := r.Validate(); err != nil {
			t.Errorf("smb %d: %v", i, err)
		}
	}
	okNFS := []func(*Remote){
		func(r *Remote) {},
		func(r *Remote) { r.Export = "/" },
		func(r *Remote) { r.Server = "2001:db8::10" },
		func(r *Remote) { r.Version = "3" },
		func(r *Remote) { r.Version = "4.2" },
		func(r *Remote) { r.ReadOnly, r.OnDemand, r.AllowExec = true, true, true },
	}
	for i, f := range okNFS {
		r := goodNFS()
		f(&r)
		if err := r.Validate(); err != nil {
			t.Errorf("nfs %d: %v", i, err)
		}
	}
}

func TestRemoteValidateRefuses(t *testing.T) {
	smb := map[string]func(*Remote){
		"protocol":                func(r *Remote) { r.Protocol = "afp" },
		"no server":               func(r *Remote) { r.Server = "" },
		"server option":           func(r *Remote) { r.Server = "-o" },
		"server comma":            func(r *Remote) { r.Server = "nas,uid=0" },
		"server underscore":       func(r *Remote) { r.Server = "my_nas" },
		"server port":             func(r *Remote) { r.Server = "nas.example.com:445" },
		"server ipv6 smb":         func(r *Remote) { r.Server = "2001:db8::1" },
		"server zone":             func(r *Remote) { r.Server = "fe80::1%eth0" },
		"server unspecified":      func(r *Remote) { r.Server = "0.0.0.0" },
		"server multicast":        func(r *Remote) { r.Server = "224.0.0.1" },
		"server mapped":           func(r *Remote) { r.Server = "::ffff:192.0.2.1" },
		"server newline":          func(r *Remote) { r.Server = "nas\nOptions=x" },
		"no share":                func(r *Remote) { r.Share = "" },
		"share slash":             func(r *Remote) { r.Share = "a/b" },
		"share comma":             func(r *Remote) { r.Share = "a,b" },
		"share percent":           func(r *Remote) { r.Share = "a%n" },
		"share two spaces":        func(r *Remote) { r.Share = "a  b" },
		"share edge space":        func(r *Remote) { r.Share = " a" },
		"sub dotdot":              func(r *Remote) { r.Subfolder = "a/../b" },
		"sub lead slash":          func(r *Remote) { r.Subfolder = "/a" },
		"sub backslash":           func(r *Remote) { r.Subfolder = `a\b` },
		"no user":                 func(r *Remote) { r.User = "" },
		"user domain":             func(r *Remote) { r.User = `EXAMPLE\alice` },
		"user percent":            func(r *Remote) { r.User = "alice%secret" },
		"user comma":              func(r *Remote) { r.User = "alice,uid=0" },
		"domain comma":            func(r *Remote) { r.Domain = "a,b" },
		"no owner":                func(r *Remote) { r.Owner = "" },
		"no group":                func(r *Remote) { r.Group = "" },
		"root owner":              func(r *Remote) { r.Owner = "root" },
		"root group":              func(r *Remote) { r.Group = "root" },
		"owner number":            func(r *Remote) { r.Owner = "0" },
		"smb1":                    func(r *Remote) { r.Version = "1.0" },
		"smb2":                    func(r *Remote) { r.Version = "2.1" },
		"export on smb":           func(r *Remote) { r.Export = "/x" },
		"mount relative":          func(r *Remote) { r.MountPoint = "srv/x" },
		"mount dotdot":            func(r *Remote) { r.MountPoint = "/srv/../etc" },
		"mount dot":               func(r *Remote) { r.MountPoint = "/srv/./x" },
		"mount trailing slash":    func(r *Remote) { r.MountPoint = "/srv/x/" },
		"mount comma":             func(r *Remote) { r.MountPoint = "/srv/a,b" },
		"mount percent":           func(r *Remote) { r.MountPoint = "/srv/%n" },
		"mount backslash":         func(r *Remote) { r.MountPoint = `/srv/a\b` },
		"mount newline":           func(r *Remote) { r.MountPoint = "/srv/a\nb" },
		"mount double space":      func(r *Remote) { r.MountPoint = "/srv/a  b" },
		"mount non-ascii":         func(r *Remote) { r.MountPoint = "/srv/ä" },
		"mount too long for unit": func(r *Remote) { r.MountPoint = "/srv/" + strings.Repeat("a-", 70) },
	}
	for name, f := range smb {
		r := goodSMB()
		f(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("smb %s: accepted %+v", name, r)
		}
	}
	nfs := map[string]func(*Remote){
		"no export":        func(r *Remote) { r.Export = "" },
		"export relative":  func(r *Remote) { r.Export = "export" },
		"export unclean":   func(r *Remote) { r.Export = "/export//media" },
		"export dotdot":    func(r *Remote) { r.Export = "/export/../etc" },
		"export comma":     func(r *Remote) { r.Export = "/export,rw" },
		"export space":     func(r *Remote) { r.Export = "/export/my media" },
		"export colon":     func(r *Remote) { r.Export = "/a:b" },
		"nfs share":        func(r *Remote) { r.Share = "x" },
		"nfs user":         func(r *Remote) { r.User = "alice" },
		"nfs owner":        func(r *Remote) { r.Owner = "alice" },
		"nfs version 2":    func(r *Remote) { r.Version = "2" },
		"nfs version smb":  func(r *Remote) { r.Version = "3.1.1" },
		"server bracketed": func(r *Remote) { r.Server = "[2001:db8::1]" },
	}
	for name, f := range nfs {
		r := goodNFS()
		f(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("nfs %s: accepted %+v", name, r)
		}
	}
}

func TestRemotePassword(t *testing.T) {
	for _, p := range []string{"a", "correct horse, battery = staple", "pässwörd", strings.Repeat("x", 256), `with\back$lash%`} {
		if err := ValidateRemotePassword(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "two\nlines", "tab\there", "nul\x00", strings.Repeat("x", 257), "\xff"} {
		if err := ValidateRemotePassword(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestRemoteSource(t *testing.T) {
	r := goodSMB()
	r.Subfolder = "2024/Trip"
	if got := r.Source(); got != "//nas.example.com/Photos/2024/Trip" {
		t.Error(got)
	}
	n := goodNFS()
	n.Server = "2001:db8::10"
	if got := n.Source(); got != "[2001:db8::10]:/export/media" {
		t.Error(got)
	}
	if got := n.UnitName(); got != `srv-media\x2dnfs` {
		t.Error(got)
	}
}
