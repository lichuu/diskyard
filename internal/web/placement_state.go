package web

import (
	"context"
	"net/http"

	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// Pausing and resuming a folder rule change only its saved state: a paused
// rule starts no automatic run, and its view keeps serving the folder exactly
// as before. Neither is a storage plan, so each is one audited call under the
// revision rule: a stale revision is refused with 409 and changes nothing.

func (s *Server) registerPlacementStateOps(api huma.API) {
	for _, op := range []struct {
		action, summary string
		apply           func(context.Context, string, int64) (store.PlacementRuleRecord, error)
	}{
		{"pause", "Pause an active folder rule: automatic runs stop, the folder is served as before", s.Store.PausePlacementRule},
		{"resume", "Resume a paused folder rule: automatic runs may start again", s.Store.ResumePlacementRule},
	} {
		huma.Register(api, huma.Operation{
			OperationID: op.action + "PlacementRule",
			Method:      http.MethodPost,
			Path:        "/api/v1/storage/folders/{id}/" + op.action,
			Summary:     op.summary,
			Tags:        []string{"Storage"},
		}, func(ctx context.Context, in *struct {
			ID       string `path:"id" minLength:"1"`
			Revision int64  `query:"revision" required:"true" minimum:"1"`
		}) (*struct{ Body store.PlacementRuleRecord }, error) {
			p, err := requireScope(ctx, "storage:write")
			if err != nil {
				return nil, err
			}
			audit := "placement." + op.action
			// The same request shape the storage plan routes check.
			req := domain.StorageOpRequest{Kind: "placement", Action: op.action, Placement: &domain.PlacementRequest{RuleID: in.ID, Revision: in.Revision}}
			if err := req.Validate(); err != nil {
				s.audit(ctx, p, audit, in.ID, "error", err.Error())
				return nil, huma.Error400BadRequest(err.Error())
			}
			rec, err := op.apply(ctx, in.ID, in.Revision)
			if err != nil {
				s.audit(ctx, p, audit, in.ID, "error", err.Error())
				return nil, placementRuleErr(err)
			}
			s.audit(ctx, p, audit, rec.Rule.ClientPath, "ok", rec.ID)
			s.Events.Publish("storage")
			return &struct{ Body store.PlacementRuleRecord }{Body: rec}, nil
		})
	}
}
