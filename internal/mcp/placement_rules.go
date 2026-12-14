package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// Folder placement rules. Like the V1-parity tools, these call the API's own
// routes in-process, so scopes, validation, the stale-revision refusal and the
// audit entry are the routes' own. Drafts change no storage.

// callAPIAs performs one API request through callAPI and decodes the reply
// into T.
func callAPIAs[T any](ctx context.Context, s *Server, method, path string, body any) (T, error) {
	var out T
	res, err := s.callAPI(ctx, method, path, body)
	if err != nil {
		return out, err
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
}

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
		{
			Name: "activate_placement_rule", Description: "Activate a saved draft folder placement rule. The server loads the saved rule, builds the mount plan for it, runs it with the plan's own confirmation phrase and follows the operation to its end; give the rule's id and the revision it was read at. A stale revision or a rule that is no longer a draft is refused and changes nothing. The reply carries the operation's end state and the rule as it stands: only an operation that ends verified records the rule active, so a failed or stopped run leaves the rule a draft. On the demo machine the verification step cannot check a view the machine cannot mount, so an activation there ends failed and the rule stays a draft.",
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
				plan, err := callAPIAs[domain.StoragePlan](ctx, s, http.MethodPost, "/api/v1/storage/plan", domain.StorageOpRequest{
					Kind: "placement", Action: "activate",
					Placement: &domain.PlacementRequest{RuleID: p.ID, Revision: p.Revision},
				})
				if err != nil {
					return nil, err
				}
				// The plan's own confirmation phrase is the confirmation: this
				// tool is not interactive, and the phrase only ever matches the
				// plan the server just built from the saved rule.
				started, err := callAPIAs[struct {
					Operation domain.StorageOperation `json:"operation"`
				}](ctx, s, http.MethodPost, "/api/v1/storage/execute",
					domain.ExecutePlanRequest{PlanID: plan.PlanID, ConfirmPhrase: plan.ConfirmPhrase})
				if err != nil {
					return nil, err
				}
				op := started.Operation
				for op.Status == "running" {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(500 * time.Millisecond):
					}
					op, err = callAPIAs[domain.StorageOperation](ctx, s, http.MethodGet, "/api/v1/storage/operations/"+esc(op.ID), nil)
					if err != nil {
						return nil, err
					}
				}
				// Reading the rule list finishes any activation the machine
				// recorded as done, so the reply carries the rule as it stands.
				list, err := callAPIAs[struct {
					Rules []store.PlacementRuleRecord `json:"rules"`
				}](ctx, s, http.MethodGet, "/api/v1/storage/folders", nil)
				if err != nil {
					return nil, err
				}
				out := map[string]any{"operation": op}
				for _, r := range list.Rules {
					if r.ID == p.ID {
						out["rule"] = r
					}
				}
				return out, nil
			},
		},
	}
}
