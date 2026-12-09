package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/model"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

func devDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestManageCommands drives the share and user commands in order against one
// fake host, as a person would.
func TestManageCommands(t *testing.T) {
	dir := devDir(t)
	media := "/mnt/media"
	photos := "/mnt/photos"
	shareJSON := `{"name":"scans","path":"/mnt/scans","smb":{"enabled":true,"browseable":false,"access":"secure","users":{}},"nfs":{"enabled":false,"clients":[]}}`
	steps := []struct {
		stdin      string
		args       []string
		code       int
		out, err   string // substrings of stdout and stderr
		notOut     string
		checkState func(t *testing.T, st model.State)
	}{
		{"", []string{"status"}, 0, "revision", "dev mode in", "", nil},
		{"", []string{"share", "list"}, 0, "No shares.", "", "", nil},
		{"", []string{"share", "add", "media", "--path", media, "--public", "--nfs", "192.0.2.0/24,ro,squash=all", "--nfs", "*.example.com,async"}, 0, `Added share "media" (revision 1).`, "", "", func(t *testing.T, st model.State) {
			sh := st.Shares[0]
			if sh.SMB.Access != model.AccessPublic || !sh.SMB.Browseable || !sh.NFS.Enabled || len(sh.NFS.Clients) != 2 ||
				!sh.NFS.Clients[0].ReadOnly || sh.NFS.Clients[0].Squash != model.SquashAll || !sh.NFS.Clients[1].Async || sh.NFS.Clients[1].Squash != model.SquashRoot {
				t.Fatalf("%+v", sh)
			}
		}},
		{"", []string{"share", "add", "--path", photos, "photos", "--no-smb", "--nfs", "192.0.2.10"}, 0, `Added share "photos"`, "", "", nil},
		{"", []string{"share", "list"}, 0, "media  ", "", "", nil},
		{"", []string{"share", "show", "media"}, 0, "public", "", "", nil},
		{"", []string{"share", "set", "media", "--comment", "Films"}, 0, `Changed share "media" (revision 3).`, "", "", func(t *testing.T, st model.State) {
			sh := st.Shares[st.Find("media")]
			if sh.Comment != "Films" || sh.SMB.Access != model.AccessPublic || len(sh.NFS.Clients) != 2 {
				t.Fatalf("set changed more than the comment: %+v", sh)
			}
		}},
		{"", []string{"share", "set", "media", "--private", "--rw", "alice"}, 1, "", `diskyard: Share "media": "alice" is not a share user; add the user first.`, "", nil},
		{"a good password\n", []string{"user", "add", "alice"}, 0, `Added share user "alice".`, "", "", nil},
		{"", []string{"user", "list"}, 0, "alice", "", "a good password", nil},
		{"", []string{"share", "set", "media", "--private", "--rw", "alice", "--hidden"}, 0, "Changed share", "", "", func(t *testing.T, st model.State) {
			s := st.Shares[st.Find("media")].SMB
			if s.Access != model.AccessPrivate || s.Users["alice"] != model.PermRW || s.Browseable {
				t.Fatalf("%+v", s)
			}
		}},
		{"", []string{"user", "rm", "alice"}, 1, "", "still listed on these shares: media", "", nil},
		{"another good password\n", []string{"user", "passwd", "alice"}, 0, `Changed the password of share user "alice".`, "", "", nil},
		{"", []string{"share", "set", "media", "--no-nfs", "--dry-run"}, 0, "### /etc/samba/diskyard.conf", "dry run: nothing was changed", "192.0.2.0/24", func(t *testing.T, st model.State) {
			if st.Revision != 4 || !st.Shares[st.Find("media")].NFS.Enabled {
				t.Fatalf("dry run changed the state: %+v", st)
			}
		}},
		{"", []string{"share", "set", "media", "--no-nfs"}, 0, "Changed share", "", "", func(t *testing.T, st model.State) {
			if st.Shares[st.Find("media")].NFS.Enabled {
				t.Fatal("NFS still on")
			}
		}},
		{"", []string{"share", "set", "media", "--hidden=false", "--nfs", "192.0.2.0/24"}, 0, "Changed share", "", "", func(t *testing.T, st model.State) {
			sh := st.Shares[st.Find("media")]
			if !sh.SMB.Browseable || !sh.NFS.Enabled || len(sh.NFS.Clients) != 1 || sh.SMB.Users["alice"] != model.PermRW {
				t.Fatalf("%+v", sh)
			}
		}},
		{shareJSON, []string{"share", "add", "scans", "--from-json", "-"}, 0, `Added share "scans"`, "", "", func(t *testing.T, st model.State) {
			if sh := st.Shares[st.Find("scans")]; sh.SMB.Access != model.AccessSecure || sh.SMB.Browseable {
				t.Fatalf("%+v", sh)
			}
		}},
		{"", []string{"share", "set", "scans", "--nfs", "192.0.2.0/24,squash=everyone"}, 2, "", "unknown option", "", nil},
		{"", []string{"share", "set", "media", "--rename", "x"}, 2, "", "flag provided but not defined", "", nil},
		{"", []string{"share", "set", "media"}, 2, "", "needs at least one change", "", nil},
		{"", []string{"share", "set", "media", "--public", "--private"}, 2, "", "not both", "", nil},
		{"", []string{"share", "set", "media", "--no-smb", "--rw", "alice"}, 2, "", "--no-smb turns SMB off", "", nil},
		{"", []string{"share", "add", "docs", "--from-json", "-", "--path", photos}, 2, "", "cannot be combined with --path", "", nil},
		{shareJSON, []string{"share", "add", "docs", "--from-json", "-"}, 2, "", `named "scans", not "docs"`, "", nil},
		{`{"name":"docs","bogus":1}`, []string{"share", "add", "docs", "--from-json", "-"}, 1, "", "not valid", "", nil},
		{"", []string{"share", "add", "docs"}, 2, "", "needs --path", "", nil},
		{"", []string{"share", "add"}, 2, "", "needs a NAME", "", nil},
		{"", []string{"share", "add", "docs", "--path", "relative"}, 1, "", "path must be absolute", "", nil},
		{"", []string{"share", "show", "nope"}, 1, "", `diskyard: There is no share named "nope".`, "", nil},
		{"", []string{"share", "rm", "photos"}, 0, `Removed share "photos"`, "", "", nil},
		{"", []string{"share", "rm", "photos"}, 1, "", "There is no share", "", nil},
		{"", []string{"share", "rm", "media", "extra"}, 2, "", "unexpected argument", "", nil},
		{"", []string{"status"}, 0, "in sync", "", "", nil},
	}
	for i, s := range steps {
		args := append(append([]string{}, s.args...), "--dev", dir)
		code, out, errOut := runCLI(s.stdin, args...)
		if code != s.code || !strings.Contains(out, s.out) || !strings.Contains(errOut, s.err) || (s.notOut != "" && strings.Contains(out, s.notOut)) {
			t.Fatalf("step %d %v: exit %d\nstdout: %s\nstderr: %s", i, s.args, code, out, errOut)
		}
		if s.checkState != nil {
			st, err := (&store.Store{Path: filepath.Join(dir, "state.json")}).Load()
			if err != nil {
				t.Fatal(err)
			}
			s.checkState(t, st)
		}
	}
}

