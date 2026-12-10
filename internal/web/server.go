// Package web serves the JSON API described in DESIGN.md and the embedded UI.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/model"
)

//go:embed static
var staticFiles embed.FS

const (
	cookieName      = "diskyard_session"
	sessionLifetime = 12 * time.Hour
	maxBody         = 64 << 10
	maxFailures     = 5
	failureWindow   = time.Minute
	lockout         = time.Minute
	// maxDemoSessions caps live sessions in demo mode, where anyone may
	// sign in; the oldest is dropped to make room.
	maxDemoSessions = 500
)

const csp = "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

type Server struct {
	App           *app.App
	PasswordHash  string
	SecureCookies bool
	// TLS is set when diskyard serves HTTPS itself (tls_cert and tls_key):
	// cookies are then Secure whatever SecureCookies says, and every
	// answer carries Strict-Transport-Security.
	TLS     bool
	Version string
	Log     *log.Logger
	// Now is replaceable so tests can move the clock.
	Now func() time.Time
	// OIDC, when set, offers single sign-on.
	OIDC *OIDC
	// DevIDP, when set, is served under /dev-idp/. Only "serve --dev" sets it.
	DevIDP http.Handler
	// Demo makes this a public demonstration: anyone may sign in without a
	// password, there is no single sign-on, and the session reports demo
	// mode. Only "diskyard demo" sets it.
	Demo bool
	// DemoResetMinutes is how often the demo goes back to its sample data,
	// 0 for never; shown to visitors.
	DemoResetMinutes int
	// TrustedProxies are the reverse proxies whose X-Forwarded-For header
	// is believed (config trusted_proxies; see clientAddr).
	TrustedProxies []netip.Prefix
	// PublicURL is the address diskyard is reached at from outside, without
	// a trailing slash (config public_url, or derived from the single
	// sign-on redirect URL, or in dev mode from the listen address). OAuth
	// for MCP clients is offered only when it is set, and never in a demo.
	PublicURL string
	// MetadataClient, when set, replaces the fenced HTTP client that reads
	// client metadata documents (tests).
	MetadataClient *http.Client

	mu sync.Mutex
	// Keyed by the SHA-256 of the token, so the map lookup does not compare
	// secret bytes and a heap dump does not hold usable tokens.
	sessions map[[32]byte]session

	// loginMu serialises password checks: each costs a 600,000-round
	// PBKDF2, and parallel guesses must not outrun the failure count.
	loginMu sync.Mutex
	// loginThrottle counts wrong passwords; keyThrottle counts bearer keys
	// that match no key. They are apart so a script with a revoked key
	// cannot lock the admin out of the password, nor the reverse.
	loginThrottle throttle
	keyThrottle   throttle

	// Refusals that are not sign-in failures (a viewer asking for a
	// change, a failed single sign-on callback) are not throttled, but the
	// audit lines they make are bounded: requestRefusals per actor,
	// oidcUnauthorized and oidcForbidden for the callback's two outcomes.
	requestRefusals  refusalLogs
	oidcUnauthorized refusalLog
	oidcForbidden    refusalLog

	// streams are the open live update streams (GET /api/events);
	// heartbeat replaces streamHeartbeat in tests.
	streams   streams
	heartbeat time.Duration

	// oauth holds the OAuth requests waiting for a person, the codes not
	// yet redeemed, and the limits on registration and token requests.
	oauth oauthState
	// beforeGrant, when set (tests), runs as a code is turned into a grant,
	// so a test can redeem the code again at that moment.
	beforeGrant func()
}

// refusalLog bounds the audit lines one kind of refusal makes, without
// refusing anything itself: the first refusalsLogged in a refusalWindow are
// one line each, later ones are only counted, and the count is written as
// one summary line with the first refusal of a later window. So while they
// continue there are at most refusalsLogged+1 lines a window, and a count
// still pending when they stop is written with the next one.
type refusalLog struct {
	mu      sync.Mutex
	start   time.Time
	logged  int
	pending int
}

const (
	refusalsLogged = 5
	refusalWindow  = time.Minute
)

// note is called for each refusal. one says to record this refusal on its
// own line; summary is a count of earlier refusals to sum up first (0 for
// none).
func (l *refusalLog) note(now time.Time) (one bool, summary int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.start.IsZero() || now.Sub(l.start) >= refusalWindow || now.Before(l.start) {
		summary = l.pending
		l.start, l.logged, l.pending = now, 0, 0
	}
	if l.logged < refusalsLogged {
		l.logged++
		return true, summary
	}
	l.pending++
	return false, summary
}

// refusalLogs keeps one refusalLog per key, so one misbehaving script does
// not hide another caller's refusals. Only signed-in callers reach it, so
// the keys are the accounts and API keys there are; idle entries are
// dropped once there are many.
type refusalLogs struct {
	mu sync.Mutex
	m  map[string]*refusalLog
}

func (r *refusalLogs) note(key string, now time.Time) (one bool, summary int) {
	r.mu.Lock()
	l := r.m[key]
	if l == nil {
		if r.m == nil {
			r.m = map[string]*refusalLog{}
		}
		if len(r.m) >= 256 {
			for k, old := range r.m {
				old.mu.Lock()
				idle := old.pending == 0 && now.Sub(old.start) >= refusalWindow
				old.mu.Unlock()
				if idle {
					delete(r.m, k)
				}
			}
		}
		l = &refusalLog{}
		r.m[key] = l
	}
	r.mu.Unlock()
	return l.note(now)
}

// throttle is the failure count behind the sign-in lockout: maxFailures in
// failureWindow locks for lockout. Refused attempts while locked are logged
// as the first one, then at most one summary per throttleSummaryEvery.
type throttle struct {
	mu          sync.Mutex
	failures    []time.Time
	lockedUntil time.Time
	// pending counts refusals not yet logged; summarised is when the last
	// line about refusals was written (zero: the next refusal is the first).
	pending    int
	summarised time.Time
}

