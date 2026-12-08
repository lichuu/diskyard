package app

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/backup"
	"diskyard/internal/clients"
	"diskyard/internal/job"
	"diskyard/internal/maint"
	"diskyard/internal/sched"
	"diskyard/internal/snap"
	"diskyard/internal/storage"
	"diskyard/internal/system"
)

// /metrics: the Prometheus text exposition format 0.0.4, written by hand.
// Every name starts with diskyard_; labels are names from the config, disk
// device names and serials, and fixed words, never a path or an error text,
// so the number of series stays bounded by what is configured.

// MetricsContentType is the Content-Type of the exposition.
const MetricsContentType = "text/plain; version=0.0.4; charset=utf-8"

// metricsInput is everything one exposition is written from, read before
// writing so the writer is pure (and testable against a golden file).
type metricsInput struct {
	version string
	health  HealthView
	// storage is nil when no report has been read yet.
	storage *StorageView
	// backups is nil when the backups have not been looked at.
	backups []backup.Status
	jobs    []jobMetrics
	maint   []maintMetrics
	// snaps are the shares whose folder is a dataset or subvolume.
	snaps []snapshotMetrics
	// shares counts shares by protocol; nil when the state could not be read.
	shares map[string]int
	// clients is nil when no report has been read yet.
	clients *clients.Report
}

// jobMetrics is one job and kind (backup or verify).
type jobMetrics struct {
	name, kind string
	// last is the last finished run of this kind; nil when none.
	last    *job.Record
	running bool
	next    *time.Time
}

// maintMetrics is one operation of one pool.
type maintMetrics struct {
	pool, kind, op string
	// last is the last finished run; nil when none.
	last    *maint.Record
	running bool
	next    *time.Time
}

// maintMetricsOf lists every operation of every pool in the report that
// has run or is scheduled.
func (a *App) maintMetricsOf(rep storage.Report) []maintMetrics {
	var out []maintMetrics
	for _, p := range rep.Pools {
		if !maintainable(p) {
			continue
		}
		st := a.readPool(p.Kind, p.Name)
		var hist []maint.Record
		histRead := false
		for _, op := range system.PoolOperations(p.Kind) {
			m := maintMetrics{pool: p.Name, kind: p.Kind, op: op, running: st.running == op}
			e, scheduled := a.maintEntry(p.Name, op)
			if scheduled {
				if t := sched.Next(e.Schedule, a.now().Local()); !t.IsZero() {
					m.next = &t
				}
			}
			r := st.records[op]
			if r == nil || r.Outcome == maint.OutcomeRunning {
				if !histRead {
					hist, _ = maint.ReadHistory(st.dir) // a damaged history only leaves the last run out
					histRead = true
				}
				r = nil
				for i := range hist {
					if hist[i].Operation == op {
						r = &hist[i]
						break
					}
				}
			}
			m.last = r
			if r != nil || scheduled || m.running {
				out = append(out, m)
			}
		}
	}
	return out
}

