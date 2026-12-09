package app

// Share accounts for people who sign in. A person is a single sign-on
// session: the provider's issuer and subject, with the email and username as
// they were at that sign-in. people.json beside the state file holds one
// entry per link between a person and the one share user that is theirs, so
// they can set that account's password themselves and nobody has to hand a
// password over. The rules are in DESIGN.md, "Share accounts for people who
// sign in".

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/model"
	"diskyard/internal/system"
)

const (
	peopleFile = "people.json"
	// linkedBy says who made a link: the person themselves by setting a
	// password, or an admin naming the address.
	linkedBySelf  = "self"
	linkedByAdmin = "admin"
	// The two levels a share gives a person, as the API says them.
	accessRead  = "read"
	accessWrite = "write"
)

// Person is who the provider signed in. The admin password, API keys and
// OAuth app tokens are not people and have no share account of their own.
type Person struct {
	Issuer  string
	Subject string
	Email   string
	// Username is the preferred_username claim: the name a share account of
	// their own would be given.
	Username string
	// EmailVerified is what the provider said about the address. Only a
	// verified address takes a link an admin made by hand.
	EmailVerified bool
}

// personLink is one entry of people.json: a share user and the person it
// belongs to. Issuer and subject are empty until that person signs in; only
// an admin's link looks like that.
type personLink struct {
	User     string `json:"user"`
	Email    string `json:"email"`
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
	By       string `json:"by"`
	LinkedAt string `json:"linkedAt"`
	LastSeen string `json:"lastSeen"`
}

type peopleDoc struct {
	People []personLink `json:"people"`
}

// PersonInfo is the person field of a listed share user.
type PersonInfo struct {
	Email string `json:"email"`
	// SignedIn is false for an admin's link nobody has taken yet.
	SignedIn bool   `json:"signedIn"`
	LastSeen string `json:"lastSeen"`
}

// ListedUser is a share user as the user list shows it: what the host
// reports, plus the person the account belongs to when one does.
type ListedUser struct {
	system.User
	// Person is nil for a share user nobody has claimed.
	Person *PersonInfo `json:"person,omitempty"`
}

// MyAccount is what a person is told about their own share account: the
// linked share user or, without one, the name a new account would get and
// the reason none can be made, with the shares they could open using it.
type MyAccount struct {
	User      string          `json:"user"`
	Suggested string          `json:"suggested"`
	Blocked   string          `json:"blocked"`
	Host      string          `json:"host"`
	Shares    []MyShareAccess `json:"shares"`
}

// MyShareAccess is one share a person could open and what it gives them.
type MyShareAccess struct {
	Name    string `json:"name"`
	Comment string `json:"comment"`
	Access  string `json:"access"`
}

// PeoplePath is people.json beside the state file.
func (a *App) PeoplePath() string {
	return filepath.Join(filepath.Dir(a.Store.Path), peopleFile)
}

// peopleError is the one message for a file that cannot be read or written.
func (a *App) peopleError(what string, err error) error {
	return &Error{Code: CodeInternal, Msg: "The share account links file " + what + ": " + a.Sys.Scrub(err.Error())}
}

// stamp reports whether people.json can use s as a timestamp: "" for never,
// or a time in the one format the file is written in.
func stamp(s string) bool {
	if s == "" {
		return true
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// timeNow is the timestamp format of people.json: whole seconds in UTC, so a
// rewrite that would change nothing changes nothing.
func timeNow() string { return time.Now().UTC().Format(time.RFC3339) }

// loadPeople reads people.json. A missing file is no links; a damaged one is
// an error, never an empty list, since saving over it would unlink everyone.
func (a *App) loadPeople() ([]personLink, error) {
	path := a.PeoplePath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []personLink{}, nil
	}
	if err != nil {
		return nil, a.peopleError("could not be read", err)
	}
	var doc *peopleDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, a.peopleError("is damaged", fmt.Errorf("%s: %w", path, err))
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, a.peopleError("is damaged", fmt.Errorf("%s: unexpected data after the JSON value", path))
	}
	if doc == nil || doc.People == nil {
		return nil, a.peopleError("is damaged", fmt.Errorf("%s: it holds no link list", path))
	}
	users, emails, people := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, l := range doc.People {
		email := strings.ToLower(l.Email)
		// A share user has at most one person and a person at most one share
		// user, so a repeated name, address or identity is damage, not a link
		// to choose between. Two links an admin made by address only are not a
		// clash: neither has an identity yet.
		clash := people[l.Issuer+"\x00"+l.Subject]
		if !model.UserNameRe.MatchString(l.User) || !validEmail(l.Email) ||
			(l.By != linkedBySelf && l.By != linkedByAdmin) || l.LinkedAt == "" || !stamp(l.LinkedAt) ||
			!stamp(l.LastSeen) || users[l.User] || emails[email] || (l.Subject != "" && clash) {
			return nil, a.peopleError("is damaged", fmt.Errorf("%s: entry %d is not a valid link", path, i+1))
		}
		users[l.User], emails[email], people[l.Issuer+"\x00"+l.Subject] = true, true, true
	}
	return doc.People, nil
}

