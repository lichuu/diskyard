package oidc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

var ctx = context.Background()

// provider serves a discovery document built by doc for the issuer at
// <server>/idp.
func provider(t *testing.T, doc func(issuer string) string) (*Provider, *httptest.Server) {
	t.Helper()
	var issuer string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/idp/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, doc(issuer))
	}))
	t.Cleanup(ts.Close)
	issuer = ts.URL + "/idp"
	return New(Config{Issuer: issuer, ClientID: "c", RedirectURL: "https://x/api/oidc/callback"}), ts
}

func goodDoc(issuer string) string {
	return fmt.Sprintf(`{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q}`,
		issuer, issuer+"/authorize", issuer+"/token", issuer+"/jwks")
}

func TestDiscovery(t *testing.T) {
	p, _ := provider(t, goodDoc)
	u, err := p.AuthURL(ctx, "s", "n", "v")
	if err != nil || !strings.Contains(u, "/idp/authorize?") || !strings.Contains(u, "code_challenge="+Challenge("v")) {
		t.Fatalf("%s %v", u, err)
	}
}

func TestDiscoveryIssuerMustMatch(t *testing.T) {
	p, _ := provider(t, func(issuer string) string { return goodDoc(issuer + "/other") })
	if _, err := p.AuthURL(ctx, "s", "n", "v"); err == nil || !strings.Contains(err.Error(), "says its issuer is") {
		t.Fatalf("got %v", err)
	}
}

func TestDiscoveryRefusesPlainHTTPEndpoints(t *testing.T) {
	p, _ := provider(t, func(issuer string) string {
		return strings.Replace(goodDoc(issuer), issuer+"/token", "http://token.example.com/token", 1)
	})
	if _, err := p.AuthURL(ctx, "s", "n", "v"); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Fatalf("got %v", err)
	}
}

func TestDiscoveryFailureIsNotCached(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	p, _ := provider(t, func(issuer string) string {
		if fail.Load() {
			return "not json"
		}
		return goodDoc(issuer)
	})
	if _, err := p.AuthURL(ctx, "s", "n", "v"); err == nil {
		t.Fatal("want error")
	}
	fail.Store(false)
	if _, err := p.AuthURL(ctx, "s", "n", "v"); err != nil {
		t.Fatalf("second attempt: %v", err)
	}
}

func TestOversizedReplyRefused(t *testing.T) {
	p, _ := provider(t, func(issuer string) string { return goodDoc(issuer) + strings.Repeat(" ", maxBody) })
	if _, err := p.AuthURL(ctx, "s", "n", "v"); err == nil || !strings.Contains(err.Error(), "larger than 1 MiB") {
		t.Fatalf("got %v", err)
	}
}

func TestRedirectToAnotherHostRefused(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed a redirect to another host")
	}))
	defer elsewhere.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Same IP, different port: a different host as far as URLs go.
		http.Redirect(w, r, elsewhere.URL+"/idp/.well-known/openid-configuration", http.StatusFound)
	}))
	defer ts.Close()
	p := New(Config{Issuer: ts.URL + "/idp", ClientID: "c"})
	if _, err := p.AuthURL(ctx, "s", "n", "v"); err == nil || !strings.Contains(err.Error(), "refusing to follow a redirect") {
		t.Fatalf("got %v", err)
	}
}

func TestAuthorize(t *testing.T) {
	a := Allow{Subjects: []string{"s1"}, Emails: []string{"Boss@Example.com"}, Groups: []string{"admins"}}
	tests := []struct {
		name string
		c    Claims
		want bool
	}{
		{"subject", Claims{Subject: "s1"}, true},
		{"verified email any case", Claims{Subject: "x", Email: "boss@example.COM", EmailVerified: true}, true},
		{"unverified email", Claims{Subject: "x", Email: "boss@example.com"}, false},
		{"group", Claims{Subject: "x", Groups: []string{"users", "admins"}}, true},
		{"group is case-sensitive", Claims{Subject: "x", Groups: []string{"Admins"}}, false},
		{"nothing", Claims{Subject: "x"}, false},
		{"empty email never matches", Claims{Subject: "x", EmailVerified: true}, false},
	}
	for _, tt := range tests {
		if got := a.Authorize(&tt.c); got != tt.want {
			t.Errorf("%s: got %v", tt.name, got)
		}
	}
}
