package driver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// The handoff journal is the agent's own record of file handoffs that are not
// finished: a copy staged on another filesystem, a published destination whose
// original is still in recovery storage, or a recovery copy awaiting cleanup.
// It is bookkeeping only: it never copies, renames or deletes a user file. The
// mover does that, in the order nextHandoffAction describes, and a handoff
// records its intent here before any visible name changes.
//
// One handoff is one JSON file in a directory the caller owns (the agent's
// private state directory), independent of storage-operations.json, which is
// progress history and gets trimmed. Every write goes through a temporary file
// that is flushed before it is renamed, and the directory is flushed after the
// rename, so after a crash a record is the state from before that step or the
// state from after it, never neither and never half.
//
// A record that cannot be read stays on disk untouched, is reported, and blocks
// new work for that path. The journal never repairs or drops a record it is not
// sure about.

// HandoffPhase is how far a handoff has got. A phase is recorded before the
// step that follows it, never after, so a record always describes a state the
// disk could really be in.
type HandoffPhase string

const (
	// PhasePlanned: the intent is recorded; nothing has been copied yet, so the
	// source is the only copy that matters.
	PhasePlanned HandoffPhase = "planned"
	// PhaseCopied: the staged file is written, flushed, reread and verified on
	// the destination filesystem, outside every export.
	PhaseCopied HandoffPhase = "copied"
	// PhasePublished: the staged file has been put at the client-visible path
	// without replacing anything.
	PhasePublished HandoffPhase = "published"
	// PhaseRetired: the original has been moved into private recovery storage on
	// its own filesystem.
	PhaseRetired HandoffPhase = "retired"
	// PhaseReleased: the destination is verified, any parity obligation for it is
	// met, and the recovery copy is no longer needed.
	PhaseReleased HandoffPhase = "released"
	// PhaseAborted: the handoff stopped and will not continue. What is on disk
	// stays there until reconciliation has dealt with it.
	PhaseAborted HandoffPhase = "aborted"
)

// handoffNextPhase lists the phases each phase may move to: the next one along
// planned → copied → published → retired → released, or aborted while the
// original file is still where the client expects it. Once it has been retired
// the move has happened, so the only way on is released. Nothing goes backwards
// and no phase is skipped.
var handoffNextPhase = map[HandoffPhase][]HandoffPhase{
	PhasePlanned:   {PhaseCopied, PhaseAborted},
	PhaseCopied:    {PhasePublished, PhaseAborted},
	PhasePublished: {PhaseRetired, PhaseAborted},
	PhaseRetired:   {PhaseReleased},
	PhaseReleased:  {},
	PhaseAborted:   {},
}

// isFinishedPhase reports whether a phase leaves nothing for reconciliation to
// do. An aborted handoff is not finished: its staging file, or a destination it
// published before stopping, may still need to be dealt with.
func isFinishedPhase(p HandoffPhase) bool { return p == PhaseReleased }

// HandoffFileID identifies one file: the filesystem and inode it lives on, with
// its size and modification time to compare against. A handoff is never decided
// by pathname, and never by modification time on its own.
type HandoffFileID struct {
	Device  uint64 `json:"dev"`
	Inode   uint64 `json:"ino"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtimeNs"` // unix nanoseconds
}

