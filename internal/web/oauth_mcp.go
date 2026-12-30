package web

// OAuth 2.0 authorization code + PKCE (S256) for remote MCP assistants.
//
// An assistant discovers this server (RFC 9728 protected resource metadata,
// RFC 8414 authorization server metadata), registers itself (RFC 7591), and
// sends a Diskyard administrator's browser to /oauth/authorize. The admin,
// signed in to the web console with their normal session, approves or denies
// on a consent page. The assistant redeems the single-use code with its PKCE
// verifier at /oauth/token and receives an access token valid for an hour on
// the MCP endpoint only, plus a rotating refresh token. Each approval is a
// grant listed under System → Connected apps, where it can be revoked; it ends
// after a year, when the approving account's password changes, or when the
// account is removed. Clients, codes and grants are in SQLite
// (internal/store/oauth_mcp.go, internal/store/access.go).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/go-chi/chi/v5"
)

const (
	oauthMaxBody          = 16 << 10
	oauthMaxClientName    = 100
	oauthMaxRedirectURI   = 2000
	oauthMaxRedirects     = 10
	oauthMaxRedirectBytes = 4000
	oauthMaxState         = 2048
	oauthMaxResource      = 2000
	oauthCSRFCookie       = "diskyard_oauth_csrf"
	oauthCSRFLifetime     = 10 * time.Minute
	// Registration is unauthenticated, so it is rate limited per client
	// address and over all addresses.
	oauthRegisterPerMinute    = 10
	oauthRegisterPerMinuteAll = 60
	oauthLimiterMaxAddrs      = 4096
	// oauthMCPPath is the protected resource: the MCP JSON-RPC endpoint.
	oauthMCPPath = "/api/v1/mcp"
)

var (
	oauthChallengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
	oauthVerifierRe  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	// oauthScopes is every scope an assistant may request, in display order.
	oauthScopes = []string{"read", "admin"}
)

// oauthMCPState is per-Server mutable state, kept beside the Server so the
// Server struct itself is untouched.
type oauthMCPState struct {
	register oauthRateLimit
}

var oauthMCPStates sync.Map // *Server -> *oauthMCPState

func (s *Server) oauthMCP() *oauthMCPState {
	st, _ := oauthMCPStates.LoadOrStore(s, &oauthMCPState{})
	return st.(*oauthMCPState)
}

// oauthRateLimit counts events in a sliding minute per address and overall.
type oauthRateLimit struct {
	mu  sync.Mutex
	all []time.Time
	by  map[string][]time.Time
}

func recentMinute(events []time.Time, now time.Time) []time.Time {
	out := events[:0]
	for _, t := range events {
		if now.Sub(t) < time.Minute && !now.Before(t) {
			out = append(out, t)
		}
	}
	return out
}

func (l *oauthRateLimit) allow(now time.Time, addr string, perAddr, global int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.by == nil || len(l.by) >= oauthLimiterMaxAddrs {
		l.by = map[string][]time.Time{}
	}
	mine := recentMinute(l.by[addr], now)
	l.all = recentMinute(l.all, now)
	if len(mine) >= perAddr || len(l.all) >= global {
		l.by[addr] = mine
		return false
	}
	l.by[addr] = append(mine, now)
	l.all = append(l.all, now)
	return true
}

// RegisterOAuthMCPRoutes mounts discovery, registration, consent and token
// endpoints on r.
func (s *Server) RegisterOAuthMCPRoutes(r chi.Router) {
	r.Get("/.well-known/oauth-protected-resource", s.handleOAuthProtectedResource)
	r.Get("/.well-known/oauth-protected-resource"+oauthMCPPath, s.handleOAuthProtectedResource)
	r.Get("/.well-known/oauth-authorization-server", s.handleOAuthServerMetadata)
	r.Post("/oauth/register", s.handleOAuthRegister)
	r.Get("/oauth/authorize", s.handleOAuthAuthorizeGet)
	r.Post("/oauth/authorize", s.handleOAuthAuthorizePost)
	r.Post("/oauth/token", s.handleOAuthToken)
	for _, p := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource" + oauthMCPPath,
		"/.well-known/oauth-authorization-server",
		"/oauth/register",
		"/oauth/token",
	} {
		r.Options(p, func(w http.ResponseWriter, _ *http.Request) {
			oauthCORS(w)
			w.WriteHeader(http.StatusNoContent)
		})
	}
}

