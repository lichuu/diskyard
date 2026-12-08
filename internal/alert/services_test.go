package alert

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

// The secrets the tests below hand to each service; none may appear in an
// error.
const (
	secretToken = "SECRETAPPTOKEN"
	secretUser  = "SECRETUSERKEY"
	botToken    = "123456789:SECRETBOT-token_x"
)

// service starts a recorder and returns it with its URL.
func service(t *testing.T, statuses ...int) (*recorder, string) {
	t.Helper()
	rec := &recorder{statuses: statuses}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	return rec, srv.URL
}

func sendTo(t *testing.T, n *Notifier, events ...Event) Result {
	t.Helper()
	res := n.Send(context.Background(), events)
	if len(res) != 1 {
		t.Fatalf("%d results", len(res))
	}
	return res[0]
}

func decode(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	return m
}

func TestGotify(t *testing.T) {
	rec, base := service(t)
	w := Webhook{Name: "gotify", Format: FormatGotify,
		URLFile:   writeFile(t, "gotify.url", base+"/gotify/\n", 0o600),
		TokenFile: writeFile(t, "gotify.token", secretToken+"\n", 0o600)}
	n := testNotifier(Config{Webhooks: []Webhook{w}})

	for _, tc := range []struct {
		name     string
		events   []Event
		title    string
		message  string
		priority float64
	}{
		{"raised", []Event{evRaised, evReminder}, "diskyard on nas: 1 new problem, 1 problem still there",
			"New:\n- Disk WD-ABC123 is failing.\n\nStill there:\n- Backup offsite has not run for 3 days.", 8},
		{"reminder", []Event{evReminder}, "diskyard on nas: 1 problem still there", "Still there:\n- Backup offsite has not run for 3 days.", 5},
		{"resolved", []Event{evResolved}, "diskyard on nas: 1 problem resolved", "Resolved:\n- The Samba service is stopped.", 2},
	} {
		before := rec.count()
		if res := sendTo(t, n, tc.events...); !res.OK {
			t.Fatalf("%s: %s", tc.name, res.Error)
		}
		h := rec.all()[before]
		if h.method != "POST" || h.path != "/gotify/message" || h.header.Get("X-Gotify-Key") != secretToken || h.header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %s %s %v", tc.name, h.method, h.path, h.header)
		}
		m := decode(t, h.body)
		if m["title"] != tc.title || m["message"] != tc.message || m["priority"] != tc.priority {
			t.Fatalf("%s: body %s", tc.name, h.body)
		}
	}
}

func TestGotifyTokenInURL(t *testing.T) {
	rec, base := service(t)
	w := Webhook{Name: "gotify", Format: FormatGotify, URLFile: writeFile(t, "gotify.url", base+"?token="+secretToken, 0o600)}
	if res := sendTo(t, testNotifier(Config{Webhooks: []Webhook{w}}), evRaised); !res.OK {
		t.Fatal(res.Error)
	}
	h := rec.all()[0]
	if h.path != "/message?token="+secretToken || h.header.Get("X-Gotify-Key") != "" {
		t.Fatalf("%s %v", h.path, h.header)
	}

	// No token anywhere: refused before anything is sent.
	w.URLFile = writeFile(t, "bare.url", base+"/", 0o600)
	res := sendTo(t, testNotifier(Config{Webhooks: []Webhook{w}}), evRaised)
	if res.OK || !strings.Contains(res.Error, "needs the Gotify application token") || rec.count() != 1 {
		t.Fatalf("result %+v, %d requests", res, rec.count())
	}
}

func TestPushover(t *testing.T) {
	rec, base := service(t)
	w := Webhook{Name: "pushover", Format: FormatPushover,
		TokenFile: writeFile(t, "po.token", secretToken, 0o600),
		UserFile:  writeFile(t, "po.user", secretUser, 0o600)}
	n := testNotifier(Config{Webhooks: []Webhook{w}})
	n.pushoverURL = base + "/1/messages.json"

	for _, tc := range []struct {
		name, title, message, priority string
		events                         []Event
	}{
		{"raised", "diskyard on nas: 1 new problem", "New:\n- Disk WD-ABC123 is failing.", "1", []Event{evRaised}},
		{"test", "diskyard on nas: test alert", testText("nas"), "0", []Event{{Kind: TestKind, Key: "diskyard:test", Text: testText("nas"), At: t0}}},
		{"resolved", "diskyard on nas: 1 problem resolved", "Resolved:\n- The Samba service is stopped.", "-1", []Event{evResolved}},
	} {
		before := rec.count()
		if res := sendTo(t, n, tc.events...); !res.OK {
			t.Fatalf("%s: %s", tc.name, res.Error)
		}
		h := rec.all()[before]
		if h.path != "/1/messages.json" || h.header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Fatalf("%s: %s %v", tc.name, h.path, h.header)
		}
		f, err := url.ParseQuery(h.body)
		if err != nil {
			t.Fatal(err)
		}
		want := url.Values{"token": {secretToken}, "user": {secretUser}, "title": {tc.title}, "message": {tc.message}, "priority": {tc.priority}}
		if f.Encode() != want.Encode() {
			t.Fatalf("%s: form %v", tc.name, f)
		}
	}
}

