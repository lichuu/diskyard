package alert

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func problems(keys ...string) []Problem {
	var ps []Problem
	for _, k := range keys {
		ps = append(ps, Problem{Key: k, Text: "Text of " + k + "."})
	}
	return ps
}

func describe(events []Event) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, string(e.Kind)+":"+e.Key)
	}
	return out
}

func TestEvaluate(t *testing.T) {
	type step struct {
		at   time.Duration // after t0
		now  []string
		want []string
	}
	day := 24 * time.Hour
	tests := []struct {
		name  string
		opt   Options
		steps []step
	}{
		{"raised after confirm", DefaultOptions(), []step{
			{0, []string{"a"}, nil},
			{time.Minute, []string{"a"}, []string{"raised:a"}},
			{2 * time.Minute, []string{"a"}, nil},
		}},
		{"zero options mean confirm 2", Options{}, []step{
			{0, []string{"a"}, nil},
			{time.Minute, []string{"a"}, []string{"raised:a"}},
		}},
		{"single blip ignored", DefaultOptions(), []step{
			{0, []string{"a"}, nil},
			{time.Minute, nil, nil},
			{2 * time.Minute, []string{"a"}, nil},
			{3 * time.Minute, nil, nil},
			{4 * time.Minute, nil, nil},
		}},
		{"presence must be consecutive", DefaultOptions(), []step{
			{0, []string{"a"}, nil},
			{time.Minute, nil, nil},
			{2 * time.Minute, []string{"a"}, nil},
			{3 * time.Minute, []string{"a"}, []string{"raised:a"}},
		}},
		{"resolved after confirm absences", DefaultOptions(), []step{
			{0, []string{"a"}, nil},
			{time.Minute, []string{"a"}, []string{"raised:a"}},
			{2 * time.Minute, nil, nil},
			{3 * time.Minute, nil, []string{"resolved:a"}},
			{4 * time.Minute, nil, nil},
		}},
		{"one failed read does not resolve", DefaultOptions(), []step{
			{0, []string{"a"}, nil},
			{time.Minute, []string{"a"}, []string{"raised:a"}},
			{2 * time.Minute, nil, nil},
			{3 * time.Minute, []string{"a"}, nil},
			{4 * time.Minute, nil, nil},
			{5 * time.Minute, nil, []string{"resolved:a"}},
		}},
		{"confirm 1 is immediate", Options{Confirm: 1}, []step{
			{0, []string{"a"}, []string{"raised:a"}},
			{time.Minute, nil, []string{"resolved:a"}},
		}},
		{"reminder timing", Options{Confirm: 1, RemindEvery: day}, []step{
			{0, []string{"a"}, []string{"raised:a"}},
			{day - time.Second, []string{"a"}, nil},
			{day, []string{"a"}, []string{"reminder:a"}},
			{day + time.Hour, []string{"a"}, nil},
			{2*day + time.Hour, []string{"a"}, []string{"reminder:a"}},
		}},
		{"no reminder while missing", Options{Confirm: 2, RemindEvery: time.Hour}, []step{
			{0, []string{"a"}, nil},
			{time.Minute, []string{"a"}, []string{"raised:a"}},
			{2 * time.Hour, nil, nil},
			{3 * time.Hour, []string{"a"}, []string{"reminder:a"}},
		}},
		{"reminders disabled", Options{Confirm: 1, RemindEvery: 0}, []step{
			{0, []string{"a"}, []string{"raised:a"}},
			{10 * day, []string{"a"}, nil},
		}},
		{"order raised, reminder, resolved, by key", Options{Confirm: 1, RemindEvery: time.Hour}, []step{
			{0, []string{"m", "z"}, []string{"raised:m", "raised:z"}},
			{2 * time.Hour, []string{"c", "b", "z"}, []string{"raised:b", "raised:c", "reminder:z", "resolved:m"}},
		}},
		{"duplicates count once", Options{Confirm: 1}, []step{
			{0, []string{"a", "a"}, []string{"raised:a"}},
		}},
		{"reserved key from a producer is ignored", Options{Confirm: 1}, []step{
			{0, []string{OverflowKey}, nil},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := NewState()
			for i, s := range tc.steps {
				var ev []Event
				st, ev = Evaluate(st, problems(s.now...), t0.Add(s.at), tc.opt)
				want := s.want
				if want == nil {
					want = []string{}
				}
				if got := describe(ev); !reflect.DeepEqual(got, want) {
					t.Fatalf("step %d: events %v, want %v", i, got, want)
				}
			}
		})
	}
}