// HandoffRecord is everything the agent needs to know to finish, undo or explain
// one unfinished handoff after a restart. The four paths a handoff touches are
// its relative path under the rule's directories, so the source is
// SrcDirectory + RelPath, the destination is DstDirectory + RelPath, and the
// staged and recovery files are the mover's private names on those two
// filesystems; only the identities of their contents are recorded here.
type HandoffRecord struct {
	OpID    string `json:"opId"`
	RuleID  string `json:"ruleId"`
	RuleRev int64  `json:"ruleRevision"`

	RelPath       string `json:"relPath"`
	SrcFilesystem uint64 `json:"srcFilesystem"` // st_dev of the verified source directory
	SrcDirectory  string `json:"srcDirectory"`
	DstFilesystem uint64 `json:"dstFilesystem"` // st_dev of the verified destination directory
	DstDirectory  string `json:"dstDirectory"`

	Source   HandoffFileID `json:"source"`   // the original file
	Staged   HandoffFileID `json:"staged"`   // the private copy on the destination
	Recovery HandoffFileID `json:"recovery"` // the original after retirement
	SHA256   string        `json:"sha256"`   // of the source and the staged copy

	// chmod, chown and xattr changes leave size and mtime intact. Compare
	// ctime until retirement only, because the rename itself changes it;
	// where it moved, publishedLike decides.
	SourceChangeTime int64 `json:"sourceCtimeNs,omitempty"`

	// The lasting identity (UUID) of the two filesystems. Device numbers are
	// given out anew at every boot, and a recovery copy kept for parity
	// outlives one: placementMover.rebase.
	SrcFilesystemID string `json:"srcFilesystemId,omitempty"`
	DstFilesystemID string `json:"dstFilesystemId,omitempty"`
	// RetiredAt is when the original went into recovery, Unix seconds.
	RetiredAt int64 `json:"retiredAt,omitempty"`

	Phase HandoffPhase `json:"phase"`
}

// Errors a caller has to be able to tell apart.
var (
	// ErrHandoffExists: the path or the operation id is already in the journal.
	ErrHandoffExists = errors.New("handoff already recorded")
	// ErrHandoffNotFound: no handoff has that operation id.
	ErrHandoffNotFound = errors.New("no such handoff")
	// ErrHandoffTransition: that phase does not follow this one.
	ErrHandoffTransition = errors.New("illegal handoff transition")
	// ErrHandoffBlocked: an unreadable record holds this path; nothing may be
	// assumed about the files it names, so no new work may start for it.
	ErrHandoffBlocked = errors.New("handoff blocked by an unreadable record")
)

// journalPrefix and journalExt mark the journal's own files: a record is
// "handoff-" + the encoded path + ".json", and a temporary file is that name
// plus ".tmp". Nothing else in the directory belongs to the journal, so nothing
// else is read or judged. The agent's other state files, such as
// storage-operations.json, are left alone.
const (
	journalPrefix = "handoff-"
	journalExt    = ".json"
)

// handoffFileName names the record file for a relative path. The name holds the
// path itself, so even a record whose contents are unreadable still says which
// path is blocked.
//
// A path too long for that to fit in one file name is named by its SHA-256
// instead. Such a record's path is known only from its contents, so if those
// are unreadable the journal cannot tell which path to hold and holds them all.
func handoffFileName(relPath string) string {
	enc := base64.RawURLEncoding.EncodeToString([]byte(relPath))
	if len(journalPrefix)+len(enc)+len(journalExt)+len(".tmp") > maxJournalName {
		sum := sha256.Sum256([]byte(relPath))
		enc = hashedNameMark + hex.EncodeToString(sum[:])
	}
	return journalPrefix + enc + journalExt
}

// maxJournalName is the longest file name every supported filesystem takes.
const maxJournalName = 255

// hashedNameMark starts the name of a record named by its path's hash. "." is
// not in the base64 alphabet, so it is never mistaken for an encoded path.
const hashedNameMark = "sha256."

func isHashedJournalName(name string) bool {
	return strings.HasPrefix(name, journalPrefix+hashedNameMark)
}

// isJournalFile reports whether a name in the directory is one the journal wrote
// or left behind.
func isJournalFile(name string) bool {
	return strings.HasPrefix(name, journalPrefix) &&
		(strings.HasSuffix(name, journalExt) || strings.HasSuffix(name, journalExt+".tmp"))
}