func TestManageJSON(t *testing.T) {
	dir := devDir(t)
	media := "/mnt/media"
	if code, _, errOut := runCLI("", "share", "add", "media", "--path", media, "--public", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	code, out, _ := runCLI("", "share", "list", "--json", "--dev", dir)
	var shares []model.Share
	if code != 0 || json.Unmarshal([]byte(out), &shares) != nil || len(shares) != 1 || shares[0].Path != media {
		t.Fatalf("list: %d %s", code, out)
	}
	code, out, _ = runCLI("", "share", "show", "media", "--json", "--dev", dir)
	var sh model.Share
	if code != 0 || json.Unmarshal([]byte(out), &sh) != nil || sh.Name != "media" {
		t.Fatalf("show: %d %s", code, out)
	}
	code, out, _ = runCLI("", "status", "--json", "--dev", dir)
	var sum struct {
		Revision   int
		ShareCount int
		UserCount  *int
		Status     struct{ InSync bool }
	}
	if code != 0 || json.Unmarshal([]byte(out), &sum) != nil || sum.Revision != 1 || sum.ShareCount != 1 || sum.UserCount == nil || !sum.Status.InSync {
		t.Fatalf("status: %d %s", code, out)
	}
	code, out, _ = runCLI("", "user", "list", "--json", "--dev", dir)
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("users: %d %q", code, out)
	}
}

