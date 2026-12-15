package alerts

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"diskyard/internal/domain"
	"diskyard/internal/store"

	"github.com/robfig/cron/v3"
)

// problem is one thing that needs attention, as a source sees it now.
type problem struct {
	Key, Source, Level, Message string
}

// gathered is everything the sources reported in one evaluation.
type gathered struct {
	problems []problem
	// failed names the sources that could not be read: their earlier
	// problems are held, never resolved, until they can be read again.
	failed map[string]bool
	// heldPrefixes holds problems whose keys start with one of these (a disk
	// whose health could not be read this time).
	heldPrefixes []string
}

func (g gathered) held(s store.AlertState) bool {
	if g.failed[s.Source] {
		return true
	}
	for _, p := range g.heldPrefixes {
		if strings.HasPrefix(s.Key, p) {
			return true
		}
	}
	return false
}

func (g *gathered) add(key, source, level, msg string) {
	g.problems = append(g.problems, problem{Key: key, Source: source, Level: level, Message: cleanText(msg, key)})
}

const (
	maxQueuedPerRoute = 200
	// diskErrorsShown is how long after the last new error a growing error
	// counter stays an alert.
	diskErrorsShown = 7 * 24 * time.Hour
)

// gather asks every source for its problems now.
func (e *Engine) gather(ctx context.Context, now time.Time) gathered {
	g := gathered{failed: map[string]bool{}}
	e.storageProblems(ctx, now, &g)
	e.placementProblems(ctx, &g)
	e.jobProblems(ctx, now, &g)
	e.serviceProblems(ctx, &g)
	return g
}

func (e *Engine) storageProblems(ctx context.Context, now time.Time, g *gathered) {
	rep, err := e.host.InspectStorage(ctx)
	if err != nil {
		g.failed["storage"] = true
		g.add("storage:inspection-failed", "storage", "warning",
			fmt.Sprintf("Storage health is currently unknown: inspection failed (%v)", err))
		return
	}
	limits := domain.DefaultAlertLimits()
	if s, err := e.store.GetAlertSettings(ctx); err == nil && s.Limits != nil {
		limits = *s.Limits
	}
	for _, d := range rep.Disks {
		prefix := "disk:" + d.Name + ":"
		switch d.Health {
		case "failing":
			if note := strings.TrimSuffix(strings.TrimSpace(d.HealthNote), "."); note != "" {
				g.add(prefix+"failing", "storage", "critical", fmt.Sprintf("Disk %s failed its SMART health check: %s. Replace it.", diskLabel(d), note))
			} else {
				g.add(prefix+"failing", "storage", "critical", fmt.Sprintf("Disk %s failed its SMART health check. Replace it.", diskLabel(d)))
			}
		case "warning":
			// Uncorrectable errors alone are no alert: the count never goes
			// down, so the alert would never clear. diskErrorProblems reports
			// it when it grows.
			if len(domain.EarlyWarnings(d)) == 0 {
				break
			}
			if note := strings.TrimSuffix(strings.TrimSpace(d.HealthNote), "."); note != "" {
				g.add(prefix+"warning", "storage", "warning", fmt.Sprintf("Disk %s shows early signs of failure in SMART: %s. Plan to replace it.", diskLabel(d), note))
			} else {
				g.add(prefix+"warning", "storage", "warning", fmt.Sprintf("Disk %s shows early signs of failure in SMART (reallocated or pending sectors, media errors or wear). Plan to replace it.", diskLabel(d)))
			}
		case "ok":
		default:
			// Asleep, or SMART could not be read: what was known stays.
			g.heldPrefixes = append(g.heldPrefixes, prefix)
		}
		if d.TempC != nil {
			warn, critical := limits.SSDWarnC, limits.SSDCriticalC
			if d.Rotational {
				warn, critical = limits.HDDWarnC, limits.HDDCriticalC
			}
			if level := domain.LimitLevel(float64(*d.TempC), warn, critical); level != "" {
				g.add(prefix+"temp", "storage", level, fmt.Sprintf("Disk %s temperature is %d°C", diskLabel(d), *d.TempC))
			}
		}
		// The counters are followed while the alert is off too, so turning it
		// on does not report old errors as new.
		e.diskErrorProblems(ctx, now, d, limits.DiskErrors, g)
	}
	// A pool already said to be filling, or short of Btrfs metadata, is held
	// to a looser limit, so a reading that wavers around the limit does not
	// raise and clear the alert by turns.
	raised := map[string]bool{}
	if states, err := e.store.ListAlertStates(ctx); err == nil {
		for _, s := range states {
			raised[s.Key] = s.Raised
		}
	}
	for _, p := range rep.Pools {
		poolProblems(p, now, limits, raised, g)
		if p.Kind == "snapraid" {
			snapRAIDState(p, rep.Problems, g)
		}
	}
}

