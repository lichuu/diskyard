package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

func newTestServer(t *testing.T, secureCookies bool) (*web.Server, *auth.Manager) {
	t.Helper()
	return newTestServerIn(t, t.TempDir(), secureCookies)
}

// newTestServerIn keeps its database in dir, as db.sqlite.
func newTestServerIn(t *testing.T, dir string, secureCookies bool) (*web.Server, *auth.Manager) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	host := driver.NewMock()
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	if err := jobEng.Start(context.Background()); err != nil {
		t.Fatalf("start jobs: %v", err)
	}
	t.Cleanup(jobEng.Stop)

	alertEng := alerts.NewEngine(st, host, ev.Publish)
	metricsCol := metrics.NewCollector(st, host, true)
	srv := web.NewServer(st, host, authMgr, jobEng, alertEng, metricsCol, ev, "2.0.0-test", "mock", secureCookies)
	return srv, authMgr
}

func postLogin(h http.Handler, remoteAddr, password string, xffHeaders ...string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteAddr
	for _, xff := range xffHeaders {
		req.Header.Add("X-Forwarded-For", xff)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSpoofedXForwardedForCannotBypassLoginRateLimit(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	if err := authMgr.SetAdminPassword(context.Background(), "correct-admin-pass"); err != nil {
		t.Fatalf("set admin password: %v", err)
	}
	h := srv.Handler()

	// By default TrustedProxies is empty, so X-Forwarded-For MUST be ignored.
	const attackerPeer = "203.0.113.50:44444"
	for i := 1; i <= 5; i++ {
		rec := postLogin(h, attackerPeer, "wrong-password", fmt.Sprintf("198.51.100.%d", i))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d %s", i, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "too many failed login attempts") {
			t.Fatalf("attempt %d rate-limited prematurely: %s", i, rec.Body.String())
		}
	}

	// 6th attempt from same peer with yet another spoofed X-Forwarded-For MUST be rate-limited,
	// even when supplying the correct password.
	blocked := postLogin(h, attackerPeer, "correct-admin-pass", "198.51.100.250")
	if blocked.Code != http.StatusUnauthorized || !strings.Contains(blocked.Body.String(), "too many failed login attempts") {
		t.Fatalf("spoofed XFF bypassed rate limiter: status=%d body=%s", blocked.Code, blocked.Body.String())
	}

	// A different real peer IP is unaffected and can log in.
	other := postLogin(h, "203.0.113.99:55555", "correct-admin-pass")
	if other.Code != http.StatusOK {
		t.Fatalf("expected distinct peer IP to succeed, got %d %s", other.Code, other.Body.String())
	}
}

func TestTrustedProxyXForwardedForHonoredAndRightToLeftHardened(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	srv.TrustedProxies = []netip.Prefix{
		netip.MustParsePrefix("127.0.0.1/32"),
		netip.MustParsePrefix("10.0.0.0/8"),
	}
	if err := authMgr.SetAdminPassword(context.Background(), "correct-admin-pass"); err != nil {
		t.Fatalf("set admin password: %v", err)
	}
	h := srv.Handler()

	// 1. Trusted proxy forwarding client A: 5 failures rate-limit client A, not client B.
	for i := 1; i <= 5; i++ {
		rec := postLogin(h, "127.0.0.1:12345", "wrong-password", "198.51.100.10")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("client A attempt %d: expected 401, got %d", i, rec.Code)
		}
	}
	blockedA := postLogin(h, "127.0.0.1:12345", "correct-admin-pass", "198.51.100.10")
	if !strings.Contains(blockedA.Body.String(), "too many failed login attempts") {
		t.Fatalf("expected client A behind trusted proxy to be rate-limited, got %d %s", blockedA.Code, blockedA.Body.String())
	}

	// Client B behind the same trusted proxy (including IPv4-mapped IPv6 loopback) still succeeds.
	okB := postLogin(h, "[::ffff:127.0.0.1]:54321", "correct-admin-pass", "198.51.100.20")
	if okB.Code != http.StatusOK {
		t.Fatalf("expected client B behind trusted proxy to succeed, got %d %s", okB.Code, okB.Body.String())
	}

	// 2. Attacker behind chained trusted proxies prepends a spoofed IP on every request.
	// Right-to-left parsing skips trusted 10.0.0.5 and attributes all attempts to 198.51.100.30.
	for i := 1; i <= 5; i++ {
		xff := fmt.Sprintf("1.2.3.%d, 198.51.100.30, 10.0.0.5", i)
		rec := postLogin(h, "127.0.0.1:12345", "wrong-password", xff)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("chained attempt %d: expected 401, got %d", i, rec.Code)
		}
	}
	blockedC := postLogin(h, "127.0.0.1:12345", "correct-admin-pass", "9.9.9.9, 198.51.100.30, 10.0.0.5")
	if !strings.Contains(blockedC.Body.String(), "too many failed login attempts") {
		t.Fatalf("prepended spoofed XFF behind trusted proxy bypassed rate limit: %d %s", blockedC.Code, blockedC.Body.String())
	}

	// 3. Untrusted peer STILL cannot spoof XFF even when TrustedProxies is configured.
	for i := 1; i <= 5; i++ {
		postLogin(h, "203.0.113.77:33333", "wrong-password", fmt.Sprintf("198.51.100.%d", 100+i))
	}
	blockedUntrusted := postLogin(h, "203.0.113.77:33333", "correct-admin-pass", "198.51.100.200")
	if !strings.Contains(blockedUntrusted.Body.String(), "too many failed login attempts") {
		t.Fatalf("untrusted peer bypassed rate limit when TrustedProxies configured: %d %s", blockedUntrusted.Code, blockedUntrusted.Body.String())
	}
}

