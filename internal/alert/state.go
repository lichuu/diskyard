package alert

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"diskyard/internal/fileutil"
)

// MaxOutbox caps the events waiting for delivery. When more are queued the
// oldest are dropped and a note saying how many is kept in their place.
const MaxOutbox = 200

// DroppedKey is the key of the note that replaces dropped events.
const DroppedKey = "diskyard:alerts-dropped"

// Queued is an event waiting for delivery.
type Queued struct {
	Event Event `json:"event"`
	// To names the destinations that have not had it yet (Notifier
	// destination names, e.g. "webhook:phone", "email").
	To []string `json:"to"`
	// Dropped is set on the DroppedKey note: how many events it stands for.
	Dropped int `json:"dropped,omitempty"`
}

// NewState is the state of a fresh install.
func NewState() State {
	return State{Version: stateVersion, Problems: map[string]Entry{}, Outbox: []Queued{}}
}

// Load reads the state file. A missing file is a fresh start. A damaged file
// is an error, never an empty state: starting empty would raise every current
// problem again and lose the outbox.
func Load(path string) (State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), nil
	}
	if err != nil {
		return State{}, fmt.Errorf("alert state: %w", err)
	}
	damaged := func(why string) error {
		return fmt.Errorf("alert state file %s is damaged: %s; move it aside to start again, which announces every current problem anew", path, why)
	}
	var p *State
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return State{}, damaged(err.Error())
	}
	if p == nil {
		return State{}, damaged("it holds null")
	}
	if _, err := dec.Token(); err != io.EOF {
		return State{}, damaged("unexpected data after the JSON value")
	}
	st := *p
	switch {
	case st.Version != stateVersion:
		return State{}, damaged(fmt.Sprintf("version %d is not %d", st.Version, stateVersion))
	case len(st.Problems) > MaxTracked+1:
		return State{}, damaged(fmt.Sprintf("it tracks %d problems, more than %d", len(st.Problems), MaxTracked+1))
	case len(st.Outbox) > MaxOutbox:
		return State{}, damaged(fmt.Sprintf("its outbox holds %d events, more than %d", len(st.Outbox), MaxOutbox))
	}
	for k, e := range st.Problems {
		if e.Seen < 0 || e.Missed < 0 || (e.Raised && e.LastAnnounced.IsZero()) {
			return State{}, damaged(fmt.Sprintf("the entry for %q is inconsistent", k))
		}
	}
	if st.Problems == nil {
		st.Problems = map[string]Entry{}
	}
	if st.Outbox == nil {
		st.Outbox = []Queued{}
	}
	return st, nil
}

// Save replaces the state file atomically, readable by its owner only.
func Save(path string, st State) error {
	st.Version = stateVersion
	if st.Problems == nil {
		st.Problems = map[string]Entry{}
	}
	if st.Outbox == nil {
		st.Outbox = []Queued{}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(path, append(data, '\n'), 0o600)
}

// enqueue adds events for every destination in to, then keeps the outbox at
// MaxOutbox by dropping the oldest events into one note at the front, which
// is delivered to every destination that missed something.
func enqueue(outbox []Queued, events []Event, to []string, at time.Time) []Queued {
	out := slices.Clone(outbox)
	for _, e := range events {
		out = append(out, Queued{Event: e, To: slices.Clone(to)})
	}
	if len(out) <= MaxOutbox {
		return out
	}
	var note *Queued
	if out[0].Event.Key == DroppedKey && out[0].Event.Kind == Note {
		n := out[0]
		n.To = slices.Clone(n.To)
		note = &n
		out = out[1:]
	} else {
		note = &Queued{}
	}
	excess := len(out) - (MaxOutbox - 1)
	for _, q := range out[:excess] {
		note.Dropped++
		for _, d := range q.To {
			if !slices.Contains(note.To, d) {
				note.To = append(note.To, d)
			}
		}
	}
	note.Event = Event{Kind: Note, Key: DroppedKey, At: at, Text: droppedText(note.Dropped)}
	return append([]Queued{*note}, out[excess:]...)
}

func droppedText(n int) string {
	if n == 1 {
		return "1 older alert could not be delivered and was dropped."
	}
	return fmt.Sprintf("%d older alerts could not be delivered and were dropped.", n)
}
