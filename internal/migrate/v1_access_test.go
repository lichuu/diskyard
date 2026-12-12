package migrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// rewriteV1OIDC replaces the fixture's oidc block.
func rewriteV1OIDC(t *testing.T, v1Dir string, oidc map[string]any) {
	t.Helper()
	path := filepath.Join(v1Dir, "config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	old := cfg["oidc"].(map[string]any)
	oidc["client_secret_file"] = old["client_secret_file"]
	cfg["oidc"] = oidc
	out, _ := json.MarshalIndent(cfg, "", "  ")
	writeTestFile(t, path, string(out), 0o600)
}

// A V1 setup that admitted people by email or subject must keep exactly those
// rules; dropping them left an empty admin list, which made every account at
// the provider an admin.
func TestMigrateCarriesEveryV1OIDCRule(t *testing.T) {
	v1Dir, sambaConf, nfsExports := buildPopulatedV1Fixture(t)
	rewriteV1OIDC(t, v1Dir, map[string]any{
		"name":             "Pocket ID",
		"issuer":           "https://id.example.com",
		"client_id":        "diskyard-client",
		"redirect_url":     "https://nas.example.com/api/oidc/callback",
		"allowed_emails":   []string{"owner@example.com"},
		"allowed_subjects": []string{"sub-owner"},
		"viewer_groups":    []string{"auditors"},
		"viewer_emails":    []string{"aud@example.com"},
		"viewer_subjects":  []string{"sub-aud"},
		"member_groups":    []string{"family"},
		"member_emails":    []string{"kid@example.com"},
		"member_subjects":  []string{"sub-kid"},
		"disable_password": true,
	})
	rep, err := AnalyzeV1(v1Dir, sambaConf, nfsExports)
	if err != nil {
		t.Fatalf("AnalyzeV1: %v", err)
	}
	o := rep.Settings.SystemConfig.OIDC
	if o == nil {
		t.Fatal("OIDC config was dropped")
	}
	checks := []struct {
		name      string
		got, want []string
	}{
		{"adminEmails", o.AdminEmails, []string{"owner@example.com"}},
		{"adminSubjects", o.AdminSubjects, []string{"sub-owner"}},
		{"adminGroups", o.AdminGroups, nil},
		{"viewerGroups", o.ViewerGroups, []string{"auditors"}},
		{"viewerEmails", o.ViewerEmails, []string{"aud@example.com"}},
		{"viewerSubjects", o.ViewerSubjects, []string{"sub-aud"}},
		{"memberGroups", o.MemberGroups, []string{"family"}},
		{"memberEmails", o.MemberEmails, []string{"kid@example.com"}},
		{"memberSubjects", o.MemberSubjects, []string{"sub-kid"}},
	}
	for _, c := range checks {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if !o.DisablePassword {
		t.Error("disable_password was dropped")
	}
	if !o.HasAdminRule() {
		t.Error("the migrated config has no admin rule")
	}
}
