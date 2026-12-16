package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

func init() {
	allowedTools["snapraid"] = true
	allowedTools["smbstatus"] = true
}

// DefaultSnapRAIDMaxDeleted is the maximum number of deleted files allowed
// during a SnapRAID diff before sync is automatically refused to protect parity
// against a dropped or unmounted data disk.
const DefaultSnapRAIDMaxDeleted int64 = 100

const (
	snapRAIDConfPath     = "/etc/snapraid.conf"
	mergerfsControlFile  = ".mergerfs"
	mergerfsBranchesAttr = "user.mergerfs.branches"
)

type snapRAIDDisk struct {
	Name string
	Path string
}

type snapRAIDConf struct {
	Parity  []snapRAIDDisk
	Data    []snapRAIDDisk
	Content []string
}

type snapRAIDStatus struct {
	State           string // online | degraded | faulted
	LastScrub       string
	OldestScrubDays int
	UnscrubbedPct   int
	SyncInProgress  bool
	UnsyncedBlocks  int64
	ErrorCount      int64
	Problems        []string
}

type snapRAIDDiff struct {
	Equal         int64
	Added         int64
	Removed       int64
	Updated       int64
	Moved         int64
	Copied        int64
	Restored      int64
	NoDifferences bool
	Differences   bool
	AllMissing    bool
	Warning       string
	Complete      bool
	ExitCode      int
}

type mergerFSMount struct {
	Name       string
	Mountpoint string
	Source     string
	Branches   []string
	Mounted    bool
	// OwnerOnly: mounted without allow_other, so only root can open it and
	// Samba's per-user access is denied.
	OwnerOnly bool
}

type mergerFSEnv struct {
	readXattr func(mp string) (string, error)
	glob      func(pattern string) ([]string, error)
	statDir   func(path string) (bool, error)
	statFS    func(mp string) (size, used, free int64, err error)
}

var (
	snapRAIDParityKeyRe   = regexp.MustCompile(`^(?:[2-6]-)?parity$|^z-parity$`)
	snapRAIDScrubAgeRe    = regexp.MustCompile(`(?i)oldest block was scrubbed\s+(\d+)\s+day`)
	snapRAIDUnscrubbedRe  = regexp.MustCompile(`(?i)the\s+(\d+)%\s+of the array is not scrubbed`)
	snapRAIDDangerErrRe   = regexp.MustCompile(`(?i)in the array there are\s+(\d+)\s+errors?`)
	snapRAIDUnsyncedRe    = regexp.MustCompile(`(?i)(\d+)\s+unsynced\s+blocks?`)
	snapRAIDCountErrRe    = regexp.MustCompile(`(?i)^\s*(\d+)\s+(?:file|io|data)\s+errors?\s*$`)
	snapRAIDDiffSummaryRe = regexp.MustCompile(`^\s*([0-9]{1,15})\s+(equal|added|removed|updated|moved|copied|restored)\s*$`)
)

// parseSnapRAIDConf parses /etc/snapraid.conf text into parity, data, and
// content entries. Handles parity, 2-parity..6-parity, z-parity, data, legacy
// disk, content, and quoted or space-containing paths.
func parseSnapRAIDConf(text string) snapRAIDConf {
	var conf snapRAIDConf
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, rest := splitConfToken(line)
		key = strings.ToLower(key)
		rest = strings.TrimSpace(rest)
		if key == "" || rest == "" {
			continue
		}
		switch {
		case snapRAIDParityKeyRe.MatchString(key):
			p := cleanParityPath(rest)
			if p != "" {
				conf.Parity = append(conf.Parity, snapRAIDDisk{Name: key, Path: p})
			}
		case key == "data" || key == "disk":
			name, pathRaw := splitConfToken(rest)
			name = unquoteConfValue(name)
			p := cleanConfPath(unquoteConfValue(strings.TrimSpace(pathRaw)))
			if name != "" && p != "" {
				conf.Data = append(conf.Data, snapRAIDDisk{Name: name, Path: p})
			}
		case key == "content":
			p := cleanConfPath(unquoteConfValue(rest))
			if p != "" {
				conf.Content = append(conf.Content, p)
			}
		}
	}
	return conf
}

func splitConfToken(s string) (tok, rest string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		if end := strings.IndexByte(s[1:], quote); end >= 0 {
			return s[:end+2], strings.TrimSpace(s[end+2:])
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i], strings.TrimSpace(s[i+1:])
		}
	}
	return s, ""
}

func unquoteConfValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func cleanConfPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

// cleanParityPath cleans a parity value from snapraid.conf, preserving
// comma-separated split parity specifications (including optional spaces around
// commas and quoted path segments).
func cleanParityPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	unquoted := unquoteConfValue(raw)
	if unquoted != raw && !strings.ContainsRune(unquoted, rune(raw[0])) {
		raw = unquoted
	}
	parts := strings.Split(raw, ",")
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		part = unquoteConfValue(part)
		if part != "" {
			cleaned = append(cleaned, filepath.Clean(part))
		}
	}
	return strings.Join(cleaned, ",")
}

