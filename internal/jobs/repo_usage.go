package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// How big each backup repository is, kept per repository: several jobs can
// write to one. It is measured after every successful backup.restic run and
// when an admin asks. The root agent does the measuring, since it already
// gets the repository's credentials for the backup, may reach the provider
// and can read a local repository that belongs to root.

var (
	// measureAfterRun is the longest a measurement holds up the end of a
	// backup run, waiting for another one included.
	measureAfterRun = 5 * time.Minute
	// measureOnDemand bounds one that somebody asked for.
	measureOnDemand = 30 * time.Minute
)

// repoHistoryKept is how much history a repository's chart gets.
const repoHistoryKept = 365 * 24 * time.Hour

// ErrMeasuring is returned when the repository is already being measured.
var ErrMeasuring = errors.New("the repository is already being measured")

// repoMeter measures repositories, each by one measurement at a time.
type repoMeter struct {
	store *store.Store
	host  driver.Host

	mu   sync.Mutex
	busy map[string]*measurement // by domain.RepoID
	errs map[string]string       // why the last measurement failed
}

type measurement struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func newRepoMeter(st *store.Store, host driver.Host) *repoMeter {
	return &repoMeter{store: st, host: host, busy: map[string]*measurement{}, errs: map[string]string{}}
}

// claim starts a measurement of repo, or returns the one in progress.
func (m *repoMeter) claim(repo string, cancel context.CancelFunc) (running *measurement, release func()) {
	id := domain.RepoID(repo)
	m.mu.Lock()
	defer m.mu.Unlock()
	if b := m.busy[id]; b != nil {
		return b, nil
	}
	b := &measurement{cancel: cancel, done: make(chan struct{})}
	m.busy[id] = b
	return nil, func() {
		m.mu.Lock()
		delete(m.busy, id)
		m.mu.Unlock()
		close(b.done)
	}
}

// measure asks the agent and keeps the answer, or why there is none. The
// caller holds the claim.
func (m *repoMeter) measure(ctx context.Context, repo string, creds domain.RepoCredentials, engine string) (domain.RepoSize, error) {
	size, err := m.host.MeasureRepository(ctx, repo, creds, engine)
	if err == nil && (size.CurrentBytes < 0 || size.OldBytes != nil && *size.OldBytes < 0) {
		err = errors.New("the storage gave a size below zero")
	}
	if err == nil {
		err = m.store.SaveRepoSize(ctx, repo, size, time.Now())
	}
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = errors.New("it took too long")
	}
	text := ""
	if err != nil {
		text = cleanRepoText(err.Error(), creds, repo)
		err = errors.New(text)
	}
	if !errors.Is(ctx.Err(), context.Canceled) { // stopped, not failed
		m.mu.Lock()
		m.errs[domain.RepoID(repo)] = text
		m.mu.Unlock()
	}
	return size, err
}

// cleanRepoText hides a repository's credentials in text.
func cleanRepoText(text string, creds domain.RepoCredentials, repo string) string {
	for _, v := range credentialSecrets(creds, "restic", repo) {
		text = sanitizeSecret(text, v)
	}
	if bare := domain.RepoWithoutLogin(repo); bare != domain.NormalizeRepo(repo) {
		text = strings.ReplaceAll(text, domain.NormalizeRepo(repo), bare)
	}
	return domain.RedactURLUserinfo(text)
}

// afterRun records what a successful backup added and measures its
// repository. The backup's result is settled by then: whatever goes wrong
// here is a line in the log.
func (m *repoMeter) afterRun(ctx context.Context, jobID, repo string, creds domain.RepoCredentials, engine string, added *int64, logOut io.Writer) {
	if m == nil {
		return
	}
	if logOut == nil {
		logOut = io.Discard
	}
	var err error
	saving := context.WithoutCancel(ctx) // a stop during the cleanup came after the backup
	if added != nil {
		err = m.store.SaveBackupAdded(saving, jobID, repo, *added, time.Now())
	} else {
		err = m.store.ForgetBackupAdded(saving, jobID)
	}
	if err != nil {
		_, _ = fmt.Fprintf(logOut, "Could not record what the backup added: %v\n", err)
	}
	ctx, cancel := context.WithTimeout(ctx, measureAfterRun)
	defer cancel()
	var release func()
	for release == nil {
		var running *measurement
		if running, release = m.claim(repo, cancel); running != nil {
			// It may have begun before this backup ended: measure again.
			select {
			case <-running.done:
			case <-ctx.Done():
				_, _ = fmt.Fprintln(logOut, "The repository was not measured: another measurement of it is still running")
				return
			}
		}
	}
	defer release()
	size, err := m.measure(ctx, repo, creds, engine)
	if err != nil {
		_, _ = fmt.Fprintf(logOut, "The repository could not be measured: %v\n", err)
		return
	}
	_, _ = fmt.Fprintf(logOut, "The repository holds %s\n", size)
}

// stop ends the measurements in progress.
func (m *repoMeter) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range m.busy {
		b.cancel()
	}
}