// diskErrorProblems warns when a disk's lifetime error counters grew. The count
// alone is no alert: it never goes down, and errors from a cable replaced long
// ago would be reported for ever.
func (e *Engine) diskErrorProblems(ctx context.Context, now time.Time, d domain.Disk, alert bool, g *gathered) {
	if d.Serial == "" || d.Health == "asleep" || d.Health == "unknown" {
		return
	}
	prefix := "disk:" + d.Name + ":"
	for _, c := range []struct {
		key, what, advice string
		value             *int64
	}{
		{store.CounterUncorrectableErrors, "uncorrectable errors", "Plan to replace it.", d.UncorrectableErrors},
		{"media-errors", "media errors", "Plan to replace it.", d.MediaErrors},
		{"link-errors", "link (CRC) errors", "Check its cable and connector.", d.LinkErrors},
	} {
		if c.value == nil {
			continue
		}
		got, err := e.store.TrackDiskCounter(ctx, d.Serial, c.key, *c.value, now, diskErrorsShown)
		if err != nil {
			g.heldPrefixes = append(g.heldPrefixes, prefix+c.key)
			continue
		}
		if alert && got.Grew {
			g.add(prefix+c.key, "storage", "warning", fmt.Sprintf("Disk %s logged new %s: %d, up from %d. %s", diskLabel(d), c.what, got.Value, got.Previous, c.advice))
		}
	}
}

// snapRAIDState raises what is wrong with a SnapRAID array. A missing disk or
// errors in the data are critical. An array with every disk in place that only
// needs a sync, or could not be checked, is a warning.
func snapRAIDState(p domain.Pool, problems []string, g *gathered) {
	if p.State == "online" || p.State == "scrubbing" {
		return
	}
	key := "pool:" + p.Kind + ":" + p.Name + ":state"
	var gone []string
	for _, m := range p.Members {
		if m.State != "online" {
			gone = append(gone, m.Name)
		}
	}
	if len(gone) > 0 {
		g.add(key, "storage", "critical", "SnapRAID is missing "+strings.Join(gone, ", "))
		return
	}
	if p.State == "degraded" {
		for _, text := range problems {
			if text == domain.SnapRAIDOutOfDate || strings.HasPrefix(text, domain.SnapRAIDUnchecked) {
				g.add(key, "storage", "warning", text)
				return
			}
		}
	}
	if p.State == "faulted" {
		g.add(key, "storage", "critical", "SnapRAID found errors in the array")
		return
	}
	g.add(key, "storage", "critical", "SnapRAID reports a problem with the array")
}

func diskLabel(d domain.Disk) string {
	switch {
	case d.Model != "" && d.Serial != "":
		return fmt.Sprintf("%s (%s, serial %s)", d.Name, d.Model, d.Serial)
	case d.Model != "":
		return d.Name + " (" + d.Model + ")"
	case d.Serial != "":
		return d.Name + " (serial " + d.Serial + ")"
	default:
		return d.Name
	}
}

var scrubErrorsRe = regexp.MustCompile(`(?i)with (\d+) errors?`)

// fillingHold is how much further off than the limit the time to full of a
// pool already said to be filling may be before that is cleared.
const fillingHold = 1.5

