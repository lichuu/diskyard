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
			p := cleanConfPath(unquoteConfValue(rest))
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
	// Preserve comma-separated split parity specifications while cleaning each part.
	if strings.Contains(p, ",") && !strings.Contains(p, " ") {
		parts := strings.Split(p, ",")
		cleaned := make([]string, 0, len(parts))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part != "" {
				cleaned = append(cleaned, filepath.Clean(part))
			}
		}
		return strings.Join(cleaned, ",")
	}
	return filepath.Clean(p)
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
				st.Problems = append(st.Problems, "SnapRAID: "+l)
			}
			continue
		}
		if strings.Contains(lower, "sync in progress") || strings.Contains(lower, "sync is in progress") || strings.Contains(lower, "sync was interrupted") || strings.Contains(lower, "not fully synced") {
			st.SyncInProgress = true
			if st.State == "online" {
				st.State = "degraded"
			}
			st.Problems = append(st.Problems, "SnapRAID: "+l)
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
	if exitCode != 0 && st.State == "online" {
		st.State = "degraded"
		st.Problems = append(st.Problems, fmt.Sprintf("SnapRAID status exited with code %d", exitCode))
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
		case strings.HasPrefix(trimmed, "are now missing or have been rewritten"):
			d.AllMissing = true
		}
	}
	d.Complete = len(seen) == 7 && (d.NoDifferences || d.Differences)
	return d
}

// evaluateSnapRAIDDiff enforces the delete-threshold safety guard on a parsed
// `snapraid diff` result. It returns shouldSync=false, err=nil when there are
// no differences to sync, or an error when parity would be endangered.
func evaluateSnapRAIDDiff(diff snapRAIDDiff, maxDeleted int64) (bool, error) {
	if maxDeleted <= 0 {
		maxDeleted = DefaultSnapRAIDMaxDeleted
	}
	if diff.AllMissing {
		detail := "all files previously present on a data disk are missing or rewritten"
		if diff.Warning != "" {
			detail = diff.Warning
		}
		return false, fmt.Errorf("snapraid sync refused: %s (check that all data disks are mounted)", detail)
	}
	if diff.ExitCode != 0 && diff.ExitCode != 2 {
		return false, fmt.Errorf("snapraid diff failed with exit code %d; refusing sync", diff.ExitCode)
	}
	if !diff.Complete {
		return false, errors.New("snapraid diff did not produce a complete summary; refusing sync")
	}
	if diff.ExitCode == 0 || diff.NoDifferences {
		return false, nil
	}
	if diff.Removed > maxDeleted {
		return false, fmt.Errorf("snapraid sync refused: %d deleted files exceed safety threshold of %d (verify all data disks are mounted)", diff.Removed, maxDeleted)
	}
	return true, nil
}

// validateSnapRAIDDisks verifies that every configured SnapRAID data mountpoint
// exists, is non-empty, and (when checkMounted is provided) is on a mounted
// filesystem separate from its parent/root, plus checks parity/content dirs.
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
		if len(entries) == 0 {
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
		for _, part := range strings.Split(p.Path, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			dir := filepath.Dir(part)
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				return fmt.Errorf("snapraid sync refused: parity directory %s for %s is missing", dir, p.Name)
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
) (bool, error) {
	raw, err := os.ReadFile(confPath)
	if err != nil {
		return false, fmt.Errorf("snapraid sync refused: cannot read %s: %w", confPath, err)
	}
	conf := parseSnapRAIDConf(string(raw))
	if err := validateSnapRAIDDisks(conf, checkMounted); err != nil {
		return false, err
	}
	if logOut != nil {
		_, _ = fmt.Fprintln(logOut, "→ Running SnapRAID pre-sync safety diff")
		_, _ = fmt.Fprintln(logOut, "  $ snapraid diff")
	}
	stdout, stderr, code, err := runDiff(ctx)
	if err != nil {
		return false, fmt.Errorf("snapraid diff failed to run: %w", err)
	}
	combined := stdout
	if stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += stderr
	}
	diff := parseSnapRAIDDiff(combined, code)
	if logOut != nil {
		_, _ = fmt.Fprintf(logOut, "  diff summary: equal=%d added=%d removed=%d updated=%d moved=%d\n",
			diff.Equal, diff.Added, diff.Removed, diff.Updated, diff.Moved)
	}
	return evaluateSnapRAIDDiff(diff, maxDeleted)
}