func TestSecurityHeadersCSPAndHSTS(t *testing.T) {
	const wantCSP = "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

	t.Run("http_without_hsts", func(t *testing.T) {
		srv, _ := newTestServer(t, false)
		rec := doJSON(srv.Handler(), http.MethodGet, "/api/v1/session", nil, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET session: %d", rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
			t.Errorf("CSP mismatch:\ngot:  %q\nwant: %q", got, wantCSP)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("X-Frame-Options = %q, want DENY", got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
			t.Errorf("Referrer-Policy = %q, want same-origin", got)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Errorf("expected no HSTS header when SecureCookies=false, got %q", got)
		}
	})

	t.Run("secure_cookies_over_plain_http_without_hsts", func(t *testing.T) {
		// Behind a TLS-terminating proxy the server sees plain HTTP: the
		// cookie is still Secure, but HSTS is the proxy's to send.
		srv, _ := newTestServer(t, true)
		rec := doJSON(srv.Handler(), http.MethodPost, "/api/v1/auth/setup", setupBody(t, srv), nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("setup: %d %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Errorf("HSTS over plain HTTP = %q, want none", got)
		}
		cookies := rec.Result().Cookies()
		if len(cookies) == 0 || !cookies[0].Secure || !cookies[0].HttpOnly {
			t.Fatalf("expected Secure HttpOnly session cookie, got %+v", cookies)
		}
	})

	t.Run("https_emits_hsts", func(t *testing.T) {
		srv, _ := newTestServer(t, true)
		req := httptest.NewRequest(http.MethodGet, "https://nas.example/api/v1/session", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000" {
			t.Errorf("HSTS over TLS = %q, want max-age=31536000", got)
		}
	})
}

func TestAPIMaxBodySizeMiddleware(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()

	// Oversized payload with known Content-Length (> 256 KiB) rejected immediately with 413.
	oversized := `{"password":"` + strings.Repeat("a", (256<<10)+1024) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", strings.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized Content-Length, got %d %s", rec.Code, rec.Body.String())
	}

	// Oversized chunked payload (ContentLength == -1) is also rejected with 413.
	chunkedReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", io.NopCloser(strings.NewReader(oversized)))
	chunkedReq.ContentLength = -1
	chunkedReq.Header.Set("Content-Type", "application/json")
	chunkedRec := httptest.NewRecorder()
	h.ServeHTTP(chunkedRec, chunkedReq)
	if chunkedRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized chunked body, got %d %s", chunkedRec.Code, chunkedRec.Body.String())
	}

	// Normal-sized chunked payload succeeds.
	code, err := srv.Auth.NewSetupCode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	okReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup", io.NopCloser(strings.NewReader(`{"setupCode":"`+code+`","password":"admin-password-123"}`)))
	okReq.ContentLength = -1
	okReq.Header.Set("Content-Type", "application/json")
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for normal chunked body, got %d %s", okRec.Code, okRec.Body.String())
	}
}

