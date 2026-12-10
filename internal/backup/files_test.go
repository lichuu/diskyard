package backup

import (
	"os"
	"strings"
	"testing"

	"diskyard/internal/system"
)

func TestParseResticSnapshots(t *testing.T) {
	for _, file := range []string{"testdata/restic_snapshots.json", "testdata/restic_snapshots_pre017.json"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		list, err := ParseResticSnapshots(string(data))
		if err != nil || len(list) == 0 {
			t.Fatalf("%s: %v", file, err)
		}
		for i, s := range list {
			if !system.ValidResticID(s.ID) || len(s.ShortID) < 8 || s.Time.IsZero() || s.Paths == nil || s.Tags == nil {
				t.Errorf("%s: %+v", file, s)
			}
			if i > 0 && s.Time.After(list[i-1].Time) {
				t.Errorf("%s: not newest first", file)
			}
		}
	}
	if list, err := ParseResticSnapshots("[]"); err != nil || len(list) != 0 {
		t.Errorf("%v %v", list, err)
	}
	for _, bad := range []string{
		"", "{}", "not json", `[{"time":"yesterday","id":"4f1c2b7d"}]`, `[{"time":"2026-03-01T02:00:00Z","id":"--repo"}]`,
		`[{"time":"2026-03-01T02:00:00Z","id":"4f1c2b7d"}] trailing`,
	} {
		if _, err := ParseResticSnapshots(bad); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

// lsOut is restic 0.18's ls --json of /srv/docs: the snapshot, the folder,
// then what is in it, with a name that has a newline, one that was not
// UTF-8, a link and a deeper entry that a non-recursive listing would not
// print but must be left out if it were.
const lsOut = `{"time":"2026-03-01T02:00:00.123456789+01:00","tree":"ab","paths":["/srv/docs"],"hostname":"nas","username":"root","id":"4f1c2b7d9e0a3c5b6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2d3e","short_id":"4f1c2b7d","struct_type":"snapshot","message_type":"snapshot"}
{"name":"docs","type":"dir","path":"/srv/docs","mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
{"name":"zeta.txt","type":"file","path":"/srv/docs/zeta.txt","size":12,"mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
{"name":"Alpha","type":"dir","path":"/srv/docs/Alpha","mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
{"name":"new\nline.txt","type":"file","path":"/srv/docs/new\nline.txt","size":3,"mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
{"name":"caf�.txt","type":"file","path":"/srv/docs/caf�.txt","size":3,"mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
{"name":"shadow","type":"symlink","path":"/srv/docs/shadow","linktarget":"/etc/shadow","mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
{"name":"tty","type":"dev","path":"/srv/docs/tty","mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
{"name":"deep.txt","type":"file","path":"/srv/docs/Alpha/deep.txt","size":5,"mtime":"2026-02-01T10:00:00Z","struct_type":"node","message_type":"node"}
`

func TestLsFolder(t *testing.T) {
	l := NewLsFolder("/srv/docs")
	for _, line := range strings.Split(lsOut, "\n") {
		l.Line(line)
	}
	f, err := l.Result()
	if err != nil || !l.Found || l.Kind != system.EntryFolder || l.Taken == nil || l.Taken.Hour() != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	var names []string
	for _, e := range f.Entries {
		names = append(names, e.Name+"|"+e.Kind)
	}
	want := "Alpha|folder,café.txt|file,new\nline.txt|file,shadow|link,tty|other,zeta.txt|file"
	want = strings.Replace(want, "café", "caf�", 1)
	if strings.Join(names, ",") != want || f.Total != 6 || f.More {
		t.Errorf("%q total %d", names, f.Total)
	}
	for _, e := range f.Entries {
		wantRestore := e.Kind != system.EntryOther && !strings.ContainsRune(e.Name, '�')
		if e.CanRestore != wantRestore {
			t.Errorf("%q can restore %v", e.Name, e.CanRestore)
		}
		if e.Name == "zeta.txt" && (e.SizeBytes == nil || *e.SizeBytes != 12 || e.Modified == nil) {
			t.Errorf("%+v", e)
		}
	}
	// restic before 0.17 prints struct_type only.
	l = NewLsFolder("/")
	l.Line(`{"time":"2026-03-01T02:00:00Z","id":"4f1c2b7d","struct_type":"snapshot"}`)
	l.Line(`{"name":"srv","type":"dir","path":"/srv","struct_type":"node"}`)
	if f, err := l.Result(); err != nil || len(f.Entries) != 1 || !l.Found {
		t.Errorf("%+v %v", f, err)
	}
	// Failures are failures, never an empty folder.
	for _, bad := range [][]string{
		{},
		{"Fatal: wrong password"},
		{`{"name":"x","type":"file","path":"/x","struct_type":"node"}`},
		{`{"time":"2026-03-01T02:00:00Z","id":"4f1c2b7d","struct_type":"snapshot"}`, `{"name":"x","type":"file","struct_type":"node"}`},
	} {
		l := NewLsFolder("/")
		for _, line := range bad {
			l.Line(line)
		}
		if _, err := l.Result(); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
	// A path that is not there: the snapshot alone.
	l = NewLsFolder("/nothing")
	l.Line(`{"time":"2026-03-01T02:00:00Z","id":"4f1c2b7d","struct_type":"snapshot"}`)
	if _, err := l.Result(); err != nil || l.Found {
		t.Errorf("%+v %v", l, err)
	}
}

func TestLsTotal(t *testing.T) {
	l := LsTotal{Path: "/srv/docs"}
	for _, line := range strings.Split(lsOut, "\n") {
		l.Line(line)
	}
	if l.Err() != nil || !l.Found || l.Kind != system.EntryFolder || l.Bytes != 12+3+3+5 || l.Entries != 8 || l.Taken == nil {
		t.Errorf("%+v %v", l, l.Err())
	}
	// /srv/docsx is not inside /srv/docs.
	l = LsTotal{Path: "/srv/doc"}
	for _, line := range strings.Split(lsOut, "\n") {
		l.Line(line)
	}
	if l.Found || l.Entries != 0 {
		t.Errorf("%+v", l)
	}
	if (&LsTotal{Path: "/x"}).Err() == nil {
		t.Error("an empty listing was read")
	}
}

func TestRestoreProgress(t *testing.T) {
	var p RestoreProgress
	if p.Line("restoring <Snapshot 4f1c2b7d> to /proc/self/fd/3") || p.Line("{not json") {
		t.Error("text was read")
	}
	if !p.Line(`{"message_type":"status","seconds_elapsed":2,"seconds_remaining":8,"percent_done":0.25,"total_files":8,"files_restored":2,"total_bytes":800,"bytes_restored":200}`) ||
		p.Percent != 0.25 || p.FilesDone != 2 || p.BytesTotal != 800 || p.SecondsLeft != 8 {
		t.Errorf("%+v", p)
	}
	p.Line(`{"message_type":"error","error":{"message":"permission denied"},"during":"restore","item":"/srv/docs/x"}`)
	if p.ErrorCount != 1 || p.FirstErrors[0] != "/srv/docs/x: permission denied" {
		t.Errorf("%+v", p)
	}
	if !p.Line(`{"message_type":"summary","total_files":8,"files_restored":7,"files_skipped":1,"total_bytes":800,"bytes_restored":800}`) || p.Percent != 1 || p.FilesDone != 8 {
		t.Errorf("%+v", p)
	}
}

func TestResticMessageAndAdvice(t *testing.T) {
	if got := ResticMessage("\x1b[2K{\"message_type\":\"exit_error\",\"code\":12,\"message\":\"Fatal: wrong password or no key found\\n\"}"); got != "Fatal: wrong password or no key found " {
		t.Errorf("%q", got)
	}
	if got := ResticMessage("bad\x00\xffbytes"); got != "bad \ufffdbytes" {
		t.Errorf("%q", got)
	}
	data, err := os.ReadFile("testdata/restic_wrong_password.stderr")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ResticAdvice(string(data)), "Wrong repository password") || ResticAdvice("something else") != "" {
		t.Error("advice")
	}
}

func TestResticEnv(t *testing.T) {
	dir := t.TempDir()
	env := dir + "/b.env"
	if err := os.WriteFile(env, []byte("RESTIC_PASSWORD=pw-1\nHC_URL=https://hc.example.com/x\nAWS_SECRET_ACCESS_KEY='k 2'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{Name: "b", Kind: KindRestic, Repository: "/srv/repo", EnvFile: env,
		Job: &system.BackupJob{Heartbeat: &system.JobHeartbeat{Kind: system.HeartbeatHealthchecks, URLEnv: "HC_URL"}}}
	got, secrets, err := ResticEnv(c, env, "/var/cache/x")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "RESTIC_PASSWORD=pw-1|AWS_SECRET_ACCESS_KEY=k 2|RESTIC_CACHE_DIR=/var/cache/x" {
		t.Errorf("%q", got)
	}
	if strings.Join(secrets, "|") != "pw-1|https://hc.example.com/x|k 2" {
		t.Errorf("%q", secrets)
	}
	if _, _, err := ResticEnv(c, dir+"/missing.env", "/x"); err == nil {
		t.Error("a missing env file was read")
	}
}
