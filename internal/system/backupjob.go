package system

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// BackupJob is the optional "job" of a restic entry in "backups": what
// diskyard backs up, when, how long it keeps snapshots, how it verifies them
// and where it reports. It is run by "diskyard backup run NAME" (the
// diskyard-backup@NAME.service unit), never inside the web service. The
// types live here, beside BackupConfig, because the config is loaded here;
// internal/job runs them.
type BackupJob struct {
	Schedule JobSchedule `json:"schedule"`
	// Host is restic's --host for the snapshots this job makes and the
	// retention it applies; empty means the entry's host, else this
	// machine's host name.
	Host string   `json:"host,omitempty"`
	Tags []string `json:"tags,omitempty"`
	// Sources are backed up together, in one snapshot.
	Sources        []JobSource `json:"sources"`
	ExcludeFile    string      `json:"exclude_file,omitempty"`
	Excludes       []string    `json:"excludes,omitempty"`
	LimitUploadKiB int         `json:"limit_upload_kib,omitempty"`
	// Retention, when set, runs restic forget after every backup, and
	// prune on PruneOn.
	Retention *JobRetention `json:"retention,omitempty"`
	// Verify, when set, is run by "diskyard backup verify NAME" on its own
	// schedule.
	Verify    *JobVerify    `json:"verify,omitempty"`
	Heartbeat *JobHeartbeat `json:"heartbeat,omitempty"`
	// Before and After are commands run before the snapshots are taken and
	// after the retention, each an argument list whose first element is an
	// absolute program path. No shell.
	Before [][]string `json:"before,omitempty"`
	After  [][]string `json:"after,omitempty"`
}

// JobSchedule is a time of day in the host's local time and the days it
// applies to: every day, some weekdays, or one day of the month.
type JobSchedule struct {
	At string `json:"at"`
	// Days are mon, tue, wed, thu, fri, sat, sun; empty means every day.
	Days []string `json:"days,omitempty"`
	// DayOfMonth, 1-28, runs once a month on that day instead.
	DayOfMonth int `json:"day_of_month,omitempty"`
}

// JobSource is one thing a job backs up: exactly one of Path, LVMSnapshot
// and Pull is set.
type JobSource struct {
	// Path is a directory or file on this host, backed up as it is.
	Path string `json:"path,omitempty"`
	// LVMSnapshot is "vg/lv", a thin logical volume: snapshotted, the
	// snapshot mounted read-only on Mount and backed up from there.
	LVMSnapshot string `json:"lvm_snapshot,omitempty"`
	Mount       string `json:"mount,omitempty"`
	// MountOptions for the snapshot; default "ro,noload" (ext4).
	MountOptions string `json:"mount_options,omitempty"`
	// Pull is "[user@]host:/path", copied with rsync over ssh into Into
	// before the backup.
	Pull string `json:"pull,omitempty"`
	// Pick "latest" makes the last element of Pull a glob: the newest
	// directory matching it, by name, is copied.
	Pick string `json:"pick,omitempty"`
	Into string `json:"into,omitempty"`
	// RequireContent fails the run unless the directory backed up answers
	// within 30 seconds and is not empty, so an empty or hung mount is
	// never backed up as "everything was deleted".
	RequireContent bool `json:"require_content,omitempty"`
}

// Source kinds, as the API names them.
const (
	SourcePath = "path"
	SourceLVM  = "lvm"
	SourcePull = "pull"
)

// Kind says which kind of source s is.
func (s JobSource) Kind() string {
	switch {
	case s.LVMSnapshot != "":
		return SourceLVM
	case s.Pull != "":
		return SourcePull
	}
	return SourcePath
}

// JobRetention is restic forget's policy, and when to prune.
type JobRetention struct {
	KeepLast    int `json:"keep_last,omitempty"`
	KeepDaily   int `json:"keep_daily,omitempty"`
	KeepWeekly  int `json:"keep_weekly,omitempty"`
	KeepMonthly int `json:"keep_monthly,omitempty"`
	KeepYearly  int `json:"keep_yearly,omitempty"`
	// PruneOn is a weekday (mon ... sun), "daily", or empty for never.
	PruneOn string `json:"prune_on,omitempty"`
	// MaxUnused is restic prune's --max-unused; default 10%.
	MaxUnused string `json:"max_unused,omitempty"`
}

