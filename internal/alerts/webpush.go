package alerts

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"diskyard/internal/store"
)

// Web Push (RFC 8030) with VAPID application-server identification (RFC 8292)
// and aes128gcm message encryption (RFC 8291 / RFC 8188), using only the Go
// standard library.

const (
	// DefaultVAPIDSubject is the contact sent in the VAPID "sub" claim when the
	// operator has not configured one. Some push services (Apple) reject
	// localhost addresses, so this deliberately uses a reserved domain.
	DefaultVAPIDSubject = "mailto:admin@diskyard.invalid"

	webPushRecordSize = 4096
	webPushHeaderLen  = 16 + 4 + 1 + 65 // salt || rs || idlen || keyid
	// MaxWebPushPayload keeps the encrypted body within the 4096 bytes every
	// push service must accept (RFC 8030 §7.2).
	MaxWebPushPayload = 4096 - webPushHeaderLen - 16 - 1
	webPushTTLSeconds = 24 * 60 * 60
	vapidJWTLifetime  = 12 * time.Hour
	maxEndpointLen    = 2048
)

// ErrPushSubscriptionGone is returned when the push service answers 404 or 410:
// the browser unsubscribed or the subscription expired and must be pruned.
var ErrPushSubscriptionGone = errors.New("push subscription is gone")

// ValidatePushSubscription checks the endpoint URL and the browser's keys
// before anything is stored or sent.
func ValidatePushSubscription(endpoint, p256dh, auth string) error {
	if err := validatePushEndpoint(endpoint); err != nil {
		return err
	}
	if _, err := decodeUAPublicKey(p256dh); err != nil {
		return err
	}
	if _, err := decodeAuthSecret(auth); err != nil {
		return err
	}
	return nil
}

func validatePushEndpoint(endpoint string) error {
	if endpoint == "" || len(endpoint) > maxEndpointLen || !utf8.ValidString(endpoint) {
		return errors.New("push endpoint must be a URL of at most 2048 bytes")
	}
	for _, r := range endpoint {
		if r < 0x21 || r == 0x7f {
			return errors.New("push endpoint contains whitespace or control characters")
		}
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("invalid push endpoint: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return errors.New("push endpoint must be an https:// URL")
	}
	if u.User != nil {
		return errors.New("push endpoint must not contain credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("push endpoint must be a public push service")
	}
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil && !isPublicAddr(addr) {
		return errors.New("push endpoint must be a public push service")
	}
	return nil
}

// decodeB64URL accepts base64url with or without padding (browsers send it
// unpadded; some libraries pad).
func decodeB64URL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
}

func decodeUAPublicKey(p256dh string) (*ecdh.PublicKey, error) {
	raw, err := decodeB64URL(p256dh)
	if err != nil || len(raw) != 65 || raw[0] != 0x04 {
		return nil, errors.New("p256dh must be a base64url uncompressed P-256 public key")
	}
	pub, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		return nil, errors.New("p256dh is not a valid P-256 point")
	}
	return pub, nil
}

func decodeAuthSecret(auth string) ([]byte, error) {
	raw, err := decodeB64URL(auth)
	if err != nil || len(raw) != 16 {
		return nil, errors.New("auth must be a base64url 16-byte secret")
	}
	return raw, nil
}

