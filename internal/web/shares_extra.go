package web

import (
	"context"
	"net/http"

	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
)

// registerShareExtraOps adds the deleted-share list (so a deleted share's
// history can be reached and rolled back) and the catalogue of extra Samba
// options a share may set.
func (s *Server) registerShareExtraOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listDeletedShares",
		Method:      http.MethodGet,
		Path:        "/api/v1/share-history/deleted",
		Summary:     "List deleted shares whose history can still be rolled back",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Shares []store.DeletedShare `json:"shares"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		list, err := s.Store.ListDeletedShares(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Shares []store.DeletedShare `json:"shares"`
			}
		}{}
		out.Body.Shares = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "listSMBOptions",
		Method:      http.MethodGet,
		Path:        "/api/v1/smb/options",
		Summary:     "List the extra Samba options a share may set, with their allowed values",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Options []domain.SMBOption `json:"options"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		out := &struct {
			Body struct {
				Options []domain.SMBOption `json:"options"`
			}
		}{}
		out.Body.Options = domain.SMBOptions()
		return out, nil
	})
}
