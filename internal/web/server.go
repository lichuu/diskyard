package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/mcp"
	"diskyard/internal/metrics"
	"diskyard/internal/render"
	"diskyard/internal/store"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

//go:embed all:static
var embeddedStatic embed.FS

type principalKey struct{}
type clientIPKey struct{}

const maxAPIBodyBytes int64 = 256 << 10 // 256 KiB

// Server is the unprivileged web & OpenAPI 3.1 control plane (diskyard-web).
type Server struct {
	// staleActivations holds the storage operations whose stale-revision
	// warning is already in the log, so each is logged once.
	staleActivations sync.Map
	Store            *store.Store
	Host             driver.Host
	Auth             *auth.Manager
	Jobs             *jobs.Engine
	Alerts           *alerts.Engine
	Metrics          *metrics.Collector
	MCP              *mcp.Server
	Events           *EventBroker
	Version          string
	Mode             string // "linux" | "mock"
	SecureCookies    bool
	TrustedProxies   []netip.Prefix

	api    huma.API
	router chi.Router
}

func NewServer(st *store.Store, host driver.Host, authMgr *auth.Manager, jobEng *jobs.Engine, alertEng *alerts.Engine, metricsCol *metrics.Collector, events *EventBroker, version, mode string, secureCookies bool) *Server {
	s := &Server{
		Store:         st,
		Host:          host,
		Auth:          authMgr,
		Jobs:          jobEng,
		Alerts:        alertEng,
		Metrics:       metricsCol,
		MCP:           &mcp.Server{Store: st, Host: host, Jobs: jobEng, Alerts: alertEng, Metrics: metricsCol, Version: version},
		Events:        events,
		Version:       version,
		Mode:          mode,
		SecureCookies: secureCookies,
	}
	metricsCol.Attach(version, jobEng)
	s.buildRouter()
	s.MCP.API = s.LocalHandler
	return s
}

func (s *Server) Handler() http.Handler { return s.router }

// OpenAPIJSON returns the exact OpenAPI 3.1 schema generated from all Huma routes.
func (s *Server) OpenAPIJSON() ([]byte, error) {
	return json.MarshalIndent(s.api.OpenAPI(), "", "  ")
}

func (s *Server) buildRouter() {
	r := chi.NewRouter()
	r.Use(middleware.Compress(5))
	r.Use(s.securityHeadersMiddleware)
	r.Use(s.clientIPMiddleware)
	r.Use(maxBodySizeMiddleware(maxAPIBodyBytes))
	r.Use(csrfMiddleware)
	r.Use(s.attachPrincipalMiddleware)
	r.Use(readOnlyGuard)

	cfg := huma.DefaultConfig("diskyard", s.Version)
	cfg.Info.Description = "Diskyard v2 — privilege-separated Linux file server & storage console API."
	cfg.OpenAPIPath = "/api/openapi"
	cfg.DocsPath = "/api/docs"
	api := humachi.New(r, cfg)
	s.api = api

	// Raw HTTP endpoints (cookies/redirects/SSE)
	r.Get("/api/v1/events", func(w http.ResponseWriter, req *http.Request) {
		if _, ok := principalFrom(req.Context()); !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.Events.ServeSSE(w, req, s.Version, func() bool {
			_, err := s.authenticate(req)
			return !errors.Is(err, store.ErrNotFound)
		})
	})
	r.Get("/api/v1/auth/oidc/login", s.handleOIDCLogin)
	r.Get("/api/v1/auth/oidc/callback", s.handleOIDCCallback)
	r.Get("/metrics", func(w http.ResponseWriter, req *http.Request) {
		p, ok := principalFrom(req.Context())
		if !ok || !p.Can("monitor") {
			s.monitorChallenge(w, req, ok)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if s.Metrics != nil {
			_, _ = w.Write([]byte(s.Metrics.RenderPrometheus(req.Context())))
		}
	})
	r.Get("/api/health", s.handleHealth)
	s.registerMCPRoutes(r)
	s.registerOAuthMCPRoutes(r)

	// OpenAPI 3.1 typed operations (generate TS client + types automatically)
	s.registerAuthOps(api)
	s.registerAccessOps(api)
	s.registerStatusAndConfigOps(api)
	s.registerShareOps(api)
	s.registerShareExtraOps(api)
	s.registerUserOps(api)
	s.registerMemberOps(api)
	s.registerFolderOps(api)
	s.registerStorageOps(api)
	s.registerDiskErrorOps(api)
	s.registerPlacementRuleOps(api)
	s.registerJobOps(api)
	s.registerJobEditOps(api)
	s.registerBackupUsageOps(api)
	s.registerCloudRemoteOps(api)
	s.registerSystemOps(api)
	s.registerFeatureOps(api)
	s.registerRecoveryOps(api)
	s.registerSnapshotFileOps(api)
	RegisterPullSSHOps(api)
	s.registerSSHHostKeyOps(api)
	s.RegisterWebPushOps(api)

	// Static SPA fallback
	s.mountSPA(r)
	s.router = r
}

func (s *Server) mountSPA(r chi.Router) {
	sub, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		return
	}
	fileSrv := http.FileServer(http.FS(sub))
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		if isAPIPath(req.URL.Path) {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		p := strings.TrimPrefix(req.URL.Path, "/")
		if p != "" {
			if _, err := fs.Stat(sub, p); err == nil {
				// Built files carry a hash of their content in the name,
				// so a browser may keep them for good; the rest is checked
				// with the server each time.
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
				fileSrv.ServeHTTP(w, req)
				return
			}
		}
		index, err := fs.ReadFile(sub, "index.html")
		if err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("diskyard v2 API is running. Run `make ui` or `npm run dev` in ui/ to load the web console.\nOpenAPI docs: /api/docs\n"))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}

// --- Middleware ---

const contentSecurityPolicy = "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		// Only over a connection this server encrypted itself: HSTS sent over
		// plain HTTP is ignored by browsers, and behind a proxy the proxy
		// owns the policy for its name and subdomains.
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