// JobVerify is a scheduled check of the repository.
type JobVerify struct {
	Schedule JobSchedule `json:"schedule"`
	// ReadDataSubset is restic check's --read-data-subset ("3%", "1/5",
	// "500M"); empty checks the structure only.
	ReadDataSubset string `json:"read_data_subset,omitempty"`
	// RestoreSample restores one random file of the newest snapshot (1 kB
	// to 50 MB) and checks it, optionally from under SampleUnder only.
	RestoreSample bool     `json:"restore_sample,omitempty"`
	SampleUnder   []string `json:"sample_under,omitempty"`
}

// JobHeartbeat says where a job reports each run. URLs and tokens are read
// from the entry's env file by variable name; they are never in the config.
type JobHeartbeat struct {
	// Kind is gatus, healthchecks or uptime-kuma.
	Kind string `json:"kind"`
	// URLEnv names the variable holding the URL: Gatus's base URL, or the
	// whole check URL for healthchecks and uptime-kuma.
	URLEnv string `json:"url_env"`
	// TokenEnv names the variable holding Gatus's bearer token.
	TokenEnv string `json:"token_env,omitempty"`
	// Endpoint and VerifyEndpoint are Gatus external endpoint keys.
	Endpoint       string `json:"endpoint,omitempty"`
	VerifyEndpoint string `json:"verify_endpoint,omitempty"`
	// VerifyURLEnv names the variable with the check URL for verify runs
	// (healthchecks, uptime-kuma). Without it, verify runs are not reported.
	VerifyURLEnv string `json:"verify_url_env,omitempty"`
}

// Heartbeat kinds.
const (
	HeartbeatGatus        = "gatus"
	HeartbeatHealthchecks = "healthchecks"
	HeartbeatUptimeKuma   = "uptime-kuma"
)

// Env returns the names of the env file variables the heartbeat reads; they
// are kept from restic.
func (h *JobHeartbeat) Env() []string {
	if h == nil {
		return nil
	}
	var out []string
	for _, n := range []string{h.URLEnv, h.TokenEnv, h.VerifyURLEnv} {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

// Weekdays in schedule order.
var Weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

const (
	maxJobSources  = 64
	maxJobTags     = 16
	maxJobExcludes = 256
	maxHooks       = 16
	maxHookArgs    = 64
	maxJobPathLen  = 4096
	// maxLVMName is LVM's limit on a logical volume name; the device-mapper
	// name (vg-lv, dashes doubled) is limited to 127 bytes too.
	maxLVMName = 127
)

var (
	atRe         = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	tagRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	lvmNameRe    = regexp.MustCompile(`^[A-Za-z0-9+_.][A-Za-z0-9+_.-]*$`)
	mountOptRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9,=._-]{0,255}$`)
	sshUserRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,31}$`)
	percentRe    = regexp.MustCompile(`^(100|[0-9]{1,2})(\.[0-9]{1,2})?%$`)
	subsetRe     = regexp.MustCompile(`^([1-9][0-9]{0,5})/([1-9][0-9]{0,5})$`)
	sizeRe       = regexp.MustCompile(`^[1-9][0-9]{0,8}[KMGT]?$`)
	gatusKeyRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	jobEnvNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	// remotePathRe is the characters a pulled path may hold. rsync before
	// 3.2.4 and ssh hand the remote path to the remote shell, so nothing a
	// shell treats specially is allowed: no space, quote, $, ;, &, | or
	// backslash.
	remotePathRe = regexp.MustCompile(`^/[A-Za-z0-9._/+@%=,:~-]*$`)
	globRe       = regexp.MustCompile(`^[A-Za-z0-9._+@%=,:~*?\[\]!-]+$`)
	// LVM refuses names holding these, as it uses them for its own volumes.
	lvmReserved = []string{"_cdata", "_cmeta", "_corig", "_iorig", "_mimage", "_mlog", "_pmspare", "_rimage", "_rmeta", "_tdata", "_tmeta", "_vdata", "_vorigin", "_wcorig"}
)

