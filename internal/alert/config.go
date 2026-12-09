package alert

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"diskyard/internal/fileutil"
)

// Config is the "alerts" block of the diskyard config.
type Config struct {
	Webhooks []Webhook `json:"webhooks,omitempty"`
	Email    *Email    `json:"email,omitempty"`
	// RemindHours is how often a problem that is still there is announced
	// again. Absent means 24; 0 turns reminders off.
	RemindHours *int `json:"remind_hours,omitempty"`
}

// Webhook is one HTTP destination. The URL and every token are secrets, so
// they live in root-only files (mode 0600) and never appear in a log or an
// error. Which fields a format takes:
//
//	ntfy, discord, slack, json: url_file (the whole webhook URL)
//	gotify:   url_file (the server, e.g. https://gotify.example.com) and
//	          token_file (the application token; may be left out when the
//	          URL ends in ?token=...)
//	pushover: token_file (the application's API token) and user_file (the
//	          user or group key); the URL is Pushover's own
//	telegram: token_file (the bot token) and chat_id; the URL is Telegram's
//	apprise:  url_file (the Apprise API server), optional key (a saved
//	          configuration) and tag
type Webhook struct {
	// Name labels the destination in results and errors.
	Name    string `json:"name"`
	URLFile string `json:"url_file,omitempty"`
	// Format is ntfy, discord, slack, json, gotify, pushover, telegram or
	// apprise.
	Format string `json:"format"`
	// TokenFile holds gotify's application token, pushover's API token or
	// telegram's bot token.
	TokenFile string `json:"token_file,omitempty"`
	// UserFile holds pushover's user or group key.
	UserFile string `json:"user_file,omitempty"`
	// ChatID is the telegram chat: its number (negative for a group) or
	// @channelname. Not a secret: it is useless without the bot token.
	ChatID string `json:"chat_id,omitempty"`
	// Key names a saved Apprise configuration: diskyard posts to
	// <url>/notify/<key>, or without one to <url>/notify, which uses the
	// server's APPRISE_STATELESS_URLS.
	Key string `json:"key,omitempty"`
	// Tag picks which of the saved configuration's URLs Apprise notifies.
	// Without one Apprise notifies only the URLs that have no tag; "all"
	// notifies every one.
	Tag string `json:"tag,omitempty"`
}

// Email is one SMTP destination; every message goes to all of To.
type Email struct {
	Host string `json:"host"`
	// Port defaults to 587 for starttls, 465 for tls and 25 for none.
	Port     int      `json:"port,omitempty"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	Username string   `json:"username,omitempty"`
	// PasswordFile holds the SMTP password; required with Username.
	PasswordFile string `json:"password_file,omitempty"`
	// TLS is "starttls" (the default), "tls" (implicit, usually port 465) or
	// "none" (only to a loopback host).
	TLS string `json:"tls,omitempty"`
}

// Webhook formats.
const (
	FormatNtfy     = "ntfy"
	FormatDiscord  = "discord"
	FormatSlack    = "slack"
	FormatJSON     = "json"
	FormatGotify   = "gotify"
	FormatPushover = "pushover"
	FormatTelegram = "telegram"
	FormatApprise  = "apprise"
)

var (
	chatIDRe     = regexp.MustCompile(`^(-?[0-9]{1,20}|@[A-Za-z][A-Za-z0-9_]{3,31})$`)
	appriseKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	appriseTagRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+([ ,]+[A-Za-z0-9_.-]+)*$`)
)

// WebhookFields names the fields a webhook format needs and the ones it may
// have besides (url_file, token_file, user_file, chat_id, key, tag); every
// other field is refused. Both are nil for a format that does not exist.
func WebhookFields(format string) (need, may []string) {
	switch format {
	case FormatNtfy, FormatDiscord, FormatSlack, FormatJSON:
		need = []string{"url_file"}
	case FormatGotify:
		need, may = []string{"url_file"}, []string{"token_file"}
	case FormatPushover:
		need = []string{"token_file", "user_file"}
	case FormatTelegram:
		need = []string{"token_file", "chat_id"}
	case FormatApprise:
		need, may = []string{"url_file"}, []string{"key", "tag"}
	}
	return need, may
}

