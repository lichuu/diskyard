package web

// OAuth 2.1 for MCP clients (DESIGN.md, "OAuth for MCP clients"): diskyard
// is its own authorization server and the resource server. A person proves
// who they are with the web UI's session (password or single sign-on) and
// approves the client there; the client gets its own short-lived access
// token and a refresh token. The stored side (clients, grants, token hashes)
// is in internal/app/oauth.go; pending requests and codes live here, in
// memory, for minutes.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/system"
)

const (
	// authRequestTTL is how long a person has to approve a request, which
	// may include signing in at the provider first; authCodeTTL how long a
	// code works once approved.
	authRequestTTL = 10 * time.Minute
	authCodeTTL    = 2 * time.Minute
	// usedCodeKept is how long a redeemed code is remembered, so a second
	// use revokes what the first made.
	usedCodeKept    = 10 * time.Minute
	maxAuthRequests = 1000
	maxAuthCodes    = 1000
	// maxOAuthBody bounds the registration and token request bodies.
	maxOAuthBody = 16 << 10
	// maxState and maxScope bound what is passed through or checked.
	maxState = 4096
	maxScope = 1000
	// registerPerMinute and fetchPerMinute cap client registrations and
	// fetches of client metadata documents from one client address, and the
	// ...All limits over all addresses, as a backstop: both are open to
	// anyone, so one caller must not be able to use up everyone's share.
	registerPerMinute    = 10
	registerPerMinuteAll = 60
	fetchPerMinute       = 10
	fetchPerMinuteAll    = 60
	// authorizePerMinute caps authorization requests from one client
	// address, since each one is kept in memory.
	authorizePerMinute = 30
	// maxLimitAddrs bounds the addresses a rate limit remembers.
	maxLimitAddrs = 4096
	// maxKnownTokens bounds the access tokens remembered as recently good
	// (see knownTokens).
	maxKnownTokens = 256
)

var (
	authRequestIDRe = regexp.MustCompile(`^[a-z2-7]{16}$`)
	challengeRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	verifierRe      = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	scopeRe         = regexp.MustCompile(`^[\x21\x23-\x5b\x5d-\x7e]+( [\x21\x23-\x5b\x5d-\x7e]+)*$`)
)

// authRequest is an authorization request waiting for a person: the
// client, where the code goes, and the PKCE challenge. failure, when set,
// is why the request could not be accepted; it is shown in the UI instead,
// since the client's redirect could not be trusted.
type authRequest struct {
	id            string
	created       time.Time
	client        app.OAuthClient
	redirectURI   string
	redirectGiven bool
	state         string
	challenge     string
	resource      string
	failure       string
	// session is the browser session that first opened the request; no
	// other may see or answer it.
	session [32]byte
	bound   bool
}

// evictable reports whether a request may make room for a newer one: never
// one a person has opened, since they may be approving it now.
func (r *authRequest) evictable() bool { return !r.bound }

// authCode is an approved request, until the client redeems the code.
type authCode struct {
	created       time.Time
	client        app.OAuthClient
	redirectURI   string
	redirectGiven bool
	challenge     string
	resource      string
	role          string
	approvedBy    string
	used          bool
	grantID       string
	// replayed is set when the code is presented again; a grant the first
	// use is still making is then revoked as soon as it exists.
	replayed bool
}

// rateLimit counts events in the last minute per client address, with a
// limit over all addresses as a backstop. It remembers at most
// maxLimitAddrs addresses: past that, the addresses idle longest are
// forgotten (the backstop still holds).
type rateLimit struct {
	mu  sync.Mutex
	all []time.Time
	by  map[string][]time.Time
}

// lastMinute drops events older than a minute (or in the future).
func lastMinute(events []time.Time, now time.Time) []time.Time {
	recent := events[:0]
	for _, t := range events {
		if now.Sub(t) < time.Minute && !now.Before(t) {
			recent = append(recent, t)
		}
	}
	return recent
}

// retryAfter is the seconds until the oldest of events is a minute old.
func retryAfter(events []time.Time, now time.Time) int {
	return int(time.Minute-now.Sub(events[0]))/int(time.Second) + 1
}

// allow reports whether one more event from addr fits under perAddr a
// minute for that address and global a minute over all (0: no global
// limit), and counts it if so. wait is the seconds until one would fit;
// isGlobal is true when the backstop refused it.
func (l *rateLimit) allow(now time.Time, addr string, perAddr, global int) (ok bool, wait int, isGlobal bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.by == nil {
		l.by = map[string][]time.Time{}
	}
	mine := lastMinute(l.by[addr], now)
	if len(mine) == 0 {
		delete(l.by, addr)
	} else {
		l.by[addr] = mine
	}
	if len(mine) >= perAddr {
		return false, retryAfter(mine, now), false
	}
	if global > 0 {
		l.all = lastMinute(l.all, now)
		if len(l.all) >= global {
			return false, retryAfter(l.all, now), true
		}
		l.all = append(l.all, now)
	}
	if len(mine) == 0 && len(l.by) >= maxLimitAddrs {
		l.forget(now)
	}
	l.by[addr] = append(mine, now)
	return true, 0, false
}

// forget makes room for one more address: those with nothing in the last
// minute go, and if none is idle, the one whose last event is oldest.
// Called with mu held.
func (l *rateLimit) forget(now time.Time) {
	oldest, at := "", time.Time{}
	for k, v := range l.by {
		v = lastMinute(v, now)
		if len(v) == 0 {
			delete(l.by, k)
			continue
		}
		l.by[k] = v
		if last := v[len(v)-1]; oldest == "" || last.Before(at) {
			oldest, at = k, last
		}
	}
	if len(l.by) >= maxLimitAddrs {
		delete(l.by, oldest)
	}
}