func TestPushoverLimits(t *testing.T) {
	rec, base := service(t)
	w := Webhook{Name: "pushover", Format: FormatPushover,
		TokenFile: writeFile(t, "po.token", secretToken, 0o600),
		UserFile:  writeFile(t, "po.user", secretUser, 0o600)}
	n := testNotifier(Config{Webhooks: []Webhook{w}})
	n.pushoverURL = base
	n.host = strings.Repeat("ü", 300)
	var events []Event
	for i := range 40 {
		events = append(events, Event{Kind: Raised, Key: "k" + string(rune('a'+i)), Text: strings.Repeat("é", 60) + ".", At: t0})
	}
	if res := sendTo(t, n, events...); !res.OK {
		t.Fatal(res.Error)
	}
	f, _ := url.ParseQuery(rec.all()[0].body)
	if l := utf8.RuneCountInString(f.Get("title")); l != pushoverTitleLimit {
		t.Errorf("title is %d characters", l)
	}
	if l := utf8.RuneCountInString(f.Get("message")); l > pushoverLimit || !strings.HasSuffix(f.Get("message"), "…more in diskyard.") {
		t.Errorf("message is %d characters: %q", l, f.Get("message"))
	}
}

func TestTelegram(t *testing.T) {
	rec, base := service(t)
	for _, tc := range []struct {
		chat     string
		wantChat any
	}{{"-1001234567890", float64(-1001234567890)}, {"@diskyard_alerts", "@diskyard_alerts"}} {
		w := Webhook{Name: "telegram", Format: FormatTelegram, ChatID: tc.chat, TokenFile: writeFile(t, "bot.token", botToken+"\n", 0o600)}
		n := testNotifier(Config{Webhooks: []Webhook{w}})
		n.telegramBase = base + "/"
		before := rec.count()
		if res := sendTo(t, n, evResolved); !res.OK {
			t.Fatal(res.Error)
		}
		h := rec.all()[before]
		if h.path != "/bot"+botToken+"/sendMessage" || h.header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s %v", h.path, h.header)
		}
		m := decode(t, h.body)
		lp, _ := m["link_preview_options"].(map[string]any)
		if m["chat_id"] != tc.wantChat || m["text"] != "diskyard on nas: 1 problem resolved\n\nResolved:\n- The Samba service is stopped." || lp["is_disabled"] != true {
			t.Fatalf("body %s", h.body)
		}
		if _, ok := m["parse_mode"]; ok {
			t.Fatal("parse_mode set: text must be sent as plain text")
		}
	}
}

func TestTelegramSplitsAt4096(t *testing.T) {
	rec, base := service(t)
	w := Webhook{Name: "telegram", Format: FormatTelegram, ChatID: "42", TokenFile: writeFile(t, "bot.token", botToken, 0o600)}
	n := testNotifier(Config{Webhooks: []Webhook{w}})
	n.telegramBase = base
	var events []Event
	for i := range 60 {
		events = append(events, Event{Kind: Raised, Key: "k" + string(rune('A'+i)), Text: strings.Repeat("x", 150) + ".", At: t0})
	}
	if res := sendTo(t, n, events...); !res.OK {
		t.Fatal(res.Error)
	}
	hits := rec.all()
	if len(hits) < 3 {
		t.Fatalf("%d messages", len(hits))
	}
	total := 0
	for _, h := range hits {
		text, _ := decode(t, h.body)["text"].(string)
		if utf16Len(text) > telegramLimit {
			t.Fatalf("a message is %d long", utf16Len(text))
		}
		total += strings.Count(text, "- x")
	}
	if total != 60 {
		t.Fatalf("%d of 60 lines arrived", total)
	}
}

