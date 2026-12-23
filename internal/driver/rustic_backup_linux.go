package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// Rustic writes a repository here: backup, forget and prune. It never makes
// one: only its init command and backup --init do, and Diskyard uses
// neither.

// The values of `rustic prune`. Rustic has no locks, so it prunes in two
// steps: it marks packs nothing uses, and a later prune deletes the ones
// marked long enough ago. A backup that was running when a pack was marked,
// and that counts on the pack, must have ended by then; the next prune
// takes a marked pack that is used after all back.
var rusticPruneArgs = []string{
	// Six days: longer than any sensible upload, and less than a week, so a
	// job that prunes weekly deletes at each prune what the last one marked.
	"--keep-marked", "6d",
	// Packs of the last day are left alone.
	"--keep-pack", "1d",
	// restic's own limit for data no snapshot uses.
	"--max-unused", "5%",
	// Rewrite at most a tenth of the repository in one run (Rustic's default).
	"--max-repack", "10%",
	// Without this Rustic rewrites restic's packs only because it would
	// have made larger ones.
	"--no-resize",
}

// CanWrite: Rustic cannot write some repositories, apply some exclude
// patterns, or back up a folder reached through a symbolic link. A folder
// that does not exist yet, or cannot be looked at here, is no reason.
func (rusticEngine) CanWrite(repo string, paths, exclude []string) error {
	if err := (rusticEngine{}).CanOpen(repo, nil); err != nil {
		return err
	}
	for _, p := range paths {
		if domain.ValidateAbsPath(p) != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(p); err == nil && real != p {
			return rusticThroughLink(p, real)
		}
	}
	return domain.ValidateRusticExcludes(exclude, paths)
}

func (rusticEngine) CanOpen(repo string, env map[string]string) error {
	if err := validateBackupRepo(repo); err != nil {
		return err
	}
	_, err := rusticAddress(repo, env)
	return err
}

// rusticThroughLink refuses a folder p that leads through a symbolic link
// to real.
func rusticThroughLink(p, real string) error {
	return fmt.Errorf("%s leads through a symbolic link to %s, and Rustic would store it there; give the job that folder, or use restic", p, real)
}

// rusticLog passes Rustic's log on line by line and notes what its exit
// status does not tell.
type rusticLog struct {
	w       io.Writer
	keep    cappedBuffer // the log, for an error message
	partial []byte
	// stopped: Rustic was told to stop, after which it exits with status 0.
	stopped bool
	// unread counts items whose extended attributes could not be read;
	// Rustic stores them without and says nothing in its exit status.
	unread int
	errors int // lines logged as errors
}

func newRusticLog(w io.Writer) *rusticLog {
	return &rusticLog{w: w, keep: cappedBuffer{max: 1 << 20}}
}

func (l *rusticLog) Write(p []byte) (int, error) {
	l.partial = append(l.partial, p...)
	for {
		i := bytes.IndexByte(l.partial, '\n')
		if i < 0 {
			if len(l.partial) > 64<<10 {
				l.flush()
			}
			return len(p), nil
		}
		l.line(l.partial[:i+1])
		l.partial = l.partial[i+1:]
	}
}

func (l *rusticLog) finish(what string, err error) error {
	l.flush()
	if err == nil && l.stopped {
		return fmt.Errorf("rustic %s was stopped before it finished", what)
	}
	return err
}

func (l *rusticLog) flush() {
	if len(l.partial) > 0 {
		l.line(l.partial)
		l.partial = nil
	}
}

func (l *rusticLog) line(b []byte) {
	s := string(b)
	switch {
	case strings.Contains(s, "Ctrl-C received, shutting down"):
		l.stopped = true
	case strings.HasPrefix(strings.TrimSpace(s), "[ERROR]"):
		l.errors++
	case strings.Contains(s, "ignoring error obtaining xargs"):
		if strings.Contains(s, "code: 95,") || strings.Contains(s, "(os error 95)") {
			return // a file system without extended attributes: one line a file
		}
		l.unread++
	}
	_, _ = l.keep.Write(b)
	_, _ = l.w.Write(b)
}

// write runs rustic at low priority with its log in logOut and returns what
// it printed on standard output. err is the failed run as rusticFailure
// tells it; the exit status alone proves nothing (see rusticLog.stopped).
func (r *rusticRepo) write(ctx context.Context, what string, logOut io.Writer, args ...string) ([]byte, *rusticLog, error) {
	log := newRusticLog(&maskingWriter{w: logOut, mask: r.sess.mask})
	cmd, err := r.commandWith(ctx, lowPriority, args...)
	if err != nil {
		return nil, log, err
	}
	stdout := &cappedBuffer{max: maxBackupToolOutput}
	cmd.Stdout, cmd.Stderr = stdout, log
	err = log.finish(what, cmd.Run())
	switch {
	case ctx.Err() != nil:
		return nil, log, fmt.Errorf("rustic %s: %w", what, ctx.Err())
	case err != nil:
		return stdout.Bytes(), log, &rusticError{err, r.failure(ctx, "rustic "+what, err, string(log.keep.Bytes()))}
	}
	return stdout.Bytes(), log, nil
}

