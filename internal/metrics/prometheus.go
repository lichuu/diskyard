package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
)

// GET /metrics: the Prometheus text exposition format 0.0.4, written by hand.
// Every name starts with diskyard_. The families V1 had keep V1's names, label
// names and meaning, so rules and dashboards written for V1 still match; a
// V1 family V2 has no data for is left out rather than faked. Labels are
// names from the config, pool and disk names and fixed words, never a path or
// an error text, so the number of series stays bounded.

// Attach gives the collector the running version (diskyard_build_info) and
// the job engine (diskyard_job_running). Either may be empty.
func (c *Collector) Attach(version string, eng *jobs.Engine) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.version, c.jobs = version, eng
	c.mu.Unlock()
}

// sample is one line of a family: label pairs in order, and the value as
// written.
type sample struct {
	labels []string // name, value, name, value...
	value  string
}

type expo struct{ b strings.Builder }

// family writes one gauge family: HELP and TYPE once, then its samples,
// sorted by labels so the output does not depend on input or map order. A
// family with no samples is left out.
func (w *expo) family(name, help string, samples []sample) {
	if len(samples) == 0 {
		return
	}
	sort.SliceStable(samples, func(i, j int) bool { return labelKey(samples[i].labels) < labelKey(samples[j].labels) })
	fmt.Fprintf(&w.b, "# HELP %s %s\n# TYPE %s gauge\n", name, helpEscaper.Replace(help), name)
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
		w.b.WriteString(s.value)
		w.b.WriteByte('\n')
	}
}

func labelKey(l []string) string { return strings.Join(l, "\x00") }