// savePeople replaces people.json atomically, private to root. Called with
// the change lock held.
func (a *App) savePeople(links []personLink) error {
	if links == nil {
		links = []personLink{}
	}
	data, err := json.MarshalIndent(peopleDoc{People: links}, "", "  ")
	if err != nil {
		return err
	}
	if err := fileutil.WriteAtomic(a.PeoplePath(), append(data, '\n'), 0o600); err != nil {
		return a.peopleError("could not be written", err)
	}
	return nil
}

// oidcIssuer is the issuer of the configured provider, "" when there is no
// single sign-on, in which case no link counts.
func (a *App) oidcIssuer() string {
	if o := a.Sys.Cfg.OIDC; o != nil {
		return o.Issuer
	}
	return ""
}

// livePeople returns the links that count: none from a provider other than
// the configured one, and, when the share user list could be read, none
// whose share user is gone. The links that do count are returned unchanged.
//
// shortcut: the second check needs the share user list, so a caller without
// one (a sign-in, which must not read Samba) only drops other providers'
// links; those stale entries are never matched anyway and go at the next
// write that does have the list.
func (a *App) livePeople(links []personLink, users []system.User) []personLink {
	issuer := a.oidcIssuer()
	names := make(map[string]bool, len(users))
	for _, u := range users {
		names[u.Name] = true
	}
	check := users != nil
	out := links[:0]
	for _, l := range links {
		if l.Issuer != "" && l.Issuer != issuer {
			continue
		}
		if check && !names[l.User] {
			continue
		}
		out = append(out, l)
	}
	return out
}

// linkOfPerson is the index of the link bound to p's issuer and subject, or
// -1. An address an admin linked is not theirs until they next sign in: see
// claimable.
func linkOfPerson(links []personLink, p Person) int {
	for i, l := range links {
		if l.Subject != "" && l.Issuer == p.Issuer && l.Subject == p.Subject {
			return i
		}
	}
	return -1
}

// claimable is the index of a link an admin made to p's address that no one
// has taken yet, or -1. Only an address the provider says is verified takes
// one, and only at a sign-in: taking it binds the subject, after which
// nothing else matches it.
func claimable(links []personLink, p Person) int {
	if !p.EmailVerified || p.Email == "" {
		return -1
	}
	for i, l := range links {
		if l.Subject == "" && strings.EqualFold(l.Email, p.Email) {
			return i
		}
	}
	return -1
}

// validEmail reports whether s is one email address, as an admin links a
// share user to the address their provider sends.
func validEmail(s string) bool {
	a, err := mail.ParseAddress(s)
	return err == nil && a.Address == s
}

// linkTarget is how a link appears in the audit log: the share user and the
// address it was made for, as a key's target carries its role.
func linkTarget(name, email string) string { return name + " (" + email + ")" }

// providerName labels the configured sign-in provider in a sentence.
func (a *App) providerName() string {
	if o := a.Sys.Cfg.OIDC; o != nil {
		return o.DisplayName()
	}
	return "single sign-on"
}

// shareHost is what a person types before a share's name: share_host when
// the config gives it, else this machine's host name.
func (a *App) shareHost() string {
	if h := a.Sys.Cfg.ShareHost; h != "" {
		return h
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "this server"
	}
	return host
}