// allow is asked before an attempt. While locked it returns ok false, the
// seconds to wait, and what to log: first for the first refusal of a
// lockout, summary for a number of refusals to sum up now (0 for none).
// When it lets the attempt through, summary is any count still pending.
func (t *throttle) allow(now time.Time) (ok bool, wait int, first bool, summary int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Before(t.lockedUntil) {
		wait = int(t.lockedUntil.Sub(now).Seconds()) + 1
		if t.summarised.IsZero() {
			t.summarised = now
			return false, wait, true, 0
		}
		t.pending++
		if now.Sub(t.summarised) >= throttleSummaryEvery {
			summary = t.take(now)
		}
		return false, wait, false, summary
	}
	return true, 0, false, t.take(now)
}

// take returns the pending count and starts a new one. Called with mu held.
func (t *throttle) take(now time.Time) int {
	n := t.pending
	if n > 0 {
		t.pending, t.summarised = 0, now
	}
	return n
}

// locked reports whether the throttle holds now.
func (t *throttle) locked(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return now.Before(t.lockedUntil)
}

// fail counts a failed attempt, locking once there are too many.
func (t *throttle) fail(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	recent := t.failures[:0]
	for _, f := range t.failures {
		if now.Sub(f) < failureWindow {
			recent = append(recent, f)
		}
	}
	t.failures = append(recent, now)
	if len(t.failures) >= maxFailures {
		t.lockedUntil = now.Add(lockout)
		t.failures = nil
		t.summarised = time.Time{} // the next refusal is logged at once
	}
}

// succeed forgets the failures.
func (t *throttle) succeed() {
	t.mu.Lock()
	t.failures = nil
	t.mu.Unlock()
}

// throttleSummaryEvery is how often refused sign-ins are summed up in the
// audit log while the throttle holds.
const throttleSummaryEvery = time.Minute

func New(a *app.App, passwordHash string, secureCookies bool, version string, logger *log.Logger) *Server {
	return &Server{
		App: a, PasswordHash: passwordHash, SecureCookies: secureCookies,
		Version: version, Log: logger, Now: time.Now,
		sessions: map[[32]byte]session{},
	}
}

// HTTPServer wraps the handler with timeouts. The write timeout is long
// because a change can run testparm, exportfs and smbcontrol in turn, each
// allowed 30 seconds by the runner.
func (s *Server) HTTPServer(addr string) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          s.Log,
	}
	// Event streams never finish by themselves; Shutdown must end them.
	srv.RegisterOnShutdown(s.streams.stopAll)
	return srv
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session", s.handleSession)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	// Signing in through the provider happens before there is a session.
	// A demo has no single sign-on, so the routes do not exist there.
	if !s.Demo {
		mux.HandleFunc("GET /api/oidc/login", s.handleOIDCLogin)
		mux.HandleFunc("GET /api/oidc/callback", s.handleOIDCCallback)
	}
	if s.DevIDP != nil {
		mux.Handle("/dev-idp/", s.DevIDP)
	}
	for pattern, h := range s.routes() {
		mux.Handle(pattern, s.requireSession(pattern, h))
	}
	// MCP over HTTP authenticates on its own: a bearer key or an OAuth
	// access token, never a cookie.
	mux.HandleFunc("/mcp", s.handleMCP)
	// OAuth discovery, registration, authorization and tokens exist only
	// while diskyard knows its public address.
	if s.oauthOn() {
		s.oauthHandlers(mux)
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	// Registered for every method because "GET /" would conflict with the
	// "/api/" catch-all above; the method is checked here instead.
	files := http.FileServerFS(static)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// With OAuth off its routes do not exist, whatever the method.
		if strings.HasPrefix(r.URL.Path, "/oauth/") || strings.HasPrefix(r.URL.Path, "/.well-known/") {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/sw.js" {
			// The browser must revalidate the service worker every time, so
			// the worker from a new binary takes over at once.
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})

	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Log.Printf("refused cross-origin %s %q", r.Method, r.URL.Path)
		writeError(w, http.StatusForbidden, "forbidden", "Cross-origin requests are refused.")
	}))
	withCOP := cop.Handler(mux)
	return securityHeaders(s.TLS, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The cross-origin check exists for the session cookie, which a
		// browser attaches by itself. A bearer key is sent only by a client
		// that holds it, and a page on another site cannot add the header
		// without a CORS preflight, which diskyard never grants. A bearer
		// header that matches no key is refused without looking at the
		// cookie, so skipping the check cannot let a cookie through.
		if _, ok := bearerToken(r); ok && (isAPIPath(r.URL.Path) || r.URL.Path == "/mcp" || r.URL.Path == "/metrics") {
			mux.ServeHTTP(w, r)
			return
		}
		// Registration and the token endpoint use no cookie and are meant to
		// be called from other origins (a browser-based client), so the
		// check, which exists for the cookie, does not apply.
		if r.URL.Path == "/oauth/register" || r.URL.Path == "/oauth/token" {
			mux.ServeHTTP(w, r)
			return
		}
		withCOP.ServeHTTP(w, r)
	}))
}

func isAPIPath(p string) bool { return p == "/api" || strings.HasPrefix(p, "/api/") }

// routes are the routes that need a session or a key, by ServeMux pattern:
// every /api route but session and login, and /metrics (top-level, where
// Prometheus looks). requireSession decides from the pattern what a viewer
// or a monitor key may call.
func (s *Server) routes() map[string]http.HandlerFunc {
	r := s.baseRoutes()
	for p, h := range s.settingsRoutes() {
		r[p] = h
	}
	for p, h := range s.backupRoutes() {
		r[p] = h
	}
	for p, h := range s.remoteRoutes() {
		r[p] = h
	}
	for p, h := range s.mirrorRoutes() {
		r[p] = h
	}
	for p, h := range s.replicationRoutes() {
		r[p] = h
	}
	return r
}

