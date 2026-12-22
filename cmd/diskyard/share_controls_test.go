package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func TestShareFlagsRefuseAmbiguousAccess(t *testing.T) {
	for _, spec := range []string{
		"client,ro,rw", "client,async=false", "client,ro=false", "client,rw=0",
		"client,sync,async", "client,squash=all,squash=none", "client,anonuid=1,anonuid=2",
	} {
		if _, err := parseNFSSpecs([]string{spec}); err == nil {
			t.Errorf("accepted ambiguous NFS permissions: %q", spec)
		}
	}
	if _, err := parseUsersSpec([]string{"alice:ro", "alice:rw"}); err == nil {
		t.Error("accepted conflicting SMB access for alice")
	}
	if clients, err := parseNFSSpecs([]string{"client,ro,sync,squash=all,anonuid=1,anongid=2"}); err != nil ||
		len(clients) != 1 || !clients[0].ReadOnly || clients[0].Async || clients[0].Squash != "all" {
		t.Errorf("valid NFS permissions: %+v %v", clients, err)
	}
}

func TestShareJSONRejectsAmbiguousDocuments(t *testing.T) {
	const valid = `{"name":"media","path":"/srv/media","smb":{"enabled":true,"access":"public"}}`
	for name, raw := range map[string]string{
		"second document":            valid + valid,
		"trailing syntax error":      valid + "!",
		"over limit":                 valid + strings.Repeat(" ", 1<<20),
		"misspelled SMB restriction": strings.Replace(valid, `"access":`, `"hostAllow":["192.0.2.1"],"access":`, 1),
		"duplicate nested access":    strings.Replace(valid, `"access":`, `"acces\u0073":"private","ACCESS":`, 1),
		"duplicate SMB object":       strings.Replace(valid, `"smb":`, `"smb":{"hostsAllow":["192.0.2.1"]},"SMB":`, 1),
		"folded SMB object":          strings.Replace(valid, `"smb":`, `"smb":{"hostsAllow":["192.0.2.1"]},"\u017fmb":`, 1),
		"unknown SMB field":          strings.Replace(valid, `"access":`, `"\u0130nvalidUsers":["alice"],"access":`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			cmd := NewShareCommand()
			cmd.SetIn(strings.NewReader(raw))
			if _, err := readShareJSON(cmd, "-", "media"); err == nil {
				t.Fatal("accepted ambiguous share input")
			}
		})
	}
	cmd := NewShareCommand()
	cmd.SetIn(strings.NewReader(strings.Replace(valid, `"access":`, `"extra":{"hosts allow":"192.0.2.1"},"access":`, 1)))
	if sh, err := readShareJSON(cmd, "-", "media"); err != nil || !reflect.DeepEqual(sh.SMB.HostsAllow, []string{"192.0.2.1"}) {
		t.Errorf("legacy access settings lost: %+v %v", sh.SMB, err)
	}
}

func TestShareEditPinsJSONAndPreservesDisabledNFS(t *testing.T) {
	current := domain.Share{Name: "media", ID: "current", Revision: 12, Path: "/srv/media",
		SMB: domain.SMBConfig{Enabled: true, Access: "readonly"},
		NFS: domain.NFSConfig{Enabled: true, FSID: 23, Clients: []domain.NFSClient{{Host: "client", Squash: "all", ReadOnly: true}}}}
	for _, tc := range []struct {
		name  string
		id    string
		rev   int64
		valid bool
	}{
		{"replaced", "old", 12, false},
		{"stale", "current", 11, false},
		{"current", "current", 12, true},
		{"unpinned", "", 0, true},
		{"disable nfs", "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := make(chan domain.Share, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					_ = json.NewEncoder(w).Encode(shareListResponse{Shares: []domain.Share{current}})
				case http.MethodPut:
					var sh domain.Share
					if err := json.NewDecoder(r.Body).Decode(&sh); err != nil {
						t.Error(err)
					}
					saved <- sh
					_ = json.NewEncoder(w).Encode(shareMutationResponse{Share: sh})
				default:
					t.Errorf("unexpected request %s", r.Method)
				}
			}))
			defer srv.Close()
			cmd := NewShareCommand()
			input := current
			input.ID, input.Revision = tc.id, tc.rev
			raw, _ := json.Marshal(input)
			cmd.SetIn(strings.NewReader(string(raw)))
			flags := []string{"edit", "media", "--url", srv.URL, "--from-json", "-"}
			if tc.name == "disable nfs" {
				flags = []string{"edit", "media", "--url", srv.URL, "--no-nfs"}
			}
			_, err := runRootCmd(t, cmd, flags...)
			if !tc.valid {
				if err == nil || len(saved) != 0 {
					t.Fatal("stale JSON replaced the current share")
				}
				return
			}
			if err != nil || len(saved) != 1 {
				t.Fatalf("edit failed: %v", err)
			}
			got := <-saved
			want := current
			if tc.name == "disable nfs" {
				want.NFS.Enabled = false
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("saved %+v, want %+v", got, want)
			}
		})
	}
}
