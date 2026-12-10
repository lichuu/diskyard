package app

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"diskyard/internal/alert"
	"diskyard/internal/heartbeat"
)

// Monitoring: one overall answer (GET /api/health, MCP get_health), the
// numbers for Prometheus (/metrics, metrics.go), and diskyard's own
// heartbeat. All three are built from the problems the alerts gather
// (gatherProblems), never a second evaluation, and in the server they read
// only what the daemon already holds: RunMonitor keeps the storage and
// clients reports fresh, so a scrape never runs smartctl, zpool or restic.

// Health levels, worst last.
const (
	HealthOK       = "ok"
	HealthDegraded = "degraded"
	HealthFailed   = "failed"
)

const (
	// healthMaxAge is how long one look at every source is reused.
	healthMaxAge = 15 * time.Second
	// healthDeadline bounds one look; in a one-shot process (the stdio
	// MCP server) it may check the backups first.
	healthDeadline = 2 * time.Minute
	// monitorTick is how often RunMonitor reads the connected clients;
	// monitorStorageEvery how often it reads the disks and pools.
	monitorTick         = time.Minute
	monitorStorageEvery = 5 * time.Minute
	// heartbeatFirst is how long after start the first heartbeat goes,
	// so the first storage probe and backup check have had their time.
	heartbeatFirst = time.Minute
)

// sourceLabels name the sources for a person.
var sourceLabels = map[string]string{
	"storage":     "the disks and pools",
	"backups":     "the backups",
	"jobs":        "the backup jobs' state",
	"maintenance": "the pool maintenance state",
	"mirrors":     "the cloud mirrors' state",
	"snapshots":   "the snapshot schedules' state",
	"remotes":     "the folders from other servers",
	"replication": "the replications' state",
	"services":    "whether the file services run",
	"files":       "the generated files",
}

// healthSources is every source, in the order /metrics lists them.
var healthSources = []string{"storage", "backups", "jobs", "maintenance", "mirrors", "snapshots", "remotes", "replication", "services", "files"}

// HealthProblem is one problem in GET /api/health.
type HealthProblem struct {
	Key string `json:"key"`
	// Source is storage, backups, jobs, maintenance, mirrors, snapshots,
	// services or files.
	Source string `json:"source"`
	// Level is degraded or failed: what this problem makes the status.
	Level   string `json:"level"`
	Message string `json:"message"`
	// Since is when diskyard first saw it: the alert state's first sight
	// when alerts are configured, else this process's; null if unknown.
	Since *time.Time `json:"since"`
}

// HealthView is GET /api/health and MCP get_health.
type HealthView struct {
	// Status is ok, degraded or failed: the worst level among Problems.
	Status   string          `json:"status"`
	Problems []HealthProblem `json:"problems"`
	// Notes say what the answer could not include yet, and why the
	// heartbeat could not be sent; they never change Status.
	Notes     []string  `json:"notes"`
	CheckedAt time.Time `json:"checkedAt"`
	Version   string    `json:"version"`
}

// problemLevel says what a problem makes the overall status. Failed is
// "act now": a disk SMART calls failing, a pool or array that lost its
// redundancy, failed or is not running, or shares nobody can reach (a file
// service stopped, the Samba include missing). Everything else is degraded:
// it needs attention, but nothing is down or one failure from loss.
func problemLevel(key string) string {
	parts := strings.Split(key, ":")
	last := parts[len(parts)-1]
	switch parts[0] {
	case "disk":
		if last == "failing" {
			return HealthFailed
		}
	case "pool":
		switch last {
		case "failed", "inactive", "degraded", "failed-member", "data-errors":
			return HealthFailed
		}
	case "service":
		if last == "stopped" {
			return HealthFailed
		}
	case "samba":
		if last == "include-missing" {
			return HealthFailed
		}
	case "remote":
		// A folder from another server that shares are on is down: those
		// shares cannot be reached.
		if last == "shares-down" {
			return HealthFailed
		}
	}
	return HealthDegraded
}

func levelRank(l string) int {
	switch l {
	case HealthFailed:
		return 2
	case HealthDegraded:
		return 1
	}
	return 0
}

