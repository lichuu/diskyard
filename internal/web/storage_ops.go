package web

import (
	"context"
	"net/http"
	"strings"

	"diskyard/internal/domain"

	"github.com/danielgtaylor/huma/v2"
)

// Storage operations: a confirmed plan runs in diskyardd, not in the
// request. These routes list what runs and what ran, show one operation's
// output, and stop one.

type storageOpsBody struct {
	Operations []domain.StorageOperation `json:"operations"`
}

func storageOpErr(err error) error {
	if strings.Contains(err.Error(), "no such storage operation") {
		return huma.Error404NotFound(err.Error())
	}
	return huma.Error400BadRequest(err.Error())
}

func (s *Server) registerStorageOperationOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listStorageOperations",
		Method:      http.MethodGet,
		Path:        "/api/v1/storage/operations",
		Summary:     "List running and recent storage operations (scrubs, syncs, rebuilds) with their progress",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body storageOpsBody }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		ops, err := s.Host.ListStorageOperations(ctx)
		if err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		if ops == nil {
			ops = []domain.StorageOperation{}
		}
		return &struct{ Body storageOpsBody }{Body: storageOpsBody{Operations: ops}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getStorageOperation",
		Method:      http.MethodGet,
		Path:        "/api/v1/storage/operations/{id}",
		Summary:     "One storage operation with its steps and output",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body domain.StorageOperation }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		op, err := s.Host.GetStorageOperation(ctx, in.ID)
		if err != nil {
			return nil, storageOpErr(err)
		}
		// An activation that ended ok records its rule active here, so the
		// console reading the operation also sees the rule as it stands.
		if op.Placement != nil {
			s.recordPlacementActivation(ctx, op)
		}
		return &struct{ Body domain.StorageOperation }{Body: op}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "stopStorageOperation",
		Method:      http.MethodPost,
		Path:        "/api/v1/storage/operations/{id}/stop",
		Summary:     "Stop a running storage operation (a scrub or check is stopped too)",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body domain.StorageOperation }, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		op, err := s.Host.StopStorageOperation(ctx, in.ID)
		if err != nil {
			s.audit(ctx, p, "storage.stop", in.ID, "error", err.Error())
			return nil, storageOpErr(err)
		}
		s.audit(ctx, p, "storage.stop", in.ID, "ok", op.Summary)
		s.Events.Publish("storage")
		return &struct{ Body domain.StorageOperation }{Body: op}, nil
	})
}