// unescapeMountPath decodes kernel/fstab octal escape sequences such as \040
// (space), \011 (tab), \012 (newline), and \134 (backslash).
func unescapeMountPath(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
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

// accessReadOnly matches domain.AccessReadOnly ("readonly") for guest-accessible
// read-only SMB shares so importing a read-only smb.conf share never escalates
// it to publicly writable.
const accessReadOnly = "readonly"

type snapRAIDEnv struct {
	stat         func(path string) (os.FileInfo, error)
	checkMounted func(dir string) (bool, error)
	hasTool      bool
	runStatus    func(ctx context.Context) (stdout string, code int, err error)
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
		for _, rawPart := range strings.Split(p.Path, ",") {
			part := strings.TrimSpace(rawPart)
			if part == "" {
				continue
			}
			// Parity file may exist, or on first sync its parent directory must exist.
			if _, err := statFn(part); err != nil {
				dir := filepath.Dir(part)
				if fi, derr := statFn(dir); derr != nil || !fi.IsDir() {
					mState = "faulted"
					poolState = "degraded"
					canSync = false
					problems = append(problems, fmt.Sprintf("SnapRAID parity %s (%s) is missing", p.Name, part))
					break
				}
				if env.checkMounted != nil {
					if mounted, merr := env.checkMounted(dir); merr == nil && !mounted {
						mState = "faulted"
						poolState = "degraded"
						canSync = false
						problems = append(problems, fmt.Sprintf("SnapRAID parity %s directory %s is not mounted", p.Name, dir))
						break
					}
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
			if mounted, merr := env.checkMounted(d.Path); merr == nil && !mounted {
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
		out, code, err := env.runStatus(ctx)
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
			runStatus: func(context.Context) (string, int, error) {
				out, code, have := h.snapraid.status(time.Now(), !anyAsleep, func() (string, int, error) {
					rctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
					defer cancel()
					out, _, code, err := runLongTool(rctx, "snapraid", []string{"status"}, nil)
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
	procMounts, _ := os.ReadFile("/proc/mounts")
	fstab, _ := os.ReadFile("/etc/fstab")
	mounts := parseMergerFSMounts(string(procMounts), string(fstab))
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

// --- Existing Share Import (parses hand-written smb.conf and /etc/exports) ---

func parseSMBBool(v string, defaultVal bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "yes", "true", "1":
		return true
	case "no", "false", "0":
		return false
	default:
		return defaultVal
	}
}

func parseImportableSMBConf(raw string, managed map[string]bool) map[string]*domain.ImportableShare {
	found := make(map[string]*domain.ImportableShare)
	var curName string
	kv := map[string]string{}
	flush := func() {
		if curName == "" || strings.EqualFold(curName, "global") || strings.EqualFold(curName, "homes") || strings.EqualFold(curName, "printers") {
			return
		}
		if managed[strings.ToLower(curName)] || kv["path"] == "" {
			return
		}
		// Samba defaults to read only = yes unless read only = no or writable/writeable = yes.
		isReadOnly := true
		if v, ok := kv["read only"]; ok {
			isReadOnly = parseSMBBool(v, true)
		}
		if v, ok := kv["writable"]; ok {
			isReadOnly = !parseSMBBool(v, false)
		}
		if v, ok := kv["writeable"]; ok {
			isReadOnly = !parseSMBBool(v, false)
		}

		guestDenied := false
		if v, ok := kv["guest ok"]; ok && !parseSMBBool(v, false) {
			guestDenied = true
		}
		if v, ok := kv["public"]; ok && !parseSMBBool(v, false) {
			guestDenied = true
		}

		writers := make([]string, 0)
		for _, u := range strings.Fields(kv["write list"]) {
			u = strings.TrimPrefix(u, "@")
			if domain.UserNameRe.MatchString(u) {
				writers = append(writers, u)
			}
		}

		sh := domain.Share{
			Name:    curName,
			Path:    filepath.Clean(kv["path"]),
			Comment: kv["comment"],
			SMB: domain.SMBConfig{
				Enabled:    true,
				Browseable: parseSMBBool(kv["browseable"], true),
			},
		}

		switch {
		case guestDenied || kv["valid users"] != "":
			sh.SMB.Access = domain.AccessPrivate
			sh.SMB.Users = map[string]string{}
			defaultPerm := domain.PermRW
			if isReadOnly {
				defaultPerm = domain.PermRO
			}
			for _, u := range strings.Fields(kv["valid users"]) {
				u = strings.TrimPrefix(u, "@")
				if domain.UserNameRe.MatchString(u) {
					sh.SMB.Users[u] = defaultPerm
				}
			}
			for _, u := range strings.Fields(kv["read list"]) {
				u = strings.TrimPrefix(u, "@")
				if domain.UserNameRe.MatchString(u) {
					sh.SMB.Users[u] = domain.PermRO
				}
			}
			for _, u := range writers {
				sh.SMB.Users[u] = domain.PermRW
			}
		case isReadOnly && len(writers) > 0:
			sh.SMB.Access = domain.AccessSecure
			sh.SMB.Users = map[string]string{}
			for _, u := range writers {
				sh.SMB.Users[u] = domain.PermRW
			}
		case isReadOnly:
			sh.SMB.Access = accessReadOnly
		default:
			sh.SMB.Access = domain.AccessPublic
		}

		found[strings.ToLower(curName)] = &domain.ImportableShare{Share: sh, Source: "smb.conf"}
	}
	for _, line := range strings.Split(raw, "\n") {
		l := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") {
			flush()
			curName = strings.TrimSpace(l[1 : len(l)-1])
			kv = map[string]string{}
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok {
			kv[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	flush()
	return found
}

func disambiguateImportName(base string, used, managed map[string]bool) string {
	fit := func(stem, suffix string) string {
		maxStem := 63 - len(suffix)
		if maxStem < 1 {
			maxStem = 1
		}
		if len(stem) > maxStem {
			stem = stem[:maxStem]
		}
		return stem + suffix
	}
	for n := 1; n < 1000; n++ {
		suffix := "-nfs"
		if n > 1 {
			suffix = fmt.Sprintf("-nfs-%d", n)
		}
		cand := fit(base, suffix)
		key := strings.ToLower(cand)
		if !used[key] && !managed[key] && domain.ShareNameRe.MatchString(cand) {
			return cand
		}
	}
	return fit(base, "-nfs-extra")
}

// parseAndMergeImportableShares parses hand-written smb.conf and /etc/exports
// text and merges SMB + NFS ONLY when their cleaned paths match exactly. When
// an NFS export collides on basename with an SMB share or another export at a
// different path, it is kept as a separate ImportableShare with a disambiguated
// name and a clear warning.
func parseAndMergeImportableShares(smbRaw, exportsRaw string, existing []domain.Share) []domain.ImportableShare {
	managedNames := make(map[string]bool, len(existing))
	managedPaths := make(map[string]bool, len(existing))
	for _, s := range existing {
		managedNames[strings.ToLower(s.Name)] = true
		if s.Path != "" {
			managedPaths[filepath.Clean(s.Path)] = true
		}
	}

	found := make(map[string]*domain.ImportableShare)
	if smbRaw != "" {
		found = parseImportableSMBConf(smbRaw, managedNames)
	}

	usedKeys := make(map[string]bool, len(found))
	for k := range found {
		usedKeys[k] = true
	}

	if exportsRaw != "" {
		for _, line := range strings.Split(exportsRaw, "\n") {
			l := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			fields := strings.Fields(l)
			if len(fields) < 2 {
				continue
			}
			rawPath := unescapeMountPath(fields[0])
			if !filepath.IsAbs(rawPath) {
				continue
			}
			p := filepath.Clean(rawPath)
			if managedPaths[p] {
				continue
			}
			var clients []domain.NFSClient
			for _, tok := range fields[1:] {
				host, optRaw, hasOpt := strings.Cut(tok, "(")
				optRaw = strings.TrimSuffix(optRaw, ")")
				cl := domain.NFSClient{Host: host, Squash: domain.SquashRoot}
				if hasOpt {
					for _, opt := range strings.Split(optRaw, ",") {
						switch opt {
						case "ro":
							cl.ReadOnly = true
						case "no_root_squash":
							cl.Squash = domain.SquashNone
						case "all_squash":
							cl.Squash = domain.SquashAll
						case "async":
							cl.Async = true
						}
					}
				}
				if domain.ValidateNFSHost(cl.Host) == nil {
					clients = append(clients, cl)
				}
			}
			if len(clients) == 0 {
				continue
			}

			// Only merge SMB + NFS when filepath.Clean(imp.Share.Path) == filepath.Clean(p).
			var matched *domain.ImportableShare
			keys := make([]string, 0, len(found))
			for k := range found {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				imp := found[k]
				if filepath.Clean(imp.Share.Path) == p {
					matched = imp
					break
				}
			}
			if matched != nil {
				matched.Share.NFS = domain.NFSConfig{Enabled: true, Clients: clients}
				if matched.Source == "smb.conf" {
					matched.Source = "smb.conf + /etc/exports"
				}
				continue
			}

			baseName := filepath.Base(p)
			if !domain.ShareNameRe.MatchString(baseName) {
				continue
			}
			lowerBase := strings.ToLower(baseName)
			finalName := baseName
			var warnings []string

			if existingImp, collides := found[lowerBase]; collides {
				finalName = disambiguateImportName(baseName, usedKeys, managedNames)
				warnings = append(warnings, fmt.Sprintf(
					"NFS export %s shares basename %q with %s share %q (%s); kept separate as %q instead of merging differing paths",
					p, baseName, existingImp.Source, existingImp.Share.Name, existingImp.Share.Path, finalName,
				))
			} else if managedNames[lowerBase] {
				finalName = disambiguateImportName(baseName, usedKeys, managedNames)
				warnings = append(warnings, fmt.Sprintf(
					"NFS export %s shares basename %q with an already managed share at a different path; kept separate as %q",
					p, baseName, finalName,
				))
			}

			key := strings.ToLower(finalName)
			usedKeys[key] = true
			found[key] = &domain.ImportableShare{
				Share: domain.Share{
					Name: finalName,
					Path: p,
					NFS:  domain.NFSConfig{Enabled: true, Clients: clients},
				},
				Source:   "/etc/exports",
				Warnings: warnings,
			}
		}
	}

	out := make([]domain.ImportableShare, 0, len(found))
	for _, v := range found {
		out = append(out, *v)
	}
	slices.SortFunc(out, func(a, b domain.ImportableShare) int {
		la, lb := strings.ToLower(a.Share.Name), strings.ToLower(b.Share.Name)
		if la != lb {
			return strings.Compare(la, lb)
		}
		return strings.Compare(a.Share.Name, b.Share.Name)
	})
	return out
}

func (h *LinuxHost) InspectImportableShares(_ context.Context, cfg domain.SystemConfig, existing []domain.Share) ([]domain.ImportableShare, error) {
	var smbRaw, exportsRaw string
	if raw, err := os.ReadFile(cfg.SambaMain); err == nil {
		smbRaw = string(raw)
	}
	if raw, err := os.ReadFile("/etc/exports"); err == nil {
		exportsRaw = string(raw)
	}
	return parseAndMergeImportableShares(smbRaw, exportsRaw, existing), nil
}
