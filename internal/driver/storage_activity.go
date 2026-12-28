package driver

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"
)

// Reading what a pool is busy with from the machine itself: `zpool status`,
// md's sysfs files, `btrfs scrub|balance|replace status` and SnapRAID's own
// progress line. Nothing here remembers anything, so after diskyardd or the
// web service restarts the page shows what really runs.

func pct(v float64) *float64 {
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	v = float64(int(v*10+0.5)) / 10
	return &v
}

// fmtLeft writes a time left in plain words: "2d 3h", "1h 12m", "45m", "30s".
func fmtLeft(d time.Duration) string {
	if d < 0 {
		return ""
	}
	d = d.Round(time.Second)
	days, h, m, s := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, h)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%ds", s)
}

// parseClock reads "01:02:03", "1:02" (h:m when hm) or "2 days 01:02:03".
func parseClock(s string, hm bool) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	var days int
	if f := strings.Fields(s); len(f) == 3 && strings.HasPrefix(f[1], "day") {
		days, _ = strconv.Atoi(f[0])
		s = f[2]
	}
	parts := strings.Split(s, ":")
	var n []int
	for _, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			return 0, false
		}
		n = append(n, v)
	}
	var d time.Duration
	switch {
	case len(n) == 3:
		d = time.Duration(n[0])*time.Hour + time.Duration(n[1])*time.Minute + time.Duration(n[2])*time.Second
	case len(n) == 2 && hm:
		d = time.Duration(n[0])*time.Hour + time.Duration(n[1])*time.Minute
	case len(n) == 2:
		d = time.Duration(n[0])*time.Minute + time.Duration(n[1])*time.Second
	default:
		return 0, false
	}
	return d + time.Duration(days)*24*time.Hour, true
}

