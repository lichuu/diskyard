package render

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/model"
)

func intp(i int) *int { return &i }

func smbShare(name, access string, users map[string]string) model.Share {
	return model.Share{
		Name: name, Path: "/mnt/" + name,
		SMB: model.SMB{Enabled: true, Browseable: true, Access: access, Users: users},
	}
}

func TestSambaAccessModes(t *testing.T) {
	tests := []struct {
		name  string
		share model.Share
		want  string
	}{
		{"public", smbShare("pub", model.AccessPublic, nil), header + `
[pub]
	path = /mnt/pub
	browseable = yes
	guest ok = yes
	read only = no
`},
		{"secure", smbShare("sec", model.AccessSecure, map[string]string{"bob": "rw", "alice": "rw"}), header + `
[sec]
	path = /mnt/sec
	browseable = yes
	guest ok = yes
	read only = yes
	write list = alice bob
`},
		{"secure without writers", smbShare("sec", model.AccessSecure, nil), header + `
[sec]
	path = /mnt/sec
	browseable = yes
	guest ok = yes
	read only = yes
`},
		{"private", smbShare("priv", model.AccessPrivate, map[string]string{"carol": "ro", "bob": "rw", "alice": "rw"}), header + `
[priv]
	path = /mnt/priv
	browseable = yes
	guest ok = no
	read only = yes
	valid users = alice bob carol
	write list = alice bob
`},
		{"private read-only only", smbShare("priv", model.AccessPrivate, map[string]string{"carol": "ro"}), header + `
[priv]
	path = /mnt/priv
	browseable = yes
	guest ok = no
	read only = yes
	valid users = carol
`},
		{"every optional field", func() model.Share {
			s := smbShare("full", model.AccessPublic, nil)
			s.Comment = "Everything set"
			s.SMB.Browseable = false
			s.SMB.ForceUser, s.SMB.ForceGroup = "media", "users"
			s.SMB.CreateMask, s.SMB.DirectoryMask = "0664", "0775"
			return s
		}(), header + `
[full]
	path = /mnt/full
	comment = Everything set
	browseable = no
	guest ok = yes
	read only = no
	force user = media
	force group = users
	create mask = 0664
	directory mask = 0775
`},
		{"smb disabled", func() model.Share {
			s := smbShare("off", model.AccessPublic, nil)
			s.SMB.Enabled = false
			return s
		}(), header},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &model.State{Shares: []model.Share{tt.share}}
			if err := st.Validate(); err != nil {
				t.Fatalf("test share is invalid: %v", err)
			}
			if got := Samba(st); got != tt.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func nfsShare(path string, fsid int, clients ...model.NFSClient) model.Share {
	return model.Share{Name: "n", Path: path, NFS: model.NFS{Enabled: true, FSID: fsid, Clients: clients}}
}

func TestNFSOptions(t *testing.T) {
	tests := []struct {
		name  string
		share model.Share
		want  string
	}{
		{"defaults", nfsShare("/mnt/a", 0, model.NFSClient{Host: "*", Squash: model.SquashRoot}),
			"/mnt/a *(rw,sync,no_subtree_check,root_squash)\n"},
		{"read only", nfsShare("/mnt/a", 0, model.NFSClient{Host: "10.0.0.0/8", ReadOnly: true, Squash: model.SquashRoot}),
			"/mnt/a 10.0.0.0/8(ro,sync,no_subtree_check,root_squash)\n"},
		{"async", nfsShare("/mnt/a", 0, model.NFSClient{Host: "nas", Async: true, Squash: model.SquashRoot}),
			"/mnt/a nas(rw,async,no_subtree_check,root_squash)\n"},
		{"no root squash", nfsShare("/mnt/a", 0, model.NFSClient{Host: "nas", Squash: model.SquashNone}),
			"/mnt/a nas(rw,sync,no_subtree_check,no_root_squash)\n"},
		{"all squash with anon ids", nfsShare("/mnt/a", 0, model.NFSClient{Host: "nas", Squash: model.SquashAll, AnonUID: intp(99), AnonGID: intp(100)}),
			"/mnt/a nas(rw,sync,no_subtree_check,all_squash,anonuid=99,anongid=100)\n"},
		{"anon id zero is written", nfsShare("/mnt/a", 0, model.NFSClient{Host: "nas", Squash: model.SquashAll, AnonUID: intp(0)}),
			"/mnt/a nas(rw,sync,no_subtree_check,all_squash,anonuid=0)\n"},
		{"fsid on every client", nfsShare("/mnt/a", 12,
			model.NFSClient{Host: "192.168.1.5", Squash: model.SquashRoot},
			model.NFSClient{Host: "*.lan", ReadOnly: true, Squash: model.SquashRoot}),
			"/mnt/a 192.168.1.5(rw,sync,no_subtree_check,root_squash,fsid=12) *.lan(ro,sync,no_subtree_check,root_squash,fsid=12)\n"},
		{"space and non-ASCII path", nfsShare("/mnt/My Films/été", 0, model.NFSClient{Host: "*", Squash: model.SquashRoot}),
			`/mnt/My\040Films/\303\251t\303\251 *(rw,sync,no_subtree_check,root_squash)` + "\n"},
		{"brackets hash and quote-like characters", nfsShare("/mnt/a [b] #c 'd'", 0, model.NFSClient{Host: "*", Squash: model.SquashRoot}),
			`/mnt/a\040\133b\135\040\043c\040\047d\047 *(rw,sync,no_subtree_check,root_squash)` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &model.State{Shares: []model.Share{tt.share}}
			if err := st.Validate(); err != nil {
				t.Fatalf("test share is invalid: %v", err)
			}
			if got, want := NFS(st), header+tt.want; got != want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestNFSDisabledAndEmpty(t *testing.T) {
	s := nfsShare("/mnt/a", 0, model.NFSClient{Host: "*", Squash: model.SquashRoot})
	s.NFS.Enabled = false
	st := &model.State{Shares: []model.Share{s}}
	if got := NFS(st); got != header {
		t.Fatalf("got %q", got)
	}
	if HasNFS(st) || HasSMB(st) {
		t.Fatal("HasNFS/HasSMB true with nothing enabled")
	}
}

func TestDeterministic(t *testing.T) {
	mk := func(name, path string, fsid int) model.Share {
		return model.Share{
			Name: name, Path: path,
			SMB: model.SMB{Enabled: true, Access: model.AccessPrivate,
				Users: map[string]string{"zed": "rw", "amy": "ro", "kim": "rw", "bob": "ro"}},
			NFS: model.NFS{Enabled: true, FSID: fsid, Clients: []model.NFSClient{{Host: "*", Squash: model.SquashRoot}}},
		}
	}
	a := mk("Zeta", "/mnt/a", 1)
	b := mk("alpha", "/mnt/z", 2)
	c := mk("Mid", "/mnt/m", 3)
	st1 := &model.State{Shares: []model.Share{a, b, c}}
	st2 := &model.State{Shares: []model.Share{c, a, b}}
	st3 := &model.State{Shares: []model.Share{b, c, a}}
	s1, n1 := Samba(st1), NFS(st1)
	for i := 0; i < 20; i++ {
		for _, st := range []*model.State{st1, st2, st3} {
			if Samba(st) != s1 || NFS(st) != n1 {
				t.Fatal("rendering depends on slice or map order")
			}
		}
	}
	// Samba sections by name ignoring case, exports lines by path.
	wantSamba := header + `
[alpha]
	path = /mnt/z
	browseable = no
	guest ok = no
	read only = yes
	valid users = amy bob kim zed
	write list = kim zed

[Mid]
	path = /mnt/m
	browseable = no
	guest ok = no
	read only = yes
	valid users = amy bob kim zed
	write list = kim zed

[Zeta]
	path = /mnt/a
	browseable = no
	guest ok = no
	read only = yes
	valid users = amy bob kim zed
	write list = kim zed
`
	if s1 != wantSamba {
		t.Fatalf("got:\n%s\nwant:\n%s", s1, wantSamba)
	}
	wantNFS := header +
		"/mnt/a *(rw,sync,no_subtree_check,root_squash,fsid=1)\n" +
		"/mnt/m *(rw,sync,no_subtree_check,root_squash,fsid=3)\n" +
		"/mnt/z *(rw,sync,no_subtree_check,root_squash,fsid=2)\n"
	if n1 != wantNFS {
		t.Fatalf("got:\n%s\nwant:\n%s", n1, wantNFS)
	}
}

// golden compares got with testdata/name; DISKYARD_UPDATE_GOLDEN=1 rewrites
// the file instead.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if os.Getenv("DISKYARD_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

// A state saved before the recycle bin existed loads
// without them and renders byte for byte as diskyard rendered it then: the
// golden files are the output of the round-5 binary for this state.
func TestOldStateRendersUnchanged(t *testing.T) {
	data, err := os.ReadFile("testdata/old-state.json")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("recycleBin")) {
		t.Fatal("the old state must not have the new field")
	}
	var st model.State
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		t.Fatal(err)
	}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	golden(t, "old-state.samba.conf", Samba(&st))
	golden(t, "old-state.exports", NFS(&st))
}

func recycleShare(name string) model.Share {
	s := smbShare(name, model.AccessPrivate, map[string]string{"alice": "rw"})
	s.SMB.RecycleBin = true
	return s
}

func timeMachineShare(name string, maxGB int) model.Share {
	s := smbShare(name, model.AccessPrivate, map[string]string{"alice": "rw"})
	s.SMB.TimeMachine, s.SMB.TimeMachineMaxGB = true, maxGB
	return s
}

// A recycle bin share, Time Machine shares (one with a size cap, one with
// every other switch that combines with it) and an ordinary share render
// to one valid file; each share has at most one vfs objects line, the
// ordinary one none.
func TestSambaExtras(t *testing.T) {
	all := timeMachineShare("tm-all", 0)
	all.SMB.Audit, all.SMB.WindowsACLs = true, true
	all.SMB.PreviousVersions, all.SMB.PreviousVersionsFrom = true, model.VersionsZFS
	st := &model.State{Shares: []model.Share{
		recycleShare("bin"),
		smbShare("plain", model.AccessPublic, nil),
		timeMachineShare("timemachine", 0),
		timeMachineShare("tm-capped", 500),
		all,
	}}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	out := Samba(st)
	golden(t, "extras.samba.conf", out)
	for _, sec := range strings.Split(out, "\n[")[1:] {
		if n := strings.Count(sec, "vfs objects"); n > 1 {
			t.Errorf("section %q has %d vfs objects lines", strings.SplitN(sec, "]", 2)[0], n)
		}
		if strings.HasPrefix(sec, "plain]") && strings.Contains(sec, "vfs") {
			t.Error("the ordinary share got vfs settings")
		}
	}
}

func TestTimeMachineModules(t *testing.T) {
	all := timeMachineShare("x", 0)
	all.SMB.Audit, all.SMB.WindowsACLs = true, true
	all.SMB.PreviousVersions, all.SMB.PreviousVersionsFrom = true, model.VersionsBtrfs
	if got := strings.Join(all.SMB.VFSModules(), " "); got != "full_audit shadow_copy2 fruit streams_xattr acl_xattr" {
		t.Errorf("modules %q", got)
	}
	y := timeMachineShare("y", 0)
	if got := strings.Join(y.SMB.VFSModules(), " "); got != "fruit streams_xattr" {
		t.Errorf("modules %q", got)
	}
}

func TestTimeMachineValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*model.Share)
		want string
	}{
		{"public", func(s *model.Share) { s.SMB.Access, s.SMB.Users = model.AccessPublic, nil }, model.TimeMachineAccessMsg},
		{"secure", func(s *model.Share) { s.SMB.Access = model.AccessSecure }, model.TimeMachineAccessMsg},
		{"nobody writes", func(s *model.Share) { s.SMB.Users = map[string]string{"alice": "ro"} }, "read and write access"},
		{"negative size", func(s *model.Share) { s.SMB.TimeMachineMaxGB = -1 }, "between 1 and 1048576"},
		{"too large", func(s *model.Share) { s.SMB.TimeMachineMaxGB = model.MaxTimeMachineGB + 1 }, "between 1 and 1048576"},
		{"size without time machine", func(s *model.Share) { s.SMB.TimeMachine = false; s.SMB.TimeMachineMaxGB = 10 }, "Time Machine is off"},
		{"size without time machine, SMB off", func(s *model.Share) {
			s.SMB.Enabled, s.SMB.TimeMachine, s.SMB.TimeMachineMaxGB = false, false, 10
		}, "Time Machine is off"},
		{"recycle bin", func(s *model.Share) { s.SMB.RecycleBin = true }, model.TimeMachineRecycleBinMsg},
		{"no extended attributes", func(s *model.Share) { s.SMB.Extra = map[string]string{"ea support": "no"} }, "ea support = no"},
		{"a fruit option by hand", func(s *model.Share) { s.SMB.Extra = map[string]string{"fruit:time machine": "yes"} }, "the Time Machine switch"},
		{"a streams option by hand", func(s *model.Share) { s.SMB.Extra = map[string]string{"streams_xattr:prefix": "user."} }, "the Time Machine switch"},
	} {
		s := timeMachineShare("x", 0)
		tt.edit(&s)
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
	// The largest size, a reader beside the writer, and a share with SMB
	// off that keeps its Time Machine setting are fine.
	ok := timeMachineShare("x", model.MaxTimeMachineGB)
	ok.SMB.Users["bob"] = model.PermRO
	off := timeMachineShare("y", 100)
	off.SMB.Enabled, off.SMB.Access, off.SMB.Users = false, model.AccessPublic, nil
	off.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.0/24", Squash: model.SquashRoot}}}
	for _, s := range []model.Share{ok, off} {
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", s.Name, err)
		}
	}
	if got := (&model.State{Shares: []model.Share{ok, off, smbShare("p", model.AccessPublic, nil)}}).TimeMachineShares(); strings.Join(got, ",") != "x" {
		t.Errorf("time machine shares %v", got)
	}
}

