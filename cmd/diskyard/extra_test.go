package main

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/app"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

func TestImportServiceScheduleCommands(t *testing.T) {
	dir := devDir(t)
	run := func(want int, stdin string, args ...string) (string, string) {
		t.Helper()
		code, out, errOut := runCLI(stdin, append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		if strings.Contains(out, dir) {
			t.Errorf("%v shows the dev directory:\n%s", args, out)
		}
		return out, errOut
	}
	files := map[string]string{
		"etc/samba/smb.conf":         "[global]\n\tworkgroup = X\n[photos]\n\tpath = /mnt/photos\n\tvalid users = alice\n\thide dot files = no\n",
		"fake/testparm-smb.conf.txt": "[global]\n\tworkgroup = X\n\n[photos]\n\thide dot files = No\n\tpath = /mnt/photos\n\tvalid users = alice\n",
		"etc/exports":                "/mnt/photos 192.0.2.0/24(rw,sync,no_subtree_check)\n",
		"backups.json": `[{"name":"offsite","kind":"restic","repository":"/srv/repo","max_age_hours":26,
			"job":{"schedule":{"at":"02:00"},"sources":[{"pull":"backup@router.example.com:/etc/config/","into":"/srv/router"}]}}]`,
	}
	for name, content := range files {
		if err := system.WriteAtomic(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	out, _ := run(0, "", "import", "--dry-run")
	for _, want := range []string{"photos: blocked (/etc/samba/smb.conf lines 3-6; /etc/exports line 1)", "kept as an option: hide dot files = no",
		"problem: alice has no SMB password in diskyard yet", "/etc/exports line 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("import --dry-run lacks %q:\n%s", want, out)
		}
	}
	_, errOut := run(1, "", "import", "photos")
	if !strings.Contains(errOut, "alice has no SMB password") {
		t.Errorf("import of a blocked share: %s", errOut)
	}
	run(1, "", "import", "photos", "--accept-dropped")
	run(0, "a good password\n", "user", "add", "alice")
	var v app.ImportView
	out, _ = run(0, "", "import", "--json")
	if err := json.Unmarshal([]byte(out), &v); err != nil || len(v.Items) != 1 || v.Items[0].Status != "ready" {
		t.Fatalf("import --json: %v\n%s", err, out)
	}
	out, _ = run(0, "", "import", "photos")
	for _, want := range []string{"Imported photos (revision 1).", "photos: remove lines 3-6 of /etc/samba/smb.conf ([photos])", "photos: remove lines 1 of /etc/exports"} {
		if !strings.Contains(out, want) {
			t.Errorf("import lacks %q:\n%s", want, out)
		}
	}
	st, err := (&store.Store{Path: filepath.Join(dir, "state.json")}).Load()
	if err != nil || len(st.Shares) != 1 || st.Shares[0].SMB.Extra["hide dot files"] != "no" || !st.Shares[0].NFS.Enabled {
		t.Fatalf("%+v %v", st.Shares, err)
	}
	if out, _ := run(0, "", "status"); !strings.Contains(out, "still defined by hand: photos (smb, /etc/samba/smb.conf lines 3-6)") {
		t.Errorf("status:\n%s", out)
	}

	// Extra options from the command line.
	if err := system.WriteAtomic(filepath.Join(dir, "etc/samba/smb.conf"), []byte("[global]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(0, "", "share", "set", "photos", "--option", "veto files=/*.tmp/", "--option", "hosts allow=192.0.2.0/24", "--no-option", "hide dot files", "--windows-acls", "--audit")
	st, _ = (&store.Store{Path: filepath.Join(dir, "state.json")}).Load()
	if sh := st.Shares[0].SMB; len(sh.Extra) != 2 || sh.Extra["veto files"] != "/*.tmp/" || !sh.WindowsACLs || !sh.Audit {
		t.Errorf("%+v", sh)
	}
	if out, _ := run(0, "", "share", "show", "photos"); !strings.Contains(out, "veto files = /*.tmp/") || !strings.Contains(out, "audit log") {
		t.Errorf("share show:\n%s", out)
	}
	run(2, "", "share", "set", "photos", "--option", "novalue")
	_, errOut = run(1, "", "share", "set", "photos", "--option", "root preexec=/bin/sh")
	if !strings.Contains(errOut, "root preexec") {
		t.Errorf("unlisted option: %s", errOut)
	}
	if out, _ := run(0, "", "share", "options"); !strings.Contains(out, "veto files") || !strings.Contains(out, "--option") {
		t.Errorf("share options:\n%s", out)
	}
	if out, _ := run(0, "", "share", "clients", "photos"); !strings.Contains(out, "over SMB") {
		t.Errorf("share clients:\n%s", out)
	}
	run(0, "", "share", "set", "photos", "--comment", "x", "--disconnect")

	if out, _ := run(0, "", "service", "start", "smb"); !strings.Contains(out, "is active and enabled at boot.") {
		t.Errorf("service start:\n%s", out)
	}
	run(2, "", "service", "start", "ftp")
	run(2, "", "service", "stop", "smb")

	out, _ = run(0, "", "schedule", "preview", "--at", "02:30", "--days", "mon,thu", "--count", "3")
	if !strings.Contains(out, "02:30 on mon, thu") || strings.Count(out, " 02:30 ") != 3 {
		t.Errorf("schedule preview:\n%s", out)
	}
	if _, errOut := run(1, "", "schedule", "preview", "--at", "2am"); !strings.Contains(errOut, "HH:MM") {
		t.Errorf("bad schedule: %s", errOut)
	}

	out, _ = run(0, "", "backup", "test-ssh", "offsite")
	if !strings.Contains(out, "ok      backup@router.example.com:/etc/config/") {
		t.Errorf("test-ssh:\n%s", out)
	}
	var j struct {
		Results []struct {
			OK bool `json:"ok"`
		} `json:"results"`
	}
	if out, _ := run(0, "", "backup", "test-ssh", "--json", "offsite"); json.Unmarshal([]byte(out), &j) != nil || len(j.Results) != 1 || !j.Results[0].OK {
		t.Errorf("test-ssh --json:\n%s", out)
	}
	// Audited like the web route, but not the unit's --save run, whose
	// line the web service writes; an unknown backup is audited too.
	run(0, "", "backup", "test-ssh", "--save", "offsite")
	run(1, "", "backup", "test-ssh", "nosuch")
	out, _ = run(0, "", "log", "--json")
	var body struct{ Entries []app.AuditEntry }
	if json.Unmarshal([]byte(out), &body) != nil {
		t.Fatalf("log: %s", out)
	}
	var got []string
	for _, e := range body.Entries {
		if e.Action == "backup.test-ssh" {
			got = append(got, e.Target+" "+e.Outcome+" "+e.Via)
		}
	}
	if want := []string{"nosuch not_found cli", "offsite ok cli", "offsite ok cli"}; !slices.Equal(got, want) {
		t.Errorf("audit %q, want %q", got, want)
	}
}
