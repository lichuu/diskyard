package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/app"
)

// A browser's keys: the user agent's from RFC 8291 Appendix A.
const (
	uaPublic = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	uaAuth   = "BTBZMqHH6r4Tts7J_aSIgg"
)

func subscription(endpoint, label string) string {
	b, _ := json.Marshal(map[string]any{"endpoint": endpoint, "expirationTime": nil,
		"keys": map[string]string{"p256dh": uaPublic, "auth": uaAuth}, "label": label})
	return string(b)
}

func fcm(n int) string { return "https://fcm.googleapis.com/fcm/send/device-" + strconv.Itoa(n) }

// pushService stands in for every push service: requests for an allowed
// host are sent to it, and it answers each path with the status set for
// it (201 by default).
type pushService struct {
	mu     sync.Mutex
	status map[string]int
	got    []*http.Request
	bodies [][]byte
}

func (p *pushService) start(t *testing.T, a *app.App) {
	t.Helper()
	p.status = map[string]int{}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.got, p.bodies = append(p.got, r), append(p.bodies, body)
		code, ok := p.status[r.URL.Path]
		p.mu.Unlock()
		if !ok {
			code = http.StatusCreated
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(ts.Close)
	base := ts.Client().Transport
	host := strings.TrimPrefix(ts.URL, "https://")
	a.PushClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Host = host
		return base.RoundTrip(r)
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func pushView(t *testing.T, f *fixture, cookie string, headers ...string) app.PushView {
	t.Helper()
	w := f.do("GET", "/api/push", "", cookie, headers...)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/push: %d %s", w.Code, w.Body)
	}
	var v app.PushView
	decodeBody(t, w, &v)
	return v
}

func TestPushSubscriptions(t *testing.T) {
	f := newFixture(t, true)
	admin := f.login(t)

	v := pushView(t, f, admin)
	if !v.Available || len(v.PublicKey) != 87 || len(v.Subscriptions) != 0 {
		t.Fatalf("%+v", v)
	}
	st, err := os.Stat(f.srv.App.VAPIDPath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", st, err)
	}
	// The same key on the next call, and after a restart.
	if again := pushView(t, f, admin); again.PublicKey != v.PublicKey {
		t.Fatal("the key changed")
	}

	w := f.do("POST", "/api/push/subscriptions", subscription(fcm(1), "Laptop"), admin)
	if w.Code != http.StatusCreated {
		t.Fatalf("subscribe: %d %s", w.Code, w.Body)
	}
	var mine app.PushSubscription
	decodeBody(t, w, &mine)
	if mine.ID == "" || mine.Label != "Laptop" || !mine.Mine || mine.LastOK != nil || strings.Contains(w.Body.String(), "device-1") {
		t.Fatalf("%s", w.Body)
	}
	// Sent again, as a page does on each load: 200, the same entry, no new
	// audit line.
	if w := f.do("POST", "/api/push/subscriptions", subscription(fcm(1), "Laptop"), admin); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), mine.ID) {
		t.Fatalf("again: %d %s", w.Code, w.Body)
	}
	if st, err := os.Stat(f.srv.App.PushPath()); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("push.json: %v %v", st, err)
	}
	data, err := os.ReadFile(f.srv.App.PushPath())
	if err != nil || !strings.Contains(string(data), fcm(1)) {
		t.Fatalf("push.json: %s %v", data, err)
	}
	if strings.Contains(f.logs.String(), "device-1") {
		t.Fatalf("the endpoint was logged:\n%s", f.logs)
	}

	for name, body := range map[string]string{
		"not https":       subscription("http://fcm.googleapis.com/fcm/send/x", ""),
		"unknown host":    subscription("https://push.example.com/x", ""),
		"short auth":      strings.Replace(subscription(fcm(2), ""), uaAuth, "AAAA", 1),
		"not on curve":    strings.Replace(subscription(fcm(2), ""), uaPublic, "BA"+strings.Repeat("A", 85), 1),
		"no keys":         `{"endpoint":"` + fcm(2) + `"}`,
		"unknown field":   `{"endpoint":"` + fcm(2) + `","nope":1}`,
		"internal target": subscription("https://127.0.0.1/x", ""),
	} {
		if w := f.do("POST", "/api/push/subscriptions", body, admin); w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}

	// A viewer turns notifications on for their own browser, sees only
	// that, and cannot remove the admin's.
	viewer, err := f.srv.newSession("sub:v", RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	w = f.do("POST", "/api/push/subscriptions", subscription(fcm(3), "Phone"), viewer)
	if w.Code != http.StatusCreated {
		t.Fatalf("viewer subscribe: %d %s", w.Code, w.Body)
	}
	var theirs app.PushSubscription
	decodeBody(t, w, &theirs)
	if v := pushView(t, f, viewer); len(v.Subscriptions) != 1 || v.Subscriptions[0].ID != theirs.ID || !v.Subscriptions[0].Mine {
		t.Fatalf("viewer sees %+v", v.Subscriptions)
	}
	wantError(t, f.do("DELETE", "/api/push/subscriptions/"+mine.ID, "", viewer), http.StatusNotFound, "not_found")
	wantError(t, f.do("POST", "/api/push/test", "", viewer), http.StatusForbidden, "forbidden")

	// The admin sees both and may remove either.
	if v := pushView(t, f, admin); len(v.Subscriptions) != 2 || v.Subscriptions[1].Mine || v.Subscriptions[1].Owner != "sub:v" {
		t.Fatalf("admin sees %+v", v.Subscriptions)
	}
	if w := f.do("DELETE", "/api/push/subscriptions/"+theirs.ID, "", admin); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("DELETE", "/api/push/subscriptions/"+theirs.ID, "", admin), http.StatusNotFound, "not_found")

	// Audited: the two new ones, the removal, and the refused removals.
	if n := audited(t, f, admin, "push.subscribe", "ok"); n != 2 {
		t.Errorf("%d push.subscribe", n)
	}
	if n := audited(t, f, admin, "push.unsubscribe", "ok"); n != 1 {
		t.Errorf("%d push.unsubscribe", n)
	}
	if n := audited(t, f, admin, "push.unsubscribe", "not_found"); n != 2 {
		t.Errorf("%d refused push.unsubscribe", n)
	}

	// A monitor key reads the health only.
	monitor := f.newKey(t, "prom", "monitor")
	wantError(t, f.do("GET", "/api/push", "", "", bearer(monitor)...), http.StatusForbidden, "forbidden")
	wantError(t, f.do("POST", "/api/push/subscriptions", subscription(fcm(4), ""), "", bearer(monitor)...), http.StatusForbidden, "forbidden")
}

