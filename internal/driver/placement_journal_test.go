package driver

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

const testSum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var (
	testSource = HandoffFileID{Device: 2048, Inode: 1234567, Size: 10 << 20, ModTime: 1765000000123456789}
	testStaged = HandoffFileID{Device: 2049, Inode: 7654321, Size: 10 << 20, ModTime: 1765000000123456789}
)

// handoffRecord returns a record that passes every check, so a test only has to
// change what it is about.
func handoffRecord(op, rel string) HandoffRecord {
	return HandoffRecord{
		OpID: op, RuleID: "rule-7", RuleRev: 3,
		RelPath: rel, SrcFilesystem: 2048, SrcDirectory: "/mnt/fast/imports",
		DstFilesystem: 2049, DstDirectory: "/mnt/archive/imports",
		Source: testSource, Phase: PhasePlanned,
	}
}

// fillFor fills in what only one step can know, as the mover would.
func fillFor(p HandoffPhase) func(*HandoffRecord) {
	switch p {
	case PhaseCopied:
		return func(r *HandoffRecord) { r.Staged = testStaged; r.SHA256 = testSum }
	case PhaseRetired:
		return func(r *HandoffRecord) { r.Recovery = r.Source }
	}
	return nil
}

func openJournal(t *testing.T, dir string) *HandoffJournal {
	t.Helper()
	j, err := OpenHandoffJournal(dir)
	if err != nil {
		t.Fatalf("open journal in %s: %v", dir, err)
	}
	return j
}

func openJournalWith(t *testing.T, dir string, fsys handoffFS) *HandoffJournal {
	t.Helper()
	j, err := openHandoffJournal(dir, fsys)
	if err != nil {
		t.Fatalf("open journal in %s: %v", dir, err)
	}
	return j
}

// recordAt builds a complete record in one phase, the way the steps would leave
// it, without a journal or a filesystem.
func recordAt(p HandoffPhase) HandoffRecord {
	rec := handoffRecord("op-table", "incoming/clip.mkv")
	if p == PhasePlanned || p == PhaseAborted {
		rec.Phase = p
		return rec
	}
	for _, ph := range []HandoffPhase{PhaseCopied, PhasePublished, PhaseRetired, PhaseReleased} {
		rec.Phase = ph
		if f := fillFor(ph); f != nil {
			f(&rec)
		}
		if ph == p {
			return rec
		}
	}
	rec.Phase = p
	return rec
}

// walkTo takes a record from intent to a phase by the only route the journal
// allows, and returns the record as stored.
func walkTo(t *testing.T, j *HandoffJournal, rec HandoffRecord, to HandoffPhase) HandoffRecord {
	t.Helper()
	if err := j.Begin(rec); err != nil {
		t.Fatalf("Begin %s: %v", rec.RelPath, err)
	}
	if to == PhasePlanned {
		return rec
	}
	if to == PhaseAborted {
		r, err := j.Advance(rec.OpID, PhaseAborted, nil)
		if err != nil {
			t.Fatalf("advance to %s: %v", PhaseAborted, err)
		}
		return r
	}
	for _, ph := range []HandoffPhase{PhaseCopied, PhasePublished, PhaseRetired, PhaseReleased} {
		r, err := j.Advance(rec.OpID, ph, fillFor(ph))
		if err != nil {
			t.Fatalf("advance to %s: %v", ph, err)
		}
		if ph == to {
			return r
		}
	}
	t.Fatalf("%s is not on the path from %s", to, PhasePlanned)
	return HandoffRecord{}
}

func recordFile(t *testing.T, dir, relPath string) []byte {
	t.Helper()
	return readRaw(t, dir, handoffFileName(relPath))
}

// TestHandoffJournalPersistsEachTransition checks that every step of a handoff
// is on disk before the call returns, by reading the directory again with a new
// journal each time.
func TestHandoffJournalPersistsEachTransition(t *testing.T) {
	for _, phase := range []HandoffPhase{PhasePlanned, PhaseCopied, PhasePublished, PhaseRetired, PhaseReleased} {
		t.Run(string(phase), func(t *testing.T) {
			dir := t.TempDir()
			rec := handoffRecord("op-persist", "incoming/clip.mkv")
			want := walkTo(t, openJournal(t, dir), rec, phase)

			back := openJournal(t, dir)
			got, ok := back.Get(want.OpID)
			if !ok || got != want {
				t.Errorf("after reopen the record is %+v (found %v), want %+v", got, ok, want)
			}
			unfinished := back.Unfinished()
			if phase == PhaseReleased {
				if len(unfinished) != 0 {
					t.Errorf("a released handoff is still listed as work: %v", unfinished)
				}
			} else if len(unfinished) != 1 || unfinished[0] != want {
				t.Errorf("Unfinished after reopen is %v, want just %+v", unfinished, want)
			}
			if c := back.Corrupt(); len(c) != 0 {
				t.Errorf("a record the journal wrote itself is reported corrupt: %v", c)
			}
		})
	}
}

