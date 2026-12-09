package app

// Where alerts go and the heartbeat, set on the page. The config file wins,
// a whole block at a time: with an "alerts" block in config.json the page's
// destinations are ignored (kept, never merged) and cannot be changed here,
// and the same for "heartbeat". What the page sets is the config's own
// shape, stored in settings.json, so it is checked by the config's own
// validation (alert.Config.Validate, heartbeat.Config.Validate) and sent by
// the same code.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"diskyard/internal/alert"
	"diskyard/internal/heartbeat"
)

// Where a block in force comes from.
const (
	SourceConfig = "config"
	SourcePage   = "page"
)

// The sections of settings.json these settings use.
const (
	sectionAlerts    = "alerts"
	sectionHeartbeat = "heartbeat"
)

// Secret names as the page and the API know them, and the config field
// each is stored in.
const (
	secretURL      = "url"
	secretToken    = "token"
	secretUser     = "user"
	secretPassword = "password"
)

var secretField = map[string]string{
	secretURL: "url_file", secretToken: "token_file", secretUser: "user_file", secretPassword: "password_file",
}

// secretLabel is how a secret is named in a message.
var secretLabel = map[string]string{
	secretURL: "URL", secretToken: "token", secretUser: "user key", secretPassword: "password",
}

var (
	errAlertsInConfig    = invalid("Where alerts go is set in the config file. To set it here instead, remove the \"alerts\" block from the config and restart diskyard.")
	errHeartbeatInConfig = invalid("The heartbeat is set in the config file. To set it here instead, remove the \"heartbeat\" block from the config and restart diskyard.")
)

// pageAlerts is the page's "alerts" section: nil when there is none. It may
// have no destination, keeping only remind_hours.
func (a *App) pageAlerts() (*alert.Config, error) {
	d, err := a.loadSettings()
	if err != nil {
		return nil, err
	}
	return a.pageAlertsIn(d)
}

func (a *App) pageAlertsIn(d settingsDoc) (*alert.Config, error) {
	var c alert.Config
	ok, err := a.section(d, sectionAlerts, &c)
	if err != nil || !ok {
		return nil, err
	}
	if err := checkPageAlerts(c); err != nil {
		return nil, a.settingsError("is damaged", fmt.Errorf("%s: %w", a.SettingsPath(), err))
	}
	return &c, nil
}

// checkPageAlerts is alert.Config.Validate, which wants at least one
// destination; without one only remind_hours is left to check, by the same
// function Validate uses.
func checkPageAlerts(c alert.Config) error {
	if len(c.Webhooks) == 0 && c.Email == nil {
		if c.RemindHours != nil {
			return alert.CheckRemindHours(*c.RemindHours)
		}
		return nil
	}
	return c.Validate()
}

// alertsInForce is where alerts go now: the config's block when it has one,
// else the page's when it has a destination, else nil. source says which.
// It is read at every use, so a change made on the page takes effect at the
// next alert check without a restart.
func (a *App) alertsInForce() (cfg *alert.Config, source string, err error) {
	if a.Sys.Cfg.Alerts != nil {
		return a.Sys.Cfg.Alerts, SourceConfig, nil
	}
	c, err := a.pageAlerts()
	if err != nil || c == nil || (len(c.Webhooks) == 0 && c.Email == nil) {
		return nil, "", err
	}
	return c, SourcePage, nil
}

// alertOptions are the Evaluate options in force: the config's, else the
// page's (remind_hours applies to browsers with notifications on even
// without a destination), else the defaults.
func (a *App) alertOptions() alert.Options {
	if a.Sys.Cfg.Alerts != nil {
		return a.Sys.Cfg.Alerts.Options()
	}
	if c, err := a.pageAlerts(); err == nil && c != nil {
		return c.Options()
	}
	return alert.DefaultOptions()
}

// pageHeartbeat is the page's "heartbeat" section, nil when there is none.
func (a *App) pageHeartbeat() (*heartbeat.Config, error) {
	d, err := a.loadSettings()
	if err != nil {
		return nil, err
	}
	var c heartbeat.Config
	ok, err := a.section(d, sectionHeartbeat, &c)
	if err != nil || !ok {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, a.settingsError("is damaged", fmt.Errorf("%s: %w", a.SettingsPath(), err))
	}
	return &c, nil
}