// A recycle bin is allowed whatever the access mode.
func TestRecycleBinAnyAccess(t *testing.T) {
	pub := smbShare("y", model.AccessPublic, nil)
	pub.SMB.RecycleBin = true
	sec := recycleShare("z")
	sec.SMB.Access = model.AccessSecure
	for _, s := range []model.Share{recycleShare("x"), pub, sec} {
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", s.Name, err)
		}
	}
}

// Every switch and extra options: vfs objects in the fixed order, each
// module's settings after it, then the extra options sorted by name.
func TestSambaPresetsAndOptions(t *testing.T) {
	all := recycleShare("all")
	all.SMB.WindowsACLs, all.SMB.Audit = true, true
	all.SMB.Extra = map[string]string{"veto files": "/*.tmp/Thumbs.db/", "hosts allow": "192.0.2.0/24 EXCEPT 192.0.2.9",
		"case sensitive": "yes", "max connections": "10"}
	opts := smbShare("opts", model.AccessPublic, nil)
	opts.SMB.Extra = map[string]string{"hide dot files": "no"}
	audit := smbShare("audit", model.AccessSecure, map[string]string{"alice": "rw"})
	audit.SMB.Audit = true
	st := &model.State{Shares: []model.Share{all, opts, audit}}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	out := Samba(st)
	golden(t, "presets.samba.conf", out)
	if Samba(st) != out {
		t.Error("not deterministic")
	}
}