// TestHandoffJournalAllowsOnlyTheNextPhase checks the whole transition table:
// forward one step or, while the original is still in place, to aborted.
func TestHandoffJournalAllowsOnlyTheNextPhase(t *testing.T) {
	all := []HandoffPhase{PhasePlanned, PhaseCopied, PhasePublished, PhaseRetired, PhaseReleased, PhaseAborted}
	// What the specification allows: the next phase along the path, and aborting
	// only before the original has been retired.
	allowed := map[HandoffPhase][]HandoffPhase{
		PhasePlanned:   {PhaseCopied, PhaseAborted},
		PhaseCopied:    {PhasePublished, PhaseAborted},
		PhasePublished: {PhaseRetired, PhaseAborted},
		PhaseRetired:   {PhaseReleased},
		PhaseReleased:  {},
		PhaseAborted:   {},
	}
	for _, from := range all {
		for _, to := range all {
			t.Run(string(from)+"_to_"+string(to), func(t *testing.T) {
				dir := t.TempDir()
				rec := handoffRecord("op-table", "incoming/clip.mkv")
				j := openJournal(t, dir)
				cur := walkTo(t, j, rec, from)

				got, err := j.Advance(rec.OpID, to, fillFor(to))
				if slices.Contains(allowed[from], to) {
					if err != nil {
						t.Fatalf("%s to %s: %v", from, to, err)
					}
					if got.Phase != to || got.OpID != rec.OpID || got.RelPath != rec.RelPath {
						t.Errorf("%s to %s stored %+v", from, to, got)
					}
					if back, ok := openJournal(t, dir).Get(rec.OpID); !ok || back != got {
						t.Errorf("the new state reads back as %+v (found %v), want %+v", back, ok, got)
					}
					return
				}
				if !errors.Is(err, ErrHandoffTransition) {
					t.Fatalf("%s to %s: got %v, want %v", from, to, err, ErrHandoffTransition)
				}
				if now, _ := j.Get(rec.OpID); now != cur {
					t.Errorf("a refused transition changed the record to %+v", now)
				}
				if now, ok := openJournal(t, dir).Get(rec.OpID); !ok || now != cur {
					t.Errorf("a refused transition changed the record on disk to %+v (found %v)", now, ok)
				}
			})
		}
	}
}

// TestHandoffJournalIncompletePhaseIsRefused: a phase that does not know what it
// is a phase of cannot be recorded.
func TestHandoffJournalIncompletePhaseIsRefused(t *testing.T) {
	dir := t.TempDir()
	rec := handoffRecord("op-incomplete", "incoming/clip.mkv")
	j := openJournal(t, dir)
	if err := j.Begin(rec); err != nil {
		t.Fatalf("Begin: %v", err)
	}

	// Copied without the staged identity and checksum.
	if _, err := j.Advance(rec.OpID, PhaseCopied, nil); err == nil {
		t.Fatal("phase copied was accepted with nothing to identify the staged file")
	}
	if _, err := j.Advance(rec.OpID, PhaseCopied, func(r *HandoffRecord) { r.Staged = testStaged }); err == nil {
		t.Fatal("phase copied was accepted without a checksum")
	}
	if _, err := j.Advance(rec.OpID, PhaseCopied, fillFor(PhaseCopied)); err != nil {
		t.Fatalf("complete copied record refused: %v", err)
	}
	before := recordFile(t, dir, rec.RelPath)
	// Retired without an identity for the file in recovery storage.
	if _, err := j.Advance(rec.OpID, PhaseRetired, nil); err == nil {
		t.Fatal("phase retired was accepted with no recovery identity")
	}
	if got, _ := j.Get(rec.OpID); got.Phase != PhaseCopied {
		t.Errorf("the record is now %s, want %s", got.Phase, PhaseCopied)
	}
	if after := recordFile(t, dir, rec.RelPath); string(after) != string(before) {
		t.Error("a refused transition rewrote the record on disk")
	}
}