// handoffPathFromName recovers the relative path a record file names.
func handoffPathFromName(name string) (string, bool) {
	base, ok := strings.CutPrefix(name, journalPrefix)
	if !ok {
		return "", false
	}
	base, ok = strings.CutSuffix(base, journalExt)
	if !ok {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(base)
	if err != nil {
		return "", false
	}
	p := string(raw)
	if err := checkHandoffPath(p); err != nil {
		return "", false
	}
	return p, true
}

// checkHandoff reports whether a record is complete enough for its phase to be
// acted on. Filling in what a phase is required to know is what makes an
// incomplete record an error rather than a guess about the files on disk.
func checkHandoff(rec HandoffRecord) error {
	switch rec.Phase {
	case PhasePlanned, PhaseCopied, PhasePublished, PhaseRetired, PhaseReleased, PhaseAborted:
	default:
		return fmt.Errorf("unknown phase %q", rec.Phase)
	}
	if rec.OpID == "" {
		return errors.New("no operation id")
	}
	if !isBaseName(rec.OpID) {
		return errors.New("invalid operation id")
	}
	if rec.RuleID == "" {
		return errors.New("no rule id")
	}
	if err := checkHandoffPath(rec.RelPath); err != nil {
		return err
	}
	if rec.SrcDirectory == "" || rec.DstDirectory == "" {
		return errors.New("no source or destination directory")
	}
	if rec.SrcFilesystem == 0 || rec.DstFilesystem == 0 {
		return errors.New("no source or destination filesystem identity")
	}
	if rec.Source.Device == 0 || rec.Source.Inode == 0 {
		return errors.New("no source identity")
	}
	switch rec.Phase {
	case PhaseCopied, PhasePublished, PhaseRetired, PhaseReleased:
		if rec.Staged.Device == 0 || rec.Staged.Inode == 0 {
			return fmt.Errorf("phase %s has no staged identity", rec.Phase)
		}
		if !isSHA256Hex(rec.SHA256) {
			return fmt.Errorf("phase %s has no usable checksum", rec.Phase)
		}
	}
	if rec.Phase == PhaseRetired || rec.Phase == PhaseReleased {
		if rec.Recovery.Device == 0 || rec.Recovery.Inode == 0 {
			return fmt.Errorf("phase %s has no recovery identity", rec.Phase)
		}
	}
	return nil
}

// Operation IDs double as names under the staging and recovery directories.
func isBaseName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") && utf8.ValidString(name)
}

// checkHandoffPath keeps a recorded path inside the two directories it belongs
// to: the journal never lets a handoff name something outside them.
func checkHandoffPath(p string) error {
	switch {
	case p == "":
		return errors.New("no relative path")
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("path %q is not relative", p)
	}
	for _, part := range strings.Split(p, "/") {
		if !isBaseName(part) {
			return fmt.Errorf("path %q has an invalid component", p)
		}
	}
	return nil
}

func isSHA256Hex(s string) bool {
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == 32
}

// --- what is on disk now ---

// HandoffFileStatus is what one of a handoff's four files looks like on disk
// now. The caller who stats and hashes the file fills this in; the journal
// never touches user storage itself.
type HandoffFileStatus struct {
	Exists bool
	// Matches means the file is the recorded one: same device, inode, size and
	// modification time, and a sha256 equal to the record's. Anything less is not
	// a match, including a file that only has the right name.
	Matches bool
}

// HandoffObservation is what the mover finds for one handoff when it looks.
type HandoffObservation struct {
	Source    HandoffFileStatus
	Staged    HandoffFileStatus
	Published HandoffFileStatus
	Recovery  HandoffFileStatus
}

// HandoffAction is the one thing reconciliation may do about a handoff.
type HandoffAction string

