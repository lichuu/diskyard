package alert

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Config is the "alerts" block of the diskyard config.
type Config struct {
	Webhooks []Webhook `json:"webhooks,omitempty"`
	Email    *Email    `json:"email,omitempty"`
	// RemindHours is how often a problem that is still there is announced
	// again. Absent means 24; 0 turns reminders off.
	RemindHours *int `json:"remind_hours,omitempty"`
}

// Webhook is one HTTP destination. The URL is a secret (it usually carries a
// token), so it lives in a file and never appears in a log or an error.
type Webhook struct {
	// Name labels the destination in results and errors.
	Name    string `json:"name"`
	URLFile string `json:"url_file"`
	// Format is one of "ntfy", "discord", "slack" or "json".
	Format string `json:"format"`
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
	FormatNtfy    = "ntfy"
	FormatDiscord = "discord"
	FormatSlack   = "slack"
	FormatJSON    = "json"
)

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
	if c.RemindHours != nil && (*c.RemindHours < 0 || *c.RemindHours > 24*366) {
		return fmt.Errorf("config: alerts remind_hours must be between 0 (no reminders) and 8784, got %d", *c.RemindHours)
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
		if err := checkSecretPath("webhook "+w.Name+" url_file", w.URLFile); err != nil {
			return err
		}
		switch w.Format {
		case FormatNtfy, FormatDiscord, FormatSlack, FormatJSON:
		default:
			return fmt.Errorf("config: alerts webhook %s format must be ntfy, discord, slack or json, got %q", w.Name, w.Format)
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
func readSecret(label, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s %s is not a regular file", label, path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s %s is readable by group or others (mode %04o); run chmod 600 on it", label, path, fi.Mode().Perm())
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	if len(data) > 4096 {
		return "", fmt.Errorf("%s %s is larger than 4 KiB", label, path)
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", fmt.Errorf("%s %s is empty", label, path)
	}
	return s, nil
}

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