// TestHandoffJournalRejectsBadRecords: nothing unusable gets in.
func TestHandoffJournalRejectsBadRecords(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		change func(*HandoffRecord)
	}{
		{"no operation id", "a.bin", func(r *HandoffRecord) { r.OpID = "" }},
		{"no rule id", "a.bin", func(r *HandoffRecord) { r.RuleID = "" }},
		{"no source identity", "a.bin", func(r *HandoffRecord) { r.Source = HandoffFileID{} }},
		{"no source directory", "a.bin", func(r *HandoffRecord) { r.SrcDirectory = "" }},
		{"no destination filesystem", "a.bin", func(r *HandoffRecord) { r.DstFilesystem = 0 }},
		{"an absolute path", "/etc/passwd", nil},
		{"an escaping path", "a/../../b", nil},
		{"a dotted path", "./a", nil},
		{"an empty path", "", nil},
		{"an empty component", "a//b", nil},
		{"a non-UTF-8 path", "bad\xff", nil},
		{"a nested operation name", "a.bin", func(r *HandoffRecord) { r.OpID = "part/name" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rec := handoffRecord("op-bad", tc.path)
			if tc.change != nil {
				tc.change(&rec)
			}
			j := openJournal(t, dir)
			if err := j.Begin(rec); err == nil {
				t.Fatalf("a record with %s was accepted", tc.name)
			}
			if u := j.Unfinished(); len(u) != 0 {
				t.Errorf("a rejected record was kept: %v", u)
			}
		})
	}
}

// TestHandoffJournalHoldsAPathItAlreadyDescribes: one handoff at a time per path,
// and one operation id per handoff. A released one leaves the path free.
func TestHandoffJournalHoldsAPathItAlreadyDescribes(t *testing.T) {
	dir := t.TempDir()
	j := openJournal(t, dir)
	first := handoffRecord("op-1", "incoming/clip.mkv")
	if err := j.Begin(first); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := j.Begin(handoffRecord("op-2", "incoming/clip.mkv")); !errors.Is(err, ErrHandoffExists) {
		t.Errorf("a second handoff for the same path: got %v, want %v", err, ErrHandoffExists)
	}
	if err := j.Begin(handoffRecord("op-1", "other/file.bin")); !errors.Is(err, ErrHandoffExists) {
		t.Errorf("a repeated operation id: got %v, want %v", err, ErrHandoffExists)
	}
	// Another path is unaffected.
	if err := j.Begin(handoffRecord("op-3", "incoming/other.mkv")); err != nil {
		t.Errorf("Begin for another path: %v", err)
	}
	// A phase the caller invents is not a way to start anywhere else.
	if err := j.Begin(handoffRecord("op-4", "incoming/third.mkv")); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	started := handoffRecord("op-5", "incoming/fifth.mkv")
	started.Phase = PhaseRetired
	if err := j.Begin(started); err == nil {
		t.Error("a new record was accepted already in phase retired")
	}

	// An aborted handoff still holds its path: what it left behind is unresolved.
	if _, err := j.Advance("op-3", PhaseAborted, nil); err != nil {
		t.Fatalf("abort: %v", err)
	}
	if err := j.Begin(handoffRecord("op-6", "incoming/other.mkv")); !errors.Is(err, ErrHandoffExists) {
		t.Errorf("a path held by an aborted handoff: got %v, want %v", err, ErrHandoffExists)
	}
	// A released one does not.
	if err := j.Begin(handoffRecord("op-7", "incoming/seventh.mkv")); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := j.Advance("op-7", PhaseCopied, fillFor(PhaseCopied)); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if _, err := j.Advance("op-7", PhasePublished, nil); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if _, err := j.Advance("op-7", PhaseRetired, fillFor(PhaseRetired)); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if _, err := j.Advance("op-7", PhaseReleased, nil); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if err := j.Begin(handoffRecord("op-8", "incoming/seventh.mkv")); err != nil {
		t.Errorf("a path whose last handoff was released is still held: %v", err)
	}
	// Only a handoff that has stopped can be forgotten.
	if err := j.Forget("op-8"); err == nil {
		t.Error("an unfinished handoff was forgotten")
	}
	if err := j.Forget("op-7"); err != nil {
		t.Errorf("Forget: %v", err)
	}
	if _, ok := j.Get("op-7"); ok {
		t.Error("a forgotten record is still held")
	}
	if err := j.Forget("op-7"); err != nil {
		t.Errorf("forgetting the same handoff twice: %v", err)
	}
	if _, ok := openJournal(t, dir).Get("op-7"); ok {
		t.Error("a forgotten record came back after a reopen")
	}
}

