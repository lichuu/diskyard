package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/clients"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// importFixture has smb.conf with four sections a person wrote, /etc/exports
// with three lines, and alice as a share user.
func importFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.addUser(t, "alice")
	cfg := f.app.Sys.Cfg
	mnt := filepath.Join(f.dir, "mnt")
	for _, d := range []string{"mnt/docs", filepath.Join("elsewhere", "x")} {
		if err := os.MkdirAll(filepath.Join(f.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, cfg.SambaMain, "[global]\n"+ // 1
		"\tworkgroup = X\n"+ // 2
		"[homes]\n"+ // 3
		"\tbrowseable = no\n"+ // 4
		"[photos]\n"+ // 5
		"\tpath = "+mnt+"/photos\n"+ // 6
		"\tvalid users = alice\n"+ // 7
		"\thide dot files = no\n"+ // 8
		"[docs]\n"+ // 9
		"\tpath = "+mnt+"/docs\n"+ // 10
		"\tvalid users = alice carol\n"+ // 11
		"include = "+cfg.SambaInclude+"\n") // 12
	f.runner.FakeDir = filepath.Join(f.dir, "fake")
	write(t, filepath.Join(f.runner.FakeDir, "testparm-smb.conf.txt"), "# Global parameters\n[global]\n\tworkgroup = X\n\n[homes]\n\tbrowseable = No\n\n"+
		"[photos]\n\thide dot files = No\n\tpath = "+mnt+"/photos\n\tvalid users = alice\n\n"+
		"[docs]\n\tpath = "+mnt+"/docs\n\tvalid users = alice carol\n")
	write(t, f.app.Sys.ExportsMain(), "# hand-written\n"+
		mnt+"/photos 192.0.2.0/24(rw,sync,no_subtree_check)\n"+ // 2
		mnt+"/media 192.0.2.1(rw,insecure)\n"+ // 3
		filepath.Join(f.dir, "elsewhere", "x")+" 192.0.2.1\n") // 4
	return f
}

func item(t *testing.T, v ImportView, name string) ImportItem {
	t.Helper()
	for _, it := range v.Items {
		if it.Name == name {
			return it
		}
	}
	t.Fatalf("no item %s in %+v", name, v.Items)
	return ImportItem{}
}

func TestImportPreview(t *testing.T) {
	f := importFixture(t)
	v, err := f.app.ImportPreview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Errors) != 0 || len(v.Items) != 4 || len(v.Skipped) != 2 {
		t.Fatalf("%+v", v)
	}
	cfg := f.app.Sys.Cfg
	photos := item(t, v, "photos")
	if photos.Status != "ready" || len(photos.Samba) != 1 || photos.Samba[0].Lines != "5-8" || photos.NFS == nil || photos.NFS.Lines != "2" ||
		photos.Share.SMB.Extra["hide dot files"] != "no" || len(photos.Share.NFS.Clients) != 1 || photos.Share.NFS.Clients[0].ReadOnly {
		t.Errorf("photos %+v", photos)
	}
	if len(photos.RemoveFrom) != 2 || photos.RemoveFrom[0] != (Removal{Protocol: "smb", File: cfg.SambaMain, Lines: "5-8", What: "[photos]"}) {
		t.Errorf("photos remove from %+v", photos.RemoveFrom)
	}
	if notes := strings.Join(photos.Notes, " "); !strings.Contains(notes, "takes diskyard's value (its include on line 12 is read later)") ||
		!strings.Contains(notes, "exported twice") {
		t.Errorf("photos notes %q", photos.Notes)
	}
	docs := item(t, v, "docs")
	if docs.Status != "blocked" || strings.Join(docs.UsersWithoutPassword, ",") != "carol" ||
		!strings.Contains(strings.Join(docs.Problems, " "), "carol has no SMB password in diskyard yet") {
		t.Errorf("docs %+v", docs)
	}
	media := item(t, v, "media")
	if media.Status != "partial" || media.Share.SMB.Enabled || !media.Share.NFS.Enabled || len(media.Samba) != 0 || len(media.Dropped) != 1 {
		t.Errorf("media %+v", media)
	}
	x := item(t, v, "x")
	if x.Status != "blocked" || x.AddRoot != filepath.Join(f.dir, "elsewhere") || !strings.Contains(strings.Join(x.Problems, " "), "outside the share roots") {
		t.Errorf("x %+v", x)
	}
	// The JSON a client sees has lists, never null.
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "null") && !strings.Contains(string(b), `"nfs":null`) {
		t.Errorf("null in %s", b)
	}
}

