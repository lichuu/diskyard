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

// A state saved before Time Machine and the recycle bin existed loads
// without them and renders byte for byte as diskyard rendered it then: the
// golden files are the output of the round-5 binary for this state.
func TestOldStateRendersUnchanged(t *testing.T) {
	data, err := os.ReadFile("testdata/old-state.json")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("timeMachine")) || bytes.Contains(data, []byte("recycleBin")) {
		t.Fatal("the old state must not have the new fields")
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

func extrasShare(name string, tm bool, maxGB int, recycle bool) model.Share {
	s := smbShare(name, model.AccessPrivate, map[string]string{"alice": "rw"})
	s.SMB.TimeMachine, s.SMB.TimeMachineMaxGB, s.SMB.RecycleBin = tm, maxGB, recycle
	return s
}

// One Time Machine share, one with a recycle bin, one with both and one
// ordinary share render to one valid file; each share has at most one vfs
// objects line, with catia fruit streams_xattr before recycle.
func TestSambaExtras(t *testing.T) {
	st := &model.State{Shares: []model.Share{
		extrasShare("timemachine", true, 0, false),
		extrasShare("tm-capped", true, 500, false),
		extrasShare("bin", false, 0, true),
		extrasShare("both", true, 2000, true),
		smbShare("plain", model.AccessPublic, nil),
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
	if !strings.Contains(out, "[both]") || !strings.Contains(out, "\tvfs objects = catia fruit streams_xattr recycle\n") {
		t.Errorf("both: %s", out)
	}
}

func TestExtrasValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*model.Share)
		want string
	}{
		{"time machine on a public share", func(s *model.Share) { s.SMB.Access, s.SMB.Users = model.AccessPublic, nil }, "needs a signed-in user"},
		{"time machine on a secure share", func(s *model.Share) { s.SMB.Access = model.AccessSecure }, "needs a signed-in user"},
		{"negative size", func(s *model.Share) { s.SMB.TimeMachineMaxGB = -1 }, "between 1 and 1048576"},
		{"too large", func(s *model.Share) { s.SMB.TimeMachineMaxGB = model.MaxTimeMachineGB + 1 }, "between 1 and 1048576"},
		{"size without time machine", func(s *model.Share) { s.SMB.TimeMachine = false; s.SMB.TimeMachineMaxGB = 10 }, "Time Machine is off"},
	} {
		s := extrasShare("x", true, 0, false)
		tt.edit(&s)
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
	// The largest size and a recycle bin on a public share are fine.
	ok := extrasShare("x", true, model.MaxTimeMachineGB, false)
	pub := smbShare("y", model.AccessPublic, nil)
	pub.SMB.RecycleBin = true
	for _, s := range []model.Share{ok, pub} {
		if err := s.Validate(); err != nil {
			t.Errorf("%s: %v", s.Name, err)
		}
	}
}