// TestHandoffJournalFailedSaveKeepsTheOldRecord: a flush that fails returns an
// error, leaves the record that was there readable, and leaves no junk behind.
func TestHandoffJournalFailedSaveKeepsTheOldRecord(t *testing.T) {
	dir := t.TempDir()
	rec := handoffRecord("op-fail", "incoming/clip.mkv")
	j := openJournal(t, dir)
	if err := j.Begin(rec); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	before := recordFile(t, dir, rec.RelPath)

	fsys := &failFS{handoffFS: osHandoffFS{}, op: "sync"}
	broken := openJournalWith(t, dir, fsys)
	if _, err := broken.Advance(rec.OpID, PhaseCopied, fillFor(PhaseCopied)); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("advancing with a failing flush: got %v, want the simulated failure", err)
	}
	if got, _ := broken.Get(rec.OpID); got.Phase != PhasePlanned {
		t.Errorf("the journal now believes the record is %s", got.Phase)
	}
	if after := recordFile(t, dir, rec.RelPath); string(after) != string(before) {
		t.Error("the record on disk changed")
	}
	if got, ok := openJournal(t, dir).Get(rec.OpID); !ok || got.Phase != PhasePlanned {
		t.Errorf("a new journal reads it as %+v (found %v)", got, ok)
	}
	// Nothing was left for the next run to wonder about.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the state directory: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("a temporary file was left behind: %s", e.Name())
		}
	}
}

// TestHandoffJournalCrashAtEveryStep makes one filesystem operation fail during
// each of the writes a handoff makes, then reads the directory again with a new
// journal. Afterwards a record is always the state from before that step or the
// state from after it, never neither.
func TestHandoffJournalCrashAtEveryStep(t *testing.T) {
	rec := handoffRecord("op-crash", "incoming/clip.mkv")
	// What the directory holds after each step that reported success; the last
	// entry is the zero record, meaning the record is gone.
	states := []HandoffRecord{
		func() HandoffRecord { r := rec; r.Phase = PhasePlanned; return r }(),
		recordFrom(rec, PhaseCopied),
		recordFrom(rec, PhasePublished),
		recordFrom(rec, PhaseRetired),
		recordFrom(rec, PhaseReleased),
		{},
	}
	steps := []func(*HandoffJournal) error{
		func(j *HandoffJournal) error { return j.Begin(rec) },
		func(j *HandoffJournal) error {
			_, err := j.Advance(rec.OpID, PhaseCopied, fillFor(PhaseCopied))
			return err
		},
		func(j *HandoffJournal) error { _, err := j.Advance(rec.OpID, PhasePublished, nil); return err },
		func(j *HandoffJournal) error {
			_, err := j.Advance(rec.OpID, PhaseRetired, fillFor(PhaseRetired))
			return err
		},
		func(j *HandoffJournal) error { _, err := j.Advance(rec.OpID, PhaseReleased, nil); return err },
		func(j *HandoffJournal) error { return j.Forget(rec.OpID) },
	}
	// The states a record may legitimately be absent in: before it began, and
	// after a released handoff was forgotten.
	absentOK := []bool{true, false, false, false, false, true}
	// Every operation a step that writes performs, plus the remove that only
	// Forget does. An operation a step never reaches would prove nothing, so the
	// test says so rather than passing quietly.
	ops := []string{"create", "write", "sync", "close", "rename", "dirsync", "remove"}
	writes := func(op string, i int) bool {
		if op == "remove" {
			return i == len(steps)-1
		}
		return i < len(steps)-1
	}

	for _, op := range ops {
		for i, step := range steps {
			t.Run(op+"_during_step_"+itoa(i), func(t *testing.T) {
				dir := t.TempDir()
				fsys := &failFS{handoffFS: osHandoffFS{}}
				j := openJournalWith(t, dir, fsys)
				for k := 0; k < i; k++ {
					fsys.op = ""
					if err := steps[k](j); err != nil {
						t.Fatalf("step %d: %v", k, err)
					}
				}
				fsys.op = op
				err := step(j)
				fsys.op = ""

				back := openJournal(t, dir)
				got, present := back.Get(rec.OpID)
				if writes(op, i) && !fsys.failed {
					t.Fatalf("step %d never did a %s, so nothing was tested", i, op)
				}
				if err != nil && !errors.Is(err, errSimulatedCrash) {
					t.Fatalf("a failing %s returned %v, want the simulated failure", op, err)
				}
				if err == nil {
					want := states[i]
					switch {
					case want == (HandoffRecord{}):
						if present {
							t.Fatalf("forgetting a released handoff left %+v", got)
						}
					case !present || got != want:
						t.Fatalf("a step that reported success leaves %+v (found %v), want %+v", got, present, want)
					}
					return
				}
				if !present {
					if !absentOK[i] {
						t.Errorf("a crash at %s left no record at all: neither the state before that step nor after it", op)
					}
					return
				}
				var beforeState HandoffRecord
				if i > 0 {
					beforeState = states[i-1]
				}
				if got != beforeState && got != states[i] {
					t.Errorf("a crash at %s left a record that is neither the state before that step nor after it: %+v", op, got)
				}
			})
		}
	}
}