// registerOAuthMCPRoutes is the hook buildRouter calls.
func (s *Server) registerOAuthMCPRoutes(r chi.Router) { s.RegisterOAuthMCPRoutes(r) }

// oauthCORS lets browser-based clients read discovery, registration and
// token responses. Never with credentials: no cookie is involved.
func oauthCORS(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
	h.Set("Access-Control-Max-Age", "600")
}

// oauthIssuer is the configured public URL, or else the origin the request
// arrived on.
func (s *Server) oauthIssuer(r *http.Request) string {
	if cfg, err := s.Store.GetConfig(r.Context()); err == nil && cfg.PublicURL != "" {
		if u, err := url.Parse(strings.TrimSpace(cfg.PublicURL)); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil {
			return strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/")
		}
	}
	scheme := "http"
	if r.TLS != nil || s.SecureCookies {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func writeOAuthJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthJSONErr(w http.ResponseWriter, status int, code, desc string) {
	writeOAuthJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

// --- discovery ---

func (s *Server) handleOAuthProtectedResource(w http.ResponseWriter, r *http.Request) {
	oauthCORS(w)
	iss := s.oauthIssuer(r)
	resource := iss + oauthMCPPath
	if strings.HasSuffix(r.URL.Path, "/oauth-protected-resource"+v1MCPPath) {
		resource = iss + v1MCPPath
	}
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"resource":                 resource,
		"authorization_servers":    []string{iss},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         oauthScopes,
		"resource_name":            "Diskyard",
	})
}

func (s *Server) handleOAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	oauthCORS(w)
	iss := s.oauthIssuer(r)
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         iss,
		"authorization_endpoint":                         iss + "/oauth/authorize",
		"token_endpoint":                                 iss + "/oauth/token",
		"registration_endpoint":                          iss + "/oauth/register",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"scopes_supported":                               oauthScopes,
		"authorization_response_iss_parameter_supported": true,
	})
}

// --- validation ---

// printableNoSpace reports whether s is printable ASCII without spaces, so no
// control character, newline or look-alike can hide in a URL a person reads.
func printableNoSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// checkOAuthRedirectURI accepts https to any host, or plain http to this
// machine (localhost, 127.0.0.1, [::1]) as native apps use. Nothing else: no
// javascript:, data: or custom schemes, no fragment, no credentials.
func checkOAuthRedirectURI(raw string) error {
	const allowed = "must be https, or http to localhost, 127.0.0.1 or [::1]"
	if raw == "" || len(raw) > oauthMaxRedirectURI || !printableNoSpace(raw) {
		return fmt.Errorf("redirect URI must be an absolute URL of at most %d printable characters", oauthMaxRedirectURI)
	}
	if strings.Contains(raw, "#") {
		return errors.New("redirect URI must not contain a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("redirect URI %q is not an absolute URL without credentials", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Scheme != "https" {
			return fmt.Errorf("redirect URI %q %s", raw, allowed)
		}
	case "http":
		if u.Scheme != "http" || !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("redirect URI %q %s", raw, allowed)
		}
	default:
		return fmt.Errorf("redirect URI %q %s", raw, allowed)
	}
	return nil
}

// matchOAuthRedirectURI reports whether presented is one of the registered
// redirect URIs: byte-for-byte, except that a loopback http redirect may use
// any port (RFC 8252 §7.3), since native apps pick a free port per run.
func matchOAuthRedirectURI(registered []string, presented string) bool {
	if checkOAuthRedirectURI(presented) != nil {
		return false
	}
	p, _ := url.Parse(presented)
	for _, reg := range registered {
		if reg == presented {
			return true
		}
		u, err := url.Parse(reg)
		if err != nil || u.Scheme != "http" || p.Scheme != "http" || !isLoopbackHost(u.Hostname()) {
			continue
		}
		if u.Hostname() == p.Hostname() && u.EscapedPath() == p.EscapedPath() && u.RawQuery == p.RawQuery && u.ForceQuery == p.ForceQuery {
			return true
		}
	}
	return false
}

// checkOAuthClientName accepts a name a person can be shown: 1-100
// characters, no control or invisible formatting characters (no
// right-to-left override to disguise it).
func checkOAuthClientName(name string) error {
	if !utf8.ValidString(name) || strings.TrimSpace(name) != name || name == "" || utf8.RuneCountInString(name) > oauthMaxClientName {
		return fmt.Errorf("client_name must be 1-%d characters without leading or trailing spaces", oauthMaxClientName)
	}
	for _, r := range name {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("client_name must not contain control or formatting characters")
		}
	}
	return nil
}

