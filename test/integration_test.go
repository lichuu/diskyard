//go:build integration

// Package integration checks the generated files and the account commands
// against the real tools. Run it through test/integration.sh, which runs it in
// throwaway Debian, Ubuntu and Arch containers: the account test creates and
// deletes real system accounts, so it only runs when
// DISKYARD_INTEGRATION_ACCOUNTS=1 says the machine is disposable.
package integration

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/model"
	"diskyard/internal/render"
	"diskyard/internal/system"
)

var ctx = context.Background()

var runner = system.ExecRunner{}

func requireTool(t *testing.T, tool string) {
	t.Helper()
	if !runner.Has(tool) {
		t.Fatalf("%s is not installed; this test needs real Samba", tool)
	}
}

func intp(i int) *int { return &i }

// awkwardShares are valid by model.Validate but exercise everything that could
// trip Samba's parser: spaces, non-ASCII, brackets, comment characters,
// quotes Samba does not strip, every access mode, the longest name.
func awkwardShares() []model.Share {
	smb := func(access string, users map[string]string) model.SMB {
		return model.SMB{Enabled: true, Browseable: true, Access: access, Users: users}
	}
	full := smb(model.AccessPrivate, map[string]string{"alice": "rw", "bob": "ro"})
	full.ForceUser, full.ForceGroup, full.CreateMask, full.DirectoryMask = "nobody", "users", "0664", "0775"
	full.Browseable = false
	return []model.Share{
		{Name: "public", Path: "/srv/My Films/日本語 été", Comment: "Ünïcödé comment, with = and ; and #", SMB: smb(model.AccessPublic, nil)},
		{Name: "secure.share", Path: "/mnt/a [b] #c ;d", SMB: smb(model.AccessSecure, map[string]string{"alice": "rw"})},
		{Name: "secure-nowriters", Path: "/mnt/dots.and-dashes_x/v1.2", SMB: smb(model.AccessSecure, nil)},
		{Name: "Private_1", Path: "/mnt/it's =equals= & more", Comment: "it's [not] a section", SMB: full},
		{Name: "2024", Path: "/mnt/single inner spaces kept", SMB: smb(model.AccessPrivate, map[string]string{"carol": "ro"})},
		{Name: strings.Repeat("x", 62) + "Z", Path: "/mnt/" + strings.Repeat("long/", 40) + "end", SMB: smb(model.AccessPublic, nil)},
		{Name: "nfs-only", Path: "/mnt/nfs only", NFS: model.NFS{Enabled: true, FSID: 3, Clients: []model.NFSClient{
			{Host: "192.168.1.0/24", Squash: model.SquashAll, AnonUID: intp(65534)},
		}}},
	}
}

func testparm(t *testing.T, args ...string) system.Result {
	t.Helper()
	res, err := runner.Run(ctx, "testparm", args, "")
	if err != nil {
		t.Fatal(err)
	}
	return res
}

var sectionRe = regexp.MustCompile(`(?m)^\[(.*)\]$`)

func sections(out string) []string {
	var names []string
	for _, m := range sectionRe.FindAllStringSubmatch(out, -1) {
		if m[1] != "global" {
			names = append(names, m[1])
		}
	}
	return names
}

func TestTestparmAcceptsAwkwardShares(t *testing.T) {
	requireTool(t, "testparm")
	st := &model.State{Shares: awkwardShares()}
	if err := st.Validate(); err != nil {
		t.Fatalf("test shares are not valid: %v", err)
	}
	file := filepath.Join(t.TempDir(), "diskyard.conf")
	if err := os.WriteFile(file, []byte(render.Samba(st)), 0o644); err != nil {
		t.Fatal(err)
	}

	res := testparm(t, "-s", file)
	if res.Code != 0 {
		t.Fatalf("testparm exited %d:\n%s", res.Code, res.Stderr)
	}
	var want []string
	for _, s := range st.Sorted() {
		if s.SMB.Enabled {
			want = append(want, s.Name)
		}
	}
	if got := sections(res.Stdout); !slices.Equal(got, want) {
		t.Fatalf("sections %q, want %q\n%s", got, want, res.Stdout)
	}

	for _, s := range st.Shares {
		if !s.SMB.Enabled {
			continue
		}
		for param, want := range map[string]string{"path": s.Path, "comment": s.Comment} {
			res := testparm(t, "-s", file, "--section-name", s.Name, "--parameter-name", param)
			if res.Code != 0 {
				t.Fatalf("[%s] %s: testparm exited %d: %s", s.Name, param, res.Code, res.Stderr)
			}
			if got := strings.TrimSuffix(res.Stdout, "\n"); got != want {
				t.Errorf("[%s] %s = %q, want %q", s.Name, param, got, want)
			}
		}
	}
	res = testparm(t, "-s", file, "--section-name", "Private_1", "--parameter-name", "valid users")
	if got := strings.TrimSpace(res.Stdout); got != "alice bob" {
		t.Errorf("valid users = %q", got)
	}
}

