package app

// OAuth 2.1 for MCP clients: diskyard is its own small authorization server.
// This file keeps what must outlive the server process: the registered
// clients and the grants a person approved, with the SHA-256 of each grant's
// current access and refresh token. The protocol itself (discovery, the
// authorization request, the code, the token endpoint) is in internal/web.

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"diskyard/internal/fileutil"
	"diskyard/internal/system"
)

const (
	// OAuthAccessPrefix starts every access token and OAuthRefreshPrefix
	// every refresh token: unlike an API key's "dy_", so each is
	// recognisable where it should not be, and the bearer lookup knows
	// which file to read.
	OAuthAccessPrefix  = "dya_"
	OAuthRefreshPrefix = "dyr_"
	// OAuthAccessLife is how long an access token works.
	OAuthAccessLife = time.Hour
	// OAuthRefreshIdle is how long a refresh token works unused; each use
	// replaces it with a new one that lasts as long again.
	OAuthRefreshIdle = 90 * 24 * time.Hour
	// OAuthGrantLife is the longest a grant lasts from its approval,
	// however often it is refreshed: after it the app must be approved
	// again, so an approval cannot outlive the person's say for ever.
	OAuthGrantLife = 365 * 24 * time.Hour
	// MaxOAuthClients caps the registered clients, MaxOAuthGrants the
	// approved grants.
	MaxOAuthClients = 100
	MaxOAuthGrants  = 64
	// oauthUnusedClient is how long a registered client that never had a
	// grant is kept; oauthIdleClient how long one whose grants are all gone.
	oauthUnusedClient = 24 * time.Hour
	oauthIdleClient   = OAuthRefreshIdle
	// oauthRetired is how many replaced refresh tokens of a grant are
	// remembered, so presenting one again (it was copied) revokes the grant.
	oauthRetired = 8
	oauthFile    = "oauth.json"
	// MaxOAuthClientName and MaxOAuthURI bound what a client may call itself.
	MaxOAuthClientName = 100
	MaxOAuthURI        = 2000
	MaxOAuthRedirects  = 10
	// MaxOAuthRedirectBytes caps a client's redirect URIs together, so
	// registrations cannot grow oauth.json to megabytes.
	MaxOAuthRedirectBytes = 4000
)

var (
	oauthClientIDRe = regexp.MustCompile(`^[a-z2-7]{24}$`)
	oauthGrantIDRe  = regexp.MustCompile(`^[a-z2-7]{8}$`)
	// oauthTokenRe is the secret part of every token: 32 random bytes in
	// lower-case base32.
	oauthTokenRe = regexp.MustCompile(`^[a-z2-7]{52}$`)
)

// WellFormedOAuthToken reports whether tok is prefix and a secret of the
// shape diskyard issues. Anything else cannot match a grant, so it is
// refused without reading oauth.json.
func WellFormedOAuthToken(tok, prefix string) bool {
	return strings.HasPrefix(tok, prefix) && oauthTokenRe.MatchString(tok[len(prefix):])
}

// expires is when a grant ends regardless of refreshes.
func (g storedGrant) expires() time.Time { return g.CreatedAt.Add(OAuthGrantLife) }

// OAuthClient is a registered client: by dynamic registration (RFC 7591),
// or, with Metadata, one whose client id is the https URL of its metadata
// document, stored once a person approved it so its grants have a name.
type OAuthClient struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	URI          string     `json:"uri"`
	RedirectURIs []string   `json:"redirectUris"`
	Metadata     bool       `json:"metadata"`
	RegisteredAt time.Time  `json:"registeredAt"`
	LastUsedAt   *time.Time `json:"lastUsedAt"`
}

type storedGrant struct {
	ID               string     `json:"id"`
	ClientID         string     `json:"clientId"`
	Role             string     `json:"role"`
	ApprovedBy       string     `json:"approvedBy"`
	Resource         string     `json:"resource"`
	CreatedAt        time.Time  `json:"createdAt"`
	LastUsedAt       *time.Time `json:"lastUsedAt"`
	AccessHash       string     `json:"accessHash"`
	AccessExpiresAt  time.Time  `json:"accessExpiresAt"`
	RefreshHash      string     `json:"refreshHash"`
	RefreshExpiresAt time.Time  `json:"refreshExpiresAt"`
	Retired          []string   `json:"retiredRefreshHashes"`
}

