package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
)

// AlertSettings are the alert options that are not per destination.
type AlertSettings struct {
	// RemindHours is how many hours pass before a problem that is still
	// there is sent again. 0 turns reminders off.
	RemindHours int `json:"remindHours"`
	// PushContact is the VAPID subject (mailto: or https:) push services
	// may use to reach the owner. Empty uses a placeholder.
	PushContact string `json:"pushContact,omitempty"`
	// Limits are the values that raise an alert. Nil when saving keeps the
	// stored ones.
	Limits *AlertLimits `json:"limits,omitempty"`
}

// AlertLimits are the values from which an alert is raised. 0 turns a limit
// off.
type AlertLimits struct {
	HDDWarnC     int `json:"hddWarnC" doc:"Hard disk temperature that raises a warning, °C; 0 is off"`
	HDDCriticalC int `json:"hddCriticalC" doc:"Hard disk temperature that raises a critical alert, °C; 0 is off"`
	SSDWarnC     int `json:"ssdWarnC" doc:"SSD temperature that raises a warning, °C; 0 is off"`
	SSDCriticalC int `json:"ssdCriticalC" doc:"SSD temperature that raises a critical alert, °C; 0 is off"`
	// NVMeOwnLimits holds an NVMe drive to the temperature limits it states
	// for itself instead of the SSD limits, which suit SATA drives.
	NVMeOwnLimits bool `json:"nvmeOwnLimits" required:"false" doc:"Use the temperature limits an NVMe drive states for itself instead of the SSD limits. An SSD limit that is off stays off"`
	// Space used in a pool, percent.
	PoolWarnPct     int `json:"poolWarnPct" doc:"Pool use that raises a warning, percent; 0 is off"`
	PoolCriticalPct int `json:"poolCriticalPct" doc:"Pool use that raises a critical alert, percent; 0 is off"`
	// PoolFullDays warns of a pool that will be full within this many days
	// at the rate its kept usage shows (Pool.FullInSeconds).
	PoolFullDays int `json:"poolFullDays" required:"false" doc:"Days to full, at the rate a pool's space use grows, that raise a warning; 0 is off"`
	// ScrubDays is the age of the last scrub that raises a warning.
	ScrubDays int `json:"scrubDays" doc:"Days since the last scrub that raise a warning; 0 is off"`
	// DiskErrors warns when a disk's lifetime error counters grow.
	DiskErrors bool `json:"diskErrors" doc:"Warn when a disk logs new uncorrectable or link (CRC) errors"`
}

// DefaultAlertLimits suit most drives: hard disks are commonly rated to 60 °C
// and SSDs slow themselves down from about 70-80 °C.
func DefaultAlertLimits() AlertLimits {
	return AlertLimits{HDDWarnC: 55, HDDCriticalC: 60, SSDWarnC: 70, SSDCriticalC: 80, NVMeOwnLimits: true, PoolWarnPct: 90, PoolCriticalPct: 95, PoolFullDays: 14, ScrubDays: 35, DiskErrors: true}
}

// UnmarshalJSON takes a limit added after a client or a stored setting was
// written as its default when it is missing, not as off: poolFullDays and
// nvmeOwnLimits. SSD limits someone chose before nvmeOwnLimits existed stay
// in force for NVMe drives.
func (l *AlertLimits) UnmarshalJSON(b []byte) error {
	type plain AlertLimits
	p := plain(*l)
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	if _, ok := keys["poolFullDays"]; !ok {
		p.PoolFullDays = DefaultAlertLimits().PoolFullDays
	}
	if _, ok := keys["nvmeOwnLimits"]; !ok {
		def := DefaultAlertLimits()
		p.NVMeOwnLimits = p.SSDWarnC == def.SSDWarnC && p.SSDCriticalC == def.SSDCriticalC
	}
	*l = AlertLimits(p)
	return nil
}

// Validate checks each limit and that a critical limit is above its warning.
func (l AlertLimits) Validate() error {
	for _, p := range []struct {
		name           string
		warn, critical int
		low, high      int
		unit           string
	}{
		{"Hard disk temperature", l.HDDWarnC, l.HDDCriticalC, 25, 100, "°C"},
		{"SSD temperature", l.SSDWarnC, l.SSDCriticalC, 25, 120, "°C"},
		{"Pool space", l.PoolWarnPct, l.PoolCriticalPct, 1, 100, "%"},
	} {
		for _, v := range []int{p.warn, p.critical} {
			if v != 0 && (v < p.low || v > p.high) {
				return fmt.Errorf("%s limits must be 0 (off) or between %d and %d %s", p.name, p.low, p.high, p.unit)
			}
		}
		if p.warn != 0 && p.critical != 0 && p.critical <= p.warn {
			return fmt.Errorf("%s: the critical limit must be above the warning limit", p.name)
		}
	}
	if l.ScrubDays < 0 || l.ScrubDays > 365 {
		return errors.New("scrubDays must be between 0 (off) and 365")
	}
	if l.PoolFullDays < 0 || l.PoolFullDays > 365 {
		return errors.New("poolFullDays must be between 0 (off) and 365")
	}
	return nil
}

