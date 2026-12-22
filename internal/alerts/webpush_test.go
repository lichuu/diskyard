package alerts

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/store"
)

func b64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := decodeB64URL(s)
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return b
}

// RFC 8291 §5 / Appendix A worked example.
func TestEncryptWebPushRFC8291Vector(t *testing.T) {
	asPriv, err := ecdh.P256().NewPrivateKey(b64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	if got := base64.RawURLEncoding.EncodeToString(asPriv.PublicKey().Bytes()); got != "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8" {
		t.Fatalf("as public key mismatch: %s", got)
	}
	uaPub, err := decodeUAPublicKey("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	if err != nil {
		t.Fatal(err)
	}
	auth := b64(t, "BTBZMqHH6r4Tts7J_aSIgg")
	salt := b64(t, "DGv6ra1nlYgDCS1FRnbzlw")
	body, err := encryptWebPush([]byte("When I grow up, I want to be a watermelon"), uaPub, auth, asPriv, salt)
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if got := base64.RawURLEncoding.EncodeToString(body); got != want {
		t.Fatalf("aes128gcm body mismatch\n got %s\nwant %s", got, want)
	}
	// And our test decryptor round-trips it with the UA private key.
	uaPriv, err := ecdh.P256().NewPrivateKey(b64(t, "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := decryptWebPush(body, uaPriv, auth)
	if err != nil || string(plain) != "When I grow up, I want to be a watermelon" {
		t.Fatalf("decrypt: %q %v", plain, err)
	}
}

// decryptWebPush is the user-agent side of RFC 8291, used only to verify.
func decryptWebPush(body []byte, uaPriv *ecdh.PrivateKey, auth []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, errors.New("short body")
	}
	salt := body[:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	idlen := int(body[20])
	if len(body) < 21+idlen {
		return nil, errors.New("short header")
	}
	asPub, err := ecdh.P256().NewPublicKey(body[21 : 21+idlen])
	if err != nil {
		return nil, err
	}
	ct := body[21+idlen:]
	if uint32(len(ct)) > rs {
		return nil, errors.New("record larger than rs")
	}
	secret, err := uaPriv.ECDH(asPub)
	if err != nil {
		return nil, err
	}
	prkKey, _ := hkdf.Extract(sha256.New, secret, auth)
	ikm, _ := hkdf.Expand(sha256.New, prkKey, "WebPush: info\x00"+string(uaPriv.PublicKey().Bytes())+string(asPub.Bytes()), 32)
	prk, _ := hkdf.Extract(sha256.New, ikm, salt)
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, err
	}
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		return nil, errors.New("missing last-record delimiter")
	}
	return plain[:len(plain)-1], nil
}

type fakeUA struct {
	priv *ecdh.PrivateKey
	auth []byte
	sub  store.PushSubscription
}

func newFakeUA(t *testing.T, endpoint string) fakeUA {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return fakeUA{priv: priv, auth: auth, sub: store.PushSubscription{
		Actor:    "admin",
		Endpoint: endpoint,
		P256DH:   base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(auth),
	}}
}

type pushCapture struct {
	URL    string
	Header http.Header
	Body   []byte
}

// fakePushService answers requests in-process: status by endpoint path.
type fakePushService struct {
	mu     sync.Mutex
	reqs   []pushCapture
	status map[string]int
}

func (f *fakePushService) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, pushCapture{URL: r.URL.String(), Header: r.Header.Clone(), Body: b})
	code := http.StatusCreated
	if c, ok := f.status[r.URL.Path]; ok {
		code = c
	}
	f.mu.Unlock()
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
}

