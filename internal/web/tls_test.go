package web

import (
	"net/http"
	"testing"
)

// Serving HTTPS itself (tls_cert and tls_key): cookies are Secure even with
// secure_cookies off, and every answer carries Strict-Transport-Security.
// Without it, both stay as the config says, as behind a reverse proxy.
func TestTLSMakesCookiesSecureAndSendsHSTS(t *testing.T) {
	for _, tc := range []struct {
		tls, secure, wantSecure bool
	}{
		{tls: true, secure: false, wantSecure: true},
		{tls: true, secure: true, wantSecure: true},
		{tls: false, secure: true, wantSecure: true},
		{tls: false, secure: false, wantSecure: false},
	} {
		f := newFixture(t, tc.secure)
		f.srv.TLS = tc.tls
		f.h = f.srv.Handler()
		w := f.do("POST", "/api/login", `{"password":"`+testPassword+`"}`, "")
		if w.Code != http.StatusNoContent {
			t.Fatalf("login %d", w.Code)
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Secure != tc.wantSecure {
			t.Fatalf("tls=%v secure_cookies=%v: cookie %+v", tc.tls, tc.secure, cookies)
		}
		for _, path := range []string{"/", "/api/session", "/.well-known/oauth-authorization-server"} {
			got := f.do("GET", path, "", "").Header().Get("Strict-Transport-Security")
			if tc.tls && got != "max-age=31536000" {
				t.Errorf("tls on, %s: Strict-Transport-Security %q", path, got)
			}
			if !tc.tls && got != "" {
				t.Errorf("tls off, %s: Strict-Transport-Security %q", path, got)
			}
		}
	}
}