// addrs is how many addresses the limit remembers (tests).
func (l *rateLimit) addrs() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.by)
}

// limitKey is the address a rate limit counts by: the client's IPv4
// address, or the /64 of an IPv6 one, which one host commonly holds whole.
func limitKey(clientAddr string) string {
	a, ok := parseHop(clientAddr)
	if !ok {
		return clientAddr
	}
	if a.Is6() {
		p, _ := a.Prefix(64)
		return p.String()
	}
	return a.String()
}

// knownTokens remembers, by hash, access tokens that recently worked or
// were just issued. While the key throttle holds, a token not among them is
// refused before oauth.json is read, so junk cannot make the server parse
// the file for every request; one among them is still looked up (and so
// refused at once if revoked), so a working client keeps working.
type knownTokens struct {
	mu sync.Mutex
	m  map[[32]byte]time.Time // until when
}

func (k *knownTokens) add(h [32]byte, until time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[[32]byte]time.Time{}
	}
	if _, ok := k.m[h]; !ok && len(k.m) >= maxKnownTokens {
		var oldest [32]byte
		var first time.Time
		for kk, v := range k.m {
			if first.IsZero() || v.Before(first) {
				oldest, first = kk, v
			}
		}
		delete(k.m, oldest)
	}
	k.m[h] = until
}

func (k *knownTokens) has(h [32]byte, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	until, ok := k.m[h]
	if ok && !now.Before(until) {
		delete(k.m, h)
		return false
	}
	return ok
}

func (k *knownTokens) drop(h [32]byte) {
	k.mu.Lock()
	delete(k.m, h)
	k.mu.Unlock()
}

type oauthState struct {
	mu        sync.Mutex
	requests  map[string]*authRequest
	codes     map[[32]byte]*authCode
	register  rateLimit
	fetches   rateLimit
	authorize rateLimit
	known     knownTokens
	// tokens counts failed token requests, as keyThrottle counts keys
	// that match nothing: it bounds the log, and never stops a request
	// that would succeed.
	tokens throttle
}

// oauthOn reports whether OAuth is offered: diskyard knows its public
// address, and this is not the demo.
func (s *Server) oauthOn() bool { return s.PublicURL != "" && !s.Demo }

func (s *Server) issuer() string      { return s.PublicURL }
func (s *Server) resourceMCP() string { return s.PublicURL + "/mcp" }
func (s *Server) resourceAPI() string { return s.PublicURL + "/api" }

// publicPath is the path part of the public address ("" at the root).
func (s *Server) publicPath() string {
	u, err := url.Parse(s.PublicURL)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(u.Path, "/")
}

// metadataURL is where a resource's protected resource metadata is read:
// the public address, then the well-known path with the resource's own
// path after it. Behind a proxy that serves diskyard below a path and
// strips it, that is reachable as it is.
func (s *Server) metadataURL(via string) string {
	if via == "mcp" {
		return s.PublicURL + "/.well-known/oauth-protected-resource/mcp"
	}
	return s.PublicURL + "/.well-known/oauth-protected-resource/api"
}

// challenge sets the WWW-Authenticate header of a 401: the scheme, and with
// OAuth on, where the client finds how to get a token. errCode is
// "invalid_token" for a token that was refused, "" for none sent.
func (s *Server) challenge(w http.ResponseWriter, via, errCode, desc string) {
	v := `Bearer realm="diskyard"`
	if s.oauthOn() {
		v += `, resource_metadata="` + s.metadataURL(via) + `"`
		if errCode != "" {
			v += `, error="` + errCode + `"`
			if desc != "" {
				v += `, error_description="` + strings.ReplaceAll(desc, `"`, `'`) + `"`
			}
		}
	}
	w.Header().Set("WWW-Authenticate", v)
}

// oauthPrincipal authenticates a request by an OAuth access token. A token
// is good only for the resource it was approved for: one for /mcp is
// refused on /api, whose routes MCP leaves out on purpose (share users and
// their passwords), and the other way round.
func (s *Server) oauthPrincipal(w http.ResponseWriter, r *http.Request, via, token string) (principal, bool) {
	if !s.oauthOn() {
		s.unknownToken(w, r, via, "The access token is not valid; this server does not offer OAuth.")
		return principal{}, false
	}
	now := s.Now()
	const unknown = "The access token is not valid; it may have been revoked."
	// Junk is refused before oauth.json is read: a token of the wrong
	// shape cannot match, and while the key throttle holds only a token
	// that recently worked is looked up.
	h := sha256.Sum256([]byte(token))
	if !app.WellFormedOAuthToken(token, app.OAuthAccessPrefix) || (s.keyThrottle.locked(now) && !s.oauth.known.has(h, now)) {
		s.unknownToken(w, r, via, unknown)
		return principal{}, false
	}
	p, status, err := s.App.AuthenticateOAuth(token, now)
	if err != nil {
		s.fail(w, err)
		return principal{}, false
	}
	switch status {
	case app.OAuthTokenUnknown:
		s.oauth.known.drop(h)
		s.unknownToken(w, r, via, unknown)
		return principal{}, false
	case app.OAuthTokenExpired:
		msg := "The access token has expired; get a new one with the refresh token."
		s.challenge(w, via, "invalid_token", msg)
		writeError(w, http.StatusUnauthorized, "unauthorized", msg)
		return principal{}, false
	}
	if p.Resource != s.resourceOf(via) {
		s.Log.Printf("%s %q by %s: token issued for another resource", r.Method, r.URL.Path, p.Actor())
		msg := "This access token was issued for " + p.Resource + ", not for this endpoint."
		s.challenge(w, via, "invalid_token", msg)
		writeError(w, http.StatusUnauthorized, "unauthorized", msg)
		return principal{}, false
	}
	s.oauth.known.add(h, now.Add(app.OAuthAccessLife))
	return principal{actor: p.Actor(), role: p.Role, via: via, key: true, oauth: true}, true
}

