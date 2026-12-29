package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/store"
)

// InvalidJobError is a job change Diskyard refuses because of what was
// asked for, not because something broke.
type InvalidJobError struct{ Msg string }

func (e *InvalidJobError) Error() string { return e.Msg }

func invalidf(format string, args ...any) error {
	return &InvalidJobError{Msg: fmt.Sprintf(format, args...)}
}

// JobChange is an edit of an existing job. The job keeps its ID, so a
// snapshot job keeps owning (and pruning) the snapshots it took and a
// backup job keeps its restic tag.
//
// A field left nil or empty keeps what the job has, so a partial edit never
// resets a setting it does not name: nil Name, Schedule or Enabled keep the
// job's own, and an empty Spec keeps its spec. A Spec that is given replaces
// the stored one as a whole. To clear the schedule (a job run only by hand),
// point Schedule at "".
type JobChange struct {
	ExpectedUpdatedAt string
	Name              *string
	Kind              string // optional; must match the job's kind
	Schedule          *string
	Enabled           *bool
	Spec              json.RawMessage
	// Secret replaces the job's password or key; empty keeps the stored one.
	Secret      string
	ClearSecret bool
	// RepoCredentials sets storage credentials of the job's repository
	// (S3 keys, ...); a key left empty keeps the stored value.
	RepoCredentials      map[string]string
	ClearRepoCredentials []string
	// ReportToken is sent with the job's report; empty keeps the stored one.
	ReportToken string
	// Admin is set when an admin makes the change: only an admin may set
	// or change what a run does as root (CheckRootFields).
	Admin bool
	// Actor is who makes the change; a consent it turns on is recorded in
	// their name (StampPlacementConsent).
	Actor string
}

// JobSecretName is where a job's own password or key is kept.
func JobSecretName(jobID string) string { return "job:" + jobID + ":secret" }

// JobRepo names the repository a job opens and the tool it opens it with,
// or "" for a job that opens none.
func JobRepo(kind string, spec json.RawMessage) (tool, repo string) {
	var s struct {
		Repo string `json:"repo"`
		Tool string `json:"tool"`
	}
	if json.Unmarshal(spec, &s) != nil || strings.TrimSpace(s.Repo) == "" {
		return "", ""
	}
	switch kind {
	case "backup.restic", "backup.verify":
		return "restic", strings.TrimSpace(s.Repo)
	case "backup.watch":
		return s.Tool, strings.TrimSpace(s.Repo)
	}
	return "", ""
}

// SaveJobSecrets stores a job's typed secret (pointing the spec's
// secretName at it) and its repository's storage credentials. It returns
// the spec to save.
func SaveJobSecrets(ctx context.Context, st store.Secrets, j domain.Job, secret string, creds map[string]string, clearCreds []string) (json.RawMessage, error) {
	spec := j.Spec
	tool, repo := JobRepo(j.Kind, spec)
	if len(creds) > 0 || len(clearCreds) > 0 {
		if repo == "" {
			return nil, invalidf("%s jobs have no repository to store credentials for", j.Kind)
		}
		if err := SaveRepoCredentials(ctx, st, tool, repo, creds, clearCreds); err != nil {
			return nil, &InvalidJobError{Msg: err.Error()}
		}
	}
	if secret == "" {
		return spec, nil
	}
	key := JobSecretName(j.ID)
	if err := st.PutSecret(ctx, key, []byte(secret)); err != nil {
		return nil, err
	}
	var m map[string]any
	if decodeSpec(spec, &m) != nil || m == nil {
		return spec, nil
	}
	m["secretName"] = key
	if tool == "restic" && repo != "" {
		// Indexed by repository too, so the restore page and verify jobs
		// of the same repository find the password.
		if err := st.PutSecret(ctx, "restic:"+repo, []byte(secret)); err != nil {
			return nil, err
		}
	}
	return json.Marshal(m)
}

// decodeSpec is json.Unmarshal for a spec that is written back or compared:
// it keeps numbers as they were written, where a plain decode into any
// rounds large ones.
func decodeSpec(spec json.RawMessage, v any) error {
	// Unmarshal first: a Decoder ignores what follows the first value and
	// words some errors differently.
	if err := json.Unmarshal(spec, v); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(spec))
	dec.UseNumber()
	return dec.Decode(v)
}