// MeasureRepository starts measuring a backup job's repository in the
// background and returns; RepoUsage tells when it is done.
func (e *Engine) MeasureRepository(ctx context.Context, jobID string) error {
	_, spec, creds, err := e.resticJob(ctx, jobID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	if e.stopping {
		e.mu.Unlock()
		return errShutdown
	}
	mctx, cancel := context.WithTimeout(context.Background(), measureOnDemand)
	running, release := e.meter.claim(spec.Repo, cancel)
	if running != nil {
		e.mu.Unlock()
		cancel()
		return ErrMeasuring
	}
	e.runs.Add(1)
	e.mu.Unlock()
	e.notify("jobs")
	go func() {
		defer e.runs.Done()
		defer cancel()
		_, _ = e.meter.measure(mctx, spec.Repo, creds, spec.Engine)
		release()
		e.notify("jobs")
	}()
	return nil
}

// repoJobs are the backup jobs by repository, in the store's order.
func (e *Engine) repoJobs(ctx context.Context) (ids []string, repos map[string]string, byRepo map[string][]domain.Job, err error) {
	list, err := e.store.ListJobs(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	repos, byRepo = map[string]string{}, map[string][]domain.Job{}
	for _, j := range list {
		var s backupSpec
		if j.Kind != "backup.restic" || json.Unmarshal(j.Spec, &s) != nil || strings.TrimSpace(s.Repo) == "" {
			continue
		}
		id := domain.RepoID(s.Repo)
		if repos[id] == "" {
			ids = append(ids, id)
			repos[id] = s.Repo
		}
		byRepo[id] = append(byRepo[id], j)
	}
	return ids, repos, byRepo, nil
}

// RepoUsages is the size and cost of every backup job's repository, without
// the history.
func (e *Engine) RepoUsages(ctx context.Context) ([]domain.RepoUsage, error) {
	ids, repos, byRepo, err := e.repoJobs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.RepoUsage, 0, len(ids))
	for _, id := range ids {
		u, err := e.repoUsage(ctx, repos[id], byRepo[id])
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

// JobRepoUsage is the size, cost and history of a backup job's repository.
func (e *Engine) JobRepoUsage(ctx context.Context, jobID string) (domain.RepoUsage, error) {
	j, err := e.store.GetJob(ctx, jobID)
	if err != nil {
		return domain.RepoUsage{}, err
	}
	var s backupSpec
	if j.Kind != "backup.restic" {
		return domain.RepoUsage{}, invalidf("job %q is a %s job; only restic backup jobs have a repository to measure", j.Name, j.Kind)
	}
	if err := json.Unmarshal(j.Spec, &s); err != nil {
		return domain.RepoUsage{}, err
	}
	if strings.TrimSpace(s.Repo) == "" {
		return domain.RepoUsage{}, invalidf("job %q has no repository", j.Name)
	}
	_, _, byRepo, err := e.repoJobs(ctx)
	if err != nil {
		return domain.RepoUsage{}, err
	}
	u, err := e.repoUsage(ctx, s.Repo, byRepo[domain.RepoID(s.Repo)])
	if err != nil {
		return u, err
	}
	u.History, err = e.store.RepoSizeHistory(ctx, s.Repo, time.Now().Add(-repoHistoryKept))
	return u, err
}

func (e *Engine) repoUsage(ctx context.Context, repo string, list []domain.Job) (domain.RepoUsage, error) {
	u := domain.RepoUsage{Repo: domain.RepoWithoutLogin(repo), Jobs: make([]domain.RepoUsageJob, 0, len(list))}
	id := domain.RepoID(repo)
	e.meter.mu.Lock()
	u.Measuring, u.Error = e.meter.busy[id] != nil, e.meter.errs[id]
	e.meter.mu.Unlock()
	var err error
	if u.Price, err = e.store.RepoPrice(ctx, repo); err != nil {
		return u, err
	}
	size, at, ok, err := e.store.RepoSize(ctx, repo)
	if err != nil {
		return u, err
	}
	if ok {
		u.CurrentBytes, u.OldBytes, u.Method, u.MeasuredAt = &size.CurrentBytes, size.OldBytes, size.Method, at
		total := size.CurrentBytes
		if size.OldBytes != nil {
			total += *size.OldBytes
		}
		u.MonthlyCost = u.Price.Monthly(total)
	}
	for _, j := range list {
		uj := domain.RepoUsageJob{ID: j.ID, Name: j.Name}
		if uj.AddedBytes, uj.AddedAt, err = e.store.BackupAdded(ctx, j.ID, repo); err != nil {
			return u, err
		}
		u.Jobs = append(u.Jobs, uj)
	}
	return u, nil
}

// SetRepoPrice sets what a repository's storage costs.
func (e *Engine) SetRepoPrice(ctx context.Context, repo string, p domain.RepoPrice) error {
	if strings.TrimSpace(repo) == "" {
		return invalidf("repository is required")
	}
	if err := p.Validate(); err != nil {
		return invalidf("%s", err)
	}
	return e.store.SetRepoPrice(ctx, repo, p)
}
