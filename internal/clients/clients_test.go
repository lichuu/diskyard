package clients

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"diskyard/internal/system"
)

// fakeRunner returns one canned result and records every call.
type fakeRunner struct {
	missing bool
	res     system.Result
	err     error
	calls   [][]string
	stdins  []string
}

func (f *fakeRunner) Has(tool string) bool { return !f.missing && tool == "smbstatus" }

func (f *fakeRunner) Run(_ context.Context, tool string, args []string, stdin string) (system.Result, error) {
	f.calls = append(f.calls, append([]string{tool}, args...))
	f.stdins = append(f.stdins, stdin)
	return f.res, f.err
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// nfsFixture loads testdata/nfsd into a MapFS rooted at /proc/fs/nfsd.
func nfsFixture(t *testing.T) MapFS {
	t.Helper()
	m := MapFS{Files: map[string]string{}, Errs: map[string]error{}}
	root := filepath.Join("testdata", "nfsd")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		b, err := os.ReadFile(p)
		m.Files["/proc/fs/nfsd/"+filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

var noNFS = MapFS{}

func intp(n int) *int { return &n }

func source(t *testing.T, rep Report, name string) Source {
	t.Helper()
	for _, s := range rep.Sources {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no source %q in %+v", name, rep.Sources)
	return Source{}
}

func TestSMBSessions(t *testing.T) {
	r := &fakeRunner{res: system.Result{Stdout: fixture(t, "smbstatus-sessions.json")}}
	rep := Probe(context.Background(), r, noNFS)
	if s := source(t, rep, "smb"); !s.Available || s.Error != "" {
		t.Fatalf("smb source: %+v", s)
	}
	want := []SMBSession{
		{
			User: "alice", Address: "192.0.2.21", Protocol: "SMB3_11", Signed: true,
			Shares: []SMBShare{
				{Name: "documents", Since: "2026-12-06T09:05:43+01:00"},
				{Name: "media", Since: "2026-12-06T09:02:11+01:00"},
			},
			// holiday.mkv (open twice), budget.ods and the share's root.
			OpenFiles: 3,
		},
		{
			// Same smbd process as alice, other user: none of her files.
			// Session "partial" plus an encrypted, signed share.
			User: "bob", Address: "192.0.2.21", Protocol: "SMB3_11", Encrypted: true, Signed: true,
			Shares:    []SMBShare{{Name: "backups", Since: "2026-12-06T09:58:02+01:00"}},
			OpenFiles: 0,
		},
		{
			User: "bob", Address: "2001:db8:10::45", Protocol: "SMB3_11", Encrypted: true,
			Shares: []SMBShare{
				{Name: "documents", Since: "2026-12-06T09:40:57+01:00"},
				{Name: "scans", Since: "2026-12-06T09:41:12+01:00"},
			},
			OpenFiles: 1,
		},
		{
			User: "nobody", Address: "192.0.2.40", ClientName: "SCANNER-2F", Protocol: "NT1",
			Shares: []SMBShare{{Name: "scans", Since: "2026-12-06T10:01:33+01:00"}},
		},
	}
	if !reflect.DeepEqual(rep.SMB, want) {
		got, _ := json.MarshalIndent(rep.SMB, "", "  ")
		t.Fatalf("got\n%s", got)
	}
}

func TestCommandLine(t *testing.T) {
	r := &fakeRunner{res: system.Result{Stdout: fixture(t, "smbstatus-idle.json")}}
	Probe(context.Background(), r, noNFS)
	if want := [][]string{{"smbstatus", "--json"}}; !reflect.DeepEqual(r.calls, want) {
		t.Fatalf("ran %q, want %q", r.calls, want)
	}
	if r.stdins[0] != "" {
		t.Fatalf("stdin %q", r.stdins[0])
	}
}

func TestSMBIdle(t *testing.T) {
	r := &fakeRunner{res: system.Result{Stdout: fixture(t, "smbstatus-idle.json")}}
	rep := Probe(context.Background(), r, noNFS)
	if s := source(t, rep, "smb"); !s.Available || s.Error != "" {
		t.Fatalf("smb source: %+v", s)
	}
	if rep.SMB == nil || len(rep.SMB) != 0 {
		t.Fatalf("smb: %#v", rep.SMB)
	}
	// Sections left out altogether, or null, also mean nobody.
	for _, out := range []string{`{"version":"4.17.0"}`, `{"sessions":null,"tcons":null,"open_files":null}`} {
		r.res.Stdout = out
		if s := source(t, Probe(context.Background(), r, noNFS), "smb"); !s.Available {
			t.Fatalf("%s: %+v", out, s)
		}
	}
}

func TestSMBNotAvailable(t *testing.T) {
	cases := []struct {
		name string
		r    *fakeRunner
		want string
	}{
		{"missing", &fakeRunner{missing: true}, msgSambaMissing},
		{"too old, popt", &fakeRunner{res: system.Result{Stderr: "Invalid option --json: unknown option\n", Code: 1}}, msgSambaOld},
		{"too old, usage", &fakeRunner{res: system.Result{Stderr: "Usage: smbstatus [OPTION...]\n  -p, --processes\n", Code: 1}}, msgSambaOld},
		{"not running, error", &fakeRunner{res: system.Result{Stderr: "Can't initialise locking module - exiting\n", Code: 1}},
			msgSambaStopped + " (smbstatus said: Can't initialise locking module - exiting)"},
		{"not running, silent", &fakeRunner{res: system.Result{}}, msgSambaStopped},
		{"run error", &fakeRunner{err: errors.New("smbstatus did not finish within 30s")}, "Could not run smbstatus: smbstatus did not finish within 30s"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := Probe(context.Background(), c.r, noNFS)
			s := source(t, rep, "smb")
			if s.Available || s.Error != c.want {
				t.Fatalf("got %+v, want error %q", s, c.want)
			}
			if rep.SMB == nil || len(rep.SMB) != 0 {
				t.Fatalf("smb: %#v", rep.SMB)
			}
		})
	}
}

func TestSMBTooLarge(t *testing.T) {
	big := `{"pad":"` + strings.Repeat("x", maxSMBOutput) + `"}`
	s := source(t, Probe(context.Background(), &fakeRunner{res: system.Result{Stdout: big}}, noNFS), "smb")
	if s.Available || !strings.Contains(s.Error, "more than 8 MiB") {
		t.Fatalf("%+v", s)
	}
}

func TestSMBSessionCap(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"sessions":{`)
	for i := 0; i < maxSessions+5; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"` + strconv.Itoa(i) + `":{"username":"u","hostname":"ipv4:192.0.2.1:1"}`)
	}
	b.WriteString(`}}`)
	rep := Probe(context.Background(), &fakeRunner{res: system.Result{Stdout: b.String()}}, noNFS)
	if len(rep.SMB) != maxSessions {
		t.Fatalf("%d sessions", len(rep.SMB))
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "Only the first 1024 SMB sessions") {
		t.Fatalf("notes %q", rep.Notes)
	}
}

func TestSMBAddress(t *testing.T) {
	cases := []struct{ hostname, remote, want string }{
		{"ipv4:192.0.2.5:445", "", "192.0.2.5"},
		{"ipv6:2001:db8::5:51234", "", "2001:db8::5"},
		{"ipv6:::ffff:192.0.2.6:51234", "", "192.0.2.6"},
		{"ipv6:2001:0db8:0000::0005:1", "", "2001:db8::5"},
		{"", "192.0.2.7", "192.0.2.7"},
		{"garbage\x01", "", "garbage\uFFFD"},
	}
	for _, c := range cases {
		if got := smbAddress(c.hostname, c.remote); got != c.want {
			t.Errorf("smbAddress(%q, %q) = %q, want %q", c.hostname, c.remote, got, c.want)
		}
	}
}

func TestSMBOddValues(t *testing.T) {
	// Not yet signed in, uid as a string, a time with a +0100 offset, a
	// tcon for a session that is not listed, an entry that is not an object.
	out := `{"sessions":{"1":{"session_id":1,"server_id":{"pid":10},"uid":"-1","username":"-1",
		"hostname":"ipv4:192.0.2.9:4","session_dialect":"SMB3_00","encryption":"none"},
		"2":42},
		"tcons":{"a":{"service":"media","session_id":"1","connected_at":"2026-12-06T10:00:00.5+0100"},
		"b":{"service":"other","session_id":"99"},"c":{"service":"ipc$","session_id":"1"}},
		"open_files":{"/x":{"opens":{"10/1":{"server_id":{"pid":"10"},"uid":-1},"bad":7}}}}`
	rep := Probe(context.Background(), &fakeRunner{res: system.Result{Stdout: out}}, noNFS)
	want := []SMBSession{{User: "", Address: "192.0.2.9", Protocol: "SMB3_00",
		Shares: []SMBShare{{Name: "media", Since: "2026-12-06T10:00:00+01:00"}}, OpenFiles: 1}}
	if !reflect.DeepEqual(rep.SMB, want) {
		t.Fatalf("got %+v", rep.SMB)
	}
}

func TestSMBHostileInput(t *testing.T) {
	full := fixture(t, "smbstatus-sessions.json")
	// Every cut of real output is either rejected or read; never a panic,
	// and a rejected one never claims to be available.
	for i := 0; i < len(full); i += 7 {
		rep := Probe(context.Background(), &fakeRunner{res: system.Result{Stdout: full[:i]}}, noNFS)
		if s := source(t, rep, "smb"); s.Available == (s.Error != "") || (!s.Available && len(rep.SMB) != 0) {
			t.Fatalf("cut at %d: %+v with %d sessions", i, s, len(rep.SMB))
		}
	}
	for _, out := range []string{
		"{", "[]", `"x"`, "null", `{"sessions":[]}`, `{"sessions":{"1":{}}`, `{"sessions":{}}{}`,
		`{"sessions":{"1":{"username":"` + "\xff\xfe\x00" + `"}}}`,
		strings.Repeat(`{"a":`, 20000) + "1" + strings.Repeat("}", 20000),
		`{"open_files":{"/f":{"opens":[1,2,3]}}}`,
		"not json at all",
	} {
		rep := Probe(context.Background(), &fakeRunner{res: system.Result{Stdout: out}}, noNFS)
		if rep.SMB == nil {
			t.Fatalf("%.40q: nil list", out)
		}
	}
}

func TestNFSClients(t *testing.T) {
	rep := Probe(context.Background(), &fakeRunner{missing: true}, nfsFixture(t))
	if s := source(t, rep, "nfs"); !s.Available || s.Error != "" {
		t.Fatalf("nfs source: %+v", s)
	}
	want := []NFSClient{
		{Address: "192.0.2.31", Name: "Linux NFSv4.2 media-box", MinorVersion: intp(2), State: "confirmed"},
		{Address: "2001:db8:20::7", Name: `Linux NFSv4.1 café-"lab"\pc`, MinorVersion: intp(1), State: "courtesy"},
	}
	if !reflect.DeepEqual(rep.NFS, want) {
		got, _ := json.MarshalIndent(rep.NFS, "", "  ")
		t.Fatalf("got\n%s", got)
	}
	notes := strings.Join(rep.Notes, "\n")
	if !strings.Contains(notes, NoteNFSv4Only) || !strings.Contains(notes, NoteNFSOpenFiles) {
		t.Fatalf("notes %q", rep.Notes)
	}
}

func TestNFSNotLoaded(t *testing.T) {
	rep := Probe(context.Background(), &fakeRunner{missing: true}, noNFS)
	s := source(t, rep, "nfs")
	if s.Available || s.Error != "The NFS server is not loaded on this host, so no NFS clients can be connected." {
		t.Fatalf("%+v", s)
	}
	if rep.NFS == nil || len(rep.NFS) != 0 || !strings.Contains(strings.Join(rep.Notes, "\n"), NoteNFSv4Only) {
		t.Fatalf("%+v", rep)
	}
	// Loaded, but no client list (nfsd filesystem not mounted, or old kernel).
	s = source(t, Probe(context.Background(), &fakeRunner{missing: true}, MapFS{Files: map[string]string{"/proc/fs/nfsd/": ""}}), "nfs")
	if s.Available || !strings.Contains(s.Error, "client list is not available") {
		t.Fatalf("%+v", s)
	}
	// Running with nobody connected.
	s = source(t, Probe(context.Background(), &fakeRunner{missing: true}, MapFS{Files: map[string]string{"/proc/fs/nfsd/clients/": ""}}), "nfs")
	if !s.Available || s.Error != "" {
		t.Fatalf("%+v", s)
	}
}

func TestNFSUnreadable(t *testing.T) {
	m := nfsFixture(t)
	m.Errs["/proc/fs/nfsd/clients/7/info"] = &fs.PathError{Op: "open", Path: "/proc/fs/nfsd/clients/7/info", Err: fs.ErrPermission}
	rep := Probe(context.Background(), &fakeRunner{missing: true}, m)
	s := source(t, rep, "nfs")
	if !s.Available || !strings.HasPrefix(s.Error, "1 NFS client(s) could not be read, so the list may be incomplete: client 7:") {
		t.Fatalf("%+v", s)
	}
	if len(rep.NFS) != 1 || rep.NFS[0].Address != "192.0.2.31" {
		t.Fatalf("%+v", rep.NFS)
	}
	// A client that went away between listing and reading is just gone.
	m = nfsFixture(t)
	m.Errs["/proc/fs/nfsd/clients/9/info"] = &fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}
	if s := source(t, Probe(context.Background(), &fakeRunner{missing: true}, m), "nfs"); s.Error != "" {
		t.Fatalf("%+v", s)
	}
	// The directory itself unreadable is a failure, not an empty list.
	m = MapFS{Files: map[string]string{"/proc/fs/nfsd/x": ""}, Errs: map[string]error{"/proc/fs/nfsd/clients": fs.ErrPermission}}
	if s := source(t, Probe(context.Background(), &fakeRunner{missing: true}, m), "nfs"); s.Available || s.Error == "" {
		t.Fatalf("%+v", s)
	}
}

func TestParseInfo(t *testing.T) {
	cases := []struct {
		in   string
		want NFSClient
	}{
		// Older kernels escape quote and backslash with a backslash.
		{`address: "192.0.2.8:900"` + "\n" + `name: "a\"b\\c"` + "\nminor version: 0\n",
			NFSClient{Address: "192.0.2.8", Name: `a"b\c`, MinorVersion: intp(0)}},
		// Unknown and cut-off escapes stay as written; control bytes are replaced.
		{`name: "x\q\x4"`, NFSClient{Name: `x\q\x4`}},
		{`name: "bell\x07"`, NFSClient{Name: "bell\uFFFD"}},
		{`name: "\xff\xfe"`, NFSClient{Name: "\uFFFD\uFFFD"}},
		// An IPv4 client on an IPv6 socket, no port, garbage.
		{`address: "[::ffff:192.0.2.9]:1"`, NFSClient{Address: "192.0.2.9"}},
		{`address: "2001:db8::9"`, NFSClient{Address: "2001:db8::9"}},
		{"address: \"\x01junk\"\nminor version: -3\nminor version: x", NFSClient{Address: "\uFFFDjunk"}},
		{"", NFSClient{}},
		{"\"\n:\n::::\nname\nname:\nname: \"", NFSClient{Name: `"`}},
	}
	for _, c := range cases {
		if got := parseInfo(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseInfo(%q) = %+v, want %+v", c.in, got, c.want)
		}
	}
	long := parseInfo(`name: "` + strings.Repeat("é", 1000) + `"`)
	if len(long.Name) > maxText {
		t.Fatalf("name of %d bytes", len(long.Name))
	}
}

func TestNFSHostileInfo(t *testing.T) {
	full := fixture(t, "nfsd/clients/7/info")
	for i := 0; i <= len(full); i++ {
		parseInfo(full[:i])
	}
}

func TestJSONShape(t *testing.T) {
	rep := Probe(context.Background(), &fakeRunner{missing: true}, noNFS)
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"smb":[]`, `"nfs":[]`, `"sources":[{"name":"smb","available":false,`, `"notes":["Only NFS version 4`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("%s lacks %s", b, want)
		}
	}
	r := &fakeRunner{res: system.Result{Stdout: `{"sessions":{"1":{"username":"u","hostname":"ipv4:192.0.2.1:2"}}}`}}
	b, _ = json.Marshal(Probe(context.Background(), r, noNFS).SMB)
	if want := `[{"user":"u","address":"192.0.2.1","clientName":"","protocol":"","encrypted":false,"signed":false,"shares":[],"openFiles":0}]`; string(b) != want {
		t.Fatalf("got %s", b)
	}
}

func FuzzParseSMBStatus(f *testing.F) {
	f.Add(`{"sessions":{"1":{"username":"u"}},"tcons":{},"open_files":{}}`)
	f.Add(`{"open_files":{"/f":{"opens":{"1/2":{"server_id":{"pid":"1"},"uid":2}}}}}`)
	f.Fuzz(func(t *testing.T, s string) {
		list, _, err := parseSMBStatus(s)
		if err == nil && list == nil {
			t.Fatal("nil list without error")
		}
	})
}

func FuzzParseInfo(f *testing.F) {
	f.Add("address: \"[2001:db8::1]:2\"\nname: \"a\\x41\"\nminor version: 2\n")
	f.Fuzz(func(t *testing.T, s string) {
		c := parseInfo(s)
		if len(c.Name) > maxText || len(c.Address) > maxText {
			t.Fatal("over-long field")
		}
	})
}
