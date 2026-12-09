package web

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"sync"
	"time"

	"diskyard/internal/app"
	"diskyard/internal/oidc"
	"diskyard/internal/system"
)

const (
	oidcCookie     = "diskyard_oidc"
	pendingTTL     = 10 * time.Minute
	maxPending     = 1000
	backToTheUI    = "../../" // from <base>/api/oidc/callback to <base>/
	maxProviderMsg = 200
)

// OIDC is the single sign-on side of a Server.
type OIDC struct {
	Name     string
	Issuer   string
	Provider *oidc.Provider
	Allow    oidc.Allow
	// ViewerAllow and MemberAllow are the accounts that become a viewer or a
	// member; Allow wins for an account on several lists.
	ViewerAllow     oidc.Allow
	MemberAllow     oidc.Allow
	DisablePassword bool

	mu      sync.Mutex
	pending map[string]pendingLogin
}

// pendingLogin is what a started sign-in must still match when the browser
// comes back. It never leaves the server; the browser holds only the state.
type pendingLogin struct {
	nonce, verifier string
	created         time.Time
	// authorize is the id of an OAuth request to return to once signed in
	// ("" for none): the callback continues to #/authorize/<id>.
	authorize string
}

// NewOIDC builds the sign-on side from the config and the client secret
// ("" for a public client).
func NewOIDC(cfg *system.OIDCConfig, secret string) *OIDC {
	return &OIDC{
		Name:   cfg.DisplayName(),
		Issuer: cfg.Issuer,
		Provider: oidc.New(oidc.Config{
			Issuer: cfg.Issuer, ClientID: cfg.ClientID, ClientSecret: secret, RedirectURL: cfg.RedirectURL,
		}),
		Allow:           oidc.Allow{Subjects: cfg.AllowedSubjects, Emails: cfg.AllowedEmails, Groups: cfg.AllowedGroups},
		ViewerAllow:     oidc.Allow{Subjects: cfg.ViewerSubjects, Emails: cfg.ViewerEmails, Groups: cfg.ViewerGroups},
		MemberAllow:     oidc.Allow{Subjects: cfg.MemberSubjects, Emails: cfg.MemberEmails, Groups: cfg.MemberGroups},
		DisablePassword: cfg.DisablePassword,
		pending:         map[string]pendingLogin{},
	}
}

func (o *OIDC) put(state string, p pendingLogin) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, v := range o.pending {
		if p.created.Sub(v.created) >= pendingTTL {
			delete(o.pending, k)
		}
	}
	// A flood of started sign-ins must not grow memory without bound; the
	// oldest is the one least likely to come back.
	for len(o.pending) >= maxPending {
		oldest, first := "", true
		for k, v := range o.pending {
			if first || v.created.Before(o.pending[oldest].created) {
				oldest, first = k, false
			}
		}
		delete(o.pending, oldest)
	}
	o.pending[state] = p
}

// take removes and returns the pending sign-in, so each state works once.
func (o *OIDC) take(state string, now time.Time) (pendingLogin, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	p, ok := o.pending[state]
	delete(o.pending, state)
	if !ok || now.Sub(p.created) >= pendingTTL {
		return pendingLogin{}, false
	}
	return p, true
}

// passwordEnabled and oidcEnabled say which sign-in methods can work.
func (s *Server) passwordEnabled() bool {
	return s.PasswordHash != "" && (s.OIDC == nil || !s.OIDC.DisablePassword)
}

func (s *Server) oidcEnabled() bool { return s.OIDC != nil }

