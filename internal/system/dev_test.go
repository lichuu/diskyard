package system

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/model"
)

// Two dev hosts on one directory stand for serve --dev and the command line:
// each sees the accounts the other wrote, because neither keeps them.
func TestDevHostSharesAccounts(t *testing.T) {
	dir := t.TempDir()
	server, err := DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.AddUser(ctx, "alice", goodPassword); err != nil {
		t.Fatal(err)
	}
	users, err := server.ListUsers(ctx)
	if err != nil || len(users) != 1 || users[0].Name != "alice" {
		t.Fatalf("server does not see the user added elsewhere: %+v %v", users, err)
	}
	// The server's next change must not write its old copy over alice.
	if err := server.AddUser(ctx, "bob", goodPassword); err != nil {
		t.Fatal(err)
	}
	if users, err := cli.ListUsers(ctx); err != nil || len(users) != 2 {
		t.Fatalf("after a change on the other side: %+v %v", users, err)
	}
	if err := server.DeleteUser(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := cli.UserExists(ctx, "alice"); ok {
		t.Fatal("deleted account still seen")
	}
	data, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil || strings.Contains(string(data), goodPassword) {
		t.Fatalf("accounts file: %s %v", data, err)
	}

	// A file damaged later fails the command rather than reading as empty.
	writeFile(t, filepath.Join(dir, "accounts.json"), "{broken")
	if _, err := server.ListUsers(ctx); err == nil {
		t.Fatal("damaged accounts file read as an answer")
	}
}

func TestDevServicesFile(t *testing.T) {
	tests := []struct {
		name, file        string
		smbInst, nfsInst  bool
		smbActive, nfsAct string
		smbUnit           string
	}{
		{"absent", "", true, true, "active", "active", "smbd"},
		{"stopped", `{"smbd":"inactive","nfs-server":"failed"}`, true, true, "inactive", "failed", "smbd"},
		{"samba missing", `{"smbd":"missing"}`, false, true, "unknown", "active", ""},
		{"arch name", `{"smbd":"","smb":"active"}`, true, true, "active", "active", "smb"},
		{"nfs missing", `{"nfs-server":""}`, true, false, "active", "unknown", "smbd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := DevHost(dir)
			if err != nil {
				t.Fatal(err)
			}
			if tt.file != "" {
				writeFile(t, filepath.Join(dir, "services.json"), tt.file)
			}
			st := s.Status(ctx, &model.State{})
			if st.Samba.Installed != tt.smbInst || st.NFS.Installed != tt.nfsInst || st.Samba.Active != tt.smbActive ||
				st.NFS.Active != tt.nfsAct || st.Samba.Unit != tt.smbUnit {
				t.Fatalf("samba %+v nfs %+v", st.Samba, st.NFS)
			}
		})
	}
	// Read on every call: a change to the file shows at once.
	dir := t.TempDir()
	s, err := DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "services.json"), `{"smbd":"inactive"}`)
	if st := s.Status(ctx, &model.State{}); st.Samba.Active != "inactive" {
		t.Fatalf("%+v", st.Samba)
	}
	if err := os.Remove(filepath.Join(dir, "services.json")); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(ctx, &model.State{}); st.Samba.Active != "active" {
		t.Fatalf("after removing the file: %+v", st.Samba)
	}
	writeFile(t, filepath.Join(dir, "services.json"), `{broken`)
	if st := s.Status(ctx, &model.State{}); st.Samba.Active != "unknown" {
		t.Fatalf("damaged file: %+v", st.Samba)
	}
}

func TestDevRunnerCallsBounded(t *testing.T) {
	r := NewDevRunner()
	for i := 0; i < maxCalls+50; i++ {
		if _, err := r.Run(ctx, "getent", []string{"passwd", "--", "root"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.Calls) != maxCalls {
		t.Fatalf("%d calls kept", len(r.Calls))
	}
}

func TestHostPath(t *testing.T) {
	s := &System{Root: "/srv/fake"}
	for in, want := range map[string]string{
		"/mnt/media":         "/srv/fake/mnt/media",
		"/":                  "/srv/fake",
		"/../../etc/passwd":  "/srv/fake/etc/passwd",
		"/mnt/../../etc":     "/srv/fake/etc",
		"relative/../../etc": "/srv/fake/etc",
	} {
		if got := s.HostPath(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	// A real host is untouched.
	if got := (&System{}).HostPath("/mnt/../etc"); got != "/mnt/../etc" {
		t.Errorf("real host: %q", got)
	}
	if got := s.Scrub("lstat /srv/fake/mnt/x: denied"); got != "lstat /mnt/x: denied" {
		t.Errorf("scrub: %q", got)
	}
}

// Paths are as on a real host; the fake host's directory never shows, and a
// link cannot lead a share out of it.
func TestDevHostPaths(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Cfg.SambaInclude != "/etc/samba/diskyard.conf" || strings.Join(s.Cfg.ShareRoots, ",") != "/mnt,/srv" {
		t.Fatalf("config: %+v", s.Cfg)
	}
	if err := s.CheckPath("/mnt/media"); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "mnt", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "mnt", "media"), filepath.Join(dir, "mnt", "inside")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/mnt/escape":     "leads outside the server's files",
		"/mnt/inside":     "Use the real path, /mnt/media",
		"/mnt/missing":    "/mnt/missing does not exist",
		"/etc":            "outside the allowed share roots (/mnt, /srv)",
		"/mnt":            "share root itself",
		"/mnt/../../etc":  "Use the real path, /etc",
		"/../../tmp/mnt0": "does not exist",
	} {
		err := s.CheckPath(path)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), dir) {
			t.Errorf("%s: %v", path, err)
		}
	}
	st := &model.State{Shares: []model.Share{{Name: "media", Path: "/mnt/media",
		SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic}}}}
	if _, err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	conf, err := os.ReadFile(filepath.Join(dir, "etc", "samba", "diskyard.conf"))
	if err != nil || !strings.Contains(string(conf), "path = /mnt/media") || strings.Contains(string(conf), dir) {
		t.Fatalf("generated file: %s %v", conf, err)
	}
	if status := s.Status(ctx, st); !status.InSync || status.IncludeLine != "include = /etc/samba/diskyard.conf" {
		t.Fatalf("status: %+v", status)
	}
}