// Previous Versions: shadow_copy2 second in vfs objects, after full_audit
// and before acl_xattr and recycle, and its settings after the recycle
// bin's; the snapshot directory follows the filesystem. A share without it
// renders as before.
func TestSambaPreviousVersions(t *testing.T) {
	all := recycleShare("tank")
	all.Path = "/mnt/tank"
	all.SMB.WindowsACLs, all.SMB.Audit = true, true
	all.SMB.PreviousVersions, all.SMB.PreviousVersionsFrom = true, model.VersionsZFS
	sub := smbShare("archive", model.AccessPublic, nil)
	sub.Path = "/srv/archive"
	sub.SMB.PreviousVersions, sub.SMB.PreviousVersionsFrom = true, model.VersionsBtrfs
	plain := smbShare("plain", model.AccessPublic, nil)
	st := &model.State{Shares: []model.Share{all, sub, plain}}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	out := Samba(st)
	golden(t, "versions.samba.conf", out)
	if !strings.Contains(out, "vfs objects = full_audit shadow_copy2 acl_xattr recycle\n") {
		t.Error("module order")
	}
	for _, s := range []model.Share{plain} {
		single := Samba(&model.State{Shares: []model.Share{s}})
		if strings.Contains(single, "shadow") {
			t.Error("a share without previous versions got shadow settings")
		}
	}
	bad := sub
	bad.SMB.PreviousVersionsFrom = ""
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "ZFS dataset or a Btrfs subvolume") {
		t.Errorf("previous versions without a source: %v", err)
	}
	off := plain
	off.SMB.PreviousVersionsFrom = model.VersionsZFS
	if err := off.Validate(); err == nil {
		t.Error("a source without previous versions was accepted")
	}
}