func splitSnapRAIDParityPaths(spec string) []string {
	var parts []string
	for _, raw := range strings.Split(spec, ",") {
		part := strings.TrimSpace(raw)
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

// errSnapRAIDBusy is a status reading that could not be taken because another
// snapraid command, usually a sync, holds the lock.
var errSnapRAIDBusy = errors.New("snapraid is busy with another command")

// errSnapRAIDInUse refuses a step because another snapraid command holds
// SnapRAID's lock. snapraid stops before it does anything then, so the step
// may run again once the other command is done.
var errSnapRAIDInUse = domain.StorageBusy("SnapRAID is already in use by another snapraid command; wait for it to finish")

// snapRAIDBusy recognises snapraid refusing to run beside itself. That says
// nothing about the array, so it must never count as a reading of it.
func snapRAIDBusy(output string, exitCode int) bool {
	return exitCode != 0 && strings.Contains(output, "SnapRAID is already in use")
}

// parseSnapRAIDStatus parses `snapraid status` output and exit code without
// misclassifying "No error detected." or "No sync is in progress." as problems.
func parseSnapRAIDStatus(output string, exitCode int) snapRAIDStatus {
	st := snapRAIDStatus{
		State:           "online",
		OldestScrubDays: -1,
		UnscrubbedPct:   -1,
		Problems:        []string{},
	}
	outOfDate := false
	for _, rawLine := range strings.Split(output, "\n") {
		l := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if l == "" {
			continue
		}
		lower := strings.ToLower(l)

		if m := snapRAIDScrubAgeRe.FindStringSubmatch(l); m != nil {
			st.LastScrub = l
			if days, err := strconv.Atoi(m[1]); err == nil {
				st.OldestScrubDays = days
			}
			continue
		}
		if m := snapRAIDUnscrubbedRe.FindStringSubmatch(l); m != nil {
			if pct, err := strconv.Atoi(m[1]); err == nil {
				st.UnscrubbedPct = pct
			}
			if st.LastScrub == "" && st.UnscrubbedPct == 100 {
				st.LastScrub = l
			}
			continue
		}
		if lower == "no error detected." || lower == "no sync is in progress." || lower == "no rehash is in progress or needed." {
			continue
		}
		if strings.Contains(l, "DANGER!") {
			if m := snapRAIDDangerErrRe.FindStringSubmatch(l); m != nil {
				if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
					st.ErrorCount += n
					st.State = "faulted"
				}
			}
			if st.State == "online" {
				st.State = "degraded"
			}
			st.Problems = append(st.Problems, "SnapRAID: "+l)
			continue
		}
		if m := snapRAIDCountErrRe.FindStringSubmatch(l); m != nil {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
				st.ErrorCount += n
				st.State = "faulted"
				st.Problems = append(st.Problems, "SnapRAID: "+l)
			}
			continue
		}
		if m := snapRAIDUnsyncedRe.FindStringSubmatch(l); m != nil {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
				st.UnsyncedBlocks = n
				if st.State == "online" {
					st.State = "degraded"
				}
				outOfDate = true
			}
			continue
		}
		if strings.Contains(lower, "sync in progress") || strings.Contains(lower, "sync is in progress") || strings.Contains(lower, "sync was interrupted") || strings.Contains(lower, "not fully synced") {
			st.SyncInProgress = true
			if st.State == "online" {
				st.State = "degraded"
			}
			outOfDate = true
			continue
		}
		if strings.Contains(l, "WARNING!") {
			if strings.Contains(lower, "missing") || strings.Contains(lower, "error") || strings.Contains(lower, "bad") || strings.Contains(lower, "unsynced") {
				if st.State == "online" {
					st.State = "degraded"
				}
				st.Problems = append(st.Problems, "SnapRAID: "+l)
			}
			continue
		}
	}
	// An interrupted sync and the blocks it left are one thing to act on.
	if outOfDate {
		st.Problems = append(st.Problems, domain.SnapRAIDOutOfDate)
	}
	if exitCode != 0 && st.State == "online" {
		st.State = "degraded"
		st.Problems = append(st.Problems, fmt.Sprintf("%s (exit code %d)", domain.SnapRAIDUnchecked, exitCode))
	}
	return st
}

