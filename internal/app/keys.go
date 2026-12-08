package app

// API keys: named bearer tokens for the HTTP API and MCP over HTTP. Only the
// SHA-256 of a key is stored; the key itself is shown once, when it is made.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/fileutil"
	"diskyard/internal/model"
)

// Key roles: the two the web sessions have, and monitor, which may read
// only GET /api/health and /metrics (for Prometheus, Gatus, Uptime Kuma).
const (
	KeyRoleAdmin   = "admin"
	KeyRoleViewer  = "viewer"
	KeyRoleMonitor = "monitor"
)

// validKeyRole reports whether role is one a key may have.
func validKeyRole(role string) bool {
	return role == KeyRoleAdmin || role == KeyRoleViewer || role == KeyRoleMonitor
}

const (
	// MaxKeys caps how many keys there may be.
	MaxKeys = 32
	// KeyPrefix starts every key, so one pasted somewhere it should not be
	// is easy to recognise and to search for.
	KeyPrefix = "dy_"
	keysFile  = "keys.json"
	// keyShownChars is how much of a key the list shows: "dy_" and 7
	// characters, 35 of its 256 random bits.
	keyShownChars = len(KeyPrefix) + 7
	// keyTouchEvery is the least time between two writes of one key's
	// lastUsedAt, so reads do not cause a write per request.
	keyTouchEvery = time.Minute
)

// keyEncoding is lower-case base32 without padding: letters and the digits
// 2-7 only, so no 0/O or 1/l to confuse, and nothing a URL or a shell would
// treat specially.
var keyEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