func maxBodySizeMiddleware(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				if r.ContentLength > limit {
					http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
					return
				}
				if r.Body != nil {
					if r.ContentLength < 0 && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
						data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
						if err != nil {
							http.Error(w, "failed to read request body", http.StatusBadRequest)
							return
						}
						if int64(len(data)) > limit {
							http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
							return
						}
						_ = r.Body.Close()
						r.Body = io.NopCloser(bytes.NewReader(data))
						r.ContentLength = int64(len(data))
					}
					r.Body = http.MaxBytesReader(w, r.Body, limit)
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (s *Server) clientIPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := s.extractClientIP(r)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientIPKey{}, ip)))
	})
}

func (s *Server) extractClientIP(r *http.Request) string {
	peerAddr, ok := parseIP(r.RemoteAddr)
	if !ok {
		return "local"
	}
	if !s.isTrustedProxy(peerAddr) {
		return peerAddr.String()
	}
	// Peer is an explicitly trusted proxy: walk X-Forwarded-For from right to left
	// so attacker-prepended headers cannot spoof the client IP behind a reverse proxy.
	headers := r.Header.Values("X-Forwarded-For")
	if len(headers) == 0 {
		return peerAddr.String()
	}
	var hops []string
	for _, h := range headers {
		for _, part := range strings.Split(h, ",") {
			hops = append(hops, strings.TrimSpace(part))
		}
	}
	var lastTrusted netip.Addr
	for i := len(hops) - 1; i >= 0; i-- {
		addr, valid := parseIP(hops[i])
		if !valid {
			if lastTrusted.IsValid() {
				return lastTrusted.String()
			}
			return peerAddr.String()
		}
		if !s.isTrustedProxy(addr) {
			return addr.String()
		}
		lastTrusted = addr
	}
	if lastTrusted.IsValid() {
		return lastTrusted.String()
	}
	return peerAddr.String()
}

func (s *Server) isTrustedProxy(addr netip.Addr) bool {
	if !addr.IsValid() || len(s.TrustedProxies) == 0 {
		return false
	}
	addr = addr.Unmap()
	for _, pfx := range s.TrustedProxies {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

func parseIP(raw string) (netip.Addr, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Addr{}, false
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func clientIPFrom(ctx context.Context) string {
	if ip, ok := ctx.Value(clientIPKey{}).(string); ok && ip != "" {
		return ip
	}
	return "local"
}

func csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		// Bearer tokens are immune to CSRF (and attachPrincipalMiddleware refuses
		// cookie fallback whenever an Authorization: Bearer header is present).
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			next.ServeHTTP(w, r)
			return
		}
		// OAuth 2.0 dynamic registration and PKCE token exchange do not use
		// session cookies and must be callable cross-origin by browser MCP clients.
		if r.URL.Path == "/oauth/token" || r.URL.Path == "/oauth/register" {
			next.ServeHTTP(w, r)
			return
		}
		// Modern Fetch Metadata cross-site block.
		if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
			http.Error(w, "cross-origin mutation refused", http.StatusForbidden)
			return
		}
		// Fallback Origin check for browsers/clients without Fetch Metadata.
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
				http.Error(w, "cross-origin mutation refused", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) attachPrincipalMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.authenticate(r)
		switch {
		case err == nil:
			r = r.WithContext(context.WithValue(store.WithActor(r.Context(), p.Actor), principalKey{}, p))
		case errors.Is(err, store.ErrNotFound) || r.Context().Err() != nil:
		default:
			// Not "nobody": a console told so shows its sign-in page, and an
			// assistant asks to be connected again.
			msg := uncheckedSignIn(err)
			if needsPrincipal(r.URL.Path) {
				writeJSONError(w, http.StatusInternalServerError, msg)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// needsPrincipal reports whether the answer for path depends on who asks.
// Signing in and out does not.
func needsPrincipal(path string) bool {
	if strings.HasPrefix(path, "/api/") {
		return !strings.HasPrefix(path, "/api/v1/auth/")
	}
	return path == "/metrics" || path == "/oauth/authorize" || isMCPPath(path)
}

// uncheckedSignIn logs why a sign-in could not be checked and returns what to
// tell someone who may be anybody.
func uncheckedSignIn(err error) string {
	log.Printf("warning: checking a sign-in: %v", err)
	return "could not check your sign-in: the server cannot read its database"
}

// authenticate says who sent r, by its API key or session cookie. The error is
// store.ErrNotFound when it is nobody; any other means it could not be read.
func (s *Server) authenticate(r *http.Request) (auth.Principal, error) {
	if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		// Never fall back to cookie auth if an explicit Bearer header failed.
		p, err := s.Auth.AuthenticateBearer(r.Context(), tok)
		// An assistant's OAuth token is for MCP only, as its consent said.
		if err == nil && p.GrantID != "" && !isMCPPath(r.URL.Path) {
			return auth.Principal{}, store.ErrNotFound
		}
		return p, err
	}
	if c, err := r.Cookie(auth.CookieName); err == nil && c.Value != "" {
		return s.Auth.AuthenticateCookie(r.Context(), c.Value)
	}
	return auth.Principal{}, store.ErrNotFound
}

func principalFrom(ctx context.Context) (auth.Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(auth.Principal)
	return p, ok
}

func requireScope(ctx context.Context, scope string) (auth.Principal, error) {
	p, ok := principalFrom(ctx)
	if !ok {
		return auth.Principal{}, huma.Error401Unauthorized("authentication required")
	}
	if scope != "" && !p.Can(scope) {
		return auth.Principal{}, huma.Error403Forbidden("missing required scope: " + scope)
	}
	return p, nil
}

func (s *Server) audit(ctx context.Context, p auth.Principal, action, target, outcome, detail string) {
	_ = s.Store.AppendAudit(ctx, domain.AuditEntry{
		Actor:   p.Actor,
		Role:    p.Role,
		Action:  action,
		Target:  target,
		Outcome: outcome,
		Detail:  detail,
	})
}

// share reads the share that a request names.
func (s *Server) share(ctx context.Context, name string) (domain.Share, error) {
	sh, err := s.Store.GetShare(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return sh, huma.Error404NotFound("share not found")
	}
	if err != nil {
		return sh, huma.Error500InternalServerError(err.Error())
	}
	return sh, nil
}

// --- OIDC HTTP Redirect Handlers ---

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	// The provider sends the browser back to the configured address, and the
	// cookie below must be there too: someone who opened the console under
	// another name or its IP starts over under that one (once, as a proxy may
	// hide the name asked for).
	if cfg, err := s.Store.GetConfig(r.Context()); err == nil && cfg.OIDC != nil && !r.URL.Query().Has("home") {
		if back, err := url.Parse(cfg.OIDC.RedirectURL); err == nil && back.Host != "" && !strings.EqualFold(back.Host, r.Host) {
			http.Redirect(w, r, back.Scheme+"://"+back.Host+r.URL.Path+"?home", http.StatusFound)
			return
		}
	}
	u, state, err := s.Auth.StartOIDC(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.SetCookie(w, s.oidcStateCookie(state, 600))
	http.Redirect(w, r, u, http.StatusFound)
}

// oidcStateCookie ties a sign-in to the browser that started it, so nobody
// can be signed in to someone else's account by a link.
func (s *Server) oidcStateCookie(state string, maxAge int) *http.Cookie {
	c := s.sessionCookie(state, maxAge)
	c.Name = auth.CookieName + "_oidc"
	return c
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	from := "from " + clientIPFrom(ctx)
	started, err := r.Cookie(s.oidcStateCookie("", 0).Name)
	http.SetCookie(w, s.oidcStateCookie("", -1))
	if err != nil || started.Value == "" || started.Value != r.URL.Query().Get("state") {
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "oidc", Role: "oidc", Action: "auth.login", Outcome: "denied", Detail: from + ": not started in this browser"})
		http.Error(w, "This sign-in was not started in this browser, or took too long. Go back to Diskyard and sign in again.", http.StatusUnauthorized)
		return
	}
	res, err := s.Auth.CompleteOIDC(ctx, r.URL.Query().Get("state"), r.URL.Query().Get("code"))
	if errors.Is(err, auth.ErrOIDCRefused) {
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: res.Actor, Role: "oidc", Action: "auth.login", Outcome: "denied", Detail: from + ": matches no single sign-on rule"})
		http.Error(w, "Your account at the identity provider is not allowed to sign in here. Ask the administrator to add you.", http.StatusForbidden)
		return
	}
	if errors.Is(err, auth.ErrOIDCBlocked) {
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: res.Actor, Role: "oidc", Action: "auth.login", Outcome: "denied", Detail: from + ": blocked on this server"})
		http.Error(w, "An administrator blocked your account on this server.", http.StatusForbidden)
		return
	}
	if err != nil {
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "oidc", Role: "oidc", Action: "auth.login", Outcome: "denied", Detail: from + ": " + err.Error()})
		http.Error(w, "SSO login failed: "+err.Error(), http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, s.sessionCookie(res.Token, int(auth.SessionLifetime.Seconds())))
	_ = s.Store.AppendAudit(ctx, domain.AuditEntry{
		Actor: res.Actor, Role: res.Role, Action: "auth.login", Outcome: "ok", Detail: from + " via single sign-on",
	})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) sessionCookie(val string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     auth.CookieName,
		Value:    val,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.SecureCookies,
		SameSite: http.SameSiteLaxMode,
	}
}