// unreadableKey is the problem a source that could not be read makes in
// the health answer (not in the alerts, which carry its old problems
// instead): "<source>:unreadable" when the source owns that prefix, else its
// first key prefix and "unreadable": storage:unreadable, backup:unreadable,
// job:unreadable, service:unreadable, files:unreadable. No real key has that
// shape.
func unreadableKey(src string) string {
	if slices.Contains(alertSources[src], src+":") {
		return src + ":unreadable"
	}
	return alertSources[src][0] + "unreadable"
}

// monitorState is App's share of the monitoring.
type monitorState struct {
	mu sync.Mutex
	// running is set by RunMonitor: the reports are kept fresh in the
	// background, so a look reads only them.
	running bool
	// since is when this process first saw each problem; prev is the last
	// look's problems, carried forward for a source that could not be read.
	since map[string]time.Time
	prev  map[string]HealthProblem
	snap  shared[HealthView]
	// sig sums up the last look's problems, so a look that finds a
	// different set publishes an alerts event.
	sig string

	// The heartbeat: whether the last push failed (and why), and whether
	// one was tried yet, so its log lines are once per change.
	hbTried   bool
	hbFailing bool
	hbError   string
	// wait and client are replaced by tests.
	wait   func(time.Duration) <-chan time.Time
	client *http.Client
	// kick wakes the heartbeat loop when the page changes the heartbeat.
	kick chan struct{}
}

func (a *App) monitorRunning() bool {
	a.monitor.mu.Lock()
	defer a.monitor.mu.Unlock()
	return a.monitor.running
}