func TestTelegramBadToken(t *testing.T) {
	rec, base := service(t)
	w := Webhook{Name: "telegram", Format: FormatTelegram, ChatID: "42", TokenFile: writeFile(t, "bot.token", "SECRET/../x", 0o600)}
	n := testNotifier(Config{Webhooks: []Webhook{w}})
	n.telegramBase = base
	res := sendTo(t, n, evRaised)
	if res.OK || !strings.Contains(res.Error, "does not hold a Telegram bot token") || strings.Contains(res.Error, "SECRET") || rec.count() != 0 {
		t.Fatalf("result %+v, %d requests", res, rec.count())
	}
}

func TestApprise(t *testing.T) {
	rec, base := service(t)
	for _, tc := range []struct {
		name, key, tag, path, typ string
		events                    []Event
	}{
		{"raised, stateless", "", "", "/apprise/notify", "warning", []Event{evRaised, evResolved}},
		{"reminder, saved key", "nas-alerts", "admin", "/apprise/notify/nas-alerts", "warning", []Event{evReminder}},
		{"resolved", "nas-alerts", "", "/apprise/notify/nas-alerts", "success", []Event{evResolved}},
		{"test", "", "all", "/apprise/notify", "info", []Event{{Kind: TestKind, Key: "diskyard:test", Text: testText("nas"), At: t0}}},
	} {
		w := Webhook{Name: "apprise", Format: FormatApprise, Key: tc.key, Tag: tc.tag, URLFile: writeFile(t, "apprise.url", base+"/apprise", 0o600)}
		before := rec.count()
		if res := sendTo(t, testNotifier(Config{Webhooks: []Webhook{w}}), tc.events...); !res.OK {
			t.Fatalf("%s: %s", tc.name, res.Error)
		}
		h := rec.all()[before]
		if h.path != tc.path || h.header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %s %v", tc.name, h.path, h.header)
		}
		m := decode(t, h.body)
		if m["type"] != tc.typ || !strings.HasPrefix(m["title"].(string), "diskyard on nas: ") || m["body"] == "" {
			t.Fatalf("%s: body %s", tc.name, h.body)
		}
		if tag, ok := m["tag"]; (tc.tag == "" && ok) || (tc.tag != "" && tag != tc.tag) {
			t.Fatalf("%s: tag %v", tc.name, tag)
		}
	}
	h := rec.all()[2]
	if m := decode(t, h.body); m["body"] != "Resolved:\n- The Samba service is stopped." {
		t.Fatalf("recovery body %s", h.body)
	}
}

// TestServiceSecretsNeverShown checks that no token, user key or URL
// reaches an error, whatever goes wrong.
func TestServiceSecretsNeverShown(t *testing.T) {
	_, refused := service(t, 400)
	_, failing := service(t, 503)
	closed := httptest.NewServer(&recorder{})
	closed.Close()
	tok := writeFile(t, "t", secretToken, 0o600)
	user := writeFile(t, "u", secretUser, 0o600)
	bot := writeFile(t, "b", botToken, 0o600)
	for _, base := range []string{refused, failing, closed.URL} {
		for _, w := range []Webhook{
			{Name: "g", Format: FormatGotify, TokenFile: tok, URLFile: writeFile(t, "g.url", base+"/SECRETPATH?token="+secretToken, 0o600)},
			{Name: "p", Format: FormatPushover, TokenFile: tok, UserFile: user},
			{Name: "t", Format: FormatTelegram, TokenFile: bot, ChatID: "42"},
			{Name: "a", Format: FormatApprise, Key: "SECRETKEY", URLFile: writeFile(t, "a.url", "http://SECRETU:SECRETP@"+strings.TrimPrefix(base, "http://")+"/SECRETPATH", 0o600)},
		} {
			n := testNotifier(Config{Webhooks: []Webhook{w}})
			n.pushoverURL = base + "/1/messages.json"
			n.telegramBase = base
			res := sendTo(t, n, evRaised)
			if res.OK {
				t.Fatalf("%s via %s: sent", w.Format, base)
			}
			if strings.Contains(res.Error, "SECRET") {
				t.Errorf("%s: error shows a secret: %s", w.Format, res.Error)
			}
			if !strings.HasPrefix(res.Error, base+": ") {
				t.Errorf("%s: error should start with scheme and host: %s", w.Format, res.Error)
			}
		}
	}
	// A token file group can read is refused, as for url_file.
	w := Webhook{Name: "p", Format: FormatPushover, TokenFile: writeFile(t, "open", secretToken, 0o640), UserFile: user}
	if res := sendTo(t, testNotifier(Config{Webhooks: []Webhook{w}}), evRaised); res.OK || !strings.Contains(res.Error, "token_file") || !strings.Contains(res.Error, "readable by group or others") {
		t.Fatalf("result %+v", res)
	}
}
