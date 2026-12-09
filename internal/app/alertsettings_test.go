package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/alert"
	"diskyard/internal/heartbeat"
)

// pageFixture is an alert fixture with no alerts block: destinations come
// from the page.
func pageFixture(t *testing.T) (*alertFixture, string) {
	t.Helper()
	f := newAlertFixture(t)
	f.app.Sys.Cfg.Alerts = nil
	srv := httptest.NewServer(f.sink)
	t.Cleanup(srv.Close)
	return f, srv.URL + "/hook/SECRET-PATH-1"
}

// leaks fails if any file diskyard wrote outside secrets/ (settings.json,
// the audit log, the alert state), or the log, holds one of secrets.
func leaks(t *testing.T, f *alertFixture, extra string, secrets ...string) {
	t.Helper()
	var texts []string
	for _, p := range []string{f.app.SettingsPath(), f.app.AuditPath(), f.app.AlertsPath()} {
		if b, err := os.ReadFile(p); err == nil {
			texts = append(texts, p+": "+string(b))
		}
	}
	texts = append(texts, "log: "+f.logs.String(), "answer: "+extra)
	for _, text := range texts {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%q leaked into %s", s, text)
			}
		}
	}
}

func secretFiles(t *testing.T, f *alertFixture) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(f.app.SecretsPath(), "*"))
	return m
}

func TestDestinationOnThePage(t *testing.T) {
	f, hook := pageFixture(t)
	bg := context.Background()

	d, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "json", Name: "phone", Secrets: map[string]string{"url": hook}})
	if err != nil {
		t.Fatal(err)
	}
	if d.ID != "webhook:phone" || !d.Secrets["url"] {
		t.Fatalf("saved %+v", d)
	}
	// Files: settings.json and the secret, both 0600, the directory 0700,
	// and settings.json refers to the secret by path only.
	for p, want := range map[string]os.FileMode{f.app.SettingsPath(): 0o600, f.app.SecretsPath(): 0o700} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", p, fi, err)
		}
	}
	files := secretFiles(t, f)
	if len(files) != 1 || !secretNameRe.MatchString(filepath.Base(files[0])) || strings.Contains(files[0], "phone") {
		t.Fatalf("secret files %v", files)
	}
	if fi, _ := os.Stat(files[0]); fi.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode %v", fi.Mode())
	}
	set, err := f.app.AlertSettings()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(set)
	if strings.Contains(string(b), files[0]) || set.ReadOnly || set.Source != SourcePage || len(set.Destinations) != 1 {
		t.Fatalf("settings view %s", b)
	}

	// The alert loop sends to it, without a restart.
	f.set(failingDisk)
	f.cycle()
	f.cycle()
	if got := f.sink.got(); len(got) != 1 || !strings.Contains(got[0], "WD-TEST01") {
		t.Fatalf("sent %v", got)
	}

	// Editing without retyping the URL keeps the same file; the name
	// changes. What the alert state knows is kept: no second raise.
	d, err = f.app.SaveDestination(bg, "webhook:phone", DestinationInput{Kind: "json", Name: "mobile"})
	if err != nil {
		t.Fatal(err)
	}
	if after := secretFiles(t, f); len(after) != 1 || after[0] != files[0] || d.ID != "webhook:mobile" {
		t.Fatalf("after edit %v %+v", after, d)
	}
	f.cycle()
	if got := f.sink.got(); len(got) != 1 {
		t.Fatalf("an edit raised the problem again: %v", got[1:])
	}

	// Replacing the URL writes a new file and removes the old one.
	if _, err := f.app.SaveDestination(bg, "webhook:mobile", DestinationInput{Kind: "json", Name: "mobile", Secrets: map[string]string{"url": hook + "-2"}}); err != nil {
		t.Fatal(err)
	}
	if after := secretFiles(t, f); len(after) != 1 || after[0] == files[0] {
		t.Fatalf("after replace %v", after)
	}

	// A test of that one destination.
	r, err := f.app.TestDestination(bg, "webhook:mobile")
	if err != nil || !r.OK {
		t.Fatalf("test %+v %v", r, err)
	}

	// Deleting removes it and its secret file.
	if err := f.app.RemoveDestination(bg, "webhook:mobile"); err != nil {
		t.Fatal(err)
	}
	if after := secretFiles(t, f); len(after) != 0 {
		t.Fatalf("secret files left %v", after)
	}
	if cfg, _, _ := f.app.alertsInForce(); cfg != nil {
		t.Fatalf("still in force: %+v", cfg)
	}
	audit, _ := os.ReadFile(f.app.AuditPath())
	for _, want := range []string{`"action":"alerts.destination.add","target":"webhook:phone (json): added, URL set"`,
		`"target":"webhook:mobile (json): name changed"`, `"target":"webhook:mobile (json): URL replaced"`,
		`"action":"alerts.test","target":"webhook:mobile"`, `"action":"alerts.destination.remove","target":"webhook:mobile (json)"`} {
		if !strings.Contains(string(audit), want) {
			t.Errorf("audit lacks %s:\n%s", want, audit)
		}
	}
	leaks(t, f, string(b), "SECRET-PATH-1")
}

