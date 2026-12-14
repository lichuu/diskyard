package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Folder placement rules. Like the V1-parity tools, these call the API's own
// routes in-process, so scopes, validation, the stale-revision refusal and the
// audit entry are the routes' own. Drafts change no storage.

// withRequired returns a copy of an object schema with extra required fields.
func withRequired(schema map[string]any, names ...string) map[string]any {
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		out[k] = v
	}
	req, _ := out["required"].([]string)
	out["required"] = append(append([]string{}, req...), names...)
	return out
}

// withProps returns a copy of an object schema with extra properties.
func withProps(schema map[string]any, extra map[string]any) map[string]any {
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		out[k] = v
	}
	props := make(map[string]any)
	for k, v := range out["properties"].(map[string]any) {
		props[k] = v
	}
	for k, v := range extra {
		props[k] = v
	}
	out["properties"] = props
	return out
}

func (s *Server) placementRuleTools() []toolDef {
	rule := placementRuleSchema()
	return []toolDef{
		{
			Name: "list_placement_rules", Description: "List saved folder placement rules and pool budgets. Rules are drafts until activated; listing changes nothing.",
			Scope: "read", InputSchema: obj(nil, map[string]any{}),
			Call: func(ctx context.Context, _ json.RawMessage) (any, error) {
				return s.callAPI(ctx, http.MethodGet, "/api/v1/storage/folders", nil)
			},
		},
		{
			Name: "create_placement_draft", Description: "Save a new folder placement rule as a draft. It changes no files, mounts or exports; activation is a separate step.",
			Scope: "storage:write", InputSchema: rule,
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				return s.callAPI(ctx, http.MethodPost, "/api/v1/storage/folders", json.RawMessage(args))
			},
		},
		{
			Name: "update_placement_draft", Description: "Replace a saved folder placement rule. Give the rule's id and its current revision; a stale revision is refused, changes nothing, and the newer rule should be read again.",
			Scope:       "storage:write",
			InputSchema: withRequired(withProps(rule, map[string]any{"id": str}), "id", "revision"),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					ID       string `json:"id"`
					Revision int64  `json:"revision"`
				}](args)
				if err != nil {
					return nil, err
				}
				if p.ID == "" || p.Revision < 1 {
					return nil, fmt.Errorf("the rule's id and revision are required")
				}
				// The route takes the rule itself; id only names it here.
				var body map[string]any
				if err := json.Unmarshal(args, &body); err != nil {
					return nil, err
				}
				delete(body, "id")
				return s.callAPI(ctx, http.MethodPut, "/api/v1/storage/folders/"+esc(p.ID), body)
			},
		},
		{
			Name: "delete_placement_draft", Description: "Delete a saved folder placement rule. Give the rule's current revision; a stale revision is refused and keeps the rule.",
			Scope:       "storage:write",
			InputSchema: obj([]string{"id", "revision"}, map[string]any{"id": str, "revision": intg}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					ID       string `json:"id"`
					Revision int64  `json:"revision"`
				}](args)
				if err != nil {
					return nil, err
				}
				if p.ID == "" || p.Revision < 1 {
					return nil, fmt.Errorf("the rule's id and revision are required")
				}
				return s.callAPI(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/storage/folders/%s?revision=%d", esc(p.ID), p.Revision), nil)
			},
		},
	}
}
