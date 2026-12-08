package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustDecode(t *testing.T, s string) []byte {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return b
}

// RFC 8291 Appendix A: the same keys, salt and secret give the same
// ciphertext, byte for byte.
func TestRFC8291Vector(t *testing.T) {
	plaintext := mustDecode(t, "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24")
	asPublic := mustDecode(t, "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8")
	asPrivate := mustDecode(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	uaPublic := mustDecode(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	uaPrivate := mustDecode(t, "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94")
	salt := mustDecode(t, "DGv6ra1nlYgDCS1FRnbzlw")
	authSecret := mustDecode(t, "BTBZMqHH6r4Tts7J_aSIgg")
	ciphertext := mustDecode(t, "8pfeW0KbunFT06SuDKoJH9Ql87S1QUrdirN6GcG7sFz1y1sqLgVi1VhjVkHsUoEsbI_0LpXMuGvnzQ")

	if string(plaintext) != "When I grow up, I want to be a watermelon" {
		t.Fatalf("plaintext %q", plaintext)
	}
	eph, err := ecdh.P256().NewPrivateKey(asPrivate)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(eph.PublicKey().Bytes(), asPublic) {
		t.Fatal("as_public does not match as_private")
	}
	ua, err := ecdh.P256().NewPrivateKey(uaPrivate)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ua.PublicKey().Bytes(), uaPublic) {
		t.Fatal("ua_public does not match ua_private")
	}

	// The intermediate values, so a mismatch says where it went wrong.
	secret, err := eph.ECDH(ua.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if got := b64.EncodeToString(secret); got != "kyrL1jIIOHEzg3sM2ZWRHDRB62YACZhhSlknJ672kSs" {
		t.Errorf("ecdh_secret %s", got)
	}
	cek, nonce, err := deriveKeys(secret, authSecret, uaPublic, asPublic, salt)
	if err != nil {
		t.Fatal(err)
	}
	if got := b64.EncodeToString(cek); got != "oIhVW04MRdy2XN9CiKLxTg" {
		t.Errorf("CEK %s", got)
	}
	if got := b64.EncodeToString(nonce); got != "4h_95klXJ5E_qnoN" {
		t.Errorf("NONCE %s", got)
	}

	body, err := encrypt(plaintext, uaPublic, authSecret, eph, salt)
	if err != nil {
		t.Fatal(err)
	}
	header := append(append(append(append([]byte{}, salt...), 0, 0, 0x10, 0), 65), asPublic...)
	want := append(header, ciphertext...)
	if !bytes.Equal(body, want) {
		t.Fatalf("body\n%s\nwant\n%s", b64.EncodeToString(body), b64.EncodeToString(want))
	}
	got, err := decrypt(body, ua, authSecret)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("decrypt: %q %v", got, err)
	}
}

// decrypt is what a browser does with a message (RFC 8291 and RFC 8188, one
// record).
func decrypt(body []byte, ua *ecdh.PrivateKey, authSecret []byte) ([]byte, error) {
	if len(body) < headerSize+17 {
		return nil, io.ErrUnexpectedEOF
	}
	salt := body[:16]
	if rs := binary.BigEndian.Uint32(body[16:20]); rs != recordSize || body[20] != 65 {
		return nil, io.ErrUnexpectedEOF
	}
	asPublic := body[21:86]
	as, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		return nil, err
	}
	secret, err := ua.ECDH(as)
	if err != nil {
		return nil, err
	}
	cek, nonce, err := deriveKeys(secret, authSecret, ua.PublicKey().Bytes(), asPublic, salt)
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
	padded, err := gcm.Open(nil, nonce, body[headerSize:], nil)
	if err != nil {
		return nil, err
	}
	i := bytes.LastIndexByte(padded, 0x02)
	if i < 0 || len(bytes.Trim(padded[i+1:], "\x00")) != 0 {
		return nil, io.ErrUnexpectedEOF
	}
	return padded[:i], nil
}

func TestEncryptTooLong(t *testing.T) {
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	if _, err := Encrypt(make([]byte, MaxPlaintext), ua.PublicKey().Bytes(), auth); err != nil {
		t.Fatalf("the largest message: %v", err)
	}
	if _, err := Encrypt(make([]byte, MaxPlaintext+1), ua.PublicKey().Bytes(), auth); err == nil {
		t.Fatal("a message over the limit was encrypted")
	}
}