const (
	// ActionDiscardStaging: keep the source and remove only a staging file
	// positively identified as the one this handoff wrote.
	ActionDiscardStaging HandoffAction = "discard_staging"
	// ActionRecordPublished: the publish rename completed but the crash came
	// before its record: the staged file, exactly as recorded, now stands at
	// the destination. Record the publication; nothing on disk changes.
	ActionRecordPublished HandoffAction = "record_published"
	// ActionFinishRetirement: move the original into recovery storage.
	ActionFinishRetirement HandoffAction = "finish_retirement"
	// ActionRecordRetired: the retirement rename completed but the crash came
	// before its record: the original, exactly as recorded, is in recovery
	// storage under this handoff's name. Record the retirement; nothing on
	// disk changes.
	ActionRecordRetired HandoffAction = "record_retired"
	// ActionVerifyAndRelease: verify the destination and its outstanding parity
	// obligations, then the recovery copy can go.
	ActionVerifyAndRelease HandoffAction = "verify_and_release"
	// ActionNothingLeft: the handoff is complete; only its record remains.
	ActionNothingLeft HandoffAction = "nothing_left"
	// ActionKeepAndBlock: keep every copy, clean up nothing, and block new work
	// for the path. Any ambiguity lands here.
	ActionKeepAndBlock HandoffAction = "keep_and_block"
)

// NextHandoffAction says, from a record and what is on disk now, the one thing
// reconciliation may do. It is pure: it reads nothing but its arguments, so the
// same sight always gets the same answer.
//
// Before publication the source is authoritative, so the only file that may be
// removed is a staging file still positively identified as ours, and a
// destination that appeared without a published record is left alone. After
// publication, retirement is finished only while both the destination and the
// original still match the record exactly; a file changed in place, replaced
// under a different inode, or gone is a difference in the user's data and stops
// here. After retirement, the recovery copy is released only once the
// destination matches and nothing else is unexplained. The mover still has to
// check parity for itself, which the journal cannot see.
//
// A rename is recorded after it is made, so a crash can fall between the two.
// Each of those two gaps leaves one exact picture: the staged file gone from
// staging and standing, unchanged, at the destination while the source is
// untouched; or the original gone from its name and standing, unchanged, in
// recovery under this handoff's name while the destination is untouched. Only
// that exact picture is recorded as the step it is; anything else blocks.
//
// Published matches the staged identity (a rename keeps the inode). Recovery
// matches the recovery identity once one is recorded, and the source identity
// before that, for the same reason.
func NextHandoffAction(rec HandoffRecord, obs HandoffObservation) HandoffAction {
	// A file that exists but is not the recorded one.
	unexplained := func(f HandoffFileStatus) bool { return f.Exists && !f.Matches }
	switch rec.Phase {
	case PhaseCopied:
		if obs.Source.Matches && !obs.Staged.Exists && obs.Published.Matches && !obs.Recovery.Exists {
			return ActionRecordPublished
		}
	case PhasePublished:
		if !obs.Source.Exists && !obs.Staged.Exists && obs.Published.Matches && obs.Recovery.Matches {
			return ActionRecordRetired
		}
	}
	switch rec.Phase {
	case PhasePlanned:
		// Nothing was verified yet, so no staged identity is recorded: a crash
		// mid-copy leaves a partial file under this operation's private staging
		// name. With the source still exactly the file the handoff started
		// from, that partial file is a copy of nothing and can go.
		if !obs.Source.Matches || obs.Published.Exists || obs.Recovery.Exists {
			return ActionKeepAndBlock
		}
		return ActionDiscardStaging
	case PhaseCopied, PhaseAborted:
		// The source is authoritative: it must still be exactly the file the
		// handoff started from, and nothing may have reached the destination.
		if !obs.Source.Matches {
			return ActionKeepAndBlock
		}
		if unexplained(obs.Staged) || obs.Published.Exists || obs.Recovery.Exists {
			return ActionKeepAndBlock
		}
		return ActionDiscardStaging
	case PhasePublished:
		// Both copies must still be the recorded ones, and the staged name must
		// be gone: a leftover there means the publish was not the rename recorded.
		if !obs.Source.Matches || !obs.Published.Matches {
			return ActionKeepAndBlock
		}
		if obs.Staged.Exists || obs.Recovery.Exists {
			return ActionKeepAndBlock
		}
		return ActionFinishRetirement
	case PhaseRetired:
		// The original is in recovery and the destination stands in its place;
		// a file back at the source path is a new file and none of our business.
		if !obs.Published.Matches || !obs.Recovery.Matches {
			return ActionKeepAndBlock
		}
		if obs.Source.Exists || obs.Staged.Exists {
			return ActionKeepAndBlock
		}
		return ActionVerifyAndRelease
	case PhaseReleased:
		return ActionNothingLeft
	default:
		return ActionKeepAndBlock
	}
}

