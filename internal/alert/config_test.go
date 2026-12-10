package alert

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func intp(i int) *int { return &i }

func validConfig() Config {
	return Config{
		Webhooks: []Webhook{{Name: "phone", URLFile: "/etc/diskyard/alert-webhook.url", Format: "ntfy"}},
		Email: &Email{
			Host: "smtp.example.com", Port: 587, From: "nas@example.com", To: []string{"me@example.com"},
			Username: "nas@example.com", PasswordFile: "/etc/diskyard/smtp.pass", TLS: "starttls",
		},
		RemindHours: intp(24),
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"valid", func(*Config) {}, ""},
		{"webhook only", func(c *Config) { c.Email = nil }, ""},
		{"email only", func(c *Config) { c.Webhooks = nil }, ""},
		{"nothing", func(c *Config) { c.Webhooks, c.Email = nil, nil }, "needs a webhook or an email block"},
		{"negative remind", func(c *Config) { c.RemindHours = intp(-1) }, "remind_hours"},
		{"remind off", func(c *Config) { c.RemindHours = intp(0) }, ""},
		{"bad name", func(c *Config) { c.Webhooks[0].Name = "My Phone" }, "webhook name"},
		{"duplicate name", func(c *Config) { c.Webhooks = append(c.Webhooks, c.Webhooks[0]) }, "used twice"},
		{"relative url file", func(c *Config) { c.Webhooks[0].URLFile = "hook.url" }, "clean absolute path"},
		{"bad format", func(c *Config) { c.Webhooks[0].Format = "teams" }, "format must be"},
		{"each format", func(c *Config) {
			c.Webhooks = []Webhook{
				{Name: "a", URLFile: "/a", Format: "ntfy"}, {Name: "b", URLFile: "/b", Format: "discord"},
				{Name: "c", URLFile: "/c", Format: "slack"}, {Name: "d", URLFile: "/d", Format: "json"},
				{Name: "e", URLFile: "/e", Format: "gotify", TokenFile: "/e.token"}, {Name: "f", URLFile: "/f", Format: "gotify"},
				{Name: "g", Format: "pushover", TokenFile: "/g.token", UserFile: "/g.user"},
				{Name: "h", Format: "telegram", TokenFile: "/h.token", ChatID: "-1001234567890"},
				{Name: "i", Format: "telegram", TokenFile: "/i.token", ChatID: "@diskyard_alerts"},
				{Name: "j", URLFile: "/j", Format: "apprise"}, {Name: "k", URLFile: "/k", Format: "apprise", Key: "nas-alerts", Tag: "admin, phone"},
			}
		}, ""},
		{"ntfy with token", func(c *Config) { c.Webhooks[0].TokenFile = "/t" }, "(ntfy) does not take token_file"},
		{"pushover without user", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "p", Format: "pushover", TokenFile: "/t"}}
		}, "(pushover) needs user_file"},
		{"pushover with url", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "p", Format: "pushover", URLFile: "/u", TokenFile: "/t", UserFile: "/u2"}}
		}, "(pushover) does not take url_file"},
		{"telegram without chat", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "t", Format: "telegram", TokenFile: "/t"}}
		}, "(telegram) needs chat_id"},
		{"telegram bad chat", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "t", Format: "telegram", TokenFile: "/t", ChatID: "12; rm"}}
		}, "chat_id must be"},
		{"telegram relative token", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "t", Format: "telegram", TokenFile: "bot.token", ChatID: "1"}}
		}, "token_file must be a clean absolute path"},
		{"apprise bad key", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "a", Format: "apprise", URLFile: "/u", Key: "../x"}}
		}, "key must be"},
		{"apprise bad tag", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "a", Format: "apprise", URLFile: "/u", Tag: "a/b"}}
		}, "tag must be"},
		{"gotify with chat", func(c *Config) {
			c.Webhooks = []Webhook{{Name: "g", Format: "gotify", URLFile: "/u", ChatID: "1"}}
		}, "(gotify) does not take chat_id"},
		{"no host", func(c *Config) { c.Email.Host = "" }, "host"},
		{"host with port", func(c *Config) { c.Email.Host = "smtp.example.com:587" }, "host"},
		{"ipv6 host", func(c *Config) { c.Email.Host = "2001:db8::1" }, ""},
		{"bad port", func(c *Config) { c.Email.Port = 70000 }, "port"},
		{"default tls", func(c *Config) { c.Email.TLS = "" }, ""},
		{"implicit tls", func(c *Config) { c.Email.TLS, c.Email.Port = "tls", 465 }, ""},
		{"unknown tls", func(c *Config) { c.Email.TLS = "ssl" }, `tls must be`},
		{"none to remote", func(c *Config) { c.Email.TLS = "none" }, "works only when host is localhost"},
		{"none with password", func(c *Config) { c.Email.TLS, c.Email.Host = "none", "127.0.0.1" }, "Passwords are never sent unencrypted"},
		{"none to loopback", func(c *Config) {
			c.Email.TLS, c.Email.Host, c.Email.Username, c.Email.PasswordFile = "none", "localhost", "", ""
		}, ""},
		{"from with name", func(c *Config) { c.Email.From = "NAS <nas@example.com>" }, "plain address"},
		{"from with newline", func(c *Config) { c.Email.From = "nas@example.com\r\nBcc: x@example.com" }, "plain address"},
		{"no to", func(c *Config) { c.Email.To = nil }, "at least one address"},
		{"bad to", func(c *Config) { c.Email.To = []string{"me"} }, "plain address"},
		{"user without password", func(c *Config) { c.Email.PasswordFile = "" }, "go together"},
		{"password without user", func(c *Config) { c.Email.Username = "" }, "go together"},
		{"relative password file", func(c *Config) { c.Email.PasswordFile = "smtp.pass" }, "clean absolute path"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			e := *c.Email
			c.Email = &e
			c.Webhooks = append([]Webhook{}, c.Webhooks...)
			tc.mutate(&c)
			err := c.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestConfigOptions(t *testing.T) {
	if o := (Config{}).Options(); o != (Options{Confirm: 2, RemindEvery: 24 * time.Hour}) {
		t.Fatalf("default %+v", o)
	}
	if o := (Config{RemindHours: intp(0)}).Options(); o.RemindEvery != 0 {
		t.Fatalf("off %+v", o)
	}
	if o := (Config{RemindHours: intp(6)}).Options(); o.RemindEvery != 6*time.Hour {
		t.Fatalf("6h %+v", o)
	}
}

func TestParseWebhookURL(t *testing.T) {
	tests := []struct {
		raw, want string
	}{
		{"https://ntfy.example.com/SECRET", ""},
		{"https://user:SECRET@hooks.example.com/x", ""},
		{"http://127.0.0.1:8080/SECRET", ""},
		{"http://[::1]/SECRET", ""},
		{"http://10.1.2.3/SECRET", ""},
		{"http://172.16.0.9/SECRET", ""},
		{"http://192.168.1.2/SECRET", ""},
		{"http://[fd00::1]/SECRET", ""},
		{"http://169.254.10.10/SECRET", ""},
		{"http://[fe80::1]/SECRET", ""},
		{"http://hooks.example.com/SECRET", "http://hooks.example.com must use https. Plain http works only with a loopback or private IP address, not a host name."},
		{"http://localhost/SECRET", "not a host name"},
		{"http://192.0.2.1/SECRET", "http://192.0.2.1 must use https. Plain http works only with a loopback, private or link-local address."},
		{"http://8.8.8.8/SECRET", "loopback, private or link-local"},
		{"ftp://example.com/SECRET", "must hold an https URL"},
		{"hooks.example.com/SECRET", "absolute URL"},
		{"https://example.com/SECRET\nhttps://example.com/SECRET", "one URL on one line"},
	}
	for _, tc := range tests {
		_, err := parseWebhookURL(tc.raw)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected %v", tc.raw, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.raw, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error shows the secret: %v", tc.raw, err)
		}
	}
}

