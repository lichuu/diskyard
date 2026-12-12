package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/render"

	"github.com/spf13/cobra"
)

// v1ShareServer serves list, preview, create and update, recording every
// share body it receives and every request path.
type v1ShareServer struct {
	mu       sync.Mutex
	existing domain.Share
	bodies   []domain.Share
	paths    []string
}

func (s *v1ShareServer) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = append(s.paths, r.Method+" "+r.URL.Path)
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/shares" {
		_ = json.NewEncoder(w).Encode(map[string]any{"shares": []domain.Share{s.existing}})
		return
	}
	var sh domain.Share
	_ = json.NewDecoder(r.Body).Decode(&sh)
	s.bodies = append(s.bodies, sh)
	switch {
	case r.URL.Path == "/api/v1/shares/preview":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"smbText": render.Samba([]domain.Share{sh}),
			"nfsText": render.Exports([]domain.Share{sh}),
		})
	case r.URL.Path == "/api/v1/shares" || strings.HasPrefix(r.URL.Path, "/api/v1/shares/"):
		sh.Revision++
		_ = json.NewEncoder(w).Encode(map[string]any{"share": sh, "warnings": []string{}})
	default:
		http.NotFound(w, r)
	}
}

func runV1Share(t *testing.T, s *v1ShareServer, args ...string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	t.Setenv("DISKYARD_URL", srv.URL)
	t.Setenv("DISKYARD_TOKEN", "tok")
	root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(NewShareCommand())
	return runRootCmd(t, root, append([]string{"share"}, args...)...)
}

// The two `share add` examples from the V1 README must keep working.
func TestV1ReadmeShareAddExamples(t *testing.T) {
	s := &v1ShareServer{}
	out, err := runV1Share(t, s, "add", "media", "--path", "/srv/media", "--public", "--dry-run")
	if err != nil {
		t.Fatalf("public dry-run: %v", err)
	}
	if len(s.paths) != 1 || s.paths[0] != "POST /api/v1/shares/preview" {
		t.Fatalf("dry-run must only preview, got %v", s.paths)
	}
	if !strings.Contains(out, "[media]") {
		t.Fatalf("dry-run output lacks Samba section:\n%s", out)
	}
	if got := s.bodies[0].SMB; got.Access != domain.AccessPublic || !got.Enabled || len(got.Users) != 0 {
		t.Fatalf("public share SMB = %+v", got)
	}

	s = &v1ShareServer{}
	if _, err := runV1Share(t, s, "add", "scans", "--path", "/srv/scans", "--rw", "scanner", "--ro", "reader"); err != nil {
		t.Fatalf("rw/ro add: %v", err)
	}
	if len(s.paths) != 1 || s.paths[0] != "POST /api/v1/shares" {
		t.Fatalf("expected one create, got %v", s.paths)
	}
	got := s.bodies[0].SMB
	want := map[string]string{"scanner": domain.PermRW, "reader": domain.PermRO}
	if got.Access != domain.AccessPrivate || !reflect.DeepEqual(got.Users, want) {
		t.Fatalf("rw/ro share SMB = %+v, want private with %v", got, want)
	}
}

func TestV1ShareAddRepeatedRWAndPrivate(t *testing.T) {
	s := &v1ShareServer{}
	if _, err := runV1Share(t, s, "add", "team", "--path", "/srv/team", "--private",
		"--rw", "alice", "--rw", "bob", "--dry-run"); err != nil {
		t.Fatalf("add: %v", err)
	}
	got := s.bodies[0].SMB
	if got.Access != domain.AccessPrivate ||
		!reflect.DeepEqual(got.Users, map[string]string{"alice": "rw", "bob": "rw"}) {
		t.Fatalf("SMB = %+v", got)
	}
}

func TestV1ShareSetPublicClearsUsersAndRWReplacesThem(t *testing.T) {
	existing := domain.Share{ID: "sh_1", Name: "media", Path: "/srv/media", Revision: 3,
		SMB: domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate,
			Users: map[string]string{"alice": "rw"}, Extra: map[string]string{"hide dot files": "no"}}}

	s := &v1ShareServer{existing: existing}
	if _, err := runV1Share(t, s, "set", "media", "--public"); err != nil {
		t.Fatalf("set --public: %v", err)
	}
	got := s.bodies[0]
	if got.SMB.Access != domain.AccessPublic || len(got.SMB.Users) != 0 || got.Path != "/srv/media" {
		t.Fatalf("after --public: %+v", got)
	}

	s = &v1ShareServer{existing: existing}
	if _, err := runV1Share(t, s, "set", "media", "--ro", "bob"); err != nil {
		t.Fatalf("set --ro: %v", err)
	}
	if u := s.bodies[0].SMB.Users; !reflect.DeepEqual(u, map[string]string{"bob": "ro"}) {
		t.Fatalf("users = %v", u)
	}
}

// Contradictory V1 flags are refused before anything reaches the server.
func TestV1ShareFlagConflicts(t *testing.T) {
	cases := [][]string{
		// V1 defaults to private and requires a user. Never silently publish it.
		{"add", "x", "--path", "/srv/x"},
		{"add", "x", "--path", "/srv/x", "--public", "--private"},
		{"add", "x", "--path", "/srv/x", "--public", "--rw", "alice"},
		{"add", "x", "--path", "/srv/x", "--public", "--ro", "alice"},
		{"add", "x", "--path", "/srv/x", "--access", "private", "--public"},
		{"add", "x", "--path", "/srv/x", "--users", "a:rw", "--rw", "b"},
		{"add", "x", "--path", "/srv/x", "--rw", "alice", "--ro", "alice"},
		{"add", "x", "--path", "/srv/x", "--public=false"},
		{"add", "x", "--path", "/srv/x", "--access", "public", "--rw", "alice"},
		{"set", "x", "--public", "--private"},
		{"set", "x", "--private", "--access", "secure"},
	}
	for _, args := range cases {
		s := &v1ShareServer{existing: domain.Share{ID: "sh_x", Name: "x", Path: "/srv/x",
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}}
		if _, err := runV1Share(t, s, args...); err == nil {
			t.Errorf("%v: expected an error", args)
		}
		for _, p := range s.paths {
			if !strings.HasPrefix(p, "GET ") {
				t.Errorf("%v: refused command still sent %s", args, p)
			}
		}
	}
}