// --- the journal ---

// HandoffJournal is the journal of unfinished handoffs in one directory. It is
// safe for concurrent use; every call that changes anything is durable before
// it returns, or it changes nothing.
type HandoffJournal struct {
	dir string
	fs  handoffFS

	mu          sync.Mutex
	byID        map[string]HandoffRecord
	byPath      map[string]string // relative path → operation id
	corrupt     []CorruptHandoff  // records that could not be read
	corruptPath map[string]bool   // paths those records hold
	// blockAll: an unreadable record whose path is unknown may hold any path.
	blockAll bool
	// failed is set by a save that did not complete: what is on disk may be
	// the record from before or after it, so this journal stops changing
	// anything until it is opened again and reads what is really there.
	failed error
	// readOnly: opened beside an operation that may be writing the journal.
	readOnly bool
}

// CorruptHandoff is a record that could not be read. It is left on disk exactly
// as it is, and the path it names stays blocked until someone who can see the
// files says what should happen.
type CorruptHandoff struct {
	Path    string // the relative path the file names, "" if even that is unreadable
	File    string // the journal file, for an alert and for review
	Problem string
}

// OpenHandoffJournal opens the journal in dir, making the directory if needed,
// and reads the records left there. A directory that cannot be read at all is
// an error, because the handoffs it may hold are unknown; records that cannot be
// read are reported by Corrupt instead and only block their own path.
//
// It also takes away what an interrupted write left, so only the operation
// that holds the rule may open it. Everybody else uses ReadHandoffJournal.
func OpenHandoffJournal(dir string) (*HandoffJournal, error) {
	return openHandoffJournal(dir, osHandoffFS{})
}

// ReadHandoffJournal reads the journal in dir and changes nothing, now or
// later: a move of the rule may be writing it.
func ReadHandoffJournal(dir string) (*HandoffJournal, error) {
	return newHandoffJournal(dir, osHandoffFS{}, true)
}

func openHandoffJournal(dir string, fsys handoffFS) (*HandoffJournal, error) {
	return newHandoffJournal(dir, fsys, false)
}

func newHandoffJournal(dir string, fsys handoffFS, readOnly bool) (*HandoffJournal, error) {
	j := &HandoffJournal{
		dir:         dir,
		fs:          fsys,
		readOnly:    readOnly,
		byID:        map[string]HandoffRecord{},
		byPath:      map[string]string{},
		corruptPath: map[string]bool{},
	}
	if err := j.load(); err != nil {
		return nil, err
	}
	if readOnly {
		j.failed = errors.New("the handoff journal was opened for reading only")
	}
	return j, nil
}

