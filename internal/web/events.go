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
	clients map[chan string]struct{}
	hooks   []func(topic string)
}

// onPublish has fn called with each published topic, before the clients hear it.
func (b *EventBroker) onPublish(fn func(topic string)) {
	b.mu.Lock()
	b.hooks = append(b.hooks, fn)
	b.mu.Unlock()
}

func NewEventBroker() *EventBroker {
	return &EventBroker{clients: make(map[chan string]struct{})}
}

func (b *EventBroker) Publish(topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, fn := range b.hooks {
		fn(topic)
	}
	for ch := range b.clients {
		select {
		case ch <- topic:
		default:
		}
	}
}

func (b *EventBroker) ServeSSE(w http.ResponseWriter, r *http.Request, version string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan string, 16)
	b.mu.Lock()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.clients, ch)
		b.mu.Unlock()
	}()

	_, _ = fmt.Fprintf(w, "event: hello\ndata: {\"version\":%q}\n\n", version)
	flusher.Flush()

	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case topic := <-ch:
			_, _ = fmt.Fprintf(w, "event: %s\ndata: {\"topic\":%q}\n\n", topic, topic)
			flusher.Flush()
		case <-ticker.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