// Metrics writes the exposition from what the daemon holds: the health
// answer, the last storage and clients reports, the backup check's latest
// results and the jobs' state files. It runs no tool in the server; in a
// process without RunMonitor it reads the storage and clients as their pages
// do.
func (a *App) Metrics(ctx context.Context, version string) ([]byte, error) {
	h, err := a.Health(ctx)
	if err != nil {
		return nil, err
	}
	in := metricsInput{version: version, health: h}
	if a.monitorRunning() {
		if rep, at, ok := a.health.storage.peek(); ok {
			in.storage = &StorageView{Report: rep, CheckedAt: at}
		}
		if rep, _, ok := a.health.clients.peek(); ok {
			in.clients = &rep
		}
	} else {
		if v, err := a.Storage(ctx, false); err == nil {
			in.storage = &v
		}
		if v, err := a.Clients(ctx); err == nil {
			in.clients = &v.Report
		}
	}
	a.health.backupsMu.Lock()
	c := a.health.checker
	a.health.backupsMu.Unlock()
	if c != nil {
		in.backups = c.Current().Backups
	}
	for _, e := range a.Sys.Cfg.Backups {
		if e.Job == nil {
			continue
		}
		v := a.jobView(e)
		hist, _ := job.ReadHistory(a.jobDir(e.Name)) // a damaged history only leaves the last run out
		kinds := []string{job.KindBackup}
		if e.Job.Verify != nil {
			kinds = append(kinds, job.KindVerify)
		}
		for _, k := range kinds {
			jm := jobMetrics{name: e.Name, kind: k, running: v.Running && v.RunningKind == k, next: v.NextRun}
			rec := v.LastRun
			if k == job.KindVerify {
				rec, jm.next = v.LastVerify, v.NextVerify
			}
			if rec == nil || rec.State == job.StateRunning {
				rec = nil
				for i := range hist {
					if hist[i].Kind == k {
						rec = &hist[i]
						break
					}
				}
			}
			jm.last = rec
			in.jobs = append(in.jobs, jm)
		}
	}
	if in.storage != nil {
		in.maint = a.maintMetricsOf(in.storage.Report)
	}
	if !a.monitorRunning() {
		_, _ = a.Volumes(ctx, false) // what it could not read is left out
	}
	in.snaps = a.snapshotMetricsOf()
	if st, err := a.load(); err == nil {
		in.shares = map[string]int{"smb": 0, "nfs": 0}
		for _, sh := range st.Shares {
			if sh.SMB.Enabled {
				in.shares["smb"]++
			}
			if sh.NFS.Enabled {
				in.shares["nfs"]++
			}
		}
	}
	return writeMetrics(in), nil
}

// maintOutcomes are the outcomes of a finished maintenance run.
var maintOutcomes = []string{maint.OutcomeOK, maint.OutcomeErrors, maint.OutcomeFailed, maint.OutcomeRefused, maint.OutcomeStopped}

// sample is one line of a family: label pairs in order, and the value.
type sample struct {
	labels []string // name, value, name, value...
	value  float64
}

type metricsWriter struct{ b bytes.Buffer }

// family writes one metric family: HELP and TYPE once, then its samples.
// A family with no samples is left out.
func (w *metricsWriter) family(name, typ, help string, samples []sample) {
	if len(samples) == 0 {
		return
	}
	fmt.Fprintf(&w.b, "# HELP %s %s\n# TYPE %s %s\n", name, escapeHelp(help), name, typ)
	for _, s := range samples {
		w.b.WriteString(name)
		if len(s.labels) > 0 {
			w.b.WriteByte('{')
			for i := 0; i+1 < len(s.labels); i += 2 {
				if i > 0 {
					w.b.WriteByte(',')
				}
				fmt.Fprintf(&w.b, "%s=\"%s\"", s.labels[i], escapeLabel(s.labels[i+1]))
			}
			w.b.WriteByte('}')
		}
		w.b.WriteByte(' ')
		w.b.WriteString(formatValue(s.value))
		w.b.WriteByte('\n')
	}
}