type oauthDoc struct {
	Clients []OAuthClient `json:"clients"`
	Grants  []storedGrant `json:"grants"`
}

// OAuthGrantClient is how a grant names its client.
type OAuthGrantClient struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URI  string `json:"uri"`
}

// OAuthGrant is a grant as it is listed: never a token or a hash.
type OAuthGrant struct {
	ID         string           `json:"id"`
	Client     OAuthGrantClient `json:"client"`
	Role       string           `json:"role"`
	ApprovedBy string           `json:"approvedBy"`
	Resource   string           `json:"resource"`
	CreatedAt  time.Time        `json:"createdAt"`
	LastUsedAt *time.Time       `json:"lastUsedAt"`
}

// OAuthTokens is what the token endpoint hands out. The tokens exist only
// here and in the client: only their hashes are stored.
type OAuthTokens struct {
	Access, Refresh string
	ExpiresIn       int
	Role            string
	GrantID         string
}

// OAuthPrincipal is who an access token acts as.
type OAuthPrincipal struct {
	GrantID, ClientName, Role, ApprovedBy, Resource string
}

// Actor names the token in the audit log: the client, the grant, and the
// person who approved it, e.g. "oauth:Claude Code (ab3dk2x7) for admin".
func (p OAuthPrincipal) Actor() string {
	return "oauth:" + p.ClientName + " (" + p.GrantID + ") for " + p.ApprovedBy
}

// OAuthError is a refusal in the vocabulary of the token endpoint
// (invalid_grant, invalid_client, ...), with a sentence for the client.
type OAuthError struct {
	Code, Desc string
}

func (e *OAuthError) Error() string { return e.Code + ": " + e.Desc }

func invalidGrant(desc string) error { return &OAuthError{Code: "invalid_grant", Desc: desc} }

// OAuthPath is oauth.json beside the state file.
func (a *App) OAuthPath() string {
	return filepath.Join(filepath.Dir(a.Store.Path), oauthFile)
}

func (a *App) oauthError(what string, err error) error {
	return &Error{Code: CodeInternal, Msg: "The OAuth file " + what + ": " + a.Sys.Scrub(err.Error())}
}

// loadOAuth reads oauth.json. A missing file is nothing registered; a
// damaged one is an error, never an empty list, since saving over it would
// revoke every grant without anyone asking.
func (a *App) loadOAuth() (*oauthDoc, error) {
	path := a.OAuthPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &oauthDoc{Clients: []OAuthClient{}, Grants: []storedGrant{}}, nil
	}
	if err != nil {
		return nil, a.oauthError("could not be read", err)
	}
	var doc *oauthDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, a.oauthError("is damaged", fmt.Errorf("%s: %w", path, err))
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, a.oauthError("is damaged", fmt.Errorf("%s: unexpected data after the JSON value", path))
	}
	if doc == nil || doc.Clients == nil || doc.Grants == nil {
		return nil, a.oauthError("is damaged", fmt.Errorf("%s: it holds no client or grant list", path))
	}
	clients := map[string]bool{}
	for i, c := range doc.Clients {
		idOK := oauthClientIDRe.MatchString(c.ID)
		if c.Metadata {
			idOK = CheckClientMetadataURL(c.ID) == nil
		}
		if !idOK || clients[c.ID] || CheckOAuthClient(c.Name, c.URI, c.RedirectURIs) != nil || c.RegisteredAt.IsZero() {
			return nil, a.oauthError("is damaged", fmt.Errorf("%s: client %d is not valid", path, i+1))
		}
		clients[c.ID] = true
	}
	grants := map[string]bool{}
	for i, g := range doc.Grants {
		if !oauthGrantIDRe.MatchString(g.ID) || grants[g.ID] || !clients[g.ClientID] ||
			(g.Role != KeyRoleAdmin && g.Role != KeyRoleViewer) || g.ApprovedBy == "" || g.Resource == "" ||
			!keyHashRe.MatchString(g.AccessHash) || !keyHashRe.MatchString(g.RefreshHash) ||
			g.CreatedAt.IsZero() || g.AccessExpiresAt.IsZero() || g.RefreshExpiresAt.IsZero() || g.Retired == nil || len(g.Retired) > oauthRetired {
			return nil, a.oauthError("is damaged", fmt.Errorf("%s: grant %d is not valid", path, i+1))
		}
		for _, h := range g.Retired {
			if !keyHashRe.MatchString(h) {
				return nil, a.oauthError("is damaged", fmt.Errorf("%s: grant %d is not valid", path, i+1))
			}
		}
		grants[g.ID] = true
	}
	return doc, nil
}