// A save that fails validation, or whose secret would not work, changes
// nothing and leaves no secret file behind; its message holds no secret.
func TestDestinationRefused(t *testing.T) {
	f, hook := pageFixture(t)
	bg := context.Background()
	if _, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "json", Name: "phone", Secrets: map[string]string{"url": hook}}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(f.app.SettingsPath())
	for _, tt := range []struct {
		in   DestinationInput
		want string
	}{
		{DestinationInput{Kind: "telegram", Name: "chat", ChatID: "not a chat", Secrets: map[string]string{"token": "123:SECRET-TOKEN"}}, "chat ID must be"},
		{DestinationInput{Kind: "telegram", Name: "chat", ChatID: "-100", Secrets: map[string]string{"token": "SECRET-TOKEN"}}, "does not hold a Telegram bot token"},
		{DestinationInput{Kind: "ntfy", Name: "pub", Secrets: map[string]string{"url": "http://ntfy.example.com/SECRET-TOPIC"}}, "must use https"},
		{DestinationInput{Kind: "ntfy", Name: "pub"}, "needs the URL"},
		{DestinationInput{Kind: "json", Name: "phone", Secrets: map[string]string{"url": hook}}, "already a destination called phone"},
		{DestinationInput{Kind: "json", Name: "Bad Name", Secrets: map[string]string{"url": hook}}, "lowercase"},
		{DestinationInput{Kind: "pager", Name: "x", Secrets: map[string]string{"url": hook}}, "format must be"},
		{DestinationInput{Kind: "ntfy", Name: "two", Secrets: map[string]string{"url": "https://a.example.com/x\nhttps://b.example.com/y"}}, "one line"},
		{DestinationInput{Kind: "email", Host: "smtp.example.com", From: "nas@example.com", To: []string{"me@example.com"}, Username: "nas", TLS: "none"}, "allowed only when host is this machine"},
	} {
		_, err := f.app.SaveDestination(bg, "", tt.in)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%+v: %v, want %q", tt.in, err, tt.want)
			continue
		}
		for _, s := range []string{"SECRET-TOKEN", "SECRET-TOPIC", f.app.SecretsPath(), "url_file", "token_file", "config:"} {
			if strings.Contains(err.Error(), s) {
				t.Errorf("message %q holds %q", err, s)
			}
		}
	}
	after, _ := os.ReadFile(f.app.SettingsPath())
	if string(after) != string(before) || len(secretFiles(t, f)) != 1 {
		t.Fatalf("a refused save changed something: %s %v", after, secretFiles(t, f))
	}
	leaks(t, f, "", "SECRET-TOKEN", "SECRET-TOPIC", "SECRET-PATH-1")
}

// The test of a destination that fails says why, without the secret.
func TestDestinationTestFails(t *testing.T) {
	f, _ := pageFixture(t)
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer dead.Close()
	bg := context.Background()
	if _, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "gotify", Name: "gotify", Secrets: map[string]string{"url": dead.URL + "/SECRET-BASE", "token": "SECRET-APP-TOKEN"}}); err != nil {
		t.Fatal(err)
	}
	r, err := f.app.TestDestination(bg, "webhook:gotify")
	if err != nil || r.OK || !strings.Contains(r.Error, "HTTP 403") {
		t.Fatalf("%+v %v", r, err)
	}
	if strings.HasPrefix(r.Error, "Http") {
		t.Errorf("the address was capitalised: %q", r.Error)
	}
	b, _ := json.Marshal(r)
	leaks(t, f, string(b), "SECRET-BASE", "SECRET-APP-TOKEN")
	if _, err := f.app.TestDestination(bg, "webhook:nothing"); err == nil {
		t.Error("tested a destination that does not exist")
	}
}