// --- Auth Operations ---

type SessionOut struct {
	Body domain.SessionInfo
}

type SetupIn struct {
	Body struct {
		SetupCode string `json:"setupCode" doc:"One-time code printed by 'sudo -u _diskyard diskyard setup-code' on the server" maxLength:"64"`
		Name      string `json:"name,omitempty" doc:"Account name for the first admin; admin when empty" maxLength:"32"`
		Password  string `json:"password" minLength:"8" maxLength:"256"`
	}
}

type AuthCookieOut struct {
	SetCookie http.Cookie `header:"Set-Cookie"`
	Body      domain.SessionInfo
}

func (s *Server) registerAuthOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "getSession",
		Method:      http.MethodGet,
		Path:        "/api/v1/session",
		Summary:     "Get current authentication session",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, _ *struct{}) (*SessionOut, error) {
		return &SessionOut{Body: s.sessionInfo(ctx)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setupAdmin",
		Method:      http.MethodPost,
		Path:        "/api/v1/auth/setup",
		Summary:     "Create the first admin account with the one-time code from `sudo -u _diskyard diskyard setup-code`",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, in *SetupIn) (*AuthCookieOut, error) {
		from := "from " + clientIPFrom(ctx)
		tok, p, err := s.Auth.ClaimSetup(ctx, clientIPFrom(ctx), in.Body.SetupCode, in.Body.Name, in.Body.Password)
		switch {
		case errors.Is(err, auth.ErrSetupDone):
			return nil, huma.Error409Conflict("an admin account already exists; sign in instead")
		case errors.Is(err, auth.ErrBadSetupCode), errors.Is(err, auth.ErrThrottled):
			_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "anonymous", Action: "auth.setup", Outcome: "denied", Detail: from + ": " + err.Error()})
			return nil, huma.Error403Forbidden(err.Error())
		case errors.As(err, new(auth.InputError)):
			return nil, huma.Error400BadRequest(err.Error())
		case err != nil:
			return nil, huma.Error500InternalServerError(uncheckedSignIn(err))
		}
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: p.Actor, Role: p.Role, Action: "auth.setup", Outcome: "ok", Detail: from})
		return &AuthCookieOut{
			SetCookie: *s.sessionCookie(tok, int(auth.SessionLifetime.Seconds())),
			Body:      s.sessionInfoFor(ctx, p),
		}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "login",
		Method:      http.MethodPost,
		Path:        "/api/v1/auth/login",
		Summary:     "Sign in with a local account name and password (Argon2id)",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name     string `json:"name,omitempty" doc:"Account name; admin when empty" maxLength:"32"`
			Password string `json:"password" minLength:"1" maxLength:"256"`
		}
	}) (*AuthCookieOut, error) {
		ip := clientIPFrom(ctx)
		name := in.Body.Name
		if name == "" {
			name = auth.DefaultAdmin
		}
		tok, p, err := s.Auth.LoginPassword(ctx, ip, name, in.Body.Password)
		if err != nil {
			_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: name, Action: "auth.login", Outcome: "denied", Detail: "from " + ip + ": " + err.Error()})
			if !auth.Refused(err) {
				return nil, huma.Error500InternalServerError(uncheckedSignIn(err))
			}
			return nil, huma.Error401Unauthorized(err.Error())
		}
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: p.Actor, Role: p.Role, Action: "auth.login", Outcome: "ok", Detail: "from " + ip})
		return &AuthCookieOut{
			SetCookie: *s.sessionCookie(tok, int(auth.SessionLifetime.Seconds())),
			Body:      s.sessionInfoFor(ctx, p),
		}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "logout",
		Method:      http.MethodPost,
		Path:        "/api/v1/auth/logout",
		Summary:     "Sign out and revoke session cookie",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, in *struct {
		Session string `cookie:"diskyard_session"`
	}) (*AuthCookieOut, error) {
		if p, ok := principalFrom(ctx); ok && p.SessionHash != nil {
			_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: p.Actor, Role: p.Role, Action: "auth.logout", Outcome: "ok", Detail: "from " + clientIPFrom(ctx)})
		}
		_ = s.Auth.RevokeCookie(ctx, in.Session)
		return &AuthCookieOut{
			SetCookie: *s.sessionCookie("", -1),
			Body:      domain.SessionInfo{Authenticated: false, Mode: s.Mode, Version: s.Version},
		}, nil
	})
}

