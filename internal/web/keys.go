package web

// API keys on the HTTP API, the routes that manage them, and MCP over HTTP.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"diskyard/internal/app"
	"diskyard/internal/mcp"
)

// principal is who a request acts as: a browser session or an API key.
type principal struct {
	actor string // as in the audit log: "admin", "sub:...", "key:<name>", "oauth:..."
	role  string
	via   string // "web" for a session; "api" or "mcp" for a key or token
	key   bool   // a bearer credential: an API key or an OAuth access token
	oauth bool   // an OAuth access token
	// session is the SHA-256 of the session cookie, for a session.
	session [32]byte
	// person is who the single sign-on provider signed in, for the routes
	// under /api/me/; nil for a key, an app token, the admin password and
	// every demo visitor.
	person *app.Person
}

type principalKey struct{}

// bearerToken returns the key of an "Authorization: Bearer <key>" header. ok
// is true whenever the Bearer scheme is used, even with nothing after it:
// that is a key that matches nothing, not a request without one. Other
// schemes (a reverse proxy's Basic sign-in, say) are not keys and leave the
// session cookie in charge.
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	return strings.TrimSpace(token), true
}

// principalOf authenticates a request to /api: by its bearer key when it has
// one, and then never by the cookie; else by the session cookie. On failure
// the response has been written.
func (s *Server) principalOf(w http.ResponseWriter, r *http.Request, via string) (principal, bool) {
	if _, ok := bearerToken(r); ok {
		return s.keyPrincipal(w, r, via)
	}
	sess, ok := s.sessionOf(r)
	if !ok {
		if s.oauthOn() {
			s.challenge(w, via, "", "")
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "Sign in first.")
		return principal{}, false
	}
	c, _ := r.Cookie(cookieName)
	return principal{actor: sess.actor, role: sess.role, via: "web", session: tokenKey(c.Value), person: sess.person}, true
}

// keyPrincipal authenticates a request by its bearer key. A key that matches
// nothing is 401 and counts towards the same kind of lockout as wrong
// passwords; while it holds, keys that match nothing are 429 and summed up
// in the audit log instead of a line each. A valid key is never locked out:
// guessing a 256-bit key is hopeless, so the lockout is there to bound the
// log, and a stranger sending junk must not stop the keys that work.
func (s *Server) keyPrincipal(w http.ResponseWriter, r *http.Request, via string) (principal, bool) {
	if s.Demo {
		s.challenge(w, via, "", "")
		writeError(w, http.StatusUnauthorized, "unauthorized", "This demo does not accept API keys.")
		return principal{}, false
	}
	token, _ := bearerToken(r)
	// An OAuth access token says what it is by its prefix, so only one
	// file is read.
	if strings.HasPrefix(token, app.OAuthAccessPrefix) {
		return s.oauthPrincipal(w, r, via, token)
	}
	info, found, err := s.App.AuthenticateKey(token, s.Now())
	if err != nil {
		s.fail(w, err)
		return principal{}, false
	}
	if found {
		return principal{actor: "key:" + info.Name, role: info.Role, via: via, key: true}, true
	}
	s.unknownToken(w, r, via, "The API key is not valid; it may have been revoked.")
	return principal{}, false
}

// unknownToken refuses a bearer credential that matches nothing: 401 below
// the lockout, 429 while it holds, with the audit lines bounded as for wrong
// passwords.
func (s *Server) unknownToken(w http.ResponseWriter, r *http.Request, via, msg string) {
	now := s.Now()
	ctx := app.WithActor(r.Context(), app.Actor{Name: "unknown key", Via: via})
	ok, wait, first, summary := s.keyThrottle.allow(now)
	if first {
		s.Log.Printf("API key from %s: throttled", s.clientAddr(r))
		s.App.RecordSession(ctx, "key.failed", "", "rate_limited")
	}
	if summary > 0 {
		s.Log.Printf("API keys: %d more attempts refused while throttled", summary)
		s.App.RecordSession(ctx, "key.failed", fmt.Sprintf("%d attempts", summary), "rate_limited")
	}
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests with keys that are not valid; wait a minute and try again.")
		return
	}
	s.keyThrottle.fail(now)
	s.Log.Printf("API key from %s: no such key", s.clientAddr(r))
	s.App.RecordSession(ctx, "key.failed", "", "unauthorized")
	s.challenge(w, via, "invalid_token", "")
	writeError(w, http.StatusUnauthorized, "unauthorized", msg)
}

// --- key management (an admin session only; see keyRoutes) ---