// checkWebhookFields checks which fields w's format takes: the required
// ones are set and the others are not, so a field that would be ignored is
// noticed instead.
func checkWebhookFields(w Webhook) error {
	type field struct {
		name, value string
	}
	all := []field{{"url_file", w.URLFile}, {"token_file", w.TokenFile}, {"user_file", w.UserFile}, {"chat_id", w.ChatID}, {"key", w.Key}, {"tag", w.Tag}}
	need, may := WebhookFields(w.Format)
	for _, f := range all {
		needed, allowed := slices.Contains(need, f.name), slices.Contains(need, f.name) || slices.Contains(may, f.name)
		switch {
		case needed && f.value == "":
			return fmt.Errorf("config: alerts webhook %s (%s) needs %s", w.Name, w.Format, f.name)
		case !allowed && f.value != "":
			return fmt.Errorf("config: alerts webhook %s (%s) does not take %s", w.Name, w.Format, f.name)
		}
	}
	for _, f := range []field{{"url_file", w.URLFile}, {"token_file", w.TokenFile}, {"user_file", w.UserFile}} {
		if f.value != "" {
			if err := checkSecretPath("webhook "+w.Name+" "+f.name, f.value); err != nil {
				return err
			}
		}
	}
	if w.ChatID != "" && !chatIDRe.MatchString(w.ChatID) {
		return fmt.Errorf("config: alerts webhook %s chat_id must be the chat's number or @channelname, got %q", w.Name, w.ChatID)
	}
	if w.Key != "" && !appriseKeyRe.MatchString(w.Key) {
		return fmt.Errorf("config: alerts webhook %s key must be 1-128 letters, digits, dash or underscore, got %q", w.Name, w.Key)
	}
	if w.Tag != "" && (len(w.Tag) > 128 || !appriseTagRe.MatchString(w.Tag)) {
		return fmt.Errorf("config: alerts webhook %s tag must be Apprise tags (letters, digits, dot, dash, underscore, separated by commas or spaces), got %q", w.Name, w.Tag)
	}
	return nil
}

// Email TLS modes.
const (
	TLSStartTLS = "starttls"
	TLSImplicit = "tls"
	TLSNone     = "none"
)

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Options turns the config into Evaluate options.
func (c Config) Options() Options {
	o := DefaultOptions()
	if c.RemindHours != nil {
		o.RemindEvery = time.Duration(*c.RemindHours) * time.Hour
	}
	return o
}

func (e *Email) mode() string {
	if e.TLS == "" {
		return TLSStartTLS
	}
	return e.TLS
}

func (e *Email) port() int {
	if e.Port != 0 {
		return e.Port
	}
	switch e.mode() {
	case TLSImplicit:
		return 465
	case TLSNone:
		return 25
	}
	return 587
}

func checkSecretPath(label, p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("config: alerts %s must be a clean absolute path, got %q", label, p)
	}
	return nil
}