// parseSnapRAIDDiff parses `snapraid diff` output. It takes the last matching
// summary value for each counter so filenames cannot spoof the summary counts.
func parseSnapRAIDDiff(output string, exitCode int) snapRAIDDiff {
	d := snapRAIDDiff{ExitCode: exitCode}
	seen := make(map[string]bool, 7)
	for _, rawLine := range strings.Split(output, "\n") {
		s := strings.TrimRight(strings.TrimSuffix(rawLine, "\r"), " \t")
		if m := snapRAIDDiffSummaryRe.FindStringSubmatch(s); m != nil {
			n, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil {
				continue
			}
			seen[m[2]] = true
			switch m[2] {
			case "equal":
				d.Equal = n
			case "added":
				d.Added = n
			case "removed":
				d.Removed = n
			case "updated":
				d.Updated = n
			case "moved":
				d.Moved = n
			case "copied":
				d.Copied = n
			case "restored":
				d.Restored = n
			}
			continue
		}
		trimmed := strings.TrimSpace(s)
		switch {
		case trimmed == "No differences":
			d.NoDifferences, d.Differences = true, false
		case trimmed == "There are differences!":
			d.Differences, d.NoDifferences = true, false
		case strings.HasPrefix(trimmed, "WARNING! All the files previously present in disk"):
			d.Warning = strings.TrimPrefix(trimmed, "WARNING! ")
			d.AllMissing = true
		case strings.HasPrefix(trimmed, "are now missing or have been rewritten"):
			d.AllMissing = true
		}
	}
	d.Complete = len(seen) == 7 && (d.NoDifferences || d.Differences)
	return d
}

// A clean diff still needs sync to persist replacement filesystem identities.
// Use diff only to refuse unsafe operations.
func evaluateSnapRAIDDiff(diff snapRAIDDiff, maxDeleted int64) error {
	if maxDeleted <= 0 {
		maxDeleted = DefaultSnapRAIDMaxDeleted
	}
	if diff.AllMissing {
		detail := "all files previously present on a data disk are missing or rewritten"
		if diff.Warning != "" {
			detail = diff.Warning
		}
		return fmt.Errorf("snapraid sync refused: %s (check that all data disks are mounted)", detail)
	}
	if diff.ExitCode != 0 && diff.ExitCode != 2 {
		return fmt.Errorf("snapraid diff failed with exit code %d; refusing sync", diff.ExitCode)
	}
	if !diff.Complete {
		return errors.New("snapraid diff did not produce a complete summary; refusing sync")
	}
	if diff.Removed > maxDeleted {
		return fmt.Errorf("snapraid sync refused: %d deleted files exceed safety threshold of %d (verify all data disks are mounted)", diff.Removed, maxDeleted)
	}
	return nil
}

// A new Btrfs disk can be completely empty. Allow that only before the
// first sync, which will put a content copy on this disk. A missing copy
// after initialization must still block sync, even on a mounted disk.
func snapRAIDFirstSync(conf snapRAIDConf, dir string) bool {
	localCopy := false
	for _, path := range conf.Content {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if filepath.Dir(path) == dir {
			localCopy = true
		}
	}
	for _, parity := range conf.Parity {
		for _, path := range splitSnapRAIDParityPaths(parity.Path) {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				return false
			}
		}
	}
	return localCopy
}

func validateSnapRAIDDisks(conf snapRAIDConf, checkMounted func(dir string) (bool, error)) error {
	if len(conf.Data) == 0 || len(conf.Parity) == 0 {
		return errors.New("snapraid sync refused: snapraid.conf must configure at least one data disk and one parity file")
	}
	for _, d := range conf.Data {
		fi, err := os.Stat(d.Path)
		if err != nil || !fi.IsDir() {
			return fmt.Errorf("snapraid sync refused: data disk %s (%s) is missing or not a directory", d.Name, d.Path)
		}
		entries, err := os.ReadDir(d.Path)
		if err != nil {
			return fmt.Errorf("snapraid sync refused: cannot read data disk %s (%s): %w", d.Name, d.Path, err)
		}
		if len(entries) == 0 && (checkMounted == nil || !isMountpoint(d.Path) || !snapRAIDFirstSync(conf, d.Path)) {
			return fmt.Errorf("snapraid sync refused: data disk %s (%s) is empty (possible unmounted disk)", d.Name, d.Path)
		}
		if checkMounted != nil {
			mounted, err := checkMounted(d.Path)
			if err != nil {
				return fmt.Errorf("snapraid sync refused: cannot verify mount state of data disk %s (%s): %w", d.Name, d.Path, err)
			}
			if !mounted {
				return fmt.Errorf("snapraid sync refused: data disk %s (%s) is not mounted", d.Name, d.Path)
			}
		}
	}
	for _, p := range conf.Parity {
		parts := splitSnapRAIDParityPaths(p.Path)
		if len(parts) == 0 {
			return fmt.Errorf("snapraid sync refused: parity %s has no configured path", p.Name)
		}
		checkedMountDirs := make(map[string]bool, len(parts))
		for _, part := range parts {
			dir := filepath.Dir(part)
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				return fmt.Errorf("snapraid sync refused: parity directory %s for %s is missing", dir, p.Name)
			}
			if checkMounted != nil && !checkedMountDirs[dir] {
				checkedMountDirs[dir] = true
				mounted, err := checkMounted(dir)
				if err != nil {
					return fmt.Errorf("snapraid sync refused: cannot verify mount state of parity %s directory %s: %w", p.Name, dir, err)
				}
				if !mounted {
					return fmt.Errorf("snapraid sync refused: parity %s directory %s is not mounted", p.Name, dir)
				}
			}
		}
	}
	if len(conf.Content) > 0 {
		var have, missing []string
		for _, c := range conf.Content {
			dir := filepath.Dir(c)
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				return fmt.Errorf("snapraid sync refused: content directory %s is missing", dir)
			}
			if fileExists(c) {
				have = append(have, c)
			} else {
				missing = append(missing, c)
			}
		}
		if len(have) > 0 && len(missing) > 0 {
			return fmt.Errorf("snapraid sync refused: content file %s is missing while %s exists (check disk mounts)", missing[0], have[0])
		}
	}
	return nil
}