// heartbeatInForce is the heartbeat in force: the config's block, else the
// page's, else nil.
func (a *App) heartbeatInForce() (*heartbeat.Config, string, error) {
	if a.Sys.Cfg.Heartbeat != nil {
		return a.Sys.Cfg.Heartbeat, SourceConfig, nil
	}
	c, err := a.pageHeartbeat()
	if err != nil || c == nil {
		return nil, "", err
	}
	return c, SourcePage, nil
}

// StartupNotes are the lines "serve" logs at start about alerts and the
// heartbeat: whether they are on, and where they are set.
func (a *App) StartupNotes() []string {
	var out []string
	where := map[string]string{SourceConfig: "", SourcePage: " (set on the page, kept in " + a.SettingsPath() + ")"}
	if cfg, src, err := a.alertsInForce(); err != nil {
		out = append(out, "alerts: "+err.Error())
	} else if cfg != nil {
		out = append(out, "alerts enabled"+where[src]+": the first check is in a minute, then every 5 minutes")
	}
	if hb, src, err := a.heartbeatInForce(); err != nil {
		out = append(out, "heartbeat: "+err.Error())
	} else if hb != nil {
		out = append(out, fmt.Sprintf("heartbeat enabled%s: diskyard pushes its health to %s in a minute, then every %s", where[src], hb.Kind, hb.Interval()))
	}
	return out
}

// --- views ---

// AlertSettings is what GET /api/settings/alerts returns: every destination
// with what can be shown of it, and which of its secrets are set. Never a
// secret, nor the path of a secret file.
type AlertSettings struct {
	// Source is "config" when the config file has an alerts block (then
	// ReadOnly), "page" otherwise.
	Source   string `json:"source"`
	ReadOnly bool   `json:"readOnly"`
	// RemindHours is how often a problem still there is sent again; 0 is
	// never.
	RemindHours  int                  `json:"remindHours"`
	Destinations []DestinationSetting `json:"destinations"`
	Heartbeat    HeartbeatSetting     `json:"heartbeat"`
}

// DestinationSetting is one destination as the page shows it.
type DestinationSetting struct {
	// ID is "webhook:<name>" or "email", as in test results.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Kind is the webhook format or "email".
	Kind     string   `json:"kind"`
	ChatID   string   `json:"chatId,omitempty"`
	Key      string   `json:"key,omitempty"`
	Tag      string   `json:"tag,omitempty"`
	Host     string   `json:"host,omitempty"`
	Port     int      `json:"port,omitempty"`
	From     string   `json:"from,omitempty"`
	To       []string `json:"to,omitempty"`
	Username string   `json:"username,omitempty"`
	TLS      string   `json:"tls,omitempty"`
	// Secrets says which secrets are set: url, token, user, password.
	Secrets map[string]bool `json:"secrets"`
}

// HeartbeatSetting is the heartbeat as the page shows it.
type HeartbeatSetting struct {
	Source   string `json:"source"`
	ReadOnly bool   `json:"readOnly"`
	// Set is whether there is a heartbeat.
	Set             bool            `json:"set"`
	Kind            string          `json:"kind,omitempty"`
	Endpoint        string          `json:"endpoint,omitempty"`
	IntervalMinutes int             `json:"intervalMinutes,omitempty"`
	FailOnDegraded  bool            `json:"failOnDegraded"`
	Secrets         map[string]bool `json:"secrets"`
	// LastError is why the last push failed, "" when it did not or none
	// was made by this process.
	LastError string `json:"lastError"`
}

func destinationsOf(c *alert.Config) []DestinationSetting {
	out := []DestinationSetting{}
	if c == nil {
		return out
	}
	for _, w := range c.Webhooks {
		out = append(out, DestinationSetting{
			ID: "webhook:" + w.Name, Name: w.Name, Kind: w.Format, ChatID: w.ChatID, Key: w.Key, Tag: w.Tag,
			Secrets: map[string]bool{secretURL: w.URLFile != "", secretToken: w.TokenFile != "", secretUser: w.UserFile != ""},
		})
	}
	if e := c.Email; e != nil {
		out = append(out, DestinationSetting{
			ID: "email", Name: "email", Kind: "email", Host: e.Host, Port: e.Port, From: e.From,
			To: append([]string{}, e.To...), Username: e.Username, TLS: e.TLS,
			Secrets: map[string]bool{secretPassword: e.PasswordFile != ""},
		})
	}
	return out
}

