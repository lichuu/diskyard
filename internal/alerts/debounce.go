package alerts

import (
	"sort"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

type debounceOptions struct {
	// Confirm is how many consecutive evaluations a problem must be present
	// before it is raised, and absent before it is resolved.
	Confirm int
	// Remind is how often a raised problem that is still there is sent
	// again; 0 turns reminders off.
	Remind time.Duration
}

// Event kinds, also the outbox's delivery kinds.
const (
	eventRaised   = "raised"
	eventReminder = "reminder"
	eventResolved = "resolved"
	eventTest     = "test"
)

type event struct {
	Kind  string
	Alert domain.ActiveAlert
}

// advance compares what is tracked with the problems found now and returns
// the rows to write and the events to announce. It does no I/O.
//
//   - A new problem is raised once present for Confirm evaluations in a row;
//     one that goes away before that is forgotten without a word.
//   - A raised problem is resolved once absent for Confirm evaluations in a
//     row, and reminded every Remind while present.
//   - A raised warning that becomes critical is raised again, so destinations
//     that only take critical alerts hear about it.
//   - A problem from a source that could not be read this time (held) is
//     neither confirmed nor resolved: a failed inspection says nothing about
//     whether the problem is still there.
func advance(prev []store.AlertState, g gathered, at time.Time, opt debounceOptions) (store.AlertChanges, []event) {
	confirm := max(opt.Confirm, 1)
	stamp := at.UTC().Format(time.RFC3339Nano)
	current := make(map[string]problem, len(g.problems))
	for _, p := range g.problems {
		current[p.Key] = p
	}
	var ch store.AlertChanges
	var raised, reminders, resolved []event
	seen := make(map[string]bool, len(prev))

	remindDue := func(s store.AlertState) bool {
		if opt.Remind <= 0 {
			return false
		}
		last, err := time.Parse(time.RFC3339Nano, s.LastAnnounced)
		return err != nil || !at.Before(last.Add(opt.Remind))
	}

	sort.Slice(prev, func(i, j int) bool { return prev[i].Key < prev[j].Key })
	for _, s := range prev {
		seen[s.Key] = true
		p, present := current[s.Key]
		switch {
		case present:
			escalated := s.Raised && s.Level != "critical" && p.Level == "critical"
			s.Source, s.Level, s.Message, s.LastSeen, s.Missed = p.Source, p.Level, p.Message, stamp, 0
			switch {
			case !s.Raised:
				s.Seen++
				if s.Seen >= confirm {
					s.Raised, s.Seen, s.LastAnnounced = true, 0, stamp
					raised = append(raised, event{Kind: eventRaised, Alert: s.ActiveAlert})
				}
			case escalated:
				s.LastAnnounced = stamp
				raised = append(raised, event{Kind: eventRaised, Alert: s.ActiveAlert})
			case remindDue(s):
				s.LastAnnounced = stamp
				reminders = append(reminders, event{Kind: eventReminder, Alert: s.ActiveAlert})
			}
			ch.Upsert = append(ch.Upsert, s)
		case g.held(s):
			if s.Raised && remindDue(s) {
				s.LastAnnounced = stamp
				reminders = append(reminders, event{Kind: eventReminder, Alert: s.ActiveAlert})
				ch.Upsert = append(ch.Upsert, s)
			}
		case !s.Raised:
			ch.Forget = append(ch.Forget, s.Key)
		default:
			s.Missed++
			if s.Missed >= confirm {
				ch.Resolve = append(ch.Resolve, s.Key)
				resolved = append(resolved, event{Kind: eventResolved, Alert: s.ActiveAlert})
				continue
			}
			ch.Upsert = append(ch.Upsert, s)
		}
	}

	keys := make([]string, 0, len(current))
	for k := range current {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		p := current[k]
		s := store.AlertState{ActiveAlert: domain.ActiveAlert{
			Key: p.Key, Source: p.Source, Level: p.Level, Message: p.Message, FirstSeen: stamp, LastSeen: stamp,
		}, Seen: 1}
		if confirm <= 1 {
			s.Raised, s.Seen, s.LastAnnounced = true, 0, stamp
			raised = append(raised, event{Kind: eventRaised, Alert: s.ActiveAlert})
		}
		ch.Upsert = append(ch.Upsert, s)
	}
	events := append(append(raised, reminders...), resolved...)
	return ch, events
}
