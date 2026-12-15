package web

import (
	"context"
	"net/http"
	"strings"

	"diskyard/internal/domain"

	"github.com/danielgtaylor/huma/v2"
)

// dismissedBody is the signed-in user's dismissed bell notices.
type dismissedBody struct {
	Dismissed []domain.DismissedNotice `json:"dismissed" maxItems:"200"`
}

func (s *Server) registerNoticeOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "getDismissedNotices",
		Method:      http.MethodGet,
		Path:        "/api/v1/me/dismissed-notices",
		Summary:     "Get the notices you put away in the bell",
		Description: "Each user has their own list, so a notice dismissed in one browser stays away in the others. Entries whose time has passed are left out.",
		Tags:        []string{"Overview"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body dismissedBody }, error) {
		p, err := noticeUser(ctx)
		if err != nil {
			return nil, err
		}
		list, err := s.Store.GetDismissedNotices(ctx, p)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body dismissedBody }{Body: dismissedBody{Dismissed: list}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setDismissedNotices",
		Method:      http.MethodPut,
		Path:        "/api/v1/me/dismissed-notices",
		Summary:     "Replace the notices you put away in the bell",
		Description: "Replaces the signed-in user's whole list. It changes nothing on the server but what this user's bell shows.",
		Tags:        []string{"Overview"},
	}, func(ctx context.Context, in *struct{ Body dismissedBody }) (*struct{ Body dismissedBody }, error) {
		p, err := noticeUser(ctx)
		if err != nil {
			return nil, err
		}
		list, err := s.Store.SetDismissedNotices(ctx, p, in.Body.Dismissed)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		return &struct{ Body dismissedBody }{Body: dismissedBody{Dismissed: list}}, nil
	})
}

// noticeUser is whose bell this is. The bell lists what GET /api/v1/status
// and GET /api/v1/alerts report, so it takes the same "read" scope.
func noticeUser(ctx context.Context) (string, error) {
	p, err := requireScope(ctx, "read")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(p.Actor) == "" {
		return "", huma.Error400BadRequest("no signed-in user")
	}
	return p.Actor, nil
}
