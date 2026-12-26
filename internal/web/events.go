package web

import (
	"fmt"
	"net/http"
	"sync"
	"time"
)

// EventBroker fans out live topic notifications over Server-Sent Events (SSE).
type EventBroker struct {
	mu      sync.Mutex
	clients map[chan liveEvent]struct{}
	hooks   []func(topic string)
	// ping is how often a quiet connection is written to and its sign-in checked.
	ping time.Duration
	// since and count make the ids of the events: a client whose last id is
	// still the newest has missed nothing.
	since int64
	count int
}

type liveEvent struct{ id, topic string }

func (b *EventBroker) newestID() string { return fmt.Sprintf("%x-%d", b.since, b.count) }

// liveWriteTimeout ends a live connection whose browser stopped reading.
const liveWriteTimeout = 30 * time.Second

// onPublish has fn called with each published topic, before the clients hear it.
func (b *EventBroker) onPublish(fn func(topic string)) {
	b.mu.Lock()
	b.hooks = append(b.hooks, fn)
	b.mu.Unlock()
}

func NewEventBroker() *EventBroker {
	return &EventBroker{clients: make(map[chan liveEvent]struct{}), ping: 25 * time.Second, since: time.Now().UnixNano()}
}

func (b *EventBroker) Publish(topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, fn := range b.hooks {
		fn(topic)
	}
	b.count++
	ev := liveEvent{b.newestID(), topic}
	for ch := range b.clients {
		select {
		case ch <- ev:
		default:
		}
	}
}

// ServeSSE streams topics to one client until it leaves or signedIn, asked at
// every ping, says no.
func (b *EventBroker) ServeSSE(w http.ResponseWriter, r *http.Request, version string, signedIn func() bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan liveEvent, 16)
	b.mu.Lock()
	newest := b.newestID()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.clients, ch)
		b.mu.Unlock()
	}()

	// The server's timeouts are for requests that end. They would cut this one
	// every two minutes, and changes made before the browser is back are lost.
	rc := http.NewResponseController(w)
	send := func(format string, args ...any) {
		_ = rc.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
		_, _ = fmt.Fprintf(w, format, args...)
		flusher.Flush()
	}
	send("id: %s\nevent: hello\ndata: {\"version\":%q}\n\n", newest, version)

	ticker := time.NewTicker(b.ping)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			send("id: %s\nevent: %s\ndata: {\"topic\":%q}\n\n", ev.id, ev.topic, ev.topic)
		case <-ticker.C:
			if !signedIn() {
				return
			}
			send("event: ping\ndata: {}\n\n")
		}
	}
}