// DiskTemp is the warning and the critical temperature for d. 0 is off.
func (l AlertLimits) DiskTemp(d Disk) (warn, critical int) {
	if d.Rotational {
		return l.HDDWarnC, l.HDDCriticalC
	}
	warn, critical = l.SSDWarnC, l.SSDCriticalC
	if !l.NVMeOwnLimits || d.TempWarnC == nil || d.TempCriticalC == nil {
		return warn, critical
	}
	// Firmware can state nonsense; such limits are not used.
	w, c := *d.TempWarnC, *d.TempCriticalC
	if w < 50 || c < w || c > 120 {
		return warn, critical
	}
	if warn != 0 {
		warn = w
	}
	if critical != 0 {
		critical = c
	}
	return warn, critical
}

// LimitLevel is the alert level value reaches: "critical", "warning" or "".
func LimitLevel(value float64, warn, critical int) string {
	switch {
	case critical > 0 && value >= float64(critical):
		return "critical"
	case warn > 0 && value >= float64(warn):
		return "warning"
	}
	return ""
}

// DefaultAlertSettings reminds once a day, as V1 did.
func DefaultAlertSettings() AlertSettings {
	l := DefaultAlertLimits()
	return AlertSettings{RemindHours: 24, Limits: &l}
}

// MaxRemindHours bounds the reminder interval (30 days).
const MaxRemindHours = 720

func (s *AlertSettings) Validate() error {
	if s.RemindHours < 0 || s.RemindHours > MaxRemindHours {
		return fmt.Errorf("remindHours must be between 0 (off) and %d", MaxRemindHours)
	}
	if s.Limits != nil {
		if err := s.Limits.Validate(); err != nil {
			return err
		}
	}
	s.PushContact = strings.TrimSpace(s.PushContact)
	if c := s.PushContact; c != "" {
		u, err := url.Parse(c)
		switch {
		case err != nil:
			return errors.New("pushContact must be a mailto: or https: URL")
		case u.Scheme == "mailto":
			if _, err := mail.ParseAddress(u.Opaque); err != nil {
				return errors.New("pushContact mailto: needs a valid email address")
			}
		case u.Scheme == "https" && u.Host != "":
		default:
			return errors.New("pushContact must be a mailto: or https: URL")
		}
	}
	return nil
}

// SMTP security modes, the same words V1 used for its "tls" setting.
const (
	SMTPStartTLS = "starttls" // plain connection upgraded with STARTTLS (port 587); required
	SMTPTLS      = "tls"      // TLS from the first byte (port 465)
	SMTPNone     = "none"     // no encryption; only for a mail server on this host or LAN
)

// SMTPSecurity returns the security mode of an smtp route: config.tls when
// set, otherwise implicit TLS on port 465 and STARTTLS everywhere else.
func SMTPSecurity(endpoint string, cfg map[string]string) string {
	if m := strings.ToLower(strings.TrimSpace(cfg["tls"])); m != "" {
		return m
	}
	if _, port, err := net.SplitHostPort(strings.TrimSpace(endpoint)); err == nil && port == "465" {
		return SMTPTLS
	}
	return SMTPStartTLS
}