// TestSetupAndApply runs the real Apply and Setup against files in a temp
// directory: testparm must accept both the generated include and the minimal
// smb.conf that setup writes where there is none (as on Arch).
func TestSetupAndApply(t *testing.T) {
	requireTool(t, "testparm")
	dir := t.TempDir()
	cfg := system.DevConfig(dir)
	sys := &system.System{Cfg: cfg, Runner: runner}

	var smbOnly []model.Share
	for _, s := range awkwardShares() {
		if s.SMB.Enabled {
			s.NFS.Enabled = false
			smbOnly = append(smbOnly, s)
		}
	}
	st := &model.State{Shares: smbOnly}
	// No smbd runs in the container, so the reload warning is expected.
	if _, err := sys.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cfg.SambaInclude + ".new"); !os.IsNotExist(err) {
		t.Fatal(".new file left behind")
	}

	changed, err := sys.Setup()
	if err != nil || !changed {
		t.Fatalf("setup: changed=%v err=%v", changed, err)
	}
	res := testparm(t, "-s", cfg.SambaMain)
	if res.Code != 0 {
		t.Fatalf("testparm on the minimal smb.conf exited %d:\n%s", res.Code, res.Stderr)
	}
	if got := sections(res.Stdout); len(got) != len(smbOnly) {
		t.Fatalf("smb.conf does not pull in the include: sections %q", got)
	}
	for param, want := range map[string]string{"server role": "standalone server", "map to guest": "Bad User"} {
		res := testparm(t, "-s", "-v", cfg.SambaMain, "--section-name", "global", "--parameter-name", param)
		if got := strings.TrimSpace(res.Stdout); !strings.EqualFold(got, want) {
			t.Errorf("%s = %q, want %q", param, got, want)
		}
	}
	if changed, err := sys.Setup(); err != nil || changed {
		t.Fatalf("second setup: changed=%v err=%v", changed, err)
	}
}

// TestShareUsers checks the account flags (useradd, nologin, the users group)
// and the smbpasswd/pdbedit calls on the real tools of each distribution.
func TestShareUsers(t *testing.T) {
	if os.Getenv("DISKYARD_INTEGRATION_ACCOUNTS") != "1" {
		t.Skip("creates real accounts; set DISKYARD_INTEGRATION_ACCOUNTS=1 on a disposable machine")
	}
	for _, tool := range []string{"useradd", "userdel", "getent", "pdbedit", "smbpasswd"} {
		requireTool(t, tool)
	}
	sys := &system.System{Cfg: system.DefaultConfig(), Runner: runner}
	const name = "sdtest"

	// Arch ships no smb.conf, and smbpasswd will not run without one: the
	// operation must say to run setup, and leave no account behind.
	if _, err := os.Stat(sys.Cfg.SambaMain); os.IsNotExist(err) {
		t.Log("no smb.conf: checking the setup hint, then running setup")
		if err := sys.AddUser(ctx, name, "first password"); err == nil || !strings.Contains(err.Error(), "diskyard setup") {
			t.Fatalf("without smb.conf: %v", err)
		}
		if res, _ := runner.Run(ctx, "getent", []string{"passwd", name}, ""); res.Code == 0 {
			t.Fatal("account left behind")
		}
	}
	if _, err := sys.Setup(); err != nil {
		t.Fatal(err)
	}

	if err := sys.AddUser(ctx, name, "first password"); err != nil {
		t.Fatal(err)
	}
	res, _ := runner.Run(ctx, "getent", []string{"passwd", name}, "")
	f := strings.Split(strings.TrimSpace(res.Stdout), ":")
	if len(f) != 7 || f[4] != "diskyard share user" || !strings.HasSuffix(f[6], "/nologin") {
		t.Fatalf("account %q", res.Stdout)
	}
	if _, err := os.Stat(f[6]); err != nil {
		t.Fatalf("login shell %s does not exist: %v", f[6], err)
	}
	if _, err := os.Stat(f[5]); !os.IsNotExist(err) {
		t.Fatalf("a home directory %s was created", f[5])
	}
	users, err := sys.ListUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(users, func(u system.User) bool { return u.Name == name }); i < 0 || !users[i].Managed || users[i].UID < 1000 {
		t.Fatalf("users %+v", users)
	}
	if err := sys.AddUser(ctx, name, "first password"); err == nil {
		t.Fatal("duplicate accepted")
	}
	if err := sys.AddUser(ctx, "root", "first password"); err == nil || !strings.Contains(err.Error(), "system account") {
		t.Fatalf("root: %v", err)
	}
	if err := sys.SetPassword(ctx, name, "second password"); err != nil {
		t.Fatal(err)
	}
	if err := sys.DeleteUser(ctx, name); err != nil {
		t.Fatal(err)
	}
	if res, _ := runner.Run(ctx, "getent", []string{"passwd", name}, ""); res.Code == 0 {
		t.Fatal("managed account not removed")
	}
	users, err = sys.ListUsers(ctx)
	if err != nil || slices.ContainsFunc(users, func(u system.User) bool { return u.Name == name }) {
		t.Fatalf("share user not removed: %+v %v", users, err)
	}
}