// Browsing snapshots over NFS adds crossmnt on ZFS, where every snapshot
// is a filesystem of its own, and nothing on Btrfs, where snapshots are
// subvolumes knfsd crosses anyway.
func TestNFSBrowseSnapshots(t *testing.T) {
	zfs := nfsShare("/tank/media", 0,
		model.NFSClient{Host: "192.0.2.0/24", Squash: model.SquashRoot},
		model.NFSClient{Host: "192.0.2.10", ReadOnly: true, Squash: model.SquashAll})
	zfs.Name = "media"
	zfs.NFS.BrowseSnapshots, zfs.NFS.SnapshotsFrom = true, model.VersionsZFS
	btr := nfsShare("/srv/archive", 0, model.NFSClient{Host: "192.0.2.0/24", Squash: model.SquashRoot})
	btr.Name = "archive"
	btr.NFS.BrowseSnapshots, btr.NFS.SnapshotsFrom = true, model.VersionsBtrfs
	plain := nfsShare("/srv/plain", 7, model.NFSClient{Host: "192.0.2.0/24", Squash: model.SquashRoot})
	plain.Name = "plain"
	st := &model.State{Shares: []model.Share{zfs, btr, plain}}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	golden(t, "snapshots.exports", NFS(st))

	bad := plain
	bad.NFS.BrowseSnapshots = true
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "ZFS dataset or a Btrfs subvolume") {
		t.Errorf("browsing without a source: %v", err)
	}
	bad = plain
	bad.NFS.SnapshotsFrom = model.VersionsZFS
	if err := bad.Validate(); err == nil {
		t.Error("a source without browsing was accepted")
	}
}