// isSeparateMount reports whether dir sits on a different filesystem device
// than the root filesystem (/).
func isSeparateMount(dir string) (bool, error) {
	var dirSt, rootSt unix.Stat_t
	if err := unix.Stat(dir, &dirSt); err != nil {
		return false, err
	}
	if err := unix.Stat("/", &rootSt); err != nil {
		return false, err
	}
	return dirSt.Dev != rootSt.Dev, nil
}

// preflightSnapRAIDSync verifies that snapraid is installed and every
// configured SnapRAID data, parity, and content path is present before
// planning or executing a sync_array operation.
func preflightSnapRAIDSync(confPath string, hasTool bool, checkMounted func(dir string) (bool, error)) error {
	if !hasTool {
		return errors.New("snapraid sync refused: snapraid is not installed")
	}
	raw, err := os.ReadFile(confPath)
	if err != nil {
		return fmt.Errorf("snapraid sync refused: cannot read %s: %w", confPath, err)
	}
	conf := parseSnapRAIDConf(string(raw))
	return validateSnapRAIDDisks(conf, checkMounted)
}

// runSnapRAIDSyncGuard runs pre-sync disk checks and `snapraid diff` with the
// delete-threshold safety guard before allowing `snapraid sync`.
func runSnapRAIDSyncGuard(
	ctx context.Context,
	confPath string,
	maxDeleted int64,
	checkMounted func(dir string) (bool, error),
	runDiff func(ctx context.Context) (stdout, stderr string, code int, err error),
	logOut io.Writer,
) error {
	raw, err := os.ReadFile(confPath)
	if err != nil {
		return fmt.Errorf("snapraid sync refused: cannot read %s: %w", confPath, err)
	}
	conf := parseSnapRAIDConf(string(raw))
	if err := validateSnapRAIDDisks(conf, checkMounted); err != nil {
		return err
	}
	if logOut != nil {
		_, _ = fmt.Fprintln(logOut, "→ Running SnapRAID pre-sync safety diff")
		_, _ = fmt.Fprintln(logOut, "  $ snapraid diff")
	}
	stdout, stderr, code, err := runDiff(ctx)
	if err != nil {
		return fmt.Errorf("snapraid diff failed to run: %w", err)
	}
	combined := stdout
	if stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += stderr
	}
	if snapRAIDBusy(combined, code) {
		return errSnapRAIDInUse
	}
	diff := parseSnapRAIDDiff(combined, code)
	if logOut != nil {
		_, _ = fmt.Fprintf(logOut, "  diff summary: equal=%d added=%d removed=%d updated=%d moved=%d\n",
			diff.Equal, diff.Added, diff.Removed, diff.Updated, diff.Moved)
	}
	return evaluateSnapRAIDDiff(diff, maxDeleted)
}

// parseMergerFSBranches splits a colon-delimited mergerfs branch specification
// (from /proc/mounts, /etc/fstab, or user.mergerfs.branches xattr) and strips
// optional "=MODE[,MINFREESPACE]" suffixes.
func parseMergerFSBranches(spec string) []string {
	spec = strings.TrimRight(spec, "\x00\r\n")
	var out []string
	for _, raw := range strings.Split(spec, ":") {
		br := strings.TrimSpace(raw)
		if idx := strings.LastIndex(br, "="); idx > 0 {
			br = br[:idx]
		}
		if br == "" {
			continue
		}
		out = append(out, br)
	}
	return out
}

// parseMergerFSMounts parses active fuse.mergerfs entries from /proc/mounts and
// merges in unmounted fuse.mergerfs / mergerfs entries from /etc/fstab so
// unmounted pools remain visible as inactive.
// mergerFSProcMounts is /proc/mounts without the mergerfs lines that are only
// a folder of a pool bind-mounted somewhere else (mount --bind /mnt/pool/media
// /mnt/media). Such a mount is not a pool of its own: listed as one it has no
// branches and shows as degraded.
func mergerFSProcMounts() string {
	procMounts, _ := os.ReadFile("/proc/mounts")
	mountinfo, _ := os.ReadFile("/proc/self/mountinfo")
	return dropMergerFSSubdirBinds(string(procMounts), string(mountinfo))
}