// Begin records the intent to hand off a file, before anything is copied. The
// record is durable when it returns. A path already held by an unfinished or
// unresolved handoff, or blocked by an unreadable record, is refused; a path
// whose last handoff was released is free again.
func (j *HandoffJournal) Begin(rec HandoffRecord) error {
	if rec.Phase != "" && rec.Phase != PhasePlanned {
		return fmt.Errorf("handoff %s: a new record starts in phase %s, not %s", rec.OpID, PhasePlanned, rec.Phase)
	}
	rec.Phase = PhasePlanned
	if err := checkHandoff(rec); err != nil {
		return fmt.Errorf("handoff %s: %w", rec.OpID, err)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed != nil {
		return j.failed
	}
	if j.blockAll || j.corruptPath[rec.RelPath] {
		return fmt.Errorf("%w: %s", ErrHandoffBlocked, rec.RelPath)
	}
	held := j.byPath[rec.RelPath]
	if held != "" && !isFinishedPhase(j.byID[held].Phase) {
		return fmt.Errorf("%w: %s is in phase %s", ErrHandoffExists, rec.RelPath, j.byID[held].Phase)
	}
	for _, other := range j.byID {
		if other.OpID == rec.OpID {
			return fmt.Errorf("%w: %s", ErrHandoffExists, rec.OpID)
		}
		// Paths are relative to one rule's directories: two rules in one
		// journal could not be told apart by path.
		if other.RuleID != rec.RuleID {
			return fmt.Errorf("handoff %s: this journal belongs to rule %s, not %s", rec.OpID, other.RuleID, rec.RuleID)
		}
	}
	if err := j.store(rec); err != nil {
		return err
	}
	delete(j.byID, held) // the released handoff whose record this one replaced
	j.byID[rec.OpID] = rec
	j.byPath[rec.RelPath] = rec.OpID
	return nil
}

// Advance moves one handoff to its next phase and returns the record as stored.
// fill adds what only that step can know: the staged identity and checksum, or
// the identity the original has in recovery. It may be nil, and it runs with the
// journal locked, so it only sets fields on the record it is handed. An illegal
// transition, or a record that would be incomplete for the phase, is an error
// that changes nothing; a failed save is an error that leaves the previous
// record in place.
func (j *HandoffJournal) Advance(opID string, to HandoffPhase, fill func(*HandoffRecord)) (HandoffRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed != nil {
		return HandoffRecord{}, j.failed
	}
	cur, ok := j.byID[opID]
	if !ok {
		return HandoffRecord{}, fmt.Errorf("%w: %s", ErrHandoffNotFound, opID)
	}
	if !slices.Contains(handoffNextPhase[cur.Phase], to) {
		return HandoffRecord{}, fmt.Errorf("%w: %s is %s, cannot go to %s", ErrHandoffTransition, opID, cur.Phase, to)
	}
	next := cur
	next.Phase = to
	if fill != nil {
		fill(&next)
	}
	if err := checkHandoff(next); err != nil {
		return HandoffRecord{}, fmt.Errorf("handoff %s: %w", opID, err)
	}
	if err := j.store(next); err != nil {
		return HandoffRecord{}, err
	}
	j.byID[opID] = next
	return next, nil
}

// Get reads one record as the journal holds it. After a save that failed, the
// journal's view is the state it knows is durable; opening the journal again is
// what reads what the disk really has.
func (j *HandoffJournal) Get(opID string) (HandoffRecord, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	rec, ok := j.byID[opID]
	return rec, ok
}

// Unfinished lists the records with work left to reconcile, oldest path first,
// including aborted handoffs that may still hold files. The mover walks this
// before it admits new handoffs, and asks NextHandoffAction what each one needs.
func (j *HandoffJournal) Unfinished() []HandoffRecord {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []HandoffRecord
	for _, r := range j.byID {
		if isFinishedPhase(r.Phase) {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b HandoffRecord) int {
		if c := strings.Compare(a.RelPath, b.RelPath); c != 0 {
			return c
		}
		return strings.Compare(a.OpID, b.OpID)
	})
	return out
}

// Released lists the released handoffs the journal still holds: a crash
// after the release was recorded and before the record was forgotten leaves
// one, with or without its recovery copy.
func (j *HandoffJournal) Released() []HandoffRecord {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []HandoffRecord
	for _, r := range j.byID {
		if r.Phase == PhaseReleased {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b HandoffRecord) int { return strings.Compare(a.OpID, b.OpID) })
	return out
}

// Len is how many records the journal holds, readable or not, released
// ones included.
func (j *HandoffJournal) Len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.byID) + len(j.corrupt)
}

