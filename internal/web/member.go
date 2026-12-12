package web

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strings"

	"diskyard/internal/domain"

	"github.com/danielgtaylor/huma/v2"
)

type UserLinkOut struct {
	Body struct {
		ShareUser string `json:"shareUser"`
		Email     string `json:"email"`
	}
}

type ShareAccountOut struct {
	Body struct {
		Linked    bool   `json:"linked"`
		ShareUser string `json:"shareUser"`
		Email     string `json:"email"`
	}
}

type SelfPasswordOut struct {
	Body struct {
		OK        bool   `json:"ok"`
		ShareUser string `json:"shareUser"`
	}
}

// registerMemberOps registers admin user-email linking and member self-service
// share account endpoints on the OpenAPI 3.1 router.
func (s *Server) registerMemberOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "linkUserEmail",
		Method:      http.MethodPut,
		Path:        "/api/v1/users/{name}/link",
		Summary:     "Link a Samba share user to an SSO email address",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Body struct {
			Email string `json:"email"`
		}
	}) (*UserLinkOut, error) {
		p, err := requireScope(ctx, "users:write")
		if err != nil {
			return nil, err
		}
		if !domain.UserNameRe.MatchString(in.Name) {
			return nil, huma.Error400BadRequest("invalid share username")
		}
		email, err := validateLinkEmail(in.Body.Email)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		users, err := s.Host.ListUsers(ctx)
		if err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		found := false
		for _, u := range users {
			if u.Name == in.Name {
				found = true
				break
			}
		}
		if !found {
			return nil, huma.Error404NotFound("share user not found")
		}
		if err := s.Store.SetUserLink(ctx, in.Name, email); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return nil, huma.Error409Conflict("email is already linked to another share user")
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "user.link", in.Name, "ok", email)
		if s.Events != nil {
			s.Events.Publish("users")
		}
		out := &UserLinkOut{}
		out.Body.ShareUser = in.Name
		out.Body.Email = email
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "unlinkUserEmail",
		Method:      http.MethodDelete,
		Path:        "/api/v1/users/{name}/link",
		Summary:     "Unlink a share user from its SSO email address",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "users:write")
		if err != nil {
			return nil, err
		}
		if !domain.UserNameRe.MatchString(in.Name) {
			return nil, huma.Error400BadRequest("invalid share username")
		}
		if err := s.Store.DeleteUserLink(ctx, in.Name); err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "user.unlink", in.Name, "ok", "")
		if s.Events != nil {
			s.Events.Publish("users")
		}
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getMyShareAccount",
		Method:      http.MethodGet,
		Path:        "/api/v1/me/share-account",
		Summary:     "Get the Samba share account linked to the current authenticated user",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, _ *struct{}) (*ShareAccountOut, error) {
		p, err := requireScope(ctx, "")
		if err != nil {
			return nil, err
		}
		shareUser, linkedEmail, linked, err := s.lookupLinkedShareUser(ctx, p.Actor)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &ShareAccountOut{}
		out.Body.Linked = linked
		out.Body.ShareUser = shareUser
		if linked {
			out.Body.Email = linkedEmail
		} else if strings.Contains(p.Actor, "@") {
			out.Body.Email = strings.TrimSpace(p.Actor)
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setMyShareAccountPassword",
		Method:      http.MethodPut,
		Path:        "/api/v1/me/share-account/password",
		Summary:     "Change the Samba password of the caller's linked share account",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Password string `json:"password"`
		}
	}) (*SelfPasswordOut, error) {
		p, err := requireScope(ctx, "")
		if err != nil {
			return nil, err
		}
		if err := domain.ValidatePassword(in.Body.Password); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		shareUser, _, linked, err := s.lookupLinkedShareUser(ctx, p.Actor)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if !linked {
			s.audit(ctx, p, "member.passwd", "", "denied", "no linked share account")
			return nil, huma.Error404NotFound("no share account linked to your login")
		}
		if err := s.Host.SetUserPassword(ctx, shareUser, in.Body.Password); err != nil {
			s.audit(ctx, p, "member.passwd", shareUser, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "member.passwd", shareUser, "ok", "self-service")
		out := &SelfPasswordOut{}
		out.Body.OK = true
		out.Body.ShareUser = shareUser
		return out, nil
	})
}

func (s *Server) lookupLinkedShareUser(ctx context.Context, actor string) (shareUser, email string, linked bool, err error) {
	actor = strings.TrimSpace(actor)
	if actor == "" || !strings.Contains(actor, "@") {
		return "", "", false, nil
	}
	links, err := s.Store.ListUserLinks(ctx)
	if err != nil {
		return "", "", false, err
	}
	for u, e := range links {
		if strings.EqualFold(strings.TrimSpace(e), actor) {
			return u, e, true, nil
		}
	}
	return "", "", false, nil
}

func validateLinkEmail(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("email cannot contain control characters")
		}
	}
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > 254 {
		return "", errors.New("email must be 1-254 characters")
	}
	for _, r := range email {
		if r <= 0x20 || r == 0x7f {
			return "", errors.New("email cannot contain whitespace or control characters")
		}
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || !strings.EqualFold(addr.Address, email) {
		return "", errors.New("invalid email address")
	}
	local, host, ok := strings.Cut(email, "@")
	if !ok || local == "" || host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return "", errors.New("invalid email address")
	}
	return email, nil
}
