package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

// The placement-draft tools wrap the API's routes: same scopes, the same
// stale-revision refusal, and a viewer cannot reach the mutating ones.
func TestPlacementDraftToolsWrapTheAPI(t *testing.T) {
	srv, st, _ := newAPIBackedMCP(t)

	r := callToolHTTP(t, srv, viewerKey, "create_placement_draft", map[string]any{})
	if r.Error == nil || r.Error.Code != -32003 {
		t.Fatalf("viewer was not refused create_placement_draft: %+v", r)
	}
	if out := mustTool(t, srv, viewerKey, "list_placement_rules", nil); !strings.Contains(out, `"rules"`) {
		t.Fatalf("list_placement_rules as viewer: %s", out)
	}

	rule := domain.PlacementRule{
		ClientPath: "/srv/imports",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/imports"}, ReserveBytes: 16 << 20},
		Direction:  "off",
	}
	var created struct {
		ID       string `json:"id"`
		Revision int64  `json:"revision"`
		State    string `json:"state"`
	}
	if err := json.Unmarshal([]byte(mustTool(t, srv, adminKey, "create_placement_draft", rule)), &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.Revision != 1 || created.State != "draft" {
		t.Fatalf("create returned %+v", created)
	}
	if out := mustTool(t, srv, viewerKey, "list_placement_rules", nil); !strings.Contains(out, created.ID) {
		t.Fatalf("list does not carry the new rule: %s", out)
	}

	// A stale revision is refused with the route's message, not a silent win.
	args := map[string]any{"id": created.ID, "revision": 99, "clientPath": "/srv/imports",
		"primary": rule.Primary, "direction": "off"}
	if r := callToolHTTP(t, srv, adminKey, "update_placement_draft", args); !r.Result.IsError ||
		!strings.Contains(r.Result.Content[0].Text, "changed since you read it") || !strings.Contains(r.Result.Content[0].Text, "409") {
		t.Fatalf("stale update: %+v", r)
	}

	args["revision"] = created.Revision
	args["clientPath"] = "/srv/imports2"
	if out := mustTool(t, srv, adminKey, "update_placement_draft", args); !strings.Contains(out, `"revision": 2`) {
		t.Fatalf("update: %s", out)
	}
	saved, err := st.GetPlacementRule(t.Context(), created.ID)
	if err != nil || saved.Rule.ClientPath != "/srv/imports2" {
		t.Fatalf("rule after update: %+v err=%v", saved, err)
	}

	// Paths outside the share roots are refused by the route's own check.
	if r := callToolHTTP(t, srv, adminKey, "create_placement_draft", domain.PlacementRule{
		ClientPath: "/opt/outside",
		Primary:    domain.PlacementTier{Directories: []string{"/mnt/fast/x"}, ReserveBytes: 1},
		Direction:  "off",
	}); !r.Result.IsError || !strings.Contains(r.Result.Content[0].Text, "share roots") {
		t.Fatalf("outside roots: %+v", r)
	}

	if out := mustTool(t, srv, adminKey, "delete_placement_draft", map[string]any{"id": created.ID, "revision": 2}); !strings.Contains(out, `"ok": true`) {
		t.Fatalf("delete: %s", out)
	}
	if _, err := st.GetPlacementRule(t.Context(), created.ID); err == nil {
		t.Fatal("rule survived the delete tool")
	}
	// The mutations are audited as the API's own actions.
	entries, err := st.ListAudit(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Action] = true
	}
	for _, want := range []string{"placement.create", "placement.update", "placement.delete",
		"mcp.create_placement_draft", "mcp.delete_placement_draft"} {
		if !seen[want] {
			t.Errorf("missing audit action %q", want)
		}
	}
}
