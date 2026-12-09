package web

import (
	"net/http"
	"strings"
	"testing"
)

// GET /api/smb/timemachine says whether the Time Machine shares are
// announced, with the beta sentence; a bad share name is refused.
func TestTimeMachineRoute(t *testing.T) {
	f := newFixture(t, true)
	cookie := f.login(t)
	var v struct {
		Shares   []string `json:"shares"`
		State    string   `json:"state"`
		Problems []string `json:"problems"`
		Message  string   `json:"message"`
		ByHand   string   `json:"byHand"`
		Beta     string   `json:"beta"`
	}
	w := f.do("GET", "/api/smb/timemachine?share=backups", "", cookie)
	decodeBody(t, w, &v)
	if w.Code != 200 || len(v.Shares) != 1 || v.Shares[0] != "backups" || v.State == "" || v.Problems == nil ||
		!strings.Contains(v.ByHand, "Connect to Server") || !strings.Contains(v.Beta, "beta") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = f.do("GET", "/api/smb/timemachine", "", cookie)
	decodeBody(t, w, &v)
	if w.Code != 200 || len(v.Shares) != 0 {
		t.Fatalf("no shares: %d %s", w.Code, w.Body)
	}
	wantError(t, f.do("GET", "/api/smb/timemachine?share=a%20b", "", cookie), http.StatusUnprocessableEntity, "invalid")
}