func TestCSRFHardeningAndBearerFallbackBlocked(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()

	setup := doJSON(h, http.MethodPost, "/api/v1/auth/setup", setupBody(t, srv), nil, "")
	if setup.Code != http.StatusOK {
		t.Fatalf("setup: %d", setup.Code)
	}
	cookie := setup.Result().Cookies()[0]

	// 1. Sec-Fetch-Site: cross-site and same-site blocked.
	for _, sfs := range []string{"cross-site", "same-site"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/apply", strings.NewReader("{}"))
		req.Header.Set("Sec-Fetch-Site", sfs)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Sec-Fetch-Site=%q: expected 403, got %d", sfs, rec.Code)
		}
	}

	// 2. Cross-origin Origin header (even without Sec-Fetch-Site) and Origin: null blocked.
	for _, origin := range []string{"https://evil.example", "null"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/apply", strings.NewReader("{}"))
		req.Host = "nas.local:8480"
		req.Header.Set("Origin", origin)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Origin=%q: expected 403, got %d", origin, rec.Code)
		}
	}

	// 3. Same-origin Origin header is allowed.
	sameOriginReq := httptest.NewRequest(http.MethodPost, "/api/v1/shares/apply", strings.NewReader("{}"))
	sameOriginReq.Host = "nas.local:8480"
	sameOriginReq.Header.Set("Origin", "http://nas.local:8480")
	sameOriginReq.Header.Set("Sec-Fetch-Site", "same-origin")
	sameOriginReq.AddCookie(cookie)
	sameOriginRec := httptest.NewRecorder()
	h.ServeHTTP(sameOriginRec, sameOriginReq)
	if sameOriginRec.Code != http.StatusOK {
		t.Fatalf("expected same-origin mutation to succeed, got %d %s", sameOriginRec.Code, sameOriginRec.Body.String())
	}

	// 4. Dummy Authorization: Bearer header + valid session cookie MUST NOT fall back to cookie auth.
	bypassReq := httptest.NewRequest(http.MethodPost, "/api/v1/shares/apply", strings.NewReader("{}"))
	bypassReq.Header.Set("Authorization", "Bearer bogus-token")
	bypassReq.Header.Set("Sec-Fetch-Site", "cross-site")
	bypassReq.AddCookie(cookie)
	bypassRec := httptest.NewRecorder()
	h.ServeHTTP(bypassRec, bypassReq)
	if bypassRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when invalid Bearer header supplied with cookie, got %d %s", bypassRec.Code, bypassRec.Body.String())
	}

	// 5. Valid Bearer API key succeeds even with cross-site headers (API clients are immune to CSRF).
	_, adminTok, err := authMgr.CreateAPIKey(context.Background(), "ci", []string{"admin"})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}
	bearerReq := httptest.NewRequest(http.MethodPost, "/api/v1/shares/apply", strings.NewReader("{}"))
	bearerReq.Header.Set("Authorization", "Bearer "+adminTok)
	bearerReq.Header.Set("Sec-Fetch-Site", "cross-site")
	bearerRec := httptest.NewRecorder()
	h.ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != http.StatusOK {
		t.Fatalf("expected valid Bearer token to succeed, got %d %s", bearerRec.Code, bearerRec.Body.String())
	}
}