func (s *Server) baseRoutes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"POST /api/logout":                           s.handleLogout,
		"GET /api/state":                             s.handleState,
		"POST /api/shares":                           s.handleCreateShare,
		"PUT /api/shares/{name}":                     s.handleUpdateShare,
		"DELETE /api/shares/{name}":                  s.handleDeleteShare,
		"POST /api/apply":                            s.handleApply,
		"POST /api/preview":                          s.handlePreview,
		"POST /api/users":                            s.handleAddUser,
		"PUT /api/users/{name}/password":             s.handleSetPassword,
		"DELETE /api/users/{name}":                   s.handleDeleteUser,
		"PUT /api/users/{name}/person":               s.handleLinkPerson,
		"DELETE /api/users/{name}/person":            s.handleUnlinkPerson,
		"GET /api/me/share-account":                  s.handleMyAccount,
		"PUT /api/me/share-account/password":         s.handleMyPassword,
		"GET /api/audit":                             s.handleAudit,
		"GET /api/storage":                           s.handleStorage,
		"GET /api/storage/guide":                     s.handleStorageGuide,
		"POST /api/storage/pools/{name}/{operation}": s.handlePoolStart,
		"POST /api/storage/pools/{name}/stop":        s.handlePoolStop,
		"GET /api/storage/pools/{name}/history":      s.handlePoolHistory,
		"GET /api/storage/pools/{name}/log":          s.handlePoolLog,
		"GET /api/backups":                           s.handleBackups,
		"POST /api/backups/check":                    s.handleBackupsCheck,
		"POST /api/backups/{name}/run":               s.handleJobRun,
		"POST /api/backups/{name}/verify":            s.handleJobVerify,
		"GET /api/backups/{name}/log":                s.handleJobLog,
		"GET /api/backups/{name}/history":            s.handleJobHistory,
		"GET /api/clients":                           s.handleClients,
		"GET /api/history":                           s.handleHistory,
		"GET /api/alerts":                            s.handleAlerts,
		"POST /api/alerts/test":                      s.handleAlertsTest,
		"GET /api/folders":                           s.handleFolders,
		"POST /api/folders":                          s.handleCreateFolder,
		"PUT /api/folders":                           s.handleSetFolder,
		// Folder permissions (perms.go).
		"GET /api/folders/permissions":                   s.handleFolderPerms,
		"POST /api/folders/permissions/preview":          s.handlePreviewFolderPerms,
		"PUT /api/folders/permissions":                   s.handleSetFolderPerms,
		"GET /api/folders/permissions/run":               s.handlePermRun,
		"POST /api/folders/permissions/run/stop":         s.handleStopPermRun,
		"GET /api/health":                                s.handleHealth,
		"GET /metrics":                                   s.handleMetrics,
		"GET /api/keys":                                  s.handleKeys,
		"POST /api/keys":                                 s.handleCreateKey,
		"DELETE /api/keys/{id}":                          s.handleRevokeKey,
		"GET /api/events":                                s.handleEvents,
		"GET /api/push":                                  s.handlePush,
		"POST /api/push/subscriptions":                   s.handlePushSubscribe,
		"DELETE /api/push/subscriptions/{id}":            s.handlePushUnsubscribe,
		"POST /api/push/test":                            s.handlePushTest,
		"GET /api/smb/options":                           s.handleSMBOptions,
		"GET /api/smb/timemachine":                       s.handleTimeMachine,
		"GET /api/import":                                s.handleImportPreview,
		"POST /api/import":                               s.handleImport,
		"GET /api/shares/{name}/clients":                 s.handleShareClients,
		"GET /api/shares/{name}/audit":                   s.handleShareAudit,
		"POST /api/services/{service}/start":             s.handleServiceStart,
		"GET /api/schedule/preview":                      s.handleSchedulePreview,
		"POST /api/backups/{name}/test-ssh":              s.handleTestSSH,
		"GET /api/volumes":                               s.handleVolumes,
		"GET /api/folders/options":                       s.handleFolderOptions,
		"GET /api/shares/{name}/volume":                  s.handleShareVolume,
		"PUT /api/shares/{name}/limit":                   s.handleShareLimit,
		"GET /api/shares/{name}/snapshots":               s.handleSnapshots,
		"POST /api/shares/{name}/snapshots":              s.handleCreateSnapshot,
		"DELETE /api/shares/{name}/snapshots/{snapshot}": s.handleDeleteSnapshot,
		"GET /api/shares/{name}/snapshots/history":       s.handleSnapshotHistory,
		"GET /api/shares/{name}/snapshots/log":           s.handleSnapshotLog,
		"GET /api/oauth/requests/{id}":                   s.handleAuthRequest,
		"POST /api/oauth/requests/{id}/approve":          s.handleAuthApprove,
		"POST /api/oauth/requests/{id}/deny":             s.handleAuthDeny,
		"GET /api/oauth/grants":                          s.handleGrants,
		"DELETE /api/oauth/grants/{id}":                  s.handleRevokeGrant,

		// Restoring from a snapshot (restore.go).
		"GET /api/shares/{name}/snapshots/{snapshot}/files":    s.handleSnapshotFiles,
		"POST /api/shares/{name}/snapshots/{snapshot}/restore": s.handleRestore,
		"GET /api/shares/{name}/restore":                       s.handleLatestRestore,

		// Getting files back from a backup (backuprestore.go).
		"GET /api/backups/{name}/snapshots":                  s.handleBackupSnapshots,
		"GET /api/backups/{name}/snapshots/{snapshot}/files": s.handleBackupFiles,
		"GET /api/backups/{name}/restore":                    s.handleLatestBackupRestore,
		"POST /api/backups/{name}/restore":                   s.handleBackupRestore,
		"POST /api/backups/{name}/restore/stop":              s.handleStopBackupRestore,

		// Anything else under /api, including a known path with the wrong
		// method, still needs a session before it learns it does not exist.
		"/api/": func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusNotFound, app.CodeNotFound, "No such API endpoint.")
		},
	}
}

