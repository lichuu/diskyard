package model

import (
	"strings"
	"testing"
)

func intp(i int) *int { return &i }

func validShare() Share {
	return Share{
		Name:    "media",
		Path:    "/mnt/media",
		Comment: "Films and series",
		SMB: SMB{
			Enabled: true, Browseable: true, Access: AccessPrivate,
			Users:     map[string]string{"alice": PermRW, "bob": PermRO},
			ForceUser: "media", ForceGroup: "users",
			CreateMask: "0664", DirectoryMask: "0775",
		},
		NFS: NFS{Enabled: true, FSID: 7, Clients: []NFSClient{
			{Host: "192.168.1.0/24", Squash: SquashRoot, AnonUID: intp(99), AnonGID: intp(100)},
		}},
	}
}

func TestValidShare(t *testing.T) {
	s := validShare()
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestShareValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Share)
		wantErr string // substring; "" means valid
	}{
		// names
		{"empty name", func(s *Share) { s.Name = "" }, "share name"},
		{"name with newline", func(s *Share) { s.Name = "a\nb" }, "share name"},
		{"name with CR", func(s *Share) { s.Name = "a\rb" }, "share name"},
		{"name with NUL", func(s *Share) { s.Name = "a\x00b" }, "share name"},
		{"name with closing bracket", func(s *Share) { s.Name = "a]b" }, "share name"},
		{"name with opening bracket", func(s *Share) { s.Name = "[a" }, "share name"},
		{"name with space", func(s *Share) { s.Name = "my share" }, "share name"},
		{"name with percent", func(s *Share) { s.Name = "a%U" }, "share name"},
		{"name with quote", func(s *Share) { s.Name = `a"b` }, "share name"},
		{"name with backslash", func(s *Share) { s.Name = `a\` }, "share name"},
		{"name with U+2028", func(s *Share) { s.Name = "a b" }, "share name"},
		{"name not UTF-8", func(s *Share) { s.Name = "a\xffb" }, "share name"},
		{"name starts with dot", func(s *Share) { s.Name = ".hidden" }, "share name"},
		{"name ends with dollar", func(s *Share) { s.Name = "admin$" }, "share name"},
		{"name too long", func(s *Share) { s.Name = strings.Repeat("a", 64) }, "share name"},
		{"name 63 chars", func(s *Share) { s.Name = strings.Repeat("a", 63) }, ""},
		{"name with dot dash underscore", func(s *Share) { s.Name = "my.share-2_x" }, ""},
		{"reserved global", func(s *Share) { s.Name = "global" }, "reserved"},
		{"reserved GLOBAL", func(s *Share) { s.Name = "GLOBAL" }, "reserved"},
		{"reserved Homes", func(s *Share) { s.Name = "Homes" }, "reserved"},
		{"reserved printers", func(s *Share) { s.Name = "pRiNtErS" }, "reserved"},

		// paths
		{"empty path", func(s *Share) { s.Path = "" }, "path is required"},
		{"relative path", func(s *Share) { s.Path = "mnt/media" }, "must start with /"},
		{"dot relative path", func(s *Share) { s.Path = "./media" }, "must start with /"},
		{"dotdot segment", func(s *Share) { s.Path = "/mnt/../etc" }, "write the path as"},
		{"dotdot at end", func(s *Share) { s.Path = "/mnt/media/.." }, "write the path as"},
		{"dot segment", func(s *Share) { s.Path = "/mnt/./media" }, "write the path as"},
		{"double slash", func(s *Share) { s.Path = "/mnt//media" }, "write the path as"},
		{"trailing slash", func(s *Share) { s.Path = "/mnt/media/" }, "write the path as"},
		{"root", func(s *Share) { s.Path = "/" }, "root"},
		{"path newline", func(s *Share) { s.Path = "/mnt/a\n[evil]" }, "control"},
		{"path CR", func(s *Share) { s.Path = "/mnt/a\rb" }, "control"},
		{"path NUL", func(s *Share) { s.Path = "/mnt/a\x00b" }, "control"},
		{"path tab", func(s *Share) { s.Path = "/mnt/a\tb" }, "control"},
		{"path DEL", func(s *Share) { s.Path = "/mnt/a\x7fb" }, "control"},
		{"path C1 NEL", func(s *Share) { s.Path = "/mnt/a\u0085b" }, "control"},
		{"path C1 CSI", func(s *Share) { s.Path = "/mnt/a\u009bb" }, "control"},
		{"path U+2028", func(s *Share) { s.Path = "/mnt/a b" }, "control"},
		{"path U+2029", func(s *Share) { s.Path = "/mnt/a b" }, "control"},
		{"path percent", func(s *Share) { s.Path = "/mnt/%U" }, "can't contain"},
		{"path quote", func(s *Share) { s.Path = `/mnt/"a"` }, "can't contain"},
		{"path backslash", func(s *Share) { s.Path = `/mnt/a\b` }, "can't contain"},
		{"path trailing backslash", func(s *Share) { s.Path = `/mnt/a\` }, "can't contain"},
		{"path trailing space", func(s *Share) { s.Path = "/mnt/media " }, "space"},
		{"path double space", func(s *Share) { s.Path = "/mnt/a  b" }, "two spaces"},
		{"comment double space", func(s *Share) { s.Comment = "a  b" }, "two spaces"},
		{"path not UTF-8", func(s *Share) { s.Path = "/mnt/\xff" }, "UTF-8"},
		{"path too long", func(s *Share) { s.Path = "/" + strings.Repeat("a", 1024) }, "longer"},
		{"path with space and unicode", func(s *Share) { s.Path = "/mnt/My Films/日本語 é" }, ""},
		{"path with brackets and hash", func(s *Share) { s.Path = "/mnt/a [b] #c ;d" }, ""},

		// comments
		{"comment newline", func(s *Share) { s.Comment = "a\nb = c" }, "control"},
		{"comment CR", func(s *Share) { s.Comment = "a\rb" }, "control"},
		{"comment NUL", func(s *Share) { s.Comment = "a\x00" }, "control"},
		{"comment U+2028", func(s *Share) { s.Comment = "a b" }, "control"},
		{"comment percent", func(s *Share) { s.Comment = "100%" }, "can't contain"},
		{"comment quote", func(s *Share) { s.Comment = `the "good" one` }, "can't contain"},
		{"comment backslash", func(s *Share) { s.Comment = `a\` }, "can't contain"},
		{"comment leading space", func(s *Share) { s.Comment = " a" }, "space"},
		{"comment trailing space", func(s *Share) { s.Comment = "a " }, "space"},
		{"comment not UTF-8", func(s *Share) { s.Comment = "\xfe" }, "UTF-8"},
		{"comment too long", func(s *Share) { s.Comment = strings.Repeat("a", 201) }, "longer"},
		{"comment empty", func(s *Share) { s.Comment = "" }, ""},
		{"comment brackets", func(s *Share) { s.Comment = "[global] ok; #fine" }, ""},

		// SMB
		{"unknown access", func(s *Share) { s.SMB.Access = "open" }, "unknown SMB access"},
		{"public with users", func(s *Share) { s.SMB.Access = AccessPublic }, "public share"},
		{"public no users", func(s *Share) { s.SMB.Access = AccessPublic; s.SMB.Users = nil }, ""},
		{"secure with ro user", func(s *Share) { s.SMB.Access = AccessSecure }, "read-write"},
		{"secure rw users", func(s *Share) { s.SMB.Access = AccessSecure; s.SMB.Users = map[string]string{"alice": PermRW} }, ""},
		{"private no users", func(s *Share) { s.SMB.Users = nil }, "at least one user"},
		{"private bad perm", func(s *Share) { s.SMB.Users["alice"] = "rwx" }, "unknown permission"},
		{"user newline", func(s *Share) { s.SMB.Users = map[string]string{"a\nb": PermRW} }, "user name \""},
		{"user group syntax", func(s *Share) { s.SMB.Users = map[string]string{"@admins": PermRW} }, "user name \""},
		{"user plus syntax", func(s *Share) { s.SMB.Users = map[string]string{"+users": PermRW} }, "user name \""},
		{"user uppercase", func(s *Share) { s.SMB.Users = map[string]string{"Alice": PermRW} }, "user name \""},
		{"user space", func(s *Share) { s.SMB.Users = map[string]string{"a b": PermRW} }, "user name \""},
		{"user percent", func(s *Share) { s.SMB.Users = map[string]string{"a%u": PermRW} }, "user name \""},
		{"user leading dash", func(s *Share) { s.SMB.Users = map[string]string{"-x": PermRW} }, "user name \""},
		{"force user injection", func(s *Share) { s.SMB.ForceUser = "root\n[x]" }, "force user"},
		{"force user quote", func(s *Share) { s.SMB.ForceUser = `"root"` }, "force user"},
		{"force group space", func(s *Share) { s.SMB.ForceGroup = "a b" }, "force group"},
		{"force group trailing backslash", func(s *Share) { s.SMB.ForceGroup = `users\` }, "force group"},
		{"mask three digits", func(s *Share) { s.SMB.CreateMask = "664" }, "create mask"},
		{"mask not octal", func(s *Share) { s.SMB.CreateMask = "0668" }, "create mask"},
		{"mask newline", func(s *Share) { s.SMB.DirectoryMask = "0775\n" }, "directory mask"},
		{"mask five digits", func(s *Share) { s.SMB.DirectoryMask = "00775" }, "directory mask"},
		{"disabled SMB ignores access", func(s *Share) { s.SMB = SMB{Access: "nonsense"} }, ""},

		// NFS
		{"nfs no clients", func(s *Share) { s.NFS.Clients = nil }, "at least one client"},
		{"nfs empty host", func(s *Share) { s.NFS.Clients[0].Host = "" }, "client is required"},
		{"nfs host star", func(s *Share) { s.NFS.Clients[0].Host = "*" }, ""},
		{"nfs host ipv4", func(s *Share) { s.NFS.Clients[0].Host = "192.168.1.20" }, ""},
		{"nfs host ipv6", func(s *Share) { s.NFS.Clients[0].Host = "fd00::1" }, ""},
		{"nfs host ipv6 cidr", func(s *Share) { s.NFS.Clients[0].Host = "fd00::/64" }, ""},
		{"nfs host name", func(s *Share) { s.NFS.Clients[0].Host = "nas.home.example" }, ""},
		{"nfs host wildcard", func(s *Share) { s.NFS.Clients[0].Host = "*.home.example" }, ""},
		{"nfs host bad cidr prefix", func(s *Share) { s.NFS.Clients[0].Host = "192.168.1.0/33" }, "network"},
		{"nfs host bad cidr addr", func(s *Share) { s.NFS.Clients[0].Host = "192.168.300.0/24" }, "network"},
		{"nfs host cidr junk", func(s *Share) { s.NFS.Clients[0].Host = "10.0.0.0/8(rw)" }, "network"},
		{"nfs host options injection", func(s *Share) { s.NFS.Clients[0].Host = "a(rw,no_root_squash)" }, "isn't an IP"},
		{"nfs host space", func(s *Share) { s.NFS.Clients[0].Host = "a b" }, "isn't an IP"},
		{"nfs host newline", func(s *Share) { s.NFS.Clients[0].Host = "a\nb" }, "isn't an IP"},
		{"nfs host newline with slash", func(s *Share) { s.NFS.Clients[0].Host = "a\n/etc *" }, "network"},
		{"nfs host netgroup", func(s *Share) { s.NFS.Clients[0].Host = "@trusted" }, "isn't an IP"},
		{"nfs host middle wildcard", func(s *Share) { s.NFS.Clients[0].Host = "a.*.example" }, "isn't an IP"},
		{"nfs host leading dash", func(s *Share) { s.NFS.Clients[0].Host = "-a" }, "isn't an IP"},
		{"nfs host ipv6 zone", func(s *Share) { s.NFS.Clients[0].Host = "fe80::1%eth0" }, "isn't an IP"},
		{"nfs host too long", func(s *Share) { s.NFS.Clients[0].Host = strings.Repeat("a.", 127) + "aa" }, "isn't an IP"},
		{"nfs duplicate client by case", func(s *Share) {
			s.NFS.Clients = []NFSClient{{Host: "nas.example", Squash: SquashRoot}, {Host: "NAS.example", Squash: SquashAll}}
		}, "listed twice"},
		{"nfs bad squash", func(s *Share) { s.NFS.Clients[0].Squash = "" }, "squash"},
		{"nfs negative anonuid", func(s *Share) { s.NFS.Clients[0].AnonUID = intp(-1) }, "anonuid"},
		{"nfs huge anongid", func(s *Share) { s.NFS.Clients[0].AnonGID = intp(4294967295) }, "anongid"},
		{"nfs max anongid", func(s *Share) { s.NFS.Clients[0].AnonGID = intp(4294967294) }, ""},
		{"nfs negative fsid", func(s *Share) { s.NFS.FSID = -1 }, "fsid"},
		{"nfs huge fsid", func(s *Share) { s.NFS.FSID = 2147483648 }, "fsid"},
		{"nfs zero fsid", func(s *Share) { s.NFS.FSID = 0 }, ""},
		{"disabled NFS ignores clients", func(s *Share) { s.NFS = NFS{Clients: []NFSClient{{Host: "bad host"}}} }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validShare()
			tt.mutate(&s)
			err := s.Validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("want valid, got %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("want error containing %q, got valid", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("want error containing %q, got %q", tt.wantErr, err)
			}
		})
	}
}

func TestValidateIsDeterministic(t *testing.T) {
	s := validShare()
	s.SMB.Users = map[string]string{"b-user": "x", "a-user": "y", "c-user": "z"}
	first := s.Validate().Error()
	for i := 0; i < 50; i++ {
		if got := s.Validate().Error(); got != first {
			t.Fatalf("message changed between runs: %q then %q", first, got)
		}
	}
	if !strings.Contains(first, "a-user") {
		t.Fatalf("want the first user in order named, got %q", first)
	}
}

func TestStateValidate(t *testing.T) {
	other := func(name, path string, fsid int) Share {
		s := validShare()
		s.Name, s.Path, s.NFS.FSID = name, path, fsid
		return s
	}
	tests := []struct {
		name    string
		shares  []Share
		wantErr string
	}{
		{"empty", nil, ""},
		{"two distinct", []Share{validShare(), other("photos", "/mnt/photos", 8)}, ""},
		{"duplicate name", []Share{validShare(), other("media", "/mnt/photos", 8)}, "used twice"},
		{"duplicate name by case", []Share{validShare(), other("MEDIA", "/mnt/photos", 8)}, "used twice"},
		{"duplicate nfs path", []Share{validShare(), other("photos", "/mnt/media", 8)}, "export"},
		{"duplicate fsid", []Share{validShare(), other("photos", "/mnt/photos", 7)}, "same fsid"},
		{"zero fsids do not clash", []Share{other("a", "/mnt/a", 0), other("b", "/mnt/b", 0)}, ""},
		{"same path smb only is fine", func() []Share {
			b := other("photos", "/mnt/media", 0)
			b.NFS.Enabled = false
			return []Share{validShare(), b}
		}(), ""},
		{"invalid share names the share", []Share{other("bad", "relative", 0)}, `share "bad"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := State{Shares: tt.shares}
			err := st.Validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("want valid, got %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func TestFindAndSharesUsing(t *testing.T) {
	a := validShare()
	b := validShare()
	b.Name, b.Path, b.NFS.FSID = "Archive", "/mnt/archive", 9
	b.SMB.Users = map[string]string{"bob": PermRW}
	st := State{Shares: []Share{a, b}}
	if st.Find("ARCHIVE") != 1 || st.Find("nope") != -1 {
		t.Fatal("Find is not case-insensitive or found a missing share")
	}
	if got := strings.Join(st.SharesUsing("bob"), ","); got != "Archive,media" {
		t.Fatalf("SharesUsing(bob) = %q", got)
	}
	if got := st.SharesUsing("carol"); len(got) != 0 {
		t.Fatalf("SharesUsing(carol) = %v", got)
	}
}

// The host people type before a share's name is only ever shown or copied,
// never run: it just has to be one host.
func TestValidateShareHost(t *testing.T) {
	for _, ok := range []string{"nas", "files.example.com", "192.0.2.7", "Nas-1", strings.Repeat("n", 253)} {
		if err := ValidateShareHost(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "nas one", "files/example", "nas\x01x", strings.Repeat("n", 254)} {
		if err := ValidateShareHost(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
