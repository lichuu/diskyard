package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const flagDeclarativeLock = "declarative_lock"

// ErrDeclarative is matched (errors.Is) by every refusal to change an object
// that a declarative config file manages.
var ErrDeclarative = errors.New("managed by a declarative config file")

// DeclarativeLock records what the declarative config file applied at startup
// manages. Those objects are changed by editing the file: the web API, MCP and
// the CLI refuse to change them, because the next start would undo the change
// (or, for an object the file leaves out with prune on, delete it).
type DeclarativeLock struct {
	// Source is the file's path, named in every refusal.
	Source string `json:"source"`
	// Prune makes the file the whole truth: every share, job, alert route
	// and remote mount is managed, including ones it does not list.
	Prune        bool     `json:"prune,omitempty"`
	Shares       []string `json:"shares,omitempty"` // names (case-insensitive)
	Jobs         []string `json:"jobs,omitempty"`   // ids
	AlertRoutes  []string `json:"alertRoutes,omitempty"`
	RemoteMounts []string `json:"remoteMounts,omitempty"`
}

// DeclarativeError says which object is managed and by which file.
type DeclarativeError struct {
	Kind, Name, Source string
}

func (e *DeclarativeError) Error() string {
	return fmt.Sprintf("%s %q is managed by the declarative config file %s: change it there and restart diskyard (a change made here would be undone at the next start)", e.Kind, e.Name, e.Source)
}

func (e *DeclarativeError) Is(target error) bool { return target == ErrDeclarative }

type declarativeApplyKey struct{}

// WithDeclarativeApply marks ctx as the declarative reconciler itself, which
// is the one writer allowed to change managed objects.
func WithDeclarativeApply(ctx context.Context) context.Context {
	return context.WithValue(ctx, declarativeApplyKey{}, true)
}

func isDeclarativeApply(ctx context.Context) bool {
	v, _ := ctx.Value(declarativeApplyKey{}).(bool)
	return v
}

// SetDeclarativeLock records what a declarative file manages; nil clears it
// (the server was started without a file).
func (s *Store) SetDeclarativeLock(ctx context.Context, lock *DeclarativeLock) error {
	if lock == nil {
		return setMetaFlag(ctx, s.db, flagDeclarativeLock, "")
	}
	raw, err := json.Marshal(lock)
	if err != nil {
		return err
	}
	return setMetaFlag(ctx, s.db, flagDeclarativeLock, string(raw))
}

// GetDeclarativeLock returns the recorded lock; ok is false when no
// declarative file is in force.
func (s *Store) GetDeclarativeLock(ctx context.Context) (DeclarativeLock, bool, error) {
	return getDeclarativeLock(ctx, s.db)
}

func getDeclarativeLock(ctx context.Context, q sqlQueryRower) (DeclarativeLock, bool, error) {
	raw, err := getMetaFlag(ctx, q, flagDeclarativeLock)
	if err != nil || raw == "" {
		return DeclarativeLock{}, false, err
	}
	var lock DeclarativeLock
	if err := json.Unmarshal([]byte(raw), &lock); err != nil {
		return DeclarativeLock{}, false, fmt.Errorf("decode declarative lock: %w", err)
	}
	return lock, lock.Source != "", nil
}

// Kinds of declaratively managed objects, as named in refusals.
const (
	DeclShare       = "share"
	DeclJob         = "job"
	DeclAlertRoute  = "alert route"
	DeclRemoteMount = "remote folder"
)

func (l DeclarativeLock) manages(kind, name string) bool {
	if l.Prune {
		return true
	}
	var list []string
	fold := false
	switch kind {
	case DeclShare:
		list, fold = l.Shares, true
	case DeclJob:
		list = l.Jobs
	case DeclAlertRoute:
		list = l.AlertRoutes
	case DeclRemoteMount:
		list = l.RemoteMounts
	}
	return slices.ContainsFunc(list, func(v string) bool {
		if fold {
			return strings.EqualFold(v, name)
		}
		return v == name
	})
}

// CheckDeclarative refuses a change to the object kind/name when a
// declarative config file manages it. The declarative reconciler itself
// (WithDeclarativeApply) is always allowed.
func (s *Store) CheckDeclarative(ctx context.Context, kind, name string) error {
	return checkDeclarative(ctx, s.db, kind, name)
}

func checkDeclarative(ctx context.Context, q sqlQueryRower, kind, name string) error {
	if isDeclarativeApply(ctx) {
		return nil
	}
	lock, ok, err := getDeclarativeLock(ctx, q)
	if err != nil || !ok {
		return err
	}
	if lock.manages(kind, name) {
		return &DeclarativeError{Kind: kind, Name: name, Source: lock.Source}
	}
	return nil
}

func (s *Store) declarativeAllowsTx(ctx context.Context, q sqlQueryRower, shareName string) error {
	return checkDeclarative(ctx, q, DeclShare, shareName)
}