// Roles. The admin password always gives admin; single sign-on gives admin,
// viewer or member by its allow lists; demo visitors are admin of the pretend
// server. Monitor is for API keys only: it may read monitorRoutes and nothing
// else.
const (
	RoleAdmin   = "admin"
	RoleViewer  = "viewer"
	RoleMember  = "member"
	RoleMonitor = "monitor"
)

// memberRoutes are the routes a member may call besides the session read,
// which needs no role: a member manages the share account that is their own
// and sees nothing else of the server. requireSession refuses every other
// route, so a route added later is closed to members unless listed here.
var memberRoutes = map[string]bool{
	"POST /api/logout":                   true,
	"GET /api/me/share-account":          true,
	"PUT /api/me/share-account/password": true,
}

// monitorRoutes are the only routes a monitor key may call (with GET or
// HEAD): the overall health and the Prometheus metrics. Every role may.
var monitorRoutes = map[string]bool{
	"GET /api/health": true,
	"GET /metrics":    true,
}

// viewerPOSTs are the only routes other than GET a viewer may call: they
// change nothing on the host. Every other method and route is refused to
// viewers, so a route added later is admin-only unless it is listed here.
// The two push subscription routes let a viewer turn notifications on and
// off for their own browser; the app limits removal to their own.
var viewerPOSTs = map[string]bool{
	"POST /api/preview":                   true,
	"POST /api/logout":                    true,
	"POST /api/backups/check":             true,
	"POST /api/backups/{name}/check":      true,
	"POST /api/push/subscriptions":        true,
	"DELETE /api/push/subscriptions/{id}": true,
	// A person's own share password: it changes only their own account, so a
	// viewer may set it too.
	"PUT /api/me/share-account/password": true,
	// Approving or refusing an app for oneself, never above one's own role,
	// and revoking an app one approved (the app layer limits a viewer to
	// their own) change no share or host.
	"POST /api/oauth/requests/{id}/approve": true,
	"POST /api/oauth/requests/{id}/deny":    true,
	"DELETE /api/oauth/grants/{id}":         true,
}

// viewerMay reports whether a viewer may call the route registered as
// pattern with method (the method of the request: the "/api/" catch-all has
// none in its pattern).
func viewerMay(pattern, method string) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return true
	}
	return viewerPOSTs[pattern]
}

// adminGETs are reads that show what viewers never see elsewhere: the
// hand-written shares an import would take (their settings and file
// lines) and a share's audit log (file paths). Only an admin may call them.
var adminGETs = map[string]bool{
	"GET /api/import":              true,
	"GET /api/shares/{name}/audit": true,
	// Where alerts go in detail (mail server, user name, chat); viewers
	// see names and kinds in GET /api/alerts.
	"GET /api/settings/alerts": true,
	// A snapshot's files and the latest restore name the share's files;
	// a viewer sees folder names only (GET /api/folders).
	"GET /api/shares/{name}/snapshots/{snapshot}/files": true,
	"GET /api/shares/{name}/restore":                    true,
	// A backup's snapshots, files and latest restore name backed-up files.
	"GET /api/backups/{name}/snapshots":                  true,
	"GET /api/backups/{name}/snapshots/{snapshot}/files": true,
	"GET /api/backups/{name}/restore":                    true,
	// Backups set on the page in detail (folders, which secrets are set).
	"GET /api/settings/backups": true,
	// Cloud mirrors and remotes set on the page (which keys are set).
	"GET /api/settings/mirrors": true,
	// A mirror's log names the folder's files.
	"GET /api/mirrors/{name}/log": true,
}

// keyRoutes manage API keys. They need an interactive admin session: never a
// viewer, and never a key, so a key cannot mint or revoke keys.
var keyRoutes = map[string]bool{
	"GET /api/keys":         true,
	"POST /api/keys":        true,
	"DELETE /api/keys/{id}": true,
}

// oauthRoutes approve apps and list and revoke their grants. They need a
// person signed in to the web UI: never a key and never an app's token, so
// an app cannot approve another or keep itself alive past a revocation.
var oauthRoutes = map[string]bool{
	"GET /api/oauth/requests/{id}":          true,
	"POST /api/oauth/requests/{id}/approve": true,
	"POST /api/oauth/requests/{id}/deny":    true,
	"GET /api/oauth/grants":                 true,
	"DELETE /api/oauth/grants/{id}":         true,
}

// hstsValue keeps browsers on HTTPS for a year once they have seen it. No
// includeSubDomains: other names under the same domain are not diskyard's
// to decide.
const hstsValue = "max-age=31536000"