// SnapshotLVName is the name of the snapshot diskyard takes of lv for job.
func SnapshotLVName(job, lv string) string { return "diskyard-" + job + "-" + lv }

// SplitLV splits "vg/lv".
func SplitLV(s string) (vg, lv string) {
	vg, lv, _ = strings.Cut(s, "/")
	return vg, lv
}

// SplitPull splits "[user@]host:/path" into the ssh destination and the path.
func SplitPull(s string) (dest, path string) {
	dest, path, _ = strings.Cut(s, ":")
	return dest, path
}

func validLVMName(n string) bool {
	if len(n) == 0 || len(n) > maxLVMName || n == "." || n == ".." || !lvmNameRe.MatchString(n) {
		return false
	}
	if strings.HasPrefix(n, "snapshot") || strings.HasPrefix(n, "pvmove") {
		return false
	}
	for _, r := range lvmReserved {
		if strings.Contains(n, r) {
			return false
		}
	}
	return true
}

// dmName is the device-mapper name LVM gives vg/lv.
func dmName(vg, lv string) string {
	return strings.ReplaceAll(vg, "-", "--") + "-" + strings.ReplaceAll(lv, "-", "--")
}

func cleanAbs(p string) bool {
	return p != "" && len(p) <= maxJobPathLen && filepath.IsAbs(p) && filepath.Clean(p) == p && !hasControlChar(p)
}

// ValidateSchedule checks a schedule as the config does.
func ValidateSchedule(s JobSchedule) error { return validSchedule(s) }

func validSchedule(s JobSchedule) error {
	if !atRe.MatchString(s.At) {
		return fmt.Errorf("at must be a time of day as HH:MM (00:00 to 23:59), got %q", s.At)
	}
	if s.DayOfMonth != 0 {
		if len(s.Days) > 0 {
			return fmt.Errorf("give days or day_of_month, not both")
		}
		if s.DayOfMonth < 1 || s.DayOfMonth > 28 {
			return fmt.Errorf("day_of_month must be 1 to 28 (every month has those), got %d", s.DayOfMonth)
		}
	}
	seen := map[string]bool{}
	for _, d := range s.Days {
		if !validWeekday(d) {
			return fmt.Errorf("days must be mon, tue, wed, thu, fri, sat or sun, got %q", d)
		}
		if seen[d] {
			return fmt.Errorf("day %q is listed twice", d)
		}
		seen[d] = true
	}
	return nil
}

func validWeekday(d string) bool {
	for _, w := range Weekdays {
		if d == w {
			return true
		}
	}
	return false
}

// validPercent accepts "10%" up to "100%", with at most two decimals.
func validPercent(s string) bool {
	if !percentRe.MatchString(s) {
		return false
	}
	f, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	return err == nil && f > 0 && f <= 100
}

func validRemote(pull, pick string) error {
	dest, p := SplitPull(pull)
	user, host, hasUser := strings.Cut(dest, "@")
	if !hasUser {
		user, host = "", dest
	}
	if hasUser && !sshUserRe.MatchString(user) {
		return fmt.Errorf("the user in %q must be letters, digits, dot, dash or underscore", pull)
	}
	if len(host) == 0 || len(host) > 253 || !hostRe.MatchString(host) {
		return fmt.Errorf("pull must be [user@]host:/path with a host name or IPv4 address, got %q", pull)
	}
	if !strings.HasPrefix(p, "/") || len(p) > maxJobPathLen {
		return fmt.Errorf("pull must be [user@]host:/path with an absolute path, got %q", pull)
	}
	dir, last := path.Split(strings.TrimSuffix(p, "/"))
	if pick == "latest" {
		if strings.HasSuffix(p, "/") || last == "" {
			return fmt.Errorf("with pick latest, the last part of %q is the pattern to match and has no trailing /", pull)
		}
		if !strings.ContainsAny(last, "*?[") {
			return fmt.Errorf("with pick latest, the last part of %q must be a pattern such as ab_*", pull)
		}
		if !globRe.MatchString(last) || strings.HasPrefix(last, "-") {
			return fmt.Errorf("the pattern in %q may hold only letters, digits and ._+@%%=,:~-*?[]!", pull)
		}
		if _, err := path.Match(last, ""); err != nil {
			return fmt.Errorf("the pattern in %q is not valid: %v", pull, err)
		}
		if !remotePathRe.MatchString(dir) || path.Clean(dir) != strings.TrimSuffix(dir, "/") && dir != "/" {
			return fmt.Errorf("the path in %q must be a clean absolute path of letters, digits and ._/+@%%=,:~- (no spaces or shell characters)", pull)
		}
		return nil
	}
	if pick != "" {
		return fmt.Errorf("pick may only be \"latest\", got %q", pick)
	}
	if strings.ContainsAny(p, "*?[") {
		return fmt.Errorf("%q holds a pattern; set pick to \"latest\" to copy the newest match, or give a plain path", pull)
	}
	if !remotePathRe.MatchString(p) || path.Clean(p) != strings.TrimSuffix(p, "/") && p != "/" {
		return fmt.Errorf("the path in %q must be a clean absolute path of letters, digits and ._/+@%%=,:~- (no spaces or shell characters); a trailing / copies the folder's contents", pull)
	}
	return nil
}

