package web

// The routes a person signs in for: their own share account, and the links an
// admin makes between a share user and a person. See DESIGN.md, "Share
// accounts for people who sign in".

import (
	"net/http"

	"diskyard/internal/app"
)

// personOf is who the provider signed in for this request, or nil for a
// caller that is not a person: the admin password, a demo visitor, an API key
// or an app's token.
func personOf(r *http.Request) *app.Person {
	p, _ := r.Context().Value(principalKey{}).(principal)
	return p.person
}

// oidcName labels the configured provider in a sentence. With no provider
// configured nothing here can be reached, but the sentence stays true.
func (s *Server) oidcName() string {
	if s.OIDC != nil {
		return s.OIDC.Name
	}
	return "single sign-on"
}

// notAPerson is what a caller that is not a person gets: there is no share
// account of their own to look at or change.
func (s *Server) notAPerson(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "not_found",
		"Only someone signed in with "+s.oidcName()+" has a share account of their own.")
}

// handleMyAccount is what a person is told about their own share account.
func (s *Server) handleMyAccount(w http.ResponseWriter, r *http.Request) {
	p := personOf(r)
	if p == nil {
		s.notAPerson(w)
		return
	}
	acct, err := s.App.MyShareAccount(r.Context(), *p)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, acct)
}

// handleMyPassword is a person setting the password of the share account that
// is theirs, making the account when they have none yet. As for the admin's
// user routes, the password is in no log line.
func (s *Server) handleMyPassword(w http.ResponseWriter, r *http.Request) {
	p := personOf(r)
	if p == nil {
		s.notAPerson(w)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	err := decode(w, r, &body)
	if err == nil {
		err = s.App.SetMyPassword(r.Context(), *p, body.Password)
	}
	s.logResult("my share password", p.Subject, err)
	s.writeNoContent(w, err)
}

// handleLinkPerson links a share user to the email address of a person, so
// that person can set its password.
func (s *Server) handleLinkPerson(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Email string `json:"email"`
	}
	err := decode(w, r, &body)
	if err == nil {
		err = s.App.LinkUser(r.Context(), name, body.Email)
	}
	s.logResult("user link", name, err)
	s.writeNoContent(w, err)
}

// handleUnlinkPerson removes that link, leaving the share user as it is.
func (s *Server) handleUnlinkPerson(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	err := s.App.UnlinkUser(r.Context(), name)
	s.logResult("user unlink", name, err)
	s.writeNoContent(w, err)
}
