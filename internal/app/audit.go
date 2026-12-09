package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"
)

// Actor is who asked for a change and through what. The edge that received
// the request (web handler, command line, MCP server) puts it in the context;
// internal/app writes it to the audit log.
type Actor struct {
	Name string
	// Via is "web", "api", "cli", "mcp" or "demo-reset".
	Via string
}

type actorKey struct{}

// WithActor returns ctx carrying who is acting.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// ActorFrom returns the actor in ctx. A caller that set none, such as a test
// calling the app directly, is logged as unknown rather than not at all.
func ActorFrom(ctx context.Context) Actor {
	if a, ok := ctx.Value(actorKey{}).(Actor); ok {
		return a
	}
	return Actor{Name: "unknown", Via: "unknown"}
}

// AuditEntry is one line of the audit log. It never holds a password, a
// request body or a share's settings: only who, what, which, when and how it
// ended.
type AuditEntry struct {
	Time    string `json:"time"`
	Actor   string `json:"actor"`
	Via     string `json:"via"`
	Action  string `json:"action"`
	Target  string `json:"target"`
	Outcome string `json:"outcome"`
	// Revision is set when the change saved a new revision.
	Revision *int `json:"revision,omitempty"`
	// Detail is what a change cannot say in its target, in words: a
	// folder's permissions before and after (DESIGN.md, "Folder
	// permissions"). Never a password or a share's settings.
	Detail string `json:"detail,omitempty"`
}

// maxDetail bounds an audit line's detail.
const maxDetail = 2000

type detailKey struct{}

// auditDetail is where a change puts its detail for the audit line that
// change writes after it.
type auditDetail struct{ text string }

// withAuditDetail returns ctx carrying a detail a change can fill in.
func withAuditDetail(ctx context.Context) (context.Context, *auditDetail) {
	d := &auditDetail{}
	return context.WithValue(ctx, detailKey{}, d), d
}

func truncateDetail(s string) string {
	if len(s) <= maxDetail {
		return s
	}
	s = s[:maxDetail]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "..."
}

// auditMaxSize is the size past which the log is moved to audit.log.1,
// replacing any older one, and started again. A variable so tests can use a
// small one.
var auditMaxSize int64 = 5 << 20

// auditCeiling is how large the log may grow while rotation keeps being
// skipped because someone else holds the change lock; past it a writer
// rotates anyway rather than keep appending.
const auditCeiling = 4

const (
	auditFile = "audit.log"
	// maxTarget bounds a name taken from a client, so no line grows large
	// enough to stop being one write.
	maxTarget = 200
)

// auditMu orders lines written by this process; the change lock orders them
// between processes.
var auditMu sync.Mutex

// AuditPath is the log beside the state file.
func (a *App) AuditPath() string {
	return filepath.Join(filepath.Dir(a.Store.Path), auditFile)
}

// outcome is the app error code, or "ok".
func outcome(err error) string {
	if err == nil {
		return "ok"
	}
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return CodeInternal
}

func truncateTarget(s string) string {
	if len(s) <= maxTarget {
		return s
	}
	s = s[:maxTarget]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "..."
}