func specField(spec json.RawMessage, key string) string {
	var m map[string]any
	if json.Unmarshal(spec, &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func canonicalJSON(raw json.RawMessage) string {
	var v any
	if decodeSpec(raw, &v) != nil {
		return string(raw)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// UpdateJob applies ch to the job id and reloads the schedule.
//
// A change to what a run does (its spec, secret or credentials) waits for
// no run and is refused while one is in progress; the name, schedule and
// pause state can change at any time, since a run never reads them.
func (e *Engine) UpdateJob(ctx context.Context, id string, ch JobChange) (domain.Job, error) {
	cur, err := e.store.GetJob(ctx, id)
	if err != nil {
		return domain.Job{}, err
	}
	if ch.ExpectedUpdatedAt != "" && cur.UpdatedAt != ch.ExpectedUpdatedAt {
		return domain.Job{}, fmt.Errorf("job changed, reopen it before saving: %w", store.ErrStale)
	}
	if ch.ClearSecret && ch.Secret != "" {
		return domain.Job{}, invalidf("give a new secret or clear it, not both")
	}
	if ch.Kind != "" && ch.Kind != cur.Kind {
		return domain.Job{}, invalidf("a job's kind cannot change (%s to %s); create a new job instead", cur.Kind, ch.Kind)
	}
	next := cur
	if ch.Name != nil {
		next.Name = strings.TrimSpace(*ch.Name)
		if next.Name == "" {
			return domain.Job{}, invalidf("job name required")
		}
	}
	if ch.Schedule != nil {
		next.Schedule = strings.TrimSpace(*ch.Schedule)
	}
	if ch.Enabled != nil {
		next.Enabled = *ch.Enabled
	}
	if spec := bytes.TrimSpace(ch.Spec); len(spec) > 0 && !bytes.Equal(spec, []byte("null")) {
		next.Spec = ch.Spec
	}
	next.Spec, err = keepSecretName(cur.Spec, next.Spec, ch.ClearSecret)
	if err != nil {
		return domain.Job{}, err
	}
	if next.Spec, err = keepBackupEngine(cur.Kind, cur.Spec, next.Spec); err != nil {
		return domain.Job{}, err
	}
	if next.Spec, err = StampPlacementConsent(cur.Kind, cur.Spec, next.Spec, ch.Actor, time.Now()); err != nil {
		return domain.Job{}, err
	}
	if cur.Kind == "snap.create" {
		// A snapshot job prunes only the snapshots named after its share,
		// prefix and ID: changing either would leave the old ones forever.
		for _, k := range []string{"shareName", "prefix"} {
			old, nw := specField(cur.Spec, k), specField(next.Spec, k)
			if k == "prefix" && old == "" {
				old = "auto"
			}
			if k == "prefix" && nw == "" {
				nw = "auto"
			}
			if old != nw {
				return domain.Job{}, invalidf("a snapshot job's %s cannot change: it identifies the snapshots the job keeps and removes. Create a new job instead", k)
			}
		}
	}
	if err := CheckRootFields(cur.Kind, cur.Spec, next.Spec, ch.Admin); err != nil {
		return domain.Job{}, err
	}
	if err := CheckOutsideSources(ctx, e.store, cur.Kind, cur.Spec, next.Spec, ch.Admin); err != nil {
		return domain.Job{}, err
	}
	if err := CheckSecretUse(ctx, e.store, next, cur.Spec, ch.Secret != "" || ch.ClearSecret, ch.Admin); err != nil {
		return domain.Job{}, err
	}
	if err := e.ValidateJob(next); err != nil {
		return domain.Job{}, &InvalidJobError{Msg: err.Error()}
	}
	if err := e.checkProgramChange(ctx, cur.Kind, cur.Spec, next.Spec, ch.RepoCredentials, ch.ClearRepoCredentials); err != nil {
		return domain.Job{}, err
	}
	runChange := canonicalJSON(cur.Spec) != canonicalJSON(next.Spec) || ch.Secret != "" || ch.ClearSecret || ch.ReportToken != "" ||
		len(ch.RepoCredentials) > 0 || len(ch.ClearRepoCredentials) > 0
	save := func() error {
		return e.store.WithJobWrite(ctx, func(w *store.JobWrite) error {
			spec, err := SaveJobSecrets(ctx, w, next, ch.Secret, ch.RepoCredentials, ch.ClearRepoCredentials)
			if err != nil {
				return err
			}
			if next.Spec, err = saveReportToken(ctx, w, id, cur.Spec, spec, ch.ReportToken); err != nil {
				return err
			}
			if ch.ClearSecret {
				if err := w.DeleteSecret(ctx, JobSecretName(id)); err != nil {
					return err
				}
			}
			if err := w.SaveJob(ctx, next, !runChangesContent(ch, cur.Spec, next.Spec), runChange); err != nil {
				if errors.Is(err, store.ErrRunInProgress) {
					return ErrJobRunning
				}
				if errors.Is(err, store.ErrStale) {
					return err
				}
				return &InvalidJobError{Msg: err.Error()}
			}
			return nil
		})
	}
	if runChange {
		e.closeAbandoned(ctx, id)
		err = e.WhileIdle(id, save)
	} else {
		err = save()
	}
	if err != nil {
		return domain.Job{}, err
	}
	if err := e.Reload(context.WithoutCancel(ctx)); err != nil {
		return domain.Job{}, fmt.Errorf("change saved but schedules could not be refreshed: %w", err)
	}
	return e.store.GetJob(ctx, id)
}

// contentNeutralSpecKeys are spec fields that say how long backups are kept
// or whom a run reports to, not what a run reads or where it writes.
var contentNeutralSpecKeys = []string{"keepDaily", "keepWeekly", "keepMonthly", "keepCount", "keepOnCopy", "pruneEvery", "report"}

// runChangesContent reports whether a change touches what the job works on
// or where: anything but its name, schedule, pause state, retention and
// report. A run from before such a change says nothing about the job as it
// is now. When unsure it says yes.
func runChangesContent(ch JobChange, cur, next json.RawMessage) bool {
	if ch.Secret != "" || ch.ClearSecret || len(ch.RepoCredentials) > 0 || len(ch.ClearRepoCredentials) > 0 {
		return true
	}
	var a, b map[string]any
	if decodeSpec(cur, &a) != nil || decodeSpec(next, &b) != nil || a == nil || b == nil {
		return true
	}
	for _, k := range contentNeutralSpecKeys {
		delete(a, k)
		delete(b, k)
	}
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA != nil || errB != nil || !bytes.Equal(ja, jb)
}

// keepSecretName carries the stored secretName into an edited spec that
// does not name one (a form never shows it), unless the secret is cleared.
func keepSecretName(cur, next json.RawMessage, clear bool) (json.RawMessage, error) {
	var m map[string]any
	if err := decodeSpec(next, &m); err != nil || m == nil {
		return nil, invalidf("spec must be a JSON object")
	}
	if clear {
		delete(m, "secretName")
	} else if _, has := m["secretName"]; !has {
		if old := specField(cur, "secretName"); old != "" {
			m["secretName"] = old
		}
	}
	return json.Marshal(m)
}

// SetEnabled pauses or resumes a job's schedule. Pausing does not stop a
// run in progress.
func (e *Engine) SetEnabled(ctx context.Context, id string, enabled bool) (domain.Job, error) {
	j, err := e.store.GetJob(ctx, id)
	if err != nil {
		return domain.Job{}, err
	}
	if j.Enabled != enabled {
		j.Enabled = enabled
		if err := e.store.WithJobWrite(ctx, func(w *store.JobWrite) error {
			return w.SaveJob(ctx, j, true, false)
		}); err != nil {
			if errors.Is(err, store.ErrStale) {
				return domain.Job{}, err
			}
			return domain.Job{}, &InvalidJobError{Msg: err.Error()}
		}
		if err := e.Reload(context.WithoutCancel(ctx)); err != nil {
			return domain.Job{}, fmt.Errorf("change saved but schedules could not be refreshed: %w", err)
		}
	}
	return e.store.GetJob(ctx, id)
}

// IsInvalid reports whether err is a refused change rather than a failure.
func IsInvalid(err error) bool {
	var ie *InvalidJobError
	return errors.As(err, &ie)
}

// RemoteUsers names the jobs that use an rclone remote: mirrors to it and
// restic repositories stored in it. A remote in use is not removed.
func RemoteUsers(ctx context.Context, st *store.Store, name string) ([]string, error) {
	list, err := st.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	var users []string
	for _, j := range list {
		var spec struct {
			RemoteName string `json:"remoteName"`
			Repo       string `json:"repo"`
		}
		if json.Unmarshal(j.Spec, &spec) != nil {
			continue
		}
		if (j.Kind == "mirror.rclone" && spec.RemoteName == name) || strings.HasPrefix(spec.Repo, "rclone:"+name+":") {
			users = append(users, j.Name)
		}
	}
	sort.Strings(users)
	return users, nil
}

// CreateJob stores a validated job and all its credentials in one transaction.
func CreateJob(ctx context.Context, st *store.Store, j domain.Job, secret string, creds map[string]string, reportToken string) error {
	j.UpdatedAt = ""
	return st.WithJobWrite(ctx, func(w *store.JobWrite) error {
		spec, err := SaveJobSecrets(ctx, w, j, secret, creds, nil)
		if err != nil {
			return err
		}
		if j.Spec, err = saveReportToken(ctx, w, j.ID, nil, spec, reportToken); err != nil {
			return err
		}
		err = w.SaveJob(ctx, j, false, false)
		if err != nil && !errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("%w: %w", store.ErrConflict, err)
		}
		return err
	})
}