// dropMergerFSSubdirBinds removes from procMounts every fuse.mergerfs line
// whose mount point mountinfo shows with a root other than "/".
func dropMergerFSSubdirBinds(procMounts, mountinfo string) string {
	binds := map[string]bool{}
	for _, line := range strings.Split(mountinfo, "\n") {
		// 36 35 98:0 /root /mount/point opts [optional...] - fstype source superopts
		f := strings.Fields(line)
		sep := slices.Index(f, "-")
		if len(f) < 7 || sep < 0 || sep+1 >= len(f) || f[sep+1] != "fuse.mergerfs" {
			continue
		}
		if f[3] != "/" {
			binds[f[4]] = true
		}
	}
	if len(binds) == 0 {
		return procMounts
	}
	var keep []string
	for _, line := range strings.Split(procMounts, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[2] == "fuse.mergerfs" && binds[f[1]] {
			continue
		}
		keep = append(keep, line)
	}
	return strings.Join(keep, "\n")
}

func parseMergerFSMounts(procMounts, fstab string) []mergerFSMount {
	var out []mergerFSMount
	byMP := make(map[string]int)

	// 1. Active mounts from /proc/mounts
	for _, rawLine := range strings.Split(procMounts, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[2] != "fuse.mergerfs" {
			continue
		}
		src := unescapeMountPath(fields[0])
		mp := filepath.Clean(unescapeMountPath(fields[1]))
		name := filepath.Base(mp)
		if name == "" || name == "/" || name == "." {
			name = "mergerfs"
		}
		m := mergerFSMount{
			Name:       name,
			Mountpoint: mp,
			Source:     src,
			Branches:   parseMergerFSBranches(src),
			Mounted:    true,
			OwnerOnly:  len(fields) > 3 && !slices.Contains(strings.Split(fields[3], ","), "allow_other"),
		}
		if idx, exists := byMP[mp]; exists {
			out[idx] = m
		} else {
			byMP[mp] = len(out)
			out = append(out, m)
		}
	}

	// 2. Fallback / enrichment from /etc/fstab
	for _, rawLine := range strings.Split(fstab, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || (fields[2] != "fuse.mergerfs" && fields[2] != "mergerfs") {
			continue
		}
		src := unescapeMountPath(fields[0])
		mp := filepath.Clean(unescapeMountPath(fields[1]))
		fstabBranches := parseMergerFSBranches(src)
		if idx, exists := byMP[mp]; exists {
			// If /proc/mounts used fsname=foo instead of branch paths, enrich
			// with fstab's branch spec as a fallback if xattr isn't readable.
			if !hasAbsoluteBranch(out[idx].Branches) && hasAbsoluteBranch(fstabBranches) {
				out[idx].Branches = fstabBranches
			}
			continue
		}
		name := filepath.Base(mp)
		if name == "" || name == "/" || name == "." {
			name = "mergerfs"
		}
		byMP[mp] = len(out)
		out = append(out, mergerFSMount{
			Name:       name,
			Mountpoint: mp,
			Source:     src,
			Branches:   fstabBranches,
			Mounted:    false,
		})
	}
	return out
}

func hasAbsoluteBranch(branches []string) bool {
	if len(branches) == 0 {
		return false
	}
	for _, b := range branches {
		if !strings.HasPrefix(b, "/") {
			return false
		}
	}
	return true
}