func TestEvaluateEventFields(t *testing.T) {
	st, _ := Evaluate(NewState(), []Problem{{Key: "pool:tank:degraded", Text: "Pool tank is degraded."}}, t0, DefaultOptions())
	st, ev := Evaluate(st, []Problem{{Key: "pool:tank:degraded", Text: "Pool tank is degraded, 1 disk missing."}}, t0.Add(time.Minute), DefaultOptions())
	want := []Event{{Kind: Raised, Key: "pool:tank:degraded", Text: "Pool tank is degraded, 1 disk missing.", At: t0.Add(time.Minute)}}
	if !reflect.DeepEqual(ev, want) {
		t.Fatalf("got %+v", ev)
	}
	e := st.Problems["pool:tank:degraded"]
	if !e.FirstSeen.Equal(t0) || !e.LastAnnounced.Equal(t0.Add(time.Minute)) || !e.Raised {
		t.Fatalf("entry %+v", e)
	}
	_, ev = Evaluate(st, nil, t0.Add(2*time.Minute), Options{Confirm: 1})
	if len(ev) != 1 || ev[0].Kind != Resolved || ev[0].Text != "Pool tank is degraded, 1 disk missing." {
		t.Fatalf("resolved event %+v", ev)
	}
}

func TestEvaluateDoesNotChangePrev(t *testing.T) {
	prev, _ := Evaluate(NewState(), problems("a"), t0, DefaultOptions())
	before := fmt.Sprintf("%+v", prev)
	_, _ = Evaluate(prev, problems("a", "b"), t0.Add(time.Minute), DefaultOptions())
	_, _ = Evaluate(prev, nil, t0.Add(time.Minute), DefaultOptions())
	if after := fmt.Sprintf("%+v", prev); after != before {
		t.Fatalf("prev changed:\n%s\n%s", before, after)
	}
}

func TestEvaluateCleansText(t *testing.T) {
	st, ev := Evaluate(NewState(), []Problem{
		{Key: "k1", Text: "Disk sda\r\nBcc: evil@example.com\tfailing ."},
		{Key: "k2", Text: " \x00 "},
		{Key: "k3", Text: strings.Repeat("x", 600)},
	}, t0, Options{Confirm: 1})
	if ev[0].Text != "Disk sda Bcc: evil@example.com failing ." {
		t.Fatalf("k1 text %q", ev[0].Text)
	}
	if ev[1].Text != "k2" {
		t.Fatalf("empty text should fall back to the key, got %q", ev[1].Text)
	}
	if n := len([]rune(st.Problems["k3"].Text)); n != 500 || !strings.HasSuffix(st.Problems["k3"].Text, "…") {
		t.Fatalf("k3 has %d characters", n)
	}
}