// The page shown at the end of a provider sign-in. It must be a page and not
// a redirect: the browser arrives here from the provider's site, and a
// SameSite=Strict cookie set on this response would not be sent with an
// immediate redirect from that cross-site navigation. The refresh below is a
// same-site navigation, so it carries the new session. No script, so the
// CSP needs no exception.
var oidcPage = template.Must(template.New("oidc").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="0;url={{.Next}}">
{{end}}<title>{{.Title}} · diskyard</title>
<link rel="stylesheet" href="{{.Link}}app.css">
<div class="signin"><div class="card">
<div class="wordmark">diskyard</div>
<h2>{{.Title}}</h2>
<p{{if not .Refresh}} class="error"{{end}}>{{.Message}}</p>
<div><a class="btn primary" href="{{if .Next}}{{.Next}}{{else}}{{.Link}}{{end}}">{{.LinkText}}</a></div>
</div></div>
</html>
`))

type oidcPageData struct {
	// Link is the way back to the UI, also the base of its stylesheet;
	// Next, when set, is where Continue goes instead.
	Title, Message, Link, LinkText, Next string
	Refresh                              bool
}

func (s *Server) oidcFail(w http.ResponseWriter, status int, msg string) {
	s.writeOIDCPage(w, status, oidcPageData{
		Title: "Sign-in failed", Message: msg, Link: backToTheUI, LinkText: "Back to sign in",
	})
}

func (s *Server) writeOIDCPage(w http.ResponseWriter, status int, d oidcPageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	// The status is sent; a failed write means the browser went away.
	_ = oidcPage.Execute(w, d)
}

func (s *Server) setOIDCCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.secureCookies(),
		// Lax, not Strict: the cookie must come back with the provider's
		// top-level redirect to the callback, which is a cross-site GET.
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if !s.oidcEnabled() {
		writeError(w, http.StatusNotFound, "not_found", "Single sign-on is not configured.")
		return
	}
	// ?authorize=<id>: the person was asked to approve an app and must
	// come back to that page. Only an id of the right form is kept, so the
	// way back can only be a page of this UI.
	authorize := r.URL.Query().Get("authorize")
	if authorize != "" && !authRequestIDRe.MatchString(authorize) {
		authorize = ""
	}
	var state, nonce, verifier string
	var err error
	for _, p := range []*string{&state, &nonce, &verifier} {
		if *p, err = oidc.Random(); err != nil {
			s.Log.Printf("login via oidc from %s: %q", s.clientAddr(r), err.Error())
			s.oidcFail(w, http.StatusInternalServerError, "Could not start the sign-in; see the server log.")
			return
		}
	}
	target, err := s.OIDC.Provider.AuthURL(r.Context(), state, nonce, verifier)
	if err != nil {
		s.Log.Printf("login via oidc from %s: %q", s.clientAddr(r), err.Error())
		s.oidcFail(w, http.StatusBadGateway, providerMessage(err))
		return
	}
	s.OIDC.put(state, pendingLogin{nonce: nonce, verifier: verifier, created: s.Now(), authorize: authorize})
	s.setOIDCCookie(w, state, int(pendingTTL/time.Second))
	http.Redirect(w, r, target, http.StatusFound)
}

// providerMessage is the sentence to show for a provider-side failure.
// oidc.Error messages never contain tokens or secrets.
func providerMessage(err error) string {
	var oe *oidc.Error
	if errors.As(err, &oe) {
		return oe.Msg + "."
	}
	return "The sign-in could not be completed; see the server log."
}

func truncate(s string) string {
	if len(s) > maxProviderMsg {
		return s[:maxProviderMsg] + "…"
	}
	return s
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if !s.oidcEnabled() {
		writeError(w, http.StatusNotFound, "not_found", "Single sign-on is not configured.")
		return
	}
	// The state cookie has done its job whatever happens next.
	s.setOIDCCookie(w, "", -1)
	q := r.URL.Query()
	state := q.Get("state")
	c, err := r.Cookie(oidcCookie)
	if err != nil || c.Value == "" {
		s.Log.Printf("login via oidc from %s: no sign-in cookie", s.clientAddr(r))
		s.oidcFail(w, http.StatusBadRequest, "This sign-in was not started in this browser, or it took longer than 10 minutes. Start again.")
		return
	}
	if state == "" || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		s.Log.Printf("login via oidc from %s: state does not match the sign-in cookie", s.clientAddr(r))
		s.oidcFail(w, http.StatusBadRequest, "This sign-in does not match the one started in this browser. Start again.")
		return
	}
	pending, ok := s.OIDC.take(state, s.Now())
	if !ok {
		s.Log.Printf("login via oidc from %s: unknown, used or expired state", s.clientAddr(r))
		s.oidcFail(w, http.StatusBadRequest, "This sign-in has expired or was already used. Start again.")
		return
	}
	if e := q.Get("error"); e != "" {
		desc := truncate(q.Get("error_description"))
		s.Log.Printf("login via oidc from %s: provider error %q %q", s.clientAddr(r), truncate(e), desc)
		msg := "The sign-in provider refused: " + truncate(e)
		if desc != "" {
			msg += " (" + desc + ")"
		}
		s.oidcFail(w, http.StatusForbidden, msg+".")
		return
	}
	code := q.Get("code")
	if code == "" {
		s.Log.Printf("login via oidc from %s: no code", s.clientAddr(r))
		s.oidcFail(w, http.StatusBadRequest, "The sign-in provider sent no authorization code.")
		return
	}
	raw, err := s.OIDC.Provider.Exchange(r.Context(), code, pending.verifier)
	if err != nil {
		s.Log.Printf("login via oidc from %s: %q", s.clientAddr(r), err.Error())
		s.oidcFail(w, http.StatusBadGateway, providerMessage(err))
		return
	}
	claims, err := s.OIDC.Provider.Verify(r.Context(), raw, pending.nonce)
	if err != nil {
		s.Log.Printf("login via oidc from %s: %q", s.clientAddr(r), err.Error())
		s.recordOIDCFailure(r, &s.oidcUnauthorized, "", "unauthorized")
		s.oidcFail(w, http.StatusForbidden, providerMessage(err))
		return
	}
	actor := oidcActor(claims.Subject, claims.Email)
	role := ""
	switch {
	case s.OIDC.Allow.Authorize(claims):
		role = RoleAdmin
	case s.OIDC.ViewerAllow.Authorize(claims):
		role = RoleViewer
	case s.OIDC.MemberAllow.Authorize(claims):
		role = RoleMember
	}
	if role == "" {
		s.Log.Printf("login via oidc sub=%q email=%q: refused, matches no allow list", claims.Subject, claims.Email)
		s.recordOIDCFailure(r, &s.oidcForbidden, actor, "forbidden")
		s.oidcFail(w, http.StatusForbidden, "Your account at "+s.OIDC.Name+" is not allowed to manage this host.")
		return
	}
	// The session remembers the person, so the routes under /api/me/ know
	// whose share account they are for.
	person := &app.Person{
		Issuer: s.OIDC.Issuer, Subject: claims.Subject, Email: claims.Email,
		Username: claims.Username, EmailVerified: claims.EmailVerified,
	}
	token, err := s.newPersonSession(actor, role, person)
	if err != nil {
		s.fail(w, err)
		return
	}
	// A link an admin made to this address is taken now, and the last sign-in
	// is recorded. Neither is part of signing in: a file that cannot be
	// written is logged and the sign-in stands.
	if err := s.App.NoteSignIn(actorContext(r, actor), *person); err != nil {
		s.Log.Printf("login via oidc sub=%q: the share account link could not be recorded: %s", claims.Subject, err.Error())
	}
	s.setCookie(w, token, int(sessionLifetime/time.Second))
	s.Log.Printf("login via oidc sub=%q as %s: ok", claims.Subject, role)
	s.App.RecordSession(actorContext(r, actor), "login", "", "ok")
	next := backToTheUI
	if pending.authorize != "" {
		next += "#/authorize/" + pending.authorize
	}
	s.writeOIDCPage(w, http.StatusOK, oidcPageData{
		Title: "Signed in", Message: "You are signed in.", Link: backToTheUI, LinkText: "Continue", Refresh: true, Next: next,
	})
}

// recordOIDCFailure writes a failed callback to the audit log within the
// bound l keeps. The summary has no actor: it may cover many accounts.
func (s *Server) recordOIDCFailure(r *http.Request, l *refusalLog, actor, result string) {
	one, summary := l.note(s.Now())
	if summary > 0 {
		s.App.RecordSession(actorContext(r, ""), "login.failed", fmt.Sprintf("%d attempts", summary), result)
	}
	if one {
		s.App.RecordSession(actorContext(r, actor), "login.failed", "", result)
	}
}

// oidcActor names a single sign-on account in the audit log: the subject,
// and the email when the token had one, e.g. "sub:abc123 <a@example.com>".
func oidcActor(subject, email string) string {
	actor := "sub:" + subject
	if email != "" {
		actor += " <" + email + ">"
	}
	return actor
}
