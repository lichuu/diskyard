package web_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

func ssoUsers(t *testing.T, h http.Handler, admin *http.Cookie) map[string]domain.SSOUser {
	t.Helper()
	rec := doJSON(h, http.MethodGet, "/api/v1/sso-users", nil, admin, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var out struct{ Users []domain.SSOUser }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]domain.SSOUser{}
	for _, u := range out.Users {
		byName[u.Name] = u
	}
	return byName
}

func ssoAct(h http.Handler, c *http.Cookie, id int64, verb string) int {
	return doJSON(h, http.MethodPost, fmt.Sprintf("/api/v1/sso-users/%d/%s", id, verb), nil, c, "").Code
}

func TestSSOUserCanBeSignedOutBlockedAndUnblocked(t *testing.T) {
	ctx := context.Background()
	srv, idp, admin := oidcServer(t, func(o *domain.OIDCConfig) {
		o.AdminGroups = []string{"admin"}
		o.ViewerGroups = []string{"family"}
	})
	h := srv.Handler()
	kid := map[string]any{"sub": "u-kid", "email": "Kid@example.com", "email_verified": true, "groups": []string{"family"}}
	_, kidCookie := oidcSignIn(t, h, idp, kid)
	u := ssoUsers(t, h, admin)["kid@example.com"]
	if u.Role != "viewer" || u.Sessions != 1 || u.Blocked {
		t.Fatalf("listed as %+v", u)
	}

	// Signing out ends the session but lets them back in.
	if code := ssoAct(h, admin, u.ID, "sign-out"); code != http.StatusOK {
		t.Fatalf("sign-out: %d", code)
	}
	if role, _ := sessionRole(t, h, kidCookie); role != "" {
		t.Fatalf("still signed in as %q", role)
	}
	_, kidCookie = oidcSignIn(t, h, idp, kid)
	if role, _ := sessionRole(t, h, kidCookie); role != "viewer" {
		t.Fatalf("after signing in again: %q", role)
	}

	// Blocking ends sessions, assistants, pending codes and alerts.
	ping := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}
	tokens, _, err := srv.Auth.ConnectAssistant(ctx, "client", "assistant", "kid@example.com", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Store.SavePushSubscription(ctx, store.PushSubscription{Actor: "kid@example.com", Endpoint: "https://push.example.com/1", P256DH: "k", Auth: "a"}); err != nil {
		t.Fatal(err)
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/mcp", ping, nil, tokens.AccessToken); r.Code != http.StatusOK {
		t.Fatalf("assistant before the block: %d", r.Code)
	}
	if code := ssoAct(h, admin, u.ID, "block"); code != http.StatusOK {
		t.Fatalf("block: %d", code)
	}
	if role, _ := sessionRole(t, h, kidCookie); role != "" {
		t.Fatalf("blocked but signed in as %q", role)
	}
	if r := doJSON(h, http.MethodPost, "/api/v1/mcp", ping, nil, tokens.AccessToken); r.Code != http.StatusUnauthorized {
		t.Fatalf("assistant after the block: %d", r.Code)
	}
	if subs, _ := srv.Store.ListPushSubscriptions(ctx, "kid@example.com"); len(subs) != 0 {
		t.Fatalf("still gets alerts: %+v", subs)
	}

	// Neither a new email nor a second provider account gets around it.
	for name, claims := range map[string]map[string]any{
		"same account":     kid,
		"changed email":    {"sub": "u-kid", "email": "new@example.com", "email_verified": true, "groups": []string{"admin"}},
		"same email again": {"sub": "u-kid-2", "email": "kid@example.com", "email_verified": true, "groups": []string{"family"}},
	} {
		if rec, c := oidcSignIn(t, h, idp, claims); c != nil || rec.Code != http.StatusForbidden {
			t.Fatalf("%s: callback %d, session %v", name, rec.Code, c != nil)
		}
	}
	// A session that slipped in around the block is refused too.
	tok, err := srv.Auth.IssueSession(ctx, "kid@example.com", "viewer", "oidc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Auth.AuthenticateCookie(ctx, tok); err == nil {
		t.Fatal("a blocked person's session was accepted")
	}

	if code := ssoAct(h, admin, u.ID, "unblock"); code != http.StatusOK {
		t.Fatalf("unblock: %d", code)
	}
	if _, c := oidcSignIn(t, h, idp, kid); c == nil {
		t.Fatal("unblocked but still refused")
	}
	if got := ssoUsers(t, h, admin); len(got) != 1 || got["kid@example.com"].ID != u.ID {
		t.Fatalf("one person, listed as %+v", got)
	}
	if code := ssoAct(h, admin, 999, "block"); code != http.StatusNotFound {
		t.Fatalf("unknown person: %d", code)
	}
}

func TestSSOUserActionsAreForAdminsAndNotOnYourself(t *testing.T) {
	srv, idp, admin := oidcServer(t, func(o *domain.OIDCConfig) {
		o.AdminSubjects = []string{"u-boss"}
		o.ViewerSubjects = []string{"u-kid"}
	})
	h := srv.Handler()
	_, boss := oidcSignIn(t, h, idp, map[string]any{"sub": "u-boss"})
	_, boss2 := oidcSignIn(t, h, idp, map[string]any{"sub": "u-boss"})
	_, kid := oidcSignIn(t, h, idp, map[string]any{"sub": "u-kid"})
	users := ssoUsers(t, h, admin)
	me := users["sub:u-boss"]

	if code := ssoAct(h, kid, me.ID, "block"); code != http.StatusForbidden {
		t.Fatalf("a viewer blocking: %d", code)
	}
	if r := doJSON(h, http.MethodGet, "/api/v1/sso-users", nil, kid, ""); r.Code != http.StatusForbidden {
		t.Fatalf("a viewer listing: %d", r.Code)
	}
	if code := ssoAct(h, boss, me.ID, "block"); code != http.StatusConflict {
		t.Fatalf("blocking yourself: %d", code)
	}
	if code := ssoAct(h, boss, me.ID, "sign-out"); code != http.StatusOK {
		t.Fatalf("signing yourself out elsewhere: %d", code)
	}
	if role, _ := sessionRole(t, h, boss); role != "admin" {
		t.Fatal("the browser in use was signed out")
	}
	if role, _ := sessionRole(t, h, boss2); role != "" {
		t.Fatal("the other browser stayed signed in")
	}
}

func TestSSOUserChangedEmailKeepsOneEntryAndEndsTheOldSessions(t *testing.T) {
	srv, idp, admin := oidcServer(t, func(o *domain.OIDCConfig) { o.ViewerSubjects = []string{"u-kid"} })
	h := srv.Handler()
	_, old := oidcSignIn(t, h, idp, map[string]any{"sub": "u-kid", "email": "old@example.com", "email_verified": true})
	oidcSignIn(t, h, idp, map[string]any{"sub": "u-kid", "email": "new@example.com", "email_verified": true})
	got := ssoUsers(t, h, admin)
	if len(got) != 1 || got["new@example.com"].Sessions != 1 {
		t.Fatalf("listed as %+v", got)
	}
	if role, _ := sessionRole(t, h, old); role != "" {
		t.Fatal("a session under the old name is out of the administrator's reach")
	}
}
