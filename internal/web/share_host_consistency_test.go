package web_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"diskyard/internal/alerts"
	"diskyard/internal/auth"
	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/jobs"
	"diskyard/internal/metrics"
	"diskyard/internal/store"
	"diskyard/internal/web"
)

// applyRecorder is the mock host plus a record of the share list it was last
// left serving. It also reports applies that overlap in time, and can fail an
// apply after the config was already written (a reload that fails halfway).
type applyRecorder struct {
	*driver.MockHost
	entered  atomic.Int32
	inFlight atomic.Int32
	overlap  atomic.Bool
	faulty   atomic.Bool
	failNext atomic.Bool

	mu        sync.Mutex
	last      string
	calls     int
	faults    int
	prevFault bool
}

func (h *applyRecorder) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	if h.inFlight.Add(1) > 1 {
		h.overlap.Store(true)
	}
	defer h.inFlight.Add(-1)
	// A slow apply now and then, so a later change can overtake this one if
	// nothing but timing keeps the two in order.
	pause := 50 * time.Microsecond
	if h.entered.Add(1)%3 == 0 {
		pause = 6 * time.Millisecond
	}
	time.Sleep(pause)
	res, err := h.MockHost.ApplyShares(ctx, cfg, shares)
	if err != nil {
		return res, err
	}
	raw, err := json.Marshal(shares)
	if err != nil {
		return res, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = string(raw)
	h.calls++
	// Never two in a row: the store's restore of the prior shares is the next call.
	fault := !h.prevFault && (h.failNext.Swap(false) || h.faulty.Load() && h.calls%5 == 0)
	h.prevFault = fault
	if fault {
		h.faults++
		return domain.ApplyResult{}, errors.New("injected: reload failed after the config was written")
	}
	return res, nil
}

func (h *applyRecorder) snapshot() (last string, calls, faults int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last, h.calls, h.faults
}

// shareDiff lists only the shares the two sides describe differently.
func shareDiff(db []domain.Share, hostJSON string) string {
	var applied []domain.Share
	_ = json.Unmarshal([]byte(hostJSON), &applied)
	side := func(list []domain.Share) map[string]string {
		out := map[string]string{}
		for _, sh := range list {
			raw, _ := json.Marshal(sh)
			out[sh.Name] = string(raw)
		}
		return out
	}
	inDB, onHost := side(db), side(applied)
	var b strings.Builder
	for n, d := range inDB {
		if onHost[n] != d {
			fmt.Fprintf(&b, " database: %s\n host:     %s\n", d, onHost[n])
		}
	}
	for n, hs := range onHost {
		if _, ok := inDB[n]; !ok {
			fmt.Fprintf(&b, " database: (no share %q)\n host:     %s\n", n, hs)
		}
	}
	return b.String()
}

// errorNotes keeps the error text of refused requests for the failure message.
type errorNotes struct {
	mu   sync.Mutex
	list []string
}

func (n *errorNotes) add(who string, code int, text string) {
	if code == http.StatusOK {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.list = append(n.list, fmt.Sprintf("%s -> %d %s", who, code, strings.TrimSpace(text)))
}

func (n *errorNotes) take() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := strings.Join(n.list, " | ")
	n.list = nil
	return out
}