func TestImport(t *testing.T) {
	f := importFixture(t)
	f.runner.Units["smbd"] = "active"
	rev := f.state(t).Revision
	if _, err := f.app.Import(ctx, rev+5, []string{"photos"}, false); err == nil {
		t.Fatal("a stale revision was taken")
	} else {
		wantCode(t, err, CodeStale)
	}
	_, err := f.app.Import(ctx, rev, []string{"docs"}, false)
	wantCode(t, err, CodeInvalid, "docs cannot be imported", "carol has no SMB password")
	_, err = f.app.Import(ctx, rev, []string{"media"}, false)
	wantCode(t, err, CodeInvalid, "would drop insecure", "acceptDropped")
	_, err = f.app.Import(ctx, rev, []string{"nosuch"}, false)
	wantCode(t, err, CodeNotFound, "no hand-written share")
	_, err = f.app.Import(ctx, rev, []string{"photos", "Photos"}, false)
	wantCode(t, err, CodeInvalid, "named twice")
	_, err = f.app.Import(ctx, rev, nil, false)
	wantCode(t, err, CodeInvalid, "at least one")

	// The hand-written export of photos stays until the person removes it:
	// exportfs reports the duplicate and exits 1, as on Debian 13, and the
	// import stands all the same.
	photos := filepath.Join(f.dir, "mnt", "photos")
	f.runner.Fail = map[string]string{"exportfs": "exportfs: duplicated export entries:\nexportfs: \t192.0.2.0/24:" + photos +
		"\nexportfs: \t192.0.2.0/24:" + photos + "\n"}
	res, err := f.app.Import(ctx, rev, []string{"photos", "media"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Revision != rev+1 || len(res.Imported) != 2 || len(res.Imported[0].RemoveFrom) != 2 || len(res.Warnings) != 0 ||
		!strings.Contains(res.Next, "Remove the lines listed") || !strings.Contains(res.Next, "I have removed them") ||
		!strings.Contains(res.Next, "diskyard apply") || strings.Contains(res.Next, "Re-apply") {
		t.Fatalf("%+v", res)
	}
	f.runner.Fail = nil
	st := f.state(t)
	if len(st.Shares) != 2 || st.Find("photos") < 0 || !st.Shares[st.Find("photos")].NFS.Enabled {
		t.Fatalf("stored %+v", st.Shares)
	}
	samba := fileOrEmpty(f.app.Sys.Cfg.SambaInclude)
	if !strings.Contains(samba, "[photos]") || !strings.Contains(samba, "hide dot files = no") {
		t.Errorf("generated:\n%s", samba)
	}
	// One audit line per share.
	entries, err := f.app.AuditEntries(10)
	if err != nil {
		t.Fatal(err)
	}
	var imports []string
	for _, e := range entries {
		if e.Action == "share.import" {
			imports = append(imports, e.Target+":"+e.Outcome)
		}
	}
	if strings.Join(imports, " ") != "media:ok photos:ok Photos:invalid photos:invalid nosuch:not_found media:invalid docs:invalid photos:stale" {
		t.Errorf("audit %v", imports)
	}

	// Until the lines are removed: a notice for each, and the share cannot
	// be edited (the hand-written section clashes).
	status := f.app.Sys.Status(ctx, &st)
	if len(status.Duplicates) != 3 {
		t.Errorf("duplicates %+v", status.Duplicates)
	}
	g := f.app.gatherProblems(ctx, true)
	var all []string
	for _, p := range g.problems {
		all = append(all, p.Key)
	}
	keys := strings.Join(all, " ")
	for _, k := range []string{"files:duplicate:smb:photos", "files:duplicate:nfs:photos", "files:duplicate:nfs:media"} {
		if !strings.Contains(keys, k) {
			t.Errorf("no problem %s in %s", k, keys)
		}
	}
	sh := st.Shares[st.Find("photos")]
	sh.Comment = "x"
	_, err = f.app.UpdateShare(ctx, st.Revision, "photos", sh)
	wantCode(t, err, CodeInvalid, "already has a section [photos]")

	// Removing the hand-written lines clears the notice.
	write(t, f.app.Sys.Cfg.SambaMain, "[global]\ninclude = "+f.app.Sys.Cfg.SambaInclude+"\n")
	write(t, f.app.Sys.ExportsMain(), "")
	if d := f.app.Sys.Status(ctx, &st).Duplicates; len(d) != 0 {
		t.Errorf("duplicates after removal %+v", d)
	}
	if _, err := f.app.UpdateShare(ctx, st.Revision, "photos", sh); err != nil {
		t.Errorf("edit after removal: %v", err)
	}
}

func TestExtraOptionAccounts(t *testing.T) {
	f := newFixture(t)
	f.runner.Accounts["root"] = system.DevAccount{UID: 0}
	sh := f.share("media", "media")
	sh.SMB.Extra = map[string]string{"invalid users": "root nosuch"}
	_, err := f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, `invalid users names "nosuch", which is not an account`)
	sh.SMB.Extra = map[string]string{"invalid users": "root @nosuchgroup"}
	_, err = f.app.CreateShare(ctx, 0, sh)
	wantCode(t, err, CodeInvalid, "@nosuchgroup, which is not a group")
	sh.SMB.Extra = map[string]string{"invalid users": "root"}
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	sh.SMB.Extra = map[string]string{"root preexec": "/bin/sh"}
	_, err = f.app.Preview(ctx, sh, "media")
	wantCode(t, err, CodeInvalid, "can run programs")
}

func TestDisconnect(t *testing.T) {
	f := newFixture(t)
	f.addUser(t, "alice")
	sh := f.share("media", "media")
	sh.NFS = model.NFS{Enabled: true, Clients: []model.NFSClient{{Host: "192.0.2.1", Squash: model.SquashRoot}}}
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	f.app.health.clientsProbe = func(context.Context) clients.Report {
		return clients.Report{Sources: []clients.Source{{Name: "smb", Available: true}},
			SMB: []clients.SMBSession{
				{User: "alice", Address: "192.0.2.21", Shares: []clients.SMBShare{{Name: "MEDIA"}}},
				{User: "bob", Address: "192.0.2.22", Shares: []clients.SMBShare{{Name: "media"}, {Name: "docs"}}},
				{User: "carol", Address: "192.0.2.23", Shares: []clients.SMBShare{{Name: "docs"}}},
			}}
	}
	v, err := f.app.ShareClients(ctx, "media")
	if err != nil || v.Sessions != 2 || strings.Join(v.Users, ",") != "alice,bob" || !v.SMBAvailable || v.NFS == "" {
		t.Fatalf("clients %+v %v", v, err)
	}
	sh.SMB.Access, sh.SMB.Users = model.AccessPrivate, map[string]string{"alice": "rw"}
	res, err := f.app.UpdateShare(ctx, 1, "media", sh, ChangeOptions{Disconnect: true})
	if err != nil {
		t.Fatal(err)
	}
	d := res.Disconnect
	if d == nil || !d.Closed || d.Sessions == nil || *d.Sessions != 2 || strings.Join(d.Users, ",") != "alice,bob" || d.NFS == "" ||
		!strings.Contains(d.Message, "Closed the share for 2 SMB sessions (alice, bob); they may open it again only as the share now allows.") {
		t.Fatalf("disconnect %+v", d)
	}
	if !strings.Contains(strings.Join(f.runner.Calls, "\n"), "smbcontrol smbd close-share media") {
		t.Error("smbcontrol was not run")
	}
	// Without the option, nothing is closed and nothing is said.
	res, err = f.app.UpdateShare(ctx, 2, "media", sh)
	if err != nil || res.Disconnect != nil {
		t.Fatalf("%+v %v", res, err)
	}
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "disconnect") {
		t.Errorf("disconnect in %s", b)
	}
	// smbd not running: the change stands, the result says why.
	f.runner.Fail = map[string]string{"smbcontrol": "Can't find pid for destination 'smbd'"}
	res, err = f.app.DeleteShare(ctx, 3, "media", ChangeOptions{Disconnect: true})
	if err != nil || res.Disconnect == nil || res.Disconnect.Closed || !strings.Contains(res.Disconnect.Error, "is smbd running?") ||
		!strings.Contains(res.Disconnect.Message, "They last until the clients disconnect") {
		t.Fatalf("%+v %v", res.Disconnect, err)
	}
	if st := f.state(t); len(st.Shares) != 0 {
		t.Error("the delete did not stand")
	}
	entries, _ := f.app.AuditEntries(10)
	var got []string
	for _, e := range entries {
		if e.Action == "share.disconnect" {
			got = append(got, e.Outcome)
		}
	}
	if strings.Join(got, " ") != "internal ok" {
		t.Errorf("audit %v", got)
	}
}