// SendWebPush encrypts payload for sub and delivers it through the push
// service with a VAPID Authorization header. vapidPub is the base64url public
// key served to browsers and must belong to vapidPriv. A 404/410 answer
// returns an error wrapping ErrPushSubscriptionGone.
func SendWebPush(ctx context.Context, client *http.Client, sub store.PushSubscription, vapidPub string, vapidPriv *ecdsa.PrivateKey, subject string, payload []byte) error {
	if vapidPriv == nil {
		return errors.New("VAPID private key required")
	}
	if len(payload) > MaxWebPushPayload {
		return fmt.Errorf("push payload is %d bytes (max %d)", len(payload), MaxWebPushPayload)
	}
	if err := validatePushEndpoint(sub.Endpoint); err != nil {
		return err
	}
	uaPub, err := decodeUAPublicKey(sub.P256DH)
	if err != nil {
		return err
	}
	authSecret, err := decodeAuthSecret(sub.Auth)
	if err != nil {
		return err
	}
	derivedPub, err := vapidPublicKey(vapidPriv)
	if err != nil {
		return err
	}
	if strings.TrimRight(vapidPub, "=") != derivedPub {
		return errors.New("VAPID public key does not match the private key")
	}
	if subject == "" {
		subject = DefaultVAPIDSubject
	}
	if !strings.HasPrefix(subject, "mailto:") && !strings.HasPrefix(subject, "https://") {
		return errors.New("VAPID subject must be a mailto: or https:// URL")
	}

	u, _ := url.Parse(sub.Endpoint)
	audience := u.Scheme + "://" + u.Host
	jwt, err := signVAPIDJWT(audience, subject, time.Now().Add(vapidJWTLifetime), vapidPriv)
	if err != nil {
		return err
	}

	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return err
	}
	body, err := encryptWebPush(payload, uaPub, authSecret, asPriv, salt)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", fmt.Sprint(webPushTTLSeconds))
	req.Header.Set("Urgency", "high")
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+derivedPub)

	if client == nil {
		client = defaultPushClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("push delivery: %w", redactURLError(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return fmt.Errorf("%w (HTTP %d)", ErrPushSubscriptionGone, resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("push service returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// defaultPushClient never follows redirects (a push endpoint is a capability
// URL; a redirect is a misconfiguration or an SSRF attempt) and refuses to
// connect to loopback, private or link-local addresses, so a subscription
// whose hostname resolves inward cannot be used to probe the LAN. Push
// services are public, so no proxy is used.
func defaultPushClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: 5 * time.Second,
				Control: func(_, address string, _ syscall.RawConn) error {
					return checkPushDialAddr(address)
				},
			}).DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
		},
	}
}

func checkPushDialAddr(address string) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("refusing push connection to %q", address)
	}
	if !isPublicAddr(ap.Addr()) {
		return fmt.Errorf("refusing push connection to non-public address %s", ap.Addr())
	}
	return nil
}

func isPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return false
	}
	// NAT64 and 6to4 addresses embed an IPv4 address the gateway will
	// connect to; judge them by that address.
	if addr.Is6() {
		b := addr.As16()
		switch {
		case nat64.Contains(addr):
			return isPublicAddr(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
		case sixToFour.Contains(addr):
			return isPublicAddr(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
		}
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
	// nonPublicPrefixes are special-purpose ranges netip does not classify as
	// private or loopback but that never host a public push service.
	nonPublicPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),      // "this network"; 0.x.y.z reaches localhost on Linux
		netip.MustParsePrefix("100.64.0.0/10"),  // RFC 6598 CGNAT / Tailscale
		netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
		netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
		netip.MustParsePrefix("240.0.0.0/4"),    // reserved + broadcast
		netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
		netip.MustParsePrefix("100::/64"),       // discard-only
		netip.MustParsePrefix("2001:db8::/32"),  // documentation
	}
)

func vapidPublicKey(priv *ecdsa.PrivateKey) (string, error) {
	pub, err := priv.PublicKey.ECDH()
	if err != nil {
		return "", fmt.Errorf("VAPID key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(pub.Bytes()), nil
}

// signVAPIDJWT builds the RFC 8292 §2 ES256 JWT.
func signVAPIDJWT(audience, subject string, exp time.Time, priv *ecdsa.PrivateKey) (string, error) {
	header, _ := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256"})
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{audience, exp.Unix(), subject})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return "", err
	}
	// JWS ES256 signatures are the fixed-width R || S, not ASN.1 DER.
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// encryptWebPush implements RFC 8291 §3.4 with a single aes128gcm record.
func encryptWebPush(payload []byte, uaPub *ecdh.PublicKey, authSecret []byte, asPriv *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(salt) != 16 {
		return nil, errors.New("salt must be 16 bytes")
	}
	if len(payload) > MaxWebPushPayload {
		return nil, errors.New("payload too large")
	}
	ecdhSecret, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, err
	}
	uaRaw := uaPub.Bytes()
	asRaw := asPriv.PublicKey().Bytes()

	// PRK_key = HKDF-Extract(auth_secret, ecdh_secret)
	// IKM = HKDF-Expand(PRK_key, "WebPush: info" || 0x00 || ua_public || as_public, 32)
	prkKey, err := hkdf.Extract(sha256.New, ecdhSecret, authSecret)
	if err != nil {
		return nil, err
	}
	keyInfo := "WebPush: info\x00" + string(uaRaw) + string(asRaw)
	ikm, err := hkdf.Expand(sha256.New, prkKey, keyInfo, 32)
	if err != nil {
		return nil, err
	}
	// RFC 8188: PRK = HKDF-Extract(salt, IKM); CEK and NONCE from it.
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// Single (last) record: plaintext || 0x02 delimiter, no extra padding.
	plain := make([]byte, 0, len(payload)+1)
	plain = append(plain, payload...)
	plain = append(plain, 0x02)

	out := make([]byte, webPushHeaderLen, webPushHeaderLen+len(plain)+gcm.Overhead())
	copy(out[:16], salt)
	binary.BigEndian.PutUint32(out[16:20], webPushRecordSize)
	out[20] = byte(len(asRaw))
	copy(out[21:], asRaw)
	return gcm.Seal(out, nonce, plain, nil), nil
}