func (s *Server) sessionInfo(ctx context.Context) domain.SessionInfo {
	p, ok := principalFrom(ctx)
	if !ok {
		return s.sessionInfoFor(ctx, auth.Principal{})
	}
	return s.sessionInfoFor(ctx, p)
}

func (s *Server) sessionInfoFor(ctx context.Context, p auth.Principal) domain.SessionInfo {
	cfg, _ := s.Store.GetConfig(ctx)
	hasAdmin, err := s.Auth.HasLocalAdmin(ctx)
	info := domain.SessionInfo{
		Authenticated: p.Actor != "",
		Actor:         p.Actor,
		Role:          p.Role,
		AuthMethod:    p.AuthMethod,
		SetupRequired: err == nil && !hasAdmin,
		Mode:          s.Mode,
		Version:       s.Version,
	}
	if cfg.OIDC != nil && cfg.OIDC.Enabled {
		// Single sign-on that can make someone admin is a way in already, so
		// the first-run screen and its local account are not needed.
		if cfg.OIDC.HasAdminRule() {
			info.SetupRequired = false
		}
		info.OIDCEnabled = true
		info.OIDCName = cfg.OIDC.Name
		info.PasswordDisabled = cfg.OIDC.DisablePassword
	}
	return info
}

// --- Overview Status & Unified Config ---

type OverviewOut struct {
	Body struct {
		Host       domain.HostStatus `json:"host"`
		ShareCount int               `json:"shareCount"`
		UserCount  int               `json:"userCount"`
		JobCount   int               `json:"jobCount"`
		DiskCount  int               `json:"diskCount"`
		PoolCount  int               `json:"poolCount"`
		Problems   []string          `json:"problems"`
	}
}

func (s *Server) registerStatusAndConfigOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "getStatus",
		Method:      http.MethodGet,
		Path:        "/api/v1/status",
		Summary:     "Get server overview, service status, and counts",
		Tags:        []string{"Overview"},
	}, func(ctx context.Context, _ *struct{}) (*OverviewOut, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		shares, err := s.Store.ListShares(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		hostSt, err := s.Host.Status(ctx, cfg, shares)
		if err != nil {
			return nil, huma.Error502BadGateway("host agent error: " + err.Error())
		}
		users, _ := s.Host.ListUsers(ctx)
		jobsList, err := s.Store.ListJobs(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		stor, _ := s.Host.InspectStorage(ctx)
		out := &OverviewOut{}
		out.Body.Host = hostSt
		out.Body.ShareCount = len(shares)
		out.Body.UserCount = len(users)
		out.Body.JobCount = len(jobsList)
		out.Body.DiskCount = len(stor.Disks)
		out.Body.PoolCount = len(stor.Pools)
		out.Body.Problems = stor.Problems
		// Placement rules whose storage is not what was approved appear here
		// the way pool problems do.
		out.Body.Problems = append(out.Body.Problems, s.placementProblemLines(ctx)...)
		if out.Body.Problems == nil {
			out.Body.Problems = []string{}
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getConfig",
		Method:      http.MethodGet,
		Path:        "/api/v1/config",
		Summary:     "Get unified system configuration",
		Tags:        []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body domain.SystemConfig }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body domain.SystemConfig }{Body: cfg}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "updateConfig",
		Method:      http.MethodPut,
		Path:        "/api/v1/config",
		Summary:     "Update unified system configuration (no config.json/settings.json split)",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Config           domain.SystemConfig `json:"config"`
			OIDCClientSecret string              `json:"oidcClientSecret,omitempty"`
		}
	}) (*struct{ Body domain.SystemConfig }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		cur, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if cur.Declarative {
			return nil, huma.Error409Conflict("server is running in --declarative mode")
		}
		in.Body.Config.Declarative = false // only the server's start sets it
		if len(in.Body.Config.ShareRoots) == 0 {
			return nil, huma.Error400BadRequest("shareRoots cannot be empty")
		}
		for _, r := range in.Body.Config.ShareRoots {
			if err := domain.ValidateAbsPath(r); err != nil {
				return nil, huma.Error400BadRequest("invalid shareRoot: " + err.Error())
			}
		}
		if err := s.Auth.CheckOIDC(ctx, in.Body.Config.OIDC); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Auth.ApplySSORules(ctx); err != nil { // notes the rules in force until now
			return nil, huma.Error500InternalServerError(err.Error())
		}
		// From here on everything is done even if the browser is closed: new
		// rules must not be saved without signing out who came in under the old.
		ctx = context.WithoutCancel(ctx)
		if in.Body.OIDCClientSecret != "" {
			if err := s.Store.PutSecret(ctx, auth.OIDCSecretName, []byte(in.Body.OIDCClientSecret)); err != nil {
				return nil, huma.Error500InternalServerError(err.Error())
			}
		}
		if err := s.Store.SaveConfig(ctx, in.Body.Config); err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if err := s.Auth.ApplySSORules(ctx); err != nil {
			return nil, huma.Error500InternalServerError("Settings saved, but people signed in through single sign-on could not be signed out", err)
		}
		s.audit(ctx, p, "config.update", "system", "ok", "")
		s.Events.Publish("config")
		updated, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		return &struct{ Body domain.SystemConfig }{Body: updated}, nil
	})
}

