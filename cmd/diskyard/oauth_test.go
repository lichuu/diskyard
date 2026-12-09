package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/store"
	"diskyard/internal/system"
)

func TestOAuthCommands(t *testing.T) {
	dir := devDir(t)
	if code, out, errOut := runCLI("", "oauth", "list", "--dev", dir); code != 0 || !strings.Contains(out, "No connected apps.") {
		t.Fatalf("empty list: %d %q %q", code, out, errOut)
	}
	// A grant as the web server makes one when a client redeems its code.
	sys, err := system.DevHost(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := app.New(sys, &store.Store{Path: sys.HostPath(sys.Cfg.StateFile)})
	now := time.Now()
	c, err := a.RegisterOAuthClient(context.Background(), app.OAuthClientInput{Name: "Claude Code", RedirectURIs: []string{"http://127.0.0.1:9/cb"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := a.CreateOAuthGrant(context.Background(), app.OAuthGrantInput{Client: c, Role: "admin", ApprovedBy: "sub:abc <a@example.com>", Resource: "http://127.0.0.1:8480/mcp"}, now)
	if err != nil {
		t.Fatal(err)
	}
	code, out, _ := runCLI("", "oauth", "list", "--dev", dir)
	if code != 0 || !strings.Contains(out, tok.GrantID) || !strings.Contains(out, `"Claude Code"`) || !strings.Contains(out, "sub:abc <a@example.com>") || strings.Contains(out, tok.Access) {
		t.Fatalf("list:\n%s", out)
	}
	code, out, _ = runCLI("", "oauth", "list", "--json", "--dev", dir)
	var grants []map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &grants) != nil || len(grants) != 1 || grants[0]["role"] != "admin" {
		t.Fatalf("list --json:\n%s", out)
	}
	if code, out, _ := runCLI("", "oauth", "revoke", tok.GrantID, "--dev", dir); code != 0 || !strings.Contains(out, "Revoked connected app "+tok.GrantID) {
		t.Fatalf("revoke: %d %s", code, out)
	}
	if _, st, _ := a.AuthenticateOAuth(tok.Access, time.Now()); st != app.OAuthTokenUnknown {
		t.Fatal("the token works after revoke")
	}
	if code, _, errOut := runCLI("", "oauth", "revoke", tok.GrantID, "--dev", dir); code != 1 || !strings.Contains(errOut, "There is no connected app") {
		t.Fatalf("revoke twice: %d %s", code, errOut)
	}
	_, out, _ = runCLI("", "log", "--json", "--dev", dir)
	if !strings.Contains(out, `"action": "oauth.revoke"`) || !strings.Contains(out, `"target": "Claude Code (admin)"`) {
		t.Fatalf("audit:\n%s", out)
	}
	for _, args := range [][]string{{"oauth"}, {"oauth", "bogus"}, {"oauth", "revoke"}} {
		if code, _, _ := runCLI("", append(args, "--dev", dir)...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}
