package adopt

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"diskyard/internal/model"
)

func TestParseExports(t *testing.T) {
	data := "# a comment\n" +
		"\n" +
		"/srv/media 192.0.2.0/24(rw,sync,no_subtree_check) nas.example.com\n" +
		"/srv/My\\040Films  -ro,async  *(no_root_squash)  \"192.0.2.9\"(rw)  # trailing comment\n" +
		"/srv/long \\\n" +
		"    192.0.2.1(rw) \\\n" +
		"    192.0.2.2\n" +
		"/srv/\"quoted path\" (rw)\n" +
		"relative 192.0.2.1\n" +
		"/srv/bad 192.0.2.1(rw\n" +
		"/srv/none\n" +
		"/srv/esc\\09x 192.0.2.1\n" +
		"/srv/open \"192.0.2.1\n" +
		"/srv/after 192.0.2.3\r\n"
	got, err := ParseExports([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		path, err  string
		line, last int
		defaults   []string
		clients    []ExportClient
	}
	want := []row{
		{path: "/srv/media", line: 3, last: 3, defaults: []string{}, clients: []ExportClient{{"192.0.2.0/24", []string{"rw", "sync", "no_subtree_check"}}, {"nas.example.com", []string{}}}},
		{path: "/srv/My Films", line: 4, last: 4, defaults: []string{"ro", "async"}, clients: []ExportClient{{"*", []string{"no_root_squash"}}, {"192.0.2.9", []string{"rw"}}}},
		{path: "/srv/long", line: 5, last: 7, defaults: []string{}, clients: []ExportClient{{"192.0.2.1", []string{"rw"}}, {"192.0.2.2", []string{}}}},
		{path: "/srv/quoted path", line: 8, last: 8, defaults: []string{}, clients: []ExportClient{{"", []string{"rw"}}}},
		{path: "relative", err: "isn't an absolute path", line: 9, last: 9},
		{path: "/srv/bad", err: "unbalanced brackets", line: 10, last: 10},
		{path: "/srv/none", err: "no client", line: 11, last: 11},
		{err: "isn't an octal escape", line: 12, last: 12},
		{err: "quote isn't closed", line: 13, last: 13},
		{path: "/srv/after", line: 14, last: 14, defaults: []string{}, clients: []ExportClient{{"192.0.2.3", []string{}}}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d exports: %+v", len(got), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Line != w.line || g.LastLine != w.last {
			t.Errorf("%d: lines %d-%d, want %d-%d", i, g.Line, g.LastLine, w.line, w.last)
		}
		if w.err != "" {
			if !strings.Contains(g.Err, w.err) {
				t.Errorf("%d: error %q, want %q", i, g.Err, w.err)
			}
			if w.path != "" && g.Path != w.path {
				t.Errorf("%d: path %q", i, g.Path)
			}
			continue
		}
		if g.Err != "" || g.Path != w.path || !reflect.DeepEqual(g.Defaults, w.defaults) || !reflect.DeepEqual(g.Clients, w.clients) {
			t.Errorf("%d: got %+v, want %+v", i, g, w)
		}
	}
}

func TestParseExportsLimits(t *testing.T) {
	if _, err := ParseExports(make([]byte, maxExportsBytes+1)); err == nil {
		t.Error("an oversized file was read")
	}
	many := strings.Repeat("/srv/x 192.0.2.1\n", maxExportLines+5)
	got, err := ParseExports([]byte(many))
	if err == nil || len(got) != maxExportLines {
		t.Errorf("%d exports, %v", len(got), err)
	}
	clients := "/srv/x" + strings.Repeat(" 192.0.2.1", maxExportClients+1)
	if got, _ := ParseExports([]byte(clients)); len(got) != 1 || !strings.Contains(got[0].Err, "more than") {
		t.Errorf("too many clients: %+v", got)
	}
	long := "/srv/x " + strings.Repeat("a", maxExportTokenLen+1)
	if got, _ := ParseExports([]byte(long)); len(got) != 1 || !strings.Contains(got[0].Err, "longer than") {
		t.Errorf("long token: %+v", got)
	}
	if got, _ := ParseExports([]byte("/srv/\xff 192.0.2.1")); len(got) != 1 || !strings.Contains(got[0].Err, "UTF-8") {
		t.Errorf("bad UTF-8: %+v", got)
	}
}

// Whatever the input, the parser neither panics nor returns an export
// without an error whose path is not absolute or not UTF-8.
func FuzzParseExports(f *testing.F) {
	for _, s := range []string{"/srv/a 192.0.2.1(rw)", "/a\\040b -ro *(rw) \\\n x", "\"/a\" \"(rw)\"", "/a (", "/a\\", "#", "/a \"b"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		list, _ := ParseExports(data)
		for _, e := range list {
			if e.Err != "" {
				continue
			}
			if !strings.HasPrefix(e.Path, "/") || !utf8.ValidString(e.Path) || len(e.Clients) == 0 || e.Line < 1 || e.LastLine < e.Line {
				t.Fatalf("bad export %+v from %q", e, data)
			}
		}
	})
}