// rusticError is a failed run with its masked message.
type rusticError struct {
	err error
	msg string
}

func (e *rusticError) Error() string { return e.msg }
func (e *rusticError) Unwrap() error { return e.err }

// rusticSources readies a backup's folders for Rustic. A folder inside
// another one is dropped: Rustic would store the same items twice in one
// folder of the snapshot. A folder reached through a symbolic link is
// refused: Rustic would store it under the link's target, where a restore
// and the next backup would not look for it.
func rusticSources(paths []string, logOut io.Writer) ([]string, error) {
	var out []string
	for i, p := range paths {
		if err := domain.ValidateAbsPath(p); err != nil {
			return nil, err
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, fmt.Errorf("cannot back up %s: %w", p, err)
		}
		if real != p {
			return nil, rusticThroughLink(p, real)
		}
		inside := slices.ContainsFunc(paths, func(q string) bool { return q != p && underPath(p, q) })
		if inside || slices.Contains(paths[:i], p) {
			_, _ = fmt.Fprintf(logOut, "%s is part of another folder of this backup\n", p)
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (r *rusticRepo) Backup(ctx context.Context, tag string, paths, exclude []string, logOut io.Writer) (*int64, error) {
	sources, err := rusticSources(paths, logOut)
	if err != nil {
		return nil, err
	}
	if err := domain.ValidateRusticExcludes(exclude, sources); err != nil {
		return nil, err
	}
	globs, err := domain.RusticExcludeGlobs(exclude)
	if err != nil {
		return nil, err
	}
	// The scan is only for a progress bar.
	args := []string{"backup", "--no-scan", "--json", "--tag", tag}
	for _, g := range globs {
		args = append(args, "--glob="+g)
	}
	args = append(append(args, "--"), sources...)
	_, _ = fmt.Fprintln(logOut, "Starting Rustic backup")
	out, log, err := r.write(ctx, "backup", logOut, args...)
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	sn, ok := savedRusticSnapshot(out)
	if ok {
		_, _ = fmt.Fprintln(logOut, sn.describe())
	}
	switch {
	case err != nil && ok:
		// Like restic's exit status 3.
		return nil, fmt.Errorf("the backup is incomplete: snapshot %s was saved, but some files could not be read: %w", sn.ID[:8], err)
	case err != nil:
		return nil, err
	case !ok:
		// Status 0 is no proof: only a snapshot is.
		return nil, errors.New("rustic backup ended without saving a snapshot")
	case sn.Summary.ErrorCount > 0 || log.unread > 0:
		return nil, fmt.Errorf("the backup is incomplete: snapshot %s was saved, but %d item(s) could not be read in full (see the log)", sn.ID[:8], max(sn.Summary.ErrorCount, log.unread))
	}
	return &sn.Summary.AddedPacked, nil
}

// rusticSaved is the snapshot `rustic backup --json` prints.
type rusticSaved struct {
	ID      string `json:"id"`
	Summary struct {
		FilesNew       int64 `json:"files_new"`
		FilesChanged   int64 `json:"files_changed"`
		FilesUnchanged int64 `json:"files_unmodified"`
		TotalBytes     int64 `json:"total_bytes_processed"`
		AddedPacked    int64 `json:"data_added_packed"`
		ErrorCount     int   `json:"error_count"`
	} `json:"summary"`
}

func savedRusticSnapshot(out []byte) (rusticSaved, bool) {
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var s rusticSaved
		if err := dec.Decode(&s); err != nil {
			return rusticSaved{}, false
		}
		if len(s.ID) == 64 && domain.BackupSnapshotIDRe.MatchString(s.ID) {
			return s, true
		}
	}
}

func (s rusticSaved) describe() string {
	return fmt.Sprintf("Files: %d new, %d changed, %d unmodified\nProcessed %d bytes, added %d bytes to the repository\nsnapshot %s saved",
		s.Summary.FilesNew, s.Summary.FilesChanged, s.Summary.FilesUnchanged, s.Summary.TotalBytes, s.Summary.AddedPacked, s.ID[:8])
}

// maxForgetIDs is how many snapshots one `rustic forget` names.
const maxForgetIDs = 500

// Forget, before the job's first prune with Rustic, has the repository
// checked (checkBeforePrune).
func (r *rusticRepo) Forget(ctx context.Context, tag string, keep retention, prune, checked bool, logOut io.Writer) (forgotten, error) {
	done := forgotten{Checked: checked}
	if !keep.any() {
		return done, nil
	}
	if prune && !checked {
		if err := r.checkBeforePrune(ctx, logOut); err != nil {
			return done, nothingForgotten{err}
		}
		done.Checked = true
	}
	if err := r.ReadyToWrite(ctx, logOut); err != nil {
		return done, nothingForgotten{err}
	}
	out, err := r.run(ctx, "snapshots", "snapshots", "--json")
	if err != nil {
		return done, nothingForgotten{err}
	}
	all, err := decodeRusticSnapshots(out)
	if err != nil {
		return done, nothingForgotten{err}
	}
	kept, remove, err := snapshotsToForget(all, tag, keep)
	if err != nil {
		return done, nothingForgotten{err}
	}
	_, _ = fmt.Fprintf(logOut, "Keeping %d snapshot(s) of this job, removing %d\n", kept, len(remove))
	for ids := range slices.Chunk(remove, maxForgetIDs) {
		// The tag again: Rustic then refuses an ID that does not carry it.
		args := append([]string{"forget", "--filter-tags", tag, "--"}, ids...)
		if _, _, err := r.write(ctx, "forget", logOut, args...); err != nil {
			return done, err
		}
	}
	if !prune {
		return done, nil
	}
	if err := r.ReadyToWrite(ctx, logOut); err != nil {
		return done, err
	}
	args := append([]string{"prune"}, rusticPruneArgs...)
	_, log, err := r.write(ctx, "prune", logOut, args...)
	if err != nil && ctx.Err() == nil && packAlreadyGone(string(log.keep.Bytes())) {
		// A restic prune has deleted packs Rustic had marked. Rustic
		// stops at the first one, and finds nothing amiss when it looks
		// again.
		_, _ = fmt.Fprintln(logOut, "restic has already removed data Rustic had marked; pruning again")
		_, _, err = r.write(ctx, "prune", logOut, args...)
	}
	if err != nil {
		return done, err
	}
	done.Pruned = true
	return done, nil
}

// firstPruneSubset is what Rustic reads of the packs in its check before a
// first prune: all of a small repository, and of a large one a sample that
// costs little to fetch from a provider. restic's check reads none.
const firstPruneSubset = "1G"

// checkBeforePrune checks the repository. Pruning rewrites and deletes
// data, so before Rustic does it for the first time, the repository, with
// what Rustic has written to it, must be found sound: by restic, the
// program that did not write it, where it is installed, and by Rustic's own
// check otherwise.
func (r *rusticRepo) checkBeforePrune(ctx context.Context, logOut io.Writer) error {
	var checker engineRepo = r
	subset, with := firstPruneSubset, "Rustic"
	restic, err := resticEngine{}.Open(r.repo, r.creds)
	switch {
	case err == nil:
		defer restic.Close()
		checker, subset, with = restic, "", "restic"
	case errors.Is(err, errNotInstalled):
		with += ", since " + err.Error() + ","
	default:
		return err
	}
	if err := r.ReadyToWrite(ctx, logOut); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(logOut, "Checking the repository with %s before this job's first prune with Rustic\n", with)
	if err := checker.Check(ctx, subset, logOut); err != nil {
		return fmt.Errorf("the check before this job's first prune with Rustic: %w", err)
	}
	return nil
}

// packAlreadyGone recognizes a prune that failed because a pack it wanted
// to delete is not there any more.
func packAlreadyGone(log string) bool {
	return strings.Contains(log, "Was the file already removed") ||
		strings.Contains(log, "404 Not Found") && strings.Contains(log, "HTTP status client error")
}

// snapshotsToForget applies keep to the snapshots tagged tag the way
// `restic forget --group-by host,tags` does, and returns how many stay and
// the full IDs of the others. Rustic's own rules differ from restic's (a
// week that spans New Year counts twice), and a job's retention must not
// change with the program.
func snapshotsToForget(all []rusticSnapshot, tag string, keep retention) (kept int, remove []string, err error) {
	type dated struct {
		id string
		at time.Time
	}
	groups := map[string][]dated{}
	for _, s := range all {
		if !slices.Contains(s.Tags, tag) {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, s.Time)
		if err != nil || len(s.ID) != 64 || !domain.BackupSnapshotIDRe.MatchString(s.ID) {
			return 0, nil, fmt.Errorf("rustic listed a snapshot Diskyard cannot read (%q, %q); none was removed", s.ID, s.Time)
		}
		tags := slices.Clone(s.Tags)
		sort.Strings(tags)
		key, _ := json.Marshal([]any{s.Hostname, tags})
		groups[string(key)] = append(groups[string(key)], dated{s.ID, at})
	}
	for _, list := range groups {
		sort.SliceStable(list, func(i, k int) bool { return list[i].at.After(list[k].at) })
		// The period each kind last kept a snapshot for. Like restic, each
		// time counts in the zone it was stored with.
		buckets := []struct {
			left   int
			period func(time.Time) int
			last   int
		}{
			{keep.Daily, func(t time.Time) int { return t.Year()*10000 + int(t.Month())*100 + t.Day() }, -1},
			{keep.Weekly, func(t time.Time) int { y, w := t.ISOWeek(); return y*100 + w }, -1},
			{keep.Monthly, func(t time.Time) int { return t.Year()*100 + int(t.Month()) }, -1},
		}
		for i, s := range list {
			stays := false
			for b := range buckets {
				k := &buckets[b]
				// The oldest one also stays while there are some left.
				if p := k.period(s.at); k.left > 0 && (p != k.last || i == len(list)-1) {
					stays = true
					k.last = p
					k.left--
				}
			}
			if stays {
				kept++
			} else {
				remove = append(remove, s.id)
			}
		}
	}
	return kept, remove, nil
}
