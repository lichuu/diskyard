package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// Folder placement rules: an admin saves a per-folder SSD-first policy as a
// draft. Drafts change no storage — activation is a separate step this API
// does not offer yet. Listing needs the read scope (every caller sees the
// same summary); saving, editing and deleting need storage:write and are
// audited. Updates and deletes carry the revision they were read at; a stale
// revision is refused with HTTP 409.

type placementRuleListBody struct {
	Rules   []store.PlacementRuleRecord `json:"rules"`
	Budgets []store.PlacementBudget     `json:"budgets"`
}

// placementRuleSaveBody is one rule plus the revision an edit was read at.
// Creating takes no revision; the embedded rule keeps the JSON flat.
type placementRuleSaveBody struct {
	domain.PlacementRule
	Revision int64 `json:"revision,omitempty" minimum:"0"`
}

// checkPlacementProposal runs the shared gate: domain validation of the rule,
// then the store's check that every path sits below a configured share root
// and overlaps no share.
func (s *Server) checkPlacementProposal(ctx context.Context, rule domain.PlacementRule) error {
	req := domain.StorageOpRequest{
		Kind:      "placement",
		Action:    "preview",
		Placement: &domain.PlacementRequest{Proposed: &rule},
	}
	err := s.Store.CheckPlacement(ctx, req)
	if err != nil && strings.Contains(err.Error(), "outside configured share roots") {
		// The roots the agent enforces live in its root-owned policy file and
		// the console's settings cannot go beyond them, so name that file the
		// way the agent's own refusal does.
		return fmt.Errorf("%w; to allow it, add its parent folder to \"shareRoots\" in /etc/diskyard/agent.json and restart diskyardd", err)
	}
	return err
}

func placementRuleErr(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("folder rule not found")
	case errors.Is(err, store.ErrStale):
		return huma.Error409Conflict("this folder rule changed since you read it; reload the list and try again")
	case errors.Is(err, store.ErrConflict):
		return huma.Error409Conflict(err.Error())
	default:
		return huma.Error400BadRequest(err.Error())
	}
}

func (s *Server) registerPlacementRuleOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listPlacementRules",
		Method:      http.MethodGet,
		Path:        "/api/v1/storage/folders",
		Summary:     "List saved folder placement rules and pool budgets (drafts change no storage)",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body placementRuleListBody }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		rules, err := s.Store.ListPlacementRules(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		budgets, err := s.Store.ListPlacementBudgets(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body placementRuleListBody }{Body: placementRuleListBody{Rules: rules, Budgets: budgets}}, nil
	})

	saveErr := func(ctx context.Context, p auth.Principal, action, target string, err error) error {
		s.audit(ctx, p, action, target, "error", err.Error())
		return placementRuleErr(err)
	}

	huma.Register(api, huma.Operation{
		OperationID: "createPlacementRule",
		Method:      http.MethodPost,
		Path:        "/api/v1/storage/folders",
		Summary:     "Save a new folder placement rule as a draft; nothing on disk changes",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct{ Body domain.PlacementRule }) (*struct{ Body store.PlacementRuleRecord }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		if err := s.checkPlacementProposal(ctx, in.Body); err != nil {
			return nil, saveErr(ctx, p, "placement.create", in.Body.ClientPath, err)
		}
		rec, err := s.Store.CreatePlacementDraft(ctx, in.Body)
		if err != nil {
			return nil, saveErr(ctx, p, "placement.create", in.Body.ClientPath, err)
		}
		s.audit(ctx, p, "placement.create", rec.Rule.ClientPath, "ok", rec.ID)
		return &struct{ Body store.PlacementRuleRecord }{Body: rec}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "updatePlacementRule",
		Method:      http.MethodPut,
		Path:        "/api/v1/storage/folders/{id}",
		Summary:     "Replace a saved folder placement rule; a stale revision is refused with 409",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		ID   string `path:"id" minLength:"1"`
		Body placementRuleSaveBody
	}) (*struct{ Body store.PlacementRuleRecord }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		if in.Body.Revision < 1 {
			return nil, huma.Error400BadRequest("the rule's revision is required")
		}
		rule := in.Body.PlacementRule
		if err := s.checkPlacementProposal(ctx, rule); err != nil {
			return nil, saveErr(ctx, p, "placement.update", in.ID, err)
		}
		rec, err := s.Store.UpdatePlacementRule(ctx, in.ID, in.Body.Revision, rule)
		if err != nil {
			return nil, saveErr(ctx, p, "placement.update", in.ID, err)
		}
		s.audit(ctx, p, "placement.update", rec.Rule.ClientPath, "ok", rec.ID)
		return &struct{ Body store.PlacementRuleRecord }{Body: rec}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deletePlacementRule",
		Method:      http.MethodDelete,
		Path:        "/api/v1/storage/folders/{id}",
		Summary:     "Delete a saved folder placement rule; a stale revision is refused with 409",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		ID       string `path:"id" minLength:"1"`
		Revision int64  `query:"revision" required:"true" minimum:"1"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		if err := s.Store.DeletePlacementRule(ctx, in.ID, in.Revision); err != nil {
			return nil, saveErr(ctx, p, "placement.delete", in.ID, err)
		}
		s.audit(ctx, p, "placement.delete", in.ID, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})
}