// saveOAuth replaces oauth.json atomically, private to root. Called with
// the change lock held.
func (a *App) saveOAuth(doc *oauthDoc) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := fileutil.WriteAtomic(a.OAuthPath(), append(data, '\n'), 0o600); err != nil {
		return a.oauthError("could not be written", err)
	}
	return nil
}

// prune drops grants whose refresh token has expired or that are older than
// OAuthGrantLife, then clients with no
// grant: one that never had one a day after it registered, one whose grants
// are gone once it has been unused as long as a refresh token lasts.
func (d *oauthDoc) prune(now time.Time) {
	live := d.Grants[:0]
	used := map[string]bool{}
	for _, g := range d.Grants {
		if now.Before(g.RefreshExpiresAt) && now.Before(g.expires()) {
			live = append(live, g)
			used[g.ClientID] = true
		}
	}
	d.Grants = live
	clients := d.Clients[:0]
	for _, c := range d.Clients {
		switch {
		case used[c.ID]:
		case c.LastUsedAt == nil && now.Sub(c.RegisteredAt) >= oauthUnusedClient:
			continue
		case c.LastUsedAt != nil && now.Sub(*c.LastUsedAt) >= oauthIdleClient:
			continue
		}
		clients = append(clients, c)
	}
	d.Clients = clients
}

func (d *oauthDoc) client(id string) *OAuthClient {
	for i := range d.Clients {
		if d.Clients[i].ID == id {
			return &d.Clients[i]
		}
	}
	return nil
}

// changeOAuth runs fn on the stored document under the change lock and
// saves it when fn says so. Not audited: the callers that are changes a
// person makes go through App.change themselves.
func (a *App) changeOAuth(ctx context.Context, now time.Time, fn func(*oauthDoc) (save bool, err error)) error {
	unlock, err := a.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return a.changeOAuthLocked(now, fn)
}

func (a *App) changeOAuthLocked(now time.Time, fn func(*oauthDoc) (bool, error)) error {
	doc, err := a.loadOAuth()
	if err != nil {
		return err
	}
	before := len(doc.Grants) + len(doc.Clients)
	doc.prune(now)
	save, ferr := fn(doc)
	if save || len(doc.Grants)+len(doc.Clients) != before {
		if err := a.saveOAuth(doc); err != nil {
			return err
		}
	}
	return ferr
}

// --- validation ---

// printableASCII reports whether s has only printable ASCII and no space:
// what a URL that a person may be shown and that is compared byte for byte
// needs.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// CheckRedirectURI accepts what the MCP authorization spec allows: https,
// or plain http to this machine (127.0.0.1, [::1] or localhost). No
// fragment, no credentials, no private-use scheme.
func CheckRedirectURI(raw string) error {
	if raw == "" || len(raw) > MaxOAuthURI || !printableASCII(raw) || strings.Contains(raw, "#") {
		return errors.New("a redirect URI must be an absolute URL without spaces or a fragment, at most 2000 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return fmt.Errorf("redirect URI %q is not an absolute URL without credentials", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !system.IsLoopbackHost(u.Hostname()) {
			return fmt.Errorf("redirect URI %q must use https; plain http is allowed only to 127.0.0.1, [::1] or localhost", raw)
		}
	default:
		return fmt.Errorf("redirect URI %q must use https, or http to 127.0.0.1, [::1] or localhost", raw)
	}
	return nil
}

// loopbackRedirect reports whether raw is an http redirect to this machine,
// whose port the client may choose afresh for each request (OAuth 2.1,
// "Loopback Interface Redirection").
func loopbackRedirect(u *url.URL) bool {
	return u.Scheme == "http" && system.IsLoopbackHost(u.Hostname())
}