// AlertSettings describes where alerts go and the heartbeat, for the page.
func (a *App) AlertSettings() (AlertSettings, error) {
	v := AlertSettings{Source: SourcePage, Destinations: []DestinationSetting{}}
	var c *alert.Config
	if a.Sys.Cfg.Alerts != nil {
		c, v.Source, v.ReadOnly = a.Sys.Cfg.Alerts, SourceConfig, true
	} else {
		var err error
		if c, err = a.pageAlerts(); err != nil {
			return v, err
		}
	}
	v.Destinations = destinationsOf(c)
	v.RemindHours = int(alert.DefaultRemind / time.Hour)
	if c != nil && c.RemindHours != nil {
		v.RemindHours = *c.RemindHours
	}
	h := HeartbeatSetting{Source: SourcePage, Secrets: map[string]bool{}}
	var hb *heartbeat.Config
	if a.Sys.Cfg.Heartbeat != nil {
		hb, h.Source, h.ReadOnly = a.Sys.Cfg.Heartbeat, SourceConfig, true
	} else {
		var err error
		if hb, err = a.pageHeartbeat(); err != nil {
			return v, err
		}
	}
	if hb != nil {
		h.Set, h.Kind, h.Endpoint, h.FailOnDegraded = true, hb.Kind, hb.Endpoint, hb.FailOnDegraded
		h.IntervalMinutes = int(hb.Interval().Minutes())
		h.Secrets = map[string]bool{secretURL: hb.URLFile != "", secretToken: hb.TokenFile != ""}
	}
	a.monitor.mu.Lock()
	if a.monitor.hbFailing {
		h.LastError = a.monitor.hbError
	}
	a.monitor.mu.Unlock()
	v.Heartbeat = h
	return v, nil
}

// --- changes ---

// DestinationInput is a destination as the page sends it. Secrets holds
// what was typed, by name (url, token, user, password): a secret not listed
// keeps what is stored; one listed empty is removed.
type DestinationInput struct {
	Kind     string            `json:"kind"`
	Name     string            `json:"name"`
	ChatID   string            `json:"chatId"`
	Key      string            `json:"key"`
	Tag      string            `json:"tag"`
	Host     string            `json:"host"`
	Port     int               `json:"port"`
	From     string            `json:"from"`
	To       []string          `json:"to"`
	Username string            `json:"username"`
	TLS      string            `json:"tls"`
	Secrets  map[string]string `json:"secrets"`
}

// secretPlan is how one save changes the secret files: what it wrote (to
// remove if the save fails) and what it replaced (to remove once it is
// saved), and what it did, by secret, for the audit line.
type secretPlan struct {
	a       *App
	section string
	written []string
	old     []string
	changes []string
	// values are what was typed, so a message can be scrubbed of them.
	values []string
}

// apply works out the file for one secret: kept (path unchanged), replaced
// (a new file), removed, or dropped because the kind no longer takes it.
func (p *secretPlan) apply(name string, takes bool, current string, typed map[string]string) (string, error) {
	v, given := typed[name]
	switch {
	case !takes:
		if current != "" {
			p.old = append(p.old, current)
		}
		return "", nil
	case !given:
		return current, nil
	case strings.TrimSpace(v) == "":
		if current != "" {
			p.old = append(p.old, current)
			p.changes = append(p.changes, secretLabel[name]+" removed")
		}
		return "", nil
	}
	if err := checkSecretValue(secretLabel[name], v); err != nil {
		return "", err
	}
	p.values = append(p.values, strings.TrimSpace(v))
	path, err := p.a.writeSecret(p.section, v)
	if err != nil {
		return "", err
	}
	p.written = append(p.written, path)
	if current != "" {
		p.old = append(p.old, current)
		p.changes = append(p.changes, secretLabel[name]+" replaced")
	} else {
		p.changes = append(p.changes, secretLabel[name]+" set")
	}
	return path, nil
}

// failed removes what this save wrote.
func (p *secretPlan) failed() { p.a.removeSecrets(p.written...) }

// done removes what this save replaced.
func (p *secretPlan) done() { p.a.removeSecrets(p.old...) }

