package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
)

// Who can get in and with what rights: local accounts, a caller's own
// password, API key scopes, connected assistants, the health endpoint and
// the MCP endpoints' authentication.

// isAPIPath reports paths a program calls rather than a browser page: an
// unknown one answers JSON 404, never the web app's HTML.
func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/") ||
		p == "/mcp" || strings.HasPrefix(p, "/mcp/") ||
		strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/") ||
		p == "/metrics"
}

// isMCPPath is the MCP endpoint: /api/v1/mcp, and /mcp where V1 served it.
func isMCPPath(p string) bool { return p == oauthMCPPath || p == v1MCPPath }

const v1MCPPath = "/mcp"

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "title": http.StatusText(status), "detail": msg})
}

// --- Read-only principals ---

// writeScopes are the scopes that allow some change.
var writeScopes = []string{"admin", "shares:write", "users:write", "storage:write", "jobs:run"}

// readOnly reports a principal that may change nothing: a viewer, a member,
// a read or monitor key.
func readOnly(p auth.Principal) bool {
	for _, sc := range writeScopes {
		if p.Can(sc) {
			return false
		}
	}
	return true
}

// readOnlyMutations are the only non-GET API calls a read-only principal may
// make: signing in again or out, previewing generated config, its own passwords, its own
// browser's alert subscription and test notification, the notices it put away
// in its own bell, and MCP (whose tools check scopes one by one).
var readOnlyMutations = map[string]bool{
	"POST /api/v1/auth/login":               true,
	"POST /api/v1/auth/setup":               true,
	"POST /api/v1/auth/logout":              true,
	"POST /api/v1/shares/preview":           true,
	"PUT /api/v1/me/password":               true,
	"PUT /api/v1/me/share-account/password": true,
	"POST /api/v1/push/subscribe":           true,
	"DELETE /api/v1/push/subscribe":         true,
	"POST /api/v1/push/test":                true,
	"PUT /api/v1/me/dismissed-notices":      true,
	"POST " + oauthMCPPath:                  true,
}