// MatchRedirectURI returns the registered redirect URI that presented
// matches: the same string exactly, or for an http redirect to this machine
// the same in everything but the port. Nothing else, so a code can only go
// where the client registered.
func MatchRedirectURI(registered []string, presented string) bool {
	if CheckRedirectURI(presented) != nil {
		return false
	}
	p, _ := url.Parse(presented)
	for _, r := range registered {
		if r == presented {
			return true
		}
		u, err := url.Parse(r)
		if err != nil || !loopbackRedirect(u) || !loopbackRedirect(p) {
			continue
		}
		if u.Hostname() == p.Hostname() && u.EscapedPath() == p.EscapedPath() && u.RawQuery == p.RawQuery && u.ForceQuery == p.ForceQuery {
			return true
		}
	}
	return false
}

// CheckClientName accepts a name a person can be shown: 1-100 characters
// after trimming, with no control or invisible formatting character (no
// right-to-left override to disguise it).
func CheckClientName(name string) error {
	if !utf8.ValidString(name) || strings.TrimSpace(name) != name || name == "" || utf8.RuneCountInString(name) > MaxOAuthClientName {
		return errors.New("client_name must be 1-100 characters without leading or trailing spaces")
	}
	for _, r := range name {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("client_name may not hold control or formatting characters")
		}
	}
	return nil
}

// CheckClientURI accepts an empty client_uri or an https URL (http only to
// this machine) without credentials.
func CheckClientURI(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if len(raw) > MaxOAuthURI || !printableASCII(raw) || err != nil || u.User != nil || u.Host == "" ||
		!(u.Scheme == "https" || (u.Scheme == "http" && system.IsLoopbackHost(u.Hostname()))) {
		return errors.New("client_uri must be an https URL without credentials")
	}
	return nil
}

// CheckOAuthClient checks what a client registers: its name, its home page
// and 1-10 redirect URIs.
func CheckOAuthClient(name, uri string, redirects []string) error {
	if err := CheckClientName(name); err != nil {
		return err
	}
	if err := CheckClientURI(uri); err != nil {
		return err
	}
	if len(redirects) == 0 || len(redirects) > MaxOAuthRedirects {
		return fmt.Errorf("redirect_uris must list 1-%d URIs", MaxOAuthRedirects)
	}
	total := 0
	for _, r := range redirects {
		if err := CheckRedirectURI(r); err != nil {
			return err
		}
		total += len(r)
	}
	if total > MaxOAuthRedirectBytes {
		return fmt.Errorf("redirect_uris may hold at most %d characters together", MaxOAuthRedirectBytes)
	}
	return nil
}

