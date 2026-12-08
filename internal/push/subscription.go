package push

import (
	"crypto/ecdh"
	"errors"
	"net/url"
	"strings"
)

// MaxEndpoint bounds an endpoint URL. Real ones are a few hundred bytes.
const MaxEndpoint = 2048

// knownHosts are the push services diskyard will post to, by exact host.
// diskyard runs as root and a browser hands it the endpoint, so it must not
// be made to post to any address someone types in.
var knownHosts = map[string]bool{
	// Chrome, Edge on Android, Opera, Samsung Internet, Brave: Firebase
	// Cloud Messaging.
	"fcm.googleapis.com": true,
	// Firefox, desktop and Android: Mozilla's autopush.
	"updates.push.services.mozilla.com": true,
}

// knownSuffixes are push services that hand out endpoints on many hosts.
var knownSuffixes = []string{
	// Safari on macOS, and web apps on the iPhone and iPad Home Screen:
	// web.push.apple.com.
	".push.apple.com",
	// Edge on Windows: the Windows Push Notification Services, e.g.
	// wns2-par02p.notify.windows.com.
	".notify.windows.com",
}

// KnownHost reports whether host is a push service diskyard will post to.
func KnownHost(host string) bool {
	host = strings.ToLower(host)
	if knownHosts[host] {
		return true
	}
	for _, s := range knownSuffixes {
		if strings.HasSuffix(host, s) && len(host) > len(s) {
			return true
		}
	}
	return false
}

// CheckEndpoint checks a subscription's endpoint: an https URL on the
// default port, without credentials or a fragment, whose host is a known
// push service. Errors never contain the URL beyond its host.
func CheckEndpoint(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("The subscription has no endpoint.")
	}
	if len(raw) > MaxEndpoint {
		return nil, errors.New("The subscription's endpoint is longer than any push service's.")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return nil, errors.New("The subscription's endpoint is not a URL.")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, errors.New("The subscription's endpoint is not an absolute URL.")
	}
	if u.Scheme != "https" {
		return nil, errors.New("The subscription's endpoint must use https.")
	}
	if u.User != nil || u.Fragment != "" || u.RawFragment != "" {
		return nil, errors.New("The subscription's endpoint must not hold a user name or a fragment.")
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, errors.New("The subscription's endpoint must use the standard https port.")
	}
	if !KnownHost(u.Hostname()) {
		return nil, errors.New("The subscription's endpoint is not at a push service diskyard knows (" + safeHost(u.Hostname()) +
			"). diskyard sends to Google's, Mozilla's, Apple's and Microsoft's push services only.")
	}
	return u, nil
}

// safeHost shows a host in an error: printable ASCII only, cut short.
func safeHost(h string) string {
	h = strings.Map(func(r rune) rune {
		if r < 0x21 || r > 0x7e {
			return '?'
		}
		return r
	}, h)
	if len(h) > 64 {
		h = h[:64] + "..."
	}
	return h
}

// Origin is the push service's origin, the VAPID audience: "https://host".
// CheckEndpoint allows only the default port, which an origin leaves out.
func Origin(u *url.URL) string {
	return "https://" + strings.ToLower(u.Hostname())
}

// ShortHost is how an endpoint may appear in a log line: its host only.
func ShortHost(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "?"
	}
	return safeHost(u.Hostname())
}

// DecodeKeys checks a subscription's keys as the browser sends them,
// base64url with or without padding: p256dh must be a 65-byte uncompressed
// P-256 point that is on the curve, auth 16 bytes.
func DecodeKeys(p256dh, auth string) (pub, secret []byte, err error) {
	pub, err = decode64(p256dh)
	if err != nil || len(pub) != 65 || pub[0] != 0x04 {
		return nil, nil, errors.New("The subscription's p256dh key must be a 65-byte P-256 public key in base64url.")
	}
	if _, err := ecdh.P256().NewPublicKey(pub); err != nil {
		return nil, nil, errors.New("The subscription's p256dh key is not a point on the P-256 curve.")
	}
	secret, err = decode64(auth)
	if err != nil || len(secret) != 16 {
		return nil, nil, errors.New("The subscription's auth secret must be 16 bytes in base64url.")
	}
	return pub, secret, nil
}

// decode64 reads base64url with or without padding.
func decode64(s string) ([]byte, error) {
	return b64.DecodeString(strings.TrimRight(s, "="))
}

// Encode64 writes base64url without padding.
func Encode64(b []byte) string { return b64.EncodeToString(b) }