// recordFrom builds the record the journal holds when a handoff reaches a phase.
func recordFrom(rec HandoffRecord, p HandoffPhase) HandoffRecord {
	out := rec
	out.Phase = PhasePlanned
	for _, ph := range []HandoffPhase{PhaseCopied, PhasePublished, PhaseRetired, PhaseReleased} {
		out.Phase = ph
		if f := fillFor(ph); f != nil {
			f(&out)
		}
		if ph == p {
			return out
		}
	}
	return out
}

func itoa(i int) string { return string(rune('0' + i)) }

// TestHandoffJournalKeepsAndReportsCorruptRecords: a record that cannot be read
// stays exactly as it is, is reported, and blocks new work for its path.
func TestHandoffJournalKeepsAndReportsCorruptRecords(t *testing.T) {
	rec := handoffRecord("op-corrupt", "incoming/clip.mkv")
	whole := func(t *testing.T) []byte {
		dir := t.TempDir()
		j := openJournal(t, dir)
		if err := j.Begin(rec); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		return recordFile(t, dir, rec.RelPath)
	}
	good := whole(t)

	cases := []struct {
		name        string
		raw         func(t *testing.T) []byte
		wantPath    string
		wantProblem string
	}{
		{"truncated", func(*testing.T) []byte { return good[:len(good)/2] }, rec.RelPath, "incomplete or damaged record"},
		{"empty", func(*testing.T) []byte { return nil }, rec.RelPath, "incomplete or damaged record"},
		{"no fields", func(*testing.T) []byte { return []byte("{}\n") }, rec.RelPath, `unknown phase ""`},
		{"no operation id", func(*testing.T) []byte {
			r := handoffRecord("", rec.RelPath)
			raw, _ := json.Marshal(r)
			return append(raw, '\n')
		}, rec.RelPath, "no operation id"},
		{"unknown phase", func(*testing.T) []byte {
			r := recordAt(PhaseRetired)
			r.RelPath = rec.RelPath
			r.OpID = rec.OpID
			r.Phase = "retiring"
			raw, _ := json.Marshal(r)
			return append(raw, '\n')
		}, rec.RelPath, `unknown phase "retiring"`},
		{"not ours", func(*testing.T) []byte { return []byte("{}\n") }, "", "not a handoff record"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			j := openJournal(t, dir)
			if err := j.Begin(rec); err != nil {
				t.Fatalf("Begin: %v", err)
			}
			raw := tc.raw(t)
			name := handoffFileName(rec.RelPath)
			if tc.wantPath == "" {
				name = journalPrefix + "notes.json" // marked as ours, but not a name we write
			}
			if err := os.WriteFile(dir+"/"+name, raw, 0o600); err != nil {
				t.Fatalf("write over %s: %v", name, err)
			}

			back := openJournal(t, dir)
			corrupt := back.Corrupt()
			if len(corrupt) != 1 {
				t.Fatalf("corrupt records: %v, want one", corrupt)
			}
			if corrupt[0].File != name || corrupt[0].Path != tc.wantPath {
				t.Errorf("reported as %+v, want path %q in file %s", corrupt[0], tc.wantPath, name)
			}
			if !strings.Contains(corrupt[0].Problem, tc.wantProblem) {
				t.Errorf("problem %q, want it to mention %q", corrupt[0].Problem, tc.wantProblem)
			}
			if u := back.Unfinished(); tc.wantPath == "" {
				// A file that is not one of our records changes nothing: the handoff
				// this directory really describes is still there.
				if len(u) != 1 || u[0] != rec {
					t.Errorf("Unfinished is %v, want the record that is really there", u)
				}
				if err := back.Begin(handoffRecord("op-new", rec.RelPath)); !errors.Is(err, ErrHandoffExists) {
					t.Errorf("new work for a path with a live record: got %v, want %v", err, ErrHandoffExists)
				}
			} else {
				if len(u) != 0 {
					t.Errorf("an unreadable record was loaded as work: %v", u)
				}
				if err := back.Begin(handoffRecord("op-new", rec.RelPath)); !errors.Is(err, ErrHandoffBlocked) {
					t.Errorf("new work for the blocked path: got %v, want %v", err, ErrHandoffBlocked)
				}
			}
			// Another path is still open for business.
			if err := back.Begin(handoffRecord("op-new", "incoming/other.mkv")); err != nil {
				t.Errorf("new work for another path: %v", err)
			}
			if onDisk := readRaw(t, dir, name); string(onDisk) != string(raw) {
				t.Error("the unreadable record was rewritten")
			}
			// Once someone who can see the files has taken the record away, the
			// path is free.
			if tc.wantPath != "" {
				if err := os.Remove(dir + "/" + name); err != nil {
					t.Fatal(err)
				}
				cleared := openJournal(t, dir)
				if err := cleared.Begin(handoffRecord("op-later", rec.RelPath)); err != nil {
					t.Errorf("after the unreadable record was dealt with: %v", err)
				}
			}
		})
	}
}