func hasGlobMeta(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// buildMergerFSPools resolves mergerfs runtime xattr branches and glob patterns,
// checks branch directory health, and builds domain.Pool entries and problems.
func buildMergerFSPools(mounts []mergerFSMount, env mergerFSEnv) ([]domain.Pool, []string) {
	pools := make([]domain.Pool, 0, len(mounts))
	var problems []string

	for _, m := range mounts {
		rawBranches := m.Branches
		if m.Mounted && env.readXattr != nil {
			if xval, err := env.readXattr(m.Mountpoint); err == nil {
				if parsed := parseMergerFSBranches(xval); len(parsed) > 0 && hasAbsoluteBranch(parsed) {
					rawBranches = parsed
				}
			}
		}

		// Expand glob branches (e.g. /mnt/disk*).
		expanded := make([]string, 0, len(rawBranches))
		var emptyGlobs []string
		for _, br := range rawBranches {
			if hasGlobMeta(br) && env.glob != nil {
				matches, err := env.glob(br)
				if err == nil && len(matches) > 0 {
					expanded = append(expanded, matches...)
				} else {
					emptyGlobs = append(emptyGlobs, br)
				}
			} else {
				expanded = append(expanded, br)
			}
		}

		members := make([]domain.PoolMember, 0, len(expanded)+len(emptyGlobs))
		hasFault := false
		for _, br := range expanded {
			mState := "online"
			if env.statDir != nil {
				isDir, err := env.statDir(br)
				if err != nil || !isDir {
					mState = "faulted"
					hasFault = true
					problems = append(problems, fmt.Sprintf("mergerfs %s branch %s is inaccessible", m.Mountpoint, br))
				}
			}
			members = append(members, domain.PoolMember{
				Name:  filepath.Base(br),
				Path:  br,
				State: mState,
			})
		}
		for _, pat := range emptyGlobs {
			hasFault = true
			problems = append(problems, fmt.Sprintf("mergerfs %s branch pattern %s matched no directories", m.Mountpoint, pat))
			members = append(members, domain.PoolMember{
				Name:  pat,
				Path:  pat,
				State: "faulted",
			})
		}

		var sz, used, free int64
		state := "online"
		if !m.Mounted {
			state = "inactive"
			problems = append(problems, fmt.Sprintf("mergerfs pool %s (%s) is configured in /etc/fstab but not mounted", m.Name, m.Mountpoint))
		} else {
			if env.statFS != nil {
				if s, u, f, err := env.statFS(m.Mountpoint); err == nil {
					sz, used, free = s, u, f
				}
			}
			if hasFault || len(members) == 0 {
				state = "degraded"
			}
			if m.OwnerOnly {
				problems = append(problems, fmt.Sprintf("mergerfs pool %s (%s) is mounted without allow_other: only root can open it, so shares on it will be denied", m.Name, m.Mountpoint))
			}
		}

		pools = append(pools, domain.Pool{
			Kind:       "mergerfs",
			Name:       m.Name,
			State:      state,
			Mountpoint: m.Mountpoint,
			SizeBytes:  sz,
			UsedBytes:  used,
			FreeBytes:  free,
			Layout:     fmt.Sprintf("union (%d branches)", len(members)),
			Members:    members,
		})
	}
	return pools, problems
}

func readMergerFSXattr(mp string) (string, error) {
	ctrl := filepath.Join(mp, mergerfsControlFile)
	sz, err := unix.Getxattr(ctrl, mergerfsBranchesAttr, nil)
	if err != nil || sz <= 0 {
		return "", err
	}
	buf := make([]byte, sz)
	n, err := unix.Getxattr(ctrl, mergerfsBranchesAttr, buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

type snapRAIDEnv struct {
	stat         func(path string) (os.FileInfo, error)
	checkMounted func(dir string) (bool, error)
	hasTool      bool
	runStatus    func(ctx context.Context, whole bool) (stdout string, code int, err error)
}

// inspectSnapRAIDPool builds a domain.Pool and problem list from a parsed
// snapraid.conf using the provided environment hooks. Missing data/parity
// paths or an absent `snapraid` binary always degrade the pool and disable
// CanSync so broken arrays are never reported healthy or syncable.
func inspectSnapRAIDPool(ctx context.Context, conf snapRAIDConf, env snapRAIDEnv) (domain.Pool, []string, bool) {
	if len(conf.Parity) == 0 && len(conf.Data) == 0 {
		return domain.Pool{}, nil, false
	}
	statFn := env.stat
	if statFn == nil {
		statFn = os.Stat
	}

	members := make([]domain.PoolMember, 0, len(conf.Parity)+len(conf.Data))
	problems := make([]string, 0)
	poolState := "online"
	canSync := true
	canScrub := true

	for _, p := range conf.Parity {
		mState := "online"
		parts := splitSnapRAIDParityPaths(p.Path)
		if len(parts) == 0 {
			mState = "faulted"
			poolState = "degraded"
			canSync = false
			problems = append(problems, fmt.Sprintf("SnapRAID parity %s has no configured path", p.Name))
		}
		checkedMountDirs := make(map[string]bool, len(parts))
		for _, part := range parts {
			// Parity file may exist, or on first sync only its parent directory exists.
			// Always verify parent directory existence and mount state so a stale file
			// on the root filesystem cannot mask a missing parity mount.
			dir := filepath.Dir(part)
			if fi, derr := statFn(dir); derr != nil || !fi.IsDir() {
				mState = "faulted"
				poolState = "degraded"
				canSync = false
				problems = append(problems, fmt.Sprintf("SnapRAID parity %s (%s) is missing", p.Name, part))
				continue
			}
			if env.checkMounted != nil && !checkedMountDirs[dir] {
				checkedMountDirs[dir] = true
				mounted, merr := env.checkMounted(dir)
				if merr != nil {
					mState = "faulted"
					poolState = "degraded"
					canSync = false
					problems = append(problems, fmt.Sprintf("SnapRAID parity %s directory %s mount state could not be verified: %v", p.Name, dir, merr))
				} else if !mounted {
					mState = "faulted"
					poolState = "degraded"
					canSync = false
					problems = append(problems, fmt.Sprintf("SnapRAID parity %s directory %s is not mounted", p.Name, dir))
				}
			}
		}
		members = append(members, domain.PoolMember{
			Name: p.Name, Path: p.Path, State: mState,
		})
	}

	for _, d := range conf.Data {
		mState := "online"
		fi, err := statFn(d.Path)
		if err != nil || !fi.IsDir() {
			mState = "faulted"
			poolState = "degraded"
			canSync = false
			problems = append(problems, fmt.Sprintf("SnapRAID data disk %s (%s) is missing or not a directory", d.Name, d.Path))
		} else if env.checkMounted != nil {
			mounted, merr := env.checkMounted(d.Path)
			if merr != nil {
				mState = "faulted"
				poolState = "degraded"
				canSync = false
				problems = append(problems, fmt.Sprintf("SnapRAID data disk %s (%s) mount state could not be verified: %v", d.Name, d.Path, merr))
			} else if !mounted {
				mState = "faulted"
				poolState = "degraded"
				canSync = false
				problems = append(problems, fmt.Sprintf("SnapRAID data disk %s (%s) is not mounted", d.Name, d.Path))
			}
		}
		members = append(members, domain.PoolMember{
			Name: d.Name, Path: d.Path, State: mState,
		})
	}

	if len(conf.Data) == 0 || len(conf.Parity) == 0 {
		poolState = "degraded"
		canSync = false
		problems = append(problems, "SnapRAID configuration is missing data or parity disks")
	}

	pool := domain.Pool{
		Kind:      "snapraid",
		Name:      "snapraid",
		State:     poolState,
		Layout:    fmt.Sprintf("%d-data / %d-parity", len(conf.Data), len(conf.Parity)),
		Members:   members,
		CanScrub:  canScrub,
		CanSync:   canSync,
		CanModify: false,
	}

	if !env.hasTool {
		pool.CanSync = false
		pool.CanScrub = false
		if pool.State == "online" {
			pool.State = "degraded"
		}
		problems = append(problems, "snapraid is not installed")
		return pool, problems, true
	}

	if env.runStatus != nil {
		out, code, err := env.runStatus(ctx, canSync)
		if err == nil {
			st := parseSnapRAIDStatus(out, code)
			pool.LastScrub = st.LastScrub
			if st.State == "faulted" || (st.State == "degraded" && pool.State == "online") {
				pool.State = st.State
			}
			problems = append(problems, st.Problems...)
		}
	}
	return pool, problems, true
}

// inspectSnapRAIDAndMergerFS reads SnapRAID (/etc/snapraid.conf + stat/mount
// checks, plus the last `snapraid status` reading, which is refreshed in the
// background at most every snapRAIDStatusMaxAge and never while a disk is
// asleep, so multi-GB content files are never loaded on UI polls) and
// mergerfs (/proc/mounts + /etc/fstab fuse.mergerfs + unix.Statfs) arrays on
// Linux.
func (h *LinuxHost) inspectSnapRAIDAndMergerFS(ctx context.Context, rep *domain.StorageReport, anyAsleep bool) {
	// 1. SnapRAID (/etc/snapraid.conf)
	if raw, err := os.ReadFile(snapRAIDConfPath); err == nil {
		conf := parseSnapRAIDConf(string(raw))
		hasSnapRAID := findTool("snapraid") != ""
		pool, probs, ok := inspectSnapRAIDPool(ctx, conf, snapRAIDEnv{
			stat:         os.Stat,
			checkMounted: isSeparateMount,
			hasTool:      hasSnapRAID,
			runStatus: func(_ context.Context, whole bool) (string, int, error) {
				out, code, have := h.snapraid.status(time.Now(), !anyAsleep, whole, func() (string, int, error) {
					rctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
					defer cancel()
					out, stderr, code, err := runLongTool(rctx, "snapraid", []string{"status"}, nil)
					if err == nil && snapRAIDBusy(out+"\n"+stderr, code) {
						return "", 0, errSnapRAIDBusy
					}
					return out, code, err
				}, nil)
				if !have {
					return "", 0, errors.New("no snapraid status reading yet")
				}
				return out, code, nil
			},
		})
		if ok {
			rep.Pools = append(rep.Pools, pool)
			rep.Problems = append(rep.Problems, probs...)
		}
	}

	// 2. mergerfs (/proc/mounts + /etc/fstab fallback)
	fstab, _ := os.ReadFile("/etc/fstab")
	mounts := parseMergerFSMounts(mergerFSProcMounts(), string(fstab))
	if len(mounts) > 0 {
		env := mergerFSEnv{
			readXattr: readMergerFSXattr,
			glob:      filepath.Glob,
			statDir: func(p string) (bool, error) {
				fi, err := os.Stat(p)
				if err != nil {
					return false, err
				}
				return fi.IsDir(), nil
			},
			statFS: func(mp string) (int64, int64, int64, error) {
				var st unix.Statfs_t
				if err := unix.Statfs(mp, &st); err != nil {
					return 0, 0, 0, err
				}
				sz := int64(st.Blocks) * int64(st.Bsize)
				free := int64(st.Bavail) * int64(st.Bsize)
				used := sz - int64(st.Bfree)*int64(st.Bsize)
				return sz, used, free, nil
			},
		}
		pools, probs := buildMergerFSPools(mounts, env)
		rep.Pools = append(rep.Pools, pools...)
		rep.Problems = append(rep.Problems, probs...)
	}
}

// --- Connected Clients (SMB via smbstatus -j + NFS via /proc/fs/nfsd/clients) ---

// ListClients lists SMB sessions (smbstatus -j) and NFS clients
// (/proc/fs/nfsd/clients). When a list can't be read it says so with an
// entry carrying Error, so "no clients" is never shown for "don't know".
func (h *LinuxHost) ListClients(ctx context.Context) ([]domain.ConnectedClient, error) {
	out := make([]domain.ConnectedClient, 0)
	smb, err := listSMBClients(ctx)
	if err != nil {
		out = append(out, domain.ConnectedClient{Protocol: "smb", Error: err.Error()})
	}
	out = append(out, smb...)
	nfs, err := listNFSClients("/proc/fs/nfsd")
	if err != nil {
		out = append(out, domain.ConnectedClient{Protocol: "nfs", Error: err.Error()})
	}
	return append(out, nfs...), nil
}

func listSMBClients(ctx context.Context) ([]domain.ConnectedClient, error) {
	if findTool("smbstatus") == "" {
		if findTool("testparm") == "" {
			return nil, nil // Samba is not installed: nobody can be connected.
		}
		return nil, errors.New("smbstatus is not installed")
	}
	stdout, stderr, code, err := runTool(ctx, "smbstatus", []string{"-j"}, "")
	if err != nil {
		return nil, fmt.Errorf("smbstatus: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("smbstatus -j failed: %s", strings.TrimSpace(stderr))
	}
	return parseSMBStatus(stdout)
}

func parseSMBStatus(stdout string) ([]domain.ConnectedClient, error) {
	var parsed struct {
		Sessions map[string]struct {
			Username      string `json:"username"`
			RemoteMachine string `json:"remote_machine"`
		} `json:"sessions"`
		Tcons map[string]struct {
			Service   string `json:"service"`
			Machine   string `json:"machine"`
			SessionID string `json:"session_id"`
		} `json:"tcons"`
	}
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		return nil, fmt.Errorf("smbstatus -j gave output that could not be read: %w", err)
	}
	out := make([]domain.ConnectedClient, 0)
	for _, tc := range parsed.Tcons {
		if tc.Service == "IPC$" {
			continue
		}
		user := ""
		addr := tc.Machine
		if sess, ok := parsed.Sessions[tc.SessionID]; ok {
			user = sess.Username
			if sess.RemoteMachine != "" {
				addr = sess.RemoteMachine
			}
		}
		out = append(out, domain.ConnectedClient{Protocol: "smb", Username: user, Address: addr, Share: tc.Service})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Share+out[i].Address+out[i].Username < out[j].Share+out[j].Address+out[j].Username
	})
	return out, nil
}

// listNFSClients reads the NFS server's client list. No nfsd filesystem
// means no NFS server is running; nfsd without a clients folder is a kernel
// that can't list them (before 5.3).
func listNFSClients(nfsd string) ([]domain.ConnectedClient, error) {
	clientsDir := filepath.Join(nfsd, "clients")
	entries, err := os.ReadDir(clientsDir)
	if errors.Is(err, os.ErrNotExist) {
		if _, serr := os.Stat(filepath.Join(nfsd, "threads")); serr == nil {
			return nil, errors.New("this kernel does not list NFS clients")
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read NFS clients: %w", err)
	}
	out := make([]domain.ConnectedClient, 0)
	for _, de := range entries {
		infoRaw, err := os.ReadFile(filepath.Join(clientsDir, de.Name(), "info"))
		if err != nil {
			continue // the client went away while being listed
		}
		addr := de.Name()
		for _, line := range strings.Split(string(infoRaw), "\n") {
			if strings.HasPrefix(line, "address:") {
				addr = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "address:")), `"`)
			}
		}
		out = append(out, domain.ConnectedClient{Protocol: "nfs", Address: addr})
	}
	return out, nil
}

func (h *LinuxHost) DisconnectShareClients(ctx context.Context, shareName string) error {
	if !domain.ShareNameRe.MatchString(shareName) {
		return fmt.Errorf("invalid share name %q", shareName)
	}
	if findTool("smbcontrol") == "" {
		return errors.New("smbcontrol is not installed")
	}
	_, stderr, code, err := runTool(ctx, "smbcontrol", []string{"smbd", "close-share", shareName}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("smbcontrol close-share %s: %s %v", shareName, strings.TrimSpace(stderr), err)
	}
	return nil
}

func (h *LinuxHost) InspectImportableShares(ctx context.Context, cfg domain.SystemConfig, existing []domain.Share) ([]domain.ImportableShare, error) {
	// "Any signed-in user" means today's Samba accounts.
	var names []string
	if users, err := h.ListUsers(ctx); err == nil {
		for _, u := range users {
			names = append(names, u.Name)
		}
	}
	return inspectImportableShares(cfg, existing, names), nil
}
