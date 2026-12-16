package domain

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Roles of a signed-in person. An admin may do anything; a viewer may see
// everything and change nothing; a member may only manage the password of its
// own linked share account.
const (
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
	RoleMember = "member"
)

// AccountNameRe is a local console account name. It never contains "@" or
// ":", so it cannot be mistaken for a single sign-on actor (a verified email
// or "sub:<subject>") or an API key actor ("key:<name>").
var AccountNameRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,31}$`)

// Account is a local console sign-in (name and password) with a role.
type Account struct {
	Name      string `json:"name"`
	Role      string `json:"role" enum:"admin,viewer"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// SSOUser is someone who signed in through single sign-on. The provider owns
// the account; this server can sign them out and block them.
type SSOUser struct {
	ID          int64  `json:"id"`
	Name        string `json:"name" doc:"Verified email, or sub:<subject> without one"`
	Role        string `json:"role" enum:"admin,viewer,member" doc:"Role at the last sign-in"`
	FirstSignIn string `json:"firstSignIn"`
	LastSignIn  string `json:"lastSignIn"`
	Blocked     bool   `json:"blocked"`
	BlockedAt   string `json:"blockedAt,omitempty"`
	Sessions    int    `json:"sessions" doc:"Browsers signed in now"`
	Apps        int    `json:"apps" doc:"Connected assistants they approved"`
}

// ValidateAccount checks a local account's name and role. Members exist only
// through single sign-on, where a share account can be linked to them.
func ValidateAccount(name, role string) error {
	if !AccountNameRe.MatchString(name) {
		return errors.New("account name must be 1-32 characters: lower-case letters, digits, '.', '_' or '-', starting with a letter")
	}
	if role != RoleAdmin && role != RoleViewer {
		return errors.New("role must be admin or viewer")
	}
	return nil
}

// APIScope is one permission an API key can carry.
type APIScope struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// APIScopes is every scope an API key may carry, in display order. Anything
// else is refused when a key is created.
var APIScopes = []APIScope{
	{"monitor", "Read /api/health and /metrics only. For Prometheus, Gatus or Uptime Kuma."},
	{"read", "See everything: status, disks, pools, shares, users, jobs, alerts and the audit log. Change nothing."},
	{"shares:write", "Create, change and delete shares and folders, and restore snapshot files."},
	{"users:write", "Create and delete share users and set their passwords."},
	{"storage:write", "Plan and run storage changes such as creating pools and wiping disks."},
	{"jobs:run", "Create, run, cancel and delete jobs such as backups and snapshots."},
	{"admin", "Everything an administrator can do, including settings, keys and accounts."},
}

// NormalizeAPIScopes checks scopes against APIScopes and returns them
// de-duplicated in display order. An empty list is read-only. "monitor"
// cannot be combined: it is the narrowest key there is.
func NormalizeAPIScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return []string{"read"}, nil
	}
	want := map[string]bool{}
	for _, sc := range scopes {
		known := false
		for _, def := range APIScopes {
			if def.Name == sc {
				known = true
				break
			}
		}
		if !known {
			return nil, fmt.Errorf("unknown scope %q; choose from %s", sc, strings.Join(APIScopeNames(), ", "))
		}
		want[sc] = true
	}
	if want["monitor"] && len(want) > 1 {
		return nil, errors.New("the monitor scope cannot be combined with other scopes")
	}
	out := make([]string, 0, len(want))
	for _, def := range APIScopes {
		if want[def.Name] {
			out = append(out, def.Name)
		}
	}
	return out, nil
}

// APIScopeNames lists the scope names in display order.
func APIScopeNames() []string {
	out := make([]string, len(APIScopes))
	for i, s := range APIScopes {
		out[i] = s.Name
	}
	return out
}

// OIDCClaims is what an identity provider said about a person.
type OIDCClaims struct {
	Subject       string
	Email         string
	EmailVerified bool
	Groups        []string
}