// parseOAuthScope returns the requested scopes (default read), or ok=false
// for anything outside read/admin.
func parseOAuthScope(raw string) ([]string, bool) {
	if len(raw) > 200 {
		return nil, false
	}
	want := map[string]bool{}
	for _, sc := range strings.Fields(raw) {
		if sc != "read" && sc != "admin" {
			return nil, false
		}
		want[sc] = true
	}
	if len(want) == 0 {
		want["read"] = true
	}
	out := make([]string, 0, len(want))
	for _, sc := range oauthScopes {
		if want[sc] {
			out = append(out, sc)
		}
	}
	return out, true
}

// --- registration (RFC 7591), public clients only ---

func (s *Server) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	oauthCORS(w)
	if !s.oauthMCP().register.allow(time.Now(), oauthLimitKey(clientIPFrom(r.Context())), oauthRegisterPerMinute, oauthRegisterPerMinuteAll) {
		w.Header().Set("Retry-After", "60")
		oauthJSONErr(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many client registrations. Try again in a minute.")
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_client_metadata", "Send the client metadata as application/json.")
		return
	}
	var body struct {
		ClientName    string   `json:"client_name"`
		RedirectURIs  []string `json:"redirect_uris"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
		GrantTypes    []string `json:"grant_types"`
		ResponseTypes []string `json:"response_types"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, oauthMaxBody))
	if err := dec.Decode(&body); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			oauthJSONErr(w, http.StatusRequestEntityTooLarge, "invalid_client_metadata", "The client metadata is too large.")
			return
		}
		oauthJSONErr(w, http.StatusBadRequest, "invalid_client_metadata", "The client metadata is not valid JSON of the expected types.")
		return
	}
	if _, err := dec.Token(); err != io.EOF {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_client_metadata", "Unexpected data after the client metadata.")
		return
	}
	if body.GrantTypes != nil && !slices.Contains(body.GrantTypes, "authorization_code") {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_client_metadata", "grant_types must include authorization_code.")
		return
	}
	if body.ResponseTypes != nil && !slices.Contains(body.ResponseTypes, "code") {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_client_metadata", "response_types must include code.")
		return
	}
	if len(body.RedirectURIs) == 0 || len(body.RedirectURIs) > oauthMaxRedirects {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("redirect_uris must list 1-%d URIs.", oauthMaxRedirects))
		return
	}
	total := 0
	for _, u := range body.RedirectURIs {
		if err := checkOAuthRedirectURI(u); err != nil {
			oauthJSONErr(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
		total += len(u)
	}
	if total > oauthMaxRedirectBytes {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("redirect_uris may hold at most %d characters together.", oauthMaxRedirectBytes))
		return
	}
	if body.ClientName == "" {
		body.ClientName = "Unnamed assistant"
	}
	if err := checkOAuthClientName(body.ClientName); err != nil {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}
	c, err := s.Store.CreateOAuthClient(r.Context(), body.ClientName, body.RedirectURIs)
	if err != nil {
		oauthJSONErr(w, http.StatusInternalServerError, "server_error", "Could not register the client.")
		return
	}
	issued := time.Now().Unix()
	if t, err := time.Parse(time.RFC3339Nano, c.CreatedAt); err == nil {
		issued = t.Unix()
	}
	// Public client: no secret. A requested secret-based auth method is
	// replaced with none, as RFC 7591 §3.2.1 allows.
	writeOAuthJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ClientID,
		"client_id_issued_at":        issued,
		"client_name":                c.ClientName,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// oauthLimitKey counts IPv6 clients by /64, which one host commonly holds.
func oauthLimitKey(ip string) string {
	a, ok := parseIP(ip)
	if !ok {
		return ip
	}
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}

// --- authorization ---

// oauthAuthRequest is a validated authorization request.
type oauthAuthRequest struct {
	Client        store.OAuthClient
	RedirectURI   string
	State         string
	CodeChallenge string
	Scopes        []string
	Resource      string
}

// oauthAuthError is a refusal of an authorization request. Redirect is false
// until client_id and redirect_uri are verified: before that the error is
// shown to the person and never sent to an unverified URI.
type oauthAuthError struct {
	Redirect bool
	Code     string
	Desc     string
}

// parseOAuthAuthRequest validates the authorization parameters in v. The
// client and its redirect URI are checked first.
func (s *Server) parseOAuthAuthRequest(ctx context.Context, v url.Values) (oauthAuthRequest, *oauthAuthError) {
	var req oauthAuthRequest
	clientID := v.Get("client_id")
	if clientID == "" || len(clientID) > 100 {
		return req, &oauthAuthError{Code: "invalid_request", Desc: "The request has no valid client_id."}
	}
	c, err := s.Store.GetOAuthClient(ctx, clientID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return req, &oauthAuthError{Code: "invalid_client", Desc: "This assistant is not registered with Diskyard (unknown client_id). Ask it to connect again."}
		}
		return req, &oauthAuthError{Code: "server_error", Desc: "Could not look up the client."}
	}
	req.Client = c
	redirect := v.Get("redirect_uri")
	if redirect == "" || !matchOAuthRedirectURI(c.RedirectURIs, redirect) {
		return req, &oauthAuthError{Code: "invalid_request", Desc: "The redirect_uri is missing or is not one this assistant registered."}
	}
	req.RedirectURI = redirect
	// From here on errors go back to the verified redirect URI.
	state := v.Get("state")
	if len(state) > oauthMaxState {
		return req, &oauthAuthError{Redirect: true, Code: "invalid_request", Desc: "state is too long."}
	}
	req.State = state
	if v.Get("response_type") != "code" {
		return req, &oauthAuthError{Redirect: true, Code: "unsupported_response_type", Desc: "Only response_type=code is supported."}
	}
	if v.Get("code_challenge_method") != "S256" {
		return req, &oauthAuthError{Redirect: true, Code: "invalid_request", Desc: "PKCE with code_challenge_method=S256 is required."}
	}
	if !oauthChallengeRe.MatchString(v.Get("code_challenge")) {
		return req, &oauthAuthError{Redirect: true, Code: "invalid_request", Desc: "code_challenge must be 43-128 base64url characters."}
	}
	req.CodeChallenge = v.Get("code_challenge")
	scopes, ok := parseOAuthScope(v.Get("scope"))
	if !ok {
		return req, &oauthAuthError{Redirect: true, Code: "invalid_scope", Desc: "Only the scopes read and admin are supported."}
	}
	req.Scopes = scopes
	if res := v.Get("resource"); len(res) > oauthMaxResource || (res != "" && !printableNoSpace(res)) {
		return req, &oauthAuthError{Redirect: true, Code: "invalid_target", Desc: "resource is not a valid URL."}
	}
	req.Resource = v.Get("resource")
	return req, nil
}

