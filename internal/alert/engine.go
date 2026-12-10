// Package alert tells the owner when something needs attention. Other
// packages report the problems they see as a list of Problem values; Evaluate
// decides what is new, what is still there and what has gone, and a Notifier
// delivers the result to webhooks and email.
//
// Evaluate is pure. The caller keeps the State between runs (Load and Save)
// and hands the events to Notifier.Flush, which keeps whatever could not be
// delivered in the state's outbox for the next run.
package alert

import (
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Problem is one thing that needs attention, as a producer sees it now.
type Problem struct {
	// Key is a stable identity, e.g. "disk:WD-ABC123:failing",
	// "pool:tank:degraded", "backup:offsite:stale", "service:samba:stopped".
	Key string
	// Text is one plain sentence naming the thing and what is wrong.
	Text string
}

// Kind says what happened to a problem.
type Kind string

const (
	// Raised: a problem that was not there before is now confirmed.
	Raised Kind = "raised"
	// Resolved: a raised problem has been gone long enough to count as fixed.
	Resolved Kind = "resolved"
	// Reminder: a raised problem is still there and was last announced at
	// least RemindEvery ago.
	Reminder Kind = "reminder"
	// Note is from diskyard itself about delivery, e.g. that queued alerts
	// had to be dropped. Evaluate never produces it.
	Note Kind = "note"
	// TestKind marks the message sent by Test.
	TestKind Kind = "test"
)

// Event is one thing to tell the owner.
type Event struct {
	Kind Kind      `json:"kind"`
	Key  string    `json:"key"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// Options tune Evaluate. Use DefaultOptions or Config.Options.
type Options struct {
	// Confirm is how many consecutive evaluations a problem must be present
	// before it is raised, and absent before it is resolved. 0 or less
	// means 2.
	Confirm int
	// RemindEvery is how often a problem that is still there is announced
	// again. 0 or less disables reminders.
	RemindEvery time.Duration
}

// DefaultOptions confirms over two evaluations and reminds once a day.
func DefaultOptions() Options {
	return Options{Confirm: DefaultConfirm, RemindEvery: DefaultRemind}
}

const (
	DefaultConfirm = 2
	DefaultRemind  = 24 * time.Hour
	// MaxTracked is how many problem keys the state holds. Problems beyond it
	// are not tracked; OverflowKey is raised instead.
	MaxTracked = 500
	// OverflowKey is the problem raised while more than MaxTracked problems
	// are reported. It does not count towards MaxTracked.
	OverflowKey  = "diskyard:too-many-problems"
	overflowText = "Too many problems to track. Open diskyard to see them all."
	// maxText caps a problem sentence, in characters.
	maxText = 500
	// stateVersion is written into every saved state.
	stateVersion = 1
)

// State is what Evaluate remembers between runs. It is saved as JSON.
type State struct {
	Version  int              `json:"version"`
	Problems map[string]Entry `json:"problems"`
	// Outbox holds events not yet delivered to every destination; see
	// Notifier.Flush. Evaluate leaves it alone.
	Outbox []Queued `json:"outbox"`
}

// Entry is what the state remembers about one problem key.
type Entry struct {
	Text      string    `json:"text"`
	FirstSeen time.Time `json:"first_seen"`
	// LastAnnounced is when it was last raised or reminded; zero until it
	// has been raised.
	LastAnnounced time.Time `json:"last_announced,omitzero"`
	Raised        bool      `json:"raised"`
	// Seen counts consecutive evaluations it was present, until raised.
	Seen int `json:"seen"`
	// Missed counts consecutive evaluations it was absent, once raised.
	Missed int `json:"missed"`
}

// Evaluate compares the problems reported now with what prev remembers and
// returns the new state and what to announce. It does no I/O and does not
// change prev.
//
// A problem is raised once it has been present for Confirm consecutive
// evaluations and resolved once it has been absent for as many; a problem
// that was never raised is forgotten as soon as it is absent, without an
// event. Events come in the order raised, reminder, resolved, each sorted by
// key. Duplicate keys in now count once; the last text wins.
func Evaluate(prev State, now []Problem, at time.Time, opt Options) (State, []Event) {
	confirm := opt.Confirm
	if confirm <= 0 {
		confirm = DefaultConfirm
	}
	next := State{Version: stateVersion, Problems: make(map[string]Entry, len(prev.Problems)), Outbox: prev.Outbox}
	for k, e := range prev.Problems {
		next.Problems[k] = e
	}

	current := make(map[string]string, len(now))
	for _, p := range now {
		if p.Key == OverflowKey {
			continue // reserved for diskyard itself
		}
		current[p.Key] = CleanText(p.Text, p.Key)
	}

	tracked := 0
	for k := range next.Problems {
		if k != OverflowKey {
			tracked++
		}
	}
	// New keys are taken in key order, so which ones fit under the cap does
	// not depend on the order producers reported them in.
	var fresh []string
	for k := range current {
		if _, ok := next.Problems[k]; !ok {
			fresh = append(fresh, k)
		}
	}
	sort.Strings(fresh)
	overflow := false
	for _, k := range fresh {
		if tracked >= MaxTracked {
			overflow = true
			delete(current, k)
			continue
		}
		tracked++
		next.Problems[k] = Entry{Text: current[k], FirstSeen: at}
	}
	if overflow {
		current[OverflowKey] = overflowText
		if _, ok := next.Problems[OverflowKey]; !ok {
			next.Problems[OverflowKey] = Entry{Text: overflowText, FirstSeen: at}
		}
	}

	var raised, reminders, resolved []Event
	keys := make([]string, 0, len(next.Problems))
	for k := range next.Problems {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		e := next.Problems[k]
		text, present := current[k]
		switch {
		case present:
			e.Text = text
			e.Missed = 0
			if !e.Raised {
				e.Seen++
				if e.Seen >= confirm {
					e.Raised, e.Seen, e.LastAnnounced = true, 0, at
					raised = append(raised, Event{Kind: Raised, Key: k, Text: e.Text, At: at})
				}
			} else if opt.RemindEvery > 0 && !at.Before(e.LastAnnounced.Add(opt.RemindEvery)) {
				e.LastAnnounced = at
				reminders = append(reminders, Event{Kind: Reminder, Key: k, Text: e.Text, At: at})
			}
			next.Problems[k] = e
		case !e.Raised:
			delete(next.Problems, k) // a blip that never got raised
		default:
			e.Missed++
			if e.Missed >= confirm {
				delete(next.Problems, k)
				resolved = append(resolved, Event{Kind: Resolved, Key: k, Text: e.Text, At: at})
				continue
			}
			next.Problems[k] = e
		}
	}
	events := append(append(raised, reminders...), resolved...)
	return next, events
}

// CleanText makes text safe to put anywhere a message goes: valid UTF-8, one
// line (every control or line-separator character becomes a space), trimmed,
// at most 500 characters. Empty text becomes fallback.
func CleanText(text, fallback string) string {
	s := clean(text)
	if s == "" {
		s = clean(fallback)
	}
	return s
}

func clean(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' || r == '\u0085' {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > maxText {
		s = string([]rune(s)[:maxText-1]) + "…"
	}
	return s
}