// Empty reports whether the journal holds no record at all.
func (j *HandoffJournal) Empty() bool { return j.Len() == 0 }

// Awaits reports whether a retired handoff still holds relPath: its
// original is kept until a sync covers the new place.
func (j *HandoffJournal) Awaits(relPath string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.byID[j.byPath[relPath]].Phase == PhaseRetired
}

// OnlyRetired reports whether every record is a retired handoff and readable.
func (j *HandoffJournal) OnlyRetired() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, rec := range j.byID {
		if rec.Phase != PhaseRetired {
			return false
		}
	}
	return len(j.corrupt) == 0
}

// Corrupt lists the records that could not be read, with the paths they hold.
func (j *HandoffJournal) Corrupt() []CorruptHandoff {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.corrupt)
}

// Forget removes the record of a handoff that is finished (released, or aborted
// and dealt with) and is idempotent. What it leaves on disk is the mover's
// business; this only clears the bookkeeping. An error means the journal could
// not confirm the record is gone, so it keeps describing it.
func (j *HandoffJournal) Forget(opID string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failed != nil {
		return j.failed
	}
	rec, ok := j.byID[opID]
	if !ok {
		return nil
	}
	if rec.Phase != PhaseReleased && rec.Phase != PhaseAborted {
		return fmt.Errorf("handoff %s is %s; only a handoff that has stopped can be forgotten", opID, rec.Phase)
	}
	if err := j.fs.Remove(j.recordPath(rec.RelPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return j.fail(fmt.Errorf("forget handoff %s: %w", opID, err))
	}
	if err := j.fs.SyncDir(j.dir); err != nil {
		return j.fail(fmt.Errorf("forget handoff %s: %w", opID, err))
	}
	delete(j.byID, opID)
	if j.byPath[rec.RelPath] == opID {
		delete(j.byPath, rec.RelPath)
	}
	return nil
}

func (j *HandoffJournal) recordPath(relPath string) string {
	return j.dir + "/" + handoffFileName(relPath)
}

// store writes a record so that it is on the device, and named in the directory
// with its contents, before it returns. Until the rename there is nothing to see
// for this path; after it there is the whole record or the whole one before.
func (j *HandoffJournal) store(rec HandoffRecord) error {
	if err := j.write(rec); err != nil {
		return j.fail(err)
	}
	return nil
}

// fail records that a save did not complete and returns its error.
func (j *HandoffJournal) fail(err error) error {
	j.failed = fmt.Errorf("the handoff journal must be opened again after a failed save: %w", err)
	return err
}

func (j *HandoffJournal) write(rec HandoffRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("handoff %s: %w", rec.OpID, err)
	}
	final := j.recordPath(rec.RelPath)
	tmp := final + ".tmp"
	f, err := j.fs.Create(tmp)
	if err != nil {
		return fmt.Errorf("save handoff %s: %w", rec.OpID, err)
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		_ = j.fs.Remove(tmp)
		return fmt.Errorf("save handoff %s: %w", rec.OpID, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = j.fs.Remove(tmp)
		return fmt.Errorf("save handoff %s: %w", rec.OpID, err)
	}
	if err := f.Close(); err != nil {
		_ = j.fs.Remove(tmp)
		return fmt.Errorf("save handoff %s: %w", rec.OpID, err)
	}
	if err := j.fs.Rename(tmp, final); err != nil {
		_ = j.fs.Remove(tmp)
		return fmt.Errorf("save handoff %s: %w", rec.OpID, err)
	}
	if err := j.fs.SyncDir(j.dir); err != nil {
		return fmt.Errorf("save handoff %s: %w", rec.OpID, err)
	}
	return nil
}

// load reads what is in the directory. Nothing here is written to, and no record
// is skipped quietly: an unreadable one is reported and holds its path.
func (j *HandoffJournal) load() error {
	if !j.readOnly {
		if err := j.fs.MkdirAll(j.dir); err != nil {
			return fmt.Errorf("handoff journal: %w", err)
		}
	}
	names, err := j.fs.ReadDir(j.dir)
	if err != nil {
		return fmt.Errorf("handoff journal: %w", err)
	}
	slices.Sort(names)
	for _, name := range names {
		if !isJournalFile(name) {
			continue // one of the agent's other files, or something a person put here
		}
		switch {
		case strings.HasSuffix(name, journalExt+".tmp"):
			// A write that never got as far as the rename. It describes nothing
			// the disk has to honour, so it is only junk of our own, unless
			// a move is about to rename it.
			if !j.readOnly {
				_ = j.fs.Remove(j.dir + "/" + name)
			}
		case strings.HasSuffix(name, journalExt):
			j.loadRecord(j.dir+"/"+name, name)
		}
	}
	return nil
}

func (j *HandoffJournal) loadRecord(full, name string) {
	hashed := isHashedJournalName(name)
	corrupt := func(problem string) {
		p, _ := handoffPathFromName(name)
		j.corrupt = append(j.corrupt, CorruptHandoff{Path: p, File: name, Problem: problem})
		switch {
		case p != "":
			j.corruptPath[p] = true
		case hashed:
			j.blockAll = true
		}
	}
	relPath, ok := handoffPathFromName(name)
	if !ok && !hashed {
		corrupt("not a handoff record")
		return
	}
	raw, err := j.fs.ReadFile(full)
	if j.readOnly && errors.Is(err, fs.ErrNotExist) {
		return // the move finished that file meanwhile
	}
	if err != nil {
		corrupt(fmt.Sprintf("cannot be read: %v", err))
		return
	}
	var rec HandoffRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		corrupt("incomplete or damaged record")
		return
	}
	if err := checkHandoff(rec); err != nil {
		corrupt(err.Error())
		return
	}
	if hashed {
		// The name is the hash of the path: the contents must agree with it.
		if handoffFileName(rec.RelPath) != name {
			corrupt(fmt.Sprintf("describes %q, not the path its name gives", rec.RelPath))
			return
		}
		relPath = rec.RelPath
	} else if rec.RelPath != relPath {
		corrupt(fmt.Sprintf("describes %q, not the path its name gives", rec.RelPath))
		return
	}
	if other, dup := j.byID[rec.OpID]; dup {
		corrupt(fmt.Sprintf("shares operation id %s with %s", rec.OpID, other.RelPath))
		return
	}
	j.byID[rec.OpID] = rec
	j.byPath[relPath] = rec.OpID
}

// --- the filesystem the journal works through ---

// handoffFS is the part of a filesystem the journal uses, kept this small so a
// test can make any one write, flush, rename or directory sync fail and see what
// a crash at that point would leave.
type handoffFS interface {
	MkdirAll(dir string) error
	Create(path string) (handoffWrite, error)
	ReadFile(path string) ([]byte, error)
	ReadDir(dir string) ([]string, error)
	Remove(path string) error
	Rename(from, to string) error
	SyncDir(dir string) error
}

// handoffWrite is a file being written: contents, then a flush to the device.
type handoffWrite interface {
	Write(p []byte) (int, error)
	Sync() error
	Close() error
}

type osHandoffFS struct{}

func (osHandoffFS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }

func (osHandoffFS) Create(p string) (handoffWrite, error) {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (osHandoffFS) ReadFile(p string) ([]byte, error) { return os.ReadFile(p) }

func (osHandoffFS) ReadDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

func (osHandoffFS) Remove(p string) error { return os.Remove(p) }

func (osHandoffFS) Rename(from, to string) error { return os.Rename(from, to) }

func (osHandoffFS) SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