func TestPushCap(t *testing.T) {
	f := newFixture(t, true)
	admin := f.login(t)
	for i := range app.MaxPushSubscriptions {
		if w := f.do("POST", "/api/push/subscriptions", subscription(fcm(i), ""), admin); w.Code != http.StatusCreated {
			t.Fatalf("%d: %d %s", i, w.Code, w.Body)
		}
	}
	wantError(t, f.do("POST", "/api/push/subscriptions", subscription(fcm(99), ""), admin), http.StatusUnprocessableEntity, "invalid")
	// A known one may still be sent again at the cap.
	if w := f.do("POST", "/api/push/subscriptions", subscription(fcm(0), "Renamed"), admin); w.Code != http.StatusOK {
		t.Fatalf("known at the cap: %d %s", w.Code, w.Body)
	}
}

func TestPushTest(t *testing.T) {
	f := newFixture(t, true)
	admin := f.login(t)
	var svc pushService
	svc.start(t, f.srv.App)

	wantError(t, f.do("POST", "/api/push/test", "", admin), http.StatusUnprocessableEntity, "invalid")
	// "Alerts" without an alerts block or a browser cannot be tested either.
	wantError(t, f.do("POST", "/api/alerts/test", "", admin), http.StatusUnprocessableEntity, "invalid")

	var a, b app.PushSubscription
	decodeBody(t, f.do("POST", "/api/push/subscriptions", subscription(fcm(1), "Laptop"), admin), &a)
	decodeBody(t, f.do("POST", "/api/push/subscriptions", subscription(fcm(2), "Old phone"), admin), &b)
	svc.status["/fcm/send/device-2"] = http.StatusGone

	w := f.do("POST", "/api/push/test", "", admin)
	if w.Code != http.StatusOK {
		t.Fatalf("test: %d %s", w.Code, w.Body)
	}
	var reply struct{ Results []app.PushResult }
	decodeBody(t, w, &reply)
	got := map[string]app.PushResult{}
	for _, r := range reply.Results {
		got[r.ID] = r
	}
	if len(got) != 2 || !got[a.ID].OK || got[a.ID].Label != "Laptop" || got[b.ID].OK || !got[b.ID].Gone {
		t.Fatalf("%s", w.Body)
	}
	svc.mu.Lock()
	for i, r := range svc.got {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "vapid t=") || r.Header.Get("Content-Encoding") != "aes128gcm" ||
			r.Header.Get("Topic") != "test" || r.Header.Get("Ttl") != "3600" || len(svc.bodies[i]) <= 86 {
			t.Errorf("request %s %v (%d bytes)", r.URL.Path, r.Header, len(svc.bodies[i]))
		}
	}
	svc.mu.Unlock()

	// The gone one is forgotten; the other records the success.
	v := pushView(t, f, admin)
	if len(v.Subscriptions) != 1 || v.Subscriptions[0].ID != a.ID || v.Subscriptions[0].LastOK == nil {
		t.Fatalf("after the test: %+v", v.Subscriptions)
	}
	if strings.Contains(f.logs.String(), "device-") {
		t.Fatalf("an endpoint was logged:\n%s", f.logs)
	}

	// One by id; a refused one keeps its entry with the reason.
	svc.status["/fcm/send/device-1"] = http.StatusForbidden
	w = f.do("POST", "/api/push/test", `{"id":"`+a.ID+`"}`, admin)
	decodeBody(t, w, &reply)
	if w.Code != http.StatusOK || len(reply.Results) != 1 || reply.Results[0].OK || reply.Results[0].Error == "" {
		t.Fatalf("by id: %d %s", w.Code, w.Body)
	}
	if v := pushView(t, f, admin); len(v.Subscriptions) != 1 || v.Subscriptions[0].LastError == "" {
		t.Fatalf("%+v", v.Subscriptions)
	}
	wantError(t, f.do("POST", "/api/push/test", `{"id":"nosuch"}`, admin), http.StatusNotFound, "not_found")

	// The alerts test reaches the browsers with no alerts block.
	svc.status["/fcm/send/device-1"] = http.StatusCreated
	w = f.do("POST", "/api/alerts/test", "", admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"destination":"push:`+a.ID+`"`) || !strings.Contains(w.Body.String(), `"label":"Laptop"`) {
		t.Fatalf("alerts test: %d %s", w.Code, w.Body)
	}
	if a, b, c := audited(t, f, admin, "push.test", "ok"), audited(t, f, admin, "push.test", "failed"), audited(t, f, admin, "push.test", "not_found"); a != 0 || b != 2 || c != 1 {
		t.Errorf("push.test audited ok %d, failed %d, not found %d", a, b, c)
	}
}

func TestPushOffInDemo(t *testing.T) {
	f := newFixture(t, false)
	f.srv.Demo, f.srv.PasswordHash = true, ""
	f.srv.App.PushOff = true
	f.h = f.srv.Handler()
	cookie := f.login(t)
	if w := f.do("GET", "/api/push", "", cookie); w.Code != 200 || w.Body.String() != `{"available":false,"publicKey":"","subscriptions":[]}`+"\n" {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	wantError(t, f.do("POST", "/api/push/subscriptions", subscription(fcm(1), ""), cookie), http.StatusForbidden, "forbidden")
	wantError(t, f.do("DELETE", "/api/push/subscriptions/abcde", "", cookie), http.StatusForbidden, "forbidden")
	if _, err := os.Stat(f.srv.App.VAPIDPath()); !os.IsNotExist(err) {
		t.Fatalf("the demo made a key: %v", err)
	}
}

// audited counts the audit lines with this action and outcome.
func audited(t *testing.T, f *fixture, cookie, action, outcome string) int {
	t.Helper()
	var log struct{ Entries []app.AuditEntry }
	if err := json.Unmarshal(get(t, f.h, "/api/audit", cookie), &log); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range log.Entries {
		if e.Action == action && e.Outcome == outcome {
			n++
		}
	}
	return n
}