var (
	labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

func escapeLabel(s string) string { return labelEscaper.Replace(strings.ToValidUTF8(s, "?")) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }

func formatValue(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case v == math.Trunc(v) && math.Abs(v) < 1e15:
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func unix(t time.Time) float64 { return float64(t.Unix()) }

// backupStates are the values of diskyard_backup_state's state label.
var backupStates = []string{backup.StateOK, backup.StateStale, backup.StateFailed, backup.StateNever, backup.StateUnknown}

func writeMetrics(in metricsInput) []byte {
	var w metricsWriter
	one := func(v float64, labels ...string) []sample { return []sample{{labels: labels, value: v}} }

	w.family("diskyard_up", "gauge", "Always 1: diskyard answered this scrape.", one(1))
	w.family("diskyard_build_info", "gauge", "Always 1; the version label is the running diskyard.", one(1, "version", in.version))
	w.family("diskyard_health_status", "gauge", "Overall health, as GET /api/health: 0 ok, 1 degraded, 2 failed.", one(float64(levelRank(in.health.Status))))
	var probs []sample
	for _, src := range healthSources {
		n := 0
		for _, p := range in.health.Problems {
			if p.Source == src {
				n++
			}
		}
		probs = append(probs, sample{labels: []string{"source", src}, value: float64(n)})
	}
	w.family("diskyard_problems", "gauge", "Problems open now, by source (storage, backups, jobs, maintenance, snapshots, services, files).", probs)

	// Backups, from the latest status check.
	var snapTime, snapCount, states, checked []sample
	for _, b := range in.backups {
		if b.LastSnapshot != nil {
			snapTime = append(snapTime, sample{labels: []string{"name", b.Name, "kind", b.Kind}, value: unix(b.LastSnapshot.Time)})
		}
		if b.CheckedAt != nil {
			if b.State == backup.StateOK || b.State == backup.StateStale || b.State == backup.StateNever {
				snapCount = append(snapCount, sample{labels: []string{"name", b.Name}, value: float64(b.SnapshotCount)})
			}
			checked = append(checked, sample{labels: []string{"name", b.Name}, value: unix(*b.CheckedAt)})
		}
		for _, s := range backupStates {
			states = append(states, sample{labels: []string{"name", b.Name, "state", s}, value: b2f(b.State == s)})
		}
	}
	w.family("diskyard_backup_last_snapshot_timestamp_seconds", "gauge", "When the newest snapshot of the backup was taken, Unix time.", snapTime)
	w.family("diskyard_backup_snapshots", "gauge", "Snapshots in the repository when it was last read (borg: among the newest 50).", snapCount)
	w.family("diskyard_backup_state", "gauge", "1 for the backup's current state (ok, stale, failed, never, unknown), 0 for the others.", states)
	w.family("diskyard_backup_check_timestamp_seconds", "gauge", "When diskyard last read the backup's repository, Unix time.", checked)

	// Backup jobs, from their state files.
	var lastRun, success, warning, duration, added, running, next []sample
	for _, j := range in.jobs {
		l := []string{"name", j.name, "kind", j.kind}
		running = append(running, sample{labels: l, value: b2f(j.running)})
		if j.next != nil {
			next = append(next, sample{labels: l, value: unix(*j.next)})
		}
		r := j.last
		if r == nil {
			continue
		}
		at := r.Started
		if r.Finished != nil {
			at = *r.Finished
		}
		lastRun = append(lastRun, sample{labels: l, value: unix(at)})
		success = append(success, sample{labels: l, value: b2f(r.State == job.StateOK)})
		warning = append(warning, sample{labels: l, value: b2f(r.State == job.StateWarning)})
		duration = append(duration, sample{labels: l, value: float64(r.DurationSeconds)})
		if j.kind == job.KindBackup && r.Summary != nil {
			added = append(added, sample{labels: []string{"name", j.name}, value: float64(r.Summary.DataAdded)})
		}
	}
	w.family("diskyard_job_last_run_timestamp_seconds", "gauge", "When the last finished run of the job ended (its start, if it was interrupted), Unix time.", lastRun)
	w.family("diskyard_job_last_run_success", "gauge", "1 if the last finished run ended ok; 0 if it failed or ended with a warning.", success)
	w.family("diskyard_job_last_run_warning", "gauge", "1 if the last finished run saved a snapshot but missed some files.", warning)
	w.family("diskyard_job_last_run_duration_seconds", "gauge", "How long the last finished run took.", duration)
	w.family("diskyard_job_last_run_added_bytes", "gauge", "Bytes of new data the last finished backup run added, before compression.", added)
	w.family("diskyard_job_running", "gauge", "1 while a run of this kind is under way.", running)
	w.family("diskyard_job_next_run_timestamp_seconds", "gauge", "When the next scheduled run of this kind is due, Unix time.", next)

	// Pool maintenance, from its state files.
	var mLast, mSuccess, mOutcome, mDuration, mRunning, mNext []sample
	for _, m := range in.maint {
		l := []string{"pool", m.pool, "kind", m.kind, "operation", m.op}
		mRunning = append(mRunning, sample{labels: l, value: b2f(m.running)})
		if m.next != nil {
			mNext = append(mNext, sample{labels: l, value: unix(*m.next)})
		}
		r := m.last
		if r == nil {
			continue
		}
		at := r.Started
		if r.Finished != nil {
			at = *r.Finished
		}
		mLast = append(mLast, sample{labels: l, value: unix(at)})
		mSuccess = append(mSuccess, sample{labels: l, value: b2f(r.Outcome == maint.OutcomeOK)})
		for _, o := range maintOutcomes {
			mOutcome = append(mOutcome, sample{labels: append(append([]string{}, l...), "outcome", o), value: b2f(r.Outcome == o)})
		}
		mDuration = append(mDuration, sample{labels: l, value: float64(r.DurationSeconds)})
	}
	w.family("diskyard_maintenance_last_run_timestamp_seconds", "gauge", "When the last finished scrub, check or sync of the pool ended, Unix time.", mLast)
	w.family("diskyard_maintenance_last_run_success", "gauge", "1 if the last finished run ended ok; 0 if it found errors, failed, was refused or was stopped.", mSuccess)
	w.family("diskyard_maintenance_last_run_outcome", "gauge", "1 for the last finished run's outcome (ok, errors, failed, refused, stopped), 0 for the others.", mOutcome)
	w.family("diskyard_maintenance_last_run_duration_seconds", "gauge", "How long the last finished run took.", mDuration)
	w.family("diskyard_maintenance_running", "gauge", "1 while diskyard runs this operation on the pool.", mRunning)
	w.family("diskyard_maintenance_next_run_timestamp_seconds", "gauge", "When the next scheduled run of this operation is due, Unix time.", mNext)

	// Share folders that are datasets or subvolumes, from the last look.
	var sUsed, sLimit, sCount, sNewest, sLast, sSuccess, sRunning []sample
	for _, m := range in.snaps {
		l := []string{"share", m.share}
		if m.used != nil {
			sUsed = append(sUsed, sample{labels: l, value: float64(*m.used)})
		}
		if m.limit != nil {
			sLimit = append(sLimit, sample{labels: l, value: float64(*m.limit)})
		}
		if m.snapshotOK {
			sCount = append(sCount, sample{labels: l, value: float64(m.count)})
		}
		if m.newest != nil {
			sNewest = append(sNewest, sample{labels: l, value: unix(*m.newest)})
		}
		if m.scheduled {
			sRunning = append(sRunning, sample{labels: l, value: b2f(m.running)})
		}
		if r := m.lastRun; r != nil && r.Finished != nil {
			sLast = append(sLast, sample{labels: l, value: unix(*r.Finished)})
			sSuccess = append(sSuccess, sample{labels: l, value: b2f(r.Outcome == snap.OutcomeOK)})
		}
	}
	w.family("diskyard_share_used_bytes", "gauge", "Space the share's own data takes (ZFS referenced, Btrfs quota group referenced).", sUsed)
	w.family("diskyard_share_limit_bytes", "gauge", "The share's limit (ZFS refquota, Btrfs quota group limit); absent when it has none.", sLimit)
	w.family("diskyard_snapshots", "gauge", "Snapshots of the share's dataset or subvolume, anyone's.", sCount)
	w.family("diskyard_snapshot_newest_timestamp_seconds", "gauge", "When the share's newest snapshot was taken, Unix time.", sNewest)
	w.family("diskyard_snapshot_last_run_timestamp_seconds", "gauge", "When the share's last scheduled snapshot run ended, Unix time.", sLast)
	w.family("diskyard_snapshot_last_run_success", "gauge", "1 if the last scheduled snapshot run ended ok; 0 if it failed or pruning was refused.", sSuccess)
	w.family("diskyard_snapshot_running", "gauge", "1 while a scheduled snapshot run for the share is going on.", sRunning)

	// Storage, from the last report.
	var poolHealthy, poolSize, poolUsed, poolScrub, diskHealthy, diskTemp, diskHours []sample
	if in.storage != nil {
		for _, p := range in.storage.Report.Pools {
			l := []string{"name", p.Name, "kind", p.Kind}
			switch p.State {
			case "healthy":
				poolHealthy = append(poolHealthy, sample{labels: l, value: 1})
			case "degraded", "failed":
				poolHealthy = append(poolHealthy, sample{labels: l, value: 0})
			}
			if p.SizeBytes != nil {
				poolSize = append(poolSize, sample{labels: l, value: float64(*p.SizeBytes)})
			}
			if p.UsedBytes != nil {
				poolUsed = append(poolUsed, sample{labels: l, value: float64(*p.UsedBytes)})
			}
			if c := p.LastCheck; c != nil && c.FinishedAt != nil && (c.Kind == "scrub" || c.Kind == "check" || c.Kind == "sync") {
				if t, err := time.Parse(time.RFC3339, *c.FinishedAt); err == nil {
					poolScrub = append(poolScrub, sample{labels: l, value: unix(t)})
				}
			}
		}
		for _, d := range in.storage.Disks {
			h := d.Health
			if h == nil {
				continue
			}
			l := []string{"device", d.Name, "serial", d.Serial}
			switch h.Status {
			case "ok":
				diskHealthy = append(diskHealthy, sample{labels: l, value: 1})
			case "failing":
				diskHealthy = append(diskHealthy, sample{labels: l, value: 0})
			}
			if h.TemperatureC != nil {
				diskTemp = append(diskTemp, sample{labels: l, value: float64(*h.TemperatureC)})
			}
			if h.PowerOnHours != nil {
				diskHours = append(diskHours, sample{labels: l, value: float64(*h.PowerOnHours)})
			}
		}
	}
	w.family("diskyard_pool_healthy", "gauge", "1 if the pool or array is healthy, 0 if degraded or failed; absent when unknown.", poolHealthy)
	w.family("diskyard_pool_size_bytes", "gauge", "Size of the pool or array.", poolSize)
	w.family("diskyard_pool_used_bytes", "gauge", "Space used in the pool or array.", poolUsed)
	w.family("diskyard_pool_last_scrub_timestamp_seconds", "gauge", "When the last scrub, check or sync of the pool finished, Unix time.", poolScrub)
	w.family("diskyard_disk_healthy", "gauge", "1 if SMART says the disk is ok, 0 if failing; absent when unknown, asleep or without SMART.", diskHealthy)
	w.family("diskyard_disk_temperature_celsius", "gauge", "Disk temperature from SMART.", diskTemp)
	w.family("diskyard_disk_power_on_hours", "gauge", "Disk power-on hours from SMART.", diskHours)

	// Shares and connected clients.
	var shares, conns []sample
	if in.shares != nil {
		for _, p := range []string{"smb", "nfs"} {
			shares = append(shares, sample{labels: []string{"protocol", p}, value: float64(in.shares[p])})
		}
	}
	if c := in.clients; c != nil {
		for _, src := range c.Sources {
			if !src.Available || src.Error != "" {
				continue
			}
			n := len(c.SMB)
			if src.Name == "nfs" {
				n = len(c.NFS)
			}
			conns = append(conns, sample{labels: []string{"protocol", src.Name}, value: float64(n)})
		}
	}
	w.family("diskyard_shares", "gauge", "Shares offered over each protocol.", shares)
	w.family("diskyard_clients", "gauge", "Clients connected now over each protocol (SMB sessions, NFS clients).", conns)
	return w.b.Bytes()
}
