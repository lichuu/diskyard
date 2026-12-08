package app

// Web Push: browsers and the installed app subscribe; every alert diskyard
// sends goes to them too. The VAPID key is made on first use and kept in
// the state directory; the subscriptions are kept beside it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"diskyard/internal/alert"
	"diskyard/internal/fileutil"
	"diskyard/internal/push"
)

const (
	// MaxPushSubscriptions caps how many browsers may subscribe.
	MaxPushSubscriptions = 20
	pushFile             = "push.json"
	vapidFile            = "push-vapid.key"
	// maxPushLabel bounds the label a browser sends, in characters.
	maxPushLabel = 80
	// pushRecordWait is how long recording the outcome of a send waits for
	// the change lock before giving up until the next send.
	pushRecordWait = 30 * time.Second
)

// pushState is App's share of Web Push.
type pushState struct {
	mu  sync.Mutex
	key *push.Key
	// wait replaces the pause between attempts (tests).
	wait func(time.Duration) <-chan time.Time
}

// storedPush is one entry of push.json.
type storedPush struct {
	ID       string `json:"id"`
	Endpoint string `json:"endpoint"`
	P256DH   string `json:"p256dh"`
	Auth     string `json:"auth"`
	Label    string `json:"label"`
	// Owner is who subscribed, as the audit log names them.
	Owner       string     `json:"owner"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastOK      *time.Time `json:"lastOk"`
	LastError   string     `json:"lastError"`
	LastErrorAt *time.Time `json:"lastErrorAt"`
}

type pushDoc struct {
	Subscriptions []storedPush `json:"subscriptions"`
}

// PushSubscription is a subscription as it is listed: never its endpoint or
// keys.
type PushSubscription struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Owner is who subscribed ("admin", "sub:... <email>", "key:<name>");
	// Mine is whether that is the caller.
	Owner     string     `json:"owner"`
	Mine      bool       `json:"mine"`
	CreatedAt time.Time  `json:"createdAt"`
	LastOK    *time.Time `json:"lastOk"`
	// LastError is why the last send failed; "" when it did not.
	LastError   string     `json:"lastError"`
	LastErrorAt *time.Time `json:"lastErrorAt"`
}

func (p storedPush) view(caller string) PushSubscription {
	return PushSubscription{ID: p.ID, Label: p.Label, Owner: p.Owner, Mine: p.Owner == caller, CreatedAt: p.CreatedAt,
		LastOK: p.LastOK, LastError: p.LastError, LastErrorAt: p.LastErrorAt}
}

// PushView is GET /api/push.
type PushView struct {
	Available bool `json:"available"`
	// PublicKey is the VAPID public key for pushManager.subscribe's
	// applicationServerKey: the uncompressed point in base64url; "" when
	// not available.
	PublicKey     string             `json:"publicKey"`
	Subscriptions []PushSubscription `json:"subscriptions"`
}

// PushPath is push.json beside the state file; VAPIDPath the key.
func (a *App) PushPath() string  { return filepath.Join(a.stateDir(), pushFile) }
func (a *App) VAPIDPath() string { return filepath.Join(a.stateDir(), vapidFile) }

func (a *App) pushError(what string, err error) error {
	return &Error{Code: CodeInternal, Msg: "The notification subscriptions file " + what + ": " + a.Sys.Scrub(err.Error())}
}

var errPushOff = &Error{Code: CodeInvalid, Msg: "Notifications are not available here."}

// vapidKey returns the VAPID key, making it the first time: a P-256 key in
// a PKCS #8 PEM file, mode 0600, created atomically and never replaced. A
// damaged or loose file is an error, never a new key: a new key would
// silently stop every browser's subscription.
func (a *App) vapidKey() (*push.Key, error) {
	a.push.mu.Lock()
	defer a.push.mu.Unlock()
	if a.push.key != nil {
		return a.push.key, nil
	}
	path := a.VAPIDPath()
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		k, err := push.GenerateKey()
		if err != nil {
			return nil, &Error{Code: CodeInternal, Msg: "Could not make the notification key: " + err.Error()}
		}
		data, err := k.MarshalPEM()
		if err != nil {
			return nil, &Error{Code: CodeInternal, Msg: "Could not make the notification key: " + err.Error()}
		}
		switch err := fileutil.CreateAtomic(path, data, 0o600); {
		case err == nil:
			a.logger().Printf("push: made the notification (VAPID) key %s", a.Sys.Scrub(path))
			a.push.key = k
			return k, nil
		case !errors.Is(err, os.ErrExist):
			return nil, &Error{Code: CodeInternal, Msg: "Could not save the notification key: " + a.Sys.Scrub(err.Error())}
		}
		// Another process made it first: read that one.
	}
	text, err := fileutil.ReadSecret("the notification key", path)
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: a.Sys.Scrub(err.Error())}
	}
	k, err := push.ParseKey([]byte(text))
	if err != nil {
		return nil, &Error{Code: CodeInternal, Msg: fmt.Sprintf("The notification key %s is damaged: %s. Move it aside to make a new one; every browser must then turn notifications on again.", a.Sys.Scrub(path), err)}
	}
	a.push.key = k
	return k, nil
}

// loadPush reads push.json. A missing file is no subscriptions; a damaged
// one is an error, never an empty list.
func (a *App) loadPush() ([]storedPush, error) {
	path := a.PushPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []storedPush{}, nil
	}
	if err != nil {
		return nil, a.pushError("could not be read", err)
	}
	var doc *pushDoc
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, a.pushError("is damaged", fmt.Errorf("%s: %w", path, err))
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, a.pushError("is damaged", fmt.Errorf("%s: unexpected data after the JSON value", path))
	}
	if doc == nil || doc.Subscriptions == nil {
		return nil, a.pushError("is damaged", fmt.Errorf("%s: it holds no subscription list", path))
	}
	ids := map[string]bool{}
	for i, p := range doc.Subscriptions {
		_, _, kerr := push.DecodeKeys(p.P256DH, p.Auth)
		_, eerr := push.CheckEndpoint(p.Endpoint)
		if !keyIDRe.MatchString(p.ID) || ids[p.ID] || kerr != nil || eerr != nil || p.CreatedAt.IsZero() {
			return nil, a.pushError("is damaged", fmt.Errorf("%s: entry %d is not a valid subscription", path, i+1))
		}
		ids[p.ID] = true
	}
	return doc.Subscriptions, nil
}

// savePush replaces push.json atomically, private to root. Called with the
// change lock held.
func (a *App) savePush(subs []storedPush) error {
	data, err := json.MarshalIndent(pushDoc{Subscriptions: subs}, "", "  ")
	if err != nil {
		return err
	}
	if err := fileutil.WriteAtomic(a.PushPath(), append(data, '\n'), 0o600); err != nil {
		return a.pushError("could not be written", err)
	}
	return nil
}

// Push returns the public key and the subscriptions: every one with all,
// else only the caller's (the actor in ctx). The key is made on first use.
// With PushOff it is {available: false}.
func (a *App) Push(ctx context.Context, all bool) (PushView, error) {
	v := PushView{Subscriptions: []PushSubscription{}}
	if a.PushOff {
		return v, nil
	}
	k, err := a.vapidKey()
	if err != nil {
		return PushView{}, err
	}
	subs, err := a.loadPush()
	if err != nil {
		return PushView{}, err
	}
	caller := ActorFrom(ctx).Name
	v.Available, v.PublicKey = true, k.PublicKey()
	for _, p := range subs {
		if all || p.Owner == caller {
			v.Subscriptions = append(v.Subscriptions, p.view(caller))
		}
	}
	sort.SliceStable(v.Subscriptions, func(i, j int) bool { return v.Subscriptions[i].CreatedAt.Before(v.Subscriptions[j].CreatedAt) })
	return v, nil
}

// cleanLabel makes the label a browser sent safe to keep and show: one line
// of printable text, at most 80 characters; empty becomes "Browser".
func cleanLabel(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > maxPushLabel {
		s = string([]rune(s)[:maxPushLabel-1]) + "…"
	}
	if s == "" {
		s = "Browser"
	}
	return s
}

// PushInput is a browser's PushSubscription with a label.
type PushInput struct {
	Endpoint string
	P256DH   string
	Auth     string
	Label    string
}

// SubscribePush stores a browser's subscription for the actor in ctx. The same
// endpoint again updates its keys, label and owner instead of adding one;
// nothing is written or audited when nothing changed. created says whether
// it is new. Audited as push.subscribe, target the label.
func (a *App) SubscribePush(ctx context.Context, in PushInput) (PushSubscription, bool, error) {
	label := cleanLabel(in.Label)
	owner := ActorFrom(ctx).Name
	check := func() error {
		if a.PushOff {
			return errPushOff
		}
		if _, err := push.CheckEndpoint(in.Endpoint); err != nil {
			return invalid("%s", err.Error())
		}
		if _, _, err := push.DecodeKeys(in.P256DH, in.Auth); err != nil {
			return invalid("%s", err.Error())
		}
		return nil
	}
	// The same subscription sent again changes nothing: answer it without
	// the lock or an audit line, so a page may send it on every load.
	if check() == nil {
		if subs, err := a.loadPush(); err == nil {
			for _, p := range subs {
				if p.Endpoint == in.Endpoint && p.P256DH == in.P256DH && p.Auth == in.Auth && p.Label == label && p.Owner == owner {
					return p.view(owner), false, nil
				}
			}
		}
	}
	var out PushSubscription
	created := false
	_, err := a.change(ctx, "push.subscribe", label, false, func(context.Context) (Result, error) {
		if err := check(); err != nil {
			return Result{}, err
		}
		if _, err := a.vapidKey(); err != nil {
			return Result{}, err
		}
		subs, err := a.loadPush()
		if err != nil {
			return Result{}, err
		}
		for i, p := range subs {
			if p.Endpoint == in.Endpoint {
				p.P256DH, p.Auth, p.Label, p.Owner = in.P256DH, in.Auth, label, owner
				subs[i] = p
				out = p.view(owner)
				return Result{}, a.savePush(subs)
			}
		}
		if len(subs) >= MaxPushSubscriptions {
			return Result{}, invalid("%d browsers already have notifications turned on, the most diskyard keeps. Turn them off in one you no longer use first.", MaxPushSubscriptions)
		}
		ids := map[string]bool{}
		for _, p := range subs {
			ids[p.ID] = true
		}
		id := ""
		for id == "" || ids[id] {
			if id, err = randomText(5); err != nil {
				return Result{}, err
			}
		}
		p := storedPush{ID: id, Endpoint: in.Endpoint, P256DH: in.P256DH, Auth: in.Auth, Label: label, Owner: owner,
			CreatedAt: a.now().UTC().Truncate(time.Second)}
		if err := a.savePush(append(subs, p)); err != nil {
			return Result{}, err
		}
		out, created = p.view(owner), true
		return Result{}, nil
	})
	if err != nil {
		return PushSubscription{}, false, err
	}
	return out, created, nil
}

// UnsubscribePush removes the subscription with this id: any with all, else
// only the caller's (another's is not found, as it is not listed either).
// Audited as push.unsubscribe, target "<label> (<id>)".
func (a *App) UnsubscribePush(ctx context.Context, id string, all bool) error {
	caller := ActorFrom(ctx).Name
	mayRemove := func(p storedPush) bool { return p.ID == id && (all || p.Owner == caller) }
	// The label is looked up before the lock for the audit line only.
	target := id
	if subs, err := a.loadPush(); err == nil {
		for _, p := range subs {
			if mayRemove(p) {
				target = p.Label + " (" + p.ID + ")"
			}
		}
	}
	_, err := a.change(ctx, "push.unsubscribe", target, false, func(context.Context) (Result, error) {
		if a.PushOff {
			return Result{}, errPushOff
		}
		subs, err := a.loadPush()
		if err != nil {
			return Result{}, err
		}
		for i, p := range subs {
			if mayRemove(p) {
				return Result{}, a.savePush(append(subs[:i:i], subs[i+1:]...))
			}
		}
		return Result{}, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no notification subscription %q.", id)}
	})
	return err
}

// PushResult is how sending to one subscription went.
type PushResult struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	OK    bool   `json:"ok"`
	// Gone is true when the push service said the subscription no longer
	// exists; diskyard has forgotten it.
	Gone  bool   `json:"gone"`
	Error string `json:"error,omitempty"`
}

// sendPush sends m to every subscription (only to the one with id onlyID,
// when set) at once, records each outcome on its entry, and forgets the
// ones the push service says are gone. It never fails: what went wrong is
// in the results and the log.
func (a *App) sendPush(ctx context.Context, m push.Message, onlyID string) []PushResult {
	if a.PushOff {
		return nil
	}
	subs, err := a.loadPush()
	if err != nil {
		a.logger().Printf("push: %s", err)
		return nil
	}
	var targets []storedPush
	for _, p := range subs {
		if onlyID == "" || p.ID == onlyID {
			targets = append(targets, p)
		}
	}
	if len(targets) == 0 {
		return []PushResult{}
	}
	k, err := a.vapidKey()
	if err != nil {
		a.logger().Printf("push: %s", err)
		out := make([]PushResult, len(targets))
		for i, p := range targets {
			out[i] = PushResult{ID: p.ID, Label: p.Label, Error: err.Error()}
		}
		return out
	}
	sender := &push.Sender{Key: k, Subject: a.Sys.Cfg.Push.Subject(), Client: a.PushClient, Now: a.now, Wait: a.push.wait}
	results := make([]push.Result, len(targets))
	var wg sync.WaitGroup
	for i, p := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pub, auth, err := push.DecodeKeys(p.P256DH, p.Auth)
			if err != nil {
				results[i] = push.Result{Error: err.Error()}
				return
			}
			results[i] = sender.Send(ctx, push.Target{Endpoint: p.Endpoint, P256DH: pub, Auth: auth}, m)
		}()
	}
	wg.Wait()

	out := make([]PushResult, len(targets))
	byID := map[string]push.Result{}
	log := a.logger()
	for i, p := range targets {
		r := results[i]
		byID[p.ID] = r
		out[i] = PushResult{ID: p.ID, Label: p.Label, OK: r.OK, Gone: r.Gone, Error: r.Error}
		switch {
		case r.Gone:
			log.Printf("push: subscription %s (%s, %s) is gone; forgetting it", p.ID, push.ShortHost(p.Endpoint), p.Label)
		case !r.OK:
			log.Printf("push: could not deliver to subscription %s (%s): %s", p.ID, push.ShortHost(p.Endpoint), r.Error)
		}
	}
	a.recordPush(ctx, byID)
	return out
}

// recordPush writes the outcome of a send onto each entry and removes the
// gone ones, under the change lock, without an audit line: it is
// bookkeeping, not a change anyone asked for. If the lock stays busy it
// gives up and says so; the next send records again.
func (a *App) recordPush(ctx context.Context, results map[string]push.Result) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushRecordWait)
	defer cancel()
	unlock, err := a.lock(wctx)
	if err != nil {
		a.logger().Printf("push: could not record how sending went: %s", err)
		return
	}
	defer unlock()
	subs, err := a.loadPush()
	if err != nil {
		a.logger().Printf("push: could not record how sending went: %s", err)
		return
	}
	now := a.now().UTC().Truncate(time.Second)
	kept := subs[:0]
	for _, p := range subs {
		r, ok := results[p.ID]
		switch {
		case !ok:
		case r.Gone:
			continue
		case r.OK:
			t := now
			p.LastOK, p.LastError, p.LastErrorAt = &t, "", nil
		default:
			t := now
			p.LastError, p.LastErrorAt = r.Error, &t
		}
		kept = append(kept, p)
	}
	if err := a.savePush(kept); err != nil {
		a.logger().Printf("push: could not record how sending went: %s", err)
		return
	}
	a.Publish(EventPush, nil)
}

// pushCount is how many subscriptions there are, 0 when it cannot be read.
func (a *App) pushCount() int {
	if a.PushOff {
		return 0
	}
	subs, err := a.loadPush()
	if err != nil {
		return 0
	}
	return len(subs)
}

// pushMessage words a batch of alert events as one notification: the title
// and body of the other destinations, urgency high when something new is
// raised, and a Topic for batches that may as well replace an undelivered
// earlier one (reminders, tests).
func pushMessage(host string, events []alert.Event) push.Message {
	title, body := alert.Summary(host, events)
	m := push.Message{Title: title, Body: body, Tag: "diskyard-alerts", URL: "#/alerts", Urgency: push.UrgencyNormal, TTL: 24 * time.Hour}
	only := func(k alert.Kind) bool {
		for _, e := range events {
			if e.Kind != k {
				return false
			}
		}
		return len(events) > 0
	}
	for _, e := range events {
		if e.Kind == alert.Raised {
			m.Urgency = push.UrgencyHigh
		}
	}
	switch {
	case only(alert.TestKind):
		m.Tag, m.Topic, m.TTL = "diskyard-test", "test", time.Hour
	case only(alert.Reminder):
		m.Topic = "reminders"
	}
	return m
}

// TestPush sends a test notification to every subscription, or to the one
// with id. Audited as push.test, target the ids that failed. With none it
// is invalid.
func (a *App) TestPush(ctx context.Context, id string) ([]PushResult, error) {
	results, err := a.testPush(ctx, id)
	target, result := "", outcome(err)
	if err == nil {
		var failed []string
		for _, r := range results {
			if !r.OK {
				failed = append(failed, r.ID)
			}
		}
		if len(failed) > 0 {
			target, result = strings.Join(failed, ", "), "failed"
		}
	} else if id != "" {
		target = id
	}
	if lerr := a.record(ctx, "push.test", target, result, nil, false); lerr != nil {
		a.auditWarning(lerr)
	}
	return results, err
}

func (a *App) testPush(ctx context.Context, id string) ([]PushResult, error) {
	if a.PushOff {
		return nil, errPushOff
	}
	subs, err := a.loadPush()
	if err != nil {
		return nil, err
	}
	found := false
	for _, p := range subs {
		if id == "" || p.ID == id {
			found = true
		}
	}
	switch {
	case !found && id != "":
		return nil, &Error{Code: CodeNotFound, Msg: fmt.Sprintf("There is no notification subscription %q.", id)}
	case !found:
		return nil, invalid("No browser has notifications turned on. Turn them on in the app first.")
	}
	ev := alert.Event{Kind: alert.TestKind, Key: "diskyard:test", Text: alert.TestText(hostName()), At: a.now()}
	return a.sendPush(ctx, pushMessage(hostName(), []alert.Event{ev}), id), nil
}

// hostName names this machine in messages.
func hostName() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "this server"
	}
	return host
}