// VerifiedEmail is the email if the provider verified it, else "".
func (c OIDCClaims) VerifiedEmail() string {
	if !c.EmailVerified {
		return ""
	}
	return strings.TrimSpace(c.Email)
}

func matchRule(groups, emails, subjects []string, c OIDCClaims) bool {
	if c.Subject != "" && slices.Contains(subjects, c.Subject) {
		return true
	}
	if e := c.VerifiedEmail(); e != "" {
		for _, want := range emails {
			if strings.EqualFold(strings.TrimSpace(want), e) {
				return true
			}
		}
	}
	for _, g := range c.Groups {
		if g != "" && slices.Contains(groups, g) {
			return true
		}
	}
	return false
}

// RoleFor is the role an account gets, or "" when it matches no rule and must
// be refused. Deny by default: an empty configuration lets nobody in.
func (o *OIDCConfig) RoleFor(c OIDCClaims) string {
	switch {
	case matchRule(o.AdminGroups, o.AdminEmails, o.AdminSubjects, c):
		return RoleAdmin
	case matchRule(o.ViewerGroups, o.ViewerEmails, o.ViewerSubjects, c):
		return RoleViewer
	case matchRule(o.MemberGroups, o.MemberEmails, o.MemberSubjects, c):
		return RoleMember
	}
	return ""
}

// HasAdminRule reports whether any provider account could become admin.
func (o *OIDCConfig) HasAdminRule() bool {
	return len(o.AdminGroups)+len(o.AdminEmails)+len(o.AdminSubjects) > 0
}

func (o *OIDCConfig) ruleLists() [][]string {
	return [][]string{
		o.AdminGroups, o.AdminEmails, o.AdminSubjects,
		o.ViewerGroups, o.ViewerEmails, o.ViewerSubjects,
		o.MemberGroups, o.MemberEmails, o.MemberSubjects,
	}
}

// Validate checks an enabled configuration. hasLocalAdmin says whether a
// local admin account exists. Without an admin rule, only a local admin who
// may still sign in with a password can administer the server; with neither,
// enabling single sign-on is refused, so nobody is left in charge, and nobody
// at the provider becomes admin by default.
func (o *OIDCConfig) Validate(hasLocalAdmin bool) error {
	if o == nil || !o.Enabled {
		return nil
	}
	if err := checkProviderURL("issuer", o.Issuer); err != nil {
		return err
	}
	if err := checkProviderURL("redirect URL", o.RedirectURL); err != nil {
		return err
	}
	if strings.TrimSpace(o.ClientID) == "" {
		return errors.New("single sign-on needs a client ID")
	}
	total := 0
	for _, list := range o.ruleLists() {
		for _, v := range list {
			if strings.TrimSpace(v) == "" || strings.TrimSpace(v) != v {
				return errors.New("single sign-on rules cannot have empty entries or surrounding spaces")
			}
		}
		total += len(list)
	}
	if total == 0 {
		return errors.New("single sign-on needs at least one rule (admin, viewer or member groups, emails or subjects): without one, nobody at the provider could sign in")
	}
	if !o.HasAdminRule() {
		if o.DisablePassword {
			return errors.New("password sign-in is off and no single sign-on rule grants admin, so nobody could administer this server: add an admin group, email or subject, or turn password sign-in back on")
		}
		if !hasLocalAdmin {
			return errors.New("no single sign-on rule grants admin and there is no local admin account, so nobody could administer this server: add an admin group, email or subject, or create a local admin first (sudo -u _diskyard diskyard passwd)")
		}
	}
	return nil
}

// checkProviderURL accepts https, or plain http only to this machine, where
// nothing on the network can read or alter the exchange.
func checkProviderURL(label, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("single sign-on %s %q must be an absolute URL without credentials or fragment", label, raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		h := u.Hostname()
		if strings.EqualFold(h, "localhost") {
			return nil
		}
		if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("single sign-on %s %q must use https (plain http only to localhost)", label, raw)
}