func writeFile(t *testing.T, name, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadSecret(t *testing.T) {
	ok := writeFile(t, "ok", "  hunter2\n", 0o600)
	if s, err := readSecret("password_file", ok); err != nil || s != "hunter2" {
		t.Fatalf("got %q %v", s, err)
	}
	if s, err := readSecret("password_file", writeFile(t, "ro", "hunter2", 0o400)); err != nil || s != "hunter2" {
		t.Fatalf("0400: %q %v", s, err)
	}
	for _, tc := range []struct {
		path, want string
	}{
		{writeFile(t, "group", "hunter2", 0o640), "readable by group or others (mode 0640); run chmod 600"},
		{writeFile(t, "world", "hunter2", 0o604), "readable by group or others (mode 0604)"},
		{writeFile(t, "empty", " \n", 0o600), "is empty"},
		{writeFile(t, "big", strings.Repeat("x", 5000), 0o600), "larger than 4 KiB"},
		{t.TempDir(), "not a regular file"},
		{filepath.Join(t.TempDir(), "missing"), "no such file"},
	} {
		_, err := readSecret("password_file", tc.path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.path, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error shows the secret: %v", err)
		}
	}
}

func TestStateLoadSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "alerts.json")
	st, err := Load(path)
	if err != nil || len(st.Problems) != 0 || st.Version != 1 {
		t.Fatalf("missing file: %+v %v", st, err)
	}
	st, _ = Evaluate(st, problems("a", "b"), t0, Options{Confirm: 1})
	st, _ = Evaluate(st, problems("a"), t0.Add(time.Minute), Options{Confirm: 2})
	st.Outbox = enqueue(st.Outbox, []Event{{Kind: Raised, Key: "a", Text: "A.", At: t0}}, []string{"email"}, t0)
	if err := Save(path, st); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	back, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, st) {
		t.Fatalf("round trip:\n%+v\n%+v", back, st)
	}

	for _, tc := range []struct{ content, want string }{
		{"{not json", "is damaged"},
		{"null", "holds null"},
		{`{"version":1,"problems":{},"outbox":[]} {}`, "unexpected data"},
		{`{"version":1,"problems":{},"outbox":[],"extra":1}`, "unknown field"},
		{`{"version":2,"problems":{},"outbox":[]}`, "version 2"},
		{`{"problems":{},"outbox":[]}`, "version 0"},
		{`{"version":1,"problems":{"a":{"text":"A","raised":true,"seen":0,"missed":0,"first_seen":"2026-01-01T00:00:00Z"}},"outbox":[]}`, "inconsistent"},
		{"", "is damaged"},
	} {
		p := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(p)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Move it aside") {
			t.Errorf("%q: error %v, want %q", tc.content, err, tc.want)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "unreadable"), nil, 0o000); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := Load(filepath.Join(dir, "unreadable")); err == nil {
			t.Error("an unreadable file must be an error")
		}
	}
}