// poolProblems raises what is wrong with a pool. raised says which alerts
// are raised now.
func poolProblems(p domain.Pool, now time.Time, limits domain.AlertLimits, raised map[string]bool, g *gathered) {
	prefix := "pool:" + p.Kind + ":" + p.Name + ":"
	label := fmt.Sprintf("Pool %s (%s)", poolName(p), p.Kind)
	if p.Kind == "snapraid" {
		label = "SnapRAID parity"
	}
	if p.State != "online" && p.State != "scrubbing" && p.Kind != "snapraid" {
		g.add(prefix+"state", "storage", "critical", fmt.Sprintf("%s is %s", label, p.State))
	}

	var withErrors []string
	for _, m := range p.Members {
		if n := m.ReadErr + m.WriteErr + m.CksumErr; n > 0 {
			withErrors = append(withErrors, fmt.Sprintf("%s (%d read, %d write, %d checksum)", m.Name, m.ReadErr, m.WriteErr, m.CksumErr))
		}
	}
	if len(withErrors) > 0 {
		g.add(prefix+"device-errors", "storage", "warning", fmt.Sprintf("%s has I/O or checksum errors on %s. Check cables and SMART data.", label, strings.Join(withErrors, ", ")))
	}

	scrub := strings.TrimSpace(p.LastScrub)
	lower := strings.ToLower(scrub)
	switch {
	case p.State == "scrubbing" || strings.Contains(lower, "in progress"):
	case scrub == "":
		// Only ZFS reports "none requested"; other kinds may not report a
		// scrub at all, which is not the same as never having had one.
		if p.Kind == "zfs" && p.CanScrub {
			g.add(prefix+"scrub-never", "storage", "warning", label+" has never been scrubbed. Start a scrub.")
		}
	case strings.Contains(lower, "cancel"):
		g.add(prefix+"scrub-canceled", "storage", "warning", "The last scrub of "+label+" was canceled. Start a new one.")
	default:
		if m := scrubErrorsRe.FindStringSubmatch(scrub); m != nil {
			if n, _ := strconv.Atoi(m[1]); n > 0 {
				g.add(prefix+"scrub-errors", "storage", "warning", fmt.Sprintf("The last scrub of %s found %d errors.", label, n))
			}
		}
		if finished, ok := domain.ScrubFinished(scrub); ok && limits.ScrubDays > 0 && now.Sub(finished) > time.Duration(limits.ScrubDays)*24*time.Hour {
			g.add(prefix+"scrub-overdue", "storage", "warning", fmt.Sprintf("%s hasn't been scrubbed since %s. Start a scrub.", label, finished.Local().Format("2 Jan 2006")))
		}
	}

	// Btrfs metadata nearly full with no room for another metadata chunk:
	// writes may fail though the pool shows free space. Full allocation
	// alone is normal.
	if a := p.Allocation; p.Kind == "btrfs" && a != nil {
		key := domain.BtrfsMetadataKey(p.Name)
		if domain.BtrfsMetadataLow(*a, raised[key]) {
			g.add(key, "storage", "warning", fmt.Sprintf("%s has its metadata %.0f%% full and no room to allocate more (%s unallocated). Writes may fail with no space left. Start a balance.",
				label, domain.BtrfsMetadataUsedPct(*a), humanBytes(a.UnallocatedBytes)))
		}
	}

	// Free space. LVM volume groups and mdadm arrays report no filesystem
	// use: free extents in a volume group are normal.
	if p.Kind != "lvm" && p.Kind != "mdadm" && p.SizeBytes > 0 && p.UsedBytes > 0 {
		pct := float64(p.UsedBytes) * 100 / float64(p.SizeBytes)
		if level := domain.LimitLevel(pct, limits.PoolWarnPct, limits.PoolCriticalPct); level != "" {
			g.add(prefix+"space", "storage", level, fmt.Sprintf("%s is %.0f%% full (%s free).", label, pct, humanBytes(p.FreeBytes)))
			// Low on space already says it all.
			return
		}
	}

	// Filling up: full within the limit at the rate the pool's history
	// shows, the estimate its chart shows too.
	if p.FullInSeconds != nil && limits.PoolFullDays > 0 {
		limit := float64(limits.PoolFullDays) * 24 * 3600
		if raised[domain.PoolFillingKey(p.Kind, p.Name)] {
			limit *= fillingHold
		}
		if t := float64(*p.FullInSeconds); t <= limit {
			g.add(domain.PoolFillingKey(p.Kind, p.Name), "storage", "warning", fmt.Sprintf("%s will be full in %s at its current rate (%s free).", label, domain.FillDurationWords(t), humanBytes(p.FreeBytes)))
		}
	}
}