// --- Shares ---

type ShareListOut struct {
	Body struct {
		Shares  []domain.Share `json:"shares"`
		SMBText string         `json:"smbText"`
		NFSText string         `json:"nfsText"`
	}
}

type ShareOut struct {
	Body struct {
		Share    domain.Share `json:"share"`
		Warnings []string     `json:"warnings"`
	}
}

type PreviewOut struct {
	Body struct {
		SMBText string `json:"smbText"`
		NFSText string `json:"nfsText"`
	}
}

func (s *Server) registerShareOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listShares",
		Method:      http.MethodGet,
		Path:        "/api/v1/shares",
		Summary:     "List all SMB/NFS shares with rendered config text",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, _ *struct{}) (*ShareListOut, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		list, err := s.Store.ListShares(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &ShareListOut{}
		out.Body.Shares = list
		out.Body.SMBText = render.Samba(list)
		out.Body.NFSText = render.Exports(list)
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "previewShare",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/preview",
		Summary:     "Validate a share and preview exact generated Samba & NFS lines",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct{ Body domain.Share }) (*PreviewOut, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		list, err := s.Store.ListShares(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &PreviewOut{}
		out.Body.SMBText, out.Body.NFSText, err = render.PreviewShare(list, in.Body)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		return out, nil
	})

	shareError := func(err error) error {
		switch {
		case errors.Is(err, store.ErrNotFound):
			return huma.Error404NotFound("share not found")
		case errors.Is(err, store.ErrConflict):
			return huma.Error409Conflict("share already exists")
		case errors.Is(err, store.ErrStale):
			return huma.Error409Conflict("share was modified or replaced; reload and retry")
		case errors.Is(err, store.ErrHostHasShares), errors.Is(err, store.ErrDeclarative):
			return huma.Error409Conflict(err.Error())
		default:
			return huma.Error400BadRequest(err.Error())
		}
	}
	save := func(ctx context.Context, p auth.Principal, sh domain.Share, create bool, action string) (*ShareOut, error) {
		saved, res, err := s.Store.SaveShare(ctx, s.Host, sh, create)
		if err != nil {
			s.audit(ctx, p, action, sh.Name, "error", err.Error())
			return nil, shareError(err)
		}
		s.audit(ctx, p, action, saved.Name, "ok", saved.Path)
		s.Events.Publish("shares")
		// The job that empties the share's recycle bin follows its setting.
		if s.Jobs != nil && s.Jobs.SyncRecycleJobs(context.WithoutCancel(ctx)) == nil {
			s.Events.Publish("jobs")
		}
		out := &ShareOut{}
		out.Body.Share = saved
		out.Body.Warnings = res.Warnings
		return out, nil
	}
	huma.Register(api, huma.Operation{
		OperationID: "createShare",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares",
		Summary:     "Create a share, validate via host agent, apply & persist atomically",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct{ Body domain.Share }) (*ShareOut, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		return save(ctx, p, in.Body, true, "share.create")
	})

	huma.Register(api, huma.Operation{
		OperationID: "updateShare",
		Method:      http.MethodPut,
		Path:        "/api/v1/shares/{name}",
		Summary:     "Update a share with optimistic revision check",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Body domain.Share
	}) (*ShareOut, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		// The body's name may differ from the path's: that renames the
		// share. The path names the share being edited, so it must be the
		// one with the body's id.
		cur, err := s.Store.GetShare(ctx, in.Name)
		if err != nil {
			return nil, shareError(err)
		}
		if cur.ID != in.Body.ID {
			return nil, shareError(store.ErrStale)
		}
		if in.Body.Name == "" {
			in.Body.Name = cur.Name
		}
		return save(ctx, p, in.Body, false, "share.update")
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteShare",
		Method:      http.MethodDelete,
		Path:        "/api/v1/shares/{name}",
		Summary:     "Remove a share and apply updated SMB/NFS configs",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name     string `path:"name"`
		Revision int64  `query:"revision" required:"true" minimum:"1"`
		ID       string `query:"id" required:"true" minLength:"1"`
	}) (*struct{ Body domain.ApplyResult }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		res, err := s.Store.DeleteShare(ctx, s.Host, domain.Share{Name: in.Name, ID: in.ID, Revision: in.Revision})
		if err != nil {
			s.audit(ctx, p, "share.delete", in.Name, "error", err.Error())
			return nil, shareError(err)
		}
		_ = s.Jobs.SyncRecycleJobs(context.WithoutCancel(ctx))
		reloadErr := s.Jobs.Reload(context.WithoutCancel(ctx))
		s.audit(ctx, p, "share.delete", in.Name, "ok", "")
		s.Events.Publish("shares")
		s.Events.Publish("jobs")
		if reloadErr != nil {
			return nil, huma.Error500InternalServerError("Change saved but schedules could not be refreshed", reloadErr)
		}
		return &struct{ Body domain.ApplyResult }{Body: res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "applyShares",
		Method:      http.MethodPost,
		Path:        "/api/v1/shares/apply",
		Summary:     "Re-render and apply Samba and NFS files from SQLite state",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body domain.ApplyResult }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		res, err := s.Store.ApplyShares(ctx, s.Host)
		if err != nil {
			s.audit(ctx, p, "shares.apply", "", "error", err.Error())
			return nil, shareError(err)
		}
		s.audit(ctx, p, "shares.apply", "", "ok", "")
		s.Events.Publish("shares")
		return &struct{ Body domain.ApplyResult }{Body: res}, nil
	})
}

// --- Users ---