// The config file wins, a whole block at a time: with an alerts block the
// page's destinations are shown read-only, refused, and not used.
func TestDestinationConfigWins(t *testing.T) {
	f, hook := pageFixture(t)
	bg := context.Background()
	if _, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "json", Name: "page", Secrets: map[string]string{"url": hook}}); err != nil {
		t.Fatal(err)
	}
	urlFile := filepath.Join(f.dir, "config.url")
	if err := os.WriteFile(urlFile, []byte(hook+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.app.Sys.Cfg.Alerts = &alert.Config{Webhooks: []alert.Webhook{{Name: "fromconfig", URLFile: urlFile, Format: alert.FormatJSON}}}
	set, err := f.app.AlertSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !set.ReadOnly || set.Source != SourceConfig || len(set.Destinations) != 1 || set.Destinations[0].Name != "fromconfig" {
		t.Fatalf("%+v", set)
	}
	if _, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "json", Name: "x", Secrets: map[string]string{"url": hook}}); err == nil || !strings.Contains(err.Error(), "set in the config file") {
		t.Fatalf("save with a config block: %v", err)
	}
	if err := f.app.RemoveDestination(bg, "webhook:page"); err == nil {
		t.Fatal("removed a page destination while the config has the block")
	}
	v, _ := f.app.Alerts(bg)
	if v.Source != SourceConfig || len(v.Destinations) != 1 || v.Destinations[0].Name != "fromconfig" {
		t.Fatalf("alerts view %+v", v)
	}
	// The page's section is kept, to come back once the block goes.
	f.app.Sys.Cfg.Alerts = nil
	if cfg, src, _ := f.app.alertsInForce(); cfg == nil || src != SourcePage || cfg.Webhooks[0].Name != "page" {
		t.Fatalf("page section after the block went: %+v", cfg)
	}
}