// oauthRedirect builds redirectURI with params added to its query.
func oauthRedirect(redirectURI string, params map[string]string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Server) oauthFail(w http.ResponseWriter, r *http.Request, req oauthAuthRequest, e *oauthAuthError) {
	if e.Redirect {
		http.Redirect(w, r, oauthRedirect(req.RedirectURI, map[string]string{
			"error": e.Code, "error_description": e.Desc, "state": req.State, "iss": s.oauthIssuer(r),
		}), http.StatusFound)
		return
	}
	status := http.StatusBadRequest
	if e.Code == "server_error" {
		status = http.StatusInternalServerError
	}
	renderOAuthPage(w, status, oauthPageData{Title: "Cannot authorize this assistant", Message: e.Desc})
}

// oauthConsentPrincipal is the signed-in browser user: a session cookie, not
// an API key. ok is false when nobody is signed in.
func oauthConsentPrincipal(r *http.Request) (auth.Principal, string, bool) {
	p, ok := principalFrom(r.Context())
	if !ok || p.AuthMethod == "apikey" || r.Header.Get("Authorization") != "" {
		return auth.Principal{}, "", false
	}
	c, err := r.Cookie(auth.CookieName)
	if err != nil || c.Value == "" {
		return auth.Principal{}, "", false
	}
	return p, c.Value, true
}

// oauthCSRFBinding ties a consent form to the browser session: the cookie
// holds a hash of the session token and the form's nonce, so a forged form
// would need both the nonce cookie and the victim's session token.
func oauthCSRFBinding(session, nonce string) string {
	sum := sha256.Sum256([]byte("diskyard-oauth-consent\x00" + session + "\x00" + nonce))
	return hex.EncodeToString(sum[:])
}

