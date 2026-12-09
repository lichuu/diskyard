package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/store"
	"diskyard/internal/system"
	"diskyard/internal/web"
)

func TestReadLine(t *testing.T) {
	tests := []struct {
		in, want, wantErr string
	}{
		{"secret password\n", "secret password", ""},
		{"secret password\r\n", "secret password", ""},
		{"no newline at end", "no newline at end", ""},
		{"first\nsecond\n", "first", ""},
		{"  spaces kept  \n", "  spaces kept  ", ""},
		{"\n", "", ""},
		{"", "", "no password given"},
	}
	for _, tt := range tests {
		got, err := readLine(strings.NewReader(tt.in))
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%q: got %q, %v", tt.in, got, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%q: got %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
	if _, err := readLine(iotest.ErrReader(errors.New("disk on fire"))); err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Errorf("read error: %v", err)
	}
}

// testConfig writes a config whose files all live in a temp dir.
func testConfig(t *testing.T) (path string, cfg system.Config) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "mnt", "media"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg = system.DevConfig(dir)
	cfg.SecureCookies = true
	path = filepath.Join(dir, "config.json")
	if err := system.SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	return path, cfg
}

func runCLI(stdin string, args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = run(args, strings.NewReader(stdin), &out, &errb)
	return code, out.String(), errb.String()
}