// record is the one place an audit line is written. The line is JSON, so a
// name holding a newline is escaped and cannot start a forged line, and it
// goes out in a single write on a file opened with O_APPEND.
//
// Rotation happens only under the change lock, so two processes never rotate
// at once: a caller already holding it (locked) rotates when the log is full;
// any other caller tries the lock without waiting and, if someone else has
// it, skips rotating this time and just appends. So nothing can grow the log
// past the rotation size for long, sign-in attempts included. As a last
// resort a log over auditCeiling times the size is rotated even without the
// lock.
func (a *App) record(ctx context.Context, action, target, result string, revision *int, locked bool) error {
	actor := ActorFrom(ctx)
	detail := ""
	if d, ok := ctx.Value(detailKey{}).(*auditDetail); ok {
		detail = truncateDetail(d.text)
	}
	line, err := json.Marshal(AuditEntry{
		Time: time.Now().UTC().Format(time.RFC3339), Actor: actor.Name, Via: actor.Via,
		Action: action, Target: truncateTarget(target), Outcome: result, Revision: revision, Detail: detail,
	})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	path := a.AuditPath()
	auditMu.Lock()
	defer auditMu.Unlock()
	if fi, err := os.Stat(path); err == nil && fi.Size()+int64(len(line)) > auditMaxSize {
		if err := a.rotateAudit(path, fi.Size(), locked); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(line)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// rotateAudit moves a full log aside, under the change lock (see record).
func (a *App) rotateAudit(path string, size int64, locked bool) error {
	if !locked {
		unlock, ok, err := a.Store.TryLock()
		switch {
		case err == nil && ok:
			defer unlock()
			// Another process may have rotated just before the lock was had.
			fi, err := os.Stat(path)
			if err != nil || fi.Size() <= auditMaxSize/2 {
				return nil
			}
		case size <= auditCeiling*auditMaxSize:
			return nil // try again on a later line
		}
	}
	return os.Rename(path, path+".1")
}

func (a *App) logger() *log.Logger {
	if a.Log != nil {
		return a.Log
	}
	return log.New(os.Stderr, "", log.LstdFlags)
}

// auditWarning reports a line that could not be written. The change itself
// stands: refusing a change the host already has would be worse than an
// incomplete log.
func (a *App) auditWarning(err error) string {
	msg := "The change was made, but it could not be written to the audit log: " + a.Sys.Scrub(err.Error())
	a.logger().Printf("warning: %s", msg)
	return msg
}

// change runs one change to the host: it takes the locks, runs do, and writes
// the audit line, for every outcome, refusals included. Every operation that
// changes anything goes through here, so none can change the host without a
// line. withRevision says whether a success saved a new revision to log.
func (a *App) change(ctx context.Context, action, target string, withRevision bool, do func(ctx context.Context) (Result, error)) (Result, error) {
	unlock, err := a.lock(ctx)
	if err != nil {
		// Not holding the lock: append the refusal; record rotates only if it
		// can take the lock at once.
		if lerr := a.record(ctx, action, target, outcome(err), nil, false); lerr != nil {
			a.auditWarning(lerr)
		}
		return Result{}, err
	}
	defer unlock()
	res, err := do(context.WithoutCancel(ctx))
	var rev *int
	if err == nil && withRevision {
		rev = &res.Revision
	}
	if lerr := a.record(ctx, action, target, outcome(err), rev, true); lerr != nil {
		msg := a.auditWarning(lerr)
		if err == nil {
			res.Warnings = append(res.Warnings, msg)
		}
	}
	if err == nil {
		a.published(action, res)
	}
	return res, err
}

// RecordSession logs a sign-in event: action is "login", "login.failed" or
// "logout", result "ok" or the reason it failed, target usually "" (a summary
// of rate-limited attempts says how many). These change nothing on the host,
// so they do not wait for the change lock.
func (a *App) RecordSession(ctx context.Context, action, target, result string) {
	if err := a.record(ctx, action, target, result, nil, false); err != nil {
		a.logger().Printf("warning: a sign-in event could not be written to the audit log: %s", a.Sys.Scrub(err.Error()))
	}
}

// MaxAuditEntries caps one read of the log.
const MaxAuditEntries = 500

// AuditEntries returns up to limit entries, newest first, from audit.log and,
// when it holds too few, audit.log.1. No log yet is no entries. A line that
// does not parse (one cut short by a crash) is skipped rather than hiding the
// rest.
func (a *App) AuditEntries(limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > MaxAuditEntries {
		return nil, invalid("limit must be between 1 and %d.", MaxAuditEntries)
	}
	out := []AuditEntry{}
	for _, path := range []string{a.AuditPath(), a.AuditPath() + ".1"} {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, &Error{Code: CodeInternal, Msg: "The audit log could not be read: " + a.Sys.Scrub(err.Error())}
		}
		var entries []AuditEntry
		for _, line := range bytes.Split(data, []byte("\n")) {
			var e AuditEntry
			if len(line) > 0 && json.Unmarshal(line, &e) == nil {
				entries = append(entries, e)
			}
		}
		for i := len(entries) - 1; i >= 0 && len(out) < limit; i-- {
			out = append(out, entries[i])
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