// resourceOf is the resource a request to via ("mcp" or "api") is for.
func (s *Server) resourceOf(via string) string {
	if via == "mcp" {
		return s.resourceMCP()
	}
	return s.resourceAPI()
}

// bearerStillValid re-checks the bearer credential of a long-lived request
// (an event stream): an API key that still exists, or an OAuth access token
// that is still good, and good for via's resource.
func (s *Server) bearerStillValid(token, via string) bool {
	now := s.Now()
	if strings.HasPrefix(token, app.OAuthAccessPrefix) {
		if !s.oauthOn() {
			return false
		}
		p, status, err := s.App.AuthenticateOAuth(token, now)
		return err == nil && status == app.OAuthTokenOK && p.Resource == s.resourceOf(via)
	}
	_, found, err := s.App.AuthenticateKey(token, now)
	return err == nil && found
}

// --- discovery ---

// cors lets a browser-based client read a response: any origin, never
// credentials, so no cookie or session is ever involved. Used only on the
// discovery documents, registration and the token endpoint.
func cors(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, MCP-Protocol-Version")
	h.Set("Access-Control-Max-Age", "600")
}

// preflight answers a CORS preflight and reports whether it did.
func preflight(w http.ResponseWriter, r *http.Request) bool {
	cors(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

func (s *Server) handleASMetadata(w http.ResponseWriter, r *http.Request) {
	if preflight(w, r) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.issuer(),
		"authorization_endpoint":                         s.PublicURL + "/oauth/authorize",
		"token_endpoint":                                 s.PublicURL + "/oauth/token",
		"registration_endpoint":                          s.PublicURL + "/oauth/register",
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	})
}

func (s *Server) handlePRM(resource string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if preflight(w, r) {
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD, OPTIONS")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use GET.")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"resource":                 resource,
			"authorization_servers":    []string{s.issuer()},
			"bearer_methods_supported": []string{"header"},
			"resource_name":            "diskyard",
		})
	}
}

// oauthHandlers are the top-level OAuth routes, registered only while
// OAuth is on, so with it off every one is 404.
func (s *Server) oauthHandlers(mux *http.ServeMux) {
	p := s.publicPath()
	as := "/.well-known/oauth-authorization-server"
	prm := "/.well-known/oauth-protected-resource"
	mux.HandleFunc(as, s.handleASMetadata)
	mux.HandleFunc(prm+"/mcp", s.handlePRM(s.resourceMCP()))
	mux.HandleFunc(prm+"/api", s.handlePRM(s.resourceAPI()))
	if p != "" {
		// RFC 8414 and RFC 9728 put the path after the well-known part at
		// the host's root; a proxy that passes those through unchanged
		// reaches these.
		mux.HandleFunc(as+p, s.handleASMetadata)
		mux.HandleFunc(prm+p+"/mcp", s.handlePRM(s.resourceMCP()))
		mux.HandleFunc(prm+p+"/api", s.handlePRM(s.resourceAPI()))
	}
	mux.HandleFunc("/oauth/register", s.handleRegister)
	mux.HandleFunc("/oauth/authorize", s.handleAuthorize)
	mux.HandleFunc("/oauth/token", s.handleToken)
}

// --- registration (RFC 7591), public clients only ---