// PushReport summarises one fan-out to stored subscriptions.
type PushReport struct {
	Sent   int `json:"sent"`
	Pruned int `json:"pruned"`
	Failed int `json:"failed"`
}

// PushToSubscribers delivers payload to every stored subscription (or only to
// actor's when actor is non-empty) and prunes subscriptions the push service
// reports as gone. Delivery failures are joined into the returned error.
func PushToSubscribers(ctx context.Context, st *store.Store, client *http.Client, actor, subject string, payload []byte) (PushReport, error) {
	var rep PushReport
	subs, err := st.ListPushSubscriptions(ctx, actor)
	if err != nil {
		return rep, err
	}
	if len(subs) == 0 {
		return rep, nil
	}
	keys, err := st.EnsureVAPIDKeys(ctx)
	if err != nil {
		return rep, err
	}
	if client == nil {
		client = defaultPushClient()
	}
	var errs []error
	for _, sub := range subs {
		err := SendWebPush(ctx, client, sub, keys.PublicKey, keys.PrivateKey, subject, payload)
		switch {
		case err == nil:
			rep.Sent++
		case errors.Is(err, ErrPushSubscriptionGone):
			if _, derr := st.DeletePushSubscription(ctx, sub.Endpoint, ""); derr != nil {
				errs = append(errs, derr)
			}
			rep.Pruned++
		default:
			rep.Failed++
			errs = append(errs, fmt.Errorf("subscription %s: %w", sub.ID, err))
		}
	}
	return rep, errors.Join(errs...)
}

// WebPushMessage is the JSON payload the UI service worker receives.
type WebPushMessage struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Level string `json:"level,omitempty"`
	URL   string `json:"url,omitempty"`
	Tag   string `json:"tag,omitempty"`
}

// EncodeWebPushMessage marshals msg, shortening Body so the encrypted
// message stays within MaxWebPushPayload.
func EncodeWebPushMessage(msg WebPushMessage) ([]byte, error) {
	for {
		b, err := json.Marshal(msg)
		if err != nil {
			return nil, err
		}
		if len(b) <= MaxWebPushPayload {
			return b, nil
		}
		over := len(b) - MaxWebPushPayload
		if over >= len(msg.Body) {
			return nil, errors.New("push message too large")
		}
		cut := len(msg.Body) - over - 3
		for cut > 0 && !utf8.RuneStart(msg.Body[cut]) {
			cut--
		}
		if cut <= 0 {
			return nil, errors.New("push message too large")
		}
		msg.Body = msg.Body[:cut] + "…"
	}
}

// SendWebPushAll notifies every subscribed browser/phone about an alert.
func (e *Engine) SendWebPushAll(ctx context.Context, subject, level, text string) (PushReport, error) {
	payload, err := EncodeWebPushMessage(WebPushMessage{
		Title: "diskyard", Body: text, Level: level, URL: "/alerts", Tag: "diskyard-alert",
	})
	if err != nil {
		return PushReport{}, err
	}
	return PushToSubscribers(ctx, e.store, nil, "", subject, payload)
}