func newVAPID(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := vapidPublicKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

func TestSendWebPushVAPIDHeaderAndEncryptedPayload(t *testing.T) {
	priv, pub := newVAPID(t)
	ua := newFakeUA(t, "https://push.example.com:8443/wpush/v2/abc123")
	svc := &fakePushService{}
	client := &http.Client{Transport: svc}
	payload := []byte(`{"title":"diskyard","body":"Pool tank is DEGRADED"}`)

	if err := SendWebPush(context.Background(), client, ua.sub, pub, priv, "mailto:ops@example.com", payload); err != nil {
		t.Fatalf("send: %v", err)
	}
	if len(svc.reqs) != 1 {
		t.Fatalf("want 1 request, got %d", len(svc.reqs))
	}
	req := svc.reqs[0]
	if req.URL != ua.sub.Endpoint {
		t.Fatalf("posted to %s", req.URL)
	}
	for k, v := range map[string]string{"Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream", "TTL": "86400", "Urgency": "high"} {
		if got := req.Header.Get(k); got != v {
			t.Fatalf("header %s = %q, want %q", k, got, v)
		}
	}

	// Authorization: vapid t=<jwt>, k=<public key>
	authz := req.Header.Get("Authorization")
	if !strings.HasPrefix(authz, "vapid t=") {
		t.Fatalf("authorization %q", authz)
	}
	tPart, kPart, ok := strings.Cut(strings.TrimPrefix(authz, "vapid t="), ", k=")
	if !ok || kPart != pub {
		t.Fatalf("authorization k mismatch: %q", authz)
	}
	parts := strings.Split(tPart, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt has %d parts", len(parts))
	}
	var hdr map[string]string
	_ = json.Unmarshal(b64(t, parts[0]), &hdr)
	if hdr["alg"] != "ES256" || hdr["typ"] != "JWT" {
		t.Fatalf("jwt header %v", hdr)
	}
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(b64(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != "https://push.example.com:8443" || claims.Sub != "mailto:ops@example.com" {
		t.Fatalf("claims %+v", claims)
	}
	now := time.Now().Unix()
	if claims.Exp <= now || claims.Exp > now+24*3600 {
		t.Fatalf("exp %d must be within 24h of now %d", claims.Exp, now)
	}
	sig := b64(t, parts[2])
	if len(sig) != 64 {
		t.Fatalf("ES256 signature must be 64 bytes, got %d", len(sig))
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&priv.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("VAPID JWT signature does not verify")
	}

	// Body is aes128gcm and decrypts with the browser's private key.
	plain, err := decryptWebPush(req.Body, ua.priv, ua.auth)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(plain, payload) {
		t.Fatalf("payload mismatch: %q", plain)
	}
	if bytes.Contains(req.Body, payload) {
		t.Fatal("payload sent in clear")
	}
}

func TestSendWebPushStatusHandling(t *testing.T) {
	priv, pub := newVAPID(t)
	svc := &fakePushService{status: map[string]int{"/gone": 410, "/missing": 404, "/boom": 500, "/redirect": 302}}
	client := &http.Client{Transport: svc}
	for path, wantGone := range map[string]bool{"/gone": true, "/missing": true, "/boom": false, "/redirect": false} {
		ua := newFakeUA(t, "https://push.example.com"+path)
		err := SendWebPush(context.Background(), client, ua.sub, pub, priv, "", []byte("x"))
		if err == nil {
			t.Fatalf("%s: expected error", path)
		}
		if errors.Is(err, ErrPushSubscriptionGone) != wantGone {
			t.Fatalf("%s: gone=%v err=%v", path, !wantGone, err)
		}
	}
}

func TestSendWebPushRejectsBadInput(t *testing.T) {
	priv, pub := newVAPID(t)
	_, otherPub := newVAPID(t)
	client := &http.Client{Transport: &fakePushService{}}
	ua := newFakeUA(t, "https://push.example.com/x")
	if err := SendWebPush(context.Background(), client, ua.sub, otherPub, priv, "", []byte("x")); err == nil {
		t.Fatal("mismatched VAPID public key accepted")
	}
	if err := SendWebPush(context.Background(), client, ua.sub, pub, priv, "javascript:alert(1)", []byte("x")); err == nil {
		t.Fatal("bad subject accepted")
	}
	if err := SendWebPush(context.Background(), client, ua.sub, pub, priv, "", make([]byte, MaxWebPushPayload+1)); err == nil {
		t.Fatal("oversized payload accepted")
	}
	if err := SendWebPush(context.Background(), client, ua.sub, pub, priv, "", make([]byte, MaxWebPushPayload)); err != nil {
		t.Fatalf("max payload rejected: %v", err)
	}
	bad := ua.sub
	bad.Endpoint = "https://127.0.0.1/x"
	if err := SendWebPush(context.Background(), client, bad, pub, priv, "", []byte("x")); err == nil {
		t.Fatal("loopback endpoint accepted")
	}
}

func TestValidatePushSubscription(t *testing.T) {
	ua := newFakeUA(t, "https://fcm.googleapis.com/fcm/send/abc")
	if err := ValidatePushSubscription(ua.sub.Endpoint, ua.sub.P256DH, ua.sub.Auth); err != nil {
		t.Fatalf("valid subscription rejected: %v", err)
	}
	// Padded base64url is accepted too.
	if err := ValidatePushSubscription(ua.sub.Endpoint, ua.sub.P256DH+"=", ua.sub.Auth+"=="); err != nil {
		t.Fatalf("padded keys rejected: %v", err)
	}
	for _, ep := range []string{
		"", "http://push.example.com/x", "https://localhost/x", "https://foo.localhost/x",
		"https://127.0.0.1/x", "https://10.1.2.3/x", "https://192.168.1.10/x", "https://[::1]/x",
		"https://169.254.169.254/latest", "https://100.100.1.1/x", "https://user:pw@push.example.com/x",
		"https://push.example.com/x y", "https://push.example.com/\nx", "file:///etc/passwd",
		"https://push.example.com/" + strings.Repeat("a", 2100),
	} {
		if err := ValidatePushSubscription(ep, ua.sub.P256DH, ua.sub.Auth); err == nil {
			t.Fatalf("endpoint %q accepted", ep)
		}
	}
	offCurve := make([]byte, 65)
	offCurve[0] = 4
	offCurve[64] = 1
	for _, k := range []string{"", "AAAA", base64.RawURLEncoding.EncodeToString(offCurve), base64.RawURLEncoding.EncodeToString(ua.priv.PublicKey().Bytes()[1:])} {
		if err := ValidatePushSubscription(ua.sub.Endpoint, k, ua.sub.Auth); err == nil {
			t.Fatalf("p256dh %q accepted", k)
		}
	}
	for _, a := range []string{"", "AAAA", base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "!!!!"} {
		if err := ValidatePushSubscription(ua.sub.Endpoint, ua.sub.P256DH, a); err == nil {
			t.Fatalf("auth %q accepted", a)
		}
	}
}

func TestDefaultPushClientRefusesInternalAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	resp, err := defaultPushClient().Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("push client connected to a loopback address")
	}
	if !strings.Contains(err.Error(), "non-public") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func openPushStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestPushToSubscribersPrunesStaleSubscriptions(t *testing.T) {
	dir := t.TempDir()
	st := openPushStore(t, dir)
	ctx := context.Background()

	keys, err := st.EnsureVAPIDKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	again, err := st.EnsureVAPIDKeys(ctx)
	if err != nil || again.PublicKey != keys.PublicKey {
		t.Fatalf("VAPID key not stable: %v", err)
	}
	if raw := b64(t, keys.PublicKey); len(raw) != 65 || raw[0] != 4 {
		t.Fatalf("public key is not an uncompressed P-256 point: %d bytes", len(raw))
	}

	live := newFakeUA(t, "https://push.example.com/live")
	gone := newFakeUA(t, "https://push.example.com/gone")
	missing := newFakeUA(t, "https://push.example.com/missing")
	other := newFakeUA(t, "https://push.example.com/other")
	other.sub.Actor = "oidc:bob"
	for _, ua := range []fakeUA{live, gone, missing, other} {
		if _, err := st.SavePushSubscription(ctx, ua.sub); err != nil {
			t.Fatal(err)
		}
	}

	svc := &fakePushService{status: map[string]int{"/gone": http.StatusGone, "/missing": http.StatusNotFound}}
	client := &http.Client{Transport: svc}

	// Actor-scoped fan-out only reaches that actor.
	rep, err := PushToSubscribers(ctx, st, client, "oidc:bob", "", []byte("hi bob"))
	if err != nil || rep.Sent != 1 || rep.Pruned != 0 {
		t.Fatalf("bob fan-out: %+v %v", rep, err)
	}

	rep, err = PushToSubscribers(ctx, st, client, "", "", []byte("pool degraded"))
	if err != nil {
		t.Fatalf("fan-out: %v", err)
	}
	if rep.Sent != 2 || rep.Pruned != 2 || rep.Failed != 0 {
		t.Fatalf("report %+v", rep)
	}
	left, err := st.ListPushSubscriptions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0].Endpoint == gone.sub.Endpoint || left[1].Endpoint == missing.sub.Endpoint {
		t.Fatalf("stale subscriptions not pruned: %+v", left)
	}
	// Each delivered body decrypts for its own browser only.
	for _, r := range svc.reqs {
		if strings.HasSuffix(r.URL, "/live") {
			if p, err := decryptWebPush(r.Body, live.priv, live.auth); err != nil || string(p) != "pool degraded" && string(p) != "hi bob" {
				t.Fatalf("live payload %q %v", p, err)
			}
			if _, err := decryptWebPush(r.Body, other.priv, other.auth); err == nil {
				t.Fatal("payload decrypted with another browser's key")
			}
		}
	}

	// A failing push service is reported, not pruned.
	svc.status["/live"] = http.StatusInternalServerError
	rep, err = PushToSubscribers(ctx, st, client, "admin", "", []byte("x"))
	if err == nil || rep.Failed != 1 || rep.Pruned != 0 {
		t.Fatalf("server error handling: %+v %v", rep, err)
	}

	// VAPID keys survive a restart (encrypted in secrets, not regenerated).
	st.Close()
	st2 := openPushStore(t, dir)
	defer st2.Close()
	reopened, err := st2.EnsureVAPIDKeys(ctx)
	if err != nil || reopened.PublicKey != keys.PublicKey {
		t.Fatalf("VAPID key changed across restart: %v", err)
	}
	if subs, _ := st2.ListPushSubscriptions(ctx, ""); len(subs) != 2 {
		t.Fatalf("subscriptions lost across restart: %d", len(subs))
	}
}

func TestPushSubscriptionStoreOwnership(t *testing.T) {
	st := openPushStore(t, t.TempDir())
	defer st.Close()
	ctx := context.Background()
	ua := newFakeUA(t, "https://push.example.com/dev1")
	first, err := st.SavePushSubscription(ctx, ua.sub)
	if err != nil || first.ID == "" || first.CreatedAt == "" {
		t.Fatalf("save: %+v %v", first, err)
	}
	// Re-subscribing the same browser as another user moves it, keeping one row.
	ua.sub.Actor = "oidc:carol"
	second, err := st.SavePushSubscription(ctx, ua.sub)
	if err != nil || second.ID != first.ID || second.Actor != "oidc:carol" {
		t.Fatalf("upsert: %+v %v", second, err)
	}
	if ok, _ := st.DeletePushSubscription(ctx, ua.sub.Endpoint, "admin"); ok {
		t.Fatal("another actor deleted carol's subscription")
	}
	if ok, _ := st.DeletePushSubscription(ctx, ua.sub.Endpoint, "oidc:carol"); !ok {
		t.Fatal("owner could not delete subscription")
	}
	if _, err := st.SavePushSubscription(ctx, store.PushSubscription{Endpoint: "https://x"}); err == nil {
		t.Fatal("incomplete subscription saved")
	}
	// No secret box means no VAPID keys rather than a plaintext key.
	mem, err := store.Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if _, err := mem.EnsureVAPIDKeys(ctx); err == nil {
		t.Fatal("VAPID keys generated without a secret box")
	}
}

func TestEncodeWebPushMessageTruncates(t *testing.T) {
	// JSON expands each ampersand to six bytes. A shorter body still fits.
	escaped, err := EncodeWebPushMessage(WebPushMessage{Title: "diskyard", Body: strings.Repeat("&", 1000)})
	var decoded WebPushMessage
	if err != nil || len(escaped) > MaxWebPushPayload || json.Unmarshal(escaped, &decoded) != nil ||
		!strings.HasPrefix(decoded.Body, "&") || !strings.HasSuffix(decoded.Body, "…") {
		t.Errorf("escaped message did not truncate correctly: %d bytes, %v", len(escaped), err)
	}
	b, err := EncodeWebPushMessage(WebPushMessage{Title: "diskyard", Body: strings.Repeat("é\"", 3000)})
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > MaxWebPushPayload {
		t.Fatalf("payload %d > %d", len(b), MaxWebPushPayload)
	}
	var m WebPushMessage
	if err := json.Unmarshal(b, &m); err != nil || !strings.HasSuffix(m.Body, "…") {
		t.Fatalf("truncated message invalid: %v", err)
	}
	small, _ := EncodeWebPushMessage(WebPushMessage{Title: "t", Body: "short"})
	if !bytes.Contains(small, []byte(`"body":"short"`)) {
		t.Fatalf("short message altered: %s", small)
	}
}