func TestDevFakeStatusTools(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sys, err := DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := sys.Runner.(*DevRunner)
	for _, tool := range []string{"lsblk", "smartctl", "zpool", "restic", "borg", "proxmox-backup-client", "kopia", "smbstatus"} {
		if r.Has(tool) {
			t.Errorf("%s installed without its files", tool)
		}
	}
	files := map[string]string{
		"fake/lsblk.json":                 `{"blockdevices":[]}`,
		"fake/smbstatus.json":             "# exit 1\n{\"sessions\":{}}",
		"fake/smbstatus.json.stderr":      "smbd is not running\n",
		"fake/smartctl-sda.json":          "# exit 4\n{\"smart_status\":{\"passed\":true}}",
		"fake/zpool-list.txt":             "tank\t1\t1\t0\tONLINE\n",
		"fake/restic-offsite.json":        "[]",
		"fake/restic-offsite.json.stderr": "a warning\n",
		"fake/kopia-nas.json":             "[\n]",
		"backups.json": `[{"name":"offsite","kind":"restic","repository":"/srv/restic"},` +
			`{"name":"nas","kind":"kopia","repository":"/etc/diskyard/nas.kopia.config"}]`,
	}
	for name, content := range files {
		if err := WriteAtomic(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if sys, err = DevHost(dir); err != nil {
		t.Fatal(err)
	}
	r = sys.Runner.(*DevRunner)
	ctx := context.Background()
	res, err := r.Run(ctx, "smartctl", []string{"--json=c", "/dev/sda"}, "")
	if err != nil || res.Code != 4 || res.Stdout != `{"smart_status":{"passed":true}}` {
		t.Errorf("smartctl sda: %+v %v", res, err)
	}
	if res, err := r.Run(ctx, "smbstatus", []string{"--json"}, ""); err != nil || res.Code != 1 || res.Stdout != `{"sessions":{}}` || res.Stderr != "smbd is not running\n" {
		t.Errorf("smbstatus: %+v %v", res, err)
	}
	if res, _ := r.Run(ctx, "smartctl", []string{"/dev/sdz"}, ""); res.Code != 2 || !strings.Contains(res.Stdout, "/dev/sdz failed: No such device") {
		t.Errorf("smartctl sdz: %+v", res)
	}
	// No path in an argument can reach a file outside fake/.
	if res, _ := r.Run(ctx, "smartctl", []string{"/dev/../../backups"}, ""); res.Code != 2 {
		t.Errorf("smartctl traversal: %+v", res)
	}
	if res, _ := r.Run(ctx, "zpool", []string{"status", "-p"}, ""); res.Code != 1 {
		t.Errorf("zpool status without its file: %+v", res)
	}
	res, err = r.RunEnv(ctx, "restic", []string{"--repo", "/srv/restic", "--no-lock", "--json", "snapshots"}, []string{"RESTIC_PASSWORD=hunter2"}, 0)
	if err != nil || res.Code != 0 || res.Stdout != "[]" || res.Stderr != "a warning\n" {
		t.Errorf("restic: %+v %v", res, err)
	}
	if res, _ := r.RunEnv(ctx, "restic", []string{"--repo", "/elsewhere"}, nil, 0); res.Code == 0 {
		t.Errorf("restic for an unknown repository: %+v", res)
	}
	if _, err := r.RunEnv(ctx, "restic", nil, []string{"LD_PRELOAD=/x"}, 0); err == nil {
		t.Error("LD_PRELOAD accepted")
	}
	res, err = r.RunEnv(ctx, "kopia", []string{"--config-file", "/etc/diskyard/nas.kopia.config", "snapshot", "list", "--all", "--json"}, []string{"KOPIA_PASSWORD=hunter2"}, 0)
	if err != nil || res.Code != 0 || res.Stdout != "[\n]" {
		t.Errorf("kopia: %+v %v", res, err)
	}
	if res, _ := r.RunEnv(ctx, "kopia", []string{"--config-file", "/etc/diskyard/other.kopia.config"}, nil, 0); res.Code == 0 || !strings.Contains(res.Stderr, "repository is not connected") {
		t.Errorf("kopia for an unknown config file: %+v", res)
	}
	if _, err := r.RunEnv(ctx, "borg", nil, nil, 0); err == nil {
		t.Error("borg without its files ran")
	}
	for _, c := range r.Calls {
		if strings.Contains(c, "hunter2") {
			t.Errorf("an environment value was recorded: %q", c)
		}
	}
	if err := WriteAtomic(filepath.Join(dir, "backups.json"), []byte(`[{"name":"x","kind":"restic","repository":"/r","extra":1}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DevHost(dir); err == nil || strings.Contains(err.Error(), dir) {
		t.Errorf("damaged backups.json: %v", err)
	}
}
