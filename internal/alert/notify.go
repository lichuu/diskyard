package alert

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"
)

// SendTimeout bounds every single attempt to deliver to one destination.
const SendTimeout = 15 * time.Second

// Result is the outcome for one destination.
type Result struct {
	// Destination is "webhook:<name>" or "email"; the app adds
	// "push:<id>" for each browser with notifications on.
	Destination string `json:"destination"`
	// Label names a push destination for a person (the browser's label);
	// empty for the others.
	Label string `json:"label,omitempty"`
	OK    bool   `json:"ok"`
	// Error says why delivery failed. It never contains a webhook URL beyond
	// its scheme and host, or any password.
	Error string `json:"error,omitempty"`
}

// Notifier delivers events to the destinations in a Config. It keeps no
// state between calls and is safe for concurrent use. It writes no logs; the
// caller decides what to log from the errors, which are safe to show.
type Notifier struct {
	cfg  Config
	host string

	// Replaceable by tests in this package.
	now     func() time.Time
	rootCAs *x509.CertPool  // nil: the system roots
	backoff []time.Duration // waits between attempts; len+1 attempts
	timeout time.Duration
	// The fixed endpoints of Pushover and Telegram.
	pushoverURL  string
	telegramBase string
}

// New returns a Notifier for a config that has passed Validate. host names
// this machine in messages.
func New(cfg Config, host string) *Notifier {
	return &Notifier{
		cfg:     cfg,
		host:    host,
		now:     time.Now,
		backoff: []time.Duration{2 * time.Second, 5 * time.Second},
		timeout: SendTimeout,

		pushoverURL:  PushoverURL,
		telegramBase: TelegramURL,
	}
}

// Destinations names every destination, in config order.
func (n *Notifier) Destinations() []string {
	var d []string
	for _, w := range n.cfg.Webhooks {
		d = append(d, "webhook:"+w.Name)
	}
	if n.cfg.Email != nil {
		d = append(d, "email")
	}
	return d
}

// Send delivers one batch of events to every destination at once and
// reports per destination, in the order of Destinations.
func (n *Notifier) Send(ctx context.Context, events []Event) []Result {
	dests := n.Destinations()
	batches := make([][]Event, len(dests))
	for i := range dests {
		batches[i] = events
	}
	return n.sendEach(ctx, dests, batches)
}

func (n *Notifier) sendEach(ctx context.Context, dests []string, batches [][]Event) []Result {
	results := make([]Result, len(dests))
	var wg sync.WaitGroup
	for i, d := range dests {
		results[i].Destination = d
		if len(batches[i]) == 0 {
			results[i].OK = true
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := n.sendTo(ctx, d, batches[i]); err != nil {
				results[i].Error = err.Error()
			} else {
				results[i].OK = true
			}
		}()
	}
	wg.Wait()
	return results
}

func (n *Notifier) sendTo(ctx context.Context, dest string, events []Event) error {
	for _, w := range n.cfg.Webhooks {
		if dest == "webhook:"+w.Name {
			return n.sendWebhook(ctx, w, events)
		}
	}
	if dest == "email" && n.cfg.Email != nil {
		return n.sendEmail(ctx, n.cfg.Email, events)
	}
	return fmt.Errorf("no destination named %s", dest)
}

// Flush queues events in st.Outbox for every destination, then tries to
// deliver everything queued: each destination gets, in one batch, every
// queued event it has not had yet. What a destination accepts is taken off
// its list; an event leaves the outbox once every destination has it.
// Events owed only to destinations no longer in the config are dropped.
//
// The returned error joins one sentence per failing destination; the events
// stay queued for the next call, so the caller must Save st either way.
func (n *Notifier) Flush(ctx context.Context, st *State, events []Event) error {
	dests := n.Destinations()
	st.Outbox = enqueue(st.Outbox, events, dests, n.now())
	kept := st.Outbox[:0]
	for _, q := range st.Outbox {
		q.To = slices.DeleteFunc(q.To, func(d string) bool { return !slices.Contains(dests, d) })
		if len(q.To) > 0 {
			kept = append(kept, q)
		}
	}
	st.Outbox = kept

	batches := make([][]Event, len(dests))
	for i, d := range dests {
		for _, q := range st.Outbox {
			if slices.Contains(q.To, d) {
				batches[i] = append(batches[i], q.Event)
			}
		}
	}
	results := n.sendEach(ctx, dests, batches)

	var errs []error
	delivered := map[string]bool{}
	for _, r := range results {
		if r.OK {
			delivered[r.Destination] = true
		} else {
			errs = append(errs, fmt.Errorf("%s: %s", r.Destination, r.Error))
		}
	}
	kept = st.Outbox[:0]
	for _, q := range st.Outbox {
		q.To = slices.DeleteFunc(q.To, func(d string) bool { return delivered[d] })
		if len(q.To) > 0 {
			kept = append(kept, q)
		}
	}
	st.Outbox = kept
	return errors.Join(errs...)
}

// Test sends one clearly labelled test message to every destination of the
// Notifier and reports per destination.
func (n *Notifier) Test(ctx context.Context) []Result {
	ev := Event{Kind: TestKind, Key: "diskyard:test", Text: testText(n.host), At: n.now()}
	return n.Send(ctx, []Event{ev})
}

// Check reads the secret files of the destination named dest
// ("webhook:<name>" or "email") and works out where its messages would go,
// as a send does, without sending anything. Its error is as safe to show as
// a send's: it names files, never what they hold.
func (n *Notifier) Check(dest string) error {
	for _, w := range n.cfg.Webhooks {
		if dest == "webhook:"+w.Name {
			_, _, err := n.destination(w)
			return err
		}
	}
	if e := n.cfg.Email; dest == "email" && e != nil {
		if e.Username != "" {
			_, err := readSecret("password_file", e.PasswordFile)
			return err
		}
		return nil
	}
	return fmt.Errorf("no destination named %s", dest)
}

// Test checks cfg, then sends one clearly labelled test message to every
// destination and reports per destination. A config that does not validate
// gives a single result for destination "config".
func Test(ctx context.Context, cfg Config) []Result {
	if err := cfg.Validate(); err != nil {
		return []Result{{Destination: "config", Error: err.Error()}}
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "this server"
	}
	return New(cfg, host).Test(ctx)
}

// transient marks a failure worth another attempt: a network error, an HTTP
// 5xx or 429, or an SMTP 4xx reply.
type transient struct{ err error }

func (t *transient) Error() string { return t.err.Error() }
func (t *transient) Unwrap() error { return t.err }

// retry runs attempt until it succeeds, fails for good, or the attempts are
// used up, waiting n.backoff between attempts.
func (n *Notifier) retry(ctx context.Context, attempt func(context.Context) error) error {
	for i := 0; ; i++ {
		err := attempt(ctx)
		if err == nil {
			return nil
		}
		var t *transient
		if !errors.As(err, &t) {
			return err
		}
		if i >= len(n.backoff) {
			if i == 0 {
				return t.err
			}
			return fmt.Errorf("%w (tried %d times)", t.err, i+1)
		}
		timer := time.NewTimer(n.backoff[i])
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w (gave up retrying: %v)", t.err, ctx.Err())
		case <-timer.C:
		}
	}
}