// pageWords turns a config validation message into one for the page: no
// "config:" prefix and no file field names, since the page has no files.
// paths are the secret files this save made, named by what they hold.
func pageWords(msg string, plan *secretPlan, values ...string) string {
	for _, v := range append(values, plan.values...) {
		if len(v) > 1 {
			msg = strings.ReplaceAll(msg, v, "[redacted]")
		}
	}
	msg = strings.TrimPrefix(msg, "config: ")
	msg = strings.TrimPrefix(msg, "alerts ")
	for _, p := range append(append([]string{}, plan.written...), plan.old...) {
		msg = strings.ReplaceAll(msg, " in "+p, "")
		msg = strings.ReplaceAll(msg, " "+p, "")
		msg = strings.ReplaceAll(msg, p, "the file")
	}
	for name, field := range secretField {
		msg = strings.ReplaceAll(msg, "the URL file", "the URL")
		msg = strings.ReplaceAll(msg, "in "+field, "as the "+secretLabel[name])
		msg = strings.ReplaceAll(msg, "by "+field, "as the "+secretLabel[name])
		msg = strings.ReplaceAll(msg, field, "the "+secretLabel[name])
	}
	msg = strings.ReplaceAll(msg, "chat_id", "the chat ID")
	msg = strings.ReplaceAll(msg, "remind_hours", "remind every")
	msg = strings.ReplaceAll(msg, "interval_minutes", "the interval")
	if msg != "" {
		// A message that starts with an address keeps its case.
		if first, _, _ := strings.Cut(msg, " "); !strings.Contains(first, "://") {
			r := []rune(msg)
			r[0] = unicode.ToUpper(r[0])
			msg = string(r)
		}
		if !strings.HasSuffix(msg, ".") {
			msg += "."
		}
	}
	return msg
}

// changedFields names the non-secret fields that differ, for the audit line.
func changedFields(before, after DestinationSetting) []string {
	var out []string
	add := func(label string, differ bool) {
		if differ {
			out = append(out, label+" changed")
		}
	}
	add("name", before.Name != after.Name)
	add("kind", before.Kind != after.Kind)
	add("chat ID", before.ChatID != after.ChatID)
	add("key", before.Key != after.Key)
	add("tag", before.Tag != after.Tag)
	add("host", before.Host != after.Host)
	add("port", before.Port != after.Port)
	add("from", before.From != after.From)
	add("to", !slices.Equal(before.To, after.To))
	add("username", before.Username != after.Username)
	add("TLS", before.TLS != after.TLS)
	return out
}

func destinationTarget(id, kind string, changes []string) string {
	t := id + " (" + kind + ")"
	if len(changes) > 0 {
		t += ": " + strings.Join(changes, ", ")
	}
	return t
}

