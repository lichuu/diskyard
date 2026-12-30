package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// The source guard: before a backup, mirror, replication, snapshot or pull
// job touches its destination, it checks that the folder it reads (for a
// pull, the folder it fills) is really there. A disk or pool that is not
// mounted leaves its mount point as an empty folder on the filesystem below,
// and backing that up lets retention age out the real backups, syncing it
// deletes the copy.
//
// The rules, in order. The folder is refused when:
//
//  1. the host says a mount is missing: it is under a mount point that
//     /etc/fstab names and nothing is mounted on, or on a ZFS dataset that
//     is not mounted, or it did not answer within 30 seconds;
//  2. it does not exist (a pull destination may not exist before its first
//     successful run: rsync makes it);
//  3. at the job's last successful run it was on a filesystem mounted at M,
//     and now M is not mounted (the folder has fallen through to the
//     filesystem below, whether or not something has written into it since),
//     or a different filesystem is mounted at M (or over a folder that
//     already held data);
//  4. it is empty, and the job has seen data in it before: its last
//     successful run did, or the job ran successfully before the guard kept
//     a record. A sync mirror refuses an empty folder always, since all it
//     could do is delete.
//
// So a new share that is still empty is backed up, mirrored by copy or
// snapshotted until it first holds something. From then on an empty folder
// stops the job until its disk is mounted again, or a file is put in it if
// it is meant to be empty now.
//
// What the folder looked like at the last successful run is kept per job in
// the store's metadata, keyed by the folder's path.

const sourceGuardKeyPrefix = store.JobFlagSourceGuard

type sourceRecord struct {
	MountPoint    string `json:"mountPoint"`
	FSType        string `json:"fsType,omitempty"`
	MountIdentity string `json:"mountIdentity,omitempty"`
	HadData       bool   `json:"hadData"`
}

type sourceRecords map[string]sourceRecord

type guardOptions struct {
	// role names the folder in messages: "source" or "destination".
	role string
	// mayNotExist lets the folder be missing as long as the job has never
	// succeeded with it (a pull destination before its first run).
	mayNotExist bool
	// emptyAlwaysRefused is set for jobs that can only delete when the
	// folder is empty (a sync mirror).
	emptyAlwaysRefused string
	// nothingDone ends every refusal: what the job did not do.
	nothingDone string
}

// sourceGuard is a passed check. succeeded records what the folders looked
// like, once the job's run has worked.
type sourceGuard struct {
	store  *store.Store
	jobID  string
	states []domain.SourceState
}

func loadSourceRecords(ctx context.Context, st *store.Store, jobID string) (sourceRecords, error) {
	recs := sourceRecords{}
	if st == nil || jobID == "" {
		return recs, nil
	}
	raw, err := st.GetMetaFlag(ctx, sourceGuardKeyPrefix+jobID)
	if err != nil {
		return nil, fmt.Errorf("cannot read what this job's folders looked like at its last run: %w", err)
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &recs); err != nil {
			return nil, fmt.Errorf("cannot read what this job's folders looked like at its last run: %w", err)
		}
		if recs == nil {
			return nil, errors.New("cannot read what this job's folders looked like at its last run: expected a folder map")
		}
	}
	return recs, nil
}