func (s *Server) handleOAuthAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	req, aerr := s.parseOAuthAuthRequest(r.Context(), r.URL.Query())
	if aerr != nil {
		s.oauthFail(w, r, req, aerr)
		return
	}
	p, session, signedIn := oauthConsentPrincipal(r)
	if !signedIn {
		renderOAuthPage(w, http.StatusUnauthorized, oauthPageData{
			Title:      "Sign in to Diskyard",
			Message:    fmt.Sprintf("%q wants to connect to this Diskyard server. Sign in as a Diskyard administrator in this browser, then come back to this page to approve or deny it.", req.Client.ClientName),
			SignIn:     true,
			ReturnPath: r.URL.RequestURI(),
		})
		return
	}
	if !p.Can("admin") {
		renderOAuthPage(w, http.StatusForbidden, oauthPageData{
			Title:   "Administrator required",
			Message: fmt.Sprintf("You are signed in as %s, but only a Diskyard administrator can connect an assistant.", p.Actor),
		})
		return
	}
	nb := make([]byte, 32)
	if _, err := rand.Read(nb); err != nil {
		renderOAuthPage(w, http.StatusInternalServerError, oauthPageData{Title: "Error", Message: "Could not start the consent."})
		return
	}
	nonce := base64.RawURLEncoding.EncodeToString(nb)
	http.SetCookie(w, &http.Cookie{
		Name:     oauthCSRFCookie,
		Value:    oauthCSRFBinding(session, nonce),
		Path:     "/oauth/authorize",
		MaxAge:   int(oauthCSRFLifetime.Seconds()),
		HttpOnly: true,
		Secure:   s.SecureCookies,
		SameSite: http.SameSiteStrictMode,
	})
	// The approve/deny POST answers with a redirect to the client, which
	// CSP form-action also governs: allow exactly that origin.
	w.Header().Set("Content-Security-Policy", consentCSP(req.RedirectURI))
	var scopes []oauthScopeView
	for _, sc := range req.Scopes {
		scopes = append(scopes, oauthScopeView{Name: sc, Desc: oauthScopeDesc[sc]})
	}
	redirectHost := req.RedirectURI
	if u, err := url.Parse(req.RedirectURI); err == nil {
		redirectHost = u.Scheme + "://" + u.Host
	}
	renderOAuthPage(w, http.StatusOK, oauthPageData{
		Title:        "Connect an assistant",
		Consent:      true,
		ClientName:   req.Client.ClientName,
		ClientID:     req.Client.ClientID,
		RedirectHost: redirectHost,
		Actor:        p.Actor,
		Scopes:       scopes,
		Admin:        slices.Contains(req.Scopes, "admin"),
		Hidden: []oauthHidden{
			{"client_id", req.Client.ClientID},
			{"redirect_uri", req.RedirectURI},
			{"response_type", "code"},
			{"code_challenge", req.CodeChallenge},
			{"code_challenge_method", "S256"},
			{"scope", strings.Join(req.Scopes, " ")},
			{"state", req.State},
			{"resource", req.Resource},
			{"csrf", nonce},
		},
	})
}

// consentCSP is the default policy with form-action widened to the redirect
// URI's origin. CSP host sources cannot name an IPv6 literal, so [::1] falls
// back to the http: scheme (only loopback http redirects are ever accepted).
func consentCSP(redirectURI string) string {
	target := ""
	if u, err := url.Parse(redirectURI); err == nil {
		if strings.Contains(u.Hostname(), ":") {
			target = "http:"
		} else {
			target = u.Scheme + "://" + u.Host
		}
	}
	return strings.Replace(contentSecurityPolicy, "form-action 'self'", "form-action 'self' "+target, 1)
}