// sectionText returns the lines of one section of testparm -s output.
func sectionText(out, name string) string {
	start := strings.Index(out, "["+name+"]\n")
	if start < 0 {
		return ""
	}
	rest := out[start+len(name)+3:]
	if end := strings.Index(rest, "\n["); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

// TestTestparmAcceptsRecycleBin: real Samba accepts a recycle bin share and
// ordinary shares beside it in one file, and testparm -s shows the recycle
// bin share with its recycle options and one vfs objects line.
func TestTestparmAcceptsRecycleBin(t *testing.T) {
	requireTool(t, "testparm")
	private := model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate, Users: map[string]string{"alice": "rw"}}
	bin := private
	bin.RecycleBin = true
	st := &model.State{Shares: []model.Share{
		{Name: "bin", Path: "/srv/bin", SMB: bin},
		{Name: "plain", Path: "/srv/plain", SMB: model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic}},
		{Name: "plain2", Path: "/srv/plain2", SMB: private},
	}}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "diskyard.conf")
	if err := os.WriteFile(file, []byte(render.Samba(st)), 0o644); err != nil {
		t.Fatal(err)
	}
	res := testparm(t, "-s", file)
	if res.Code != 0 {
		t.Fatalf("testparm exited %d:\n%s", res.Code, res.Stderr)
	}
	if got := sections(res.Stdout); !slices.Equal(got, []string{"bin", "plain", "plain2"}) {
		t.Fatalf("sections %q\n%s", got, res.Stdout)
	}
	lower := strings.ToLower(res.Stdout)
	sec := sectionText(lower, "bin")
	if strings.Count(sec, "vfs objects") != 1 {
		t.Errorf("[bin] has %d vfs objects lines:\n%s", strings.Count(sec, "vfs objects"), sec)
	}
	for _, w := range []string{"vfs objects = recycle\n", "recycle:repository = .recycle/%u\n", "recycle:keeptree = yes\n", "recycle:versions = yes\n", "recycle:touch = yes\n", "recycle:directory_mode = 0770\n"} {
		if !strings.Contains(sec, w) {
			t.Errorf("[bin] lacks %q in testparm -s:\n%s", w, sec)
		}
	}
	for _, name := range []string{"plain", "plain2"} {
		if sec := sectionText(lower, name); strings.Contains(sec, "vfs objects") || strings.Contains(sec, "recycle") {
			t.Errorf("[%s] got vfs settings:\n%s", name, sec)
		}
	}
	// Whether the module is installed is what diskyard checks before
	// saving; logged, not asserted, since the test image installs samba
	// without recommended packages.
	sys := &system.System{Runner: runner}
	t.Logf("vfs module check for recycle: %v", sys.CheckVFSModules([]string{"recycle"}))
}

// TestTestparmAcceptsPreviousVersions: real Samba accepts the shadow_copy2
// settings for a ZFS and a Btrfs share, with the modules in diskyard's
// order beside the other vfs modules.
func TestTestparmAcceptsPreviousVersions(t *testing.T) {
	requireTool(t, "testparm")
	zfs := model.SMB{Enabled: true, Browseable: true, Access: model.AccessPrivate, Users: map[string]string{"alice": "rw"},
		RecycleBin: true, Audit: true, WindowsACLs: true, PreviousVersions: true, PreviousVersionsFrom: model.VersionsZFS}
	btr := model.SMB{Enabled: true, Browseable: true, Access: model.AccessPublic, PreviousVersions: true, PreviousVersionsFrom: model.VersionsBtrfs}
	st := &model.State{Shares: []model.Share{{Name: "media", Path: "/tank/media", SMB: zfs}, {Name: "archive", Path: "/srv/archive", SMB: btr}}}
	if err := st.Validate(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "diskyard.conf")
	if err := os.WriteFile(file, []byte(render.Samba(st)), 0o644); err != nil {
		t.Fatal(err)
	}
	res := testparm(t, "-s", file)
	if res.Code != 0 {
		t.Fatalf("testparm exited %d:\n%s", res.Code, res.Stderr)
	}
	lower := strings.ToLower(res.Stdout)
	for _, w := range []string{"vfs objects = full_audit shadow_copy2 acl_xattr recycle\n", "shadow:snapdir = .zfs/snapshot\n",
		"shadow:snapprefix = ^diskyard-[a-z][a-z]*$\n", "shadow:format = _%y-%m-%d_%h.%m.%sz\n", "shadow:localtime = no\n"} {
		if !strings.Contains(sectionText(lower, "media"), w) {
			t.Errorf("[media] lacks %q:\n%s", w, sectionText(lower, "media"))
		}
	}
	if sec := sectionText(lower, "archive"); !strings.Contains(sec, "vfs objects = shadow_copy2\n") || !strings.Contains(sec, "shadow:snapdir = .snapshots\n") {
		t.Errorf("[archive]:\n%s", sec)
	}
}