// listUsers is the one place the share user list and the links meet: the
// host's list with each person on it. A links file that cannot be read is an
// error, never a user shown without their person.
func (a *App) listUsers(ctx context.Context) ([]ListedUser, error) {
	users, err := a.Sys.ListUsers(ctx)
	if err != nil {
		return nil, hostError(err)
	}
	links, err := a.loadPeople()
	if err != nil {
		return nil, err
	}
	byName := map[string]*PersonInfo{}
	for _, l := range a.livePeople(links, users) {
		byName[l.User] = &PersonInfo{Email: l.Email, SignedIn: l.Subject != "", LastSeen: l.LastSeen}
	}
	out := make([]ListedUser, 0, len(users))
	for _, u := range users {
		lu := ListedUser{User: u}
		if p := byName[u.Name]; p != nil {
			lu.Person = p
		}
		out = append(out, lu)
	}
	return out, nil
}

// MyShareAccount answers GET /api/me/share-account.
func (a *App) MyShareAccount(ctx context.Context, p Person) (MyAccount, error) {
	out := MyAccount{Host: a.shareHost(), Shares: []MyShareAccess{}}
	users, err := a.Sys.ListUsers(ctx)
	if err != nil {
		return MyAccount{}, hostError(err)
	}
	links, err := a.loadPeople()
	if err != nil {
		return MyAccount{}, err
	}
	links = a.livePeople(links, users)
	i := linkOfPerson(links, p)
	if i < 0 {
		name, err := a.suggestedName(ctx, p)
		var ae *Error
		if errors.As(err, &ae) && ae.Code == CodeInvalid {
			// No name, but nothing is wrong: the person is told why in
			// blocked, which is what the page shows.
			out.Blocked = ae.Msg
			return out, nil
		}
		if err != nil {
			return MyAccount{}, err
		}
		out.Suggested = name
		return out, nil
	}
	out.User = links[i].User
	st, err := a.load()
	if err != nil {
		return MyAccount{}, err
	}
	for _, sh := range st.Sorted() {
		if level := shareAccess(sh, out.User); level != "" {
			out.Shares = append(out.Shares, MyShareAccess{Name: sh.Name, Comment: sh.Comment, Access: level})
		}
	}
	return out, nil
}

// shareAccess is what one share gives a named user over SMB, or "" when it
// gives them nothing at all: a public share writes, a secure one reads unless
// the user is listed to write, a private one only when listed, at the level
// listed there.
func shareAccess(sh model.Share, user string) string {
	if !sh.SMB.Enabled {
		return ""
	}
	perm, listed := "", false
	for u, p := range sh.SMB.Users {
		if strings.EqualFold(u, user) {
			perm, listed = p, true
		}
	}
	switch sh.SMB.Access {
	case model.AccessPublic:
		return accessWrite
	case model.AccessSecure:
		if listed && perm == model.PermRW {
			return accessWrite
		}
		return accessRead
	case model.AccessPrivate:
		switch {
		case !listed:
			return ""
		case perm == model.PermRW:
			return accessWrite
		default:
			return accessRead
		}
	}
	return ""
}

// suggestedName is the name a person's own share account would be given: the
// preferred_username claim in lower case. The error it returns says why there
// is no name, in the words the person is shown, and asks for an admin's link
// instead; a host that could not be read is an error of its own.
func (a *App) suggestedName(ctx context.Context, p Person) (string, error) {
	name := strings.ToLower(strings.TrimSpace(p.Username))
	switch {
	case name == "":
		return "", invalid("%s did not send a user name, so diskyard cannot choose one for your share account. Ask an admin to link you to a share user.", a.providerName())
	case !model.UserNameRe.MatchString(name):
		return "", invalid("%q is not a name diskyard can use for a share account: at most 32 characters of lower-case letters, digits, dash or underscore, starting with a letter or underscore. Ask an admin to link you to a share user.", name)
	}
	// Never a name that is already taken: diskyard does not attach a person
	// to an account because the names happen to match, and useradd would
	// refuse it anyway.
	exists, err := a.Sys.UserExists(ctx, name)
	if err != nil {
		return "", hostError(err)
	}
	if exists {
		return "", invalid("There is already an account named %q on this host, so diskyard will not make a share user with that name. Ask an admin to link you to a share user.", name)
	}
	if err := a.checkLimits(ctx, nil, true); err != nil {
		return "", err
	}
	return name, nil
}