func (s *Server) handleOAuthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBody)
	if err := r.ParseForm(); err != nil {
		renderOAuthPage(w, http.StatusBadRequest, oauthPageData{Title: "Cannot authorize this assistant", Message: "The consent form could not be read."})
		return
	}
	p, session, signedIn := oauthConsentPrincipal(r)
	if !signedIn || !p.Can("admin") {
		renderOAuthPage(w, http.StatusForbidden, oauthPageData{Title: "Administrator required", Message: "Only a signed-in Diskyard administrator can connect an assistant."})
		return
	}
	nonce := r.PostForm.Get("csrf")
	c, err := r.Cookie(oauthCSRFCookie)
	if nonce == "" || err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(oauthCSRFBinding(session, nonce))) != 1 {
		s.audit(r.Context(), p, "oauth.authorize", r.PostForm.Get("client_id"), "denied", "consent form failed the CSRF check")
		renderOAuthPage(w, http.StatusForbidden, oauthPageData{Title: "Consent expired", Message: "This consent form is no longer valid. Go back to the assistant and connect again."})
		return
	}
	// The nonce is spent: drop the cookie from the browser.
	http.SetCookie(w, &http.Cookie{Name: oauthCSRFCookie, Value: "", Path: "/oauth/authorize", MaxAge: -1, HttpOnly: true, Secure: s.SecureCookies, SameSite: http.SameSiteStrictMode})
	req, aerr := s.parseOAuthAuthRequest(r.Context(), r.PostForm)
	if aerr != nil {
		s.oauthFail(w, r, req, aerr)
		return
	}
	iss := s.oauthIssuer(r)
	switch r.PostForm.Get("decision") {
	case "approve":
	case "deny":
		s.audit(r.Context(), p, "oauth.authorize", req.Client.ClientName, "denied", "client_id="+req.Client.ClientID)
		http.Redirect(w, r, oauthRedirect(req.RedirectURI, map[string]string{
			"error": "access_denied", "error_description": "The administrator denied the request.", "state": req.State, "iss": iss,
		}), http.StatusFound)
		return
	default:
		renderOAuthPage(w, http.StatusBadRequest, oauthPageData{Title: "Cannot authorize this assistant", Message: "Choose Approve or Deny."})
		return
	}
	code, err := s.Store.CreateOAuthCode(r.Context(), store.OAuthCode{
		ClientID:      req.Client.ClientID,
		RedirectURI:   req.RedirectURI,
		CodeChallenge: req.CodeChallenge,
		Scopes:        req.Scopes,
		Actor:         p.Actor,
	})
	if err != nil {
		s.oauthFail(w, r, req, &oauthAuthError{Redirect: true, Code: "server_error", Desc: "Could not issue an authorization code."})
		return
	}
	s.audit(r.Context(), p, "oauth.authorize", req.Client.ClientName, "ok",
		fmt.Sprintf("client_id=%s scopes=%s redirect=%s", req.Client.ClientID, strings.Join(req.Scopes, ","), req.RedirectURI))
	http.Redirect(w, r, oauthRedirect(req.RedirectURI, map[string]string{
		"code": code, "state": req.State, "iss": iss,
	}), http.StatusFound)
}

// --- token ---

type oauthTokenRequest struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code"`
	ClientID     string `json:"client_id"`
	RedirectURI  string `json:"redirect_uri"`
	CodeVerifier string `json:"code_verifier"`
	RefreshToken string `json:"refresh_token"`
}

