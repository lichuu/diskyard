package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// A share's recycle bin with a retention period is emptied by a job Diskyard
// keeps for it: turning the bin on with "keep N days" is enough, nobody has
// to make the job. The job follows the share: it is made when the bin and a
// retention are set, follows a change of name or days, and goes when the
// bin, the retention or the share goes. A user may pause it or move its time;
// that stays. A recycle.prune job the user made for the share themselves
// replaces it.

// recycleJobPrefix starts the id of each job kept for a share's bin.
const recycleJobPrefix = "recycle-bin-"

// RecycleJobSchedule is when a recycle bin is emptied: daily, at night.
const RecycleJobSchedule = "17 3 * * *"

func recycleJobID(sh domain.Share) string {
	key := sh.ID
	if key == "" {
		key = sh.Name
	}
	return recycleJobPrefix + key
}

func recycleJobName(sh domain.Share) string {
	return fmt.Sprintf("Empty recycle bin of %s (keep %d days)", sh.Name, sh.SMB.RecycleRetentionDays)
}

// SyncRecycleJobs makes the store's recycle.prune jobs match the shares'
// recycle bin settings. It changes only the jobs it keeps itself, never one
// while it runs, and reloads the schedule when it changed anything.
func (e *Engine) SyncRecycleJobs(ctx context.Context) error {
	shares, err := e.store.ListShares(ctx)
	if err != nil {
		return err
	}
	list, err := e.store.ListJobs(ctx)
	if err != nil {
		return err
	}
	ours := map[string]domain.Job{}
	otherKinds := map[string]string{}
	userMade := map[string]bool{} // share names with a recycle.prune job of the user's own
	for _, j := range list {
		if j.Kind != "recycle.prune" {
			if strings.HasPrefix(j.ID, recycleJobPrefix) {
				otherKinds[j.ID] = j.Kind
			}
			continue
		}
		if strings.HasPrefix(j.ID, recycleJobPrefix) {
			ours[j.ID] = j
			continue
		}
		var s recyclePruneSpec
		if json.Unmarshal(j.Spec, &s) == nil {
			userMade[strings.ToLower(s.ShareName)] = true
		}
	}
	changed := false
	want := map[string]bool{}
	var errs []string
	var pending []domain.Job
	for _, sh := range shares {
		if !sh.SMB.Enabled || !sh.SMB.RecycleBin || sh.SMB.RecycleRetentionDays <= 0 || userMade[strings.ToLower(sh.Name)] {
			continue
		}
		id := recycleJobID(sh)
		if kind, taken := otherKinds[id]; taken {
			errs = append(errs, fmt.Sprintf("%s: ID already used by a %s job", id, kind))
			continue
		}
		want[id] = true
		j, exists := ours[id]
		// Retention belongs to the share. Reporting belongs to the job.
		var next struct {
			recyclePruneSpec
			Report json.RawMessage `json:"report,omitempty"`
		}
		if exists {
			if err := json.Unmarshal(j.Spec, &next); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", id, err))
				continue
			}
		}
		next.recyclePruneSpec = recyclePruneSpec{ShareName: sh.Name, OlderThanDays: sh.SMB.RecycleRetentionDays}
		spec, err := json.Marshal(next)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		if exists && j.Name == recycleJobName(sh) && string(j.Spec) == string(spec) {
			continue
		}
		if !exists {
			j = domain.Job{ID: id, Kind: "recycle.prune", Schedule: RecycleJobSchedule, Enabled: true}
		}
		j.Name, j.Spec = recycleJobName(sh), spec
		pending = append(pending, j)
	}
	for id := range ours {
		if want[id] {
			continue
		}
		if err := e.WhileIdle(id, func() error { return e.store.DeleteJob(ctx, id) }); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		changed = true
	}
	// A removed share's job can still have the name its replacement needs.
	for _, j := range pending {
		if err := e.WhileIdle(j.ID, func() error { return e.store.UpsertJob(ctx, j) }); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", j.ID, err))
			continue
		}
		changed = true
	}
	if changed {
		if err := e.Reload(ctx); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("recycle bin jobs: %s", strings.Join(errs, "; "))
	}
	return nil
}

// KeepRecycleJobs runs SyncRecycleJobs now and then every interval until ctx
// ends, so a bin set from the console, the CLI or a restored configuration
// is emptied without anyone making a job.
func (e *Engine) KeepRecycleJobs(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		_ = e.SyncRecycleJobs(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