func (s *Server) registerUserOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listUsers",
		Method:      http.MethodGet,
		Path:        "/api/v1/users",
		Summary:     "List Samba share users and linked SSO emails",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Users []domain.ShareUser `json:"users"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		users, err := s.Host.ListUsers(ctx)
		if err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		links, err := s.Store.ListUserLinks(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		for i := range users {
			users[i].LinkedEmail = links[users[i].Name]
		}
		out := &struct {
			Body struct {
				Users []domain.ShareUser `json:"users"`
			}
		}{}
		out.Body.Users = users
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createUser",
		Method:      http.MethodPost,
		Path:        "/api/v1/users",
		Summary:     "Create a share user (Samba + nologin system account)",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name     string `json:"name"`
			Password string `json:"password" minLength:"8" maxLength:"256"`
		}
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "users:write")
		if err != nil {
			return nil, err
		}
		if err := s.Host.CreateUser(ctx, in.Body.Name, in.Body.Password); err != nil {
			s.audit(ctx, p, "user.create", in.Body.Name, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "user.create", in.Body.Name, "ok", "")
		s.Events.Publish("users")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setUserPassword",
		Method:      http.MethodPut,
		Path:        "/api/v1/users/{name}/password",
		Summary:     "Change a share user's Samba password",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
		Body struct {
			Password string `json:"password" minLength:"8" maxLength:"256"`
		}
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "users:write")
		if err != nil {
			return nil, err
		}
		if err := s.Host.SetUserPassword(ctx, in.Name, in.Body.Password); err != nil {
			s.audit(ctx, p, "user.passwd", in.Name, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "user.passwd", in.Name, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteUser",
		Method:      http.MethodDelete,
		Path:        "/api/v1/users/{name}",
		Summary:     "Delete a share user (refuses if still referenced by a share)",
		Tags:        []string{"Users"},
	}, func(ctx context.Context, in *struct {
		Name string `path:"name"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "users:write")
		if err != nil {
			return nil, err
		}
		var hostErr error
		err = s.Store.DeleteShareUser(ctx, in.Name, func(ctx context.Context, name string) error {
			hostErr = s.Host.DeleteUser(ctx, name)
			return hostErr
		})
		if err != nil {
			s.audit(ctx, p, "user.delete", in.Name, "error", err.Error())
		}
		switch {
		case errors.Is(err, store.ErrConflict):
			return nil, huma.Error409Conflict(conflictText(err))
		case hostErr != nil:
			return nil, huma.Error400BadRequest(err.Error())
		case err != nil:
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "user.delete", in.Name, "ok", "")
		s.Events.Publish("users")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})
}

// --- Folders & POSIX ACLs ---

