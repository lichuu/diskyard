package system

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validOIDC() *OIDCConfig {
	return &OIDCConfig{
		Issuer: "https://id.example.com", ClientID: "diskyard",
		RedirectURL: "https://shares.example.com/api/oidc/callback", AllowedGroups: []string{"admins"},
	}
}

func TestOIDCConfigValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*OIDCConfig)
		want   string
	}{
		{"valid", func(*OIDCConfig) {}, ""},
		{"loopback http allowed", func(o *OIDCConfig) {
			o.Issuer, o.RedirectURL = "http://127.0.0.1:9000/idp", "http://localhost:8480/api/oidc/callback"
		}, ""},
		{"ipv6 loopback http allowed", func(o *OIDCConfig) { o.Issuer = "http://[::1]:9000" }, ""},
		{"redirect under a prefix", func(o *OIDCConfig) { o.RedirectURL = "https://example.com/shares/api/oidc/callback" }, ""},
		{"http issuer", func(o *OIDCConfig) { o.Issuer = "http://id.example.com" }, "must use https"},
		{"http redirect", func(o *OIDCConfig) { o.RedirectURL = "http://shares.example.com/api/oidc/callback" }, "must use https"},
		{"other scheme", func(o *OIDCConfig) { o.Issuer = "ftp://id.example.com" }, "https URL"},
		{"relative issuer", func(o *OIDCConfig) { o.Issuer = "id.example.com" }, "absolute URL"},
		{"issuer with query", func(o *OIDCConfig) { o.Issuer = "https://id.example.com/?x=1" }, "without query"},
		{"issuer with credentials", func(o *OIDCConfig) { o.Issuer = "https://u:p@id.example.com" }, "credentials"},
		{"wrong callback path", func(o *OIDCConfig) { o.RedirectURL = "https://shares.example.com/callback" }, "must end in /api/oidc/callback"},
		{"no client id", func(o *OIDCConfig) { o.ClientID = "" }, "client_id"},
		{"relative secret file", func(o *OIDCConfig) { o.ClientSecretFile = "secret" }, "client_secret_file"},
		{"no allow list", func(o *OIDCConfig) { o.AllowedGroups = nil }, "anyone with an account at the provider could sign in"},
		{"empty allow entry", func(o *OIDCConfig) { o.AllowedEmails = []string{" "} }, "empty entries"},
		{"viewer list only", func(o *OIDCConfig) { o.AllowedGroups = nil; o.ViewerGroups = []string{"family"} }, ""},
		{"empty viewer entry", func(o *OIDCConfig) { o.ViewerEmails = []string{""} }, "empty entries"},
		{"member list only", func(o *OIDCConfig) { o.AllowedGroups = nil; o.MemberGroups = []string{"family"} }, ""},
		{"empty member entry", func(o *OIDCConfig) { o.MemberEmails = []string{" "} }, "empty entries"},
		{"members and viewers only and no password", func(o *OIDCConfig) {
			o.AllowedGroups, o.ViewerGroups, o.MemberGroups, o.DisablePassword = nil, []string{"family"}, []string{"guests"}, true
		}, "nobody could be admin"},
		{"viewers only and no password", func(o *OIDCConfig) {
			o.AllowedGroups, o.ViewerGroups, o.DisablePassword = nil, []string{"family"}, true
		}, "nobody could be admin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			c.OIDC = validOIDC()
			tt.mutate(c.OIDC)
			err := c.Validate()
			if tt.want == "" && err != nil {
				t.Fatalf("want valid, got %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("want %q, got %v", tt.want, err)
			}
		})
	}
}

func TestOIDCConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const in = `{
  "oidc": {
    "name": "Pocket ID",
    "issuer": "https://id.example.com",
    "client_id": "abc",
    "client_secret_file": "/etc/diskyard/oidc-secret",
    "redirect_url": "https://shares.example.com/api/oidc/callback",
    "allowed_subjects": ["s1"],
    "allowed_emails": ["a@example.com"],
    "allowed_groups": ["admins"],
    "member_subjects": ["m1"],
    "member_emails": ["m@example.com"],
    "member_groups": ["family"],
    "disable_password": true
  }
}`
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	c.AdminPasswordHash = "pbkdf2-sha256$600000$x$y"
	if err := SaveConfig(path, c); err != nil {
		t.Fatal(err)
	}
	again, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(c.OIDC)
	b, _ := json.Marshal(again.OIDC)
	if string(a) != string(b) || again.OIDC.Name != "Pocket ID" || !again.OIDC.DisablePassword || again.OIDC.AllowedEmails[0] != "a@example.com" {
		t.Fatalf("oidc block changed:\n%s\n%s", a, b)
	}

	// A config without the block stays without it.
	plain := DefaultConfig()
	if err := SaveConfig(path, plain); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "oidc") {
		t.Fatalf("empty oidc block written:\n%s", data)
	}

	// Unknown keys inside the block are refused like anywhere else.
	if err := os.WriteFile(path, []byte(`{"oidc":{"issuer":"https://x","client_id":"a","redirect_url":"https://y/api/oidc/callback","allowed_groups":["g"],"scope":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("got %v", err)
	}
}

func TestReadOIDCSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := os.WriteFile(path, []byte("  s3cret-value \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadOIDCSecret(path); err != nil || got != "s3cret-value" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadOIDCSecret(path); err == nil || !strings.Contains(err.Error(), "readable by group or others") {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "empty"), []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOIDCSecret(filepath.Join(dir, "empty")); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty: %v", err)
	}
	if _, err := ReadOIDCSecret(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing file accepted")
	}
	if _, err := ReadOIDCSecret(dir); err == nil {
		t.Error("directory accepted")
	}
}

// The shipped examples must stay loadable as the config changes.
func TestExampleConfigsLoad(t *testing.T) {
	plain, err := LoadConfig("../../packaging/config.example.json")
	if err != nil || plain.OIDC != nil {
		t.Fatalf("config.example.json: %v (oidc %v)", err, plain)
	}
	sso, err := LoadConfig("../../packaging/config.oidc.example.json")
	if err != nil || sso.OIDC == nil || sso.OIDC.DisplayName() != "Pocket ID" {
		t.Fatalf("config.oidc.example.json: %v", err)
	}
}

// Every example config in packaging/ loads as it is.
func TestPackagingExamplesLoad(t *testing.T) {
	files, err := filepath.Glob("../../packaging/config*.example.json")
	if err != nil || len(files) < 4 {
		t.Fatalf("examples: %v %v", files, err)
	}
	for _, f := range files {
		c, err := LoadConfig(f)
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if strings.HasSuffix(f, "config.backups.example.json") && (len(c.Backups) != 4 || c.Backups[2].MaxAgeHours != DefaultBackupMaxAgeHours || c.Backups[3].Kind != BackupKopia) {
			t.Errorf("%s: backups %+v", f, c.Backups)
		}
		if strings.HasSuffix(f, "config.backups.example.json") && (len(c.Mirrors) != 2 || c.Mirrors[1].MaxDeletes() != 200) {
			t.Errorf("%s: mirrors %+v", f, c.Mirrors)
		}
	}
}

// A heartbeat block loads with its defaults.
func TestConfigHeartbeat(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	body := `{"heartbeat":{"kind":"gatus","url_file":"/etc/diskyard/heartbeat.url","token_file":"/etc/diskyard/heartbeat.token","endpoint":"core_diskyard"}}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if h := c.Heartbeat; h == nil || h.Kind != "gatus" || h.Interval() != 5*time.Minute || h.FailOnDegraded {
		t.Fatalf("%+v", c.Heartbeat)
	}
}

// The backups block is checked at load, unknown keys inside it included.
func TestConfigBackupsValidated(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"unknown key":        `{"backups":[{"name":"a","kind":"restic","repository":"/r","hots":"x"}]}`,
		"bad kind":           `{"backups":[{"name":"a","kind":"rsync","repository":"/r"}]}`,
		"dash host":          `{"backups":[{"name":"a","kind":"restic","repository":"/r","host":"-x"}]}`,
		"duplicate":          `{"backups":[{"name":"a","kind":"borg","repository":"/r"},{"name":"A","kind":"borg","repository":"/s"}]}`,
		"not a list":         `{"backups":{"name":"a"}}`,
		"alerts empty":       `{"alerts":{}}`,
		"alerts bad format":  `{"alerts":{"webhooks":[{"name":"p","url_file":"/etc/u","format":"teams"}]}}`,
		"alerts unknown key": `{"alerts":{"webhooks":[{"name":"p","url_file":"/etc/u","format":"ntfy","url":"https://x"}]}}`,
		"alerts plain smtp":  `{"alerts":{"email":{"host":"smtp.example.com","from":"a@example.com","to":["b@example.com"],"tls":"none"}}}`,
		"heartbeat kind":     `{"heartbeat":{"kind":"nagios","url_file":"/etc/h"}}`,
		"heartbeat no url":   `{"heartbeat":{"kind":"healthchecks"}}`,
		"heartbeat interval": `{"heartbeat":{"kind":"healthchecks","url_file":"/etc/h","interval_minutes":1441}}`,
		"heartbeat gatus":    `{"heartbeat":{"kind":"gatus","url_file":"/etc/h"}}`,
		"heartbeat unknown":  `{"heartbeat":{"kind":"healthchecks","url_file":"/etc/h","url":"https://x"}}`,
		"heartbeat token":    `{"heartbeat":{"kind":"uptime-kuma","url_file":"/etc/h","token_file":"/etc/t"}}`,
	}
	for name, body := range cases {
		p := filepath.Join(dir, "c.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPublicURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://shares.example.com":            "https://shares.example.com",
		"https://shares.example.com/":           "https://shares.example.com",
		"https://Shares.Example.com:8443/disk/": "https://shares.example.com:8443/disk",
		"http://127.0.0.1:8480":                 "http://127.0.0.1:8480",
		"http://localhost:8480/x":               "http://localhost:8480/x",
	} {
		c := DefaultConfig()
		c.PublicURL = in
		if err := c.Validate(); err != nil {
			t.Errorf("%s: %v", in, err)
		}
		if got := c.PublicBase(); got != want {
			t.Errorf("%s: base %q, want %q", in, got, want)
		}
	}
	for in, msg := range map[string]string{
		"shares.example.com":                "absolute URL",
		"http://shares.example.com":         "must use https",
		"ftp://shares.example.com":          "https URL",
		"https://shares.example.com/?x=1":   "without query",
		"https://shares.example.com/#x":     "fragment",
		"https://u:p@shares.example.com":    "credentials",
		"https://shares.example.com/{x}":    "path",
		"https://shares.example.com/a%2Fb":  "path",
		"https://shares.example.com/a b":    "",
		"https://shares.example.com/a//b":   "path",
		"https://shares.example.com/a/../b": "path",
	} {
		c := DefaultConfig()
		c.PublicURL = in
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%s: %v, want %q", in, err, msg)
		}
	}
	// Without public_url, the single sign-on redirect URL gives it; with
	// neither, there is none and OAuth is off.
	c := DefaultConfig()
	if c.PublicBase() != "" {
		t.Error("a public address from nothing")
	}
	c.OIDC = validOIDC()
	c.OIDC.RedirectURL = "https://example.com/shares/api/oidc/callback"
	if got := c.PublicBase(); got != "https://example.com/shares" {
		t.Errorf("from oidc: %q", got)
	}
	c.PublicURL = "https://other.example.com"
	if got := c.PublicBase(); got != "https://other.example.com" {
		t.Errorf("public_url wins: %q", got)
	}
}

// Without share_host the host's own name is used, so it is only checked when
// it is set.
func TestConfigShareHost(t *testing.T) {
	c := DefaultConfig()
	for _, host := range []string{"", "nas", "files.example.com", "192.0.2.7"} {
		c.ShareHost = host
		if err := c.Validate(); err != nil {
			t.Fatalf("share_host %q: %v", host, err)
		}
	}
	for _, host := range []string{"files example", "files/example", "nas\x01"} {
		c.ShareHost = host
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "share_host") {
			t.Fatalf("share_host %q: %v", host, err)
		}
	}
}