func securityHeaders(hsts bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if hsts {
			h.Set("Strict-Transport-Security", hstsValue)
		}
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		if isAPIPath(r.URL.Path) || r.URL.Path == "/mcp" || r.URL.Path == "/metrics" || strings.HasPrefix(r.URL.Path, "/oauth/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// --- responses ---

type errorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	// Detail is an optional machine-readable hint, such as
	// {"missingFolder": "/mnt/new"}.
	Detail any `json:"detail,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// The status is already sent; a failed write means the client went away
	// and there is nobody left to tell.
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody{Error: msg, Code: code})
}

var statusOf = map[string]int{
	app.CodeInvalid:  http.StatusUnprocessableEntity,
	app.CodeStale:    http.StatusConflict,
	app.CodeInUse:    http.StatusConflict,
	app.CodeNotFound: http.StatusNotFound,
	app.CodeInternal: http.StatusInternalServerError,
	app.CodeBusy:     http.StatusConflict,
	app.CodeRunning:  http.StatusConflict,
	// systemd would not start (or stop) a backup job's or a pool
	// operation's unit: the operator fixes it on the host (installs the
	// unit), so it is not a 500.
	app.CodeStartFailed: http.StatusServiceUnavailable,
}

// fail writes err as an API error. Only app.Error messages are shown; anything
// else is unexpected, so the client gets a fixed sentence and the log the rest.
func (s *Server) fail(w http.ResponseWriter, err error) {
	var ae *app.Error
	if errors.As(err, &ae) {
		if st, ok := statusOf[ae.Code]; ok {
			writeJSON(w, st, errorBody{Error: ae.Msg, Code: ae.Code, Detail: ae.Detail})
			return
		}
	}
	s.Log.Printf("unexpected error: %q", err.Error())
	writeError(w, http.StatusInternalServerError, app.CodeInternal, "Something went wrong on the host; the details are in the server log.")
}

// logResult writes the one line per mutation. Names come from the client, so
// they are quoted to keep the log one line per event. Only host failures carry
// their message: a JSON decode error can quote part of the body, which may be
// a password.
func (s *Server) logResult(action, target string, err error) {
	if err == nil {
		s.Log.Printf("%s %q: ok", action, target)
		return
	}
	var ae *app.Error
	if errors.As(err, &ae) && ae.Code == app.CodeStartFailed {
		// The sentence is built by diskyard from systemctl's answer, never
		// from the request, and says what to fix.
		s.Log.Printf("%s %q: %s: %s", action, target, ae.Code, ae.Msg)
		return
	}
	if errors.As(err, &ae) && ae.Code != app.CodeInternal {
		s.Log.Printf("%s %q: %s", action, target, ae.Code)
		return
	}
	s.Log.Printf("%s %q: internal: %q", action, target, err.Error())
}

// decode reads a JSON body: at most maxBody bytes, no unknown fields, and
// nothing after the value.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, terr := dec.Token(); terr != io.EOF {
			err = errors.New("unexpected data after the JSON value")
		}
	}
	if err == nil {
		return nil
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return &app.Error{Code: app.CodeInvalid, Msg: "The request body is larger than 64 KiB."}
	}
	// Shown to the client that sent the body, never logged (see logResult).
	return &app.Error{Code: app.CodeInvalid, Msg: "The request body is not valid: " + err.Error()}
}

func needRevision(rev *int) error {
	if rev == nil {
		return &app.Error{Code: app.CodeInvalid, Msg: "revision is required."}
	}
	return nil
}

// --- sessions ---

// session is one signed-in browser: when it expires and who it belongs to,
// for the audit log.
type session struct {
	exp   time.Time
	actor string
	// role is RoleAdmin, RoleViewer or RoleMember, fixed at sign-in, so a
	// change of the allow lists takes effect at the next sign-in.
	role string
	// person is who the single sign-on provider signed in, so the routes
	// under /api/me/ can find the share account that is theirs. It is nil for
	// the admin password, in demo mode, and for any key or app token.
	person *app.Person
}

func tokenKey(token string) [32]byte { return sha256.Sum256([]byte(token)) }

// newSession starts a session for actor: "admin" for the password, or
// "visitor" in demo mode. A session from the provider is made by
// newPersonSession, which also says who signed in.
func (s *Server) newSession(actor, role string) (string, error) {
	return s.newPersonSession(actor, role, nil)
}

// newPersonSession starts the session of someone the provider signed in, and
// remembers who: their issuer, subject, email and username as the token sent
// them.
func (s *Server) newPersonSession(actor, role string, p *app.Person) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	now := s.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, sess := range s.sessions {
		if !now.Before(sess.exp) {
			delete(s.sessions, k)
		}
	}
	if s.Demo {
		// Every session has the same lifetime, so the one that expires
		// first is the oldest.
		for len(s.sessions) >= maxDemoSessions {
			var oldest [32]byte
			var first time.Time
			for k, sess := range s.sessions {
				if first.IsZero() || sess.exp.Before(first) {
					oldest, first = k, sess.exp
				}
			}
			delete(s.sessions, oldest)
		}
	}
	s.sessions[tokenKey(token)] = session{exp: now.Add(sessionLifetime), actor: actor, role: role, person: p}
	return token, nil
}

func (s *Server) validSession(r *http.Request) bool {
	_, ok := s.sessionOf(r)
	return ok
}

// sessionOf returns the request's session.
func (s *Server) sessionOf(r *http.Request) (session, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return session{}, false
	}
	k := tokenKey(c.Value)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[k]
	if ok && !s.Now().Before(sess.exp) {
		delete(s.sessions, k)
		return session{}, false
	}
	return sess, ok
}

// actorContext carries who is acting into the app layer, which writes the
// audit log.
func actorContext(r *http.Request, actor string) context.Context {
	return app.WithActor(r.Context(), app.Actor{Name: actor, Via: "web"})
}

// requireSession is the one place sessions, keys and roles are enforced on
// /api: no session or key is 401 (a bearer header that matches no key is 401
// too, and the cookie is then not looked at); a viewer calling anything but
// what viewerMay allows is 403; the key routes are 403 to anything but an
// admin session. Refusals of a signed-in caller are in the audit log.
// Anything that is not a known role is refused as a viewer would be.
func (s *Server) requireSession(pattern string, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if monitorRoutes[pattern] {
			// Monitors (Prometheus, Gatus) read the challenge to know to
			// send a bearer key.
			if _, hasKey := bearerToken(r); !hasKey && !s.validSession(r) {
				s.challenge(w, "api", "", "")
			}
		}
		p, ok := s.principalOf(w, r, "api")
		if !ok {
			return
		}
		ctx := context.WithValue(app.WithActor(r.Context(), app.Actor{Name: p.actor, Via: p.via}), principalKey{}, p)
		refuse := func(who, msg string) {
			s.Log.Printf("%s %q by %s: forbidden", r.Method, r.URL.Path, who)
			one, summary := s.requestRefusals.note(p.via+" "+p.actor, s.Now())
			if summary > 0 {
				s.App.RecordSession(ctx, "request", fmt.Sprintf("%d requests", summary), "forbidden")
			}
			if one {
				s.App.RecordSession(ctx, "request", r.Method+" "+r.URL.Path, "forbidden")
			}
			writeError(w, http.StatusForbidden, "forbidden", msg)
		}
		reading := r.Method == http.MethodGet || r.Method == http.MethodHead
		switch {
		case p.role == RoleMember && !memberRoutes[pattern]:
			refuse("a member", "This account can only manage its own share password.")
			return
		case p.role != RoleAdmin && p.role != RoleViewer && p.role != RoleMember && !(monitorRoutes[pattern] && reading):
			// A monitor key, or any role not known here: default deny.
			refuse("a monitor key", "This key is a monitor key: it can read only /api/health and /metrics.")
			return
		case p.role != RoleAdmin && adminGETs[pattern]:
			refuse("a viewer", "Only an admin can see this.")
			return
		case p.role != RoleAdmin && !viewerMay(pattern, r.Method):
			switch {
			case p.oauth:
				refuse("a viewer app", "This app was approved as a viewer: it can look but not change anything.")
			case p.key:
				refuse("a viewer key", "This key can look but not change anything.")
			default:
				refuse("a viewer", "This account can look but not change anything.")
			}
			return
		case keyRoutes[pattern] && p.oauth:
			refuse("an app's token", "API keys cannot be managed with an app's token; sign in to the web UI as an admin.")
			return
		case keyRoutes[pattern] && p.key:
			refuse("an API key", "API keys cannot be managed with an API key; sign in to the web UI as an admin.")
			return
		case alertSettingsRoutes[pattern] && p.oauth && !reading:
			refuse("an app's token", "Where alerts go is set by an admin signed in to the web UI or with an admin API key, not with an app's token.")
			return
		case backupSettingsRoutes[pattern] && p.oauth && !reading:
			refuse("an app's token", "Backups are set by an admin signed in to the web UI or with an admin API key, not with an app's token.")
			return
		case remoteChangeRoutes[pattern] && p.oauth:
			refuse("an app's token", "Folders from other servers are set by an admin signed in to the web UI or with an admin API key, not with an app's token.")
			return
		case mirrorSettingsRoutes[pattern] && p.oauth && !reading:
			refuse("an app's token", "Cloud mirrors and their storage keys are set by an admin signed in to the web UI or with an admin API key, not with an app's token.")
			return
		case replicationSettingsRoutes[pattern] && p.oauth:
			refuse("an app's token", "Replications and trusted servers are set by an admin signed in to the web UI or with an admin API key, not with an app's token.")
			return
		case oauthRoutes[pattern] && p.key:
			refuse("a key or token", "Apps are approved and revoked by a person signed in to the web UI, not with an API key or an app's token.")
			return
		case keyRoutes[pattern] && p.role != RoleAdmin:
			refuse("a viewer", "Only an admin can see and manage API keys.")
			return
		}
		next(w, r.WithContext(ctx))
	})
}

func (s *Server) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.secureCookies(),
		SameSite: http.SameSiteStrictMode,
	})
}

// secureCookies says whether cookies are HTTPS-only: always when diskyard
// serves HTTPS itself, otherwise as the config's secure_cookies says (on
// behind a TLS reverse proxy, off only for plain HTTP on loopback).
func (s *Server) secureCookies() bool { return s.SecureCookies || s.TLS }

// --- handlers ---

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	// A key-authenticated request is signed in with the key's role; a bearer
	// header that matches no key is refused, as on every /api route.
	authenticated, role, person := s.sessionState(r)
	if _, ok := bearerToken(r); ok {
		p, ok := s.keyPrincipal(w, r, "api")
		if !ok {
			return
		}
		authenticated, role, person = true, p.role, false
	}
	if s.Demo {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":    authenticated,
			"role":             role,
			"person":           person,
			"setupNeeded":      false,
			"version":          s.Version,
			"methods":          map[string]any{"password": false, "oidc": false, "oidcName": ""},
			"demo":             true,
			"demoResetMinutes": s.DemoResetMinutes,
			"features":         s.features(),
		})
		return
	}
	methods := map[string]any{"password": s.passwordEnabled(), "oidc": s.oidcEnabled(), "oidcName": ""}
	if s.oidcEnabled() {
		methods["oidcName"] = s.OIDC.Name
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": authenticated,
		"role":          role,
		"person":        person,
		"setupNeeded":   !s.passwordEnabled() && !s.oidcEnabled(),
		"version":       s.Version,
		"methods":       methods,
		"features":      s.features(),
	})
}

// sessionState is what GET /api/session says about the caller: whether they
// are signed in, with what role, and whether they are a person the provider
// signed in (a key or an app token never is).
func (s *Server) sessionState(r *http.Request) (authenticated bool, role string, person bool) {
	sess, ok := s.sessionOf(r)
	if !ok {
		return false, "", false
	}
	return true, sess.role, sess.person != nil
}

// features tells the UI which pages to show.
func (s *Server) features() map[string]bool {
	return map[string]bool{"storage": true, "backups": s.App.HasBackups(), "backupJobs": s.App.HasJobs(),
		"maintenance": true, "audit": true, "clients": true, "folders": true, "keys": !s.Demo, "events": true, "push": !s.Demo && !s.App.PushOff,
		"smbOptions": true, "smbPresets": true, "import": true, "disconnect": true, "serviceStart": true,
		"schedulePreview": true, "testSSH": s.App.HasJobs(), "shareAudit": true,
		"volumes": true, "snapshots": true, "previousVersions": true, "nfsSnapshots": true, "oauth": s.oauthOn(),
		"timeMachine": true, "remotes": true, "replication": true}
}

// handleHealth is the overall answer: 200 with the status, or with
// ?strict=1, 503 when the status is not ok, so a plain HTTP monitor (an
// Uptime Kuma HTTP monitor, Gatus [STATUS] == 200) can watch it.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	strict := false
	switch r.URL.Query().Get("strict") {
	case "", "0":
	case "1":
		strict = true
	default:
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "strict must be 1 or 0."})
		return
	}
	v, err := s.App.Health(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	v.Version = s.Version
	status := http.StatusOK
	if strict && v.Status != app.HealthOK {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, v)
}

// handleMetrics is the Prometheus exposition, read from what the daemon
// holds.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	data, err := s.App.Metrics(r.Context(), s.Version)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", app.MetricsContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data) // the status is sent; a failed write means the scraper left
}

// handleClients returns who is connected now, read at most every 10 seconds.
func (s *Server) handleClients(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Clients(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleAlerts returns the alert destinations and the problems open now.
func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Alerts(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleAlertsTest sends a test message to every destination; the app logs
// it as alerts.test.
func (s *Server) handleAlertsTest(w http.ResponseWriter, r *http.Request) {
	results, err := s.App.TestAlerts(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// handleStorage returns the disks and pools; ?refresh=1 asks for a fresh
// probe, which still runs at most once every 10 seconds.
func (s *Server) handleStorage(w http.ResponseWriter, r *http.Request) {
	refresh := false
	switch r.URL.Query().Get("refresh") {
	case "", "0":
	case "1":
		refresh = true
	default:
		s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "refresh must be 1 or 0."})
		return
	}
	v, err := s.App.Storage(r.Context(), refresh)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleBackups returns the latest result of the background check.
func (s *Server) handleBackups(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Backups(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleBackupsCheck asks for a recheck. It changes nothing, so the audit
// log does not record it.
func (s *Server) handleBackupsCheck(w http.ResponseWriter, r *http.Request) {
	s.App.RecheckBackups()
	w.WriteHeader(http.StatusNoContent)
}

// handleJobRun starts a backup run of the job now; 202 with what was
// started, 409 while it runs. The app audits it as backup.run.
func (s *Server) handleJobRun(w http.ResponseWriter, r *http.Request) { s.startJob(w, r, false) }

// handleJobVerify starts a verify run now, audited as backup.verify.
func (s *Server) handleJobVerify(w http.ResponseWriter, r *http.Request) { s.startJob(w, r, true) }

func (s *Server) startJob(w http.ResponseWriter, r *http.Request, verify bool) {
	name := r.PathValue("name")
	res, err := s.App.RunJob(r.Context(), name, verify)
	action := "backup run"
	if verify {
		action = "backup verify"
	}
	s.logResult(action, name, err)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// handleJobLog returns the end of the latest run's log (?which=run, the
// default) or verify's (?which=verify).
func (s *Server) handleJobLog(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.JobLog(r.PathValue("name"), r.URL.Query().Get("which"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// handleJobHistory returns the job's last 30 finished runs, newest first.
func (s *Server) handleJobHistory(w http.ResponseWriter, r *http.Request) {
	runs, err := s.App.JobHistory(r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.Demo {
		s.demoLogin(w, r)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decode(w, r, &body); err != nil {
		s.fail(w, err)
		return
	}
	if s.OIDC != nil && s.OIDC.DisablePassword {
		writeError(w, http.StatusNotFound, "not_found", "Password sign-in is turned off; sign in with "+s.OIDC.Name+".")
		return
	}
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	now := s.Now()
	ok, wait, first, summary := s.loginThrottle.allow(now)
	if first {
		s.Log.Printf("login from %s: throttled", s.clientAddr(r))
		s.App.RecordSession(actorContext(r, "admin"), "login.failed", "", "rate_limited")
	}
	if summary > 0 {
		s.Log.Printf("login: %d more attempts refused while throttled", summary)
		s.App.RecordSession(actorContext(r, "admin"), "login.failed", fmt.Sprintf("%d attempts", summary), "rate_limited")
	}
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many failed sign-ins; wait a minute and try again.")
		return
	}
	if s.PasswordHash == "" {
		s.Log.Printf("login from %s: no admin password configured", s.clientAddr(r))
		writeError(w, http.StatusUnauthorized, "unauthorized", "No admin password is set; run \"diskyard passwd\" on the host.")
		return
	}
	ok, err := CheckPassword(s.PasswordHash, body.Password)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !ok {
		s.loginThrottle.fail(now)
		s.Log.Printf("login from %s: wrong password", s.clientAddr(r))
		s.App.RecordSession(actorContext(r, "admin"), "login.failed", "", "unauthorized")
		writeError(w, http.StatusUnauthorized, "unauthorized", "Wrong password.")
		return
	}
	s.loginThrottle.succeed()
	token, err := s.newSession(PasswordActor, RoleAdmin)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.setCookie(w, token, int(sessionLifetime/time.Second))
	s.Log.Printf("login from %s: ok", s.clientAddr(r))
	s.App.RecordSession(actorContext(r, "admin"), "login", "", "ok")
	w.WriteHeader(http.StatusNoContent)
}

// demoLogin signs anyone in. The body is never read: a visitor may type a
// real password into a form, and nothing typed there may be kept. The
// cross-origin check has already run, and newSession caps live sessions.
func (s *Server) demoLogin(w http.ResponseWriter, r *http.Request) {
	token, err := s.newSession("visitor", RoleAdmin)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.setCookie(w, token, int(sessionLifetime/time.Second))
	// Not in the audit log: anyone may sign in to the demo, so the lines
	// would be noise anyone could generate.
	s.Log.Printf("demo login: ok")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	// A key has no session to end.
	if p, _ := r.Context().Value(principalKey{}).(principal); p.key {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// The session middleware put the actor in the context. A demo sign-out
	// is not logged, as a demo sign-in is not.
	if !s.Demo {
		s.App.RecordSession(r.Context(), "logout", "", "ok")
	}
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, tokenKey(c.Value))
		s.mu.Unlock()
		s.streams.endSession(tokenKey(c.Value), byeSignedOut)
	}
	s.setCookie(w, "", -1)
	s.Log.Printf("logout from %s: ok", s.clientAddr(r))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Read(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type shareBody struct {
	Revision *int        `json:"revision"`
	Share    model.Share `json:"share"`
	// Disconnect (PUT only) closes the SMB connections to the share once
	// the change is saved.
	Disconnect bool `json:"disconnect"`
}

func (s *Server) writeResult(w http.ResponseWriter, res app.Result, err error) {
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	var body shareBody
	err := decode(w, r, &body)
	if err == nil {
		err = needRevision(body.Revision)
	}
	var res app.Result
	if err == nil {
		res, err = s.App.CreateShare(r.Context(), *body.Revision, body.Share)
	}
	s.logResult("share create", body.Share.Name, err)
	s.writeResult(w, res, err)
}

func (s *Server) handleUpdateShare(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body shareBody
	err := decode(w, r, &body)
	if err == nil {
		err = needRevision(body.Revision)
	}
	var res app.Result
	if err == nil {
		res, err = s.App.UpdateShare(r.Context(), *body.Revision, name, body.Share, app.ChangeOptions{Disconnect: body.Disconnect})
	}
	target := name
	if body.Share.Name != "" && body.Share.Name != name {
		target = name + " -> " + body.Share.Name
	}
	s.logResult("share update", target, err)
	s.writeResult(w, res, err)
}

func (s *Server) handleDeleteShare(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var res app.Result
	rev, err := strconv.Atoi(r.URL.Query().Get("revision"))
	if err != nil {
		err = &app.Error{Code: app.CodeInvalid, Msg: "revision is required as a number in the query string."}
	}
	disconnect := false
	if err == nil {
		disconnect, err = flagParam(r, "disconnect")
	}
	if err == nil {
		res, err = s.App.DeleteShare(r.Context(), rev, name, app.ChangeOptions{Disconnect: disconnect})
	}
	s.logResult("share delete", name, err)
	s.writeResult(w, res, err)
}

func (s *Server) handleApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Revision *int `json:"revision"`
	}
	err := decode(w, r, &body)
	if err == nil {
		err = needRevision(body.Revision)
	}
	var res app.Result
	if err == nil {
		res, err = s.App.Reapply(r.Context(), *body.Revision)
	}
	s.logResult("apply", "all shares", err)
	s.writeResult(w, res, err)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Share    model.Share `json:"share"`
		Original string      `json:"original"`
	}
	if err := decode(w, r, &body); err != nil {
		s.fail(w, err)
		return
	}
	out, err := s.App.Preview(r.Context(), body.Share, body.Original)
	if err != nil {
		s.fail(w, err)
		return
	}
	warnings := out.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"samba": out.Samba.Content, "nfs": out.NFS.Content, "warnings": warnings})
}

func (s *Server) handleAddUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	err := decode(w, r, &body)
	if err == nil {
		err = s.App.AddUser(r.Context(), body.Name, body.Password)
	}
	s.logResult("user add", body.Name, err)
	s.writeNoContent(w, err)
}

func (s *Server) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Password string `json:"password"`
	}
	err := decode(w, r, &body)
	if err == nil {
		err = s.App.SetPassword(r.Context(), name, body.Password)
	}
	s.logResult("user password", name, err)
	s.writeNoContent(w, err)
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.DeleteUser(r.Context(), name)
	s.logResult("user delete", name, err)
	s.writeNoContent(w, err)
}

func (s *Server) writeNoContent(w http.ResponseWriter, err error) {
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAudit returns the newest audit entries first: ?limit=N, 200 by
// default, at most 500.
func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			s.fail(w, &app.Error{Code: app.CodeInvalid, Msg: "limit must be a number."})
			return
		}
		limit = n
	}
	entries, err := s.App.AuditEntries(limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	if s.principal(r).role != RoleAdmin {
		// Folder names only: the files a change to everything inside could
		// not change are named to admins.
		entries = app.HideAuditNames(entries)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

// --- folders ---

// handleFolders lists the sub-directories of ?path=, or the share roots.
func (s *Server) handleFolders(w http.ResponseWriter, r *http.Request) {
	v, err := s.App.Folders(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type folderBody struct {
	Path  string `json:"path"`
	Group string `json:"group"`
	Mode  string `json:"mode"`
}

// newFolderBody is POST /api/folders: kind is directory (the default),
// dataset or subvolume; limitBytes a new dataset's refquota.
type newFolderBody struct {
	folderBody
	Kind       string `json:"kind"`
	LimitBytes *int64 `json:"limitBytes"`
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	var body newFolderBody
	err := decode(w, r, &body)
	if err == nil {
		err = s.App.CreateFolderAs(r.Context(), app.NewFolder{Path: body.Path, Group: body.Group, Mode: body.Mode, Kind: body.Kind, LimitBytes: body.LimitBytes})
	}
	s.logResult("folder create", body.Path, err)
	s.writeNoContent(w, err)
}

func (s *Server) handleSetFolder(w http.ResponseWriter, r *http.Request) {
	var body folderBody
	err := decode(w, r, &body)
	if err == nil {
		err = s.App.SetFolderPermissions(r.Context(), body.Path, body.Group, body.Mode)
	}
	s.logResult("folder permissions", body.Path, err)
	s.writeNoContent(w, err)
}