func (s *Server) registerFolderOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listFolders",
		Method:      http.MethodGet,
		Path:        "/api/v1/folders",
		Summary:     "List folders inside configured share roots",
		Tags:        []string{"Folders"},
	}, func(ctx context.Context, in *struct {
		Path string `query:"path"`
	}) (*struct {
		Body struct {
			Roots   []string             `json:"roots"`
			Folders []domain.FolderEntry `json:"folders"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		list, err := s.Host.ListFolders(ctx, cfg.ShareRoots, in.Path)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		out := &struct {
			Body struct {
				Roots   []string             `json:"roots"`
				Folders []domain.FolderEntry `json:"folders"`
			}
		}{}
		out.Body.Roots = cfg.ShareRoots
		out.Body.Folders = list
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createFolder",
		Method:      http.MethodPost,
		Path:        "/api/v1/folders",
		Summary:     "Create a directory inside an allowed share root",
		Tags:        []string{"Folders"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Path  string `json:"path"`
			Owner string `json:"owner,omitempty"`
			Group string `json:"group,omitempty"`
			Mode  string `json:"mode,omitempty"`
		}
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if err := s.Host.CreateFolder(ctx, cfg.ShareRoots, in.Body.Path, in.Body.Owner, in.Body.Group, in.Body.Mode); err != nil {
			s.audit(ctx, p, "folder.create", in.Body.Path, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "folder.create", in.Body.Path, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getFolderPerms",
		Method:      http.MethodGet,
		Path:        "/api/v1/folders/perms",
		Summary:     "Read owner, group, mode, and POSIX ACLs of a folder",
		Tags:        []string{"Folders"},
	}, func(ctx context.Context, in *struct {
		Path string `query:"path" required:"true"`
	}) (*struct{ Body domain.FolderPerms }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		fp, err := s.Host.GetFolderPerms(ctx, cfg.ShareRoots, in.Path)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		return &struct{ Body domain.FolderPerms }{Body: fp}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "setFolderPerms",
		Method:      http.MethodPut,
		Path:        "/api/v1/folders/perms",
		Summary:     "Update owner, group, mode, and POSIX ACLs; dryRun previews, recursive also changes what is inside",
		Tags:        []string{"Folders"},
	}, func(ctx context.Context, in *struct{ Body domain.SetFolderPermsRequest }) (*struct{ Body domain.FolderPermsReport }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		cfg, err := s.Store.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		rep, err := s.Host.SetFolderPerms(ctx, cfg.ShareRoots, in.Body)
		if err != nil {
			if !in.Body.DryRun {
				s.audit(ctx, p, "folder.perms", in.Body.Path, "error", err.Error())
			}
			return nil, huma.Error400BadRequest(err.Error())
		}
		if !in.Body.DryRun {
			s.audit(ctx, p, "folder.perms", in.Body.Path, "ok", fmt.Sprintf("changed %d folders, %d files; %d skipped, %d failed", rep.ChangedFolders, rep.ChangedFiles, rep.Skipped, rep.Failed))
		}
		return &struct{ Body domain.FolderPermsReport }{Body: rep}, nil
	})
}

// --- Storage (Real Plan-Preview-Execute) ---

func (s *Server) registerStorageOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "getStorage",
		Method:      http.MethodGet,
		Path:        "/api/v1/storage",
		Summary:     "Inspect physical disks, SMART health, and storage pools",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body domain.StorageReport }, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		rep, err := s.Host.InspectStorage(ctx)
		if err != nil {
			return nil, huma.Error502BadGateway(err.Error())
		}
		return &struct{ Body domain.StorageReport }{Body: rep}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "planStorageOp",
		Method:      http.MethodPost,
		Path:        "/api/v1/storage/plan",
		Summary:     "Build a validated dry-run plan for a real storage operation",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct{ Body domain.StorageOpRequest }) (*struct{ Body domain.StoragePlan }, error) {
		if _, err := requireScope(ctx, "storage:write"); err != nil {
			return nil, err
		}
		p, _ := requireScope(ctx, "storage:write")
		// A plan on a saved folder rule works on the rule the server loads
		// itself; the caller only names it by id and revision.
		onSaved := savedRuleAction(in.Body)
		if onSaved {
			// What the caller sent is checked before the server adds its own.
			if err := s.Store.CheckPlacement(ctx, in.Body); err != nil {
				return nil, huma.Error400BadRequest(err.Error())
			}
			if err := s.resolveSavedRuleRequest(ctx, p, &in.Body); err != nil {
				return nil, placementRuleErr(err)
			}
		} else {
			if err := s.resolveActivationRequest(ctx, &in.Body); err != nil {
				return nil, placementRuleErr(err)
			}
			if err := s.Store.CheckPlacement(ctx, in.Body); err != nil {
				return nil, huma.Error400BadRequest(err.Error())
			}
		}
		plan, err := s.Host.PlanStorageOp(ctx, in.Body)
		if err == nil {
			err = s.checkStoragePlan(ctx, plan)
		}
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if q := in.Body.Placement; q != nil && q.RuleID != "" && plan.PlanID != "" {
			if err := s.Store.RememberPlacementPlan(ctx, plan.PlanID, q.RuleID, q.Revision); err != nil {
				return nil, huma.Error500InternalServerError(err.Error())
			}
		}
		return &struct{ Body domain.StoragePlan }{Body: plan}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "executeStoragePlan",
		Method:      http.MethodPost,
		Path:        "/api/v1/storage/execute",
		Summary:     "Start a previously generated storage plan after typed confirmation; it runs in the background",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct{ Body domain.ExecutePlanRequest }) (*struct {
		Body struct {
			OK        bool                    `json:"ok"`
			Operation domain.StorageOperation `json:"operation"`
		}
	}, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		if err := s.Store.CheckPlacementPlan(ctx, in.Body.PlanID); err != nil {
			s.audit(ctx, p, "storage.execute", in.Body.PlanID, "error", err.Error())
			return nil, placementRuleErr(err)
		}
		op, err := s.Host.StartStoragePlan(ctx, in.Body)
		if err != nil {
			s.audit(ctx, p, "storage.execute", in.Body.PlanID, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "storage.execute", in.Body.PlanID, "ok", in.Body.ConfirmPhrase+": started "+op.ID)
		s.Events.Publish("storage")
		out := &struct {
			Body struct {
				OK        bool                    `json:"ok"`
				Operation domain.StorageOperation `json:"operation"`
			}
		}{}
		out.Body.OK = true
		out.Body.Operation = op
		return out, nil
	})

	s.registerStorageOperationOps(api)
}

// --- Unified Job Engine ---

func (s *Server) registerJobOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listJobs",
		Method:      http.MethodGet,
		Path:        "/api/v1/jobs",
		Summary:     "List all scheduled/manual jobs and recent runs",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Jobs []domain.Job    `json:"jobs"`
			Runs []domain.JobRun `json:"runs"`
		}
	}, error) {
		p, err := requireScope(ctx, "read")
		if err != nil {
			return nil, err
		}
		jlist, err := s.Store.ListJobs(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		if !p.Can("jobs:run") {
			jlist = jobs.RedactJobs(jlist)
		}
		runs, err := s.Store.ListJobRuns(ctx, "", 30)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Jobs []domain.Job    `json:"jobs"`
				Runs []domain.JobRun `json:"runs"`
			}
		}{}
		out.Body.Jobs = jlist
		out.Body.Runs = runs
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createJob",
		Method:      http.MethodPost,
		Path:        "/api/v1/jobs",
		Summary:     "Create a unified job (scrub, snapraid sync, recycle prune, backup, snapshot, mirror)",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name     string          `json:"name"`
			Kind     string          `json:"kind"`
			Schedule string          `json:"schedule,omitempty"`
			Enabled  bool            `json:"enabled"`
			Spec     json.RawMessage `json:"spec"`
			Secret   string          `json:"secret,omitempty"`
			// Storage credentials of the job's repository (S3 keys, ...).
			RepoCredentials map[string]string `json:"repoCredentials,omitempty"`
			ReportToken     string            `json:"reportToken,omitempty" doc:"Token sent with the job's report"`
		}
	}) (*struct{ Body domain.Job }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		idBytes := make([]byte, 8)
		_, _ = rand.Read(idBytes)
		jobID := hex.EncodeToString(idBytes)
		j := domain.Job{
			ID:       jobID,
			Name:     strings.TrimSpace(in.Body.Name),
			Kind:     in.Body.Kind,
			Schedule: strings.TrimSpace(in.Body.Schedule),
			Enabled:  in.Body.Enabled,
			Spec:     in.Body.Spec,
		}
		if j.Name == "" {
			return nil, huma.Error400BadRequest("job name required")
		}
		if j.Spec, err = s.Jobs.ChooseBackupEngine(ctx, j.Kind, j.Spec, in.Body.RepoCredentials); err != nil {
			return nil, jobErr(err)
		}
		if err := jobs.CheckRootFields(j.Kind, nil, j.Spec, p.Can("admin")); err != nil {
			return nil, huma.Error403Forbidden(err.Error())
		}
		if err := jobs.CheckOutsideSources(ctx, s.Store, j.Kind, nil, j.Spec, p.Can("admin")); err != nil {
			return nil, jobErr(err)
		}
		if err := jobs.CheckSecretUse(ctx, s.Store, j, nil, in.Body.Secret != "", p.Can("admin")); err != nil {
			return nil, jobErr(err)
		}
		if err := jobs.CheckKindScope(j.Kind, p.Can); err != nil {
			return nil, jobErr(err)
		}
		if j.Spec, err = jobs.StampPlacementConsent(j.Kind, nil, j.Spec, p.Actor, time.Now()); err != nil {
			return nil, jobErr(err)
		}
		if err := s.Jobs.ValidateJob(j); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := jobs.CreateJob(ctx, s.Store, j, in.Body.Secret, in.Body.RepoCredentials, in.Body.ReportToken); err != nil {
			return nil, jobErr(err)
		}
		reloadErr := s.Jobs.Reload(context.WithoutCancel(ctx))
		s.audit(ctx, p, "job.create", j.Name, "ok", j.Kind)
		if c := jobs.MoveConsent(j.Spec); c != "" {
			s.audit(ctx, p, "job.move_consent", j.Name, "ok", c)
		}
		s.Events.Publish("jobs")
		if reloadErr != nil {
			return nil, huma.Error500InternalServerError("Change saved but schedules could not be refreshed", reloadErr)
		}
		saved, err := s.Store.GetJob(ctx, j.ID)
		if err != nil {
			return nil, jobErr(err)
		}
		return &struct{ Body domain.Job }{Body: saved}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "triggerJob",
		Method:      http.MethodPost,
		Path:        "/api/v1/jobs/{id}/trigger",
		Summary:     "Trigger a job immediately",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body domain.JobRun }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		if err := jobs.CheckJobScope(ctx, s.Store, in.ID, p.Can); err != nil {
			return nil, jobErr(err)
		}
		run, err := s.Jobs.Trigger(ctx, in.ID, "manual")
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "job.trigger", in.ID, "ok", run.ID)
		return &struct{ Body domain.JobRun }{Body: run}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "cancelJob",
		Method:      http.MethodPost,
		Path:        "/api/v1/jobs/{id}/cancel",
		Summary:     "Cancel a currently running job without deleting its schedule",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		canceled := s.Jobs.Cancel(in.ID)
		s.audit(ctx, p, "job.cancel", in.ID, "ok", "")
		s.Events.Publish("jobs")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"canceled": canceled}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteJob",
		Method:      http.MethodDelete,
		Path:        "/api/v1/jobs/{id}",
		Summary:     "Delete a job",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		if err := jobs.CheckJobScope(ctx, s.Store, in.ID, p.Can); err != nil {
			return nil, jobErr(err)
		}
		if err := s.Store.DeleteJob(ctx, in.ID); err != nil {
			return nil, jobErr(err)
		}
		s.Jobs.Cancel(in.ID)
		reloadErr := s.Jobs.Reload(context.WithoutCancel(ctx))
		s.audit(ctx, p, "job.delete", in.ID, "ok", "")
		s.Events.Publish("jobs")
		if reloadErr != nil {
			return nil, huma.Error500InternalServerError("Change saved but schedules could not be refreshed", reloadErr)
		}
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "getJobRunLog",
		Method:      http.MethodGet,
		Path:        "/api/v1/jobs/runs/{runId}/log",
		Summary:     "Read log output for a job run",
		Tags:        []string{"Jobs"},
	}, func(ctx context.Context, in *struct {
		RunID string `path:"runId"`
	}) (*struct {
		Body struct {
			Log string `json:"log"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		text, live := s.Jobs.LiveLog(in.RunID)
		if !live {
			var err error
			if text, err = s.Store.GetJobRunLog(ctx, in.RunID); errors.Is(err, store.ErrNotFound) {
				return nil, huma.Error404NotFound("run not found")
			} else if err != nil {
				return nil, huma.Error500InternalServerError(err.Error())
			}
		}
		out := &struct {
			Body struct {
				Log string `json:"log"`
			}
		}{}
		out.Body.Log = text
		return out, nil
	})
}

