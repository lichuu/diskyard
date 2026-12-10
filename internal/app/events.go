package app

import (
	"encoding/json"
	"sync"
)

// Live updates: a small in-process broker. The places that already know a
// change happened publish a small event naming what changed (never the
// data); GET /api/events streams them to the browser, which fetches what it
// shows again. Only this process's changes are seen: a change made by the
// command line in another process is not published.

// Event names.
const (
	// EventState: the stored shares or share users changed, or the
	// generated files were written again, or a service was started. Data
	// {"revision": N}.
	EventState = "state"
	// EventBackups: a backup's status or a job's run changed (a check
	// finished, a run started, moved to another step or finished). Data
	// {"name": "offsite"}; name "" means the list as a whole (a check of
	// every backup started or ended).
	EventBackups = "backups"
	// EventAlerts: the set of problems changed. Data {"count": N}, the
	// number of problems in GET /api/health now.
	EventAlerts = "alerts"
	// EventStorage: a fresh read of the disks and pools differs from the
	// last one. Data {}.
	EventStorage = "storage"
	// EventClients: a fresh read of the connected clients differs from the
	// last one. Data {}.
	EventClients = "clients"
	// EventPush: the notification subscriptions changed (one added or
	// removed, or a send recorded on them). Data {}.
	EventPush = "push"
	// EventSnapshots: a share's folder, limit or snapshots changed (a
	// snapshot taken or deleted, a limit set, a scheduled run started or
	// ended). Data {"share": "media"}.
	EventSnapshots = "snapshots"
	// EventReplication: a replication was set up, changed or removed, or
	// one of its runs started or ended. Data {"share": "media"} or {}.
	EventReplication = "replication"
	// EventResync: events were dropped because this subscriber fell
	// behind; fetch everything again. Data {}. Made by Subscription.Take,
	// never published.
	EventResync = "resync"
)

// subscriptionQueue is how many events a subscriber may fall behind by
// before it is sent a resync instead.
const subscriptionQueue = 64

// Event is one published event: its name and its data as JSON.
type Event struct {
	Name string
	Data json.RawMessage
}

// broker fans events out to subscribers. The zero value is ready to use.
type broker struct {
	mu   sync.Mutex
	subs map[*Subscription]struct{}
}

// Subscription receives every event published after SubscribeEvents. Wait on
// Ready, then call Take.
type Subscription struct {
	b     *broker
	ready chan struct{}

	mu     sync.Mutex
	queue  []Event
	lagged bool
	closed bool
}

// SubscribeEvents starts receiving events. Close the subscription when done.
func (a *App) SubscribeEvents() *Subscription {
	s := &Subscription{b: &a.events, ready: make(chan struct{}, 1)}
	a.events.mu.Lock()
	if a.events.subs == nil {
		a.events.subs = map[*Subscription]struct{}{}
	}
	a.events.subs[s] = struct{}{}
	a.events.mu.Unlock()
	return s
}

// Subscribers is how many subscriptions are open.
func (a *App) Subscribers() int {
	a.events.mu.Lock()
	defer a.events.mu.Unlock()
	return len(a.events.subs)
}

// Publish sends an event to every subscriber without waiting: a subscriber
// whose queue is full loses its queue and gets one resync event when it
// next takes. data is marshalled to JSON; nil means {}.
func (a *App) Publish(name string, data any) {
	raw := json.RawMessage("{}")
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			a.logger().Printf("event %s could not be encoded: %v", name, err)
			return
		}
		raw = b
	}
	ev := Event{Name: name, Data: raw}
	a.events.mu.Lock()
	defer a.events.mu.Unlock()
	for s := range a.events.subs {
		s.offer(ev)
	}
}

// offer queues ev, or marks the subscriber as fallen behind.
func (s *Subscription) offer(ev Event) {
	s.mu.Lock()
	switch {
	case s.closed, s.lagged:
	case len(s.queue) >= subscriptionQueue:
		s.queue, s.lagged = nil, true
	default:
		s.queue = append(s.queue, ev)
	}
	s.mu.Unlock()
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// Ready receives a value when there may be events to take.
func (s *Subscription) Ready() <-chan struct{} { return s.ready }

// Take returns the events queued since the last call, oldest first, or one
// resync event if some were dropped meanwhile.
func (s *Subscription) Take() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lagged {
		s.lagged = false
		return []Event{{Name: EventResync, Data: json.RawMessage("{}")}}
	}
	q := s.queue
	s.queue = nil
	return q
}

// Close stops the subscription. Calling it again does nothing.
func (s *Subscription) Close() {
	s.b.mu.Lock()
	delete(s.b.subs, s)
	s.b.mu.Unlock()
	s.mu.Lock()
	s.closed, s.queue = true, nil
	s.mu.Unlock()
}

// published publishes what a successful change through App.change touched:
// the shares, users or generated files, or the push subscriptions.
func (a *App) published(action string, res Result) {
	switch action {
	case "share.create", "share.update", "share.delete", "reset":
		a.Publish(EventState, map[string]int{"revision": res.Revision})
	case "apply", "user.add", "user.password", "user.delete", "user.link", "user.unlink", "service.start":
		rev := res.Revision
		if st, err := a.load(); err == nil {
			rev = st.Revision
		}
		a.Publish(EventState, map[string]int{"revision": rev})
	case "push.subscribe", "push.unsubscribe":
		a.Publish(EventPush, nil)
	}
}