// SetMyPassword is a person setting the password of their own share account.
// The first time, the account and its link are made in one change; if the
// link cannot be saved, the account is removed again, so a share user is
// never left with nobody owning it. The password reaches no log and no error.
func (a *App) SetMyPassword(ctx context.Context, p Person, password string) error {
	// Read the links once outside the lock, only to decide which audit line
	// this is: user.add for an account made now, user.password for one that
	// is already theirs. Under the lock the links are read again and what is
	// there is what is changed.
	if name, err := a.accountOf(ctx, p); err != nil {
		return err
	} else if name != "" {
		return a.setPassword(ctx, name, password)
	}
	name, err := a.suggestedName(ctx, p)
	if err != nil {
		return err
	}
	return a.userChange(ctx, "user.add", name, func(ctx context.Context) error {
		users, links, err := a.peopleNow(ctx)
		if err != nil {
			return err
		}
		if i := linkOfPerson(links, p); i >= 0 {
			// The link appeared while the lock was held elsewhere: that
			// account is the one to change.
			return a.changePasswordNow(ctx, links[i].User, password)
		}
		if a.Limits.Users > 0 && len(users) >= a.Limits.Users {
			return invalid("This demo allows at most %d share users. Remove one to add another.", a.Limits.Users)
		}
		if err := a.Sys.AddUser(ctx, name, password); err != nil {
			return hostError(err)
		}
		now := timeNow()
		if err := a.savePeople(append(links, personLink{
			User: name, Email: p.Email, Issuer: p.Issuer, Subject: p.Subject,
			By: linkedBySelf, LinkedAt: now, LastSeen: now,
		})); err != nil {
			a.undoUser(ctx, name)
			return err
		}
		return nil
	})
}

// peopleNow is the share users and the links that count among them, read
// together so a link whose share user has gone is never acted on.
func (a *App) peopleNow(ctx context.Context) ([]system.User, []personLink, error) {
	users, err := a.Sys.ListUsers(ctx)
	if err != nil {
		return nil, nil, hostError(err)
	}
	links, err := a.loadPeople()
	if err != nil {
		return nil, nil, err
	}
	return users, a.livePeople(links, users), nil
}

// accountOf is the share user linked to p, "" when they have none. A link
// whose share user has gone does not count, so the person is offered a new
// account instead of a password change that cannot work.
func (a *App) accountOf(ctx context.Context, p Person) (string, error) {
	_, links, err := a.peopleNow(ctx)
	if err != nil {
		return "", err
	}
	if i := linkOfPerson(links, p); i >= 0 {
		return links[i].User, nil
	}
	return "", nil
}

// setPassword is the audit-wrapped form of setting one user's password.
func (a *App) setPassword(ctx context.Context, name, password string) error {
	return a.userChange(ctx, "user.password", name, func(ctx context.Context) error {
		return a.changePasswordNow(ctx, name, password)
	})
}

func (a *App) changePasswordNow(ctx context.Context, name, password string) error {
	if err := a.Sys.SetPassword(ctx, name, password); err != nil {
		return hostError(err)
	}
	return nil
}

// undoUser removes an account made moments ago, when the change that made it
// cannot be completed. The failure is logged; the error that caused it is
// what the caller sees.
func (a *App) undoUser(ctx context.Context, name string) {
	if err := a.Sys.DeleteUser(ctx, name); err != nil {
		a.logger().Printf("warning: share user %q was made but could not be linked, and could not be removed again: %s",
			name, a.Sys.Scrub(err.Error()))
	}
}

