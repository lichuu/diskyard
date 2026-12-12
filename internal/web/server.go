package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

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
)

//go:embed all:static
var embeddedStatic embed.FS

type principalKey struct{}
type clientIPKey struct{}

const maxAPIBodyBytes int64 = 256 << 10 // 256 KiB

// Server is the unprivileged web & OpenAPI 3.1 control plane (diskyard-web).
type Server struct {
	Store          *store.Store
	Host           driver.Host
	Auth           *auth.Manager
	Jobs           *jobs.Engine
	Alerts         *alerts.Engine
	Metrics        *metrics.Collector
	MCP            *mcp.Server
	Events         *EventBroker
	Version        string
	Mode           string // "linux" | "mock"
	SecureCookies  bool
	TrustedProxies []netip.Prefix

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
	s.buildRouter()
	return s
}

func (s *Server) Handler() http.Handler { return s.router }

// OpenAPIJSON returns the exact OpenAPI 3.1 schema generated from all Huma routes.
func (s *Server) OpenAPIJSON() ([]byte, error) {
	return json.MarshalIndent(s.api.OpenAPI(), "", "  ")
}

func (s *Server) buildRouter() {
	r := chi.NewRouter()
	r.Use(s.securityHeadersMiddleware)
	r.Use(s.clientIPMiddleware)
	r.Use(maxBodySizeMiddleware(maxAPIBodyBytes))
	r.Use(csrfMiddleware)
	r.Use(s.attachPrincipalMiddleware)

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
		s.Events.ServeSSE(w, req, s.Version)
	})
	r.Get("/api/v1/auth/oidc/login", s.handleOIDCLogin)
	r.Get("/api/v1/auth/oidc/callback", s.handleOIDCCallback)
	r.Get("/metrics", func(w http.ResponseWriter, req *http.Request) {
		p, ok := principalFrom(req.Context())
		if !ok || !p.Can("read") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if s.Metrics != nil {
			_, _ = w.Write([]byte(s.Metrics.RenderPrometheus(req.Context())))
		}
	})
	r.Post("/api/v1/mcp", func(w http.ResponseWriter, req *http.Request) {
		p, ok := principalFrom(req.Context())
		if !ok {
			http.Error(w, "bearer token required for MCP", http.StatusUnauthorized)
			return
		}
		s.MCP.ServeHTTP(w, req, p)
	})

	// OpenAPI 3.1 typed operations (generate TS client + types automatically)
	s.registerAuthOps(api)
	s.registerStatusAndConfigOps(api)
	s.registerShareOps(api)
	s.registerUserOps(api)
	s.registerMemberOps(api)
	s.registerFolderOps(api)
	s.registerStorageOps(api)
	s.registerJobOps(api)
	s.registerSystemOps(api)
	s.registerFeatureOps(api)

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
		if strings.HasPrefix(req.URL.Path, "/api/") {
			http.NotFound(w, req)
			return
		}
		p := strings.TrimPrefix(req.URL.Path, "/")
		if p != "" {
			if _, err := fs.Stat(sub, p); err == nil {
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
		if s.SecureCookies {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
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
		ctx := r.Context()
		if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {
			tok := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
			if p, err := s.Auth.AuthenticateBearer(ctx, tok); err == nil {
				next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, principalKey{}, p)))
				return
			}
			// Never fall back to cookie auth if an explicit Bearer header failed.
			next.ServeHTTP(w, r)
			return
		}
		if c, err := r.Cookie(auth.CookieName); err == nil && c.Value != "" {
			if p, err := s.Auth.AuthenticateCookie(ctx, c.Value); err == nil {
				next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, principalKey{}, p)))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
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