func validHook(h []string) error {
	if len(h) == 0 {
		return fmt.Errorf("a command must not be empty")
	}
	if len(h) > maxHookArgs {
		return fmt.Errorf("a command may have at most %d arguments", maxHookArgs)
	}
	if !cleanAbs(h[0]) {
		return fmt.Errorf("a command must start with the program's clean absolute path, such as /usr/local/bin/stop-app, got %q", h[0])
	}
	for _, a := range h[1:] {
		if len(a) > maxJobPathLen || hasControlChar(a) {
			return fmt.Errorf("an argument of %s is longer than %d bytes or holds a control character", h[0], maxJobPathLen)
		}
	}
	return nil
}

// validateJob checks c.Job; c has been checked already.
func (c *BackupConfig) validateJob() error {
	j := c.Job
	if j == nil {
		return nil
	}
	bad := func(format string, a ...any) error {
		return fmt.Errorf("config: backup %q: job: %s", c.Name, fmt.Sprintf(format, a...))
	}
	if c.Kind != BackupRestic {
		return bad("jobs can only run restic backups for now; this backup is kind %s", c.Kind)
	}
	if err := validSchedule(j.Schedule); err != nil {
		return bad("schedule: %v", err)
	}
	if j.Host != "" && (len(j.Host) > 253 || !hostRe.MatchString(j.Host)) {
		return bad("host %q must be a host name: letters, digits, dashes and dots, starting with a letter or digit", j.Host)
	}
	if len(j.Tags) > maxJobTags {
		return bad("at most %d tags", maxJobTags)
	}
	for _, t := range j.Tags {
		if !tagRe.MatchString(t) {
			return bad("tag %q must be 1-64 letters, digits, dot, dash or underscore, starting with a letter or digit", t)
		}
	}
	if len(j.Sources) == 0 {
		return bad("sources must list at least one thing to back up")
	}
	if len(j.Sources) > maxJobSources {
		return bad("at most %d sources", maxJobSources)
	}
	dirs := map[string]string{}      // directory diskyard writes -> which source
	defaultLV := map[string]string{} // lv mounted at the default place -> which source
	for i, s := range j.Sources {
		where := fmt.Sprintf("sources[%d]", i)
		set := 0
		for _, v := range []string{s.Path, s.LVMSnapshot, s.Pull} {
			if v != "" {
				set++
			}
		}
		if set != 1 {
			return bad("%s must have exactly one of path, lvm_snapshot and pull", where)
		}
		switch s.Kind() {
		case SourcePath:
			if s.Mount != "" || s.MountOptions != "" || s.Into != "" || s.Pick != "" {
				return bad("%s: mount, mount_options, into and pick apply only to lvm_snapshot and pull sources", where)
			}
			if !cleanAbs(s.Path) {
				return bad("%s: path must be a clean absolute path, got %q", where, s.Path)
			}
		case SourceLVM:
			if s.Into != "" || s.Pick != "" {
				return bad("%s: into and pick apply only to pull sources", where)
			}
			vg, lv := SplitLV(s.LVMSnapshot)
			if strings.Count(s.LVMSnapshot, "/") != 1 || !validLVMName(vg) || !validLVMName(lv) {
				return bad("%s: lvm_snapshot must be volume-group/logical-volume, each a valid LVM name, got %q", where, s.LVMSnapshot)
			}
			snap := SnapshotLVName(c.Name, lv)
			if !validLVMName(snap) || len(dmName(vg, snap)) > maxLVMName {
				return bad("%s: the snapshot's name %s/%s is too long or not a valid LVM name; shorten the backup's name", where, vg, snap)
			}
			if s.Mount == "" {
				if prev, ok := defaultLV[lv]; ok {
					return bad("%s and %s snapshot volumes both called %s, which would be mounted in the same place; give one a mount", prev, where, lv)
				}
				defaultLV[lv] = where
			}
			if s.Mount != "" {
				if !cleanAbs(s.Mount) || s.Mount == "/" {
					return bad("%s: mount must be a clean absolute path other than /, got %q", where, s.Mount)
				}
				if prev, ok := dirs[s.Mount]; ok {
					return bad("%s: mount %s is also used by %s", where, s.Mount, prev)
				}
				dirs[s.Mount] = where
			}
			if s.MountOptions != "" && !mountOptRe.MatchString(s.MountOptions) {
				return bad("%s: mount_options must be a comma-separated list such as ro,noload, got %q", where, s.MountOptions)
			}
		case SourcePull:
			if s.Mount != "" || s.MountOptions != "" {
				return bad("%s: mount and mount_options apply only to lvm_snapshot sources", where)
			}
			if err := validRemote(s.Pull, s.Pick); err != nil {
				return bad("%s: %v", where, err)
			}
			if s.Into != "" {
				if !cleanAbs(s.Into) || s.Into == "/" {
					return bad("%s: into must be a clean absolute path other than /, got %q", where, s.Into)
				}
				if prev, ok := dirs[s.Into]; ok {
					return bad("%s: into %s is also used by %s", where, s.Into, prev)
				}
				dirs[s.Into] = where
			}
		}
	}
	// A directory diskyard mounts on or deletes into (rsync --delete) must
	// not hold another, and must not be, hold or sit inside a path source:
	// a mount would hide the files there, a pull would delete them.
	for a, wa := range dirs {
		for b, wb := range dirs {
			if a != b && strings.HasPrefix(b, a+"/") {
				return bad("%s's directory %s is inside %s's %s", wb, b, wa, a)
			}
		}
		for i, s := range j.Sources {
			if s.Kind() != SourcePath {
				continue
			}
			p := s.Path
			if a == p || strings.HasPrefix(a, p+"/") || p == "/" || strings.HasPrefix(p, a+"/") {
				return bad("%s's directory %s overlaps sources[%d]'s path %s; diskyard mounts on or deletes into it, so pick a directory outside it", wa, a, i, p)
			}
		}
	}
	if j.ExcludeFile != "" && !cleanAbs(j.ExcludeFile) {
		return bad("exclude_file must be a clean absolute path, got %q", j.ExcludeFile)
	}
	if len(j.Excludes) > maxJobExcludes {
		return bad("at most %d excludes", maxJobExcludes)
	}
	for _, e := range j.Excludes {
		if e == "" || len(e) > maxJobPathLen || hasControlChar(e) {
			return bad("excludes must be non-empty patterns without control characters")
		}
	}
	if j.LimitUploadKiB < 0 || j.LimitUploadKiB > 1<<30 {
		return bad("limit_upload_kib must be 0 (no limit) to %d", 1<<30)
	}
	if r := j.Retention; r != nil {
		for _, n := range []int{r.KeepLast, r.KeepDaily, r.KeepWeekly, r.KeepMonthly, r.KeepYearly} {
			if n < 0 || n > 100000 {
				return bad("retention: keep_ counts must be 0 to 100000")
			}
		}
		if r.KeepLast+r.KeepDaily+r.KeepWeekly+r.KeepMonthly+r.KeepYearly == 0 {
			return bad("retention must keep something: set at least one of keep_last, keep_daily, keep_weekly, keep_monthly and keep_yearly, or leave retention out")
		}
		if r.PruneOn != "" && r.PruneOn != "daily" && !validWeekday(r.PruneOn) {
			return bad("retention: prune_on must be a weekday (mon ... sun), daily, or left out for never, got %q", r.PruneOn)
		}
		if r.MaxUnused != "" {
			if r.PruneOn == "" {
				return bad("retention: max_unused applies only with prune_on")
			}
			if r.MaxUnused != "unlimited" && !validPercent(r.MaxUnused) && !sizeRe.MatchString(r.MaxUnused) {
				return bad("retention: max_unused must be a percentage such as 10%%, a size such as 5G, or unlimited, got %q", r.MaxUnused)
			}
		}
	}
	if v := j.Verify; v != nil {
		if err := validSchedule(v.Schedule); err != nil {
			return bad("verify schedule: %v", err)
		}
		if s := v.ReadDataSubset; s != "" {
			ok := validPercent(s) || sizeRe.MatchString(s)
			if m := subsetRe.FindStringSubmatch(s); m != nil {
				n, _ := strconv.Atoi(m[1])
				t, _ := strconv.Atoi(m[2])
				ok = n <= t
			}
			if !ok {
				return bad("verify: read_data_subset must be a percentage such as 3%%, n/t such as 1/5, or a size such as 500M, got %q", s)
			}
		}
		if len(v.SampleUnder) > 0 && !v.RestoreSample {
			return bad("verify: sample_under applies only with restore_sample")
		}
		for _, p := range v.SampleUnder {
			if !cleanAbs(p) {
				return bad("verify: sample_under must list clean absolute paths, got %q", p)
			}
		}
	}
	if h := j.Heartbeat; h != nil {
		if err := validHeartbeat(h); err != nil {
			return bad("heartbeat: %v", err)
		}
		if c.EnvFile == "" {
			return bad("heartbeat: its URL is read from the env file, so the backup needs env_file")
		}
	}
	if len(j.Before) > maxHooks || len(j.After) > maxHooks {
		return bad("at most %d before and %d after commands", maxHooks, maxHooks)
	}
	for _, list := range [][][]string{j.Before, j.After} {
		for _, h := range list {
			if err := validHook(h); err != nil {
				return bad("%v", err)
			}
		}
	}
	return nil
}