// ParseMailRecipients splits a list of addresses separated by commas,
// semicolons or spaces and checks each one. It returns bare addresses
// (a@example.com) for RCPT TO.
func ParseMailRecipients(s string) ([]string, error) {
	fields := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r' })
	var out []string
	seen := map[string]bool{}
	for _, f := range fields {
		a, err := parseMailAddress(f)
		if err != nil {
			return nil, err
		}
		if !seen[strings.ToLower(a)] {
			seen[strings.ToLower(a)] = true
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("at least one recipient address is required")
	}
	if len(out) > 50 {
		return nil, errors.New("at most 50 recipients")
	}
	return out, nil
}

func parseMailAddress(s string) (string, error) {
	a, err := mail.ParseAddress(strings.TrimSpace(s))
	if err != nil || a.Name != "" || strings.ContainsAny(a.Address, "<>\r\n") {
		return "", fmt.Errorf("%q is not a valid email address", s)
	}
	return a.Address, nil
}

func validateSMTPConfig(cfg map[string]string) error {
	if strings.TrimSpace(cfg["from"]) == "" || strings.TrimSpace(cfg["to"]) == "" {
		return errors.New("smtp route requires config.from and config.to")
	}
	if _, err := parseMailAddress(cfg["from"]); err != nil {
		return fmt.Errorf("smtp from: %w", err)
	}
	if _, err := ParseMailRecipients(cfg["to"]); err != nil {
		return fmt.Errorf("smtp to: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(cfg["tls"])) {
	case "", SMTPStartTLS, SMTPTLS, SMTPNone:
	default:
		return fmt.Errorf("smtp tls must be %q, %q or %q", SMTPStartTLS, SMTPTLS, SMTPNone)
	}
	return nil
}

// HeartbeatInterval is how many minutes pass between heartbeat reports:
// config.intervalMinutes, or 1.
func HeartbeatInterval(cfg map[string]string) int {
	n, err := strconv.Atoi(strings.TrimSpace(cfg["intervalMinutes"]))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

func validateHeartbeatConfig(cfg map[string]string) error {
	if v := strings.TrimSpace(cfg["intervalMinutes"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1440 {
			return errors.New("heartbeat intervalMinutes must be between 1 and 1440")
		}
	}
	switch strings.TrimSpace(cfg["failOnWarning"]) {
	case "", "true", "false":
	default:
		return errors.New(`heartbeat failOnWarning must be "true" or "false"`)
	}
	return nil
}

// secretConfigKeys are route config values that carry a credential: a
// Healthchecks fail URL holds the check's UUID, Apprise URLs hold service
// tokens, a Pushover user key addresses the account.
var secretConfigKeys = []string{"failEndpoint", "urls", "user", "apiUrl"}

// endpointIsSecret reports whether a route's endpoint carries a credential.
// For webhooks, ntfy topics, Telegram bots, Healthchecks and the like the URL
// itself is the token; an SMTP host:port is not.
func endpointIsSecret(kind string) bool { return kind != "smtp" }

// Masked returns the route as it may be shown to anyone, admins included:
// a secret endpoint reduced to its scheme and host, secret config values
// removed, and SecretFields naming what is stored. Secrets are write-only.
func (r AlertRoute) Masked() AlertRoute {
	r.SecretFields = nil
	if endpointIsSecret(r.Kind) && r.Endpoint != "" {
		r.SecretFields = append(r.SecretFields, "endpoint")
		if u, err := url.Parse(r.Endpoint); err == nil && u.Scheme != "" && u.Host != "" {
			r.Endpoint = u.Scheme + "://" + u.Host + "/…"
		} else {
			r.Endpoint = "(hidden)"
		}
	}
	if len(r.Config) > 0 {
		cfg := make(map[string]string, len(r.Config))
		for k, v := range r.Config {
			cfg[k] = v
		}
		for _, k := range secretConfigKeys {
			if strings.TrimSpace(cfg[k]) != "" {
				r.SecretFields = append(r.SecretFields, k)
			}
			delete(cfg, k)
		}
		r.Config = cfg
	}
	return r
}

// ForBackup removes even the masked URL so a restore can never use the
// display placeholder as a delivery target. Keep the marker when backing
// up an incomplete route again before its endpoint has been re-entered.
func (r AlertRoute) ForBackup() AlertRoute {
	r = r.Masked()
	if endpointIsSecret(r.Kind) {
		if r.Endpoint == "" {
			r.SecretFields = append(r.SecretFields, "endpoint")
		}
		r.Endpoint = ""
	}
	return r
}

// KeepSecrets fills the secret fields left blank in an edit from the stored
// route, so a form that never received them can be saved without them. The
// masked endpoint the form was shown counts as blank. Nothing is carried
// over when the kind changes, so a token is never sent to a different kind
// of service than the one it was entered for.
func (r *AlertRoute) KeepSecrets(stored AlertRoute) {
	if r.Kind != stored.Kind {
		return
	}
	if endpointIsSecret(r.Kind) {
		ep := strings.TrimSpace(r.Endpoint)
		if ep == "" || ep == stored.Masked().Endpoint {
			r.Endpoint = stored.Endpoint
		}
	}
	for _, k := range secretConfigKeys {
		if strings.TrimSpace(r.Config[k]) == "" && strings.TrimSpace(stored.Config[k]) != "" {
			if r.Config == nil {
				r.Config = map[string]string{}
			}
			r.Config[k] = stored.Config[k]
		}
	}
}
