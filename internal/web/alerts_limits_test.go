package web_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestAlertLimitsOverTheAPI(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "admin", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	put := func(settings map[string]any) (int, string) {
		r := doJSON(h, http.MethodPut, "/api/v1/alerts/settings", map[string]any{"settings": settings}, nil, tok)
		return r.Code, r.Body.String()
	}
	limits := map[string]any{"hddWarnC": 45, "hddCriticalC": 50, "ssdWarnC": 70, "ssdCriticalC": 0, "poolWarnPct": 80, "poolCriticalPct": 95, "scrubDays": 0, "diskErrors": false}
	if code, body := put(map[string]any{"remindHours": 12, "limits": limits}); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	// A client that does not know the limits leaves them alone.
	if code, body := put(map[string]any{"remindHours": 6}); code != http.StatusOK || !strings.Contains(body, `"hddWarnC":45`) {
		t.Fatalf("save without limits: %d %s", code, body)
	}
	limits["hddCriticalC"] = 40
	if code, body := put(map[string]any{"remindHours": 6, "limits": limits}); code != http.StatusBadRequest {
		t.Fatalf("critical below warning: %d %s", code, body)
	}
	got := doJSON(h, http.MethodGet, "/api/v1/alerts", nil, nil, tok).Body.String()
	for _, want := range []string{`"remindHours":6`, `"hddWarnC":45`, `"hddCriticalC":50`, `"ssdCriticalC":0`, `"diskErrors":false`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
}

// A client that does not know the pool-full limit gets its default; one that
// sends 0 turns it off.
func TestAlertLimitsWithoutPoolFullDays(t *testing.T) {
	srv, authMgr := newTestServer(t, false)
	h := srv.Handler()
	_, tok, err := authMgr.CreateAPIKey(context.Background(), "admin", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	limits := map[string]any{"hddWarnC": 45, "hddCriticalC": 50, "ssdWarnC": 70, "ssdCriticalC": 0, "poolWarnPct": 80, "poolCriticalPct": 95, "scrubDays": 0, "diskErrors": false}
	r := doJSON(h, http.MethodPut, "/api/v1/alerts/settings", map[string]any{"settings": map[string]any{"remindHours": 12, "limits": limits}}, nil, tok)
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"poolFullDays":14`) {
		t.Fatalf("save: %d %s", r.Code, r.Body.String())
	}
	limits["poolFullDays"] = 0
	r = doJSON(h, http.MethodPut, "/api/v1/alerts/settings", map[string]any{"settings": map[string]any{"remindHours": 12, "limits": limits}}, nil, tok)
	if r.Code != http.StatusOK {
		t.Fatalf("save: %d %s", r.Code, r.Body.String())
	}
	if got := doJSON(h, http.MethodGet, "/api/v1/alerts", nil, nil, tok).Body.String(); !strings.Contains(got, `"poolFullDays":0`) {
		t.Fatalf("turned off: %s", got)
	}
}