// SaveDestination adds a destination (id "") or changes the one with id,
// checks it with the config's validation and by reading its secrets as a
// send would, and saves it. Alert checks use it from the next one on; what
// the alert state knows (open problems, reminders, queued alerts for the
// other destinations) is kept. A save that fails changes nothing.
func (a *App) SaveDestination(ctx context.Context, id string, in DestinationInput) (DestinationSetting, error) {
	action, asked := "alerts.destination.add", in.Kind+" "+in.Name
	if id != "" {
		action, asked = "alerts.destination.change", id
	}
	var out DestinationSetting
	err := a.settingsChange(ctx, action, asked, func() (string, error) {
		if a.Sys.Cfg.Alerts != nil {
			return "", errAlertsInConfig
		}
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		cur, err := a.pageAlertsIn(d)
		if err != nil {
			return "", err
		}
		cfg := alert.Config{}
		if cur != nil {
			cfg = *cur
			cfg.Webhooks = append([]alert.Webhook{}, cur.Webhooks...)
		}
		var before DestinationSetting
		var oldHook *alert.Webhook
		var oldEmail *alert.Email
		hookAt := -1
		if id != "" {
			found := false
			for i, w := range cfg.Webhooks {
				if "webhook:"+w.Name == id {
					hookAt, found = i, true
					oldHook = &cfg.Webhooks[i]
				}
			}
			if id == "email" && cfg.Email != nil {
				found, oldEmail = true, cfg.Email
			}
			if !found {
				return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no destination %s.", id)}
			}
			for _, s := range destinationsOf(cur) {
				if s.ID == id {
					before = s
				}
			}
		}
		plan := &secretPlan{a: a, section: sectionAlerts}
		var newID string
		if in.Kind == "email" {
			if oldHook != nil {
				return "", invalid("A webhook cannot become email. Add an email destination instead, then delete this one.")
			}
			if oldEmail == nil && cfg.Email != nil {
				return "", invalid("There is already an email destination; edit it instead.")
			}
			e := &alert.Email{Host: strings.TrimSpace(in.Host), Port: in.Port, From: strings.TrimSpace(in.From), Username: strings.TrimSpace(in.Username), TLS: in.TLS}
			for _, t := range in.To {
				if t = strings.TrimSpace(t); t != "" {
					e.To = append(e.To, t)
				}
			}
			current := ""
			if oldEmail != nil {
				current = oldEmail.PasswordFile
			}
			if e.PasswordFile, err = plan.apply(secretPassword, e.Username != "", current, in.Secrets); err != nil {
				plan.failed()
				return "", err
			}
			cfg.Email, newID = e, "email"
		} else {
			if oldEmail != nil {
				return "", invalid("Email cannot become a webhook. Add the webhook instead, then delete this one.")
			}
			name := strings.TrimSpace(in.Name)
			for i, w := range cfg.Webhooks {
				if w.Name == name && i != hookAt {
					return "", invalid("There is already a destination called %s; choose another name.", name)
				}
			}
			w := alert.Webhook{Name: name, Format: in.Kind, ChatID: strings.TrimSpace(in.ChatID), Key: strings.TrimSpace(in.Key), Tag: strings.TrimSpace(in.Tag)}
			need, may := alert.WebhookFields(in.Kind)
			takes := func(field string) bool { return slices.Contains(need, field) || slices.Contains(may, field) }
			var old alert.Webhook
			if oldHook != nil {
				old = *oldHook
			}
			for _, s := range []struct {
				name string
				cur  string
				to   *string
			}{{secretURL, old.URLFile, &w.URLFile}, {secretToken, old.TokenFile, &w.TokenFile}, {secretUser, old.UserFile, &w.UserFile}} {
				if *s.to, err = plan.apply(s.name, takes(secretField[s.name]), s.cur, in.Secrets); err != nil {
					plan.failed()
					return "", err
				}
			}
			if hookAt >= 0 {
				cfg.Webhooks[hookAt] = w
			} else {
				cfg.Webhooks = append(cfg.Webhooks, w)
			}
			newID = "webhook:" + name
		}
		if err := checkPageAlerts(cfg); err != nil {
			plan.failed()
			return "", invalid("%s", pageWords(err.Error(), plan))
		}
		if err := a.newNotifier(cfg).Check(newID); err != nil {
			plan.failed()
			return "", invalid("Not saved. %s", pageWords(err.Error(), plan))
		}
		if err := d.put(sectionAlerts, cfg); err != nil {
			plan.failed()
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			plan.failed()
			return "", err
		}
		plan.done()
		for _, s := range destinationsOf(&cfg) {
			if s.ID == newID {
				out = s
			}
		}
		changes := plan.changes
		if id == "" {
			changes = append([]string{"added"}, changes...)
		} else {
			changes = append(changedFields(before, out), changes...)
		}
		return destinationTarget(newID, out.Kind, changes), nil
	})
	return out, err
}

// RemoveDestination deletes a destination and its secret files. Alerts
// queued for it alone are dropped at the next check.
func (a *App) RemoveDestination(ctx context.Context, id string) error {
	return a.settingsChange(ctx, "alerts.destination.remove", id, func() (string, error) {
		if a.Sys.Cfg.Alerts != nil {
			return "", errAlertsInConfig
		}
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		cur, err := a.pageAlertsIn(d)
		if err != nil {
			return "", err
		}
		if cur == nil {
			return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no destination %s.", id)}
		}
		cfg := *cur
		cfg.Webhooks = nil
		var gone []string
		kind := ""
		for _, w := range cur.Webhooks {
			if "webhook:"+w.Name == id {
				gone, kind = append(gone, w.URLFile, w.TokenFile, w.UserFile), w.Format
				continue
			}
			cfg.Webhooks = append(cfg.Webhooks, w)
		}
		if id == "email" && cur.Email != nil {
			gone, kind = append(gone, cur.Email.PasswordFile), "email"
			cfg.Email = nil
		}
		if kind == "" {
			return "", &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no destination %s.", id)}
		}
		var section any = cfg
		if len(cfg.Webhooks) == 0 && cfg.Email == nil && cfg.RemindHours == nil {
			section = nil
		}
		if err := d.put(sectionAlerts, section); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		a.removeSecrets(gone...)
		return destinationTarget(id, kind, nil), nil
	})
}

