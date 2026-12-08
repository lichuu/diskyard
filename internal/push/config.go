// Package push sends Web Push notifications (RFC 8030) to browsers and
// installed apps: VAPID identification (RFC 8292), message encryption
// (RFC 8291, the aes128gcm content coding of RFC 8188), and the checks on a
// subscription a browser hands over. It keeps no state: the caller stores
// the subscriptions and the key. Standard library only.
package push

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"strings"
)

// Config is the optional "push" block of the diskyard config. Nothing in it
// is needed to use notifications.
//
//	"push": {"contact": "mailto:admin@example.com"}
type Config struct {
	// Contact is the VAPID "sub": a mailto: or https: URL a push service
	// may use to reach whoever runs this server if it misbehaves. Absent
	// means DefaultContact.
	Contact string `json:"contact,omitempty"`
}

// DefaultContact is the VAPID subject used without push.contact. RFC 8292
// asks for a mailto: or https: URL. Mozilla's service does not check it;
// Apple's refuses a token whose subject is not a well-formed mailto: or
// https: URL (a space or angle brackets after "mailto:" are refused, and a
// name that is not a real domain, such as one under .local, has been
// reported refused). example.com is reserved for examples, so the default
// names no site and is still well formed. Set push.contact to a real
// address so a push service can reach you.
const DefaultContact = "mailto:diskyard@example.com"

// maxContact bounds the contact; it travels in every token.
const maxContact = 256

// Subject is the VAPID subject to sign with: the contact, or the default.
func (c *Config) Subject() string {
	if c == nil || c.Contact == "" {
		return DefaultContact
	}
	return c.Contact
}

// Validate checks the contact's shape: "mailto:" and one plain address, or
// an https URL with a host and no credentials.
func (c Config) Validate() error {
	if c.Contact == "" {
		return nil
	}
	return CheckContact(c.Contact)
}

// CheckContact checks a VAPID subject.
func CheckContact(s string) error {
	if len(s) > maxContact {
		return fmt.Errorf("config: push contact must be at most %d characters", maxContact)
	}
	if strings.ContainsAny(s, " \t\r\n<>\"") {
		return fmt.Errorf("config: push contact %q must be a mailto: or https: URL with no spaces or angle brackets, such as mailto:admin@example.com", s)
	}
	if addr, ok := strings.CutPrefix(s, "mailto:"); ok {
		p, err := mail.ParseAddress(addr)
		if err != nil || p.Name != "" || p.Address != addr || !strings.Contains(addr, "@") {
			return fmt.Errorf("config: push contact %q must be mailto: and one plain address, such as mailto:admin@example.com", s)
		}
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return errors.New("config: push contact must be a mailto: URL (mailto:admin@example.com) or an https URL with a host and no user name")
	}
	return nil
}