var (
	keyIDRe   = regexp.MustCompile(`^[a-z2-7]{8}$`)
	keyHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// storedKey is one entry of keys.json.
type storedKey struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Prefix     string     `json:"prefix"`
	Hash       string     `json:"hash"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

type keysDoc struct {
	Keys []storedKey `json:"keys"`
}

// KeyInfo is a key as it is listed: never its hash, never the key.
type KeyInfo struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	Prefix    string    `json:"prefix"`
	CreatedAt time.Time `json:"createdAt"`
	// LastUsedAt is null for a key never used. It is written at most once a
	// minute, so it can be up to a minute behind.
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

func (k storedKey) info() KeyInfo {
	return KeyInfo{ID: k.ID, Name: k.Name, Role: k.Role, Prefix: k.Prefix, CreatedAt: k.CreatedAt, LastUsedAt: k.LastUsedAt}
}

// keyTouches remembers, per key id, when this process last tried to write
// lastUsedAt, so a write that keeps failing is not tried on every request.
type keyTouches struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// KeysPath is keys.json beside the state file.
func (a *App) KeysPath() string {
	return filepath.Join(filepath.Dir(a.Store.Path), keysFile)
}

// keysError is the one message for a keys file that cannot be read or
// written; the path and parse position help the admin fix it.
func (a *App) keysError(what string, err error) error {
	return &Error{Code: CodeInternal, Msg: "The API keys file " + what + ": " + a.Sys.Scrub(err.Error())}
}

// loadKeys reads keys.json. A missing file is no keys; a damaged one is an
// error, never an empty list, since saving over it would revoke every key
// without anyone asking.
func (a *App) loadKeys() ([]storedKey, error) {
	path := a.KeysPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []storedKey{}, nil
	}
	if err != nil {
		return nil, a.keysError("could not be read", err)
	}
	var doc *keysDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, a.keysError("is damaged", fmt.Errorf("%s: %w", path, err))
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, a.keysError("is damaged", fmt.Errorf("%s: unexpected data after the JSON value", path))
	}
	if doc == nil || doc.Keys == nil {
		return nil, a.keysError("is damaged", fmt.Errorf("%s: it holds no key list", path))
	}
	ids := map[string]bool{}
	for i, k := range doc.Keys {
		if !keyIDRe.MatchString(k.ID) || ids[k.ID] || !model.ValidName(k.Name) ||
			!validKeyRole(k.Role) ||
			!strings.HasPrefix(k.Prefix, KeyPrefix) || !keyHashRe.MatchString(k.Hash) || k.CreatedAt.IsZero() {
			return nil, a.keysError("is damaged", fmt.Errorf("%s: entry %d is not a valid key", path, i+1))
		}
		ids[k.ID] = true
	}
	return doc.Keys, nil
}

// saveKeys replaces keys.json atomically, private to root. Called with the
// change lock held.
func (a *App) saveKeys(keys []storedKey) error {
	data, err := json.MarshalIndent(keysDoc{Keys: keys}, "", "  ")
	if err != nil {
		return err
	}
	if err := fileutil.WriteAtomic(a.KeysPath(), append(data, '\n'), 0o600); err != nil {
		return a.keysError("could not be written", err)
	}
	return nil
}

// Keys lists the keys by name.
func (a *App) Keys() ([]KeyInfo, error) {
	keys, err := a.loadKeys()
	if err != nil {
		return nil, err
	}
	out := make([]KeyInfo, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.info())
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func hashKey(key string) [32]byte { return sha256.Sum256([]byte(key)) }

func randomText(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return keyEncoding.EncodeToString(b), nil
}

// keyTarget is how a key appears in the audit log: its name and role, never
// the key or its hash. Neither can hold a space or a parenthesis.
func keyTarget(name, role string) string { return name + " (" + role + ")" }

// CreateKey makes a key called name with role (empty means viewer) and
// returns it. This is the only time the key exists outside the client: only
// its hash is kept.
func (a *App) CreateKey(ctx context.Context, name, role string) (string, KeyInfo, error) {
	if role == "" {
		role = KeyRoleViewer
	}
	var key string
	var info KeyInfo
	_, err := a.change(ctx, "key.create", keyTarget(name, role), false, func(context.Context) (Result, error) {
		if !model.ValidName(name) {
			return Result{}, invalid("A key name must be 1-63 characters: letters, digits, dot, dash or underscore, starting with a letter or digit.")
		}
		if !validKeyRole(role) {
			return Result{}, invalid("A key's role must be viewer, admin or monitor (reads only /api/health and /metrics).")
		}
		keys, err := a.loadKeys()
		if err != nil {
			return Result{}, err
		}
		if len(keys) >= MaxKeys {
			return Result{}, invalid("There are already %d API keys, the most diskyard keeps. Remove one you no longer use first.", MaxKeys)
		}
		ids := map[string]bool{}
		for _, k := range keys {
			if strings.EqualFold(k.Name, name) {
				return Result{}, invalid("An API key named %q already exists (names are case-insensitive).", k.Name)
			}
			ids[k.ID] = true
		}
		secret, err := randomText(32)
		if err != nil {
			return Result{}, err
		}
		id := ""
		for id == "" || ids[id] {
			if id, err = randomText(5); err != nil {
				return Result{}, err
			}
		}
		key = KeyPrefix + secret
		h := hashKey(key)
		k := storedKey{
			ID: id, Name: name, Role: role, Prefix: key[:keyShownChars],
			Hash: hex.EncodeToString(h[:]), CreatedAt: time.Now().UTC().Truncate(time.Second),
		}
		if err := a.saveKeys(append(keys, k)); err != nil {
			return Result{}, err
		}
		info = k.info()
		return Result{}, nil
	})
	if err != nil {
		return "", KeyInfo{}, err
	}
	return key, info, nil
}

// RevokeKey removes the key with this id.
func (a *App) RevokeKey(ctx context.Context, id string) error {
	return a.revokeKey(ctx, func(k storedKey) bool { return k.ID == id }, id)
}

// RevokeKeyNamed removes the key called name (case-insensitive), for the
// command line.
func (a *App) RevokeKeyNamed(ctx context.Context, name string) error {
	return a.revokeKey(ctx, func(k storedKey) bool { return strings.EqualFold(k.Name, name) }, name)
}

func (a *App) revokeKey(ctx context.Context, match func(storedKey) bool, asked string) error {
	// The audit target names the key and its role. They are looked up before
	// the lock only for that label; the removal itself reads the file again
	// under the lock.
	target := asked
	if keys, err := a.loadKeys(); err == nil {
		for _, k := range keys {
			if match(k) {
				target = keyTarget(k.Name, k.Role)
			}
		}
	}
	_, err := a.change(ctx, "key.revoke", target, false, func(context.Context) (Result, error) {
		keys, err := a.loadKeys()
		if err != nil {
			return Result{}, err
		}
		for i, k := range keys {
			if match(k) {
				return Result{}, a.saveKeys(append(keys[:i:i], keys[i+1:]...))
			}
		}
		return Result{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no API key %q.", asked)}
	})
	return err
}

// AuthenticateKey looks up a presented key. The presented text is hashed
// first and compared with every stored hash in constant time, so how long
// the lookup takes says nothing about how close a guess was. ok is false for
// no such key; an error means keys.json could not be read.
//
// A key that matches has its lastUsedAt brought up to date, at most once a
// minute; failing to record that never fails the request.
func (a *App) AuthenticateKey(presented string, now time.Time) (KeyInfo, bool, error) {
	keys, err := a.loadKeys()
	if err != nil {
		return KeyInfo{}, false, err
	}
	h := hashKey(presented)
	found := -1
	for i, k := range keys {
		stored, err := hex.DecodeString(k.Hash)
		if err == nil && subtle.ConstantTimeCompare(stored, h[:]) == 1 {
			found = i
		}
	}
	if found < 0 {
		return KeyInfo{}, false, nil
	}
	k := keys[found]
	a.touchKey(k, now)
	return k.info(), true, nil
}

// touchKey records that k was used at now, unless it was recorded or tried
// less than a minute ago. It never waits for the change lock: if a change
// holds it, the update is left for a later request.
func (a *App) touchKey(k storedKey, now time.Time) {
	now = now.UTC().Truncate(time.Second)
	if k.LastUsedAt != nil && now.Sub(*k.LastUsedAt) < keyTouchEvery {
		return
	}
	a.touches.mu.Lock()
	if a.touches.last == nil {
		a.touches.last = map[string]time.Time{}
	}
	if t, ok := a.touches.last[k.ID]; ok && now.Sub(t) < keyTouchEvery {
		a.touches.mu.Unlock()
		return
	}
	a.touches.last[k.ID] = now
	a.touches.mu.Unlock()

	unlock, ok, err := a.Store.TryLock()
	if err != nil {
		a.logger().Printf("warning: the last use of API key %q could not be recorded: %s", k.Name, a.Sys.Scrub(err.Error()))
		return
	}
	if !ok {
		return
	}
	defer unlock()
	keys, err := a.loadKeys()
	if err == nil {
		for i := range keys {
			if keys[i].ID == k.ID {
				keys[i].LastUsedAt = &now
				err = a.saveKeys(keys)
			}
		}
	}
	if err != nil {
		a.logger().Printf("warning: the last use of API key %q could not be recorded: %s", k.Name, err)
	}
}