// Older jobs have no folder records. Save the evidence of a prior
// success before repeated refusals can push it out of retained history.
// No mount identity can be inferred from the old run.
func rememberPriorSuccess(ctx context.Context, st *store.Store, jobID string, states []domain.SourceState, recs sourceRecords) error {
	if st == nil || jobID == "" {
		return nil
	}
	var missing []string
	for _, s := range states {
		// Preserve existing records, including sources known to have
		// always been empty. A pull may also target a new folder.
		if _, known := recs[s.Path]; !known && (len(recs) == 0 || s.Empty) {
			missing = append(missing, s.Path)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	_, err := st.LatestSuccessfulJobRun(ctx, jobID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot check this job's previous runs: %w", err)
	}
	for _, path := range missing {
		recs[path] = sourceRecord{HadData: true}
	}
	raw, err := json.Marshal(recs)
	if err != nil {
		return err
	}
	if err := st.SetMetaFlag(ctx, sourceGuardKeyPrefix+jobID, string(raw)); err != nil {
		return fmt.Errorf("cannot preserve this job's earlier folder history: %w", err)
	}
	return nil
}

// checkSources inspects each path through the host and applies the rules
// above. It writes what it found to logOut.
func checkSources(ctx context.Context, st *store.Store, host driver.Host, jobID string, paths []string, opt guardOptions, logOut io.Writer) (*sourceGuard, error) {
	states := make([]domain.SourceState, 0, len(paths))
	for _, p := range paths {
		s, err := host.InspectSource(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("cannot check %s folder %s: %w. %s", opt.role, p, err, opt.nothingDone)
		}
		s.Path = p
		states = append(states, s)
	}
	return judgeSources(ctx, st, jobID, states, opt, logOut)
}

// judgeSources applies the rules to folder states looked at by the caller.
func judgeSources(ctx context.Context, st *store.Store, jobID string, states []domain.SourceState, opt guardOptions, logOut io.Writer) (*sourceGuard, error) {
	recs, err := loadSourceRecords(ctx, st, jobID)
	if err != nil {
		return nil, err
	}
	if err := rememberPriorSuccess(ctx, st, jobID, states, recs); err != nil {
		return nil, err
	}
	for _, s := range states {
		if err := judgeSource(s, recs, opt); err != nil {
			return nil, err
		}
		if logOut != nil {
			what := "holds data"
			if !s.Exists {
				what = "does not exist yet"
			} else if s.Empty {
				what = "is empty"
			}
			if s.MountIdentity != "" {
				_, _ = fmt.Fprintf(logOut, "Checked %s %s: %s, on %s (%s %s, %s)\n", opt.role, s.Path, what, s.MountPoint, s.FSType, s.MountSource, s.MountIdentity)
			} else {
				_, _ = fmt.Fprintf(logOut, "Checked %s %s: %s, on %s (%s %s)\n", opt.role, s.Path, what, s.MountPoint, s.FSType, s.MountSource)
			}
		}
	}
	return &sourceGuard{store: st, jobID: jobID, states: states}, nil
}

func judgeSource(s domain.SourceState, recs sourceRecords, opt guardOptions) error {
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("%s. %s", fmt.Sprintf(format, a...), opt.nothingDone)
	}
	if s.Problem != "" {
		return refuse("The %s folder is not where it should be: %s. Mount it, then run the job again", opt.role, s.Problem)
	}
	rec, known := recs[s.Path]
	if !s.Exists {
		if opt.mayNotExist && !known {
			return nil
		}
		return refuse("The %s folder %s does not exist (is the disk or pool that holds it mounted?)", opt.role, s.Path)
	}
	if !s.IsDir {
		return refuse("The %s %s is not a folder", opt.role, s.Path)
	}
	if known && rec.MountPoint != "" {
		if s.MountPoint != rec.MountPoint {
			if pathWithin(rec.MountPoint, s.MountPoint) {
				return refuse("%s is not mounted: at this job's last successful run the %s folder %s was on the filesystem mounted there, and now it is on %s. Mount %s, then run the job again",
					rec.MountPoint, opt.role, s.Path, s.MountPoint, rec.MountPoint)
			}
			// A new empty folder on an ancestor mount (e.g. /) is allowed to
			// gain its disk mount below it. Once it has held data, or if it
			// moved to an unrelated mount, refuse the mount change.
			if rec.HadData || !pathWithin(s.MountPoint, rec.MountPoint) {
				return refuse("A different filesystem is mounted for the %s folder %s: at this job's last successful run it was on %s, and now it is on %s. Mount the expected filesystem, then run the job again",
					opt.role, s.Path, rec.MountPoint, s.MountPoint)
			}
		} else {
			if rec.MountIdentity != "" && s.MountIdentity != rec.MountIdentity {
				if s.MountIdentity == "" {
					return refuse("Cannot confirm the same filesystem is mounted at %s for the %s folder %s: at this job's last successful run it was %s, and the current mount has no stable identity. Mount the expected filesystem, then run the job again",
						s.MountPoint, opt.role, s.Path, rec.MountIdentity)
				}
				return refuse("A different filesystem is mounted at %s for the %s folder %s: at this job's last successful run it was %s, and now it is %s. Mount the expected filesystem, then run the job again",
					s.MountPoint, opt.role, s.Path, rec.MountIdentity, s.MountIdentity)
			}
			if rec.FSType != "" && s.FSType != "" && s.FSType != rec.FSType {
				return refuse("A different filesystem is mounted at %s for the %s folder %s: at this job's last successful run it was %s, and now it is %s. Mount the expected filesystem, then run the job again",
					s.MountPoint, opt.role, s.Path, rec.FSType, s.FSType)
			}
		}
	}
	if s.Empty {
		if opt.emptyAlwaysRefused != "" {
			return refuse("The %s folder %s is empty: %s. If its disk or pool is not mounted, mount it", opt.role, s.Path, opt.emptyAlwaysRefused)
		}
		if rec.HadData {
			return refuse("The %s folder %s is empty, but it held data at this job's earlier runs. If its disk or pool is not mounted, mount it, then run the job again. If it is meant to be empty now, put a file in it", opt.role, s.Path)
		}
	}
	return nil
}

// pathWithin reports whether p is dir or below it.
func pathWithin(p, dir string) bool {
	return dir == "/" || p == dir || strings.HasPrefix(p, dir+"/")
}

// succeeded records the folders as they were when the run started, for the
// next run to compare with. A folder that held data keeps that mark.
func (g *sourceGuard) succeeded(ctx context.Context, logOut io.Writer) {
	if g == nil || g.store == nil || g.jobID == "" {
		return
	}
	recs, err := loadSourceRecords(ctx, g.store, g.jobID)
	if err != nil {
		if logOut != nil {
			_, _ = fmt.Fprintf(logOut, "warning: could not update folder records: %v\n", err)
		}
		return
	}
	for _, s := range g.states {
		// A pull can create its destination. Inspection already identified
		// the containing mount, even if the folder did not yet exist.
		prev := recs[s.Path]
		fsType := s.FSType
		if fsType == "" {
			fsType = prev.FSType
		}
		mountID := s.MountIdentity
		if mountID == "" && s.MountPoint == prev.MountPoint {
			mountID = prev.MountIdentity
		}
		recs[s.Path] = sourceRecord{
			MountPoint:    s.MountPoint,
			FSType:        fsType,
			MountIdentity: mountID,
			HadData:       (s.Exists && !s.Empty) || prev.HadData,
		}
	}
	raw, _ := json.Marshal(recs)
	if err := g.store.SetMetaFlag(ctx, sourceGuardKeyPrefix+g.jobID, string(raw)); err != nil && logOut != nil {
		_, _ = fmt.Fprintf(logOut, "warning: could not record what the folders looked like: %v\n", err)
	}
}