func validHeartbeat(h *JobHeartbeat) error {
	names := map[string]string{"url_env": h.URLEnv, "token_env": h.TokenEnv, "verify_url_env": h.VerifyURLEnv}
	for label, n := range names {
		if n != "" && (!jobEnvNameRe.MatchString(n) || refusedJobEnv(n)) {
			return fmt.Errorf("%s must name a variable of the env file (capital letters, digits and underscores), got %q", label, n)
		}
	}
	if h.URLEnv == "" {
		return fmt.Errorf("url_env is required: the name of the env file variable that holds the URL")
	}
	switch h.Kind {
	case HeartbeatGatus:
		if h.TokenEnv == "" {
			return fmt.Errorf("gatus needs token_env, the variable holding the external endpoint's token")
		}
		if !gatusKeyRe.MatchString(h.Endpoint) {
			return fmt.Errorf("gatus needs endpoint, the external endpoint's key such as backups_offsite, got %q", h.Endpoint)
		}
		if h.VerifyEndpoint != "" && !gatusKeyRe.MatchString(h.VerifyEndpoint) {
			return fmt.Errorf("verify_endpoint must be a Gatus endpoint key, got %q", h.VerifyEndpoint)
		}
		if h.VerifyURLEnv != "" {
			return fmt.Errorf("gatus reports verify runs to verify_endpoint; verify_url_env is for healthchecks and uptime-kuma")
		}
	case HeartbeatHealthchecks, HeartbeatUptimeKuma:
		if h.TokenEnv != "" || h.Endpoint != "" || h.VerifyEndpoint != "" {
			return fmt.Errorf("%s takes url_env and verify_url_env only: the whole check URL is the secret", h.Kind)
		}
	default:
		return fmt.Errorf("kind must be gatus, healthchecks or uptime-kuma, got %q", h.Kind)
	}
	return nil
}

func refusedJobEnv(n string) bool {
	switch n {
	case "PATH", "HOME", "IFS", "ENV", "BASH_ENV", "LC_ALL":
		return true
	}
	return strings.HasPrefix(n, "LD_")
}