// CheckClientMetadataURL accepts a client id that is the URL of a client
// metadata document: https, port 443, with a path, no dot segments, query,
// fragment or credentials, at most 2000 characters.
func CheckClientMetadataURL(raw string) error {
	if len(raw) > MaxOAuthURI || !printableASCII(raw) || strings.ContainsAny(raw, "#?") {
		return errors.New("a client id URL must be at most 2000 characters, without query or fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Hostname() == "" ||
		(u.Port() != "" && u.Port() != "443") || u.Path == "" || u.Path == "/" {
		return errors.New("a client id URL must be https on the standard port, with a path and no credentials")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return errors.New("a client id URL may not hold . or .. segments")
		}
	}
	return nil
}

// --- clients ---

// OAuthClientInput is what a client registers.
type OAuthClientInput struct {
	Name, URI    string
	RedirectURIs []string
}

// RegisterOAuthClient stores a new public client and returns it. When the
// list is full, the oldest client that never completed an authorization (and
// registered more than ten minutes ago, so none in the middle of one) makes
// room; clients with a grant are never dropped for a newcomer.
func (a *App) RegisterOAuthClient(ctx context.Context, in OAuthClientInput, now time.Time) (OAuthClient, error) {
	if err := CheckOAuthClient(in.Name, in.URI, in.RedirectURIs); err != nil {
		return OAuthClient{}, invalid("%s", err.Error())
	}
	now = now.UTC().Truncate(time.Second)
	var out OAuthClient
	err := a.changeOAuth(ctx, now, func(d *oauthDoc) (bool, error) {
		if len(d.Clients) >= MaxOAuthClients {
			// Room is made by dropping the client without a grant that was
			// active longest ago; one registered in the last 10 minutes is
			// left alone, as its person may be approving it now.
			granted := map[string]bool{}
			for _, g := range d.Grants {
				granted[g.ClientID] = true
			}
			active := func(c OAuthClient) time.Time {
				if c.LastUsedAt != nil {
					return *c.LastUsedAt
				}
				return c.RegisteredAt
			}
			oldest := -1
			for i, c := range d.Clients {
				if !granted[c.ID] && now.Sub(c.RegisteredAt) >= 10*time.Minute &&
					(oldest < 0 || active(c).Before(active(d.Clients[oldest]))) {
					oldest = i
				}
			}
			if oldest < 0 {
				return false, &OAuthError{Code: "temporarily_unavailable", Desc: fmt.Sprintf("diskyard already has %d registered apps, the most it keeps. An admin can revoke apps no longer used.", MaxOAuthClients)}
			}
			d.Clients = append(d.Clients[:oldest:oldest], d.Clients[oldest+1:]...)
		}
		id := ""
		for id == "" || d.client(id) != nil {
			var err error
			if id, err = randomText(15); err != nil {
				return false, err
			}
		}
		out = OAuthClient{ID: id, Name: in.Name, URI: in.URI, RedirectURIs: append([]string{}, in.RedirectURIs...), RegisteredAt: now}
		d.Clients = append(d.Clients, out)
		return true, nil
	})
	if err != nil {
		return OAuthClient{}, err
	}
	return out, nil
}

// LookupOAuthClient returns the registered client with this id. ok is false
// for none (or one already expired).
func (a *App) LookupOAuthClient(id string, now time.Time) (OAuthClient, bool, error) {
	doc, err := a.loadOAuth()
	if err != nil {
		return OAuthClient{}, false, err
	}
	doc.prune(now)
	if c := doc.client(id); c != nil {
		return *c, true, nil
	}
	return OAuthClient{}, false, nil
}

// --- grants ---

func oauthTarget(name, role string) string { return name + " (" + role + ")" }

// ApproveOAuth records that the person in ctx approved client for role.
// It is the audited change; the grant itself is stored when the client
// redeems the code. It refuses when there are already MaxOAuthGrants.
func (a *App) ApproveOAuth(ctx context.Context, clientName, role string, now time.Time) error {
	_, err := a.change(ctx, "oauth.approve", oauthTarget(clientName, role), false, func(context.Context) (Result, error) {
		if role != KeyRoleAdmin && role != KeyRoleViewer {
			return Result{}, invalid("The role must be viewer or admin.")
		}
		return Result{}, a.changeOAuthLocked(now, func(d *oauthDoc) (bool, error) {
			if len(d.Grants) >= MaxOAuthGrants {
				return false, invalid("There are already %d connected apps, the most diskyard keeps. Revoke one you no longer use first.", MaxOAuthGrants)
			}
			return false, nil
		})
	})
	return err
}

// OAuthGrantInput is what a redeemed code turns into.
type OAuthGrantInput struct {
	Client     OAuthClient
	Role       string
	ApprovedBy string
	Resource   string
}

func newOAuthToken(prefix string) (string, string, error) {
	secret, err := randomText(32)
	if err != nil {
		return "", "", err
	}
	tok := prefix + secret
	h := hashKey(tok)
	return tok, hex.EncodeToString(h[:]), nil
}

// issue gives g a new access and refresh token, retiring the refresh token
// it had. g.CreatedAt must be set: no token lasts past the grant's life.
func (g *storedGrant) issue(now time.Time) (OAuthTokens, error) {
	access, ah, err := newOAuthToken(OAuthAccessPrefix)
	if err != nil {
		return OAuthTokens{}, err
	}
	refresh, rh, err := newOAuthToken(OAuthRefreshPrefix)
	if err != nil {
		return OAuthTokens{}, err
	}
	if g.RefreshHash != "" {
		g.Retired = append(g.Retired, g.RefreshHash)
		if len(g.Retired) > oauthRetired {
			g.Retired = g.Retired[len(g.Retired)-oauthRetired:]
		}
	}
	// Neither token outlives the grant itself.
	end := g.expires()
	accessEnd, refreshEnd := now.Add(OAuthAccessLife), now.Add(OAuthRefreshIdle)
	if accessEnd.After(end) {
		accessEnd = end
	}
	if refreshEnd.After(end) {
		refreshEnd = end
	}
	g.AccessHash, g.AccessExpiresAt = ah, accessEnd
	g.RefreshHash, g.RefreshExpiresAt = rh, refreshEnd
	return OAuthTokens{Access: access, Refresh: refresh, ExpiresIn: int(accessEnd.Sub(now) / time.Second), Role: g.Role, GrantID: g.ID}, nil
}

// CreateOAuthGrant stores a grant for a redeemed code and returns its first
// tokens. A client known by its metadata document is stored with it, so the
// grant has a name in the list.
func (a *App) CreateOAuthGrant(ctx context.Context, in OAuthGrantInput, now time.Time) (OAuthTokens, error) {
	now = now.UTC().Truncate(time.Second)
	var out OAuthTokens
	err := a.changeOAuth(ctx, now, func(d *oauthDoc) (bool, error) {
		c := d.client(in.Client.ID)
		switch {
		case c == nil && in.Client.Metadata:
			nc := in.Client
			nc.RegisteredAt = now
			d.Clients = append(d.Clients, nc)
			c = &d.Clients[len(d.Clients)-1]
		case c == nil:
			return false, &OAuthError{Code: "invalid_client", Desc: "This client is no longer registered; register it again."}
		case in.Client.Metadata:
			c.Name, c.URI, c.RedirectURIs = in.Client.Name, in.Client.URI, in.Client.RedirectURIs
		}
		if len(d.Grants) >= MaxOAuthGrants {
			return false, invalidGrant(fmt.Sprintf("There are already %d connected apps, the most diskyard keeps.", MaxOAuthGrants))
		}
		ids := map[string]bool{}
		for _, g := range d.Grants {
			ids[g.ID] = true
		}
		id := ""
		for id == "" || ids[id] {
			var err error
			if id, err = randomText(5); err != nil {
				return false, err
			}
		}
		c.LastUsedAt = &now
		g := storedGrant{ID: id, ClientID: c.ID, Role: in.Role, ApprovedBy: in.ApprovedBy, Resource: in.Resource,
			CreatedAt: now, LastUsedAt: &now, Retired: []string{}}
		var err error
		if out, err = g.issue(now); err != nil {
			return false, err
		}
		d.Grants = append(d.Grants, g)
		return true, nil
	})
	return out, err
}

// RefreshOAuth trades a refresh token for new tokens, and the old refresh
// token stops working. A refresh token that was already traded in (someone
// holds a copy) revokes its whole grant. clientID must be the grant's
// client, resource (when sent) its resource.
func (a *App) RefreshOAuth(ctx context.Context, refresh, clientID, resource string, now time.Time) (OAuthTokens, error) {
	now = now.UTC().Truncate(time.Second)
	if !WellFormedOAuthToken(refresh, OAuthRefreshPrefix) {
		return OAuthTokens{}, invalidGrant("The refresh token is not valid; it may have expired or been revoked.")
	}
	h := hashKey(refresh)
	// A grant past its life is pruned before it is looked up, so look
	// first, to tell the app why.
	aged := false
	if doc, err := a.loadOAuth(); err == nil {
		for _, g := range doc.Grants {
			if hashEqual(g.RefreshHash, h) && !now.Before(g.expires()) {
				aged = true
			}
		}
	}
	if aged {
		// Pruned and saved by this change.
		if err := a.changeOAuth(ctx, now, func(*oauthDoc) (bool, error) { return false, nil }); err != nil {
			return OAuthTokens{}, err
		}
		return OAuthTokens{}, invalidGrant(fmt.Sprintf("This app was approved more than %d days ago, the longest an approval lasts; connect the app again so a person can approve it.", int(OAuthGrantLife/(24*time.Hour))))
	}
	var out OAuthTokens
	var reused *storedGrant
	var reusedName string
	err := a.changeOAuth(ctx, now, func(d *oauthDoc) (bool, error) {
		cur, old := -1, -1
		for i, g := range d.Grants {
			if hashEqual(g.RefreshHash, h) {
				cur = i
			}
			for _, r := range g.Retired {
				if hashEqual(r, h) {
					old = i
				}
			}
		}
		if old >= 0 {
			g := d.Grants[old]
			reused = &g
			if c := d.client(g.ClientID); c != nil {
				reusedName = c.Name
			}
			d.Grants = append(d.Grants[:old:old], d.Grants[old+1:]...)
			return true, invalidGrant("This refresh token was already used, so it may have been copied; the app's access has been revoked. Connect the app again.")
		}
		if cur < 0 {
			return false, invalidGrant("The refresh token is not valid; it may have expired or been revoked.")
		}
		g := &d.Grants[cur]
		if g.ClientID != clientID {
			return false, invalidGrant("The refresh token was issued to another client.")
		}
		if resource != "" && resource != g.Resource {
			return false, &OAuthError{Code: "invalid_target", Desc: "The resource is not the one this grant was approved for."}
		}
		var err error
		if out, err = g.issue(now); err != nil {
			return false, err
		}
		g.LastUsedAt = &now
		if c := d.client(g.ClientID); c != nil {
			c.LastUsedAt = &now
		}
		return true, nil
	})
	if reused != nil {
		a.recordReuse(ctx, *reused, reusedName, "refresh token")
	}
	return out, err
}

// recordReuse writes the revocation a reused code or refresh token caused
// to the audit log and the server log, as the token's actor.
func (a *App) recordReuse(ctx context.Context, g storedGrant, clientName, what string) {
	p := OAuthPrincipal{GrantID: g.ID, ClientName: clientName, Role: g.Role, ApprovedBy: g.ApprovedBy}
	a.logger().Printf("oauth: the %s of grant %s (%q) was used twice; the grant is revoked", what, g.ID, clientName)
	via := ActorFrom(ctx).Via
	a.RecordSession(WithActor(ctx, Actor{Name: p.Actor(), Via: via}), "oauth.reuse", oauthTarget(clientName, g.Role), "revoked")
}

// RevokeOAuthGrantReused revokes the grant a redeemed code made, when the
// code is presented again (OAuth 2.1: the tokens from a code used twice
// should be revoked).
func (a *App) RevokeOAuthGrantReused(ctx context.Context, grantID string, now time.Time) error {
	var gone *storedGrant
	var name string
	err := a.changeOAuth(ctx, now, func(d *oauthDoc) (bool, error) {
		for i, g := range d.Grants {
			if g.ID == grantID {
				gone = &g
				if c := d.client(g.ClientID); c != nil {
					name = c.Name
				}
				d.Grants = append(d.Grants[:i:i], d.Grants[i+1:]...)
				return true, nil
			}
		}
		return false, nil
	})
	if gone != nil {
		a.recordReuse(ctx, *gone, name, "authorization code")
	}
	return err
}

func hashEqual(stored string, h [32]byte) bool {
	b, err := hex.DecodeString(stored)
	return err == nil && subtle.ConstantTimeCompare(b, h[:]) == 1
}

// OAuth token states, from AuthenticateOAuth.
const (
	OAuthTokenUnknown = iota
	OAuthTokenOK
	OAuthTokenExpired
)

// AuthenticateOAuth looks up an access token, hashing it first and
// comparing with every grant's in constant time. It reads oauth.json on
// every request, so a grant revoked with the command line is refused at
// once. An expired token is told apart from an unknown one, so the client is
// told to refresh rather than counted as a guess.
func (a *App) AuthenticateOAuth(token string, now time.Time) (OAuthPrincipal, int, error) {
	if !WellFormedOAuthToken(token, OAuthAccessPrefix) {
		return OAuthPrincipal{}, OAuthTokenUnknown, nil
	}
	doc, err := a.loadOAuth()
	if err != nil {
		return OAuthPrincipal{}, OAuthTokenUnknown, err
	}
	h := hashKey(token)
	found := -1
	for i, g := range doc.Grants {
		if hashEqual(g.AccessHash, h) {
			found = i
		}
	}
	if found < 0 {
		return OAuthPrincipal{}, OAuthTokenUnknown, nil
	}
	g := doc.Grants[found]
	name := g.ClientID
	if c := doc.client(g.ClientID); c != nil {
		name = c.Name
	}
	p := OAuthPrincipal{GrantID: g.ID, ClientName: name, Role: g.Role, ApprovedBy: g.ApprovedBy, Resource: g.Resource}
	if !now.Before(g.AccessExpiresAt) || !now.Before(g.RefreshExpiresAt) || !now.Before(g.expires()) {
		return p, OAuthTokenExpired, nil
	}
	a.touchGrant(g, now)
	return p, OAuthTokenOK, nil
}

// touchGrant records the grant's last use, at most once a minute and never
// waiting for the change lock, as touchKey does for keys.
func (a *App) touchGrant(g storedGrant, now time.Time) {
	now = now.UTC().Truncate(time.Second)
	if g.LastUsedAt != nil && now.Sub(*g.LastUsedAt) < keyTouchEvery {
		return
	}
	a.touches.mu.Lock()
	if a.touches.last == nil {
		a.touches.last = map[string]time.Time{}
	}
	tk := "oauth:" + g.ID
	if t, ok := a.touches.last[tk]; ok && now.Sub(t) < keyTouchEvery {
		a.touches.mu.Unlock()
		return
	}
	a.touches.last[tk] = now
	a.touches.mu.Unlock()
	unlock, ok, err := a.Store.TryLock()
	if err != nil || !ok {
		if err != nil {
			a.logger().Printf("warning: the last use of OAuth grant %s could not be recorded: %s", g.ID, a.Sys.Scrub(err.Error()))
		}
		return
	}
	defer unlock()
	doc, err := a.loadOAuth()
	if err == nil {
		for i := range doc.Grants {
			if doc.Grants[i].ID == g.ID {
				doc.Grants[i].LastUsedAt = &now
				if c := doc.client(g.ClientID); c != nil {
					c.LastUsedAt = &now
				}
				err = a.saveOAuth(doc)
			}
		}
	}
	if err != nil {
		a.logger().Printf("warning: the last use of OAuth grant %s could not be recorded: %s", g.ID, err)
	}
}

// OAuthGrants lists the grants, newest first: every grant with all, else
// only those caller approved.
func (a *App) OAuthGrants(caller string, all bool, now time.Time) ([]OAuthGrant, error) {
	doc, err := a.loadOAuth()
	if err != nil {
		return nil, err
	}
	doc.prune(now)
	out := []OAuthGrant{}
	for _, g := range doc.Grants {
		if !all && g.ApprovedBy != caller {
			continue
		}
		gc := OAuthGrantClient{ID: g.ClientID}
		if c := doc.client(g.ClientID); c != nil {
			gc.Name, gc.URI = c.Name, c.URI
		}
		out = append(out, OAuthGrant{ID: g.ID, Client: gc, Role: g.Role, ApprovedBy: g.ApprovedBy, Resource: g.Resource,
			CreatedAt: g.CreatedAt, LastUsedAt: g.LastUsedAt})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// RevokeOAuthGrant removes a grant: any with all, else only one caller
// approved (another's is not found, so its existence is not revealed). Its
// tokens stop working at once.
func (a *App) RevokeOAuthGrant(ctx context.Context, id, caller string, all bool, now time.Time) error {
	target := id
	if doc, err := a.loadOAuth(); err == nil {
		for _, g := range doc.Grants {
			if g.ID == id && (all || g.ApprovedBy == caller) {
				name := g.ClientID
				if c := doc.client(g.ClientID); c != nil {
					name = c.Name
				}
				target = oauthTarget(name, g.Role)
			}
		}
	}
	_, err := a.change(ctx, "oauth.revoke", target, false, func(context.Context) (Result, error) {
		return Result{}, a.changeOAuthLocked(now, func(d *oauthDoc) (bool, error) {
			for i, g := range d.Grants {
				if g.ID == id && (all || g.ApprovedBy == caller) {
					d.Grants = append(d.Grants[:i:i], d.Grants[i+1:]...)
					return true, nil
				}
			}
			return false, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no connected app %q.", id)}
		})
	})
	return err
}

// RevokeOAuthGrantsApprovedBy revokes every grant approver approved, each
// audited as oauth.revoke, and returns how many went. Used when the admin
// password changes: what was approved with the old one must not outlive it.
func (a *App) RevokeOAuthGrantsApprovedBy(ctx context.Context, approver string, now time.Time) (int, error) {
	grants, err := a.OAuthGrants(approver, false, now)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, g := range grants {
		err := a.RevokeOAuthGrant(ctx, g.ID, approver, false, now)
		var ae *Error
		switch {
		case err == nil:
			n++
		case errors.As(err, &ae) && ae.Code == CodeNotFound:
			// Revoked meanwhile, by someone else.
		default:
			return n, err
		}
	}
	return n, nil
}