func TestManageBusy(t *testing.T) {
	dir := devDir(t)
	old := store.LockWait
	store.LockWait = 100 * time.Millisecond
	defer func() { store.LockWait = old }()
	// Create the dev host first, then hold its lock as another process would.
	if code, _, errOut := runCLI("", "status", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	unlock, err := (&store.Store{Path: filepath.Join(dir, "state.json")}).Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCLI("", "share", "add", "media", "--path", "/mnt/media", "--public", "--dev", dir)
	if code != 1 || !strings.Contains(errOut, "diskyard: Another diskyard command is making changes. Try again in a moment.") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// Reads take no lock.
	if code, _, errOut := runCLI("", "share", "list", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	unlock()
	if code, _, errOut := runCLI("", "share", "add", "media", "--path", "/mnt/media", "--public", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	if fi, err := os.Stat(filepath.Join(dir, "state.json.lock")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("lock file: %v %v", fi, err)
	}
}

func TestHelp(t *testing.T) {
	code, out, _ := runCLI("", "help")
	if code != 0 {
		t.Fatal(code)
	}
	for _, cmd := range []string{"status", "share list", "share show", "share add", "share set", "share rm", "user list", "user add", "user passwd", "user rm", "mcp", "key list", "key add", "key rm", "serve", "passwd", "setup", "render", "apply", "version"} {
		if !strings.Contains(out, "\n  "+cmd+" ") {
			t.Errorf("help lacks %q", cmd)
		}
	}
	for _, args := range [][]string{{"share"}, {"user"}, {"share", "bogus"}, {"user", "bogus"}} {
		if code, _, errOut := runCLI("", args...); code != 2 || errOut == "" {
			t.Errorf("%v: exit %d %q", args, code, errOut)
		}
	}
}

func TestMCPCommand(t *testing.T) {
	dir := devDir(t)
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
`
	code, out, errOut := runCLI(in, "mcp", "--dev", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || strings.Contains(out, `"name":"create_share"`) || !strings.Contains(out, `"name":"list_shares"`) {
		t.Fatalf("stdout:\n%s", out)
	}
	if !strings.Contains(errOut, "read-only") {
		t.Fatalf("stderr: %s", errOut)
	}
	_, out, _ = runCLI(in, "mcp", "--allow-changes", "--dev", dir)
	if !strings.Contains(out, `"name":"create_share"`) {
		t.Fatalf("with --allow-changes:\n%s", out)
	}
}

func TestManageCorrections(t *testing.T) {
	dir := devDir(t)
	media := "/mnt/media"
	if code, _, errOut := runCLI("a good password\n", "user", "add", "alice", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	if code, _, errOut := runCLI("", "share", "add", "media", "--path", media, "--rw", "alice", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	if code, _, errOut := runCLI("", "share", "set", "media", "--public", "--rw", "alice", "--dev", dir); code != 2 || !strings.Contains(errOut, "cannot be combined with --rw") {
		t.Fatalf("--public --rw: %d %s", code, errOut)
	}
	if code, _, errOut := runCLI("", "share", "set", "media", "--public", "--dev", dir); code != 0 {
		t.Fatalf("--public: %s", errOut)
	}
	st, err := (&store.Store{Path: filepath.Join(dir, "state.json")}).Load()
	if err != nil || st.Shares[0].SMB.Access != model.AccessPublic || len(st.Shares[0].SMB.Users) != 0 {
		t.Fatalf("users not cleared: %+v %v", st, err)
	}
	// In dev mode status does not send anyone to "diskyard setup".
	_, out, _ := runCLI("", "status", "--dev", dir)
	if strings.Contains(out, "diskyard setup") || !strings.Contains(out, "the stand-in /etc/samba/smb.conf in the dev directory does not include the generated file") {
		t.Fatalf("status:\n%s", out)
	}
}

func TestDemoRefusesRoot(t *testing.T) {
	old := geteuid
	geteuid = func() int { return 0 }
	defer func() { geteuid = old }()
	code, _, errOut := runCLI("", "demo", "--listen", "127.0.0.1:0")
	if code != 1 || !strings.Contains(errOut, "refuses to run as root") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if code, _, _ := runCLI("", "demo", "--reset", "-1s"); code != 2 {
		t.Fatalf("negative reset: %d", code)
	}
}

func TestResetMinutes(t *testing.T) {
	for d, want := range map[time.Duration]int{0: 0, 5 * time.Second: 1, time.Minute: 1, 30 * time.Minute: 30, 90 * time.Second: 2} {
		if got := resetMinutes(d); got != want {
			t.Errorf("%s: %d, want %d", d, got, want)
		}
	}
}

// TestLockHelperProcess is not a test on its own: TestLockTwoProcesses runs
// the test binary again with it selected, to hold the lock from a second OS
// process until its stdin closes.
func TestLockHelperProcess(t *testing.T) {
	path := os.Getenv("DISKYARD_LOCK_HELPER")
	if path == "" {
		t.Skip("helper for TestLockTwoProcesses")
	}
	unlock, err := (&store.Store{Path: path}).Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("locked")
	_, _ = io.Copy(io.Discard, os.Stdin)
	unlock()
}

func TestLockTwoProcesses(t *testing.T) {
	dir := devDir(t)
	if code, _, errOut := runCLI("", "status", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	old := store.LockWait
	store.LockWait = 200 * time.Millisecond
	defer func() { store.LockWait = old }()

	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelperProcess$")
	cmd.Env = append(os.Environ(), "DISKYARD_LOCK_HELPER="+filepath.Join(dir, "state.json"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "locked\n" {
		t.Fatalf("helper: %q %v", line, err)
	}

	add := []string{"share", "add", "media", "--path", "/mnt/media", "--public", "--dev", dir}
	code, _, errOut := runCLI("", add...)
	if code != 1 || !strings.Contains(errOut, "Another diskyard command is making changes") {
		t.Fatalf("while another process holds the lock: %d %s", code, errOut)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper: %v", err)
	}
	if code, _, errOut := runCLI("", add...); code != 0 {
		t.Fatalf("after the other process exited: %s", errOut)
	}
}

// In dev mode nothing printed on stdout, and no error, names the dev
// directory; the audit log records who did what through which door.
func TestDevPathsAndAudit(t *testing.T) {
	dir := devDir(t)
	run := func(stdin string, args ...string) (int, string) {
		t.Helper()
		code, out, errOut := runCLI(stdin, append(args, "--dev", dir)...)
		// The first stderr line is the dev-mode note, which names the
		// directory on purpose; nothing else may.
		rest := errOut
		if i := strings.Index(errOut, "\n"); i >= 0 && strings.HasPrefix(errOut, "dev mode in ") {
			rest = errOut[i+1:]
		}
		if strings.Contains(out, dir) || strings.Contains(rest, dir) {
			t.Errorf("%v shows the dev directory:\n%s\n%s", args, out, rest)
		}
		return code, out + rest
	}
	run("a good password\n", "user", "add", "alice")
	if code, out := run("", "share", "add", "media", "--path", "/mnt/media", "--rw", "alice", "--nfs", "192.0.2.0/24"); code != 0 {
		t.Fatal(out)
	}
	if _, out := run("", "share", "add", "bad", "--path", "/mnt/nowhere", "--public"); !strings.Contains(out, "/mnt/nowhere does not exist") {
		t.Fatal(out)
	}
	for _, args := range [][]string{{"status"}, {"status", "--json"}, {"share", "list"}, {"share", "list", "--json"}, {"share", "show", "media"}, {"share", "set", "media", "--comment", "x", "--dry-run"}} {
		if code, out := run("", args...); code != 0 {
			t.Fatalf("%v: %s", args, out)
		}
	}
	if _, out := run("", "status"); !strings.Contains(out, "share roots   /mnt, /srv") {
		t.Fatalf("status: %s", out)
	}
	mcpIn := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_status","arguments":{}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"delete_share","arguments":{"revision":1,"name":"media"}}}
`
	if _, out := run(mcpIn, "mcp", "--allow-changes"); !strings.Contains(out, `/etc/samba/diskyard.conf`) || !strings.Contains(out, `"revision":2,"warnings"`) {
		t.Fatalf("mcp: %s", out)
	}

	code, out := run("", "log", "--json")
	var body struct{ Entries []app.AuditEntry }
	if code != 0 || json.Unmarshal([]byte(out), &body) != nil {
		t.Fatalf("log: %s", out)
	}
	me := invoker()
	want := []string{"share.delete ok mcp", "share.create invalid cli", "share.create ok cli", "user.add ok cli"}
	if len(body.Entries) != len(want) {
		t.Fatalf("%+v", body.Entries)
	}
	for i, e := range body.Entries {
		if e.Action+" "+e.Outcome+" "+e.Via != want[i] || e.Actor != me {
			t.Errorf("entry %d: %+v, want %s by %s", i, e, want[i], me)
		}
	}
	code, out = run("", "log", "-n", "2")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 3 || !strings.Contains(lines[1], "share.create") || !strings.Contains(lines[2], "share.delete") || !strings.Contains(lines[2], "mcp") {
		t.Fatalf("log text:\n%s", out)
	}
	if code, _ := run("", "log", "-n", "0"); code != 2 {
		t.Fatalf("-n 0: %d", code)
	}
}

func TestInvoker(t *testing.T) {
	t.Setenv("SUDO_USER", "alice")
	got := invoker()
	if os.Getuid() == 0 {
		if !strings.HasSuffix(got, " (sudo: alice)") {
			t.Fatal(got)
		}
	} else if strings.Contains(got, "sudo") {
		t.Fatalf("SUDO_USER trusted from a non-root user: %q", got)
	}
}

func TestStorageAndBackupsCommands(t *testing.T) {
	dir := devDir(t)
	recent := time.Now().Add(-5 * time.Hour).UTC().Format(time.RFC3339)
	files := map[string]string{
		"fake/lsblk.json": `{"blockdevices":[{"name":"sda","path":"/dev/sda","size":4000787030016,"model":"Disk A","serial":"S1","rota":true,"type":"disk","tran":"sata"},
			{"name":"sdi","path":"/dev/sdi","size":32000000000,"model":"Stick","serial":"S9","rota":false,"type":"disk","tran":"usb"}]}`,
		"fake/smartctl-sda.json": `{"smart_status":{"passed":true},"temperature":{"current":30},"power_on_time":{"hours":100},
			"ata_smart_attributes":{"table":[{"id":5,"raw":{"value":3}}]}}`,
		"fake/smartctl-sdi.json":   "# exit 1\n" + `{"smartctl":{"messages":[{"string":"/dev/sdi: Unknown USB bridge [0x3346:0x1009 (0x510)]","severity":"error"}]}}`,
		"backups.json":             `[{"name":"offsite","kind":"restic","repository":"/srv/restic"},{"name":"pbs","kind":"pbs","repository":"backup@pbs!diskyard@pbs.example.com:store"}]`,
		"fake/restic-offsite.json": `[{"time":"` + recent + `","hostname":"nas","paths":["/mnt/media"],"short_id":"0123abcd"}]`,
	}
	for name, content := range files {
		if err := system.WriteAtomic(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != 0 {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		if strings.Contains(out, dir) {
			t.Errorf("%v shows the dev directory:\n%s", args, out)
		}
		return out
	}
	out := run("storage")
	for _, want := range []string{"/dev/sda", "4.0 TB", "/dev/sdi", "Pools: none found.",
		"no SMART", "sdi: The USB adapter this disk is connected through does not pass SMART on to smartctl (Unknown USB bridge",
		"Problems (1):\n  - Disk sda (Disk A, serial S1) has reallocated 3 sectors"} {
		if !strings.Contains(out, want) {
			t.Errorf("storage lacks %q:\n%s", want, out)
		}
	}
	var sv app.StorageView
	if err := json.Unmarshal([]byte(run("storage", "--json")), &sv); err != nil || len(sv.Disks) != 2 || len(sv.Problems) != 1 {
		t.Errorf("storage --json: %+v %v", sv, err)
	}

	if code, out, errOut := runCLI("", "share", "add", "media", "--path", "/mnt/media", "--public", "--dev", dir); code != 0 {
		t.Fatal(out, errOut)
	}
	out = run("backups")
	for _, want := range []string{"offsite  restic  ok", "pbs      pbs     unknown",
		"media  /mnt/media  offsite",
		"Problems (1):\n  - Backup pbs cannot be checked: proxmox-backup-client is not installed on this server."} {
		if !strings.Contains(out, want) {
			t.Errorf("backups lacks %q:\n%s", want, out)
		}
	}
	var bv app.BackupsView
	if err := json.Unmarshal([]byte(run("backups", "--json")), &bv); err != nil || len(bv.Backups) != 2 || len(bv.Shares) != 1 {
		t.Errorf("backups --json: %+v %v", bv, err)
	}
	if out := run("status"); !strings.HasSuffix(out, "For disks and pools run \"diskyard storage\"; for backups, \"diskyard backups\".\n") || strings.Contains(out, "problems") {
		t.Errorf("status:\n%s", out)
	}
}

func TestClientsAndAlertsCommands(t *testing.T) {
	dir := devDir(t)
	run := func(want int, args ...string) string {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		if strings.Contains(out, dir) {
			t.Errorf("%v shows the dev directory:\n%s", args, out)
		}
		if want != 0 {
			return errOut
		}
		return out
	}
	out := run(0, "clients")
	for _, want := range []string{"SMB: Samba is not installed", "NFS: The NFS server is not loaded"} {
		if !strings.Contains(out, want) {
			t.Errorf("clients lacks %q:\n%s", want, out)
		}
	}
	smb, err := os.ReadFile("../../internal/clients/testdata/smbstatus-sessions.json")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"fake/smbstatus.json":         string(smb),
		"proc/fs/nfsd/clients/3/info": "clientid: 0x1\naddress: \"192.0.2.31:875\"\nstatus: confirmed\nname: \"Linux NFSv4.2 media-box\"\nminor version: 2\n",
	}
	for name, content := range files {
		if err := system.WriteAtomic(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out = run(0, "clients")
	for _, want := range []string{"alice", "192.0.2.21", "SMB3_11", "documents, media", "nobody on SCANNER-2F", "NT1",
		"192.0.2.31  4.2      confirmed  Linux NFSv4.2 media-box"} {
		if !strings.Contains(out, want) {
			t.Errorf("clients lacks %q:\n%s", want, out)
		}
	}
	var cv app.ClientsView
	if err := json.Unmarshal([]byte(run(0, "clients", "--json")), &cv); err != nil || len(cv.SMB) != 4 || len(cv.NFS) != 1 {
		t.Errorf("clients --json: %+v %v", cv, err)
	}

	out = run(0, "alerts")
	if !strings.Contains(out, "Alerts are not configured") || !strings.Contains(out, "No problems found.") {
		t.Errorf("alerts:\n%s", out)
	}
	if out := run(1, "alerts", "test"); !strings.Contains(out, "Alerts are not configured") {
		t.Errorf("alerts test:\n%s", out)
	}
}

func TestFolderAndShareExtrasCommands(t *testing.T) {
	dir := devDir(t)
	run := func(want int, args ...string) string {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		if strings.Contains(out, dir) {
			t.Errorf("%v shows the dev directory:\n%s", args, out)
		}
		if want != 0 {
			return errOut
		}
		return out
	}
	if out := run(0, "folder", "list"); !strings.Contains(out, "Share roots:\n  /mnt\n  /srv") {
		t.Errorf("folder list:\n%s", out)
	}
	if out := run(0, "folder", "add", "/mnt/backup", "--mode", "2770"); out != "Created /mnt/backup (owner root, group users, mode 2770).\n" {
		t.Errorf("folder add: %q", out)
	}
	if out := run(1, "folder", "add", "/mnt/backup"); !strings.Contains(out, "/mnt/backup already exists (a folder)") {
		t.Errorf("folder add again: %q", out)
	}
	if out := run(1, "folder", "set", "/mnt/backup", "--group", "nosuchgroup"); !strings.Contains(out, `group "nosuchgroup" is not a group on this host`) {
		t.Errorf("folder set: %q", out)
	}
	if out := run(0, "folder", "set", "/mnt/backup", "--mode", "0770"); out != "Set /mnt/backup to group users, mode 0770.\n" {
		t.Errorf("folder set: %q", out)
	}
	if out := run(0, "folder", "list", "/mnt/backup"); !strings.HasPrefix(out, "/mnt/backup: owner root, group users, mode 0770\n") {
		t.Errorf("folder list PATH:\n%s", out)
	}
	if out := run(0, "folder", "list", "/mnt"); !strings.Contains(out, "backup/\n") {
		t.Errorf("folder list /mnt:\n%s", out)
	}

	if code, _, errOut := runCLI("a good password\n", "user", "add", "alice", "--dev", dir); code != 0 {
		t.Fatal(errOut)
	}
	run(0, "share", "add", "bin", "--path", "/mnt/backup", "--rw", "alice", "--recycle-bin")
	if out := run(0, "share", "show", "bin"); !strings.Contains(out, "recycle bin          on") {
		t.Errorf("share show lacks the recycle bin:\n%s", out)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "etc/samba/diskyard.conf")); err != nil || !strings.Contains(string(data), "vfs objects = recycle\n") {
		t.Errorf("generated file with a recycle bin:\n%s %v", data, err)
	}
	run(0, "share", "set", "bin", "--recycle-bin=false")
	if out := run(0, "share", "show", "bin"); !strings.Contains(out, "recycle bin          off") {
		t.Errorf("after turning the recycle bin off:\n%s", out)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "etc/samba/diskyard.conf")); err != nil || strings.Contains(string(data), "vfs objects") || strings.Contains(string(data), "recycle") {
		t.Errorf("generated file after turning the recycle bin off:\n%s %v", data, err)
	}
	// Time Machine (beta).
	if out := run(1, "share", "add", "tm", "--path", "/mnt/backup", "--time-machine", "--public"); !strings.Contains(out, model.TimeMachineAccessMsg) {
		t.Errorf("public time machine: %q", out)
	}
	if out := run(1, "share", "set", "bin", "--time-machine", "--recycle-bin"); !strings.Contains(out, model.TimeMachineRecycleBinMsg) {
		t.Errorf("time machine with a recycle bin: %q", out)
	}
	run(0, "share", "set", "bin", "--time-machine", "--time-machine-max-gb", "750")
	if out := run(0, "share", "show", "bin"); !strings.Contains(out, "time machine         on (beta), at most 750 GB") {
		t.Errorf("share show lacks Time Machine:\n%s", out)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "etc/samba/diskyard.conf")); err != nil ||
		!strings.Contains(string(data), "vfs objects = fruit streams_xattr\n") || !strings.Contains(string(data), "fruit:time machine max size = 750G\n") {
		t.Errorf("generated file with Time Machine:\n%s %v", data, err)
	}
	if out := run(0, "share", "time-machine"); !strings.Contains(out, "Macs will not find bin on their own") || !strings.Contains(out, "Connect to Server") || !strings.Contains(out, "beta") {
		t.Errorf("share time-machine:\n%s", out)
	}
	run(0, "share", "set", "bin", "--time-machine=false")
	if out := run(0, "share", "show", "bin"); !strings.Contains(out, "time machine         off") {
		t.Errorf("after turning Time Machine off:\n%s", out)
	}
	if out := run(0, "share", "time-machine"); !strings.HasPrefix(out, "No share is a Time Machine destination.") {
		t.Errorf("share time-machine with none:\n%s", out)
	}
	if out := run(1, "share", "add", "gone", "--path", "/mnt/gone", "--rw", "alice"); !strings.Contains(out, "the folder /mnt/gone does not exist; create it first") {
		t.Errorf("missing folder: %q", out)
	}
}
