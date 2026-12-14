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

var boolg = map[string]any{"type": "boolean"}

// runPlacementPlan is the flow the plan-based tools on a saved rule share:
// the server builds the plan from the saved rule, the plan's own confirmation
// phrase confirms it (the tool is not interactive, and the phrase only ever
// matches the plan the server just built), the run is followed to its end,
// and the reply carries the operation's end state and the rule as it stands.
// On the demo machine these plans are refused by the machine itself, which
// says so honestly and moves nothing.
func (s *Server) runPlacementPlan(ctx context.Context, action string, q domain.PlacementRequest) (any, error) {
	plan, err := callAPIAs[domain.StoragePlan](ctx, s, http.MethodPost, "/api/v1/storage/plan", domain.StorageOpRequest{
		Kind: "placement", Action: action, Placement: &q,
	})
	if err != nil {
		return nil, err
	}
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
	// Reading the rule list finishes any recording the machine did, so the
	// reply carries the rule as it stands.
	list, err := callAPIAs[struct {
		Rules []store.PlacementRuleRecord `json:"rules"`
	}](ctx, s, http.MethodGet, "/api/v1/storage/folders", nil)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"operation": op}
	for _, r := range list.Rules {
		if r.ID == q.RuleID {
			out["rule"] = r
		}
	}
	return out, nil
}

// placementStateTool builds the pause and resume tools: one audited state
// call under the revision rule, never a storage plan.
func (s *Server) placementStateTool(action, description string) toolDef {
	return toolDef{
		Name: action + "_placement_rule", Description: description,
		Scope: "storage:write", InputSchema: obj([]string{"id", "revision"}, map[string]any{"id": str, "revision": intg}),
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
			return callAPIAs[store.PlacementRuleRecord](ctx, s, http.MethodPost, fmt.Sprintf("/api/v1/storage/folders/%s/%s?revision=%d", esc(p.ID), action, p.Revision), nil)
		},
	}
}

func (s *Server) placementRuleTools() []toolDef {
	rule := placementRuleSchema()
	tools := []toolDef{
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
				// The server loads the saved rule itself; only its id and the
				// revision it was read at are sent.
				return s.runPlacementPlan(ctx, "activate", domain.PlacementRequest{RuleID: p.ID, Revision: p.Revision})
			},
		},
		{
			Name: "move_placement_files", Description: "Move the finished files of an active folder placement rule to the rule's other tier. The server plans the move from the saved rule and runs it with the plan's own confirmation phrase; give the rule's id, the revision it was read at, and closeFolder true — the run closes the folder for its length and disconnects the clients of the shares at or under it, so that consent is required. stopNfsv3 additionally withdraws an NFS export for the run, whose unsent client writes nobody can see. The reply carries the operation's end state and the rule as it stands. On the demo machine there is no view to move files behind, so the machine refuses the plan itself and nothing moves.",
			Scope: "storage:write",
			InputSchema: obj([]string{"id", "revision", "closeFolder"}, map[string]any{
				"id": str, "revision": intg, "closeFolder": boolg, "stopNfsv3": boolg,
			}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					ID        string `json:"id"`
					Revision  int64  `json:"revision"`
					Close     bool   `json:"closeFolder"`
					StopNFSv3 bool   `json:"stopNfsv3"`
				}](args)
				if err != nil {
					return nil, err
				}
				if p.ID == "" || p.Revision < 1 {
					return nil, fmt.Errorf("the rule's id and revision are required")
				}
				if !p.Close {
					return nil, fmt.Errorf("a move closes the folder for the length of its run and disconnects the clients of the shares at or under it: pass closeFolder true to give that consent")
				}
				return s.runPlacementPlan(ctx, "move", domain.PlacementRequest{
					RuleID: p.ID, Revision: p.Revision, DisconnectClients: true, StopNFSv3Exports: p.StopNFSv3,
				})
			},
		},
		{
			Name: "drain_placement_rule", Description: "Drain a folder placement rule: every new file goes to the keepTier tier and the files already on the other tier stay there, readable and editable, until they are moved. Nothing is moved by draining. Give the rule's id, the revision it was read at, and keepTier: primary or secondary. The server plans the drain from the saved rule, runs it with the plan's own confirmation phrase and follows it; the reply carries the operation's end state and the rule as it stands, and a drain that ends verified records the rule draining. A rule with one tier has nothing to drain and is refused. On the demo machine the drain cannot be checked against a view the machine cannot mount, so it is refused there.",
			Scope: "storage:write",
			InputSchema: obj([]string{"id", "revision", "keepTier"}, map[string]any{
				"id": str, "revision": intg, "keepTier": str,
			}),
			Call: func(ctx context.Context, args json.RawMessage) (any, error) {
				p, err := decode[struct {
					ID       string `json:"id"`
					Revision int64  `json:"revision"`
					KeepTier string `json:"keepTier"`
				}](args)
				if err != nil {
					return nil, err
				}
				if p.ID == "" || p.Revision < 1 {
					return nil, fmt.Errorf("the rule's id and revision are required")
				}
				if p.KeepTier != "primary" && p.KeepTier != "secondary" {
					return nil, fmt.Errorf("drain needs keepTier to be primary or secondary: the tier that keeps new files")
				}
				return s.runPlacementPlan(ctx, "drain", domain.PlacementRequest{
					RuleID: p.ID, Revision: p.Revision, KeepTier: p.KeepTier,
				})
			},
		},
		{
			Name: "detach_placement_rule", Description: "Detach a folder placement rule: the view goes away and the folder is served straight from the one tier holding its files, and the rule is a draft again. Give the rule's id and the revision it was read at. Detach is refused when anything at all sits on another branch, because those names would no longer be visible at the client path; the refusal names them and there is no way round it — drain the rule to the tier that stays and empty the other one first. The server plans the detach from the saved rule, runs it with the plan's own confirmation phrase and follows it; the reply carries the operation's end state and the rule as it stands. On the demo machine the detach cannot be checked against a view the machine cannot mount, so it is refused there.",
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
				return s.runPlacementPlan(ctx, "detach", domain.PlacementRequest{RuleID: p.ID, Revision: p.Revision})
			},
		},
	}
	// Pause and resume are state changes, not plans: the same shape each.
	return append(tools,
		s.placementStateTool("pause", "Pause an active folder placement rule: automatic runs stop and the folder keeps being served exactly as it is. This is a saved-state change, not a storage plan; give the rule's id and the revision it was read at. A stale revision is refused and changes nothing, and a rule that is not active is refused with what it is."),
		s.placementStateTool("resume", "Resume a paused folder placement rule: automatic runs may start again. This is a saved-state change, not a storage plan; give the rule's id and the revision it was read at. A stale revision is refused and changes nothing, and a rule that is not paused is refused with what it is."),
	)
}