// generatedPoolName is the name Diskyard gives a Btrfs filesystem that has
// no label: "btrfs-" and the start of its UUID.
var generatedPoolName = regexp.MustCompile(`^btrfs-[0-9a-f]{6,}$`)

// poolName is what the owner calls a pool. A generated name means nothing to
// them, so such a pool goes by the folder it is mounted on (/mnt/cache is
// "cache"), as the Overview names it. Alert keys keep the real name.
func poolName(p domain.Pool) string {
	if p.Mountpoint == "" || !generatedPoolName.MatchString(p.Name) {
		return p.Name
	}
	if base := path.Base(p.Mountpoint); base != "/" && base != "." {
		return base
	}
	return p.Name
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (e *Engine) jobProblems(ctx context.Context, now time.Time, g *gathered) {
	list, err := e.store.ListJobs(ctx)
	if err != nil {
		g.failed["jobs"] = true
		return
	}
	for _, j := range list {
		prefix := "job:" + j.ID + ":"
		if j.LastRun == nil {
			if firstRunOverdue(j, now) {
				g.add(prefix+"never-ran", "jobs", "warning", fmt.Sprintf("Job %q (%s) has never completed a run", j.Name, j.Kind))
			}
			continue
		}
		if j.LastRun.Status == "failed" {
			g.add(prefix+"failed", "jobs", "warning", fmt.Sprintf("Job %q failed: %s", j.Name, j.LastRun.Summary))
		}
		if overdue, elapsed := checkJobOverdue(j, now); overdue {
			g.add(prefix+"overdue", "jobs", "warning",
				fmt.Sprintf("Job %q (%s) is overdue (last succeeded %s ago)", j.Name, j.Kind, elapsed.Round(time.Minute)))
		}
	}
}

// firstRunOverdue reports an enabled scheduled job that has never run although
// its first scheduled run after it was created is more than one schedule
// interval (and at least two hours) in the past. A job created a minute ago
// is not a problem.
func firstRunOverdue(j domain.Job, now time.Time) bool {
	if !j.Enabled || j.Schedule == "" {
		return false
	}
	created, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(j.CreatedAt))
	if err != nil {
		return false
	}
	return scheduledRunMissed(j.Schedule, created, now)
}

// scheduledRunMissed reports whether the first scheduled time after since,
// plus one more interval of grace (at least two hours), has passed.
func scheduledRunMissed(schedule string, since, now time.Time) bool {
	sched, err := cron.ParseStandard(schedule)
	if err != nil {
		return false
	}
	// The job engine's cron runs in the host's local time zone.
	next1 := sched.Next(since.In(time.Local))
	if next1.IsZero() {
		return false
	}
	next2 := sched.Next(next1)
	if next2.IsZero() {
		return false
	}
	grace := max(next2.Sub(next1), 2*time.Hour)
	return now.After(next1.Add(grace))
}

// checkJobOverdue reports a scheduled job whose last successful run is older
// than its first missed scheduled run plus one more schedule interval (and at
// least two hours). Measuring from the next scheduled time rather than
// multiplying one interval keeps irregular schedules (weekdays only, first of
// the month) from firing over a weekend or a long month.
func checkJobOverdue(j domain.Job, now time.Time) (bool, time.Duration) {
	if !j.Enabled || j.Schedule == "" || j.LastRun == nil || j.LastRun.Status != "ok" {
		return false, 0
	}
	tsRaw := strings.TrimSpace(j.LastRun.FinishedAt)
	if tsRaw == "" {
		tsRaw = strings.TrimSpace(j.LastRun.StartedAt)
	}
	if tsRaw == "" {
		return false, 0
	}
	finishedAt, err := time.Parse(time.RFC3339Nano, tsRaw)
	if err != nil {
		return false, 0
	}
	sched, err := cron.ParseStandard(j.Schedule)
	if err != nil {
		return false, 0
	}
	next1 := sched.Next(finishedAt.In(time.Local))
	if next1.IsZero() {
		return false, 0
	}
	next2 := sched.Next(next1)
	if next2.IsZero() {
		return false, 0
	}
	interval := next2.Sub(next1)
	if interval <= 0 {
		return false, 0
	}
	elapsed := now.Sub(finishedAt)
	if elapsed <= 2*time.Hour {
		return false, elapsed
	}
	return now.After(next1.Add(interval)), elapsed
}