func TestPasswd(t *testing.T) {
	path, cfg := testConfig(t)
	code, _, stderr := runCLI("a long admin password\n", "passwd", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got, err := system.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := web.CheckPassword(got.AdminPasswordHash, "a long admin password"); !ok || err != nil {
		t.Fatalf("hash does not match: %v %v", ok, err)
	}
	// Everything else in the config is kept.
	got.AdminPasswordHash = ""
	if got.StateFile != cfg.StateFile || got.SambaMain != cfg.SambaMain || len(got.ShareRoots) != 1 {
		t.Fatalf("config changed: %+v", got)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("config mode: %v %v", fi.Mode(), err)
	}
	if strings.Contains(stderr, "a long admin password") {
		t.Fatal("password echoed")
	}

	for _, in := range []string{"short\n", "", "bad\x01password\n"} {
		before, _ := os.ReadFile(path)
		if code, _, _ := runCLI(in, "passwd", "--config", path); code != 1 {
			t.Errorf("%q: exit %d", in, code)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Errorf("%q: config changed by a refused password", in)
		}
	}
}

func TestPasswdCreatesMissingConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "config.json")
	if code, _, stderr := runCLI("a long admin password\n", "passwd", "--config", path); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got, err := system.LoadConfig(path)
	if err != nil || got.AdminPasswordHash == "" || got.StateFile != system.DefaultConfig().StateFile {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestSetup(t *testing.T) {
	path, cfg := testConfig(t)
	code, stdout, stderr := runCLI("", "setup", "--config", path)
	if code != 0 || !strings.Contains(stdout, "added") {
		t.Fatalf("exit %d: %s %s", code, stdout, stderr)
	}
	conf, err := os.ReadFile(cfg.SambaMain)
	if err != nil || !strings.Contains(string(conf), "include = "+cfg.SambaInclude) {
		t.Fatalf("smb.conf: %s %v", conf, err)
	}
	code, stdout, _ = runCLI("", "setup", "--config", path)
	if code != 0 || !strings.Contains(stdout, "already includes") {
		t.Fatalf("second run: %d %s", code, stdout)
	}
}

func TestRender(t *testing.T) {
	path, cfg := testConfig(t)
	state := `{"revision":1,"shares":[{"name":"media","path":"` + filepath.Join(filepath.Dir(cfg.StateFile), "mnt", "media") +
		`","smb":{"enabled":true,"access":"public"},"nfs":{"enabled":true,"clients":[{"host":"*","squash":"root"}]}}]}`
	if err := os.WriteFile(cfg.StateFile, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLI("", "render", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{"### " + cfg.SambaInclude, "[media]", "### " + cfg.NFSExports, "*(rw,sync"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("output lacks %q:\n%s", want, stdout)
		}
	}
	// render only prints.
	if _, err := os.Stat(cfg.SambaInclude); !os.IsNotExist(err) {
		t.Fatal("render wrote a file")
	}

	bad := strings.Replace(state, `"name":"media"`, `"name":"bad name"`, 1)
	if err := os.WriteFile(cfg.StateFile, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCLI("", "render", "--config", path); code != 1 || !strings.Contains(stderr, "not valid") {
		t.Fatalf("invalid state: %d %s", code, stderr)
	}
}

func TestApplyNothingToDo(t *testing.T) {
	// An empty state with no generated files touches nothing and runs no
	// command, so it is safe to run with the real runner.
	path, cfg := testConfig(t)
	if code, stdout, stderr := runCLI("", "apply", "--config", path); code != 0 || !strings.Contains(stdout, "applied") {
		t.Fatalf("exit %d: %s %s", code, stdout, stderr)
	}
	if _, err := os.Stat(cfg.SambaInclude); !os.IsNotExist(err) {
		t.Fatal("apply wrote a file with nothing to share")
	}
}

func TestUsageErrors(t *testing.T) {
	path, _ := testConfig(t)
	tests := []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "usage"},
		{[]string{"bogus"}, 2, "unknown command"},
		{[]string{"setup", "--nope"}, 2, "flag provided but not defined"},
		{[]string{"setup", "--config", path, "extra"}, 1, "unexpected argument"},
		{[]string{"render", "--config", filepath.Join(t.TempDir(), "missing.json")}, 1, "no such file"},
	}
	for _, tt := range tests {
		code, _, stderr := runCLI("", tt.args...)
		if code != tt.code || !strings.Contains(stderr, tt.want) {
			t.Errorf("%v: exit %d, stderr %q", tt.args, code, stderr)
		}
	}
	if code, stdout, _ := runCLI("", "version"); code != 0 || strings.TrimSpace(stdout) != version {
		t.Errorf("version: %d %q", code, stdout)
	}
}

// With single sign-on giving only viewers, serve refuses to start unless an
// admin password is set.
func TestServeNeedsAWayToBeAdmin(t *testing.T) {
	path, cfg := testConfig(t)
	cfg.OIDC = &system.OIDCConfig{Issuer: "https://id.example.com", ClientID: "diskyard",
		RedirectURL: "https://shares.example.com/api/oidc/callback", ViewerGroups: []string{"family"}}
	if err := system.SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCLI("", "serve", "--config", path, "--listen", "127.0.0.1:0")
	if code != 1 || !strings.Contains(errOut, "nobody could be admin") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

// The start-up line about the admin password fits how sign-in is set up.
func TestPasswordNote(t *testing.T) {
	sso := func(disable bool, admins ...string) *system.Config {
		return &system.Config{OIDC: &system.OIDCConfig{AllowedSubjects: admins, ViewerGroups: []string{"family"}, DisablePassword: disable}}
	}
	for _, tt := range []struct {
		name string
		cfg  *system.Config
		hash string
		want string
	}{
		{"password set", &system.Config{}, "x", ""},
		{"no password, no single sign-on", &system.Config{}, "", `no admin password is set; run "diskyard passwd --config /etc/diskyard/config.json"`},
		{"single sign-on admins, password off", sso(true, "alice"), "", ""},
		{"single sign-on admins, password allowed", sso(false, "alice"), "", "password sign-in is off because no admin password is set; sign in with single sign-on"},
		{"single sign-on admins and a password", sso(false, "alice"), "x", ""},
		{"single sign-on viewers only", sso(false), "", `no admin password is set; run "diskyard passwd --config /etc/diskyard/config.json"`},
	} {
		if got := passwordNote(tt.cfg, tt.hash, "/etc/diskyard/config.json"); got != tt.want {
			t.Errorf("%s: %q", tt.name, got)
		}
	}
}

// Changing the admin password disconnects the apps approved by signing in
// with it, and only those.
func TestPasswdRevokesAppsApprovedWithIt(t *testing.T) {
	path, cfg := testConfig(t)
	sys := &system.System{Cfg: cfg, Runner: system.ExecRunner{}}
	a := app.New(sys, &store.Store{Path: sys.HostPath(cfg.StateFile)})
	now := time.Now()
	c, err := a.RegisterOAuthClient(context.Background(), app.OAuthClientInput{Name: "Claude Code", RedirectURIs: []string{"http://127.0.0.1:9/cb"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := a.CreateOAuthGrant(context.Background(), app.OAuthGrantInput{Client: c, Role: "admin", ApprovedBy: web.PasswordActor, Resource: "http://127.0.0.1:8480/mcp"}, now)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := a.CreateOAuthGrant(context.Background(), app.OAuthGrantInput{Client: c, Role: "viewer", ApprovedBy: "sub:abc <a@example.com>", Resource: "http://127.0.0.1:8480/mcp"}, now)
	if err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLI("a long admin password\n", "passwd", "--config", path)
	if code != 0 || !strings.Contains(stderr, "disconnected 1 app(s)") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if _, st, _ := a.AuthenticateOAuth(mine.Access, time.Now()); st != app.OAuthTokenUnknown {
		t.Error("an app approved with the old password still works")
	}
	if _, st, _ := a.AuthenticateOAuth(theirs.Access, time.Now()); st != app.OAuthTokenOK {
		t.Error("a single sign-on user's app was disconnected")
	}
	entries, _ := a.AuditEntries(5)
	if len(entries) == 0 || entries[0].Action != "oauth.revoke" || entries[0].Target != "Claude Code (admin)" || entries[0].Via != "cli" {
		t.Fatalf("audit %+v", entries)
	}
}

// The file beside the dev state file chooses who the built-in provider signs
// in, so the share account of a person who signs in can be driven in a
// browser. Anything but "member" is the ordinary dev admin.
func TestDevPersona(t *testing.T) {
	path := filepath.Join(t.TempDir(), devPersonaFile)
	claims := map[string]any{"sub": "dev-admin", "email": "admin@example.com",
		"email_verified": true, "preferred_username": "dev-admin"}
	devPersona(path)(claims)
	if claims["sub"] != "dev-admin" {
		t.Fatalf("no persona file signed in %v", claims)
	}
	if err := os.WriteFile(path, []byte("admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	devPersona(path)(claims)
	if claims["sub"] != "dev-admin" {
		t.Fatalf("another persona signed in %v", claims)
	}
	if err := os.WriteFile(path, []byte("member\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	devPersona(path)(claims)
	if claims["sub"] != "dev-member" || claims["email"] != "dana@example.com" ||
		claims["email_verified"] != true || claims["preferred_username"] != "dana" {
		t.Fatalf("the member persona signed in %v", claims)
	}
}