// verifyToken checks a VAPID JWT the way a push service does.
func verifyToken(t *testing.T, token string, pub []byte) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", token)
	}
	var header map[string]any
	if err := json.Unmarshal(mustDecode(t, parts[0]), &header); err != nil || header["alg"] != "ES256" || header["typ"] != "JWT" {
		t.Fatalf("header %v %v", header, err)
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), pub)
	if x == nil {
		t.Fatal("public key is not a point")
	}
	key := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	sig := mustDecode(t, parts[2])
	if len(sig) != 64 {
		t.Fatalf("signature is %d bytes", len(sig))
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("the signature does not verify with the public key")
	}
	var claims map[string]any
	if err := json.Unmarshal(mustDecode(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestVAPIDToken(t *testing.T) {
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pemData, err := k.MarshalPEM()
	if err != nil {
		t.Fatal(err)
	}
	k2, err := ParseKey(pemData)
	if err != nil || k2.PublicKey() != k.PublicKey() {
		t.Fatalf("round trip: %v", err)
	}
	if len(mustDecode(t, k.PublicKey())) != 65 {
		t.Fatal("public key is not an uncompressed point")
	}
	now := time.Unix(1_800_000_000, 0)
	auth, err := k.Authorization("https://fcm.googleapis.com", DefaultContact, now.Add(TokenLifetime))
	if err != nil {
		t.Fatal(err)
	}
	tok, pub, ok := strings.Cut(strings.TrimPrefix(auth, "vapid t="), ", k=")
	if !ok || !strings.HasPrefix(auth, "vapid t=") || pub != k.PublicKey() {
		t.Fatalf("header %q", auth)
	}
	claims := verifyToken(t, tok, mustDecode(t, pub))
	if claims["aud"] != "https://fcm.googleapis.com" || claims["sub"] != DefaultContact || claims["exp"] != float64(now.Add(12*time.Hour).Unix()) {
		t.Fatalf("claims %v", claims)
	}
	for _, bad := range [][]byte{nil, []byte("not pem"), append(append([]byte{}, pemData...), pemData...)} {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("parsed %q", bad)
		}
	}
}

func TestCheckContact(t *testing.T) {
	for _, ok := range []string{"mailto:admin@example.com", "https://example.com/contact", DefaultContact} {
		if err := CheckContact(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"admin@example.com", "mailto: admin@example.com", "mailto:<admin@example.com>",
		"mailto:Admin <admin@example.com>", "mailto:", "http://example.com", "https://user@example.com/", "https://", "ftp://example.com"} {
		if err := CheckContact(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if (&Config{}).Subject() != DefaultContact || (*Config)(nil).Subject() != DefaultContact {
		t.Error("default subject")
	}
}

// Only the known push services, over https on the standard port: diskyard
// runs as root and must not post wherever a client says.
func TestCheckEndpoint(t *testing.T) {
	for _, ok := range []string{
		"https://fcm.googleapis.com/fcm/send/abc:def",
		"https://updates.push.services.mozilla.com/wpush/v2/gAAAA",
		"https://web.push.apple.com/QGuQyavXutnMH",
		"https://wns2-par02p.notify.windows.com/w/?token=BQYAAAB",
		"https://FCM.googleapis.com:443/fcm/send/x",
	} {
		if _, err := CheckEndpoint(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "http://fcm.googleapis.com/fcm/send/x", "https://fcm.googleapis.com:8443/x",
		"https://evil.example.com/fcm.googleapis.com", "https://fcm.googleapis.com.example.com/x",
		"https://push.apple.com/x", "https://notify.windows.com/x", "https://evilpush.apple.com.example.com/x",
		"https://user:pw@fcm.googleapis.com/x", "https://fcm.googleapis.com/x#frag", "https://127.0.0.1/x",
		"https://[::1]/x", "https://192.0.2.1/x", "fcm.googleapis.com/x", "https://fcm.googleapis.com/x y",
		"https://fcm.googleapis.com/" + strings.Repeat("a", MaxEndpoint),
	} {
		if _, err := CheckEndpoint(bad); err == nil {
			t.Errorf("%q accepted", bad)
		} else if strings.Contains(err.Error(), "/x") {
			t.Errorf("error shows the path: %v", err)
		}
	}
	u, _ := url.Parse("https://FCM.googleapis.com:443/fcm/send/x")
	if Origin(u) != "https://fcm.googleapis.com" {
		t.Errorf("origin %s", Origin(u))
	}
}

func TestDecodeKeys(t *testing.T) {
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	pub := ua.PublicKey().Bytes()
	auth := bytes.Repeat([]byte{7}, 16)
	if _, _, err := DecodeKeys(Encode64(pub), Encode64(auth)); err != nil {
		t.Fatal(err)
	}
	// Padding is allowed: some browsers send it.
	if _, _, err := DecodeKeys(Encode64(pub)+"=", Encode64(auth)+"=="); err != nil {
		t.Fatal(err)
	}
	offCurve := append([]byte{}, pub...)
	offCurve[64] ^= 1
	compressed := append([]byte{0x02}, pub[1:33]...)
	for name, keys := range map[string][2]string{
		"off the curve":  {Encode64(offCurve), Encode64(auth)},
		"compressed":     {Encode64(compressed), Encode64(auth)},
		"short auth":     {Encode64(pub), Encode64(auth[:15])},
		"not base64url":  {"+/+/", Encode64(auth)},
		"empty":          {"", ""},
		"standard b64":   {strings.ReplaceAll(strings.ReplaceAll(Encode64(pub), "-", "+"), "_", "/") + "+", Encode64(auth)},
		"long auth":      {Encode64(pub), Encode64(append(auth, 1))},
		"all-zero point": {Encode64(append([]byte{4}, make([]byte, 64)...)), Encode64(auth)},
	} {
		if _, _, err := DecodeKeys(keys[0], keys[1]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPayloadSize(t *testing.T) {
	m := Message{Title: "diskyard on nas: 3 new problems", Body: strings.Repeat("Disk sda is failing <now>. ", 400), Tag: "alerts", URL: "#/alerts"}
	p := m.Payload()
	if len(p) > MaxPayload {
		t.Fatalf("payload is %d bytes", len(p))
	}
	var v map[string]string
	if err := json.Unmarshal(p, &v); err != nil || !strings.HasSuffix(v["body"], "…") || v["url"] != "#/alerts" || v["tag"] != "alerts" {
		t.Fatalf("%s %v", p, err)
	}
	short := Message{Title: "t", Body: "b", Tag: "test", URL: "#/alerts"}.Payload()
	if string(short) != `{"title":"t","body":"b","tag":"test","url":"#/alerts"}` {
		t.Fatalf("%s", short)
	}
	// Encrypted, it is well under 3 kB.
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	body, err := Encrypt(p, ua.PublicKey().Bytes(), make([]byte, 16))
	if err != nil || len(body) > 3000 {
		t.Fatalf("%d bytes, %v", len(body), err)
	}
}

// fakeService is a push service: it decrypts every message with the
// subscriber's private key and answers with status.
type fakeService struct {
	t      *testing.T
	ua     *ecdh.PrivateKey
	auth   []byte
	key    *Key
	status int
	answer string

	mu   sync.Mutex
	got  []map[string]string
	hdrs []http.Header
}

func (f *fakeService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	plain, err := decrypt(body, f.ua, f.auth)
	if err != nil {
		f.t.Errorf("the push service could not decrypt the message: %v", err)
	}
	var p map[string]string
	if err := json.Unmarshal(plain, &p); err != nil {
		f.t.Errorf("payload %q: %v", plain, err)
	}
	f.mu.Lock()
	f.got = append(f.got, p)
	f.hdrs = append(f.hdrs, r.Header.Clone())
	status := f.status
	f.mu.Unlock()
	w.WriteHeader(status)
	_, _ = io.WriteString(w, f.answer)
}

// redirect sends every request to the test server, whatever its URL says,
// so a known push service's endpoint can be used.
type redirect struct {
	base http.RoundTripper
	to   *url.URL
}

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.to.Scheme, r.to.Host
	return r.base.RoundTrip(req)
}

func newService(t *testing.T, status int) (*fakeService, *Sender, Target) {
	t.Helper()
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeService{t: t, ua: ua, auth: auth, key: k, status: status}
	ts := httptest.NewTLSServer(f)
	t.Cleanup(ts.Close)
	to, _ := url.Parse(ts.URL)
	client := &http.Client{Transport: redirect{ts.Client().Transport, to}}
	s := &Sender{Key: k, Subject: "mailto:admin@example.com", Client: client,
		Wait: func(time.Duration) <-chan time.Time { c := make(chan time.Time, 1); c <- time.Time{}; return c }}
	return f, s, Target{Endpoint: "https://updates.push.services.mozilla.com/wpush/v2/secret-subscription-path", P256DH: ua.PublicKey().Bytes(), Auth: auth}
}

func TestSend(t *testing.T) {
	f, s, target := newService(t, http.StatusCreated)
	res := s.Send(context.Background(), target, Message{Title: "diskyard on nas: 1 new problem", Body: "Pool tank is degraded.",
		Tag: "alerts", URL: "#/alerts", Urgency: UrgencyHigh, Topic: "alerts", TTL: time.Hour})
	if !res.OK || res.Status != 201 || res.Error != "" {
		t.Fatalf("%+v", res)
	}
	if len(f.got) != 1 || f.got[0]["title"] != "diskyard on nas: 1 new problem" || f.got[0]["body"] != "Pool tank is degraded." || f.got[0]["url"] != "#/alerts" {
		t.Fatalf("%v", f.got)
	}
	h := f.hdrs[0]
	for k, want := range map[string]string{"Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream",
		"Ttl": "3600", "Urgency": "high", "Topic": "alerts"} {
		if h.Get(k) != want {
			t.Errorf("%s: %q, want %q", k, h.Get(k), want)
		}
	}
	tok, pub, _ := strings.Cut(strings.TrimPrefix(h.Get("Authorization"), "vapid t="), ", k=")
	claims := verifyToken(t, tok, mustDecode(t, pub))
	if claims["aud"] != "https://updates.push.services.mozilla.com" || claims["sub"] != "mailto:admin@example.com" {
		t.Errorf("claims %v", claims)
	}
	if exp := int64(claims["exp"].(float64)); exp > time.Now().Add(12*time.Hour+time.Minute).Unix() || exp < time.Now().Unix() {
		t.Errorf("exp %d", exp)
	}

	// Defaults: a day, normal, no topic.
	s.Send(context.Background(), target, Message{Title: "t"})
	if h := f.hdrs[1]; h.Get("Ttl") != "86400" || h.Get("Urgency") != "normal" || h.Get("Topic") != "" {
		t.Errorf("defaults %v", h)
	}
}

func TestSendGoneAndRefused(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusGone} {
		_, s, target := newService(t, code)
		res := s.Send(context.Background(), target, Message{Title: "t"})
		if res.OK || !res.Gone || res.Status != code {
			t.Errorf("%d: %+v", code, res)
		}
	}
	f, s, target := newService(t, http.StatusForbidden)
	f.answer = `{"reason":"BadJwtToken"}`
	res := s.Send(context.Background(), target, Message{Title: "t"})
	if res.OK || res.Gone || !strings.Contains(res.Error, "BadJwtToken") || !strings.Contains(res.Error, "updates.push.services.mozilla.com") {
		t.Errorf("%+v", res)
	}
	if strings.Contains(res.Error, "secret-subscription-path") {
		t.Errorf("error shows the endpoint: %s", res.Error)
	}
	// A 5xx is tried once more, then reported.
	f, s, target = newService(t, http.StatusServiceUnavailable)
	f.answer = "busy " + target.Endpoint
	res = s.Send(context.Background(), target, Message{Title: "t"})
	if res.OK || len(f.got) != 2 || strings.Contains(res.Error, "secret-subscription-path") {
		t.Errorf("%+v after %d attempts", res, len(f.got))
	}
	// An endpoint at an unknown host is never posted to.
	f, s, target = newService(t, http.StatusCreated)
	target.Endpoint = "https://192.0.2.10/push"
	if res := s.Send(context.Background(), target, Message{Title: "t"}); res.OK || len(f.got) != 0 {
		t.Errorf("unknown host: %+v", res)
	}
}