// serviceProblems checks Samba and NFS, Diskyard's generated files and the
// folders mounted from other servers. They all come from the root agent: if
// it cannot be asked, nothing it reported before is resolved.
func (e *Engine) serviceProblems(ctx context.Context, g *gathered) {
	cfg, err := e.store.GetConfig(ctx)
	if err != nil {
		g.failed["services"], g.failed["remotes"] = true, true
		return
	}
	shares, err := e.store.ListShares(ctx)
	if err != nil {
		g.failed["services"], g.failed["remotes"] = true, true
		return
	}
	st, err := e.host.Status(ctx, cfg, shares)
	if err != nil {
		g.failed["services"], g.failed["remotes"] = true, true
		return
	}
	smb, nfs := 0, 0
	for _, sh := range shares {
		if sh.SMB.Enabled {
			smb++
		}
		if sh.NFS.Enabled {
			nfs++
		}
	}
	for _, svc := range []struct {
		key, name, proto string
		s                domain.ServiceStatus
		shares           int
	}{
		{"service:samba:", "Samba", "SMB", st.SMB, smb},
		{"service:nfs:", "The NFS server", "NFS", st.NFS, nfs},
	} {
		if svc.shares == 0 {
			continue
		}
		unit := svc.s.Name
		switch {
		case !svc.s.Installed:
			g.add(svc.key+"missing", "services", "critical", fmt.Sprintf("%s is not installed, so %s over %s can't be reached.", svc.name, plural(svc.shares, "share", "shares"), svc.proto))
		case !svc.s.Active:
			g.add(svc.key+"stopped", "services", "critical", fmt.Sprintf("%s (%s) is stopped, so %s over %s can't be reached. Start it with systemctl enable --now %s.", svc.name, unit, plural(svc.shares, "share", "shares"), svc.proto, unit))
		case svc.s.BootEnabled != nil && !*svc.s.BootEnabled:
			g.add(svc.key+"disabled", "services", "warning", fmt.Sprintf("%s (%s) is running but doesn't start at boot, so %s over %s will be unreachable after a restart. Run systemctl enable %s.", svc.name, unit, plural(svc.shares, "share", "shares"), svc.proto, unit))
		}
	}
	if smb > 0 && !st.IncludeActive {
		g.add("samba:include-missing", "services", "critical", fmt.Sprintf("%s doesn't include %s, so Samba ignores every share. Run diskyard setup or reapply the shares.", cfg.SambaMain, cfg.SambaInclude))
	}
	if !st.InSync {
		g.add("files:drift", "services", "warning", fmt.Sprintf("The Samba or NFS files (%s, %s) don't match the stored shares. Apply the shares to write them again.", cfg.SambaInclude, cfg.NFSExports))
	}

	mounts, err := e.store.ListRemoteMounts(ctx)
	if err != nil {
		g.failed["remotes"] = true
		return
	}
	for _, m := range mounts {
		if !e.host.IsMounted(ctx, m.Mountpoint) {
			g.add("remote:"+m.ID+":down", "remotes", "warning", fmt.Sprintf("Remote folder %s (%s) is not mounted at %s.", m.Name, m.Source, m.Mountpoint))
		}
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// cleanText makes a message safe for every destination: valid UTF-8, one
// line, trimmed, at most 500 characters. Empty text becomes fallback.
func cleanText(text, fallback string) string {
	s := clean(text)
	if s == "" {
		s = clean(fallback)
	}
	return s
}

func clean(s string) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' || r == '\u0085' {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 500 {
		s = string([]rune(s)[:499]) + "…"
	}
	return s
}