// readOnlyGuard refuses every other change by a read-only principal before
// any handler or input validation runs, so no route can forget the check.
// Each handler still checks its own scope as well.
func readOnlyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		p, ok := principalFrom(r.Context())
		if ok && strings.HasPrefix(r.URL.Path, "/api/") && readOnly(p) && !readOnlyMutations[r.Method+" "+r.URL.Path] {
			writeJSONError(w, http.StatusForbidden, "this account or key is read-only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- MCP endpoints ---

func (s *Server) registerMCPRoutes(r chi.Router) {
	for _, path := range []string{oauthMCPPath, v1MCPPath} {
		r.Post(path, s.handleMCP)
		// No server-initiated stream is offered (Streamable HTTP: GET is 405).
		r.Get(path, mcpMethodNotAllowed)
		r.Delete(path, mcpMethodNotAllowed)
	}
	r.Get("/.well-known/oauth-protected-resource"+v1MCPPath, s.handleOAuthProtectedResource)
}

func mcpMethodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", "POST")
	writeJSONError(w, http.StatusMethodNotAllowed, "this MCP endpoint takes JSON-RPC over POST and offers no event stream")
}

func (s *Server) handleMCP(w http.ResponseWriter, req *http.Request) {
	meta := s.oauthIssuer(req) + "/.well-known/oauth-protected-resource" + req.URL.Path
	p, ok := principalFrom(req.Context())
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+meta+`"`)
		writeJSONError(w, http.StatusUnauthorized, "a bearer token is required for MCP")
		return
	}
	if !p.Can("read") {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="read", resource_metadata="`+meta+`"`)
		writeJSONError(w, http.StatusForbidden, "this key cannot use MCP: it needs at least the read scope")
		return
	}
	s.MCP.ServeHTTP(w, req, p)
}

// monitorChallenge refuses a /metrics or health request: 401 with a bearer
// challenge for no credentials, 403 for credentials without the scope.
func (s *Server) monitorChallenge(w http.ResponseWriter, r *http.Request, authenticated bool) {
	if !authenticated {
		w.Header().Set("WWW-Authenticate", `Bearer realm="diskyard"`)
		writeJSONError(w, http.StatusUnauthorized, "send an API key with the monitor or read scope")
		return
	}
	writeJSONError(w, http.StatusForbidden, "this account or key cannot read monitoring data")
}

// --- Health ---

// HealthProblem is one active problem in the health answer.
type HealthProblem struct {
	Key     string `json:"key"`
	Source  string `json:"source"`
	Level   string `json:"level" enum:"degraded,failed"`
	Message string `json:"message"`
	Since   string `json:"since,omitempty"`
}

// HealthView is GET /api/health for a monitor key: the worst level of the
// active problems as the status.
type HealthView struct {
	Status    string          `json:"status" enum:"ok,degraded,failed"`
	Problems  []HealthProblem `json:"problems"`
	CheckedAt string          `json:"checkedAt"`
	Version   string          `json:"version"`
}

// handleHealth answers external monitors (Gatus, Uptime Kuma), as V1 did.
// Without credentials it only says the server is up; it names no problem.
// With a key holding monitor (or read) it gives ok, degraded or failed with
// the problems, and with ?strict=1 status 503 unless ok. strict=1 without a
// key is 401, so an unauthenticated probe learns nothing about the problems.
// The answer comes from the alert state the alert loop keeps: it never
// evaluates or sends notifications itself.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	strict := false
	switch r.URL.Query().Get("strict") {
	case "", "0":
	case "1":
		strict = true
	default:
		writeJSONError(w, http.StatusBadRequest, "strict must be 1 or 0")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	p, ok := principalFrom(r.Context())
	if !ok {
		if strict || r.Header.Get("Authorization") != "" {
			s.monitorChallenge(w, r, false)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"live": true})
		return
	}
	if !p.Can("monitor") {
		s.monitorChallenge(w, r, true)
		return
	}
	active, err := s.Store.ListAlerts(r.Context(), false)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read the alert state")
		return
	}
	v := HealthView{Status: "ok", Problems: []HealthProblem{}, CheckedAt: time.Now().UTC().Format(time.RFC3339), Version: s.Version}
	for _, a := range active {
		level := "degraded"
		if a.Level == "critical" {
			level = "failed"
			v.Status = "failed"
		} else if v.Status == "ok" {
			v.Status = "degraded"
		}
		v.Problems = append(v.Problems, HealthProblem{Key: a.Key, Source: a.Source, Level: level, Message: a.Message, Since: a.FirstSeen})
	}
	status := http.StatusOK
	if strict && v.Status != "ok" {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --- Accounts, own password, scopes, connected assistants ---

type AccountsOut struct {
	Body struct {
		Accounts []domain.Account `json:"accounts"`
	}
}

type AccountOut struct {
	Body domain.Account
}

type OKOut struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func okOut() *OKOut {
	o := &OKOut{}
	o.Body.OK = true
	return o
}

// conflictText is what a store.ErrConflict says about the clash, without the
// sentinel's own word in front.
func conflictText(err error) string {
	return strings.TrimPrefix(err.Error(), store.ErrConflict.Error()+": ")
}

func accountError(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("account not found")
	case errors.Is(err, store.ErrLastAdmin):
		return huma.Error409Conflict("this is the last admin account: create another admin, or an admin single sign-on rule, first")
	}
	if errors.As(err, new(auth.InputError)) {
		return huma.Error400BadRequest(err.Error())
	}
	return huma.Error500InternalServerError(err.Error())
}

func (s *Server) registerAccessOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listAccounts",
		Method:      http.MethodGet,
		Path:        "/api/v1/accounts",
		Summary:     "List local console accounts",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, _ *struct{}) (*AccountsOut, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		list, err := s.Store.ListAccounts(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &AccountsOut{}
		out.Body.Accounts = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createAccount",
		Method:      http.MethodPost,
		Path:        "/api/v1/accounts",
		Summary:     "Create a local console account (admin or viewer)",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name     string `json:"name" maxLength:"32"`
			Role     string `json:"role" enum:"admin,viewer"`
			Password string `json:"password" minLength:"8" maxLength:"256"`
		}
	}) (*AccountOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		a, err := s.Auth.CreateAccount(ctx, in.Body.Name, in.Body.Role, in.Body.Password)
		if err != nil {
			if strings.Contains(err.Error(), "already exists") {
				return nil, huma.Error409Conflict(err.Error())
			}
			return nil, accountError(err)
		}
		s.audit(ctx, p, "account.create", a.Name, "ok", "role="+a.Role)
		return &AccountOut{Body: a}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "updateAccount",
		Method:      http.MethodPut,
		Path:        "/api/v1/accounts/{name}",
		Summary:     "Change a local account's role (applies to its open sessions at once)",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Body struct {
			Role string `json:"role" enum:"admin,viewer"`
		}
	}) (*OKOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if err := s.Auth.SetAccountRole(ctx, in.Name, in.Body.Role); err != nil {
			return nil, accountError(err)
		}
		s.audit(ctx, p, "account.role", in.Name, "ok", "role="+in.Body.Role)
		return okOut(), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "resetAccountPassword",
		Method:      http.MethodPut,
		Path:        "/api/v1/accounts/{name}/password",
		Summary:     "Set a local account's password; signs it out everywhere and disconnects the assistants it approved",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Body struct {
			Password string `json:"password" minLength:"8" maxLength:"256"`
		}
	}) (*OKOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		// Resetting your own password keeps the session you are using.
		var keep []byte
		if p.AuthMethod == "password" && p.Actor == in.Name {
			keep = p.SessionHash
		}
		if err := s.Auth.SetAccountPassword(ctx, in.Name, in.Body.Password, false, keep); err != nil {
			return nil, accountError(err)
		}
		s.audit(ctx, p, "account.password", in.Name, "ok", "reset; sessions and assistants revoked; from "+clientIPFrom(ctx))
		return okOut(), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteAccount",
		Method:      http.MethodDelete,
		Path:        "/api/v1/accounts/{name}",
		Summary:     "Remove a local account, its sessions and the assistants it approved",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*OKOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if err := s.Auth.DeleteAccount(ctx, in.Name); err != nil {
			return nil, accountError(err)
		}
		s.audit(ctx, p, "account.delete", in.Name, "ok", "")
		return okOut(), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "changeOwnPassword",
		Method:      http.MethodPut,
		Path:        "/api/v1/me/password",
		Summary:     "Change your own local password; your other sessions and connected assistants are revoked",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			CurrentPassword string `json:"currentPassword" minLength:"1" maxLength:"256"`
			Password        string `json:"password" minLength:"8" maxLength:"256"`
		}
	}) (*OKOut, error) {
		p, err := requireScope(ctx, "")
		if err != nil {
			return nil, err
		}
		if p.AuthMethod != "password" {
			return nil, huma.Error400BadRequest("only an account that signs in with a password has one to change")
		}
		ip := clientIPFrom(ctx)
		if err := s.Auth.ChangeOwnPassword(ctx, ip, p.Actor, in.Body.CurrentPassword, in.Body.Password, p.SessionHash); err != nil {
			s.audit(ctx, p, "account.password", p.Actor, "denied", "from "+ip+": "+err.Error())
			if errors.Is(err, auth.ErrThrottled) {
				return nil, huma.Error429TooManyRequests(err.Error())
			}
			if errors.Is(err, auth.ErrBadCredentials) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, accountError(err)
		}
		s.audit(ctx, p, "account.password", p.Actor, "ok", "changed; other sessions and assistants revoked; from "+ip)
		return okOut(), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "listAPIKeyScopes",
		Method:      http.MethodGet,
		Path:        "/api/v1/keys/scopes",
		Summary:     "List the scopes an API key can carry, with what each allows",
		Tags:        []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Scopes []domain.APIScope `json:"scopes"`
		}
	}, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		out := &struct {
			Body struct {
				Scopes []domain.APIScope `json:"scopes"`
			}
		}{}
		out.Body.Scopes = domain.APIScopes
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "listConnectedApps",
		Method:      http.MethodGet,
		Path:        "/api/v1/oauth/apps",
		Summary:     "List assistants connected through OAuth",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Apps []store.OAuthGrant `json:"apps"`
		}
	}, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		list, err := s.Store.ListOAuthGrants(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Apps []store.OAuthGrant `json:"apps"`
			}
		}{}
		out.Body.Apps = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "revokeConnectedApp",
		Method:      http.MethodDelete,
		Path:        "/api/v1/oauth/apps/{id}",
		Summary:     "Disconnect an assistant: its access and refresh tokens stop working at once",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*OKOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if err := s.Store.DeleteOAuthGrant(ctx, in.ID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, huma.Error404NotFound("connected app not found")
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "oauth.revoke", in.ID, "ok", "")
		return okOut(), nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "listSSOUsers",
		Method:      http.MethodGet,
		Path:        "/api/v1/sso-users",
		Summary:     "List people who signed in through single sign-on",
		Tags:        []string{"Access"},
	}, func(ctx context.Context, _ *struct{}) (*SSOUsersOut, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		list, err := s.Store.ListSSOUsers(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &SSOUsersOut{}
		out.Body.Users = list
		return out, nil
	})

	s.registerSSOUserAction(api, "signOutSSOUser", "sign-out",
		"Sign a single sign-on user out everywhere and disconnect the assistants they approved; they can sign in again",
		func(ctx context.Context, p auth.Principal, u domain.SSOUser, self bool) error {
			// Signing yourself out elsewhere keeps the browser you are using.
			var keep []byte
			if self {
				keep = p.SessionHash
			}
			return s.Store.RevokeSSOUser(ctx, u.ID, false, keep)
		})
	s.registerSSOUserAction(api, "blockSSOUser", "block",
		"Block a single sign-on user: signed out everywhere, assistants disconnected, and refused until unblocked",
		func(ctx context.Context, _ auth.Principal, u domain.SSOUser, self bool) error {
			if self {
				return huma.Error409Conflict("you cannot block yourself")
			}
			return s.Store.RevokeSSOUser(ctx, u.ID, true, nil)
		})
	s.registerSSOUserAction(api, "unblockSSOUser", "unblock",
		"Let a blocked single sign-on user sign in again",
		func(ctx context.Context, _ auth.Principal, u domain.SSOUser, _ bool) error {
			return s.Store.UnblockSSOUser(ctx, u.ID)
		})
}

type SSOUsersOut struct {
	Body struct {
		Users []domain.SSOUser `json:"users"`
	}
}

// registerSSOUserAction adds POST /api/v1/sso-users/{id}/<verb> for
// administrators. self says the caller is the person acted on.
func (s *Server) registerSSOUserAction(api huma.API, id, verb, summary string, act func(ctx context.Context, p auth.Principal, u domain.SSOUser, self bool) error) {
	huma.Register(api, huma.Operation{
		OperationID: id,
		Method:      http.MethodPost,
		Path:        "/api/v1/sso-users/{id}/" + verb,
		Summary:     summary,
		Tags:        []string{"Access"},
	}, func(ctx context.Context, in *struct {
		ID int64 `path:"id"`
	}) (*OKOut, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		u, err := s.Store.GetSSOUser(ctx, in.ID)
		if err == nil {
			err = act(ctx, p, u, p.AuthMethod == "oidc" && p.Actor == u.Name)
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil, huma.Error404NotFound("single sign-on user not found")
		}
		if err != nil {
			var se huma.StatusError
			if errors.As(err, &se) {
				return nil, err
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "sso_user."+strings.ReplaceAll(verb, "-", "_"), u.Name, "ok", "from "+clientIPFrom(ctx))
		return okOut(), nil
	})
}
