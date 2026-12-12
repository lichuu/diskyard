package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"diskyard/internal/auth"
)

func TestMemberUserLinkingAndSelfService(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()
	ctx := context.Background()

	// 1. OpenAPI 3.1 schema advertises all 4 member & link endpoints.
	specBytes, err := srv.OpenAPIJSON()
	if err != nil {
		t.Fatalf("OpenAPIJSON: %v", err)
	}
	for _, route := range []string{
		"/api/v1/users/{name}/link",
		"/api/v1/me/share-account",
		"/api/v1/me/share-account/password",
	} {
		if !bytes.Contains(specBytes, []byte(route)) {
			t.Fatalf("OpenAPI schema missing route %q", route)
		}
	}

	// 2. Unauthenticated requests are rejected with 401 on all 4 endpoints.
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/api/v1/users/alice/link", map[string]string{"email": "alice@example.com"}},
		{http.MethodDelete, "/api/v1/users/alice/link", nil},
		{http.MethodGet, "/api/v1/me/share-account", nil},
		{http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "new-password-123"}},
	} {
		rec := doJSON(h, tc.method, tc.path, tc.body, nil, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s: expected 401, got %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Setup admin session.
	setup := doJSON(h, http.MethodPost, "/api/v1/auth/setup", map[string]string{"password": "admin-password-123"}, nil, "")
	if setup.Code != http.StatusOK {
		t.Fatalf("setup admin: %d %s", setup.Code, setup.Body.String())
	}
	adminCookie := setup.Result().Cookies()[0]

	// Issue OIDC member sessions (linked and unlinked) plus a read-only API key.
	aliceTok, err := authMgr.IssueSession(ctx, "Alice@Example.com", "member", "oidc")
	if err != nil {
		t.Fatalf("issue alice session: %v", err)
	}
	aliceCookie := &http.Cookie{Name: auth.CookieName, Value: aliceTok}

	unlinkedTok, err := authMgr.IssueSession(ctx, "stranger@example.com", "member", "oidc")
	if err != nil {
		t.Fatalf("issue unlinked session: %v", err)
	}
	unlinkedCookie := &http.Cookie{Name: auth.CookieName, Value: unlinkedTok}

	_, roBearer, err := authMgr.CreateAPIKey(ctx, "readonly-script", []string{"read"})
	if err != nil {
		t.Fatalf("create ro api key: %v", err)
	}

	// 3. Non-admin principals cannot link or unlink share users (403 Forbidden).
	if r := doJSON(h, http.MethodPut, "/api/v1/users/alice/link", map[string]string{"email": "alice@example.com"}, aliceCookie, ""); r.Code != http.StatusForbidden {
		t.Fatalf("member link attempt: expected 403, got %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodDelete, "/api/v1/users/alice/link", nil, aliceCookie, ""); r.Code != http.StatusForbidden {
		t.Fatalf("member unlink attempt: expected 403, got %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/users/alice/link", map[string]string{"email": "alice@example.com"}, nil, roBearer); r.Code != http.StatusForbidden {
		t.Fatalf("ro apikey link attempt: expected 403, got %d %s", r.Code, r.Body.String())
	}

	// 4. Validation errors on link endpoint: invalid email (400), unknown user (404).
	for _, badEmail := range []string{"", "not-an-email", "alice@", "@example.com", "alice @example.com", "alice@example.com\n"} {
		if r := doJSON(h, http.MethodPut, "/api/v1/users/alice/link", map[string]string{"email": badEmail}, adminCookie, ""); r.Code != http.StatusBadRequest {
			t.Fatalf("bad email %q: expected 400, got %d %s", badEmail, r.Code, r.Body.String())
		}
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/users/nonexistent/link", map[string]string{"email": "nobody@example.com"}, adminCookie, ""); r.Code != http.StatusNotFound {
		t.Fatalf("nonexistent share user: expected 404, got %d %s", r.Code, r.Body.String())
	}

	// 5. Admin links share user "alice" to "Alice@Example.com" (stored lowercase).
	linkRec := doJSON(h, http.MethodPut, "/api/v1/users/alice/link", map[string]string{"email": "Alice@Example.com"}, adminCookie, "")
	if linkRec.Code != http.StatusOK {
		t.Fatalf("link alice: expected 200, got %d %s", linkRec.Code, linkRec.Body.String())
	}
	var linkOut struct {
		ShareUser string `json:"shareUser"`
		Email     string `json:"email"`
	}
	if err := json.Unmarshal(linkRec.Body.Bytes(), &linkOut); err != nil {
		t.Fatalf("decode link response: %v", err)
	}
	if linkOut.ShareUser != "alice" || linkOut.Email != "alice@example.com" {
		t.Fatalf("unexpected link output: %+v", linkOut)
	}

	// Duplicate email for a different share user must fail with 409 Conflict.
	if dup := doJSON(h, http.MethodPut, "/api/v1/users/bob/link", map[string]string{"email": "ALICE@example.com"}, adminCookie, ""); dup.Code != http.StatusConflict {
		t.Fatalf("duplicate email link: expected 409, got %d %s", dup.Code, dup.Body.String())
	}

	// GET /api/v1/users reflects the linkedEmail.
	usersRec := doJSON(h, http.MethodGet, "/api/v1/users", nil, adminCookie, "")
	if usersRec.Code != http.StatusOK || !strings.Contains(usersRec.Body.String(), `"linkedEmail":"alice@example.com"`) {
		t.Fatalf("listUsers did not include linkedEmail: %d %s", usersRec.Code, usersRec.Body.String())
	}

	// 6. Self-service lookup (GET /api/v1/me/share-account).
	meRec := doJSON(h, http.MethodGet, "/api/v1/me/share-account", nil, aliceCookie, "")
	if meRec.Code != http.StatusOK {
		t.Fatalf("linked GET /me/share-account: expected 200, got %d %s", meRec.Code, meRec.Body.String())
	}
	var meOut struct {
		Linked    bool   `json:"linked"`
		ShareUser string `json:"shareUser"`
		Email     string `json:"email"`
	}
	if err := json.Unmarshal(meRec.Body.Bytes(), &meOut); err != nil {
		t.Fatalf("decode /me/share-account: %v", err)
	}
	if !meOut.Linked || meOut.ShareUser != "alice" || meOut.Email != "alice@example.com" {
		t.Fatalf("expected linked alice share account, got %+v", meOut)
	}

	// Unlinked member sees linked=false.
	unlinkedMe := doJSON(h, http.MethodGet, "/api/v1/me/share-account", nil, unlinkedCookie, "")
	if unlinkedMe.Code != http.StatusOK {
		t.Fatalf("unlinked GET /me/share-account: expected 200, got %d %s", unlinkedMe.Code, unlinkedMe.Body.String())
	}
	meOut = struct {
		Linked    bool   `json:"linked"`
		ShareUser string `json:"shareUser"`
		Email     string `json:"email"`
	}{}
	_ = json.Unmarshal(unlinkedMe.Body.Bytes(), &meOut)
	if meOut.Linked || meOut.ShareUser != "" || meOut.Email != "stranger@example.com" {
		t.Fatalf("expected unlinked share account for stranger, got %+v", meOut)
	}

	// 7. Self-service password change (PUT /api/v1/me/share-account/password).
	// Weak and control-character passwords fail validation via domain.ValidatePassword (400).
	for _, badPw := range []string{"short", "has\nnewline123", strings.Repeat("x", 257)} {
		if r := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": badPw}, aliceCookie, ""); r.Code != http.StatusBadRequest {
			t.Fatalf("invalid password %q: expected 400, got %d %s", badPw, r.Code, r.Body.String())
		}
	}

	// Valid password change for linked OIDC member succeeds and writes audit log.
	pwRec := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "new-member-pass-99"}, aliceCookie, "")
	if pwRec.Code != http.StatusOK {
		t.Fatalf("self-service password change failed: %d %s", pwRec.Code, pwRec.Body.String())
	}
	if !strings.Contains(pwRec.Body.String(), `"shareUser":"alice"`) {
		t.Fatalf("expected shareUser in password response: %s", pwRec.Body.String())
	}

	// Unlinked principals (unlinked OIDC member, local admin, API key) are refused with 404.
	if r := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "new-member-pass-99"}, unlinkedCookie, ""); r.Code != http.StatusNotFound {
		t.Fatalf("unlinked member password change: expected 404, got %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "new-member-pass-99"}, adminCookie, ""); r.Code != http.StatusNotFound {
		t.Fatalf("unlinked local admin password change: expected 404, got %d %s", r.Code, r.Body.String())
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "new-member-pass-99"}, nil, roBearer); r.Code != http.StatusNotFound {
		t.Fatalf("unlinked apikey password change: expected 404, got %d %s", r.Code, r.Body.String())
	}

	// Verify audit trail captured user.link, member.passwd (ok), and member.passwd (denied).
	entries, err := srv.Store.ListAudit(ctx, 50)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	var sawLink, sawMemberOK, sawMemberDenied bool
	for _, e := range entries {
		if e.Action == "user.link" && e.Target == "alice" && e.Outcome == "ok" && e.Detail == "alice@example.com" {
			sawLink = true
		}
		if e.Action == "member.passwd" && e.Actor == "Alice@Example.com" && e.Target == "alice" && e.Outcome == "ok" {
			sawMemberOK = true
		}
		if e.Action == "member.passwd" && e.Actor == "stranger@example.com" && e.Outcome == "denied" {
			sawMemberDenied = true
		}
	}
	if !sawLink || !sawMemberOK || !sawMemberDenied {
		t.Fatalf("audit entries missing expected events: sawLink=%v sawMemberOK=%v sawMemberDenied=%v entries=%+v",
			sawLink, sawMemberOK, sawMemberDenied, entries)
	}

	// 8. Admin unlinks alice -> self-service lookup returns linked=false and password change returns 404.
	if r := doJSON(h, http.MethodDelete, "/api/v1/users/alice/link", nil, adminCookie, ""); r.Code != http.StatusOK {
		t.Fatalf("unlink alice: expected 200, got %d %s", r.Code, r.Body.String())
	}
	afterMe := doJSON(h, http.MethodGet, "/api/v1/me/share-account", nil, aliceCookie, "")
	if afterMe.Code != http.StatusOK || !strings.Contains(afterMe.Body.String(), `"linked":false`) {
		t.Fatalf("expected linked=false after unlink, got %d %s", afterMe.Code, afterMe.Body.String())
	}
	if r := doJSON(h, http.MethodPut, "/api/v1/me/share-account/password", map[string]string{"password": "another-valid-pass-1"}, aliceCookie, ""); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after unlink, got %d %s", r.Code, r.Body.String())
	}
}