func sendJSON(ctx context.Context, h http.Handler, method, path string, body any, cookie *http.Cookie, bearer string) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// The database and the host's Samba/NFS configuration must describe the same
// shares after any mix of concurrent edits. The scenario that used to break it:
// admin A opens a public share, admin B makes it private, A's stale save is
// refused - and the host was left serving the share as public.
func TestConcurrentShareEditsNeverSplitDatabaseAndHost(t *testing.T) {
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key")
	st, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	// A second handle on the same file stands in for the CLI process.
	cli, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	defer cli.Close()

	host := &applyRecorder{MockHost: driver.NewMock()}
	ev := web.NewEventBroker()
	authMgr := auth.NewManager(st)
	jobEng := jobs.NewEngine(st, host, ev.Publish)
	_ = jobEng.Start(context.Background())
	defer jobEng.Stop()
	srv := web.NewServer(st, host, authMgr, jobEng, alerts.NewEngine(st, host, ev.Publish), metrics.NewCollector(st, host, true), ev, "2.0.0-test", "mock", false)
	h := srv.Handler()

	bg := context.Background()
	rec := sendJSON(bg, h, "POST", "/api/v1/auth/setup", map[string]string{"password": "admin-password-123"}, nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]
	_, token, err := authMgr.CreateAPIKey(bg, "mcp-admin", []string{"admin"})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}

	const name = "race"
	public := domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic}
	private := domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPrivate, Users: map[string]string{"alice": domain.PermRW}}
	readonly := domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessReadOnly}
	nfs := domain.NFSConfig{Enabled: true, Clients: []domain.NFSClient{{Host: "192.0.2.0/24", ReadOnly: true, Squash: domain.SquashRoot}}}

	var notes errorNotes
	call := func(ctx context.Context, method, path string, body any) int {
		r := sendJSON(ctx, h, method, path, body, cookie, "")
		notes.add(method+" "+path, r.Code, r.Body.String())
		return r.Code
	}
	put := func(ctx context.Context, sh domain.Share) int {
		return call(ctx, "PUT", "/api/v1/shares/"+name, sh)
	}
	post := func(sh domain.Share) int {
		return call(bg, "POST", "/api/v1/shares", sh)
	}
	// MCP reports tool failures inside a 200 response.
	tool := func(toolName string, args any) int {
		r := sendJSON(bg, h, "POST", "/api/v1/mcp", map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": toolName, "arguments": args},
		}, nil, token)
		code := r.Code
		if code == http.StatusOK && strings.Contains(r.Body.String(), `"isError"`) {
			code = http.StatusConflict
		}
		notes.add("mcp "+toolName, code, r.Body.String())
		return code
	}
	status := func(err error) int {
		if err != nil {
			notes.add("cli", http.StatusConflict, err.Error())
			return http.StatusConflict
		}
		return http.StatusOK
	}

	// The invariant. Only called while no request is running.
	check := func(when string) {
		t.Helper()
		db, err := st.ListShares(bg)
		if err != nil {
			t.Fatalf("%s: list shares: %v", when, err)
		}
		raw, _ := json.Marshal(db)
		last, _, _ := host.snapshot()
		if string(raw) != last {
			t.Fatalf("%s: database and host disagree\n%s\nerrors this round: %s", when, shareDiff(db, last), notes.take())
		}
		cfg, _ := st.GetConfig(bg)
		if hs, err := host.Status(bg, cfg, db); err != nil || !hs.InSync {
			t.Fatalf("%s: host reports its config out of sync with the database (err=%v)", when, err)
		}
		if host.overlap.Load() {
			t.Fatalf("%s: two share applies ran on the host at the same time", when)
		}
	}

	// A share nobody edits: the host must keep serving it through every round.
	if code := post(domain.Share{Name: "anchor", Path: "/srv/documents", SMB: private}); code != http.StatusOK {
		t.Fatalf("create anchor share: %d", code)
	}
	check("after creating the anchor share")

	// Every round starts from the public share both admins have open.
	openPublic := func(round int) domain.Share {
		t.Helper()
		for try := 0; try < 8; try++ {
			cur, err := st.GetShare(bg, name)
			switch {
			case errors.Is(err, store.ErrNotFound):
				post(domain.Share{Name: name, Path: "/srv/media", SMB: public})
			case err != nil:
				t.Fatalf("round %d: get share: %v", round, err)
			case cur.SMB.Access != domain.AccessPublic || cur.NFS.Enabled:
				put(bg, domain.Share{ID: cur.ID, Name: name, Path: "/srv/media", Revision: cur.Revision, SMB: public})
			default:
				return cur
			}
		}
		t.Fatalf("round %d: could not reset the share to public", round)
		return domain.Share{}
	}

	rounds := 96
	if testing.Short() {
		rounds = 24
	}
	seed := time.Now().UnixNano()
	rng := rand.New(rand.NewSource(seed))
	t.Logf("seed %d", seed)

	type actor struct {
		name string
		// stale reports whether the actor used the share as it was when the round began.
		stale bool
		run   func() int
	}
	var aWon, bWon, conflicts, successes int
	for round := 0; round < rounds; round++ {
		kind := round % 4
		host.faulty.Store(kind != 0)
		orig := openPublic(round)
		check(fmt.Sprintf("round %d before the race", round))
		notes.take()
		_, _, faultsBefore := host.snapshot()

		edit := domain.Share{ID: orig.ID, Name: name, Path: "/srv/media", Revision: orig.Revision}
		with := func(smb domain.SMBConfig, comment string) domain.Share {
			sh := edit
			sh.SMB, sh.Comment = smb, comment
			return sh
		}
		actors := []actor{
			{"A saves a comment from the stale public form", true, func() int { return put(bg, with(public, fmt.Sprintf("comment %d", round))) }},
			{"B makes the share private", true, func() int { return put(bg, with(private, "")) }},
		}
		switch kind {
		case 1: // delete and recreate under the same name over HTTP
			actors = append(actors,
				actor{"C deletes the share", true, func() int {
					return call(bg, "DELETE", deleteURL(orig), nil)
				}},
				actor{"C recreates the share", false, func() int {
					return post(domain.Share{Name: name, Path: "/srv/backups", SMB: private})
				}},
				actor{"D creates the same name over MCP", false, func() int {
					return tool("create_share", domain.Share{Name: name, Path: "/srv/media", SMB: readonly})
				}})
		case 2: // MCP edits, a re-apply, and the one-off import
			sh := with(readonly, "from mcp")
			sh.NFS = nfs
			actors = append(actors,
				actor{"D updates the share over MCP", true, func() int { return tool("update_share", sh) }},
				actor{"E deletes the share over MCP", true, func() int {
					return tool("delete_share", map[string]any{"name": name, "id": orig.ID, "revision": orig.Revision})
				}},
				actor{"F re-applies the shares", false, func() int {
					return call(bg, "POST", "/api/v1/shares/apply", nil)
				}},
				actor{"G imports the hand-written shares", false, func() int {
					return call(bg, "POST", "/api/v1/shares/import", map[string]any{"names": []string{"legacy-archive"}})
				}})
		case 3: // a second process, and a client that hangs up mid-request
			actors = append(actors,
				actor{"CLI deletes the share", true, func() int {
					_, err := cli.DeleteShare(bg, host, orig)
					return status(err)
				}},
				actor{"CLI recreates the share", false, func() int {
					_, _, err := cli.SaveShare(bg, host, domain.Share{Name: name, Path: "/srv/backups", SMB: readonly, NFS: nfs}, true)
					return status(err)
				}},
				actor{"CLI re-applies the shares", false, func() int {
					_, err := cli.ApplyShares(bg, host)
					return status(err)
				}})
			for i := 0; i < 4; i++ {
				hangUp := time.Duration(rng.Intn(1200)) * time.Microsecond
				actors = append(actors, actor{"H makes the share private and hangs up", true, func() int {
					ctx, cancel := context.WithCancel(bg)
					defer cancel()
					timer := time.AfterFunc(hangUp, cancel)
					defer timer.Stop()
					return put(ctx, with(private, "hung up"))
				}})
			}
		}

		// Mixed orderings: A first, B first, or everyone released at once.
		delays := make([]time.Duration, len(actors))
		for i := range delays {
			delays[i] = time.Duration(rng.Intn(400)) * time.Microsecond
		}
		switch round % 3 {
		case 0:
			delays[0] = 0
		case 1:
			delays[1] = 0
		default:
			for i := range delays {
				delays[i] = 0
			}
		}
		codes := make([]int, len(actors))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range actors {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				time.Sleep(delays[i])
				codes[i] = actors[i].run()
			}()
		}
		close(start)
		wg.Wait()

		outcome := make([]string, len(actors))
		staleWins := 0
		for i, a := range actors {
			outcome[i] = fmt.Sprintf("%s: %d", a.name, codes[i])
			if codes[i] == http.StatusOK {
				successes++
				if a.stale {
					staleWins++
				}
			} else {
				conflicts++
			}
		}
		when := fmt.Sprintf("round %d (%s)", round, strings.Join(outcome, "; "))
		check(when)
		if staleWins > 1 {
			t.Fatalf("%s: %d edits based on the same revision were all accepted", when, staleWins)
		}
		if _, _, faultsAfter := host.snapshot(); kind == 0 && faultsAfter == faultsBefore {
			// The original scenario, with no other actors and no host faults:
			// exactly one admin wins, and both sides show the winner's access.
			a, b := codes[0], codes[1]
			if !(a == http.StatusOK && b == http.StatusConflict) && !(a == http.StatusConflict && b == http.StatusOK) {
				t.Fatalf("%s: want one save accepted and the other refused with 409", when)
			}
			want := domain.AccessPublic
			if b == http.StatusOK {
				want = domain.AccessPrivate
				bWon++
			} else {
				aWon++
			}
			got, err := st.GetShare(bg, name)
			if err != nil || got.SMB.Access != want {
				t.Fatalf("%s: database has access %q (err=%v), want %q", when, got.SMB.Access, err, want)
			}
			last, _, _ := host.snapshot()
			var applied []domain.Share
			if err := json.Unmarshal([]byte(last), &applied); err != nil {
				t.Fatalf("%s: decode applied shares: %v", when, err)
			}
			hostAccess := ""
			for _, sh := range applied {
				if sh.Name == name {
					hostAccess = sh.SMB.Access
				}
			}
			if hostAccess != want {
				t.Fatalf("%s: host serves the share as %q, database says %q", when, hostAccess, want)
			}
		}

		// One more edit whose apply fails halfway: the host must be put back.
		host.failNext.Store(true)
		if cur, err := st.GetShare(bg, name); err == nil {
			put(bg, domain.Share{ID: cur.ID, Name: name, Path: cur.Path, Revision: cur.Revision, SMB: readonly, Comment: "apply fails"})
		} else {
			post(domain.Share{Name: name, Path: "/srv/media", SMB: readonly})
		}
		check(fmt.Sprintf("round %d after an edit whose apply failed halfway", round))
	}

	_, calls, faults := host.snapshot()
	t.Logf("%d rounds: %d accepted, %d refused, %d host applies, %d injected host faults; two-admin rounds won by A %d, by B %d",
		rounds, successes, conflicts, calls, faults, aWon, bWon)
	if successes == 0 || conflicts == 0 || faults == 0 {
		t.Fatalf("the race never produced both outcomes: %d accepted, %d refused, %d host faults", successes, conflicts, faults)
	}
}