var (
	// A sequential resilver names its vdev: "resilver (mirror-0) in progress".
	zpoolInProgressRe = regexp.MustCompile(`^\s*scan:\s*(scrub|resilver|error scrub)(?: \([^)]*\))? in progress`)
	zpoolPctRe        = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)% done`)
	zpoolToGoRe       = regexp.MustCompile(`, ((?:[0-9]+ days )?[0-9]+:[0-9]{2}:[0-9]{2}) to go`)
	zpoolIssuedRe     = regexp.MustCompile(`(\S+) / (\S+) issued`)                  // OpenZFS 2.2 and later
	zpoolIssuedOldRe  = regexp.MustCompile(`(\S+) issued (?:at )?\S+, (\S+) total`) // 0.8 to 2.1
	zpoolScannedOldRe = regexp.MustCompile(`(\S+) scanned out of (\S+)`)            // before 0.8
)

// zpoolActivity reads the scan section of `zpool status`: nil unless a scrub
// or resilver is in progress (a paused scrub is not).
func zpoolActivity(out string) *domain.PoolActivity {
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		m := zpoolInProgressRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		a := &domain.PoolActivity{What: "scrub"}
		if m[1] == "resilver" {
			a.What = "resilver"
		}
		// The progress lines follow, indented, until the config section.
		for _, l := range lines[i+1 : min(i+4, len(lines))] {
			if pm := zpoolPctRe.FindStringSubmatch(l); pm != nil {
				v, _ := strconv.ParseFloat(pm[1], 64)
				a.Percent = pct(v)
			}
			if tm := zpoolToGoRe.FindStringSubmatch(l); tm != nil {
				if d, ok := parseClock(tm[1], false); ok {
					a.ETA = fmtLeft(d)
				}
			}
			for _, re := range []*regexp.Regexp{zpoolIssuedRe, zpoolIssuedOldRe, zpoolScannedOldRe} {
				if m := re.FindStringSubmatch(l); m != nil {
					a.Detail = fmt.Sprintf("%s of %s checked", m[1], m[2])
				}
			}
		}
		return a
	}
	return nil
}

// mdActivity reads an md array's sysfs directory through read (which
// returns "" for a missing file): nil when the array is idle.
func mdActivity(read func(file string) string) *domain.PoolActivity {
	action := strings.TrimSpace(read("sync_action"))
	switch action {
	case "", "idle", "frozen":
		return nil
	}
	a := &domain.PoolActivity{What: action}
	if action == "recover" {
		a.What = "recovery"
	}
	done := strings.TrimSpace(read("sync_completed"))
	if f := strings.Fields(done); len(f) == 3 && f[1] == "/" {
		n, err1 := strconv.ParseFloat(f[0], 64)
		total, err2 := strconv.ParseFloat(f[2], 64)
		if err1 == nil && err2 == nil && total > 0 {
			a.Percent = pct(n / total * 100)
			// sync_speed is KiB per second; sectors are 512 bytes.
			if kib, err := strconv.ParseFloat(strings.TrimSpace(read("sync_speed")), 64); err == nil && kib > 0 {
				a.ETA = fmtLeft(time.Duration((total - n) * 512 / (kib * 1024) * float64(time.Second)))
			}
		}
	} else if done == "delayed" {
		a.Detail = "waiting for another array on the same disks"
	}
	return a
}

var (
	btrfsScrubPctRe   = regexp.MustCompile(`(?m)^\s*Bytes scrubbed:\s*(\S+)\s*\(([0-9]+(?:\.[0-9]+)?)%\)`)
	btrfsScrubTotalRe = regexp.MustCompile(`(?m)^\s*Total to scrub:\s*(\S+)`)
	btrfsScrubLeftRe  = regexp.MustCompile(`(?m)^\s*Time left:\s*(\S+)`)
	btrfsScrubOldRe   = regexp.MustCompile(`scrub started at .* and running for`)
	btrfsBalanceRe    = regexp.MustCompile(`(\d+) out of about (\d+) chunks balanced.*?(\d+)% left`)
	btrfsReplacePctRe = regexp.MustCompile(`^\s*([0-9]+(?:\.[0-9]+)?)% done`)
)

// btrfsScrubActivity reads `btrfs scrub status`: nil unless a scrub runs.
func btrfsScrubActivity(out string) *domain.PoolActivity {
	running := btrfsScrubOldRe.MatchString(out)
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "Status" && strings.TrimSpace(v) == "running" {
			running = true
		}
	}
	if !running {
		return nil
	}
	a := &domain.PoolActivity{What: "scrub"}
	if m := btrfsScrubPctRe.FindStringSubmatch(out); m != nil {
		v, _ := strconv.ParseFloat(m[2], 64)
		a.Percent = pct(v)
		if t := btrfsScrubTotalRe.FindStringSubmatch(out); t != nil {
			a.Detail = fmt.Sprintf("%s of %s checked", m[1], t[1])
		}
	}
	if m := btrfsScrubLeftRe.FindStringSubmatch(out); m != nil {
		if d, ok := parseClock(m[1], false); ok {
			a.ETA = fmtLeft(d)
		}
	}
	return a
}

// btrfsBalanceActivity reads `btrfs balance status`: nil unless a balance
// runs (a paused one is reported as such).
func btrfsBalanceActivity(out string) *domain.PoolActivity {
	if !strings.Contains(out, "is running") && !strings.Contains(out, "is paused") {
		return nil
	}
	a := &domain.PoolActivity{What: "balance"}
	if m := btrfsBalanceRe.FindStringSubmatch(out); m != nil {
		left, _ := strconv.ParseFloat(m[3], 64)
		a.Percent = pct(100 - left)
		a.Detail = fmt.Sprintf("%s of about %s chunks moved", m[1], m[2])
	}
	if strings.Contains(out, "is paused") {
		a.Detail = strings.TrimSpace("paused " + a.Detail)
	}
	return a
}

// btrfsReplaceActivity reads `btrfs replace status -1`: nil unless a device
// replace runs.
func btrfsReplaceActivity(out string) *domain.PoolActivity {
	m := btrfsReplacePctRe.FindStringSubmatch(out)
	if m == nil {
		return nil
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	return &domain.PoolActivity{What: "replace", Progress: domain.Progress{Percent: pct(v)}}
}

// snapraidProgressRe matches SnapRAID's progress line:
// "45%, 1234 MB, 56 MB/s, 120 stripe/s, CPU 10%, 0:12 ETA".
var snapraidProgressRe = regexp.MustCompile(`(\d+)%, (\d+) MB(?:, (\d+) MB/s)?.*?(\d+):(\d{2}) ETA`)

// snapraidProgress reads the last progress line SnapRAID wrote to out.
func snapraidProgress(out string) *domain.Progress {
	ms := snapraidProgressRe.FindAllStringSubmatch(out, -1)
	if len(ms) == 0 {
		return nil
	}
	m := ms[len(ms)-1]
	v, _ := strconv.ParseFloat(m[1], 64)
	mb, _ := strconv.ParseInt(m[2], 10, 64)
	p := &domain.Progress{Percent: pct(v), Detail: megabytesDone(mb)}
	if d, ok := parseClock(m[4]+":"+m[5], true); ok {
		p.ETA = fmtLeft(d)
	}
	return p
}

// megabytesDone says how much is done in the largest unit that fits.
func megabytesDone(mb int64) string {
	switch {
	case mb >= 1000*1000:
		return strconv.FormatFloat(float64(mb)/1e6, 'f', 2, 64) + " TB done"
	case mb >= 1000:
		return strconv.FormatFloat(float64(mb)/1e3, 'f', 1, 64) + " GB done"
	}
	return strconv.FormatInt(mb, 10) + " MB done"
}
