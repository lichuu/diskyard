package web

// GET /api/events: one server-sent event stream per open page, carrying
// small events that say what changed (internal/app/events.go), so the page
// fetches that again instead of polling.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	// maxStreams caps the event streams open at once.
	maxStreams = 32
	// streamHeartbeat is how often an idle stream gets a comment line, so
	// proxies and the browser keep it open, and how often the session or
	// key behind it is checked again.
	streamHeartbeat = 25 * time.Second
	// streamWriteTimeout bounds each write to a stream, in place of the
	// server's write timeout, which would cut every stream after 2 minutes.
	streamWriteTimeout = 15 * time.Second
	// streamRetry is the reconnection delay the browser is asked to use, in
	// milliseconds.
	streamRetry = 5000
)

// Reasons a stream is ended by the server, sent in the "bye" event.
const (
	byeSignedOut = "signed-out" // the session was signed out
	byeExpired   = "expired"    // the session expired, or the key was revoked
	byeShutdown  = "shutdown"   // diskyard is stopping or restarting
)

// streams keeps the open event streams: how many, which session each
// belongs to (so signing out ends them at once), and the signal that the
// server is shutting down.
type streams struct {
	mu    sync.Mutex
	n     int
	cap   int // 0 means maxStreams; tests lower it
	bySes map[[32]byte]map[chan string]struct{}

	stopOnce  sync.Once
	closeOnce sync.Once
	stop      chan struct{}
}

func (st *streams) stopping() chan struct{} {
	st.stopOnce.Do(func() { st.stop = make(chan struct{}) })
	return st.stop
}

// stopAll ends every stream; registered with http.Server.RegisterOnShutdown
// so Shutdown does not wait on streams that never end by themselves.
func (st *streams) stopAll() {
	ch := st.stopping()
	st.closeOnce.Do(func() { close(ch) })
}

// open counts a new stream for the session sess (nil for a key) and
// returns the channel that ends it with a reason; ok is false at the cap.
func (st *streams) open(sess *[32]byte) (end chan string, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	limit := st.cap
	if limit <= 0 {
		limit = maxStreams
	}
	if st.n >= limit {
		return nil, false
	}
	st.n++
	end = make(chan string, 1)
	if sess != nil {
		if st.bySes == nil {
			st.bySes = map[[32]byte]map[chan string]struct{}{}
		}
		if st.bySes[*sess] == nil {
			st.bySes[*sess] = map[chan string]struct{}{}
		}
		st.bySes[*sess][end] = struct{}{}
	}
	return end, true
}

func (st *streams) close(sess *[32]byte, end chan string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.n--
	if sess != nil {
		delete(st.bySes[*sess], end)
		if len(st.bySes[*sess]) == 0 {
			delete(st.bySes, *sess)
		}
	}
}

// endSession ends the streams of one session, saying why.
func (st *streams) endSession(sess [32]byte, reason string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for end := range st.bySes[sess] {
		select {
		case end <- reason:
		default:
		}
	}
}

// handleEvents streams events to a signed-in page (a session, or an admin
// or viewer key; requireSession refuses a monitor key). It ends when the
// client goes away, the server shuts down, or the session is signed out or
// expires (or the key is revoked); each ending the server chooses is told
// with a last "bye" event.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	p, _ := r.Context().Value(principalKey{}).(principal)
	var sessKey *[32]byte
	var sessExp time.Time
	token, isKey := bearerToken(r)
	if !p.key {
		c, err := r.Cookie(cookieName)
		sess, ok := s.sessionOf(r)
		if err != nil || !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Sign in first.")
			return
		}
		k := tokenKey(c.Value)
		sessKey, sessExp = &k, sess.exp
	}
	end, ok := s.streams.open(sessKey)
	if !ok {
		w.Header().Set("Retry-After", "30")
		writeError(w, http.StatusServiceUnavailable, "too_many_streams",
			fmt.Sprintf("%d live update streams are open already, the most diskyard serves; close a few diskyard tabs or windows. The page still works without one.", maxStreams))
		return
	}
	defer s.streams.close(sessKey, end)
	sub := s.App.SubscribeEvents()
	defer sub.Close()

	// The server's timeouts are for ordinary requests: the read deadline
	// would cancel this request's context after 30 seconds, and the write
	// deadline cut the stream after 2 minutes. Clear the first; give each
	// write its own deadline instead of the second. A recorder in tests
	// supports neither, which is fine.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	write := func(chunks ...string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
		for _, c := range chunks {
			if _, err := fmt.Fprint(w, c); err != nil {
				return false
			}
		}
		return rc.Flush() == nil
	}
	event := func(name string, data []byte) string {
		return "event: " + name + "\ndata: " + string(data) + "\n\n"
	}
	hello, _ := json.Marshal(map[string]string{"version": s.Version})
	if !write(fmt.Sprintf("retry: %d\n\n", streamRetry), event("hello", hello)) {
		return
	}
	bye := func(reason string) {
		data, _ := json.Marshal(map[string]string{"reason": reason})
		write(event("bye", data))
	}

	beat := s.heartbeat
	if beat <= 0 {
		beat = streamHeartbeat
	}
	tick := time.NewTicker(beat)
	defer tick.Stop()
	var expired <-chan time.Time
	if sessKey != nil {
		t := time.NewTimer(sessExp.Sub(s.Now()))
		defer t.Stop()
		expired = t.C
	}
	stop := s.streams.stopping()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-stop:
			bye(byeShutdown)
			return
		case reason := <-end:
			bye(reason)
			return
		case <-expired:
			bye(byeExpired)
			return
		case <-sub.Ready():
			var out []string
			for _, ev := range sub.Take() {
				out = append(out, event(ev.Name, ev.Data))
			}
			if len(out) > 0 && !write(out...) {
				return
			}
		case <-tick.C:
			// Still signed in? A session may have expired by the clock
			// (or been dropped); a key may have been revoked.
			if sessKey != nil {
				if _, ok := s.sessionOf(r); !ok {
					bye(byeExpired)
					return
				}
			} else if isKey {
				if _, found, err := s.App.AuthenticateKey(token, s.Now()); err != nil || !found {
					bye(byeExpired)
					return
				}
			}
			if !write(": ping\n\n") {
				return
			}
		}
	}
}

// streamCount is how many event streams are open (tests).
func (s *Server) streamCount() int {
	s.streams.mu.Lock()
	defer s.streams.mu.Unlock()
	return s.streams.n
}