// RunMonitor keeps the reports the monitoring reads fresh until ctx is
// done: the connected clients every minute and the disks and pools every 5
// minutes (sooner when a page has just read them), so GET /api/health and
// /metrics answer at once from memory, and takes one look at every source
// each minute, which publishes EventAlerts when the problems changed.
// "diskyard serve" and the demo run it.
func (a *App) RunMonitor(ctx context.Context) {
	m := &a.monitor
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return
	}
	m.running = true
	m.mu.Unlock()
	t := time.NewTicker(monitorTick)
	defer t.Stop()
	for {
		if _, at, ok := a.health.storage.peek(); !ok || a.now().Sub(at) >= monitorStorageEvery {
			_, _ = a.Storage(ctx, false) // only ctx's error; the report says what failed
		}
		_, _ = a.Clients(ctx)
		// Every share's folder and snapshots, for the alerts and /metrics.
		if _, at, ok := a.vols.cache.peek(); !ok || a.now().Sub(at) >= monitorStorageEvery {
			_, _ = a.Volumes(ctx, true)
		}
		// Folders from other servers, each minute: a server going away
		// should not wait five minutes to show.
		if list, err := a.loadRemotes(); err != nil || len(list) > 0 {
			_, _ = a.Remotes(ctx, true)
		}
		// A look at every source each minute, from the reports just read,
		// so a change in the problems reaches open pages (EventAlerts).
		_, _ = a.Health(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Health is the overall answer: every problem the alerts look at, each with
// its level, and the worst level as the status. One look is shared for 15
// seconds. In the server it reads only what the daemon holds; in a one-shot
// process (the stdio MCP server) it reads the storage and checks the backups
// first, as get_storage and get_backups do.
func (a *App) Health(ctx context.Context) (HealthView, error) {
	fresh := func(age time.Duration) bool { return age < healthMaxAge }
	v, _, err := a.monitor.snap.get(ctx, a.now, fresh, healthDeadline, a.lookHealth)
	if err != nil {
		return HealthView{}, err
	}
	out := v
	out.Problems = append([]HealthProblem{}, v.Problems...)
	out.Notes = append([]string{}, v.Notes...)
	a.monitor.mu.Lock()
	if a.monitor.hbFailing {
		out.Notes = append(out.Notes, "The heartbeat could not be sent: "+a.monitor.hbError)
	}
	a.monitor.mu.Unlock()
	return out, nil
}

// lookHealth gathers every source once and builds the answer.
func (a *App) lookHealth(ctx context.Context) HealthView {
	cached := a.monitorRunning()
	if !cached && len(a.backupList()) > 0 {
		_, _ = a.Backups(ctx) // checks once; the result is read below
	}
	g := a.gatherProblems(ctx, cached)
	now := a.now().UTC()

	// First sight: the alert state's, which survives restarts, else ours.
	var first map[string]time.Time
	if cfg, _, _ := a.alertsInForce(); cfg != nil {
		if st, err := alert.Load(a.AlertsPath()); err == nil {
			first = map[string]time.Time{}
			for k, e := range st.Problems {
				first[k] = e.FirstSeen
			}
		}
	}

	m := &a.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.since == nil {
		m.since = map[string]time.Time{}
	}
	v := HealthView{Status: HealthOK, Problems: []HealthProblem{}, Notes: []string{}, CheckedAt: now}
	have := map[string]bool{}
	add := func(p HealthProblem) {
		if have[p.Key] {
			return
		}
		have[p.Key] = true
		s, ok := m.since[p.Key]
		if !ok {
			s = now
			m.since[p.Key] = s
		}
		if f, ok := first[p.Key]; ok && f.Before(s) {
			s = f
		}
		p.Since = &s
		v.Problems = append(v.Problems, p)
	}
	for _, p := range g.problems {
		add(HealthProblem{Key: p.Key, Source: sourceOf(p.Key), Level: problemLevel(p.Key), Message: alert.CleanText(p.Text, p.Key)})
	}
	// A source that could not be read keeps the problems it had, and says
	// so as a problem of its own; one not read yet keeps them with a note.
	srcs := make([]string, 0, len(g.failed)+len(g.pending))
	for s := range g.failed {
		srcs = append(srcs, s)
	}
	for s := range g.pending {
		if g.failed[s] == "" {
			srcs = append(srcs, s)
		}
	}
	sort.Strings(srcs)
	for _, src := range srcs {
		keys := make([]string, 0, len(m.prev))
		for k := range m.prev {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if p := m.prev[k]; p.Source == src && k != unreadableKey(src) {
				add(p)
			}
		}
		if why := g.failed[src]; why != "" {
			add(HealthProblem{Key: unreadableKey(src), Source: src, Level: HealthDegraded,
				Message: alert.CleanText(fmt.Sprintf("diskyard could not read %s: %s. Problems seen there before are kept until it can.",
					sourceLabels[src], strings.TrimSuffix(why, ".")), unreadableKey(src))})
		} else {
			v.Notes = append(v.Notes, g.pending[src])
		}
	}
	sort.SliceStable(v.Problems, func(i, j int) bool {
		ri, rj := levelRank(v.Problems[i].Level), levelRank(v.Problems[j].Level)
		if ri != rj {
			return ri > rj
		}
		return v.Problems[i].Key < v.Problems[j].Key
	})
	m.prev = map[string]HealthProblem{}
	var sig strings.Builder
	for _, p := range v.Problems {
		m.prev[p.Key] = p
		if levelRank(p.Level) > levelRank(v.Status) {
			v.Status = p.Level
		}
		sig.WriteString(p.Key + "\x00" + p.Level + "\x00" + p.Message + "\x00")
	}
	if sig.String() != m.sig {
		m.sig = sig.String()
		a.Publish(EventAlerts, map[string]int{"count": len(v.Problems)})
	}
	for k := range m.since {
		if !have[k] {
			delete(m.since, k)
		}
	}
	return v
}

// healthText sums up a health answer in one line for a heartbeat: the status
// and the first problems' sentences.
func healthText(v HealthView) string {
	if len(v.Problems) == 0 {
		return v.Status
	}
	var parts []string
	for i, p := range v.Problems {
		if i == 2 {
			parts = append(parts, fmt.Sprintf("and %d more", len(v.Problems)-2))
			break
		}
		parts = append(parts, strings.TrimSuffix(p.Message, "."))
	}
	return v.Status + ": " + strings.Join(parts, "; ")
}

// RunHeartbeat pushes diskyard's overall health to the configured monitor a
// minute after start and then every interval, until ctx is done. A success
// is status ok, or degraded without fail_on_degraded (with the problems as
// its message); failed is always a failure. A push that fails is logged
// when pushing starts or stops failing, not at every interval, and shows as
// a note in GET /api/health. Only "diskyard serve" calls it.
//
// The heartbeat in force (the config's block, else the page's) is read
// before every wait. Without one the loop looks again every minute; a
// change made on the page wakes it at once (heartbeatChanged), and the
// first push of the new setting follows a minute later. It returns at once
// only where nothing may be sent (the demo).
func (a *App) RunHeartbeat(ctx context.Context) {
	if a.NoOutbound && a.Sys.Cfg.Heartbeat == nil {
		return
	}
	wait := a.monitor.wait
	if wait == nil {
		wait = time.After
	}
	kick := a.heartbeatKick()
	first := true
	for {
		cfg, _, err := a.heartbeatInForce()
		if err != nil {
			a.heartbeatOutcome("the heartbeat", err)
		}
		d := heartbeatFirst
		if cfg != nil && !first {
			d = cfg.Interval()
		}
		next := wait(d)
		select {
		case <-ctx.Done():
			return
		case <-kick:
			first = true
			continue
		case <-next:
		}
		if cfg == nil {
			continue
		}
		first = false
		a.pushHeartbeat(ctx, *cfg)
	}
}

// heartbeatKick is the channel heartbeatChanged wakes the loop with.
func (a *App) heartbeatKick() chan struct{} {
	m := &a.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.kick == nil {
		m.kick = make(chan struct{}, 1)
	}
	return m.kick
}

// heartbeatChanged forgets how the last heartbeat went and wakes the loop,
// after the page set or removed the heartbeat.
func (a *App) heartbeatChanged() {
	kick := a.heartbeatKick()
	m := &a.monitor
	m.mu.Lock()
	m.hbTried, m.hbFailing, m.hbError = false, false, ""
	m.mu.Unlock()
	select {
	case kick <- struct{}{}:
	default: // already woken
	}
}

// beat is what a heartbeat reports now: diskyard's health, as a success or
// a failure by cfg's rule.
func (a *App) beat(ctx context.Context, cfg heartbeat.Config) heartbeat.Beat {
	var beat heartbeat.Beat
	v, err := a.Health(ctx)
	switch {
	case err != nil:
		beat.Error = "diskyard could not work out its health: " + err.Error()
	case v.Status == HealthOK, v.Status == HealthDegraded && !cfg.FailOnDegraded:
		beat.OK = true
		if v.Status != HealthOK {
			beat.Message = healthText(v)
		}
	default:
		beat.Error = healthText(v)
	}
	return beat
}

// pushHeartbeat sends one heartbeat and notes how it went.
func (a *App) pushHeartbeat(ctx context.Context, cfg heartbeat.Config) {
	beat := a.beat(ctx, cfg)
	t, err := cfg.Target()
	where := cfg.Kind
	if err == nil {
		where = t.Where()
		err = t.Send(ctx, a.monitor.client, beat)
	}
	if ctx.Err() != nil {
		return // stopping; not a failure of the monitor
	}
	a.heartbeatOutcome(where, err)
}

// heartbeatOutcome notes how a push to where went: logged when pushing
// starts or stops failing, kept for GET /api/health.
func (a *App) heartbeatOutcome(where string, err error) {
	log := a.logger()
	m := &a.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		msg := a.Sys.Scrub(err.Error())
		if !m.hbFailing {
			log.Printf("heartbeat: could not push to %s: %s; this is logged again only once pushing works", where, msg)
		}
		m.hbFailing, m.hbError = true, msg
	} else {
		switch {
		case m.hbFailing:
			log.Printf("heartbeat: pushing to %s works again", where)
		case !m.hbTried:
			log.Printf("heartbeat: pushed to %s; later pushes are logged only if they fail", where)
		}
		m.hbFailing, m.hbError = false, ""
	}
	m.hbTried = true
}