// settings.json keeps sections it does not know, and is never saved over
// when it is damaged or newer.
func TestSettingsFile(t *testing.T) {
	f, hook := pageFixture(t)
	bg := context.Background()
	if err := os.WriteFile(f.app.SettingsPath(), []byte(`{"version":1,"snapshots":{"later":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "json", Name: "phone", Secrets: map[string]string{"url": hook}}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(f.app.SettingsPath())
	if !strings.Contains(string(b), `"later": true`) || !strings.Contains(string(b), `"version": 1`) {
		t.Fatalf("unknown section lost: %s", b)
	}
	for _, bad := range []string{`{"version":2}`, `not json`, `{"alerts":{}}`, `{"version":1,"alerts":{"webhooks":[{"name":"x","format":"json"}]}}`} {
		if err := os.WriteFile(f.app.SettingsPath(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "json", Name: "other", Secrets: map[string]string{"url": hook}}); err == nil {
			t.Errorf("saved over %s", bad)
		}
		if got, _ := os.ReadFile(f.app.SettingsPath()); string(got) != bad {
			t.Errorf("%s became %s", bad, got)
		}
		v, _ := f.app.Alerts(bg)
		if v.LastError == "" {
			t.Errorf("%s: the alerts view does not say the settings are unreadable", bad)
		}
	}
}

func TestRemindAndEmailOnThePage(t *testing.T) {
	f, _ := pageFixture(t)
	bg := context.Background()
	if err := f.app.SetRemindHours(bg, 6); err != nil {
		t.Fatal(err)
	}
	if err := f.app.SetRemindHours(bg, -1); err == nil || !strings.Contains(err.Error(), "Remind every must be between 0") {
		t.Fatalf("remind -1: %v", err)
	}
	if o := f.app.alertOptions(); o.RemindEvery.Hours() != 6 {
		t.Fatalf("options %+v", o)
	}
	in := DestinationInput{Kind: "email", Host: "smtp.example.com", Port: 587, From: "nas@example.com", To: []string{"me@example.com"}, Username: "nas@example.com", Secrets: map[string]string{"password": "SECRET-SMTP"}}
	d, err := f.app.SaveDestination(bg, "", in)
	if err != nil || d.ID != "email" || !d.Secrets["password"] {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := f.app.SaveDestination(bg, "", in); err == nil || !strings.Contains(err.Error(), "already an email destination") {
		t.Fatalf("second email: %v", err)
	}
	// Without a user name the password goes.
	in.Username, in.Secrets = "", nil
	in.Host = "localhost"
	in.TLS = "none"
	if _, err := f.app.SaveDestination(bg, "email", in); err != nil {
		t.Fatal(err)
	}
	if n := len(secretFiles(t, f)); n != 0 {
		t.Fatalf("%d secret files after the user name went", n)
	}
	set, _ := f.app.AlertSettings()
	if set.RemindHours != 6 || len(set.Destinations) != 1 || set.Destinations[0].Secrets["password"] {
		t.Fatalf("%+v", set)
	}
	leaks(t, f, "", "SECRET-SMTP")
}

func TestHeartbeatOnThePage(t *testing.T) {
	f, _ := pageFixture(t)
	k := &kuma{status: http.StatusOK}
	srv := httptest.NewServer(k)
	defer srv.Close()
	bg := context.Background()
	push := srv.URL + "/api/push/SECRETPUSH"
	if err := f.app.SetHeartbeat(bg, HeartbeatInput{Kind: heartbeat.KindUptimeKuma, IntervalMinutes: 3, Secrets: map[string]string{"url": push}}); err != nil {
		t.Fatal(err)
	}
	cfg, src, err := f.app.heartbeatInForce()
	if err != nil || cfg == nil || src != SourcePage || cfg.IntervalMinutes != 3 {
		t.Fatalf("%+v %s %v", cfg, src, err)
	}
	r, err := f.app.TestHeartbeat(bg)
	if err != nil || !r.OK || k.count() != 1 {
		t.Fatalf("test %+v %v (%d pushes)", r, err, k.count())
	}
	if err := f.app.SetHeartbeat(bg, HeartbeatInput{Kind: heartbeat.KindGatus, Endpoint: "nas"}); err == nil || !strings.Contains(err.Error(), "token is required") {
		t.Fatalf("gatus without a token: %v", err)
	}
	if err := f.app.SetHeartbeat(bg, HeartbeatInput{Kind: heartbeat.KindHealthchecks, Secrets: map[string]string{"url": "http://hc.example.com/SECRETPING"}}); err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("http to a host name: %v", err)
	}
	set, _ := f.app.AlertSettings()
	if !set.Heartbeat.Set || set.Heartbeat.Kind != heartbeat.KindUptimeKuma || !set.Heartbeat.Secrets["url"] {
		t.Fatalf("%+v", set.Heartbeat)
	}
	if err := f.app.RemoveHeartbeat(bg); err != nil {
		t.Fatal(err)
	}
	if n := len(secretFiles(t, f)); n != 0 {
		t.Fatalf("%d secret files after removing", n)
	}
	b, _ := json.Marshal(set)
	leaks(t, f, string(b), "SECRETPUSH", "SECRETPING")

	// The config's block wins.
	f.app.Sys.Cfg.Heartbeat = &heartbeat.Config{Kind: heartbeat.KindUptimeKuma, URLFile: "/etc/diskyard/hb.url"}
	if err := f.app.SetHeartbeat(bg, HeartbeatInput{Kind: heartbeat.KindUptimeKuma, Secrets: map[string]string{"url": push}}); err == nil || !strings.Contains(err.Error(), "set in the config file") {
		t.Fatalf("with a config block: %v", err)
	}
}

// The demo refuses every setting and test that would send something.
func TestNoOutboundRefusesSettings(t *testing.T) {
	f, hook := pageFixture(t)
	f.app.NoOutbound = true
	bg := context.Background()
	before := NotifiersMade()
	if _, err := f.app.SaveDestination(bg, "", DestinationInput{Kind: "json", Name: "phone", Secrets: map[string]string{"url": hook}}); err == nil || !strings.Contains(err.Error(), "demo sends nothing") {
		t.Fatalf("%v", err)
	}
	if err := f.app.SetHeartbeat(bg, HeartbeatInput{Kind: heartbeat.KindUptimeKuma, Secrets: map[string]string{"url": hook}}); err == nil {
		t.Fatal("heartbeat set in the demo")
	}
	if _, err := f.app.TestDestination(bg, "webhook:phone"); err == nil {
		t.Fatal("test in the demo")
	}
	if _, err := f.app.TestHeartbeat(bg); err == nil {
		t.Fatal("heartbeat test in the demo")
	}
	if NotifiersMade() != before || len(f.sink.got()) != 0 {
		t.Fatal("the demo built a Notifier or sent something")
	}
	if _, err := os.Stat(f.app.SecretsPath()); !os.IsNotExist(err) {
		t.Fatalf("the demo made a secrets directory: %v", err)
	}
}