var (
	labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

func escapeLabel(s string) string { return labelEscaper.Replace(strings.ToValidUTF8(s, "?")) }

// num writes a value as V1 did: integers without a fraction.
func num(v float64) string {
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

func b2s(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func one(v string, labels ...string) []sample { return []sample{{labels: labels, value: v}} }

// sampledHelp describes the host samples the collector keeps.
var sampledHelp = map[string]string{
	"cpu_pct":          "CPU busy, percent, from the last sample.",
	"mem_pct":          "Memory in use, percent, from the last sample.",
	"disk_mbps":        "Disk throughput of the physical disks, MB/s, from the last sample.",
	"net_mbps":         "Network throughput of the physical interfaces, MB/s, from the last sample.",
	"storage_used_pct": "Space used across all pools, percent, from the last sample.",
}

// alertSources are the sources of V2's alerts; diskyard_problems has a
// series for each even when nothing is wrong.
var alertSources = []string{"jobs", "remotes", "services", "storage"}

// RenderPrometheus renders GET /metrics.
func (c *Collector) RenderPrometheus(ctx context.Context) string {
	var w expo
	c.mu.Lock()
	version, eng := c.version, c.jobs
	snap := make(map[string]float64, len(c.lastSnap))
	for k, v := range c.lastSnap {
		snap[k] = v
	}
	c.mu.Unlock()

	w.family("diskyard_up", "Diskyard server availability.", one("1"))
	if version == "" {
		version = "unknown"
	}
	w.family("diskyard_build_info", "Always 1; the version label is the running diskyard.", one("1", "version", version))

	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		w.family("diskyard_"+k, sampledHelp[k], one(fmt.Sprintf("%.2f", snap[k])))
	}

	shareNames := map[string]string{}
	if shares, err := c.store.ListShares(ctx); err == nil {
		w.family("diskyard_shares_total", "Shares diskyard manages.", one(strconv.Itoa(len(shares))))
		var smb, nfs int
		for _, sh := range shares {
			shareNames[strings.ToLower(sh.Name)] = sh.Name
			if sh.SMB.Enabled {
				smb++
			}
			if sh.NFS.Enabled {
				nfs++
			}
		}
		w.family("diskyard_shares", "Shares offered over each protocol.", []sample{
			{labels: []string{"protocol", "smb"}, value: strconv.Itoa(smb)},
			{labels: []string{"protocol", "nfs"}, value: strconv.Itoa(nfs)},
		})
	}
	if alerts, err := c.store.ListAlerts(ctx, false); err == nil {
		w.family("diskyard_alerts_active", "Active alerts.", one(strconv.Itoa(len(alerts))))
		status := 0
		bySource := map[string]int{}
		for _, s := range alertSources {
			bySource[s] = 0
		}
		for _, a := range alerts {
			bySource[a.Source]++
			if a.Level == "critical" {
				status = 2
			} else if status == 0 {
				status = 1
			}
		}
		w.family("diskyard_health_status", "Overall health, as GET /api/health: 0 ok, 1 degraded, 2 failed.", one(strconv.Itoa(status)))
		var probs []sample
		for s, n := range bySource {
			probs = append(probs, sample{labels: []string{"source", s}, value: strconv.Itoa(n)})
		}
		w.family("diskyard_problems", "Problems open now, by source (storage, jobs, services, remotes).", probs)
	}
	c.writeJobs(ctx, &w, eng, shareNames)

	if c.host == nil {
		return w.b.String()
	}
	if stor, err := c.host.InspectStorage(ctx); err == nil {
		writeStorage(&w, stor)
	}
	if list, err := c.host.ListClients(ctx); err == nil {
		writeClients(&w, list)
	}
	return w.b.String()
}

// lastRun is a job's last finished run: the newest one that is not still
// open.
func (c *Collector) lastRun(ctx context.Context, j domain.Job) *domain.JobRun {
	if j.LastRun == nil || j.LastRun.Status != "running" {
		return j.LastRun
	}
	runs, err := c.store.ListJobRuns(ctx, j.ID, jobs.RunsKeptPerJob)
	if err != nil {
		return nil
	}
	for i := range runs {
		if runs[i].Kind == j.Kind && runs[i].Status != "running" {
			return &runs[i]
		}
	}
	return nil
}

// runEnd is when a run ended; its start when the end was never written.
func runEnd(r *domain.JobRun) (time.Time, bool) {
	for _, s := range []string{r.FinishedAt, r.StartedAt} {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil && s != "" {
			return t, true
		}
	}
	return time.Time{}, false
}

// jobState is what /metrics says about one job, or about the jobs that share
// one pool operation or one share.
type jobState struct {
	labels  []string
	last    *domain.JobRun
	lastEnd time.Time
	running bool
	next    *time.Time
}

// merge folds another job doing the same thing into s: the newest finished
// run, running if either runs, the earliest next run.
func (s *jobState) merge(o jobState) {
	if o.last != nil && (s.last == nil || o.lastEnd.After(s.lastEnd)) {
		s.last, s.lastEnd = o.last, o.lastEnd
	}
	s.running = s.running || o.running
	if o.next != nil && (s.next == nil || o.next.Before(*s.next)) {
		s.next = o.next
	}
}

// maintOperation names what a maintenance job does to which pool in V1's
// words: scrub, check (mdadm) or sync (SnapRAID).
func maintOperation(j domain.Job) (pool, kind, op string, ok bool) {
	switch j.Kind {
	case "maint.snapraid.sync":
		return "snapraid", "snapraid", "sync", true
	case "maint.scrub":
		var s struct{ Kind, Pool string }
		if json.Unmarshal(j.Spec, &s) != nil || s.Pool == "" {
			return "", "", "", false
		}
		op = "scrub"
		if s.Kind == "mdadm" {
			op = "check"
		}
		return s.Pool, s.Kind, op, true
	}
	return "", "", "", false
}

func (c *Collector) writeJobs(ctx context.Context, w *expo, eng *jobs.Engine, shareNames map[string]string) {
	list, err := c.store.ListJobs(ctx)
	if err != nil {
		return
	}
	now := time.Now()
	var all []jobState
	maint := map[string]*jobState{}
	snaps := map[string]*jobState{}
	var maintOrder, snapOrder []string
	for _, j := range list {
		st := jobState{labels: []string{"name", j.Name, "kind", j.Kind}}
		// The CLI can own a run outside the web server's engine.
		st.running = j.LastRun != nil && j.LastRun.Status == "running" || eng != nil && eng.IsRunning(j.ID)
		if j.Enabled && j.Schedule != "" {
			if next, err := jobs.NextRuns(j.Schedule, now, 1); err == nil && len(next) == 1 {
				st.next = &next[0]
			}
		}
		if r := c.lastRun(ctx, j); r != nil {
			if end, ok := runEnd(r); ok {
				st.last, st.lastEnd = r, end
			}
		}
		all = append(all, st)

		if pool, kind, op, ok := maintOperation(j); ok {
			m := st
			m.labels = []string{"pool", pool, "kind", kind, "operation", op}
			key := labelKey(m.labels)
			if cur, seen := maint[key]; seen {
				cur.merge(m)
			} else {
				maint[key] = &m
				maintOrder = append(maintOrder, key)
			}
		}
		if j.Kind == "snap.create" {
			var s struct {
				ShareName string `json:"shareName"`
			}
			if json.Unmarshal(j.Spec, &s) == nil && s.ShareName != "" {
				// Share lookups ignore case. All jobs for the same share
				// must publish one series under its configured spelling.
				if name, ok := shareNames[strings.ToLower(s.ShareName)]; ok {
					s.ShareName = name
				}
				m := st
				m.labels = []string{"share", s.ShareName}
				if cur, seen := snaps[s.ShareName]; seen {
					cur.merge(m)
				} else {
					snaps[s.ShareName] = &m
					snapOrder = append(snapOrder, s.ShareName)
				}
			}
		}
	}

	var lastRun, success, duration, running, next []sample
	for _, s := range all {
		running = append(running, sample{labels: s.labels, value: b2s(s.running)})
		if s.next != nil {
			next = append(next, sample{labels: s.labels, value: num(float64(s.next.Unix()))})
		}
		if s.last == nil {
			continue
		}
		lastRun = append(lastRun, sample{labels: s.labels, value: num(float64(s.lastEnd.Unix()))})
		success = append(success, sample{labels: s.labels, value: b2s(s.last.Status == "ok")})
		duration = append(duration, sample{labels: s.labels, value: num(float64(s.last.DurationMs) / 1000)})
	}
	w.family("diskyard_job_last_run_timestamp_seconds", "When the last finished run of the job ended (its start, if it was interrupted), Unix time.", lastRun)
	w.family("diskyard_job_last_run_success", "1 if the last finished run ended ok; 0 if it failed or was canceled.", success)
	w.family("diskyard_job_last_run_duration_seconds", "How long the last finished run took.", duration)
	w.family("diskyard_job_running", "1 while a run of the job is under way.", running)
	w.family("diskyard_job_next_run_timestamp_seconds", "When the next scheduled run of the job is due, Unix time; absent when it is paused or has no schedule.", next)

	// Pool maintenance: the maint.* jobs, one series per pool and operation.
	var mLast, mDuration, mRunning, mNext []sample
	for _, key := range maintOrder {
		m := maint[key]
		mRunning = append(mRunning, sample{labels: m.labels, value: b2s(m.running)})
		if m.next != nil {
			mNext = append(mNext, sample{labels: m.labels, value: num(float64(m.next.Unix()))})
		}
		if m.last != nil {
			mLast = append(mLast, sample{labels: m.labels, value: num(float64(m.lastEnd.Unix()))})
			mDuration = append(mDuration, sample{labels: m.labels, value: num(float64(m.last.DurationMs) / 1000)})
		}
	}
	w.family("diskyard_maintenance_last_run_timestamp_seconds", "When diskyard's last finished scrub, check or sync of the pool ended, Unix time.", mLast)
	w.family("diskyard_maintenance_last_run_duration_seconds", "How long the last finished run took.", mDuration)
	w.family("diskyard_maintenance_running", "1 while diskyard runs this operation on the pool.", mRunning)
	w.family("diskyard_maintenance_next_run_timestamp_seconds", "When the next scheduled run of this operation is due, Unix time.", mNext)

	// Snapshot jobs, one series per share.
	var sLast, sSuccess, sRunning []sample
	for _, share := range snapOrder {
		m := snaps[share]
		sRunning = append(sRunning, sample{labels: m.labels, value: b2s(m.running)})
		if m.last != nil {
			sLast = append(sLast, sample{labels: m.labels, value: num(float64(m.lastEnd.Unix()))})
			sSuccess = append(sSuccess, sample{labels: m.labels, value: b2s(m.last.Status == "ok")})
		}
	}
	w.family("diskyard_snapshot_last_run_timestamp_seconds", "When the share's last snapshot job run ended, Unix time.", sLast)
	w.family("diskyard_snapshot_last_run_success", "1 if the share's last snapshot job run ended ok; 0 if it failed or was canceled.", sSuccess)
	w.family("diskyard_snapshot_running", "1 while a snapshot job for the share is running.", sRunning)
}

func writeStorage(w *expo, stor domain.StorageReport) {
	w.family("diskyard_disks_total", "Disks the host has.", one(strconv.Itoa(len(stor.Disks))))
	w.family("diskyard_pools_total", "Pools and arrays the host has.", one(strconv.Itoa(len(stor.Pools))))
	// Btrfs labels need not be unique. When two pools would have the same
	// exported labels, keep the total but omit their ambiguous gauges.
	poolKey := func(p domain.Pool) [2]string {
		return [2]string{p.Kind, strings.ToValidUTF8(p.Name, "?")}
	}
	counts := make(map[[2]string]int, len(stor.Pools))
	for _, p := range stor.Pools {
		counts[poolKey(p)]++
	}
	var healthy, used, size, pct, scrub []sample
	for _, p := range stor.Pools {
		if counts[poolKey(p)] > 1 {
			continue
		}
		// V2's kind and pool, and V1's name for the same pool.
		l := []string{"kind", p.Kind, "pool", p.Name, "name", p.Name}
		switch p.State {
		case "":
		case "online", "scrubbing":
			healthy = append(healthy, sample{labels: l, value: "1"})
		default:
			healthy = append(healthy, sample{labels: l, value: "0"})
		}
		used = append(used, sample{labels: l, value: strconv.FormatInt(p.UsedBytes, 10)})
		size = append(size, sample{labels: l, value: strconv.FormatInt(p.SizeBytes, 10)})
		if p.SizeBytes > 0 {
			pct = append(pct, sample{labels: []string{"kind", p.Kind, "pool", p.Name}, value: fmt.Sprintf("%.2f", clampPct(100.0*float64(p.UsedBytes)/float64(p.SizeBytes)))})
		}
		if t, ok := domain.ScrubFinished(strings.TrimSpace(p.LastScrub)); ok {
			scrub = append(scrub, sample{labels: l, value: num(float64(t.Unix()))})
		}
	}
	w.family("diskyard_pool_healthy", "1 if the pool or array is healthy (online or scrubbing), 0 if degraded, faulted or unavailable; absent when unknown.", healthy)
	w.family("diskyard_pool_used_bytes", "Space used in the pool or array.", used)
	w.family("diskyard_pool_size_bytes", "Size of the pool or array.", size)
	w.family("diskyard_pool_used_pct", "Space used in the pool or array, percent.", pct)
	w.family("diskyard_pool_last_scrub_timestamp_seconds", "When the last scrub of the pool finished, Unix time; absent when the pool does not say.", scrub)

	var dHealthy, dTemp, dMax, dHours, dUnc, dUncAck, dLink []sample
	for _, d := range stor.Disks {
		// V2's disk, and V1's device and serial for the same disk.
		l := []string{"disk", d.Name, "device", d.Name, "serial", d.Serial}
		switch d.Health {
		case "ok", "warning": // warning: SMART passes, with early signs
			dHealthy = append(dHealthy, sample{labels: l, value: "1"})
		case "failing":
			dHealthy = append(dHealthy, sample{labels: l, value: "0"})
		}
		if d.TempC != nil {
			dTemp = append(dTemp, sample{labels: l, value: strconv.Itoa(*d.TempC)})
		}
		if d.MaxTempC != nil {
			dMax = append(dMax, sample{labels: l, value: strconv.Itoa(*d.MaxTempC)})
		}
		if d.UncorrectableErrors != nil {
			dUnc = append(dUnc, sample{labels: l, value: strconv.FormatInt(*d.UncorrectableErrors, 10)})
		}
		if d.UncorrectableErrorsAcknowledged != nil {
			dUncAck = append(dUncAck, sample{labels: l, value: strconv.FormatInt(*d.UncorrectableErrorsAcknowledged, 10)})
		}
		if d.LinkErrors != nil {
			dLink = append(dLink, sample{labels: l, value: strconv.FormatInt(*d.LinkErrors, 10)})
		}
		if d.PowerHours != nil {
			dHours = append(dHours, sample{labels: l, value: strconv.Itoa(*d.PowerHours)})
		}
	}
	w.family("diskyard_disk_healthy", "1 if SMART says the disk is ok, 0 if failing; absent when unknown, asleep or without SMART.", dHealthy)
	w.family("diskyard_disk_temperature_celsius", "Disk temperature from SMART.", dTemp)
	w.family("diskyard_disk_temperature_max_celsius", "Highest temperature in the disk's lifetime from SMART.", dMax)
	w.family("diskyard_disk_uncorrectable_errors", "Uncorrectable errors in the disk's lifetime from SMART.", dUnc)
	w.family("diskyard_disk_uncorrectable_errors_acknowledged", "Uncorrectable error count a user acknowledged for the disk; above it the disk is a warning. Absent when none was.", dUncAck)
	w.family("diskyard_disk_link_errors", "Interface CRC errors in the disk's lifetime from SMART.", dLink)
	w.family("diskyard_disk_power_on_hours", "Disk power-on hours from SMART.", dHours)
}

// writeClients counts the clients connected now: SMB clients (address and
// user) and NFS clients. A protocol whose clients could not be listed is
// left out.
func writeClients(w *expo, list []domain.ConnectedClient) {
	failed := map[string]bool{}
	smb := map[[2]string]bool{}
	nfs := 0
	for _, cl := range list {
		if cl.Error != "" {
			failed[cl.Protocol] = true
			continue
		}
		switch cl.Protocol {
		case "smb":
			smb[[2]string{cl.Address, cl.Username}] = true
		case "nfs":
			// nfsd lists one record per client, even behind a shared address.
			nfs++
		}
	}
	var conns []sample
	if !failed["smb"] {
		conns = append(conns, sample{labels: []string{"protocol", "smb"}, value: strconv.Itoa(len(smb))})
	}
	if !failed["nfs"] {
		conns = append(conns, sample{labels: []string{"protocol", "nfs"}, value: strconv.Itoa(nfs)})
	}
	w.family("diskyard_clients", "Clients connected now over each protocol (SMB: distinct address and user; NFS: clients).", conns)
}