// SetRemindHours sets how often a problem still there is sent again; 0 is
// never.
func (a *App) SetRemindHours(ctx context.Context, hours int) error {
	return a.settingsChange(ctx, "alerts.remind", fmt.Sprintf("every %d hours", hours), func() (string, error) {
		if a.Sys.Cfg.Alerts != nil {
			return "", errAlertsInConfig
		}
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		cur, err := a.pageAlertsIn(d)
		if err != nil {
			return "", err
		}
		cfg := alert.Config{}
		if cur != nil {
			cfg = *cur
		}
		cfg.RemindHours = &hours
		if err := checkPageAlerts(cfg); err != nil {
			return "", invalid("%s", pageWords(err.Error(), &secretPlan{}))
		}
		if err := d.put(sectionAlerts, cfg); err != nil {
			return "", err
		}
		return "", a.saveSettings(d)
	})
}

// secretValues reads the secret files of a destination, so a message about
// it can be scrubbed of what they hold. Files that cannot be read give
// nothing.
func secretValues(paths ...string) []string {
	var out []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		if b, err := os.ReadFile(p); err == nil {
			if v := strings.TrimSpace(string(b)); v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

// TestDestination sends one test message to the destination with id, from
// the config's block or the page's, and reports how it went. Its error
// names no secret. Logged as alerts.test with the destination as target;
// like the test of every destination, it does not take the change lock.
func (a *App) TestDestination(ctx context.Context, id string) (alert.Result, error) {
	record := func(result string) {
		if lerr := a.record(ctx, "alerts.test", id, result, nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
	}
	if a.NoOutbound {
		err := invalid("This demo sends nothing anywhere.")
		record(outcome(err))
		return alert.Result{}, err
	}
	cfg, _, err := a.alertsInForce()
	if err != nil {
		record(outcome(err))
		return alert.Result{}, err
	}
	one := alert.Config{}
	var files []string
	if cfg != nil {
		for _, w := range cfg.Webhooks {
			if "webhook:"+w.Name == id {
				one.Webhooks = []alert.Webhook{w}
				files = []string{w.URLFile, w.TokenFile, w.UserFile}
			}
		}
		if id == "email" && cfg.Email != nil {
			one.Email = cfg.Email
			files = []string{cfg.Email.PasswordFile}
		}
	}
	if len(one.Webhooks) == 0 && one.Email == nil {
		err := &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no destination %s.", id)}
		record(outcome(err))
		return alert.Result{}, err
	}
	res := a.newNotifier(one).Test(ctx)
	if len(res) != 1 {
		return alert.Result{}, errors.New("the test gave no result")
	}
	r := res[0]
	if r.Error != "" {
		r.Error = pageWords(r.Error, &secretPlan{}, secretValues(files...)...)
	}
	result := "ok"
	if !r.OK {
		result = "failed"
	}
	record(result)
	return r, nil
}

// HeartbeatInput is the heartbeat as the page sends it; Secrets as for
// DestinationInput (url, and token for gatus).
type HeartbeatInput struct {
	Kind            string            `json:"kind"`
	Endpoint        string            `json:"endpoint"`
	IntervalMinutes int               `json:"intervalMinutes"`
	FailOnDegraded  bool              `json:"failOnDegraded"`
	Secrets         map[string]string `json:"secrets"`
}

// SetHeartbeat sets the page's heartbeat, checked by the config's
// validation and by reading its secrets as a push would. The loop picks it
// up at once and pushes a minute later.
func (a *App) SetHeartbeat(ctx context.Context, in HeartbeatInput) error {
	err := a.settingsChange(ctx, "heartbeat.set", in.Kind, func() (string, error) {
		if a.Sys.Cfg.Heartbeat != nil {
			return "", errHeartbeatInConfig
		}
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		var old heartbeat.Config
		had, err := a.section(d, sectionHeartbeat, &old)
		if err != nil {
			return "", err
		}
		c := heartbeat.Config{Kind: in.Kind, Endpoint: strings.TrimSpace(in.Endpoint), IntervalMinutes: in.IntervalMinutes, FailOnDegraded: in.FailOnDegraded}
		plan := &secretPlan{a: a, section: sectionHeartbeat}
		if c.URLFile, err = plan.apply(secretURL, true, old.URLFile, in.Secrets); err != nil {
			plan.failed()
			return "", err
		}
		if c.TokenFile, err = plan.apply(secretToken, in.Kind == heartbeat.KindGatus, old.TokenFile, in.Secrets); err != nil {
			plan.failed()
			return "", err
		}
		if c.Kind != heartbeat.KindGatus {
			c.Endpoint = ""
		}
		if err := c.Validate(); err != nil {
			plan.failed()
			return "", invalid("%s", pageWords(strings.Replace(err.Error(), "config: heartbeat ", "", 1), plan))
		}
		if _, err := c.Target(); err != nil {
			plan.failed()
			return "", invalid("Not saved. %s", pageWords(err.Error(), plan))
		}
		if err := d.put(sectionHeartbeat, c); err != nil {
			plan.failed()
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			plan.failed()
			return "", err
		}
		plan.done()
		var changes []string
		if !had {
			changes = append(changes, "added")
		} else {
			for _, f := range []struct {
				label  string
				differ bool
			}{{"kind", old.Kind != c.Kind}, {"endpoint", old.Endpoint != c.Endpoint}, {"interval", old.Interval() != c.Interval()}, {"fail on degraded", old.FailOnDegraded != c.FailOnDegraded}} {
				if f.differ {
					changes = append(changes, f.label+" changed")
				}
			}
		}
		return destinationTarget("heartbeat", c.Kind, append(changes, plan.changes...)), nil
	})
	if err == nil {
		a.heartbeatChanged()
	}
	return err
}

// RemoveHeartbeat turns the page's heartbeat off and removes its secrets.
func (a *App) RemoveHeartbeat(ctx context.Context) error {
	err := a.settingsChange(ctx, "heartbeat.remove", "heartbeat", func() (string, error) {
		if a.Sys.Cfg.Heartbeat != nil {
			return "", errHeartbeatInConfig
		}
		d, err := a.loadSettings()
		if err != nil {
			return "", err
		}
		var old heartbeat.Config
		had, err := a.section(d, sectionHeartbeat, &old)
		if err != nil {
			return "", err
		}
		if !had {
			return "", &Error{Code: CodeNotFound, Msg: "There is no heartbeat to remove."}
		}
		if err := d.put(sectionHeartbeat, nil); err != nil {
			return "", err
		}
		if err := a.saveSettings(d); err != nil {
			return "", err
		}
		a.removeSecrets(old.URLFile, old.TokenFile)
		return destinationTarget("heartbeat", old.Kind, nil), nil
	})
	if err == nil {
		a.heartbeatChanged()
	}
	return err
}

// TestHeartbeat pushes diskyard's health to the heartbeat in force now, as
// the loop would, and reports how it went. Logged as heartbeat.test.
func (a *App) TestHeartbeat(ctx context.Context) (alert.Result, error) {
	record := func(result string) {
		if lerr := a.record(ctx, "heartbeat.test", "heartbeat", result, nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
	}
	if a.NoOutbound {
		err := invalid("This demo sends nothing anywhere.")
		record(outcome(err))
		return alert.Result{}, err
	}
	cfg, _, err := a.heartbeatInForce()
	if err == nil && cfg == nil {
		err = &Error{Code: CodeNotFound, Msg: "There is no heartbeat to test."}
	}
	if err != nil {
		record(outcome(err))
		return alert.Result{}, err
	}
	r := alert.Result{Destination: "heartbeat", OK: true}
	t, err := cfg.Target()
	if err == nil {
		err = t.Send(ctx, a.monitor.client, a.beat(ctx, *cfg))
	}
	if err != nil {
		r.OK = false
		r.Error = pageWords(a.Sys.Scrub(err.Error()), &secretPlan{}, secretValues(cfg.URLFile, cfg.TokenFile)...)
		record("failed")
		return r, nil
	}
	record("ok")
	return r, nil
}