const testparmOut = `# Global parameters
[global]
	workgroup = WORKGROUP
	server role = standalone server


[homes]
	browseable = No
	read only = No

[media]
	comment = Films
	path = /srv/media
	valid users = alice, bob
	write list = alice
	hide dot files = No
	veto files = /._*/.DS_Store/
	vfs objects = recycle fruit
	recycle:repository = .bin
	fruit:metadata = stream

[printers]
	path = /var/spool/samba
	printable = Yes
`

func TestParseTestparm(t *testing.T) {
	secs, err := ParseTestparm(testparmOut)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range secs {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "global,homes,media,printers" {
		t.Fatalf("sections %v", names)
	}
	if v, _ := secs[2].Get("valid users"); v != "alice, bob" {
		t.Errorf("valid users %q", v)
	}
	for _, bad := range []string{"no section = 1", "[a]\nnot a parameter", "\xff", strings.Repeat("x", maxTestparmBytes+1)} {
		if _, err := ParseTestparm(bad); err == nil {
			t.Errorf("%.40q was read", bad)
		}
	}
}

func FuzzParseTestparm(f *testing.F) {
	f.Add(testparmOut)
	f.Add("[a]\nb = c\n")
	f.Fuzz(func(t *testing.T, out string) {
		secs, err := ParseTestparm(out)
		if err == nil && len(out) > maxTestparmBytes {
			t.Fatal("oversized output read")
		}
		for _, s := range secs {
			for _, p := range s.Params {
				if p.Name != strings.ToLower(p.Name) {
					t.Fatalf("name %q not lower case", p.Name)
				}
			}
		}
	})
}

func TestScanConf(t *testing.T) {
	conf := "[global]\n" + // 1
		"\tinclude = /etc/samba/extra.conf\n" + // 2
		"; [commented]\n" + // 3
		"[media]\n" + // 4
		"\tpath = /srv/media\n" + // 5
		"\tcomment = long \\\n" + // 6
		"\t  comment\n" + // 7
		"\n" + // 8
		"# trailing comment\n" + // 9
		"include = /etc/samba/diskyard.conf\n" + // 10
		"[ photos ]\n" + // 11
		"\tpath = /srv/photos\n" // 12
	secs, incs := ScanConf([]byte(conf), "/etc/samba/smb.conf")
	want := []Located{
		{Name: "global", File: "/etc/samba/smb.conf", First: 1, Last: 1},
		{Name: "media", File: "/etc/samba/smb.conf", First: 4, Last: 7},
		{Name: "photos", File: "/etc/samba/smb.conf", First: 11, Last: 12},
	}
	if !reflect.DeepEqual(secs, want) {
		t.Errorf("sections %+v", secs)
	}
	if !reflect.DeepEqual(incs, []Include{{"/etc/samba/extra.conf", 2}, {"/etc/samba/diskyard.conf", 10}}) {
		t.Errorf("includes %+v", incs)
	}
	if want[1].Lines() != "4-7" || (Located{First: 3, Last: 3}).Lines() != "3" {
		t.Error("Lines")
	}
}

func FuzzScanConf(f *testing.F) {
	f.Add([]byte("[a]\npath = /x\ninclude = /y\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		secs, _ := ScanConf(data, "f")
		for _, s := range secs {
			if s.First < 1 || s.Last < s.First {
				t.Fatalf("bad section %+v", s)
			}
		}
	})
}

func section(name string, params ...string) Section {
	s := Section{Name: name}
	for i := 0; i+1 < len(params); i += 2 {
		s.Params = append(s.Params, Param{params[i], params[i+1]})
	}
	return s
}

func TestSpecial(t *testing.T) {
	for _, s := range []Section{section("global"), section("Homes"), section("printers"), section("print$"), section("lab", "printable", "Yes")} {
		if Special(s) == "" {
			t.Errorf("[%s] is not special", s.Name)
		}
	}
	if Special(section("media", "path", "/srv/media")) != "" {
		t.Error("[media] is special")
	}
}

func TestFromSamba(t *testing.T) {
	tests := []struct {
		name     string
		sec      Section
		status   string
		check    func(c *Candidate) bool
		contains string // in problems, dropped, replaced or notes
	}{
		{"private", section("media", "path", "/srv/media/", "valid users", "alice, bob", "write list", "alice", "hide dot files", "No", "veto files", "/._*/"),
			StatusReady, func(c *Candidate) bool {
				s := c.Share.SMB
				return c.Share.Path == "/srv/media" && s.Access == model.AccessPrivate && s.Users["alice"] == "rw" && s.Users["bob"] == "ro" &&
					s.Extra["hide dot files"] == "no" && s.Extra["veto files"] == "/._*/"
			}, ""},
		{"writable private", section("w", "path", "/srv/w", "read only", "No", "valid users", "alice bob", "read list", "bob"),
			StatusReady, func(c *Candidate) bool { return c.Share.SMB.Users["alice"] == "rw" && c.Share.SMB.Users["bob"] == "ro" }, ""},
		{"public", section("p", "path", "/srv/p", "guest ok", "Yes", "read only", "No"),
			StatusReady, func(c *Candidate) bool { return c.Share.SMB.Access == model.AccessPublic }, ""},
		{"secure", section("s", "path", "/srv/s", "guest ok", "Yes", "write list", "alice"),
			StatusReady, func(c *Candidate) bool {
				return c.Share.SMB.Access == model.AccessSecure && c.Share.SMB.Users["alice"] == "rw"
			}, ""},
		{"hidden, masks, force", section("h", "path", "/srv/h", "valid users", "alice", "browseable", "No", "create mask", "0664", "directory mask", "775", "force user", "media", "force group", "+users"),
			StatusReady, func(c *Candidate) bool {
				s := c.Share.SMB
				return !s.Browseable && s.CreateMask == "0664" && s.DirectoryMask == "0775" && s.ForceUser == "media" && s.ForceGroup == "users"
			}, ""},
		{"presets", section("x", "path", "/srv/x", "valid users", "alice", "vfs objects", "full_audit acl_xattr recycle", "recycle:repository", ".bin", "full_audit:success", "all", "map acl inherit", "No"),
			StatusReady, func(c *Candidate) bool {
				s := c.Share.SMB
				return s.RecycleBin && s.WindowsACLs && s.Audit && len(c.Replaced) == 3 && s.Extra == nil
			}, "recycle:repository = .bin (replaced by the recycle bin setting)"},
		{"module option without the module", section("x", "path", "/srv/x", "valid users", "alice", "recycle:repository", ".bin"),
			StatusReady, nil, "is ignored because the recycle module isn't loaded"},
		{"fruit", section("m", "path", "/srv/m", "valid users", "alice", "vfs objects", "catia fruit streams_xattr", "fruit:metadata", "stream", "fstype", "NTFS"),
			StatusPartial, func(c *Candidate) bool { return len(c.Dropped) == 5 }, "vfs module fruit"},
		{"time machine", section("tm", "path", "/srv/tm", "valid users", "alice", "write list", "alice", "vfs objects", "catia fruit streams_xattr",
			"fruit:time machine", "Yes", "fruit:time machine max size", "1T", "fruit:metadata", "netatalk"),
			StatusPartial, func(c *Candidate) bool {
				s := c.Share.SMB
				return s.TimeMachine && s.TimeMachineMaxGB == 1024 && len(c.Replaced) == 1 && len(c.Dropped) == 1 && c.Dropped[0] == "vfs module catia"
			}, "fruit:metadata = netatalk (replaced by the Time Machine setting)"},
		{"time machine without fruit loaded", section("tm", "path", "/srv/tm", "valid users", "alice", "fruit:time machine", "yes"),
			StatusPartial, func(c *Candidate) bool { return !c.Share.SMB.TimeMachine }, "fruit:time machine = yes"},
		{"time machine size in odd units", section("tm", "path", "/srv/tm", "valid users", "alice", "vfs objects", "fruit streams_xattr",
			"fruit:time machine", "yes", "fruit:time machine max size", "1500M"),
			StatusBlocked, nil, "whole GB"},
		{"unknown module", section("m", "path", "/srv/m", "valid users", "alice", "vfs objects", "shell_snap"),
			StatusBlocked, nil, "vfs module shell_snap"},
		{"unknown module option", section("m", "path", "/srv/m", "valid users", "alice", "worm:grace_period", "10"),
			StatusBlocked, nil, "a module option that isn't supported"},
		{"dangerous", section("d", "path", "/srv/d", "valid users", "alice", "root preexec", "/bin/sh -c 'id'"),
			StatusBlocked, nil, "can run programs"},
		{"unrepresentable", section("d", "path", "/srv/d", "valid users", "alice", "oplock break wait time", "5"),
			StatusBlocked, nil, "which isn't supported."},
		{"value with %", section("d", "path", "/srv/d", "valid users", "alice", "veto files", "/%U/"),
			StatusBlocked, nil, "which isn't supported: "},
		{"no path", section("d", "valid users", "alice"), StatusBlocked, nil, "no path"},
		{"anyone with a password", section("d", "path", "/srv/d"), StatusBlocked, nil, "no valid users list"},
		{"group in valid users", section("d", "path", "/srv/d", "valid users", "@staff"), StatusBlocked, nil, "not groups or patterns"},
		{"substitution in valid users", section("d", "path", "/srv/d", "valid users", "%S"), StatusBlocked, nil, "not groups or patterns"},
		{"guest and users", section("d", "path", "/srv/d", "guest ok", "Yes", "valid users", "alice"), StatusBlocked, nil, "and also lists valid users"},
		{"guest only", section("d", "path", "/srv/d", "guest ok", "Yes", "guest only", "Yes"), StatusBlocked, nil, "guest only = yes. Use public access"},
		{"write list outside valid users", section("d", "path", "/srv/d", "valid users", "alice", "write list", "alice carol"),
			StatusReady, nil, "carol is in write list or read list but not in valid users"},
		{"preset value differs", section("x", "path", "/srv/x", "valid users", "alice", "vfs objects", "acl_xattr", "store dos attributes", "No"),
			StatusReady, nil, "(Windows permissions set it to yes)"},
		{"enum synonym", section("x", "path", "/srv/x", "valid users", "alice", "server smb encrypt", "No"),
			StatusReady, func(c *Candidate) bool { return c.Share.SMB.Extra["server smb encrypt"] == "off" }, ""},
	}
	for _, tt := range tests {
		c := FromSamba(tt.sec)
		if got := c.Status(); got != tt.status {
			t.Errorf("%s: status %s, want %s (problems %q, dropped %q)", tt.name, got, tt.status, c.Problems, c.Dropped)
		}
		if tt.check != nil && !tt.check(c) {
			t.Errorf("%s: got %+v", tt.name, c)
		}
		all := strings.Join(append(append(append(append([]string{}, c.Problems...), c.Dropped...), c.Replaced...), c.Notes...), "\n")
		if tt.contains != "" && !strings.Contains(all, tt.contains) {
			t.Errorf("%s: %q not in\n%s", tt.name, tt.contains, all)
		}
		if c.Status() != StatusBlocked {
			if err := c.Share.Validate(); err != nil {
				t.Errorf("%s: an importable share does not validate: %v", tt.name, err)
			}
		}
	}
}

func TestSizeGB(t *testing.T) {
	for v, want := range map[string]int{"500G": 500, "500g": 500, "2T": 2048, "1P": 1048576, "1048576M": 1024, "536870912000": 500,
		"1500M": 0, "0G": 0, "": 0, "G": 0, "2P": 0, "-1G": 0, "1.5T": 0, "18446744073709551615P": 0} {
		got, ok := sizeGB(v)
		if got != want || ok != (want > 0) {
			t.Errorf("%q: %d %v, want %d", v, got, ok, want)
		}
	}
}

func export(line string) Export {
	list, _ := ParseExports([]byte(line))
	return list[0]
}

func TestFromExport(t *testing.T) {
	tests := []struct {
		line     string
		status   string
		clients  []model.NFSClient
		fsid     int
		contains string
	}{
		{"/srv/a 192.0.2.0/24(rw,sync,no_subtree_check)", StatusReady,
			[]model.NFSClient{{Host: "192.0.2.0/24", Squash: model.SquashRoot}}, 0, ""},
		{"/srv/a 192.0.2.0/255.255.255.0(ro,async,all_squash,anonuid=1000,anongid=100) nas.example.com(rw,no_root_squash)", StatusReady,
			[]model.NFSClient{{Host: "192.0.2.0/24", ReadOnly: true, Async: true, Squash: model.SquashAll, AnonUID: intp(1000), AnonGID: intp(100)},
				{Host: "nas.example.com", Squash: model.SquashNone}}, 0, ""},
		{"/srv/a -rw,fsid=7 192.0.2.1 192.0.2.2(ro)", StatusReady,
			[]model.NFSClient{{Host: "192.0.2.1", Squash: model.SquashRoot}, {Host: "192.0.2.2", ReadOnly: true, Squash: model.SquashRoot}}, 7, ""},
		{"/srv/a 192.0.2.1(rw,no_root_squash,all_squash)", StatusReady,
			[]model.NFSClient{{Host: "192.0.2.1", Squash: model.SquashAll}}, 0, ""},
		{"/srv/a (rw)", StatusReady, []model.NFSClient{{Host: "*", Squash: model.SquashRoot}}, 0, "means everyone. Imported as *"},
		{"/srv/a 192.0.2.1(rw,insecure,crossmnt)", StatusPartial, nil, 0, "insecure (clients on ports above 1024 are refused)"},
		{"/srv/a @trusted(rw)", StatusBlocked, nil, 0, "netgroup"},
		{"/srv/a gss/krb5(rw)", StatusBlocked, nil, 0, "Kerberos"},
		{"/srv/a 192.0.2.1(rw,sec=krb5p)", StatusBlocked, nil, 0, "Kerberos"},
		{"/srv/a 192.0.2.1(rw,fsid=root)", StatusBlocked, nil, 0, "fsid=root"},
		{"/srv/a 192.0.2.1(fsid=1) 192.0.2.2(fsid=2)", StatusBlocked, nil, 0, "different fsid"},
		{"/srv/a 192.0.2.1(anonuid=-1)", StatusBlocked, nil, 0, "isn't a valid number"},
		{"/srv/a 192.0.2.1(refer=/x@nfs.example.com)", StatusBlocked, nil, 0, "isn't supported"},
		{"/srv/a bad_host!(rw)", StatusBlocked, nil, 0, "isn't a valid address"},
		{"/srv/a 192.0.2.1(rw", StatusBlocked, nil, 0, "Couldn't read line 1"},
	}
	for _, tt := range tests {
		c := FromExport(export(tt.line), "/etc/exports")
		if got := c.Status(); got != tt.status {
			t.Errorf("%s: status %s, want %s (problems %q dropped %q)", tt.line, got, tt.status, c.Problems, c.Dropped)
		}
		if tt.clients != nil && !reflect.DeepEqual(c.Share.NFS.Clients, tt.clients) {
			t.Errorf("%s: clients %+v", tt.line, c.Share.NFS.Clients)
		}
		if c.Share.NFS.FSID != tt.fsid {
			t.Errorf("%s: fsid %d", tt.line, c.Share.NFS.FSID)
		}
		all := strings.Join(append(append(append([]string{}, c.Problems...), c.Dropped...), c.Notes...), "\n")
		if tt.contains != "" && !strings.Contains(all, tt.contains) {
			t.Errorf("%s: %q not in\n%s", tt.line, tt.contains, all)
		}
		if c.Status() == StatusReady {
			sh := c.Share
			sh.Name = "x"
			if err := sh.Validate(); err != nil {
				t.Errorf("%s: a ready export does not validate: %v", tt.line, err)
			}
		}
	}
}

func intp(i int) *int { return &i }

func TestExportName(t *testing.T) {
	taken := map[string]bool{"media": true, "media-2": true}
	for p, want := range map[string]string{"/srv/media": "media-3", "/srv/My Films": "My-Films", "/": "export", "/srv/.hidden": "hidden", "/srv/日本": "export"} {
		if got := ExportName(p, taken); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
		if !model.ValidName(ExportName(p, taken)) {
			t.Errorf("%s: name %q is not valid", p, ExportName(p, taken))
		}
	}
	if got := ExportName("/srv/"+strings.Repeat("a", 80), nil); len(got) > 63 || !model.ValidName(got) {
		t.Errorf("long name %q", got)
	}
}
