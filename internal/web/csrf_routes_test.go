package web_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// Every mutating route, including the ones added by the recovery, member,
// snapshot, quota, web push and SSH pull slices, must refuse a cross-site
// cookie request before its handler runs.
func TestCSRFCoversEveryMutatingRoute(t *testing.T) {
	srv, _ := newTestServer(t, false)
	h := srv.Handler()
	setup := doJSON(h, http.MethodPost, "/api/v1/auth/setup", map[string]string{"password": "admin-password-123"}, nil, "")
	if setup.Code != http.StatusOK {
		t.Fatalf("setup: %d", setup.Code)
	}
	cookie := setup.Result().Cookies()[0]

	param := regexp.MustCompile(`\{[^}]+\}`)
	checked := 0
	seen := map[string]bool{}
	raw, err := srv.OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for path, item := range spec.Paths {
		for verb := range item {
			method := strings.ToUpper(verb)
			if method != http.MethodPost && method != http.MethodPut && method != http.MethodPatch && method != http.MethodDelete {
				continue
			}
			url := param.ReplaceAllString(path, "x1")
			req := httptest.NewRequest(method, url, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s: cross-site cookie request got %d, want 403", method, path, rec.Code)
			}
			seen[method+" "+path] = true
			checked++
		}
	}
	for _, must := range []string{
		"POST /api/v1/shares/{name}/quota",
		"POST /api/v1/config/import",
		"POST /api/v1/shares/{name}/history/{id}/rollback",
		"PUT /api/v1/users/{name}/link",
		"PUT /api/v1/me/share-account/password",
		"POST /api/v1/shares/{name}/snapshots/{snap}/restore",
		"POST /api/v1/backups/ssh/test",
		"POST /api/v1/push/subscribe",
	} {
		if !seen[must] {
			t.Errorf("route %s is not registered", must)
		}
	}
	if checked < 40 {
		t.Fatalf("only %d mutating routes checked", checked)
	}
}