func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	oauthCORS(w)
	var in oauthTokenRequest
	r.Body = http.MaxBytesReader(w, r.Body, oauthMaxBody)
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch mt {
	case "application/json":
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			oauthJSONErr(w, http.StatusBadRequest, "invalid_request", "The token request is not valid JSON.")
			return
		}
	case "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil {
			oauthJSONErr(w, http.StatusBadRequest, "invalid_request", "The token request could not be read.")
			return
		}
		f := r.PostForm
		in = oauthTokenRequest{
			GrantType: f.Get("grant_type"), Code: f.Get("code"), ClientID: f.Get("client_id"),
			RedirectURI: f.Get("redirect_uri"), CodeVerifier: f.Get("code_verifier"), RefreshToken: f.Get("refresh_token"),
		}
	default:
		oauthJSONErr(w, http.StatusBadRequest, "invalid_request", "Send the token request as application/x-www-form-urlencoded.")
		return
	}
	if in.GrantType == "refresh_token" {
		s.handleOAuthRefresh(w, r, in)
		return
	}
	if in.GrantType != "authorization_code" {
		oauthJSONErr(w, http.StatusBadRequest, "unsupported_grant_type", "Only grant_type=authorization_code and refresh_token are supported.")
		return
	}
	if in.Code == "" || len(in.Code) > 200 || in.ClientID == "" || in.RedirectURI == "" {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_request", "code, client_id and redirect_uri are required.")
		return
	}
	if !oauthVerifierRe.MatchString(in.CodeVerifier) {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_request", "code_verifier must be 43-128 unreserved characters.")
		return
	}
	ctx := r.Context()
	grant, err := s.Store.ConsumeOAuthCode(ctx, in.Code)
	switch {
	case errors.Is(err, store.ErrOAuthCodeUsed):
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "oauth", Role: "anonymous", Action: "oauth.token", Target: in.ClientID, Outcome: "denied",
			Detail: "authorization code replayed; the key it issued was revoked"})
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "The authorization code was already used.")
		return
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrOAuthCodeExpired):
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "The authorization code is invalid or expired.")
		return
	case err != nil:
		oauthJSONErr(w, http.StatusInternalServerError, "server_error", "Could not redeem the authorization code.")
		return
	}
	// The code is spent from here on, whatever happens: a wrong client,
	// redirect or verifier burns it.
	sum := sha256.Sum256([]byte(in.CodeVerifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	pkceOK := subtle.ConstantTimeCompare([]byte(computed), []byte(grant.CodeChallenge)) == 1
	if grant.ClientID != in.ClientID || grant.RedirectURI != in.RedirectURI || !pkceOK {
		detail := "PKCE verification failed"
		if grant.ClientID != in.ClientID {
			detail = "client_id does not match the code"
		} else if grant.RedirectURI != in.RedirectURI {
			detail = "redirect_uri does not match the code"
		}
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: grant.Actor, Role: "admin", Action: "oauth.token", Target: in.ClientID, Outcome: "denied", Detail: detail})
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "The authorization code does not match this request ("+detail+").")
		return
	}
	clientName := "assistant"
	if c, err := s.Store.GetOAuthClient(ctx, grant.ClientID); err == nil {
		clientName = c.ClientName
	}
	tokens, grantID, err := s.Auth.ConnectAssistant(ctx, grant.ClientID, clientName, grant.Actor, grant.Scopes)
	if err != nil {
		oauthJSONErr(w, http.StatusInternalServerError, "server_error", "Could not issue the access token.")
		return
	}
	// A replay of the code from here on revokes the whole grant.
	if err := s.Store.BindOAuthCodeKey(ctx, in.Code, grantID); err != nil {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "The authorization code was already used.")
		return
	}
	// Blocked while the code was being redeemed: nothing may outlive the block.
	if blocked, err := s.Store.SSOActorBlocked(ctx, grant.Actor); err != nil || blocked {
		_ = s.Store.DeleteOAuthGrant(ctx, grantID)
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "The account that approved this is not allowed here.")
		return
	}
	// The same for a demotion or deletion: it disconnected what was there
	// then, which this connection may not have been.
	if allowed, err := s.Auth.MayHold(ctx, grant.Actor, grant.Scopes); err != nil || !allowed {
		_ = s.Store.DeleteOAuthGrant(ctx, grantID)
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "The account that approved this may no longer give this access.")
		return
	}
	_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: grant.Actor, Role: "admin", Action: "oauth.token", Target: tokens.KeyName, Outcome: "ok",
		Detail: fmt.Sprintf("client_id=%s grant=%s scopes=%s", grant.ClientID, grantID, strings.Join(tokens.Scopes, ","))})
	writeOAuthTokens(w, tokens)
}

func writeOAuthTokens(w http.ResponseWriter, t auth.OAuthTokens) {
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"access_token":  t.AccessToken,
		"token_type":    "Bearer",
		"expires_in":    t.ExpiresIn,
		"refresh_token": t.RefreshToken,
		"scope":         strings.Join(t.Scopes, " "),
	})
}

// handleOAuthRefresh exchanges a refresh token. Each one works once: the
// answer carries the next, and a spent one presented again revokes the
// connection, since only a copy could be presented twice.
func (s *Server) handleOAuthRefresh(w http.ResponseWriter, r *http.Request, in oauthTokenRequest) {
	ctx := r.Context()
	if in.RefreshToken == "" || in.ClientID == "" {
		oauthJSONErr(w, http.StatusBadRequest, "invalid_request", "refresh_token and client_id are required.")
		return
	}
	tokens, grant, err := s.Auth.RefreshAssistant(ctx, in.ClientID, in.RefreshToken)
	switch {
	case errors.Is(err, store.ErrOAuthRefreshReused):
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "oauth", Role: "anonymous", Action: "oauth.refresh", Target: in.ClientID, Outcome: "denied",
			Detail: "refresh token replayed or presented by another client; the connection was revoked; from " + clientIPFrom(ctx)})
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "This refresh token was already used, so the connection was revoked. Connect the assistant again.")
		return
	case errors.Is(err, store.ErrOAuthGrantExpired):
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "This connection has expired. Connect the assistant again.")
		return
	case errors.Is(err, store.ErrNotFound):
		oauthJSONErr(w, http.StatusBadRequest, "invalid_grant", "The refresh token is invalid or was revoked.")
		return
	case err != nil:
		oauthJSONErr(w, http.StatusInternalServerError, "server_error", "Could not refresh the access token.")
		return
	}
	_ = grant
	writeOAuthTokens(w, tokens)
}