// LinkUser links an existing share user to an email address. The link has no
// subject until that person signs in; see DESIGN.md, "The link".
func (a *App) LinkUser(ctx context.Context, name, email string) error {
	email = strings.TrimSpace(email)
	if !validEmail(email) {
		return invalid("%q is not one email address.", email)
	}
	return a.userChange(ctx, "user.link", linkTarget(name, email), func(ctx context.Context) error {
		users, err := a.Sys.ListUsers(ctx)
		if err != nil {
			return hostError(err)
		}
		found := false
		for _, u := range users {
			if !strings.EqualFold(u.Name, name) {
				continue
			}
			if u.Unsupported {
				return invalid("%q is a name diskyard leaves alone, so it cannot be linked to a person.", u.Name)
			}
			// The name as the host has it, whatever case was typed.
			found, name = true, u.Name
		}
		if !found {
			return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no share user %q. Add it first, then link it.", name)}
		}
		links, err := a.loadPeople()
		if err != nil {
			return err
		}
		links = a.livePeople(links, users)
		for _, l := range links {
			switch {
			case strings.EqualFold(l.User, name):
				return invalid("Share user %q is already linked to %s. Remove that link first.", name, l.Email)
			case strings.EqualFold(l.Email, email):
				return invalid("%s is already linked to share user %q. Remove that link first.", email, l.User)
			}
		}
		return a.savePeople(append(links, personLink{User: name, Email: email, By: linkedByAdmin, LinkedAt: timeNow()}))
	})
}

// UnlinkUser removes the link to a share user, leaving the share user as it
// is: their password keeps working.
func (a *App) UnlinkUser(ctx context.Context, name string) error {
	// The address is looked up before the lock for the audit line only; the
	// removal reads the file again under the lock.
	target := name
	if links, err := a.loadPeople(); err == nil {
		for _, l := range links {
			if strings.EqualFold(l.User, name) {
				target = linkTarget(l.User, l.Email)
			}
		}
	}
	return a.userChange(ctx, "user.unlink", target, func(ctx context.Context) error {
		links, err := a.loadPeople()
		if err != nil {
			return err
		}
		for i, l := range links {
			if strings.EqualFold(l.User, name) {
				return a.savePeople(append(links[:i:i], links[i+1:]...))
			}
		}
		return &Error{Code: CodeNotFound, Msg: fmt.Sprintf("No one is linked to share user %q.", name)}
	})
}

// NoteSignIn is a single sign-on sign-in: it binds an address an admin linked
// to the person signing in, and brings the address and the last sign-in of a
// person's own link up to date. Failing to write the file never fails the
// sign-in; the caller logs what this returns.
func (a *App) NoteSignIn(ctx context.Context, p Person) error {
	if p.Subject == "" {
		return nil
	}
	unlock, err := a.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	links, err := a.loadPeople()
	if err != nil {
		return err
	}
	links = a.livePeople(links, nil)
	i := linkOfPerson(links, p)
	if i < 0 {
		// No link of their own: an address an admin linked becomes theirs.
		if i = claimable(links, p); i < 0 {
			return nil
		}
		links[i].Issuer, links[i].Subject = p.Issuer, p.Subject
	}
	l := &links[i]
	// The address follows the provider, unless another link already holds
	// the new one: two links to one address would be a damaged file.
	if p.Email != "" && validEmail(p.Email) {
		taken := false
		for j, o := range links {
			taken = taken || (j != i && strings.EqualFold(o.Email, p.Email))
		}
		if !taken {
			l.Email = p.Email
		}
	}
	l.LastSeen = timeNow()
	return a.savePeople(links)
}

// removeLink drops the link of a share user that is being deleted. It is not
// worth failing the deletion for: a link whose share user is gone counts
// nowhere and is dropped at the next write.
func (a *App) removeLink(ctx context.Context, name string) {
	links, err := a.loadPeople()
	if err != nil {
		a.logger().Printf("warning: the link to share user %q could not be removed: %s", name, a.Sys.Scrub(err.Error()))
		return
	}
	kept := make([]personLink, 0, len(links))
	for _, l := range links {
		if !strings.EqualFold(l.User, name) {
			kept = append(kept, l)
		}
	}
	if len(kept) == len(links) {
		return
	}
	if err := a.savePeople(kept); err != nil {
		a.logger().Printf("warning: the link to share user %q could not be removed: %s", name, a.Sys.Scrub(err.Error()))
	}
}