// TestHandoffJournalRecordsForAnotherPath: a record that contradicts the name it
// is stored under is not trusted.
func TestHandoffJournalRecordsForAnotherPath(t *testing.T) {
	dir := t.TempDir()
	other := handoffRecord("op-moved", "incoming/other.mkv")
	raw, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/"+handoffFileName("incoming/clip.mkv"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	j := openJournal(t, dir)
	corrupt := j.Corrupt()
	if len(corrupt) != 1 || !strings.Contains(corrupt[0].Problem, "not the path its name gives") {
		t.Fatalf("corrupt records: %v", corrupt)
	}
	if corrupt[0].Path != "incoming/clip.mkv" {
		t.Errorf("it blocks %q, want the path the file names", corrupt[0].Path)
	}
}

// TestHandoffJournalIgnoresFilesThatAreNotRecords: a write that never got as far
// as the rename is junk, not a record and not a corrupt one, and the agent's
// other files in the same directory are left alone entirely.
func TestHandoffJournalIgnoresFilesThatAreNotRecords(t *testing.T) {
	dir := t.TempDir()
	rec := handoffRecord("op-tmp", "incoming/clip.mkv")
	j := openJournal(t, dir)
	if err := j.Begin(rec); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	partial := []byte(`{"opId":"op-tmp","relPath":"incoming/clip.mkv","pha`)
	if err := os.WriteFile(dir+"/"+handoffFileName(rec.RelPath)+".tmp", partial, 0o600); err != nil {
		t.Fatal(err)
	}
	// Progress history, kept separately from the journal and none of its business.
	if err := os.WriteFile(dir+"/storage-operations.json", []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}

	back := openJournal(t, dir)
	if c := back.Corrupt(); len(c) != 0 {
		t.Errorf("files that are not records were reported as corrupt records: %v", c)
	}
	got, ok := back.Get(rec.OpID)
	if !ok || got != rec {
		t.Errorf("the record reads as %+v (found %v), want %+v", got, ok, rec)
	}
	if _, err := os.Stat(dir + "/" + handoffFileName(rec.RelPath) + ".tmp"); !os.IsNotExist(err) {
		t.Error("the leftover temporary file was not cleared")
	}
	if _, err := os.Stat(dir + "/storage-operations.json"); err != nil {
		t.Error("a file that is not the journal's was removed")
	}
}

// TestHandoffJournalMakesItsDirectory: the agent's state directory need not
// exist yet.
func TestHandoffJournalMakesItsDirectory(t *testing.T) {
	dir := t.TempDir() + "/state/handoffs"
	j := openJournal(t, dir)
	if err := j.Begin(handoffRecord("op-dir", "a.bin")); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if len(openJournal(t, dir).Unfinished()) != 1 {
		t.Error("the record did not survive a reopen")
	}
}