func TestStartService(t *testing.T) {
	f := newFixture(t)
	f.runner.Units = map[string]string{"smbd": "inactive,disabled", "nfs-server": "active,masked"}
	got, err := f.app.StartService(ctx, system.ServiceSMB)
	if err != nil || got.Service != "smb" || got.Active != "active" || got.Enabled != "enabled" || got.CanStart {
		t.Fatalf("%+v %v", got, err)
	}
	_, err = f.app.StartService(ctx, system.ServiceNFS)
	wantCode(t, err, CodeInvalid, "masked")
	entries, _ := f.app.AuditEntries(5)
	if len(entries) != 2 || entries[0].Action != "service.start" || entries[0].Outcome != "invalid" || entries[1].Outcome != "ok" {
		t.Errorf("audit %+v", entries)
	}
}

func TestSchedulePreview(t *testing.T) {
	f := newFixture(t)
	f.app.health.clock = func() time.Time { return time.Date(2026, 3, 27, 12, 0, 0, 0, time.Local) } // a Friday
	v, err := f.app.SchedulePreview(system.JobSchedule{At: "02:30", Days: []string{"sun", "mon"}}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if v.Schedule.Text != "02:30 on sun, mon" || len(v.Runs) != 3 {
		t.Fatalf("%+v", v)
	}
	if v.Runs[0].Weekday() != time.Sunday || v.Runs[1].Weekday() != time.Monday || v.Runs[2].Weekday() != time.Sunday {
		t.Errorf("runs %v", v.Runs)
	}
	for _, tt := range []struct {
		s     system.JobSchedule
		count int
		want  string
	}{
		{system.JobSchedule{At: "25:00"}, 5, "HH:MM"},
		{system.JobSchedule{At: "02:00", Days: []string{"mon"}, DayOfMonth: 3}, 5, "not both"},
		{system.JobSchedule{At: "02:00", DayOfMonth: 29}, 5, "1 to 28"},
		{system.JobSchedule{At: "02:00", Days: []string{"monday"}}, 5, "mon, tue"},
		{system.JobSchedule{At: "02:00"}, 11, "from 1 to 10"},
		{system.JobSchedule{At: "02:00"}, 0, "from 1 to 10"},
	} {
		_, err := f.app.SchedulePreview(tt.s, tt.count)
		wantCode(t, err, CodeInvalid, tt.want)
	}
	if v, _ := f.app.SchedulePreview(system.JobSchedule{At: "04:00", DayOfMonth: 1}, 10); len(v.Runs) != 10 {
		t.Errorf("monthly runs %v", v.Runs)
	}
}

func TestShareAudit(t *testing.T) {
	f := newFixture(t)
	sh := f.share("docs", "media")
	sh.SMB.Audit = true
	if _, err := f.app.CreateShare(ctx, 0, sh); err != nil {
		t.Fatal(err)
	}
	f.runner.FakeDir = filepath.Join(f.dir, "fake")
	write(t, filepath.Join(f.runner.FakeDir, "journal-smbd_audit.json"),
		`{"__REALTIME_TIMESTAMP":"1765000000000000","MESSAGE":"alice|192.0.2.21|docs|unlinkat|ok|`+sh.Path+`/a.pdf"}`+"\n"+
			`{"__REALTIME_TIMESTAMP":"1765000000000000","MESSAGE":"bob|192.0.2.22|other|unlinkat|ok|b.pdf"}`+"\n")
	v, err := f.app.ShareAudit(ctx, "docs", 50)
	if err != nil || !v.Enabled || len(v.Lines) != 1 || v.Lines[0].Path != "a.pdf" || !strings.Contains(v.Command, "journalctl -t smbd_audit") {
		t.Fatalf("%+v %v", v, err)
	}
	if want := `journalctl -t smbd_audit --grep '^[^|]*\|[^|]*\|docs\|'`; v.Command != want {
		t.Errorf("command %s, want %s", v.Command, want)
	}
	if got, want := auditCommand("scans.old-2"), `journalctl -t smbd_audit --grep '^[^|]*\|[^|]*\|scans\.old-2\|'`; got != want {
		t.Errorf("command %s, want %s", got, want)
	}
	if !strings.Contains(strings.Join(f.runner.Calls, "\n"), "journalctl --no-pager -q -o json --output-fields=MESSAGE -t smbd_audit -n 5000") {
		t.Errorf("calls %q", f.runner.Calls)
	}
	_, err = f.app.ShareAudit(ctx, "docs", 501)
	wantCode(t, err, CodeInvalid, "1 to 500")
	_, err = f.app.ShareAudit(ctx, "nosuch", 5)
	wantCode(t, err, CodeNotFound)
}

func TestTestSSHOnTheFakeHost(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "backups.json"), `[{"name":"offsite","kind":"restic","repository":"/srv/repo","max_age_hours":26,
		"job":{"schedule":{"at":"02:00"},"sources":[{"pull":"backup@router.example.com:/etc/config/","into":"/srv/router"},
		{"pull":"pve.example.com:/var/lib/vz/dump/","into":"/srv/pve"}]}},
		{"name":"local","kind":"restic","repository":"/srv/repo2","max_age_hours":26,"job":{"schedule":{"at":"03:00"},"sources":[{"path":"/srv"}]}}]`)
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
	got, err := a.TestSSH(ctx, "offsite")
	if err != nil || len(got.Results) != 2 || !got.Results[0].OK || got.Results[1].OK || !strings.Contains(got.Results[1].Error, "host key of pve.example.com") {
		t.Fatalf("%+v %v", got, err)
	}
	_, err = a.TestSSH(ctx, "local")
	wantCode(t, err, CodeInvalid, "no pull sources")
	_, err = a.TestSSH(ctx, "nosuch")
	wantCode(t, err, CodeNotFound)
	if v := a.Jobs(); len(v) != 2 || len(v[0].Job.NextRuns) != 3 || !v[0].Job.NextRuns[0].Equal(*v[0].Job.NextRun) {
		t.Errorf("next runs %+v", v[0].Job)
	}
}