// --- pages ---

var oauthScopeDesc = map[string]string{
	"read":  "Read status, disks, pools, shares, jobs and alerts.",
	"admin": "Make any change an administrator can: shares, users, storage, jobs and settings.",
}

type oauthScopeView struct{ Name, Desc string }

type oauthHidden struct{ Name, Value string }

type oauthPageData struct {
	Title        string
	Message      string
	SignIn       bool
	ReturnPath   string
	Consent      bool
	ClientName   string
	ClientID     string
	RedirectHost string
	Actor        string
	Scopes       []oauthScopeView
	Admin        bool
	Hidden       []oauthHidden
}

var oauthPageTmpl = template.Must(template.New("oauth").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>{{.Title}} · Diskyard</title>
<style>
body{font:15px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;background:#f4f5f7;color:#1d2330;margin:0;display:flex;min-height:100vh;align-items:center;justify-content:center}
main{background:#fff;border:1px solid #dde1e8;border-radius:10px;max-width:440px;width:100%;margin:16px;padding:28px 28px 22px;box-shadow:0 2px 10px rgba(0,0,0,.05)}
h1{font-size:20px;margin:0 0 12px}
p{margin:0 0 12px}
.muted{color:#5b6475;font-size:13px}
ul{padding-left:18px;margin:0 0 14px}
li{margin-bottom:6px}
code{background:#f0f2f5;padding:1px 4px;border-radius:4px;word-break:break-all}
.warn{background:#fff4e5;border:1px solid #f3c98b;border-radius:6px;padding:8px 10px;font-size:13px;margin-bottom:14px}
.actions{display:flex;gap:10px;margin-top:18px}
button,a.btn{flex:1;font:inherit;padding:9px 14px;border-radius:6px;border:1px solid #c5cbd6;background:#fff;color:#1d2330;cursor:pointer;text-align:center;text-decoration:none}
button.primary,a.primary{background:#2457d6;border-color:#2457d6;color:#fff}
@media (prefers-color-scheme:dark){body{background:#14171d;color:#e6e9ef}main{background:#1c2028;border-color:#2c323d}.muted{color:#9aa3b2}code{background:#262b35}button,a.btn{background:#1c2028;color:#e6e9ef;border-color:#3a414e}.warn{background:#3a2a12;border-color:#7a5a24}}
</style></head>
<body><main>
<h1>{{.Title}}</h1>
{{if .Consent}}
<p><strong>{{.ClientName}}</strong> wants to access this Diskyard server through MCP.</p>
<p>It will be allowed to:</p>
<ul>{{range .Scopes}}<li><strong>{{.Name}}</strong> — {{.Desc}}</li>{{end}}</ul>
{{if .Admin}}<div class="warn">Admin access lets this assistant change your storage and shares. Approve only assistants you trust.</div>{{end}}
<p class="muted">After you decide you will be sent back to <code>{{.RedirectHost}}</code>. The assistant appears in System → Connected apps, where you can disconnect it at any time. The approval lasts a year at most and ends if your password changes.</p>
<p class="muted">Signed in as {{.Actor}} · client <code>{{.ClientID}}</code></p>
<form method="post" action="/oauth/authorize">
{{range .Hidden}}<input type="hidden" name="{{.Name}}" value="{{.Value}}">
{{end}}<div class="actions">
<button type="submit" name="decision" value="deny">Deny</button>
<button type="submit" name="decision" value="approve" class="primary">Approve</button>
</div>
</form>
{{else}}
<p>{{.Message}}</p>
{{if .SignIn}}<div class="actions"><a class="btn primary" href="/" target="_blank" rel="noopener">Open Diskyard sign-in</a><a class="btn" href="{{.ReturnPath}}">I've signed in — continue</a></div>{{end}}
{{end}}
</main></body></html>
`))

func renderOAuthPage(w http.ResponseWriter, status int, d oauthPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = oauthPageTmpl.Execute(w, d)
}