func TestEvaluateCap(t *testing.T) {
	opt := Options{Confirm: 2}
	var base []string
	for i := range MaxTracked {
		base = append(base, fmt.Sprintf("p%03d", i))
	}
	st := NewState()
	st, _ = Evaluate(st, problems(base...), t0, opt)
	st, ev := Evaluate(st, problems(base...), t0.Add(time.Minute), opt)
	if len(ev) != MaxTracked || len(st.Problems) != MaxTracked {
		t.Fatalf("%d events, %d tracked", len(ev), len(st.Problems))
	}

	over := append(append([]string{}, base...), "zz1", "zz2")
	want := [][]string{{}, {"raised:" + OverflowKey}, {}, {}}
	for i, w := range want {
		st, ev = Evaluate(st, problems(over...), t0.Add(time.Duration(2+i)*time.Minute), opt)
		if got := describe(ev); !reflect.DeepEqual(got, w) {
			t.Fatalf("overflow step %d: %v, want %v", i, got, w)
		}
		if len(st.Problems) != MaxTracked+1 {
			t.Fatalf("overflow step %d: %d tracked", i, len(st.Problems))
		}
		if _, ok := st.Problems["zz1"]; ok {
			t.Fatal("a problem beyond the cap was tracked")
		}
	}
	if e := st.Problems[OverflowKey]; e.Text != overflowText {
		t.Fatalf("overflow text %q", e.Text)
	}

	// Room again once p000 has resolved (a raised problem holds its slot
	// until then): the overflow resolves after confirm evaluations and the
	// extra problem starts being tracked.
	fewer := append(append([]string{}, base[1:]...), "zz1")
	for i, w := range [][]string{
		{},
		{"resolved:p000"},
		{},
		{"raised:zz1", "resolved:" + OverflowKey},
	} {
		st, ev = Evaluate(st, problems(fewer...), t0.Add(time.Duration(10+i)*time.Minute), opt)
		if got := describe(ev); !reflect.DeepEqual(got, w) {
			t.Fatalf("room step %d: %v, want %v", i, got, w)
		}
	}
	if _, ok := st.Problems[OverflowKey]; ok {
		t.Fatal("overflow entry kept after resolving")
	}
	if len(st.Problems) != MaxTracked {
		t.Fatalf("%d tracked at the end", len(st.Problems))
	}
}

func TestEnqueue(t *testing.T) {
	ev := func(i int) Event { return Event{Kind: Raised, Key: fmt.Sprintf("k%d", i), At: t0} }
	all := []string{"webhook:a", "email"}

	out := enqueue(nil, []Event{ev(0), ev(1)}, all, t0)
	if len(out) != 2 || !reflect.DeepEqual(out[1].To, all) {
		t.Fatalf("under the cap: %+v", out)
	}

	// 199 owed to email only, then 3 more for both: 2 oldest dropped.
	var start []Queued
	for i := range MaxOutbox - 1 {
		start = append(start, Queued{Event: ev(i), To: []string{"email"}})
	}
	out = enqueue(start, []Event{ev(1000), ev(1001), ev(1002)}, all, t0.Add(time.Hour))
	if len(out) != MaxOutbox {
		t.Fatalf("len %d", len(out))
	}
	note := out[0]
	if note.Event.Kind != Note || note.Event.Key != DroppedKey || note.Dropped != 3 ||
		note.Event.Text != "3 older alerts could not be delivered and were dropped." ||
		!reflect.DeepEqual(note.To, []string{"email"}) || !note.Event.At.Equal(t0.Add(time.Hour)) {
		t.Fatalf("note %+v", note)
	}
	if out[1].Event.Key != "k3" || out[len(out)-1].Event.Key != "k1002" {
		t.Fatalf("kept the wrong events: first %s last %s", out[1].Event.Key, out[len(out)-1].Event.Key)
	}
	if len(start) != MaxOutbox-1 || start[0].Event.Key != "k0" {
		t.Fatal("enqueue changed its input")
	}

	// A second overflow adds to the same note and its destinations.
	out = enqueue(out, []Event{ev(2000)}, []string{"webhook:a"}, t0.Add(2*time.Hour))
	if len(out) != MaxOutbox || out[0].Dropped != 4 || out[0].Event.Text != "4 older alerts could not be delivered and were dropped." {
		t.Fatalf("second note %+v", out[0])
	}
	if out[1].Event.Key != "k4" {
		t.Fatalf("after second drop first kept is %s", out[1].Event.Key)
	}
	if !reflect.DeepEqual(out[0].To, []string{"email"}) {
		t.Fatalf("note destinations %v", out[0].To)
	}
	if droppedText(1) != "1 older alert could not be delivered and was dropped." {
		t.Fatal(droppedText(1))
	}
}