// Validate checks the shape of the config. It does not read the secret
// files; a missing or unreadable one is reported when sending, and by Test.
func (c Config) Validate() error {
	if len(c.Webhooks) == 0 && c.Email == nil {
		return errors.New("config: alerts needs at least one webhook or an email block; remove the alerts block to turn alerts off")
	}
	if c.RemindHours != nil {
		if err := CheckRemindHours(*c.RemindHours); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, w := range c.Webhooks {
		if !nameRe.MatchString(w.Name) {
			return fmt.Errorf("config: alerts webhook name %q must be 1-32 lowercase letters, digits, dash or underscore", w.Name)
		}
		if seen[w.Name] {
			return fmt.Errorf("config: alerts webhook name %q is used twice", w.Name)
		}
		seen[w.Name] = true
		switch w.Format {
		case FormatNtfy, FormatDiscord, FormatSlack, FormatJSON, FormatGotify, FormatPushover, FormatTelegram, FormatApprise:
		default:
			return fmt.Errorf("config: alerts webhook %s format must be ntfy, discord, slack, json, gotify, pushover, telegram or apprise, got %q", w.Name, w.Format)
		}
		if err := checkWebhookFields(w); err != nil {
			return err
		}
	}
	if e := c.Email; e != nil {
		if e.Host == "" || (strings.ContainsAny(e.Host, " \t\r\n/:@") && net.ParseIP(e.Host) == nil) {
			return fmt.Errorf("config: alerts email host %q must be a host name or IP address", e.Host)
		}
		if e.Port < 0 || e.Port > 65535 {
			return fmt.Errorf("config: alerts email port %d is out of range", e.Port)
		}
		switch e.mode() {
		case TLSStartTLS, TLSImplicit:
		case TLSNone:
			if !isLoopbackHost(e.Host) {
				return errors.New(`config: alerts email tls "none" is allowed only when host is this machine (localhost, 127.0.0.1 or ::1); use "starttls" or "tls"`)
			}
			if e.Username != "" {
				return errors.New(`config: alerts email username needs tls "starttls" or "tls": a password is never sent unencrypted`)
			}
		default:
			return fmt.Errorf(`config: alerts email tls must be "starttls", "tls" or "none", got %q`, e.TLS)
		}
		if err := checkAddress(e.From); err != nil {
			return fmt.Errorf("config: alerts email from: %w", err)
		}
		if len(e.To) == 0 {
			return errors.New("config: alerts email to must list at least one address")
		}
		for _, a := range e.To {
			if err := checkAddress(a); err != nil {
				return fmt.Errorf("config: alerts email to: %w", err)
			}
		}
		if (e.Username == "") != (e.PasswordFile == "") {
			return errors.New("config: alerts email username and password_file go together; set both or neither")
		}
		if e.PasswordFile != "" {
			if err := checkSecretPath("email password_file", e.PasswordFile); err != nil {
				return err
			}
		}
		if strings.ContainsAny(e.Username, "\x00\r\n") {
			return errors.New("config: alerts email username may not contain control characters")
		}
	}
	return nil
}

// CheckRemindHours checks remind_hours alone, as Validate does: for a
// setting kept while there is no destination to validate it with.
func CheckRemindHours(h int) error {
	if h < 0 || h > 24*366 {
		return fmt.Errorf("config: alerts remind_hours must be between 0 (no reminders) and 8784, got %d", h)
	}
	return nil
}

// checkAddress accepts a bare address like nas@example.com: no display name,
// no angle brackets, nothing that could break a header line.
func checkAddress(a string) error {
	if strings.ContainsAny(a, "\r\n<>,\"") {
		return fmt.Errorf("%q must be a plain address like nas@example.com", a)
	}
	p, err := mail.ParseAddress(a)
	if err != nil || p.Name != "" || p.Address != a {
		return fmt.Errorf("%q must be a plain address like nas@example.com", a)
	}
	return nil
}

// readSecret reads a secret file: a regular file of at most 4 KiB that group
// and others cannot read, as for the OIDC client secret. Errors name the path,
// never the content.
func readSecret(label, path string) (string, error) { return fileutil.ReadSecret(label, path) }

// redact is how a webhook URL may be shown: scheme and host only.
func redact(u *url.URL) string {
	return u.Scheme + "://" + u.Host
}

// parseWebhookURL checks a webhook URL. It must be https; plain http is
// allowed only to a loopback, private (RFC 1918, fc00::/7) or link-local
// address written as an IP, because a host name over http could be answered
// by anyone who controls name resolution, and the URL carries a token. A host
// name over http, localhost included, is refused. Errors never contain the
// URL beyond its scheme and host.
func parseWebhookURL(raw string) (*url.URL, error) {
	if strings.ContainsAny(raw, " \t\r\n") {
		return nil, errors.New("the URL file must hold exactly one URL on one line")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, errors.New("the URL file does not hold an absolute URL")
	}
	switch u.Scheme {
	case "https":
		return u, nil
	case "http":
		ip := net.ParseIP(u.Hostname())
		if ip == nil {
			return nil, fmt.Errorf("%s must use https; plain http is allowed only to a loopback or private address written as an IP, not to a host name", redact(u))
		}
		if !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() {
			return nil, fmt.Errorf("%s must use https; plain http is allowed only to a loopback, private or link-local address", redact(u))
		}
		return u, nil
	}
	return nil, errors.New("the URL file must hold an https URL")
}

// isLoopbackHost reports whether host names this machine. It repeats
// system.IsLoopbackHost: internal/system imports this package for the
// config, so this package cannot import it.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