func oauthJSONError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if preflight(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		oauthJSONError(w, http.StatusMethodNotAllowed, "invalid_request", "Register with POST.")
		return
	}
	if ok, wait, global := s.oauth.register.allow(s.Now(), limitKey(s.clientAddr(r)), registerPerMinute, registerPerMinuteAll); !ok {
		s.Log.Printf("oauth register from %s: rate limited (all addresses: %v)", s.clientAddr(r), global)
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		msg := "Too many apps registered from this address in the last minute; try again in a minute."
		if global {
			msg = "Too many apps registered in the last minute; try again in a minute."
		}
		oauthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", msg)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		oauthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", "Send the client metadata as application/json.")
		return
	}
	// Unknown metadata is ignored, as RFC 7591 asks; a known field of the
	// wrong type is refused.
	var body struct {
		RedirectURIs   []string `json:"redirect_uris"`
		ClientName     string   `json:"client_name"`
		ClientURI      string   `json:"client_uri"`
		AuthMethod     string   `json:"token_endpoint_auth_method"`
		GrantTypes     []string `json:"grant_types"`
		ResponseTypes  []string `json:"response_types"`
		ApplicationTyp string   `json:"application_type"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOAuthBody))
	err := dec.Decode(&body)
	if err == nil {
		if _, terr := dec.Token(); terr != io.EOF {
			err = errors.New("unexpected data after the JSON value")
		}
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			oauthJSONError(w, http.StatusRequestEntityTooLarge, "invalid_client_metadata", "The client metadata is larger than 16 KiB.")
			return
		}
		oauthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", "The client metadata is not valid JSON of the expected types.")
		return
	}
	if body.GrantTypes != nil && !contains(body.GrantTypes, "authorization_code") {
		oauthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", "diskyard offers only the authorization_code grant (with refresh_token); grant_types must include authorization_code.")
		return
	}
	if body.ResponseTypes != nil && !contains(body.ResponseTypes, "code") {
		oauthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", "response_types must include code.")
		return
	}
	switch body.ApplicationTyp {
	case "", "native", "web":
	default:
		oauthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", "application_type must be native or web.")
		return
	}
	for _, u := range body.RedirectURIs {
		if err := app.CheckRedirectURI(u); err != nil {
			oauthJSONError(w, http.StatusBadRequest, "invalid_redirect_uri", capitalize(err.Error())+".")
			return
		}
	}
	if len(body.RedirectURIs) == 0 || len(body.RedirectURIs) > app.MaxOAuthRedirects {
		oauthJSONError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("redirect_uris must list 1-%d URIs.", app.MaxOAuthRedirects))
		return
	}
	if total := len(strings.Join(body.RedirectURIs, "")); total > app.MaxOAuthRedirectBytes {
		oauthJSONError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("redirect_uris may hold at most %d characters together.", app.MaxOAuthRedirectBytes))
		return
	}
	if body.ClientName == "" {
		body.ClientName = "Unnamed app"
	}
	if err := app.CheckOAuthClient(body.ClientName, body.ClientURI, body.RedirectURIs); err != nil {
		oauthJSONError(w, http.StatusBadRequest, "invalid_client_metadata", capitalize(err.Error())+".")
		return
	}
	c, err := s.App.RegisterOAuthClient(r.Context(), app.OAuthClientInput{Name: body.ClientName, URI: body.ClientURI, RedirectURIs: body.RedirectURIs}, s.Now())
	if err != nil {
		var oe *app.OAuthError
		if errors.As(err, &oe) {
			s.Log.Printf("oauth register %q: %s", body.ClientName, oe.Code)
			oauthJSONError(w, http.StatusServiceUnavailable, oe.Code, oe.Desc)
			return
		}
		s.Log.Printf("oauth register %q: internal: %q", body.ClientName, err.Error())
		oauthJSONError(w, http.StatusInternalServerError, "server_error", "The client could not be registered; see the server log.")
		return
	}
	s.Log.Printf("oauth register %q from %s: ok", c.Name, s.clientAddr(r))
	// No secret is issued: diskyard registers public clients only, which
	// prove themselves with PKCE. A requested secret-based method is
	// replaced with none, as RFC 7591 allows; the client reads it here.
	out := map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        c.RegisteredAt.Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if c.URI != "" {
		out["client_uri"] = c.URI
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, out)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// --- the authorization request ---

// canonicalResource reads a resource parameter as a URL and returns it with
// the scheme and host in lower case, the default port and a trailing slash
// dropped, so "https://Example.com:443/mcp/" names https://example.com/mcp.
// ok is false for anything that is not an absolute URL without fragment.
func canonicalResource(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.Fragment != "" || strings.Contains(raw, "#") || u.User != nil || u.RawQuery != "" {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host + strings.TrimSuffix(u.EscapedPath(), "/"), true
}

// resourceFor returns the resource a request names, as this server spells
// it: its MCP endpoint (also when none is named) or its HTTP API.
func (s *Server) resourceFor(raw string) (string, bool) {
	if raw == "" {
		return s.resourceMCP(), true
	}
	got, ok := canonicalResource(raw)
	if !ok {
		return "", false
	}
	for _, r := range []string{s.resourceMCP(), s.resourceAPI()} {
		if want, _ := canonicalResource(r); got == want {
			return r, true
		}
	}
	return "", false
}

// single returns the one value of a parameter: ok is false when it is sent
// more than once (OAuth: a parameter must not repeat).
func single(v url.Values, name string) (string, bool) {
	switch len(v[name]) {
	case 0:
		return "", true
	case 1:
		return v[name][0], true
	}
	return "", false
}

// withParams adds params to the client's redirect URI, keeping its own
// query, and the issuer (RFC 9207), so the client can tell which server
// answered.
func (s *Server) withParams(redirectURI string, params url.Values) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI // checked when registered; cannot happen
	}
	q := u.Query()
	for k, v := range params {
		q[k] = v
	}
	q.Set("iss", s.issuer())
	u.RawQuery = q.Encode()
	return u.String()
}

func newAuthRequestID() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return lowerBase32.EncodeToString(b), nil
}

// putRequest stores a pending request, dropping expired ones, so a flood
// cannot grow memory without bound. Past the cap, room is made by dropping
// the oldest refused request no one has opened, then the oldest waiting
// request no one has opened; a request a person has opened is never
// dropped, so a flood cannot take away the one they are approving. It
// reports false when every request is opened by someone and none can go.
func (s *Server) putRequest(req *authRequest) bool {
	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	if s.oauth.requests == nil {
		s.oauth.requests = map[string]*authRequest{}
	}
	for k, v := range s.oauth.requests {
		if req.created.Sub(v.created) >= authRequestTTL {
			delete(s.oauth.requests, k)
		}
	}
	for len(s.oauth.requests) >= maxAuthRequests {
		var victim *authRequest
		for _, v := range s.oauth.requests {
			switch {
			case !v.evictable():
			case victim == nil:
				victim = v
			case (v.failure != "") != (victim.failure != ""):
				// A refused request goes before a waiting one.
				if v.failure != "" {
					victim = v
				}
			case v.created.Before(victim.created):
				victim = v
			}
		}
		if victim == nil {
			return false
		}
		delete(s.oauth.requests, victim.id)
	}
	s.oauth.requests[req.id] = req
	return true
}

// tooManyWaiting answers when no request can be kept.
func tooManyWaiting(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	writeError(w, http.StatusServiceUnavailable, app.CodeBusy, "Too many requests to connect apps are waiting for a person; try again in a few minutes.")
}

// toUI sends the browser to the page that asks the person, #/authorize/<id>,
// relative to this path so it works below a proxy's path too.
func toUI(w http.ResponseWriter, id string) {
	// Set by hand: http.Redirect would make it an absolute path, which
	// loses a proxy's path prefix.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", "../#/authorize/"+id)
	w.WriteHeader(http.StatusFound)
}

// authorizeFailure keeps a request that is refused before a person has
// answered it as a failure the UI shows ("this app cannot be connected"),
// whatever the reason: an unknown client, a redirect URI it did not
// register, or a bad parameter from a client whose redirect URI is known.
// Nothing goes to the client's redirect URI until a person approves or
// denies, so the authorize endpoint can never be used to bounce a browser
// to an address of the asker's choosing.
func (s *Server) authorizeFailure(w http.ResponseWriter, r *http.Request, msg string) {
	s.Log.Printf("oauth authorize from %s: refused: %s", s.clientAddr(r), msg)
	id, err := newAuthRequestID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, app.CodeInternal, "Could not start the request; see the server log.")
		return
	}
	if !s.putRequest(&authRequest{id: id, created: s.Now(), failure: msg}) {
		tooManyWaiting(w)
		return
	}
	toUI(w, id)
}

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Open this address in a browser.")
		return
	}
	if ok, wait, _ := s.oauth.authorize.allow(s.Now(), limitKey(s.clientAddr(r)), authorizePerMinute, 0); !ok {
		s.Log.Printf("oauth authorize from %s: rate limited", s.clientAddr(r))
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests to connect apps from this address; wait a minute and start again from the app.")
		return
	}
	q := r.URL.Query()
	val := map[string]string{}
	for _, name := range []string{"client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "resource", "scope"} {
		v, ok := single(q, name)
		if !ok {
			s.authorizeFailure(w, r, fmt.Sprintf("The app sent the parameter %s more than once. Start again from the app; if this keeps happening, the app has a bug.", name))
			return
		}
		val[name] = v
	}
	clientID := val["client_id"]
	var client app.OAuthClient
	switch {
	case clientID == "":
		s.authorizeFailure(w, r, "The app did not say who it is (no client_id). Start again from the app.")
		return
	case strings.HasPrefix(clientID, "https://"):
		c, err := s.clientFromMetadata(r, clientID)
		if err != nil {
			s.authorizeFailure(w, r, err.Error())
			return
		}
		client = c
	default:
		c, ok, err := s.App.LookupOAuthClient(clientID, s.Now())
		if err != nil {
			s.Log.Printf("oauth authorize: %q", err.Error())
			s.authorizeFailure(w, r, "diskyard could not read its registered apps; see the server log.")
			return
		}
		if !ok {
			s.authorizeFailure(w, r, "diskyard does not know this app: it may have registered too long ago without being approved. Start again from the app, which should register again.")
			return
		}
		client = c
	}
	redirect := val["redirect_uri"]
	given := redirect != ""
	switch {
	case given && !app.MatchRedirectURI(client.RedirectURIs, redirect):
		s.authorizeFailure(w, r, "The app asked to be sent back to an address it did not register, so diskyard will not send anything there.")
		return
	case !given && len(client.RedirectURIs) == 1:
		redirect = client.RedirectURIs[0]
		if u, err := url.Parse(redirect); err != nil || loopbackHTTP(u) {
			s.authorizeFailure(w, r, "The app did not say where to send its answer (no redirect_uri). Start again from the app.")
			return
		}
	case !given:
		s.authorizeFailure(w, r, "The app did not say where to send its answer (no redirect_uri). Start again from the app.")
		return
	}
	// The redirect URI is the client's own, but nothing goes there before a
	// person answers: a refusal from here on is shown in the UI too.
	state := val["state"]
	const bug = " Start again from the app; if this keeps happening, the app has a bug."
	refuse := func(code, msg string) {
		s.Log.Printf("oauth authorize %q: %s", client.Name, code)
		s.authorizeFailure(w, r, msg)
	}
	if len(state) > maxState {
		refuse("invalid_request", "The app sent a state longer than 4096 characters, more than diskyard accepts."+bug)
		return
	}
	if val["response_type"] != "code" {
		refuse("unsupported_response_type", "The app asked for an answer diskyard does not give: diskyard supports only response_type=code, so this app cannot be connected as it is.")
		return
	}
	if val["code_challenge"] == "" {
		refuse("invalid_request", "The app did not use PKCE (code_challenge with code_challenge_method=S256), which diskyard requires, so this app cannot be connected as it is.")
		return
	}
	if val["code_challenge_method"] != "S256" {
		refuse("invalid_request", "The app's PKCE method is not S256, the only one diskyard accepts, so this app cannot be connected as it is.")
		return
	}
	if !challengeRe.MatchString(val["code_challenge"]) {
		refuse("invalid_request", "The app's code_challenge is not the base64url SHA-256 of a verifier (43 characters)."+bug)
		return
	}
	resource, ok := s.resourceFor(val["resource"])
	if !ok {
		refuse("invalid_target", "The app asked for access to something other than this diskyard: the resource must be "+s.resourceMCP()+" or "+s.resourceAPI()+". Point the app at "+s.resourceMCP()+" and start again.")
		return
	}
	// diskyard has no scopes: the person picks the role when approving. A
	// scope is accepted if it is well formed, and otherwise ignored.
	if sc := val["scope"]; sc != "" && (len(sc) > maxScope || !scopeRe.MatchString(sc)) {
		refuse("invalid_scope", "The app sent a scope that is not well formed."+bug)
		return
	}
	id, err := newAuthRequestID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, app.CodeInternal, "Could not start the request; see the server log.")
		return
	}
	if !s.putRequest(&authRequest{id: id, created: s.Now(), client: client, redirectURI: redirect, redirectGiven: given,

		state: state, challenge: val["code_challenge"], resource: resource}) {
		tooManyWaiting(w)
		return
	}
	s.Log.Printf("oauth authorize %q from %s: waiting for approval", client.Name, s.clientAddr(r))
	toUI(w, id)
}

func loopbackHTTP(u *url.URL) bool {
	return u.Scheme == "http" && system.IsLoopbackHost(u.Hostname())
}

// --- the UI's side: show, approve, deny ---

// oauthOff answers the /api/oauth routes while OAuth is off.
func (s *Server) oauthOff(w http.ResponseWriter) bool {
	if s.oauthOn() {
		return false
	}
	msg := "Connecting apps is not available: diskyard does not know its public address. Set public_url in the config and restart diskyard."
	if s.Demo {
		msg = "Connecting apps is not available in this demo."
	}
	writeError(w, http.StatusNotFound, app.CodeNotFound, msg)
	return true
}

var errRequestGone = &app.Error{Code: app.CodeNotFound, Msg: "This request to connect an app has expired or was already answered. Start again from the app."}

// request returns the pending request id for the session in p, binding it
// to that session the first time. take removes it, so it is answered once.
func (s *Server) request(p principal, id string, take bool) (*authRequest, error) {
	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	req, ok := s.oauth.requests[id]
	if !ok || !authRequestIDRe.MatchString(id) {
		return nil, errRequestGone
	}
	if s.Now().Sub(req.created) >= authRequestTTL {
		delete(s.oauth.requests, id)
		return nil, errRequestGone
	}
	if req.bound && subtle.ConstantTimeCompare(req.session[:], p.session[:]) != 1 {
		return nil, errRequestGone
	}
	if !req.bound {
		req.session, req.bound = p.session, true
	}
	if req.failure != "" {
		return nil, &app.Error{Code: app.CodeInvalid, Msg: req.failure}
	}
	if take {
		delete(s.oauth.requests, id)
	}
	return req, nil
}

// grantableRoles is what the person may give an app: never more than
// their own role.
func grantableRoles(role string) []string {
	if role == RoleAdmin {
		return []string{RoleViewer, RoleAdmin}
	}
	return []string{RoleViewer}
}

// mcpChangesOff is true for a request for the MCP endpoint while the config
// turns changes off there. Such an app could look and change nothing, so the
// person is not offered a choice that cannot work.
func (s *Server) mcpChangesOff(req *authRequest) bool {
	return req.resource == s.resourceMCP() && !s.App.Sys.Cfg.MCPAllowChanges
}

func redirectHost(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	return u.Host, loopbackHTTP(u)
}

func (s *Server) handleAuthRequest(w http.ResponseWriter, r *http.Request) {
	if s.oauthOff(w) {
		return
	}
	p := s.principal(r)
	req, err := s.request(p, r.PathValue("id"), false)
	if err != nil {
		s.fail(w, err)
		return
	}
	host, local := redirectHost(req.redirectURI)
	var registered *time.Time
	idHost := ""
	if req.client.Metadata {
		// Where the description was fetched from: the one part of a
		// metadata client's claim that diskyard checked.
		if u, err := url.Parse(req.client.ID); err == nil {
			idHost = strings.ToLower(u.Hostname())
		}
	} else {
		t := req.client.RegisteredAt
		registered = &t
	}
	out := map[string]any{
		"id": req.id,
		"client": map[string]any{
			"id": req.client.ID, "name": req.client.Name, "uri": req.client.URI,
			"redirectHost": host, "redirectLocal": local, "registeredAt": registered, "metadata": req.client.Metadata, "idHost": idHost,
		},
		"resource":  req.resource,
		"roles":     grantableRoles(p.role),
		"expiresAt": req.created.Add(authRequestTTL).UTC().Truncate(time.Second),
	}
	if s.mcpChangesOff(req) {
		out["roles"] = []string{RoleViewer}
		out["changesOff"] = true
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAuthApprove(w http.ResponseWriter, r *http.Request) {
	if s.oauthOff(w) {
		return
	}
	p := s.principal(r)
	var body struct {
		Role string `json:"role"`
	}
	if err := decode(w, r, &body); err != nil {
		s.fail(w, err)
		return
	}
	// Checked before the request is taken, so a person who is refused here
	// can still answer it another way.
	req, err := s.request(p, r.PathValue("id"), false)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !contains(grantableRoles(p.role), body.Role) {
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "The role must be one you have: " + strings.Join(grantableRoles(p.role), " or ") + "."})
		return
	}
	if body.Role == RoleAdmin && s.mcpChangesOff(req) {
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "Changes over MCP are turned off on this server, so this app could not change anything. Approve it as a viewer, or set \"mcp_allow_changes\": true in diskyard's config and restart diskyard."})
		return
	}
	// Taken here, so a second click cannot approve twice.
	if _, err := s.request(p, r.PathValue("id"), true); err != nil {
		s.fail(w, err)
		return
	}
	now := s.Now()
	err = s.App.ApproveOAuth(r.Context(), req.client.Name, body.Role, now)
	s.logResult("oauth approve", req.client.Name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	code, err := newCode()
	if err != nil {
		s.fail(w, err)
		return
	}
	s.putCode(code, &authCode{created: now, client: req.client, redirectURI: req.redirectURI, redirectGiven: req.redirectGiven,
		challenge: req.challenge, resource: req.resource, role: body.Role, approvedBy: p.actor})
	params := url.Values{"code": {code}}
	if req.state != "" {
		params.Set("state", req.state)
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": s.withParams(req.redirectURI, params)})
}

func (s *Server) handleAuthDeny(w http.ResponseWriter, r *http.Request) {
	if s.oauthOff(w) {
		return
	}
	req, err := s.request(s.principal(r), r.PathValue("id"), true)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Printf("oauth deny %q: ok", req.client.Name)
	s.App.RecordSession(r.Context(), "oauth.deny", req.client.Name, "ok")
	params := url.Values{"error": {"access_denied"}, "error_description": {"The person signed in to diskyard did not approve this app."}}
	if req.state != "" {
		params.Set("state", req.state)
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": s.withParams(req.redirectURI, params)})
}

// --- grants ---

func (s *Server) handleGrants(w http.ResponseWriter, r *http.Request) {
	if s.oauthOff(w) {
		return
	}
	p := s.principal(r)
	grants, err := s.App.OAuthGrants(p.actor, p.role == RoleAdmin, s.Now())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

func (s *Server) handleRevokeGrant(w http.ResponseWriter, r *http.Request) {
	if s.oauthOff(w) {
		return
	}
	p := s.principal(r)
	id := r.PathValue("id")
	err := s.App.RevokeOAuthGrant(r.Context(), id, p.actor, p.role == RoleAdmin, s.Now())
	s.logResult("oauth revoke", id, err)
	s.writeNoContent(w, err)
}

// --- codes and the token endpoint ---

func newCode() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return lowerBase32.EncodeToString(b), nil
}

func (s *Server) putCode(code string, c *authCode) {
	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	if s.oauth.codes == nil {
		s.oauth.codes = map[[32]byte]*authCode{}
	}
	for k, v := range s.oauth.codes {
		if c.created.Sub(v.created) >= usedCodeKept {
			delete(s.oauth.codes, k)
		}
	}
	for len(s.oauth.codes) >= maxAuthCodes {
		var oldest [32]byte
		var first time.Time
		for k, v := range s.oauth.codes {
			if first.IsZero() || v.created.Before(first) {
				oldest, first = k, v.created
			}
		}
		delete(s.oauth.codes, oldest)
	}
	s.oauth.codes[sha256.Sum256([]byte(code))] = c
}

// takeCode marks a code used and returns it with whether it had been used
// already. A code is used by the first request that names it, whatever
// follows, so a stolen code is spent too. A second use also marks it
// replayed, for when the first is still making its grant.
func (s *Server) takeCode(code string) (authCode, bool, bool) {
	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	c, ok := s.oauth.codes[sha256.Sum256([]byte(code))]
	if !ok {
		return authCode{}, false, false
	}
	was := c.used
	if was {
		c.replayed = true
	}
	c.used = true
	return *c, true, was
}

// setCodeGrant records the grant a code made, and reports whether the code
// was presented again meanwhile: then the grant must be revoked at once,
// since the second use found no grant id to revoke.
func (s *Server) setCodeGrant(code, grantID string) (replayed bool) {
	s.oauth.mu.Lock()
	defer s.oauth.mu.Unlock()
	if c, ok := s.oauth.codes[sha256.Sum256([]byte(code))]; ok {
		c.grantID = grantID
		return c.replayed
	}
	return false
}

// tokenFailure answers a refused token request, counting it towards the
// lockout that bounds the log; while that holds, refusals are 429 and
// summed up.
func (s *Server) tokenFailure(w http.ResponseWriter, r *http.Request, status int, code, desc string) {
	now := s.Now()
	ok, wait, first, summary := s.oauth.tokens.allow(now)
	if first {
		s.Log.Printf("oauth token from %s: throttled", s.clientAddr(r))
	}
	if summary > 0 {
		s.Log.Printf("oauth token: %d more refused requests while throttled", summary)
	}
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		oauthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", "Too many refused token requests; wait a minute and try again.")
		return
	}
	s.oauth.tokens.fail(now)
	s.Log.Printf("oauth token from %s: %s", s.clientAddr(r), code)
	if code == "invalid_client" {
		w.Header().Set("WWW-Authenticate", `Basic realm="diskyard"`)
	}
	oauthJSONError(w, status, code, desc)
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if preflight(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		oauthJSONError(w, http.StatusMethodNotAllowed, "invalid_request", "Use POST.")
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/x-www-form-urlencoded" {
		oauthJSONError(w, http.StatusBadRequest, "invalid_request", "Send the token request as application/x-www-form-urlencoded.")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOAuthBody))
	if err != nil {
		oauthJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request", "The token request is larger than 16 KiB.")
		return
	}
	form, err := url.ParseQuery(string(data))
	if err != nil {
		oauthJSONError(w, http.StatusBadRequest, "invalid_request", "The token request body is not valid form data.")
		return
	}
	val := map[string]string{}
	for _, name := range []string{"grant_type", "code", "redirect_uri", "client_id", "code_verifier", "refresh_token", "resource", "scope", "client_secret"} {
		v, ok := single(form, name)
		if !ok {
			oauthJSONError(w, http.StatusBadRequest, "invalid_request", name+" is sent more than once.")
			return
		}
		val[name] = v
	}
	if r.Header.Get("Authorization") != "" || val["client_secret"] != "" {
		s.tokenFailure(w, r, http.StatusUnauthorized, "invalid_client", "diskyard registers public clients only: send client_id in the body and no client secret.")
		return
	}
	if val["client_id"] == "" {
		s.tokenFailure(w, r, http.StatusUnauthorized, "invalid_client", "client_id is required.")
		return
	}
	var tokens app.OAuthTokens
	switch val["grant_type"] {
	case "authorization_code":
		tokens, err = s.redeemCode(r, val)
	case "refresh_token":
		if !strings.HasPrefix(val["refresh_token"], app.OAuthRefreshPrefix) {
			err = &app.OAuthError{Code: "invalid_grant", Desc: "The refresh token is not valid."}
			break
		}
		resource := ""
		if val["resource"] != "" {
			res, ok := s.resourceFor(val["resource"])
			if !ok {
				err = &app.OAuthError{Code: "invalid_target", Desc: "resource is not this server's MCP endpoint or HTTP API."}
				break
			}
			resource = res
		}
		ctx := app.WithActor(r.Context(), app.Actor{Name: "unknown", Via: "oauth"})
		tokens, err = s.App.RefreshOAuth(ctx, val["refresh_token"], val["client_id"], resource, s.Now())
	case "":
		oauthJSONError(w, http.StatusBadRequest, "invalid_request", "grant_type is required.")
		return
	default:
		oauthJSONError(w, http.StatusBadRequest, "unsupported_grant_type", "diskyard supports the authorization_code and refresh_token grants.")
		return
	}
	if err != nil {
		var oe *app.OAuthError
		if errors.As(err, &oe) {
			status := http.StatusBadRequest
			if oe.Code == "invalid_client" {
				status = http.StatusUnauthorized
			}
			s.tokenFailure(w, r, status, oe.Code, oe.Desc)
			return
		}
		var ae *app.Error
		if errors.As(err, &ae) && ae.Code == app.CodeBusy {
			oauthJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable", ae.Msg)
			return
		}
		s.Log.Printf("oauth token: internal: %q", err.Error())
		oauthJSONError(w, http.StatusInternalServerError, "server_error", "The token could not be issued; see the server log.")
		return
	}
	s.oauth.tokens.succeed()
	s.oauth.known.add(sha256.Sum256([]byte(tokens.Access)), s.Now().Add(app.OAuthAccessLife))
	s.Log.Printf("oauth token %s for grant %s: ok", val["grant_type"], tokens.GrantID)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  tokens.Access,
		"token_type":    "Bearer",
		"expires_in":    tokens.ExpiresIn,
		"refresh_token": tokens.Refresh,
		"scope":         tokens.Role,
	})
}

// redeemCode checks an authorization_code request against the code: the
// same client, the same redirect URI, the verifier whose S256 is the
// challenge, and the resource it was approved for. A code presented a second
// time revokes the grant the first use made.
func (s *Server) redeemCode(r *http.Request, val map[string]string) (app.OAuthTokens, error) {
	code := val["code"]
	c, ok, used := s.takeCode(code)
	now := s.Now()
	switch {
	case code == "" || !ok:
		return app.OAuthTokens{}, &app.OAuthError{Code: "invalid_grant", Desc: "The authorization code is not valid."}
	case used:
		// While the first use is still making its grant, grantID is empty:
		// takeCode marked the code replayed, and the first use revokes it.
		if c.grantID != "" {
			s.revokeReused(r, c.grantID, now)
		}
		return app.OAuthTokens{}, errCodeReused
	case now.Sub(c.created) >= authCodeTTL:
		return app.OAuthTokens{}, &app.OAuthError{Code: "invalid_grant", Desc: "The authorization code has expired; start again."}
	case val["client_id"] != c.client.ID:
		return app.OAuthTokens{}, &app.OAuthError{Code: "invalid_grant", Desc: "The authorization code was issued to another client."}
	case c.redirectGiven && val["redirect_uri"] != c.redirectURI, !c.redirectGiven && val["redirect_uri"] != "" && val["redirect_uri"] != c.redirectURI:
		return app.OAuthTokens{}, &app.OAuthError{Code: "invalid_grant", Desc: "redirect_uri is not the one the authorization request used."}
	case !verifierRe.MatchString(val["code_verifier"]):
		return app.OAuthTokens{}, &app.OAuthError{Code: "invalid_grant", Desc: "code_verifier is missing or not 43-128 unreserved characters."}
	}
	sum := sha256.Sum256([]byte(val["code_verifier"]))
	if subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(c.challenge)) != 1 {
		return app.OAuthTokens{}, &app.OAuthError{Code: "invalid_grant", Desc: "code_verifier does not match the code_challenge."}
	}
	if val["resource"] != "" {
		if res, ok := s.resourceFor(val["resource"]); !ok || res != c.resource {
			return app.OAuthTokens{}, &app.OAuthError{Code: "invalid_target", Desc: "resource is not the one this code was approved for."}
		}
	}
	if s.beforeGrant != nil {
		s.beforeGrant()
	}
	tokens, err := s.App.CreateOAuthGrant(r.Context(), app.OAuthGrantInput{Client: c.client, Role: c.role, ApprovedBy: c.approvedBy, Resource: c.resource}, now)
	if err != nil {
		return tokens, err
	}
	if s.setCodeGrant(code, tokens.GrantID) {
		s.revokeReused(r, tokens.GrantID, now)
		return app.OAuthTokens{}, errCodeReused
	}
	return tokens, nil
}

var errCodeReused = &app.OAuthError{Code: "invalid_grant", Desc: "The authorization code was already used; any access it gave has been revoked."}

// revokeReused revokes the grant a code made once the code is presented a
// second time.
func (s *Server) revokeReused(r *http.Request, grantID string, now time.Time) {
	ctx := app.WithActor(r.Context(), app.Actor{Name: "unknown", Via: "oauth"})
	if err := s.App.RevokeOAuthGrantReused(ctx, grantID, now); err != nil {
		s.Log.Printf("oauth: revoking grant %s after its code was reused: %q", grantID, err.Error())
	}
}

// lowerBase32 is the alphabet of keys and tokens: lower-case letters and
// 2-7, no padding.
var lowerBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