// demoNoKeys refuses the key routes in demo mode, where anyone is admin.
func (s *Server) demoNoKeys(w http.ResponseWriter) bool {
	if s.Demo {
		writeError(w, http.StatusForbidden, "forbidden", "API keys are not available in this demo.")
	}
	return s.Demo
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	if s.demoNoKeys(w) {
		return
	}
	keys, err := s.App.Keys()
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	if s.demoNoKeys(w) {
		return
	}
	var body struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}
	err := decode(w, r, &body)
	var key string
	var info app.KeyInfo
	if err == nil {
		key, info, err = s.App.CreateKey(r.Context(), body.Name, body.Role)
	}
	s.logResult("key create", body.Name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"key": key, "entry": info})
}

func (s *Server) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	if s.demoNoKeys(w) {
		return
	}
	id := r.PathValue("id")
	err := s.App.RevokeKey(r.Context(), id)
	s.logResult("key revoke", id, err)
	s.writeNoContent(w, err)
}

// --- MCP over HTTP ---

// handleMCP serves the Model Context Protocol on POST /mcp: one JSON-RPC
// message per request, one JSON reply, no event stream (the plain
// request-and-response form of the Streamable HTTP transport). Only a bearer
// key is accepted; the session cookie is not.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if s.Demo {
		writeError(w, http.StatusNotFound, app.CodeNotFound, "MCP over HTTP is not available in this demo.")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Send MCP messages with POST; this server offers no event stream.")
		return
	}
	// DNS rebinding: a page on another site whose name now points here
	// would send its own Origin. Clients that are not browsers send none.
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			s.Log.Printf("refused /mcp from origin %q", o)
			writeError(w, http.StatusForbidden, "forbidden", "Requests from another origin are refused.")
			return
		}
	}
	if _, ok := bearerToken(r); !ok {
		s.challenge(w, "mcp", "", "")
		msg := "MCP over HTTP needs an API key in an \"Authorization: Bearer\" header; an admin can create one with \"diskyard key add NAME\"."
		if s.oauthOn() {
			msg = "MCP over HTTP needs an access token or an API key in an \"Authorization: Bearer\" header. An MCP client that supports OAuth gets a token by itself once a person approves it; or an admin can create a key with \"diskyard key add NAME\"."
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", msg)
		return
	}
	p, ok := s.keyPrincipal(w, r, "mcp")
	if !ok {
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !mcp.SupportedProtocol(v) {
		writeRPCError(w, http.StatusBadRequest, mcp.CodeInvalidRequest, fmt.Sprintf("MCP-Protocol-Version %q is not supported.", v))
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, mcp.MaxLine+1))
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, mcp.CodeParse, "The request body could not be read.")
		return
	}
	if p.role != RoleAdmin && p.role != RoleViewer {
		s.Log.Printf("POST /mcp by a monitor key: forbidden")
		ctx := app.WithActor(r.Context(), app.Actor{Name: p.actor, Via: "mcp"})
		one, summary := s.requestRefusals.note(p.via+" "+p.actor, s.Now())
		if summary > 0 {
			s.App.RecordSession(ctx, "request", fmt.Sprintf("%d requests", summary), "forbidden")
		}
		if one {
			s.App.RecordSession(ctx, "request", "POST /mcp", "forbidden")
		}
		writeError(w, http.StatusForbidden, "forbidden", "This key is a monitor key: it can read only /api/health and /metrics, not MCP. Use a viewer or admin key.")
		return
	}
	srv := &mcp.Server{App: s.App, Version: s.Version, Log: s.Log}
	switch {
	case p.role != RoleAdmin && p.oauth:
		srv.ReadOnlyNote = "This app was approved as a viewer, which can only read; to change anything, a person must connect it again and approve it as admin."
	case p.role != RoleAdmin:
		srv.ReadOnlyNote = "The API key in use is a viewer key, which can only read; an admin key is needed to change anything."
	case !s.App.Sys.Cfg.MCPAllowChanges:
		srv.ReadOnlyNote = "Changes over MCP are turned off: a person can set \"mcp_allow_changes\": true in diskyard's config and restart it."
	default:
		srv.AllowChanges = true
	}
	ctx := app.WithActor(r.Context(), app.Actor{Name: p.actor, Via: "mcp"})
	reply := mcp.HandleMessage(ctx, srv, data, s.Log)
	if reply == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	status := http.StatusOK
	switch {
	case len(data) > mcp.MaxLine:
		status = http.StatusRequestEntityTooLarge
	case unanswerable(reply):
		status = http.StatusBadRequest
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(reply) // the status is sent; a failed write means the client left
}

// unanswerable reports whether reply is an error that could not be tied to a
// request (the id is null): a body that is not JSON or not one request.
func unanswerable(reply []byte) bool {
	var m struct {
		ID    json.RawMessage `json:"id"`
		Error *mcp.RPCError   `json:"error"`
	}
	return json.Unmarshal(reply, &m) == nil && m.Error != nil && string(m.ID) == "null"
}

func writeRPCError(w http.ResponseWriter, status, code int, msg string) {
	writeJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": nil, "error": mcp.RPCError{Code: code, Message: msg}})
}