// --- OIDC HTTP Redirect Handlers ---

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	u, err := s.Auth.StartOIDC(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, u, http.StatusFound)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	tok, actor, err := s.Auth.CompleteOIDC(r.Context(), r.URL.Query().Get("state"), r.URL.Query().Get("code"))
	if err != nil {
		http.Error(w, "SSO login failed: "+err.Error(), http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, s.sessionCookie(tok, int(auth.SessionLifetime.Seconds())))
	_ = s.Store.AppendAudit(r.Context(), domain.AuditEntry{
		Actor: actor, Role: "oidc", Action: "login", Outcome: "ok", Detail: "oidc",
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

type PasswordIn struct {
	Body struct {
		Password string `json:"password" minLength:"8" maxLength:"256"`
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
		Summary:     "Set initial admin password on first run",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, in *PasswordIn) (*AuthCookieOut, error) {
		if s.Auth.HasAdminPassword(ctx) {
			return nil, huma.Error409Conflict("admin password is already configured")
		}
		if err := s.Auth.SetAdminPassword(ctx, in.Body.Password); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		tok, err := s.Auth.IssueSession(ctx, "admin", "admin", "password")
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "admin", Role: "admin", Action: "auth.setup", Outcome: "ok"})
		return &AuthCookieOut{
			SetCookie: *s.sessionCookie(tok, int(auth.SessionLifetime.Seconds())),
			Body:      s.sessionInfoFor(ctx, auth.Principal{Actor: "admin", Role: "admin", AuthMethod: "password"}),
		}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "login",
		Method:      http.MethodPost,
		Path:        "/api/v1/auth/login",
		Summary:     "Sign in with admin password (Argon2id)",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, in *struct {
		Body struct {
			Password string `json:"password" minLength:"1"`
		}
	}) (*AuthCookieOut, error) {
		ip := clientIPFrom(ctx)
		tok, err := s.Auth.LoginPassword(ctx, ip, in.Body.Password)
		if err != nil {
			_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "admin", Role: "admin", Action: "auth.login", Outcome: "denied", Detail: err.Error()})
			return nil, huma.Error401Unauthorized(err.Error())
		}
		_ = s.Store.AppendAudit(ctx, domain.AuditEntry{Actor: "admin", Role: "admin", Action: "auth.login", Outcome: "ok"})
		return &AuthCookieOut{
			SetCookie: *s.sessionCookie(tok, int(auth.SessionLifetime.Seconds())),
			Body:      s.sessionInfoFor(ctx, auth.Principal{Actor: "admin", Role: "admin", AuthMethod: "password"}),
		}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "logout",
		Method:      http.MethodPost,
		Path:        "/api/v1/auth/logout",
		Summary:     "Sign out and revoke session cookie",
		Tags:        []string{"Auth"},
	}, func(ctx context.Context, in *struct {
		Cookie http.Cookie `cookie:"diskyard_session"`
	}) (*AuthCookieOut, error) {
		_ = s.Auth.RevokeCookie(ctx, in.Cookie.Value)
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
	info := domain.SessionInfo{
		Authenticated: p.Actor != "",
		Actor:         p.Actor,
		Role:          p.Role,
		AuthMethod:    p.AuthMethod,
		SetupRequired: !s.Auth.HasAdminPassword(ctx),
		Mode:          s.Mode,
		Version:       s.Version,
	}
	if cfg.OIDC != nil && cfg.OIDC.Enabled {
		info.OIDCEnabled = true
		info.OIDCName = cfg.OIDC.Name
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
		jobsList, _ := s.Store.ListJobs(ctx)
		stor, _ := s.Host.InspectStorage(ctx)
		out := &OverviewOut{}
		out.Body.Host = hostSt
		out.Body.ShareCount = len(shares)
		out.Body.UserCount = len(users)
		out.Body.JobCount = len(jobsList)
		out.Body.DiskCount = len(stor.Disks)
		out.Body.PoolCount = len(stor.Pools)
		out.Body.Problems = stor.Problems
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
		if len(in.Body.Config.ShareRoots) == 0 {
			return nil, huma.Error400BadRequest("shareRoots cannot be empty")
		}
		for _, r := range in.Body.Config.ShareRoots {
			if err := domain.ValidateAbsPath(r); err != nil {
				return nil, huma.Error400BadRequest("invalid shareRoot: " + err.Error())
			}
		}
		if in.Body.OIDCClientSecret != "" {
			if err := s.Store.PutSecret(ctx, auth.OIDCSecretName, []byte(in.Body.OIDCClientSecret)); err != nil {
				return nil, huma.Error500InternalServerError(err.Error())
			}
		}
		if err := s.Store.SaveConfig(ctx, in.Body.Config); err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		s.audit(ctx, p, "config.update", "system", "ok", "")
		s.Events.Publish("config")
		updated, _ := s.Store.GetConfig(ctx)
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
		if err := in.Body.Validate(); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		list, err := s.Store.ListShares(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		replaced := false
		for i := range list {
			if strings.EqualFold(list[i].Name, in.Body.Name) {
				list[i] = in.Body
				replaced = true
				break
			}
		}
		if !replaced {
			list = append(list, in.Body)
		}
		out := &PreviewOut{}
		out.Body.SMBText = render.Samba(list)
		out.Body.NFSText = render.Exports(list)
		return out, nil
	})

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
		if err := in.Body.Validate(); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		cfg, _ := s.Store.GetConfig(ctx)
		cur, err := s.Store.ListShares(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		for _, sh := range cur {
			if strings.EqualFold(sh.Name, in.Body.Name) {
				return nil, huma.Error409Conflict("share already exists")
			}
		}
		next := append(cur, in.Body)
		res, err := s.Host.ApplyShares(ctx, cfg, next)
		if err != nil {
			s.audit(ctx, p, "share.create", in.Body.Name, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		saved, err := s.Store.UpsertShare(ctx, in.Body, nil)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		warnings := append([]string(nil), res.Warnings...)
		if saved.SMB.Enabled && saved.SMB.TimeMachine {
			warnings = append(warnings, "Time Machine enabled: restart smbd/avahi-daemon so Macs discover this share.")
		}
		s.audit(ctx, p, "share.create", saved.Name, "ok", saved.Path)
		s.Events.Publish("shares")
		out := &ShareOut{}
		out.Body.Share = saved
		out.Body.Warnings = warnings
		return out, nil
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
		in.Body.Name = in.Name
		if err := in.Body.Validate(); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		existing, err := s.Store.GetShare(ctx, in.Name)
		if errors.Is(err, store.ErrNotFound) {
			return nil, huma.Error404NotFound("share not found")
		}
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		// Strict optimistic concurrency: callers MUST supply the current revision
		// AND (if provided) the immutable share ID so an outdated editor from a
		// deleted share can never overwrite a recreated replacement share.
		if in.Body.Revision != existing.Revision || (in.Body.ID != "" && existing.ID != "" && in.Body.ID != existing.ID) {
			return nil, huma.Error409Conflict("share was modified or replaced since you loaded it; reload and retry")
		}
		cfg, _ := s.Store.GetConfig(ctx)
		cur, _ := s.Store.ListShares(ctx)
		for i := range cur {
			if strings.EqualFold(cur[i].Name, in.Name) {
				cur[i] = in.Body
			}
		}
		res, err := s.Host.ApplyShares(ctx, cfg, cur)
		if err != nil {
			s.audit(ctx, p, "share.update", in.Name, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		rev := existing.Revision
		saved, err := s.Store.UpsertShare(ctx, in.Body, &rev)
		if err != nil {
			return nil, huma.Error409Conflict(err.Error())
		}
		warnings := append([]string(nil), res.Warnings...)
		if saved.SMB.Enabled && saved.SMB.TimeMachine && !existing.SMB.TimeMachine {
			warnings = append(warnings, "Time Machine enabled: restart smbd/avahi-daemon so Macs discover this share.")
		}
		s.audit(ctx, p, "share.update", saved.Name, "ok", saved.Path)
		s.Events.Publish("shares")
		out := &ShareOut{}
		out.Body.Share = saved
		out.Body.Warnings = warnings
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteShare",
		Method:      http.MethodDelete,
		Path:        "/api/v1/shares/{name}",
		Summary:     "Remove a share and apply updated SMB/NFS configs",
		Tags:        []string{"Shares"},
	}, func(ctx context.Context, in *struct {
		Name     string `path:"name"`
		Revision int64  `query:"revision"`
		ID       string `query:"id"`
	}) (*struct{ Body domain.ApplyResult }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		cur, _ := s.Store.ListShares(ctx)
		next := make([]domain.Share, 0, len(cur))
		var target *domain.Share
		for i := range cur {
			if strings.EqualFold(cur[i].Name, in.Name) {
				target = &cur[i]
				continue
			}
			next = append(next, cur[i])
		}
		if target == nil {
			return nil, huma.Error404NotFound("share not found")
		}
		var expectedRev *int64
		if in.Revision > 0 {
			r := in.Revision
			expectedRev = &r
			if target.Revision != r {
				return nil, huma.Error409Conflict("share was modified or replaced; reload before deleting")
			}
		}
		if in.ID != "" && target.ID != in.ID {
			return nil, huma.Error409Conflict("share was replaced by a newer share with the same name; reload before deleting")
		}
		cfg, _ := s.Store.GetConfig(ctx)
		res, err := s.Host.ApplyShares(ctx, cfg, next)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Store.DeleteShareChecked(ctx, in.Name, expectedRev, in.ID); err != nil {
			if errors.Is(err, store.ErrStale) {
				return nil, huma.Error409Conflict("share was modified or replaced; reload before deleting")
			}
			return nil, huma.Error500InternalServerError(err.Error())
		}
		_ = s.Jobs.Reload(ctx)
		s.audit(ctx, p, "share.delete", in.Name, "ok", "")
		s.Events.Publish("shares")
		s.Events.Publish("jobs")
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
		cfg, _ := s.Store.GetConfig(ctx)
		shares, _ := s.Store.ListShares(ctx)
		res, err := s.Host.ApplyShares(ctx, cfg, shares)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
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
		links, _ := s.Store.ListUserLinks(ctx)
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
		shares, _ := s.Store.ListShares(ctx)
		for _, sh := range shares {
			if _, used := sh.SMB.Users[in.Name]; used {
				return nil, huma.Error409Conflict("user is still referenced by share " + sh.Name)
			}
		}
		if err := s.Host.DeleteUser(ctx, in.Name); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		_ = s.Store.DeleteUserLink(ctx, in.Name)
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
		cfg, _ := s.Store.GetConfig(ctx)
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
		cfg, _ := s.Store.GetConfig(ctx)
		if err := s.Host.CreateFolder(ctx, cfg.ShareRoots, in.Body.Path, in.Body.Owner, in.Body.Group, in.Body.Mode); err != nil {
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
		cfg, _ := s.Store.GetConfig(ctx)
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
		Summary:     "Update owner, group, mode, and POSIX ACLs (O_NOFOLLOW)",
		Tags:        []string{"Folders"},
	}, func(ctx context.Context, in *struct{ Body domain.SetFolderPermsRequest }) (*struct{ Body map[string]bool }, error) {
		p, err := requireScope(ctx, "shares:write")
		if err != nil {
			return nil, err
		}
		cfg, _ := s.Store.GetConfig(ctx)
		if err := s.Host.SetFolderPerms(ctx, cfg.ShareRoots, in.Body); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "folder.perms", in.Body.Path, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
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
		plan, err := s.Host.PlanStorageOp(ctx, in.Body)
		if err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		return &struct{ Body domain.StoragePlan }{Body: plan}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "executeStoragePlan",
		Method:      http.MethodPost,
		Path:        "/api/v1/storage/execute",
		Summary:     "Execute a previously generated storage plan after typed confirmation",
		Tags:        []string{"Storage"},
	}, func(ctx context.Context, in *struct{ Body domain.ExecutePlanRequest }) (*struct {
		Body struct {
			OK  bool   `json:"ok"`
			Log string `json:"log"`
		}
	}, error) {
		p, err := requireScope(ctx, "storage:write")
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := s.Host.ExecuteStoragePlan(ctx, in.Body, &buf); err != nil {
			s.audit(ctx, p, "storage.execute", in.Body.PlanID, "error", err.Error())
			return nil, huma.Error400BadRequest(err.Error())
		}
		s.audit(ctx, p, "storage.execute", in.Body.PlanID, "ok", in.Body.ConfirmPhrase)
		s.Events.Publish("storage")
		out := &struct {
			Body struct {
				OK  bool   `json:"ok"`
				Log string `json:"log"`
			}
		}{}
		out.Body.OK = true
		out.Body.Log = buf.String()
		return out, nil
	})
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
		if _, err := requireScope(ctx, "read"); err != nil {
			return nil, err
		}
		jlist, err := s.Store.ListJobs(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError(err.Error())
		}
		runs, _ := s.Store.ListJobRuns(ctx, "", 30)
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
		}
	}) (*struct{ Body domain.Job }, error) {
		p, err := requireScope(ctx, "jobs:run")
		if err != nil {
			return nil, err
		}
		idBytes := make([]byte, 8)
		_, _ = rand.Read(idBytes)
		jobID := hex.EncodeToString(idBytes)
		specBytes := in.Body.Spec
		if in.Body.Secret != "" {
			secretKey := "job:" + jobID + ":secret"
			if err := s.Store.PutSecret(ctx, secretKey, []byte(in.Body.Secret)); err != nil {
				return nil, huma.Error500InternalServerError(err.Error())
			}
			var m map[string]any
			if json.Unmarshal(specBytes, &m) == nil && m != nil {
				m["secretName"] = secretKey
				if repo, ok := m["repo"].(string); ok && repo != "" {
					// Also index by repository so GET /api/v1/backups/snapshots and POST /api/v1/backups/restore find the password.
					_ = s.Store.PutSecret(ctx, "restic:"+repo, []byte(in.Body.Secret))
				}
				if b, err := json.Marshal(m); err == nil {
					specBytes = b
				}
			}
		}
		j := domain.Job{
			ID:       jobID,
			Name:     strings.TrimSpace(in.Body.Name),
			Kind:     in.Body.Kind,
			Schedule: strings.TrimSpace(in.Body.Schedule),
			Enabled:  in.Body.Enabled,
			Spec:     specBytes,
		}
		if j.Name == "" {
			return nil, huma.Error400BadRequest("job name required")
		}
		if err := s.Jobs.ValidateJob(j); err != nil {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if err := s.Store.UpsertJob(ctx, j); err != nil {
			return nil, huma.Error409Conflict(err.Error())
		}
		_ = s.Jobs.Reload(ctx)
		s.audit(ctx, p, "job.create", j.Name, "ok", j.Kind)
		s.Events.Publish("jobs")
		saved, _ := s.Store.GetJob(ctx, j.ID)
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
		_ = s.Jobs.Cancel(in.ID)
		if err := s.Store.DeleteJob(ctx, in.ID); err != nil {
			return nil, huma.Error404NotFound("job not found")
		}
		_ = s.Jobs.Reload(ctx)
		s.audit(ctx, p, "job.delete", in.ID, "ok", "")
		s.Events.Publish("jobs")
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
		text, err := s.Store.GetJobRunLog(ctx, in.RunID)
		if err != nil {
			return nil, huma.Error404NotFound("run not found")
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
		if err := s.Store.DeleteAPIKey(ctx, in.ID); err != nil {
			return nil, huma.Error404NotFound("key not found")
		}
		s.audit(ctx, p, "key.delete", in.ID, "ok", "")
		return &struct{ Body map[string]bool }{Body: map[string]bool{"ok": true}}, nil
	})
}