// --- Audit & Scoped API Keys ---

func (s *Server) registerSystemOps(api huma.API) {
	huma.Register(api, huma.Operation{
		OperationID: "listAudit",
		Method:      http.MethodGet,
		Path:        "/api/v1/audit",
		Summary:     "Query SQLite audit log",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		Limit int `query:"limit" default:"100"`
	}) (*struct {
		Body struct {
			Entries []domain.AuditEntry `json:"entries"`
		}
	}, error) {
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		entries, err := s.Store.ListAudit(ctx, in.Limit)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Entries []domain.AuditEntry `json:"entries"`
			}
		}{}
		out.Body.Entries = entries
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "listAPIKeys",
		Method:      http.MethodGet,
		Path:        "/api/v1/keys",
		Summary:     "List scoped API keys (for scripts and MCP clients)",
		Tags:        []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*struct {
		Body struct {
			Keys []domain.APIKey `json:"keys"`
		}
	}, error) {
		if _, err := requireScope(ctx, "admin"); err != nil {
			return nil, err
		}
		keys, err := s.Store.ListAPIKeys(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		out := &struct {
			Body struct {
				Keys []domain.APIKey `json:"keys"`
			}
		}{}
		out.Body.Keys = keys
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createAPIKey",
		Method:      http.MethodPost,
		Path:        "/api/v1/keys",
		Summary:     "Create a scoped API key (secret token returned once)",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		}
	}) (*struct {
		Body struct {
			Key   domain.APIKey `json:"key"`
			Token string        `json:"token"`
		}
	}, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		k, tok, err := s.Auth.CreateAPIKey(ctx, in.Body.Name, in.Body.Scopes)
		if errors.Is(err, store.ErrConflict) {
			return nil, huma.Error409Conflict(conflictText(err))
		}
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "key.create", k.Name, "ok", strings.Join(k.Scopes, ","))
		out := &struct {
			Body struct {
				Key   domain.APIKey `json:"key"`
				Token string        `json:"token"`
			}
		}{}
		out.Body.Key = k
		out.Body.Token = tok
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteAPIKey",
		Method:      http.MethodDelete,
		Path:        "/api/v1/keys/{id}",
		Summary:     "Revoke an API key",
		Tags:        []string{"System"},
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "admin")
		if err != nil {
			return nil, err
		}
		if err := s.Store.DeleteAPIKey(ctx, in.ID); errors.Is(err, store.ErrNotFound) {
			return nil, huma.Error404NotFound("key not found")
		} else if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "key.delete", in.ID, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})
}