func readRaw(t *testing.T, dir, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(dir + "/" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return raw
}

// --- what reconciliation may do ---

// The four files a handoff touches, as one short string: source, staged,
// published, recovery, each "-" absent, "m" present and matching the record, or
// "x" present but not the recorded file.
const sightChars = "-mx"

func observationOf(s string) HandoffObservation {
	if len(s) != 4 {
		panic("a sight is four characters: source, staged, published, recovery")
	}
	file := func(c byte) HandoffFileStatus {
		switch c {
		case 'm':
			return HandoffFileStatus{Exists: true, Matches: true}
		case 'x':
			return HandoffFileStatus{Exists: true}
		default:
			return HandoffFileStatus{}
		}
	}
	return HandoffObservation{Source: file(s[0]), Staged: file(s[1]), Published: file(s[2]), Recovery: file(s[3])}
}

func allObservations() []string {
	out := make([]string, 0, 81)
	for i := 0; i < 81; i++ {
		s := []byte("----")
		for k, n := 3, i; k >= 0; k-- {
			s[k] = sightChars[n%3]
			n /= 3
		}
		out = append(out, string(s))
	}
	return out
}

// TestNextHandoffAction answers every question reconciliation can ask. Anything
// not listed here is ambiguous, and the answer to ambiguous is always to keep
// every copy and block.
func TestNextHandoffAction(t *testing.T) {
	listed := []struct {
		phase HandoffPhase
		sight string
		want  HandoffAction
	}{
		// Before publication the source is authoritative; only a staging file
		// positively identified as ours may go.
		{PhasePlanned, "m---", ActionDiscardStaging},
		{PhasePlanned, "mm--", ActionDiscardStaging},
		// A crash mid-copy leaves a partial staged file no record identifies:
		// with the source intact it is a copy of nothing.
		{PhasePlanned, "mx--", ActionDiscardStaging},
		{PhaseCopied, "m---", ActionDiscardStaging},
		{PhaseCopied, "mm--", ActionDiscardStaging},
		{PhaseAborted, "m---", ActionDiscardStaging},
		{PhaseAborted, "mm--", ActionDiscardStaging},
		// A crash between the publish rename and its record: the staged file
		// stands, unchanged, at the destination and nothing else moved.
		{PhaseCopied, "m-m-", ActionRecordPublished},
		// A crash between the retirement rename and its record: the original
		// stands, unchanged, in recovery and nothing else moved.
		{PhasePublished, "--mm", ActionRecordRetired},
		// After publication, retirement is finished only while both the
		// destination and the original are still the recorded files.
		{PhasePublished, "m-m-", ActionFinishRetirement},
		// After retirement, the recovery copy waits on verifying the destination.
		{PhaseRetired, "--mm", ActionVerifyAndRelease},
	}
	wants := map[string]HandoffAction{}
	for _, tc := range listed {
		key := string(tc.phase) + " " + tc.sight
		if _, dup := wants[key]; dup {
			t.Fatalf("%s is listed twice", key)
		}
		wants[key] = tc.want
	}

	phases := []HandoffPhase{PhasePlanned, PhaseCopied, PhasePublished, PhaseRetired, PhaseAborted, HandoffPhase("unknown")}
	for _, phase := range phases {
		rec := recordAt(phase)
		rec.Phase = phase
		for _, sight := range allObservations() {
			want, ok := wants[string(phase)+" "+sight]
			if !ok {
				want = ActionKeepAndBlock
			}
			if got := NextHandoffAction(rec, observationOf(sight)); got != want {
				t.Errorf("phase %s with %s: got %s, want %s", phase, sight, got, want)
			}
		}
	}

	// A released handoff has nothing left to reconcile, whatever a stale sight
	// says about the files.
	released := recordAt(PhaseReleased)
	for _, sight := range allObservations() {
		if got := NextHandoffAction(released, observationOf(sight)); got != ActionNothingLeft {
			t.Errorf("phase released with %s: got %s, want %s", sight, got, ActionNothingLeft)
		}
	}

	// The cases the table cannot say as a difference in the files: a source that
	// exists but is not the recorded one is the commonest ambiguity of all.
	for _, sight := range []string{"x---", "xm--", "x-m-", "x--m"} {
		for _, phase := range []HandoffPhase{PhasePlanned, PhaseCopied, PhasePublished, PhaseAborted} {
			rec := recordAt(phase)
			if got := NextHandoffAction(rec, observationOf(sight)); got != ActionKeepAndBlock {
				t.Errorf("phase %s with %s: got %s, want %s", phase, sight, got, ActionKeepAndBlock)
			}
		}
	}
}

// --- a filesystem that gives up at a chosen moment ---

var errSimulatedCrash = errors.New("simulated crash")

// failFS makes one kind of operation fail, once, which is how a test sees what
// stopping at that moment would leave on disk.
type failFS struct {
	handoffFS
	op     string
	failed bool
}

func (f *failFS) fail(op string) error {
	if f.op == op && !f.failed {
		f.failed = true
		return errSimulatedCrash
	}
	return nil
}

func (f *failFS) MkdirAll(dir string) error {
	if err := f.fail("mkdirall"); err != nil {
		return err
	}
	return f.handoffFS.MkdirAll(dir)
}

func (f *failFS) Create(p string) (handoffWrite, error) {
	if err := f.fail("create"); err != nil {
		return nil, err
	}
	w, err := f.handoffFS.Create(p)
	if err != nil {
		return nil, err
	}
	return &failFile{handoffWrite: w, fs: f}, nil
}

func (f *failFS) ReadFile(p string) ([]byte, error)    { return f.handoffFS.ReadFile(p) }
func (f *failFS) ReadDir(dir string) ([]string, error) { return f.handoffFS.ReadDir(dir) }

func (f *failFS) Remove(p string) error {
	if err := f.fail("remove"); err != nil {
		return err
	}
	return f.handoffFS.Remove(p)
}

func (f *failFS) Rename(from, to string) error {
	if err := f.fail("rename"); err != nil {
		return err
	}
	return f.handoffFS.Rename(from, to)
}

func (f *failFS) SyncDir(dir string) error {
	if err := f.fail("dirsync"); err != nil {
		return err
	}
	return f.handoffFS.SyncDir(dir)
}

type failFile struct {
	handoffWrite
	fs *failFS
}

func (w *failFile) Write(p []byte) (int, error) {
	if err := w.fs.fail("write"); err != nil {
		return 0, err
	}
	return w.handoffWrite.Write(p)
}

func (w *failFile) Sync() error {
	if err := w.fs.fail("sync"); err != nil {
		return err
	}
	return w.handoffWrite.Sync()
}

func (w *failFile) Close() error {
	if err := w.fs.fail("close"); err != nil {
		return err
	}
	return w.handoffWrite.Close()
}

// A path too long for a file name is stored under its hash, survives a
// reopen, and an unreadable record of that kind holds every path, because
// nothing says which one it was.
func TestHandoffJournalLongPaths(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("deep/", 60) + "clip.mkv"
	j := openJournal(t, dir)
	if err := j.Begin(handoffRecord("op-long", long)); err != nil {
		t.Fatalf("Begin with a %d byte path: %v", len(long), err)
	}
	back := openJournal(t, dir)
	if got, ok := back.Get("op-long"); !ok || got.RelPath != long {
		t.Fatalf("after a reopen: %+v (found %v)", got, ok)
	}
	if c := back.Corrupt(); len(c) != 0 {
		t.Fatalf("reported corrupt: %v", c)
	}
	if err := back.Begin(handoffRecord("op-again", long)); !errors.Is(err, ErrHandoffExists) {
		t.Errorf("a second handoff for the long path: %v", err)
	}

	if err := os.WriteFile(dir+"/"+handoffFileName(long), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	damaged := openJournal(t, dir)
	if c := damaged.Corrupt(); len(c) != 1 {
		t.Fatalf("corrupt records: %v", c)
	}
	if err := damaged.Begin(handoffRecord("op-other", "incoming/other.mkv")); !errors.Is(err, ErrHandoffBlocked) {
		t.Errorf("new work beside an unreadable record of unknown path: %v", err)
	}
}

// One journal holds one rule's handoffs: paths are relative to that rule's
// directories.
func TestHandoffJournalRefusesASecondRule(t *testing.T) {
	j := openJournal(t, t.TempDir())
	if err := j.Begin(handoffRecord("op-1", "a.bin")); err != nil {
		t.Fatal(err)
	}
	other := handoffRecord("op-2", "b.bin")
	other.RuleID = "another-rule"
	if err := j.Begin(other); err == nil {
		t.Fatal("a second rule's handoff was accepted")
	}
}

// After a save that did not complete, the journal changes nothing more until
// it is opened again.
func TestHandoffJournalStopsAfterAFailedSave(t *testing.T) {
	dir := t.TempDir()
	if err := openJournal(t, dir).Begin(handoffRecord("op-1", "a.bin")); err != nil {
		t.Fatal(err)
	}
	j := openJournalWith(t, dir, &failFS{handoffFS: osHandoffFS{}, op: "dirsync"})
	if _, err := j.Advance("op-1", PhaseCopied, fillFor(PhaseCopied)); err == nil {
		t.Fatal("the failed save was not reported")
	}
	if err := j.Begin(handoffRecord("op-2", "b.bin")); err == nil {
		t.Fatal("new work was accepted after a failed save")
	}
	if _, err := j.Advance("op-1", PhaseCopied, fillFor(PhaseCopied)); err == nil {
		t.Fatal("a transition was accepted after a failed save")
	}
	// The directory sync failed after the rename: a fresh journal reads the
	// record the disk really has.
	if got, ok := openJournal(t, dir).Get("op-1"); !ok || got.Phase != PhaseCopied {
		t.Fatalf("reopened: %+v (found %v)", got, ok)
	}
}
