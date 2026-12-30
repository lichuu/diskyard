package driver

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"diskyard/internal/domain"

	"golang.org/x/sys/unix"
)

func init() {
	// Extend allowlist for Phase 2 & 3 tools (still strictly fixed directories, no shell).
	for _, t := range []string{"rclone", "ssh", "mdadm", "pvcreate", "vgcreate", "vgextend", "lvcreate", "mount", "umount", "mountpoint", "findmnt"} {
		allowedTools[t] = true
	}
}

var (
	mdHeadRe     = regexp.MustCompile(`^(md[A-Za-z0-9_]*)\s*:\s*(.*)$`)
	mdMemberRe   = regexp.MustCompile(`^([^\[\]\s]+)\[([0-9]+)\]((?:\([A-Z]\))*)$`)
	mdBlocksRe   = regexp.MustCompile(`^([0-9]+)\s+blocks`)
	mdCountRe    = regexp.MustCompile(`\[([0-9]+)/([0-9]+)\]`)
	mdUpMapRe    = regexp.MustCompile(`\[([U_]+)\]`)
	mdProgressRe = regexp.MustCompile(`\b(recovery|resync|check|repair|reshape)\s*=\s*([0-9]+(?:\.[0-9]+)?)%`)
	btrfsTotalRe = regexp.MustCompile(`Total devices\s+(\d+)\s+FS bytes used\s+(\S+)`)
	btrfsDevidRe = regexp.MustCompile(`^devid\s+(\d+)\s+size\s+(\S+)\s+used\s+(\S+)\s+path\s+(.+)$`)
	btrfsUUIDRe  = regexp.MustCompile(`uuid:\s*([0-9a-fA-F-]+)`)
	humanBytesRe = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*([A-Za-z]*)$`)
)

// parseMDStat parses /proc/mdstat into mdadm domain.Pool entries and problems.
// Handles active, inactive, (auto-read-only), faulted (F), hot spares (S),
// missing slots ([n/m] / [U_]), blocks size, and recovery/resync/check progress.
func parseMDStat(raw string) ([]domain.Pool, []string) {
	type mdEntry struct {
		name     string
		active   bool
		layout   string
		members  []domain.PoolMember
		blocks   int64
		total    int
		up       int
		hasDown  bool
		hasFault bool
		progress string
		progPct  string
	}

	var entries []*mdEntry
	var cur *mdEntry

	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if m := mdHeadRe.FindStringSubmatch(line); m != nil {
			cur = &mdEntry{name: m[1]}
			entries = append(entries, cur)
			tokens := strings.Fields(m[2])
			for idx, tok := range tokens {
				switch {
				case idx == 0:
					cur.active = tok == "active"
				case strings.HasPrefix(tok, "(") && strings.HasSuffix(tok, ")"):
					// Skip "(auto-read-only)" / "(read-only)" modifiers.
				case cur.layout == "" && cur.active && !strings.Contains(tok, "["):
					cur.layout = tok
				default:
					if mm := mdMemberRe.FindStringSubmatch(tok); mm != nil {
						dev := mm[1]
						flags := mm[3]
						mState := "online"
						switch {
						case strings.Contains(flags, "(F)"):
							mState = "faulted"
							cur.hasFault = true
						case strings.Contains(flags, "(S)"):
							if cur.active {
								mState = "spare"
							} else {
								mState = "offline"
							}
						case !cur.active:
							mState = "offline"
						}
						cur.members = append(cur.members, domain.PoolMember{
							Name:  dev,
							Path:  "/dev/" + dev,
							State: mState,
						})
					}
				}
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			cur = nil
			continue
		}
		if cur == nil || (line[0] != ' ' && line[0] != '\t') {
			continue
		}
		t := strings.TrimSpace(line)
		if m := mdBlocksRe.FindStringSubmatch(t); m != nil {
			if b, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				cur.blocks = b
			}
		}
		if m := mdCountRe.FindStringSubmatch(t); m != nil {
			tot, err1 := strconv.Atoi(m[1])
			up, err2 := strconv.Atoi(m[2])
			if err1 == nil && err2 == nil && tot > 0 && up >= 0 && up <= tot {
				cur.total = tot
				cur.up = up
			}
		}
		if m := mdUpMapRe.FindStringSubmatch(t); m != nil {
			if strings.Contains(m[1], "_") {
				cur.hasDown = true
			}
		}
		if m := mdProgressRe.FindStringSubmatch(t); m != nil {
			cur.progress = m[1]
			cur.progPct = m[2]
		}
	}

	pools := make([]domain.Pool, 0, len(entries))
	var problems []string
	for _, e := range entries {
		state := "online"
		missing := 0
		if e.total > 0 && e.up < e.total {
			missing = e.total - e.up
		}
		if !e.active {
			state = "faulted"
			problems = append(problems, fmt.Sprintf("mdadm array %s is inactive", e.name))
		} else if missing > 0 || e.hasDown || e.hasFault {
			tol := mdTolerance(e.layout, e.total)
			if (tol >= 0 && missing > tol) || (e.total == 0 && e.hasFault) {
				state = "faulted"
			} else {
				state = "degraded"
			}
			if e.total > 0 && missing > 0 {
				problems = append(problems, fmt.Sprintf("mdadm array %s is %s (%d/%d devices up)", e.name, state, e.up, e.total))
			} else {
				problems = append(problems, fmt.Sprintf("mdadm array %s is %s", e.name, state))
			}
		}

		members := e.members
		if members == nil {
			members = []domain.PoolMember{}
		}
		lastScrub := ""
		if e.progress != "" {
			lastScrub = fmt.Sprintf("%s %s%%", e.progress, e.progPct)
		}
		var sizeBytes int64
		if e.active && e.blocks > 0 {
			sizeBytes = e.blocks * 1024
		}
		pools = append(pools, domain.Pool{
			Kind:      "mdadm",
			Name:      e.name,
			State:     state,
			SizeBytes: sizeBytes,
			Layout:    e.layout,
			LastScrub: lastScrub,
			Members:   members,
			CanScrub:  true,
			CanModify: true,
		})
	}
	return pools, problems
}

func mdTolerance(layout string, total int) int {
	switch layout {
	case "raid0", "linear":
		return 0
	case "raid1":
		if total > 0 {
			return total - 1
		}
		return 1
	case "raid4", "raid5", "raid10":
		return 1
	case "raid6":
		return 2
	default:
		return -1
	}
}

// parseZPoolStatus enriches a ZFS domain.Pool with layout, scrub summary,
// member states, and read/write/checksum error counts from `zpool status -P`.
func parseZPoolStatus(pool *domain.Pool, out string) []string {
	var problems []string
	inConfig := false
	inSpares := false

	for _, rawLine := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if strings.HasPrefix(trimmed, "state:") {
			st := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "state:")))
			if st != "" {
				pool.State = st
			}
			continue
		}
		if strings.HasPrefix(trimmed, "scan:") {
			scan := strings.TrimSpace(strings.TrimPrefix(trimmed, "scan:"))
			// A sequential resilver has a scan line of its own, behind the scrub's.
			if strings.Contains(strings.ToLower(scan), "scrub") || pool.LastScrub == "" && strings.Contains(strings.ToLower(scan), "resilver") {
				pool.LastScrub = scan
			}
			continue
		}
		if strings.HasPrefix(trimmed, "NAME") && strings.Contains(trimmed, "READ") {
			inConfig = true
			inSpares = false
			continue
		}
		if strings.HasPrefix(trimmed, "errors:") {
			inConfig = false
			inSpares = false
			if !strings.Contains(strings.ToLower(trimmed), "no known data errors") {
				problems = append(problems, fmt.Sprintf("ZFS pool %s: %s", pool.Name, trimmed))
				if pool.State == "online" {
					pool.State = "degraded"
				}
			}
			continue
		}
		if !inConfig || trimmed == "" {
			continue
		}
		f := strings.Fields(trimmed)
		if len(f) == 0 || f[0] == pool.Name {
			continue
		}
		switch {
		case f[0] == "spares":
			inSpares = true
			continue
		case f[0] == "logs" || f[0] == "cache" || f[0] == "special" || f[0] == "dedup":
			inSpares = false
			continue
		case strings.HasPrefix(f[0], "mirror-") || strings.HasPrefix(f[0], "raidz") || strings.HasPrefix(f[0], "draid"):
			inSpares = false
			if pool.Layout == "" {
				pool.Layout = strings.SplitN(f[0], "-", 2)[0]
			}
			continue
		case strings.HasPrefix(f[0], "replacing-") || strings.HasPrefix(f[0], "spare-"):
			continue
		}

		if inSpares && len(f) >= 2 {
			spState := normalizeZFSMemberState(f[1])
			pool.Members = append(pool.Members, domain.PoolMember{
				Name:  filepath.Base(f[0]),
				Path:  f[0],
				State: spState,
			})
			if spState != "spare" && spState != "online" {
				problems = append(problems, fmt.Sprintf("ZFS spare %s in pool %s is %s", filepath.Base(f[0]), pool.Name, spState))
			}
			continue
		}

		if len(f) < 5 {
			continue
		}
		rErr := parseZFSCount(f[2])
		wErr := parseZFSCount(f[3])
		cErr := parseZFSCount(f[4])
		mState := normalizeZFSMemberState(f[1])
		pool.Members = append(pool.Members, domain.PoolMember{
			Name:     filepath.Base(f[0]),
			Path:     f[0],
			State:    mState,
			ReadErr:  rErr,
			WriteErr: wErr,
			CksumErr: cErr,
		})
		if mState != "online" || rErr+wErr+cErr > 0 {
			problems = append(problems, fmt.Sprintf("ZFS member %s in pool %s is %s (R:%d W:%d C:%d)",
				filepath.Base(f[0]), pool.Name, mState, rErr, wErr, cErr))
			if pool.State == "online" {
				pool.State = "degraded"
			}
		}
	}
	return problems
}

func normalizeZFSMemberState(raw string) string {
	switch strings.ToUpper(raw) {
	case "ONLINE":
		return "online"
	case "DEGRADED":
		return "degraded"
	case "FAULTED", "UNAVAIL", "REMOVED":
		return "faulted"
	case "OFFLINE":
		return "offline"
	case "AVAIL":
		return "spare"
	default:
		return strings.ToLower(raw)
	}
}

func parseZFSCount(s string) int64 {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if len(s) < 2 {
		return 0
	}
	mult := float64(1)
	switch s[len(s)-1] {
	case 'K', 'k':
		mult = 1_000
	case 'M', 'm':
		mult = 1_000_000
	case 'G', 'g':
		mult = 1_000_000_000
	default:
		return 0
	}
	v, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil {
		return 0
	}
	return int64(v * mult)
}

// btrfsMaxPlaceholders limits the members that stand for devices a filesystem
// misses. Btrfs reads how many devices there should be from the disk, where a
// damaged or made-up number can be in the billions.
const btrfsMaxPlaceholders = 256

// parseBtrfsShow parses `btrfs filesystem show` output into Btrfs domain.Pool
// entries and problems, including multi-device layouts, size/used accounting,
// and missing-device degradation detection.
func parseBtrfsShow(out string) ([]domain.Pool, []string) {
	var pools []domain.Pool
	var problems []string
	var cur *domain.Pool
	var curTotal int
	var curMissingFlag bool

	flush := func() {
		if cur == nil {
			return
		}
		listed := len(cur.Members)
		present, listedMissing := 0, 0
		for _, m := range cur.Members {
			if m.State == "faulted" {
				listedMissing++
			} else {
				present++
			}
		}
		if curMissingFlag || (curTotal > 0 && present < curTotal) {
			cur.State = "degraded"
			// Devices the output never listed get a placeholder; ones printed
			// with a MISSING marker are already members.
			unlisted := curTotal - listed
			if unlisted < 1 && listedMissing == 0 {
				unlisted = 1
			}
			for range min(unlisted, btrfsMaxPlaceholders) {
				cur.Members = append(cur.Members, domain.PoolMember{
					Name:  "missing",
					State: "faulted",
				})
			}
			if curTotal > 0 {
				problems = append(problems, fmt.Sprintf("Btrfs filesystem %s has missing devices (%d of %d present)", cur.Name, present, curTotal))
			} else {
				problems = append(problems, fmt.Sprintf("Btrfs filesystem %s has missing devices", cur.Name))
			}
		}
		devCount := curTotal
		if len(cur.Members) > devCount {
			devCount = len(cur.Members)
		}
		if devCount > 1 {
			cur.Layout = fmt.Sprintf("multi-device (%d)", devCount)
		} else {
			cur.Layout = "single"
		}
		if cur.SizeBytes > cur.UsedBytes {
			cur.FreeBytes = cur.SizeBytes - cur.UsedBytes
		}
		pools = append(pools, *cur)
		cur = nil
		curTotal = 0
		curMissingFlag = false
	}

	for _, rawLine := range strings.Split(out, "\n") {
		t := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if strings.HasPrefix(t, "Label:") {
			flush()
			label := "btrfs"
			if idx := strings.Index(t, "'"); idx >= 0 {
				rest := t[idx+1:]
				if end := strings.Index(rest, "'"); end > 0 {
					label = rest[:end]
				}
			} else if m := btrfsUUIDRe.FindStringSubmatch(t); m != nil && len(m[1]) >= 8 {
				label = "btrfs-" + m[1][:8]
			}
			cur = &domain.Pool{
				Kind:      "btrfs",
				Name:      label,
				State:     "online",
				CanScrub:  true,
				CanModify: true,
				Members:   []domain.PoolMember{},
			}
			continue
		}
		if cur == nil {
			continue
		}
		if m := btrfsTotalRe.FindStringSubmatch(t); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				curTotal = n
			}
			cur.UsedBytes = parseHumanBytes(m[2])
			continue
		}
		if m := btrfsDevidRe.FindStringSubmatch(t); m != nil {
			devSize := parseHumanBytes(m[2])
			devPath := strings.TrimSpace(m[4])
			cur.SizeBytes += devSize
			mState := "online"
			mName := filepath.Base(devPath)
			// btrfs-progs prints a gone device as "path <missing disk> MISSING"
			// or "path /dev/sdX MISSING". btrfs replace can only name such a
			// device by its devid, so that becomes the member's path.
			if strings.EqualFold(devPath, "MISSING") || strings.HasSuffix(strings.ToUpper(devPath), " MISSING") || strings.HasPrefix(devPath, "<missing") {
				mState = "faulted"
				mName = "missing (devid " + m[1] + ")"
				devPath = m[1]
				curMissingFlag = true
			}
			cur.Members = append(cur.Members, domain.PoolMember{
				Name:  mName,
				Path:  devPath,
				State: mState,
			})
			continue
		}
		if strings.Contains(t, "Some devices missing") {
			curMissingFlag = true
		}
	}
	flush()
	return pools, problems
}

// assignBtrfsMountpoints fills in each Btrfs pool's mountpoint from
// `findmnt -rn -t btrfs -o SOURCE,TARGET`, matching a mount's source device
// ("/dev/sdb" or "/dev/sdb[/subvol]") to a pool member. Btrfs device add and
// replace operate on a mounted path, so planning must not guess /mnt/<label>.
func assignBtrfsMountpoints(pools []domain.Pool, findmntOut string) {
	// findmnt can report a by-id link while btrfs reports its kernel path.
	devicePath := func(path string) string {
		if filepath.IsAbs(path) {
			if real, err := filepath.EvalSymlinks(path); err == nil {
				return real
			}
		}
		return path
	}
	byDev := map[string]string{}
	for _, line := range strings.Split(findmntOut, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		src, target := f[0], unescapeFindmnt(f[1])
		if i := strings.IndexByte(src, '['); i > 0 {
			src = src[:i]
		}
		src = devicePath(unescapeFindmnt(src))
		// Prefer the shortest mount path (the top-level mount over nested
		// subvolume mounts) when a device is mounted more than once.
		if cur, ok := byDev[src]; !ok || len(target) < len(cur) {
			byDev[src] = target
		}
	}
	for i := range pools {
		if pools[i].Kind != "btrfs" || pools[i].Mountpoint != "" {
			continue
		}
		for _, m := range pools[i].Members {
			if mp, ok := byDev[devicePath(m.Path)]; ok && m.Path != "" {
				pools[i].Mountpoint = mp
				break
			}
		}
	}
}

// unescapeFindmnt decodes the \xNN escapes findmnt -r uses for spaces and
// other special characters in paths.
func unescapeFindmnt(s string) string {
	if !strings.Contains(s, `\x`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			if v, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseHumanBytes(s string) int64 {
	m := humanBytesRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil || val < 0 {
		return 0
	}
	unit := strings.ToLower(m[2])
	var mult float64 = 1
	switch unit {
	case "", "b":
		mult = 1
	case "kib":
		mult = 1024
	case "kb":
		mult = 1000
	case "mib":
		mult = 1024 * 1024
	case "mb":
		mult = 1000 * 1000
	case "gib":
		mult = 1024 * 1024 * 1024
	case "gb":
		mult = 1000 * 1000 * 1000
	case "tib":
		mult = 1024 * 1024 * 1024 * 1024
	case "tb":
		mult = 1000 * 1000 * 1000 * 1000
	case "pib":
		mult = 1024 * 1024 * 1024 * 1024 * 1024
	case "pb":
		mult = 1000 * 1000 * 1000 * 1000 * 1000
	}
	return int64(val * mult)
}

// --- Phase 2: Snapshots (ZFS & Btrfs) ---

// ListSnapshots returns a share's snapshots newest first. Scheduled retention
// keeps the first keepCount entries and deletes the rest, so the order is part
// of the contract: oldest first would delete each new snapshot and keep the
// stale ones.
func (h *LinuxHost) ListSnapshots(ctx context.Context, shareName, sharePath string) ([]domain.Snapshot, error) {
	if findTool("zfs") != "" {
		if ds, err := zfsDatasetForPath(ctx, sharePath); err == nil && ds != "" {
			// createtxg, not creation: creation has one-second resolution.
			out, _, code, err := runTool(ctx, "zfs", []string{"list", "-Hp", "-t", "snapshot", "-d", "1", "-o", "name,creation,used", "-s", "createtxg", ds}, "")
			if err == nil && code == 0 {
				return parseZFSSnapshotList(out, shareName, ds), nil
			}
		}
	}
	// Btrfs .snapshots directory fallback
	share, snapDir, err := h.btrfsSnapDir(sharePath, false)
	if err != nil {
		return []domain.Snapshot{}, nil
	}
	defer share.Close()
	defer snapDir.Close()
	entries, err := os.ReadDir(heldPath(snapDir))
	if err != nil {
		return []domain.Snapshot{}, nil
	}
	type dated struct {
		snap domain.Snapshot
		at   time.Time
	}
	list := make([]dated, 0, len(entries))
	haveBtrfs := findTool("btrfs") != ""
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		at := btrfsSnapshotTime(ctx, snapDir, de, haveBtrfs)
		ts := ""
		if !at.IsZero() {
			ts = at.UTC().Format(time.RFC3339)
		}
		list = append(list, dated{domain.Snapshot{Name: de.Name(), Share: shareName, Backend: "btrfs", CreatedAt: ts}, at})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if !list[i].at.Equal(list[j].at) {
			return list[i].at.After(list[j].at)
		}
		return list[i].snap.Name > list[j].snap.Name
	})
	out := make([]domain.Snapshot, 0, len(list))
	for _, d := range list {
		out = append(out, d.snap)
	}
	return out, nil
}

// parseZFSSnapshotList reads `zfs list -Hp -t snapshot -o name,creation,used`
// output that is sorted oldest first and returns the snapshots newest first.
func parseZFSSnapshotList(out, shareName, ds string) []domain.Snapshot {
	snaps := []domain.Snapshot{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 3 {
			continue
		}
		_, snapName, ok := strings.Cut(f[0], "@")
		if !ok {
			continue
		}
		sec, _ := strconv.ParseInt(f[1], 10, 64)
		used, _ := strconv.ParseInt(f[2], 10, 64)
		snaps = append(snaps, domain.Snapshot{
			Name: snapName, Share: shareName, Backend: "zfs", Dataset: ds,
			CreatedAt: time.Unix(sec, 0).UTC().Format(time.RFC3339), UsedBytes: used,
		})
	}
	slices.Reverse(snaps)
	return snaps
}

// parseBtrfsCreationTime finds "Creation time:" in `btrfs subvolume show`.
func parseBtrfsCreationTime(out string) (time.Time, bool) {
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || strings.TrimSpace(k) != "Creation time" {
			continue
		}
		if t, err := time.Parse("2006-01-02 15:04:05 -0700", strings.TrimSpace(v)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (h *LinuxHost) CreateSnapshot(ctx context.Context, shareName, sharePath, snapName string) (domain.Snapshot, error) {
	if !domain.SnapNameRe.MatchString(snapName) {
		return domain.Snapshot{}, fmt.Errorf("invalid snapshot name %q", snapName)
	}
	if findTool("zfs") != "" {
		if ds, err := zfsDatasetForPath(ctx, sharePath); err == nil && ds != "" {
			_, stderr, code, err := runTool(ctx, "zfs", []string{"snapshot", ds + "@" + snapName}, "")
			if err != nil || code != 0 {
				return domain.Snapshot{}, fmt.Errorf("zfs snapshot: %s", toolFailure(stderr, code, err))
			}
			return domain.Snapshot{Name: snapName, Share: shareName, Backend: "zfs", Dataset: ds, CreatedAt: time.Now().UTC().Format(time.RFC3339)}, nil
		}
	}
	if findTool("btrfs") != "" {
		share, snapDir, err := h.btrfsSnapDir(sharePath, true)
		if err != nil {
			return domain.Snapshot{}, err
		}
		defer share.Close()
		defer snapDir.Close()
		if err := snapshotSubvolume(share, snapDir, snapName); err != nil {
			return domain.Snapshot{}, fmt.Errorf("btrfs snapshot of %s to %s: %w", sharePath, filepath.Join(snapDir.Name(), snapName), err)
		}
		return domain.Snapshot{Name: snapName, Share: shareName, Backend: "btrfs", CreatedAt: time.Now().UTC().Format(time.RFC3339)}, nil
	}
	return domain.Snapshot{}, errors.New("neither ZFS dataset nor Btrfs subvolume available for " + sharePath)
}

func (h *LinuxHost) DeleteSnapshot(ctx context.Context, _, sharePath, snapName string) error {
	if !domain.SnapNameRe.MatchString(snapName) {
		return fmt.Errorf("invalid snapshot name %q", snapName)
	}
	if findTool("zfs") != "" {
		if ds, err := zfsDatasetForPath(ctx, sharePath); err == nil && ds != "" {
			_, stderr, code, err := runTool(ctx, "zfs", []string{"destroy", ds + "@" + snapName}, "")
			if err != nil || code != 0 {
				return fmt.Errorf("zfs destroy: %s", toolFailure(stderr, code, err))
			}
			return nil
		}
	}
	if findTool("btrfs") != "" {
		share, snapDir, err := h.btrfsSnapDir(sharePath, false)
		if err != nil {
			return err
		}
		defer share.Close()
		defer snapDir.Close()
		if err := destroySubvolume(snapDir, snapName); err != nil {
			return fmt.Errorf("btrfs subvolume delete: %s: %w", filepath.Join(snapDir.Name(), snapName), err)
		}
		return nil
	}
	return errors.New("snapshot backend not available")
}

// zfsDatasetForPath returns the dataset whose mountpoint property is path, or
// "". The one mounted there is asked first and on its own: listing them all
// takes about half a millisecond for each, and Docker can make hundreds. The
// list is still needed for a dataset that is not mounted.
func zfsDatasetForPath(ctx context.Context, path string) (string, error) {
	clean := filepath.Clean(path)
	if mounted := zfsMountedAt(clean); mounted != "" {
		if ds, err := zfsDatasetWithMountpoint(ctx, clean, mounted); err == nil && ds != "" {
			return ds, nil
		}
	}
	return zfsDatasetWithMountpoint(ctx, clean)
}

var mountinfoFile = "/proc/self/mountinfo"

// zfsMountedAt names the dataset that is mounted at path, not above it.
func zfsMountedAt(path string) string {
	raw, err := os.ReadFile(mountinfoFile)
	if err != nil {
		return ""
	}
	ds := ""
	for _, m := range parseMountinfo(string(raw)) {
		if m.point != path {
			continue
		}
		ds = "" // a later mount covers an earlier one
		if m.fsType == "zfs" && m.root == "/" && ValidateZFSDataset(m.source) == nil {
			ds = m.source
		}
	}
	return ds
}

// zfsDatasetWithMountpoint looks through datasets, or through all of them.
func zfsDatasetWithMountpoint(ctx context.Context, clean string, datasets ...string) (string, error) {
	out, _, code, err := runTool(ctx, "zfs", append([]string{"list", "-Ho", "name,mountpoint"}, datasets...), "")
	if err != nil || code != 0 {
		return "", err
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 2 && filepath.Clean(f[1]) == clean {
			return f[0], nil
		}
	}
	return "", nil
}

// --- Phase 2: Cloud Remotes & Mirrors (rclone managed cleanly via diskyard) ---

const rcloneConfigPath = RcloneConfigPath

func (h *LinuxHost) ListCloudRemotes(ctx context.Context) ([]domain.CloudRemote, error) {
	return ReadRcloneRemotes(rcloneConfigPath)
}

var (
	sshUserRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,31}$`)
	sshHostLabelRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	zfsDatasetRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,255}$`)
	smbSourceRe    = regexp.MustCompile(`^//[A-Za-z0-9._:\[\]-]+/[^\s\x00-\x1f]+$`)
	nfsSourceRe    = regexp.MustCompile(`^[A-Za-z0-9._:\[\]-]+:/[^\s\x00-\x1f]*$`)
	mountVersRe    = regexp.MustCompile(`^(2\.0|2\.1|3|3\.0|3\.11|4|4\.0|4\.1|4\.2)$`)
	mountDigitsRe  = regexp.MustCompile(`^[0-9]{1,9}$`)
	mountIDRe      = regexp.MustCompile(`^[0-9]{1,7}$`)
	mountModeRe    = regexp.MustCompile(`^0[0-7]{3}$`)
	mountDomainRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)
	safeMountFlags = map[string]bool{
		"ro": true, "rw": true, "soft": true, "hard": true,
		"noatime": true, "nodiratime": true, "relatime": true,
		"_netdev": true, "nofail": true, "nosuid": true, "nodev": true,
		"noexec": true, "intr": true, "nolock": true, "tcp": true,
		"udp": true, "nobrl": true, "mfsymlinks": true, "defaults": true,
	}
)

// ValidateSSHHost ensures an SSH replication target is strictly [user@]hostname
// or [user@]IP, never starting with '-' (blocking ssh -oProxyCommand=... injection).
func ValidateSSHHost(raw string) error {
	if raw == "" || strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, " \t\r\n\x00;/\\|&$`'\"<>") {
		return fmt.Errorf("invalid ssh host %q", raw)
	}
	hostPart := raw
	if user, h, hasAt := strings.Cut(raw, "@"); hasAt {
		if !sshUserRe.MatchString(user) || h == "" || strings.Contains(h, "@") {
			return fmt.Errorf("invalid ssh user/host %q", raw)
		}
		hostPart = h
	}
	if strings.HasPrefix(hostPart, "-") {
		return fmt.Errorf("invalid ssh host %q", raw)
	}
	ipCand := strings.TrimSuffix(strings.TrimPrefix(hostPart, "["), "]")
	if _, err := netip.ParseAddr(ipCand); err == nil {
		return nil
	}
	if !sshHostLabelRe.MatchString(hostPart) {
		return fmt.Errorf("invalid ssh hostname %q", raw)
	}
	return nil
}

// ValidateZFSDataset ensures a ZFS dataset name is safe to pass to local or remote zfs.
func ValidateZFSDataset(ds string) error {
	if ds == "" || strings.HasPrefix(ds, "-") || strings.HasPrefix(ds, "/") || strings.HasSuffix(ds, "/") ||
		strings.Contains(ds, "..") || strings.Contains(ds, "//") || !zfsDatasetRe.MatchString(ds) {
		return fmt.Errorf("invalid ZFS dataset %q", ds)
	}
	return nil
}

// ValidateMountSource checks that a remote mount source matches safe SMB or NFS syntax.
func ValidateMountSource(proto, source string) error {
	if source == "" || strings.HasPrefix(source, "-") || strings.Contains(source, "..") || strings.ContainsAny(source, " \t\r\n\x00") {
		return fmt.Errorf("invalid remote mount source %q", source)
	}
	switch proto {
	case "smb":
		if !smbSourceRe.MatchString(source) {
			return fmt.Errorf("invalid SMB source %q (expected //host/share)", source)
		}
	case "nfs":
		if !nfsSourceRe.MatchString(source) {
			return fmt.Errorf("invalid NFS source %q (expected host:/export)", source)
		}
	default:
		return fmt.Errorf("unsupported protocol %q", proto)
	}
	return nil
}

// ValidateMountOptions filters comma-separated mount options against a strict
// allowlist (blocking credentials=/etc/shadow, suid, dev, and arbitrary flags).
func ValidateMountOptions(proto, raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.ContainsAny(raw, " \t\r\n\x00") {
		return nil, errors.New("mount options must not contain whitespace or control characters")
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, tok := range parts {
		if tok == "" {
			continue
		}
		if strings.HasPrefix(tok, "-") {
			return nil, fmt.Errorf("invalid mount option %q", tok)
		}
		if safeMountFlags[tok] {
			out = append(out, tok)
			continue
		}
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq || v == "" {
			return nil, fmt.Errorf("disallowed mount option %q", tok)
		}
		switch k {
		case "vers":
			if !mountVersRe.MatchString(v) {
				return nil, fmt.Errorf("invalid mount vers %q", v)
			}
		case "uid", "gid":
			if !mountIDRe.MatchString(v) {
				return nil, fmt.Errorf("invalid mount %s %q", k, v)
			}
		case "file_mode", "dir_mode":
			if proto != "smb" || !mountModeRe.MatchString(v) {
				return nil, fmt.Errorf("invalid mount %s %q", k, v)
			}
		case "rsize", "wsize", "timeo", "retrans", "actimeo":
			if !mountDigitsRe.MatchString(v) {
				return nil, fmt.Errorf("invalid mount %s %q", k, v)
			}
		case "iocharset":
			if v != "utf8" && v != "ascii" {
				return nil, fmt.Errorf("invalid mount iocharset %q", v)
			}
		case "cache":
			if proto != "smb" || (v != "strict" && v != "none") {
				return nil, fmt.Errorf("invalid mount cache %q", v)
			}
		case "domain", "workgroup":
			if proto != "smb" || !mountDomainRe.MatchString(v) {
				return nil, fmt.Errorf("invalid mount %s %q", k, v)
			}
		default:
			return nil, fmt.Errorf("disallowed mount option %q", tok)
		}
		out = append(out, k+"="+v)
	}
	return out, nil
}

func (h *LinuxHost) SaveCloudRemote(ctx context.Context, remote domain.CloudRemote, secrets map[string]string) error {
	return saveManagedRemote(rcloneConfigPath, remote, secrets)
}

func (h *LinuxHost) DeleteCloudRemote(ctx context.Context, name string) error {
	if !domain.RemoteNameRe.MatchString(name) {
		return fmt.Errorf("invalid remote name %q", name)
	}
	return deleteRcloneRemote(rcloneConfigPath, name)
}

// TestCloudRemote lists the top level of a saved remote, the cheapest call
// that needs working credentials, and returns rclone's own error.
func (h *LinuxHost) TestCloudRemote(ctx context.Context, name string) (string, error) {
	if !domain.RemoteNameRe.MatchString(name) {
		return "", fmt.Errorf("invalid remote name %q", name)
	}
	if findTool("rclone") == "" {
		return "", errors.New("rclone is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	args := []string{"lsd", "--config", rcloneConfigPath, "--max-depth", "1",
		"--contimeout", "20s", "--timeout", "40s", "--retries", "1", "--low-level-retries", "2", name + ":"}
	out, stderr, code, err := runTool(ctx, "rclone", args, "")
	if err != nil || code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" && err != nil {
			msg = err.Error()
		}
		if len(msg) > 2000 {
			msg = msg[len(msg)-2000:]
		}
		return "", fmt.Errorf("rclone could not reach %s: %s", name, msg)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return fmt.Sprintf("Connected to %s: %d folder(s) or bucket(s) at the top level.", name, n), nil
}

func (h *LinuxHost) ListImportableRemotes(ctx context.Context) ([]domain.CloudRemote, error) {
	src := rootRcloneConfig()
	if src == "" {
		return []domain.CloudRemote{}, nil
	}
	all, err := ReadRcloneRemotes(src)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", src, err)
	}
	have, err := ReadRcloneRemotes(rcloneConfigPath)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, r := range have {
		taken[r.Name] = true
	}
	out := make([]domain.CloudRemote, 0, len(all))
	for _, r := range all {
		if !taken[r.Name] {
			out = append(out, r)
		}
	}
	return out, nil
}

func (h *LinuxHost) ImportCloudRemotes(ctx context.Context, names []string) ([]string, error) {
	src := rootRcloneConfig()
	if src == "" {
		return nil, fmt.Errorf("root has no rclone config (looked in %s)", strings.Join(RootRcloneConfigPaths, ", "))
	}
	return ImportRcloneRemotes(src, rcloneConfigPath, names)
}

// RunCloudMirror copies the share to the remote. Copy mode (the default)
// runs rclone copy, which never deletes at the destination. Sync mode runs
// rclone sync, which deletes at the destination what is gone from the
// share, at most MaxDelete files a run. The job checks the share is really
// there (internal/jobs source guard) before it calls this.
func (h *LinuxHost) RunCloudMirror(ctx context.Context, req domain.CloudMirrorRequest, logOut io.Writer) (string, error) {
	srcPath, remoteName, destPath := req.SrcPath, req.RemoteName, req.DestPath
	if !domain.RemoteNameRe.MatchString(remoteName) {
		return "", fmt.Errorf("invalid remote %q", remoteName)
	}
	if err := domain.ValidateAbsPath(srcPath); err != nil {
		return "", err
	}
	mode := req.Mode
	if mode == "" {
		mode = domain.MirrorModeCopy
	}
	if mode != domain.MirrorModeCopy && mode != domain.MirrorModeSync {
		return "", fmt.Errorf("unknown mirror mode %q", req.Mode)
	}
	if req.MaxDelete < 0 {
		return "", errors.New("maxDelete cannot be negative")
	}
	p := findTool("rclone")
	if p == "" {
		return "", errors.New("rclone is not installed")
	}
	args := []string{mode, "--config", rcloneConfigPath, "--stats-one-line", "--stats=10s"}
	if mode == domain.MirrorModeSync {
		// Omitting the flag means unlimited deletions, even when the user chose zero.
		args = append(args, "--max-delete", strconv.Itoa(req.MaxDelete))
	}
	if req.DryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, srcPath, remoteName+":"+strings.TrimPrefix(destPath, "/"))
	done, err := h.bulkRead(ctx, logOut, "mirror")
	if err != nil {
		return "", err
	}
	defer done()
	cmd := stopGently(exec.CommandContext(ctx, p, args...))
	cmd.Stdout, cmd.Stderr = logOut, logOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rclone %s failed: %w", mode, err)
	}
	return fmt.Sprintf("Mirrored %s -> %s:%s (%s)", srcPath, remoteName, destPath, mode), nil
}

// --- Phase 2: Snapshot Replication ---

// A replication job owns exactly the snapshots it named itself:
//
//	repl-<job id>-<UTC time>     e.g. repl-3f9a1c2b4d5e6f70-20261211-020000
//
// It removes no others: not a snapshot taken by hand or by a snapshot job,
// not those of another replication job on the same dataset, and not the
// repl-<UTC time> snapshots of versions that did not name the job.
func replSnapshotStem(jobID string) string { return "repl-" + jobID + "-" }

// zfsSnapshot is one snapshot of a dataset. A snapshot keeps its guid when it
// is received, so equal guids mean the same snapshot on both sides.
type zfsSnapshot struct{ name, guid string }

// zfsOn runs zfs here, or over ssh on sshHost when one is given.
func zfsOn(ctx context.Context, sshHost string, args ...string) (string, string, int, error) {
	if sshHost != "" {
		return runTool(ctx, "ssh", append([]string{"-o", "BatchMode=yes", "--", sshHost, "zfs"}, args...), "")
	}
	return runTool(ctx, "zfs", args, "")
}

// listZFSSnapshots returns a dataset's own snapshots, oldest first. It
// reports false when the dataset can't be listed: it does not exist, or its
// host does not answer.
func listZFSSnapshots(ctx context.Context, sshHost, ds string) ([]zfsSnapshot, bool) {
	// createtxg, not creation: creation has one-second resolution.
	out, _, code, err := zfsOn(ctx, sshHost, "list", "-H", "-t", "snapshot", "-d", "1", "-o", "name,guid", "-s", "createtxg", ds)
	if err != nil || code != 0 {
		return nil, false
	}
	return parseZFSSnapshotGUIDs(out), true
}

// parseZFSSnapshotGUIDs reads `zfs list -H -t snapshot -o name,guid`.
func parseZFSSnapshotGUIDs(out string) []zfsSnapshot {
	var snaps []zfsSnapshot
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		if _, snap, ok := strings.Cut(f[0], "@"); ok && snap != "" {
			snaps = append(snaps, zfsSnapshot{name: snap, guid: f[1]})
		}
	}
	return snaps
}

func zfsSnapshotNames(snaps []zfsSnapshot) []string {
	names := make([]string, 0, len(snaps))
	for _, s := range snaps {
		names = append(names, s.name)
	}
	return names
}

func zfsSnapshotGUID(snaps []zfsSnapshot, name string) string {
	for _, s := range snaps {
		if s.name == name {
			return s.guid
		}
	}
	return ""
}

// replKeepOnCopy is how many of a job's snapshots the copy keeps.
func replKeepOnCopy(n int) int {
	switch {
	case n <= 0:
		return domain.DefaultReplicationKeepOnCopy
	case n > domain.MaxReplicationKeepOnCopy:
		return domain.MaxReplicationKeepOnCopy
	}
	return n
}

// replSnapshotsToRemove returns the snapshots named with stem, from names
// listed oldest first, that are not among the newest keepN of them and are
// not newest, the one just sent.
func replSnapshotsToRemove(names []string, stem, newest string, keepN int) []string {
	var owned []string
	for _, n := range names {
		if domain.OwnsSnapshot(stem, n) {
			owned = append(owned, n)
		}
	}
	if keepN < 1 {
		keepN = 1
	}
	var out []string
	for i, n := range owned {
		if n == newest || i >= len(owned)-keepN {
			continue
		}
		out = append(out, n)
	}
	return out
}

// pruneReplSnapshots removes, on one side, the snapshots named with stem
// other than newest and the keepN newest. One that can't be removed is
// logged and left for the next run, which looks again.
func pruneReplSnapshots(ctx context.Context, sshHost, ds, stem, newest string, keepN int, snaps []zfsSnapshot, logOut io.Writer) {
	for _, name := range replSnapshotsToRemove(zfsSnapshotNames(snaps), stem, newest, keepN) {
		if _, stderr, code, err := zfsOn(ctx, sshHost, "destroy", ds+"@"+name); err != nil || code != 0 {
			_, _ = fmt.Fprintf(logOut, "Could not remove old replication snapshot %s@%s: %s\n", ds, name, toolFailure(stderr, code, err))
			continue
		}
		_, _ = fmt.Fprintf(logOut, "Removed old replication snapshot %s@%s\n", ds, name)
	}
}

// findLatestCommonSnapshot returns the newest snapshot name (ordered oldest->newest
// in localSnaps) that also exists in remoteSnaps, excluding currentSnap.
func findLatestCommonSnapshot(localSnaps, remoteSnaps []string, currentSnap string) string {
	remoteSet := make(map[string]bool, len(remoteSnaps))
	for _, s := range remoteSnaps {
		remoteSet[s] = true
	}
	for i := len(localSnaps) - 1; i >= 0; i-- {
		s := localSnaps[i]
		if s == currentSnap {
			continue
		}
		if remoteSet[s] {
			return s
		}
	}
	return ""
}

// zfsReceiveArgs builds the `zfs receive` command line. An incremental stream
// is received with -F: the copy shares a snapshot with the source, and merely
// reading a file in it (atime) counts as "modified since most recent
// snapshot", which makes a plain receive refuse every later run. -F rolls the
// copy back to that snapshot first. A full stream never gets -F, so a target
// that names an existing dataset is refused, not overwritten.
func zfsReceiveArgs(target string, incremental bool) []string {
	if incremental {
		return []string{"receive", "-F", target}
	}
	return []string{"receive", target}
}

// lockedWriter lets two running commands share one log.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// ValidateBtrfsTargetDir ensures a local or remote Btrfs receive directory is
// a clean, non-root absolute path containing no shell metacharacters or traversal.
func ValidateBtrfsTargetDir(dir string) error {
	if err := domain.ValidateAbsPath(dir); err != nil {
		return fmt.Errorf("invalid Btrfs target directory %q: %w", dir, err)
	}
	if dir == "/" {
		return errors.New("Btrfs target directory cannot be /")
	}
	if strings.Contains(dir, "..") || strings.ContainsAny(dir, " \t\r\n\x00;\\|&$`'\"<>?*[](){}#~!") {
		return fmt.Errorf("invalid Btrfs target directory %q", dir)
	}
	return nil
}

// selectBtrfsParentSnapshot returns the newest snapshot name (ordered oldest->newest
// in localSnaps) that also exists in remoteSnaps, excluding currentSnap.
func selectBtrfsParentSnapshot(localSnaps, remoteSnaps []string, currentSnap string) string {
	return findLatestCommonSnapshot(localSnaps, remoteSnaps, currentSnap)
}

// parseBtrfsRemoteSnapshots extracts valid snapshot directory names from `ls -1` output.
func parseBtrfsRemoteSnapshots(out string) []string {
	var snaps []string
	for _, rawLine := range strings.Split(strings.TrimSpace(out), "\n") {
		name := strings.TrimSpace(rawLine)
		if name != "" && domain.SnapNameRe.MatchString(name) {
			snaps = append(snaps, name)
		}
	}
	return snaps
}

// buildBtrfsSendArgs constructs the argument list for `btrfs send [-p <parent>] <snap>`.
func buildBtrfsSendArgs(snapDir, parentSnap, snapName string) []string {
	snapPath := filepath.Join(snapDir, snapName)
	if parentSnap != "" {
		return []string{"send", "-p", filepath.Join(snapDir, parentSnap), snapPath}
	}
	return []string{"send", snapPath}
}

// buildBtrfsReceiveCommand constructs the binary and arguments for receiving a
// Btrfs stream locally (`btrfs receive --chroot <targetDir>`) or over SSH
// (`ssh -o BatchMode=yes -- <sshHost> btrfs receive <targetDir>`). Receive
// works by full path for as long as the stream takes. With --chroot these
// paths start at the target, so a link that takes the place of a folder above
// it leads nowhere else.
func buildBtrfsReceiveCommand(btrfsBin, sshBin, targetDir, sshHost string) (string, []string, error) {
	if sshHost != "" {
		if sshBin == "" {
			return "", nil, errors.New("ssh is not installed")
		}
		return sshBin, []string{"-o", "BatchMode=yes", "--", sshHost, "btrfs", "receive", targetDir}, nil
	}
	if btrfsBin == "" {
		return "", nil, errors.New("btrfs is not installed")
	}
	return btrfsBin, []string{"receive", "--chroot", targetDir}, nil
}

// listLocalBtrfsSnapshots lists snapshot directories in dir ordered oldest-first.
func listLocalBtrfsSnapshots(ctx context.Context, dir *os.File) []string {
	entries, err := os.ReadDir(heldPath(dir))
	if err != nil {
		return nil
	}
	type dated struct {
		name string
		at   time.Time
	}
	haveBtrfs := findTool("btrfs") != ""
	items := make([]dated, 0, len(entries))
	for _, de := range entries {
		if !de.IsDir() || !domain.SnapNameRe.MatchString(de.Name()) {
			continue
		}
		items = append(items, dated{name: de.Name(), at: btrfsSnapshotTime(ctx, dir, de, haveBtrfs)})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].at.Equal(items[j].at) {
			return items[i].at.Before(items[j].at)
		}
		return items[i].name < items[j].name
	})
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.name)
	}
	return out
}

// btrfsTarget is the folder a replication copies to: dir on sshHost, or here
// when sshHost is empty, and then held.
type btrfsTarget struct {
	sshHost, dir string
	held         *os.File
}

func listTargetBtrfsSnapshots(ctx context.Context, target btrfsTarget) ([]string, bool) {
	if target.sshHost != "" {
		out, _, code, err := runTool(ctx, "ssh", []string{"-o", "BatchMode=yes", "--", target.sshHost, "ls", "-1", target.dir}, "")
		if err != nil || code != 0 {
			return nil, false
		}
		return parseBtrfsRemoteSnapshots(out), true
	}
	entries, err := os.ReadDir(heldPath(target.held))
	if err != nil {
		return nil, false
	}
	var out []string
	for _, de := range entries {
		if de.IsDir() && domain.SnapNameRe.MatchString(de.Name()) {
			out = append(out, de.Name())
		}
	}
	return out, true
}

// pruneLocalBtrfsReplSnapshots removes the job's snapshots on the share
// except keep, the newest, which the next run sends against.
func pruneLocalBtrfsReplSnapshots(snapDir *os.File, stem, keep string, snaps []string, logOut io.Writer) {
	for _, name := range replSnapshotsToRemove(snaps, stem, keep, 1) {
		full := filepath.Join(snapDir.Name(), name)
		if err := destroySubvolume(snapDir, name); err != nil {
			_, _ = fmt.Fprintf(logOut, "Could not remove old Btrfs replication snapshot %s: %v\n", full, err)
			continue
		}
		_, _ = fmt.Fprintf(logOut, "Removed old Btrfs replication snapshot %s\n", full)
	}
}

// pruneTargetBtrfsReplSnapshots removes the job's older snapshots from the
// copy, keeping the keepN newest and always newest, the one just sent, which
// the next run sends against. The names carry the time, so sorted they are
// oldest first.
func pruneTargetBtrfsReplSnapshots(ctx context.Context, target btrfsTarget, stem, newest string, keepN int, snaps []string, logOut io.Writer) {
	sorted := slices.Clone(snaps)
	slices.Sort(sorted)
	for _, name := range replSnapshotsToRemove(sorted, stem, newest, keepN) {
		deleteTargetBtrfsSubvolume(ctx, target, name, logOut)
	}
}

// deleteTargetBtrfsSubvolume removes one of the job's subvolumes on the copy.
// Names are checked against SnapNameRe, and target.dir against
// ValidateBtrfsTargetDir, so the ssh command line carries no shell
// metacharacters.
func deleteTargetBtrfsSubvolume(ctx context.Context, target btrfsTarget, name string, logOut io.Writer) {
	if !domain.SnapNameRe.MatchString(name) {
		return
	}
	full := path.Join(target.dir, name)
	var stderr string
	var code int
	var err error
	if target.sshHost != "" {
		_, stderr, code, err = runTool(ctx, "ssh", []string{"-o", "BatchMode=yes", "--", target.sshHost, "btrfs", "subvolume", "delete", full}, "")
	} else {
		err = destroySubvolume(target.held, name)
	}
	if err != nil || code != 0 {
		_, _ = fmt.Fprintf(logOut, "Could not remove Btrfs replication snapshot %s on the copy: %s\n", full, toolFailure(stderr, code, err))
		return
	}
	_, _ = fmt.Fprintf(logOut, "Removed Btrfs replication snapshot %s on the copy\n", full)
}

// checkShareRoots wants real, the path without links that is about to be
// opened, to be a share root or inside one.
func (h *LinuxHost) checkShareRoots(name, real string) error {
	// insideRealRoots takes only what is below a root.
	if len(h.ShareRoots) > 0 && !insideRealRoots(h.ShareRoots, filepath.Join(real, ".snapshots")) {
		return fmt.Errorf("%s is outside allowed share roots", name)
	}
	return nil
}

// btrfsSnapDir opens the share's folder and its .snapshots, which it makes
// when create is set. The caller closes both.
// Share users can write to the share, so .snapshots may have been planted as
// a symlink; btrfs run as root would then create or delete subvolumes
// wherever it points. Anything but a real directory is refused.
func (h *LinuxHost) btrfsSnapDir(sharePath string, create bool) (share, snapDir *os.File, err error) {
	path := filepath.Join(sharePath, ".snapshots")
	real, err := filepath.EvalSymlinks(sharePath)
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot dir %s: %w", path, err)
	}
	if err := h.checkShareRoots(sharePath, real); err != nil {
		return nil, nil, err
	}
	share, err = holdDir(real, sharePath)
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot dir %s: %w", path, err)
	}
	if create {
		if err := unix.Mkdirat(int(share.Fd()), ".snapshots", 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			_ = share.Close()
			return nil, nil, fmt.Errorf("create snapshot dir %s: %w", path, &os.PathError{Op: "mkdir", Path: path, Err: err})
		}
	}
	snapDir, err = holdSubdir(share, ".snapshots")
	if err != nil {
		_ = share.Close()
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return nil, nil, fmt.Errorf("snapshot dir %s is not a plain directory (symlinks are refused)", path)
		}
		return nil, nil, fmt.Errorf("snapshot dir %s: %w", path, err)
	}
	return share, snapDir, nil
}

// holdBtrfsTarget opens the folder a local replication copies to and makes
// what is missing of its path.
func (h *LinuxHost) holdBtrfsTarget(dir string) (*os.File, error) {
	real, err := RealPath(dir)
	if err != nil {
		return nil, err
	}
	if err := h.checkShareRoots(dir, real); err != nil {
		return nil, err
	}
	fd, err := walkDirNoFollow(real, unix.O_RDONLY, 0o755)
	if err != nil {
		return nil, &os.PathError{Op: "mkdir", Path: dir, Err: err}
	}
	return os.NewFile(uintptr(fd), dir), nil
}

func (h *LinuxHost) runBtrfsReplication(ctx context.Context, jobID, sharePath, targetDir, sshHost string, keepOnCopy int, logOut io.Writer) (string, error) {
	if err := ValidateBtrfsTargetDir(targetDir); err != nil {
		return "", err
	}
	btrfsBin := findTool("btrfs")
	if btrfsBin == "" {
		return "", errors.New("btrfs is not installed")
	}
	share, snapDir, err := h.btrfsSnapDir(sharePath, true)
	if err != nil {
		return "", err
	}
	defer share.Close()
	defer snapDir.Close()

	stem := "repl-"
	if jobID != "" {
		stem = replSnapshotStem(jobID)
	}
	snapName := stem + time.Now().UTC().Format(domain.SnapTimeLayout)
	snapPath := filepath.Join(snapDir.Name(), snapName)
	if err := snapshotSubvolume(share, snapDir, snapName); err != nil {
		return "", fmt.Errorf("btrfs snapshot of %s to %s: %w", sharePath, snapPath, err)
	}
	_, _ = fmt.Fprintf(logOut, "Created read-only Btrfs snapshot %s for replication to %s\n", snapPath, targetDir)

	// Closed after the clean-up below, which works in it.
	target := btrfsTarget{sshHost: sshHost, dir: targetDir}
	defer func() {
		if target.held != nil {
			_ = target.held.Close()
		}
	}()

	// A snapshot that did not reach the copy must not stay behind: the target
	// may hold a partly received subvolume of the same name, and the next run
	// would pick that pair as the common parent and fail for good.
	// The copy keeps a history of the job's snapshots, so a partly received
	// one must go too, or it would stay among them. Its name is this run's
	// own; it is removed only if the copy did not have it before the run.
	succeeded := false
	remoteListedBefore := false
	var remoteBefore []string
	defer func() {
		if succeeded {
			return
		}
		cleanupCtx := context.WithoutCancel(ctx)
		if remoteListedBefore && !slices.Contains(remoteBefore, snapName) {
			if after, ok := listTargetBtrfsSnapshots(cleanupCtx, target); ok && slices.Contains(after, snapName) {
				deleteTargetBtrfsSubvolume(cleanupCtx, target, snapName, logOut)
			}
		}
		if err := destroySubvolume(snapDir, snapName); err != nil {
			_, _ = fmt.Fprintf(logOut, "Could not remove unsent Btrfs snapshot %s: %v\n", snapPath, err)
			return
		}
		_, _ = fmt.Fprintf(logOut, "Removed unsent Btrfs snapshot %s\n", snapPath)
	}()

	if sshHost == "" {
		if target.held, err = h.holdBtrfsTarget(targetDir); err != nil {
			return "", fmt.Errorf("prepare target dir %s: %w", targetDir, err)
		}
	}

	localSnaps := listLocalBtrfsSnapshots(ctx, snapDir)
	remoteSnaps, remoteOK := listTargetBtrfsSnapshots(ctx, target)
	remoteBefore, remoteListedBefore = remoteSnaps, remoteOK
	parentSnap := ""
	if remoteOK {
		parentSnap = selectBtrfsParentSnapshot(localSnaps, remoteSnaps, snapName)
	}

	sendArgs := buildBtrfsSendArgs(heldArg(0), parentSnap, snapName)
	if parentSnap != "" {
		_, _ = fmt.Fprintf(logOut, "Sending incremental Btrfs stream from %s to %s\n", parentSnap, snapName)
	} else {
		_, _ = fmt.Fprintf(logOut, "No common Btrfs snapshot on %s; sending initial full stream %s\n", targetDir, snapName)
	}
	sendCmd := stopGently(exec.CommandContext(ctx, btrfsBin, sendArgs...))
	sendCmd.ExtraFiles = []*os.File{snapDir}

	recvDir := targetDir
	var recvHeld []*os.File
	if target.held != nil {
		recvDir, recvHeld = heldArg(0), []*os.File{target.held}
	}
	recvProg, recvArgs, err := buildBtrfsReceiveCommand(btrfsBin, findTool("ssh"), recvDir, sshHost)
	if err != nil {
		return "", err
	}
	recvCmd := stopGently(exec.CommandContext(ctx, recvProg, recvArgs...))
	recvCmd.ExtraFiles = recvHeld

	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
	log := &lockedWriter{w: logOut}
	var sendTail, recvTail tailBuffer
	sendOut := &heldNamesWriter{w: io.MultiWriter(log, &sendTail), names: heldNames(sendCmd.ExtraFiles)}
	recvOut := &heldNamesWriter{w: io.MultiWriter(log, &recvTail), names: heldNames(recvCmd.ExtraFiles)}
	sendCmd.Stdout = pw
	sendCmd.Stderr = sendOut
	recvCmd.Stdin = pr
	recvCmd.Stdout = recvOut
	recvCmd.Stderr = recvOut

	if err := recvCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return "", err
	}
	if err := sendCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = recvCmd.Process.Kill()
		_ = recvCmd.Wait()
		return "", err
	}
	_ = pw.Close()
	_ = pr.Close()
	sendErr := sendCmd.Wait()
	recvErr := recvCmd.Wait()
	sendOut.flush()
	recvOut.flush()
	switch {
	case sendErr != nil && recvErr != nil:
		// receive usually fails only because the stream broke off.
		return "", fmt.Errorf("btrfs send: %w: %s; btrfs receive: %v: %s", sendErr, sendTail.String(), recvErr, recvTail.String())
	case recvErr != nil:
		return "", fmt.Errorf("btrfs receive: %w: %s", recvErr, recvTail.String())
	case sendErr != nil:
		return "", fmt.Errorf("btrfs send: %w: %s", sendErr, sendTail.String())
	}
	succeeded = true

	if jobID != "" {
		if postRemote, ok := listTargetBtrfsSnapshots(ctx, target); ok && slices.Contains(postRemote, snapName) {
			pruneLocalBtrfsReplSnapshots(snapDir, stem, snapName, listLocalBtrfsSnapshots(ctx, snapDir), logOut)
			pruneTargetBtrfsReplSnapshots(ctx, target, stem, snapName, replKeepOnCopy(keepOnCopy), postRemote, logOut)
		}
	}

	if parentSnap != "" {
		return fmt.Sprintf("Replicated incrementally (btrfs) %s..%s -> %s", parentSnap, snapName, targetDir), nil
	}
	return fmt.Sprintf("Replicated full (btrfs) %s -> %s", snapName, targetDir), nil
}

// RunReplication sends the dataset or Btrfs subvolume mounted at sharePath to
// target using zfs send|receive (preferred when a ZFS dataset is mounted) or
// incremental btrfs send [-p parent]|receive (when Btrfs is mounted).
func (h *LinuxHost) RunReplication(ctx context.Context, jobID, sharePath, target, sshHost string, keepOnCopy int, logOut io.Writer) (string, error) {
	if sshHost != "" {
		if err := ValidateSSHHost(sshHost); err != nil {
			return "", err
		}
	}
	if err := domain.ValidateAbsPath(sharePath); err != nil {
		return "", err
	}
	if logOut == nil {
		logOut = io.Discard
	}
	done, err := h.bulkRead(ctx, logOut, "replication")
	if err != nil {
		return "", err
	}
	defer done()
	ds := ""
	if findTool("zfs") != "" {
		ds, _ = zfsDatasetForPath(ctx, sharePath)
	}
	if ds == "" {
		if findTool("btrfs") != "" && isBtrfsSubvolume(ctx, sharePath) {
			return h.runBtrfsReplication(ctx, jobID, sharePath, target, sshHost, keepOnCopy, logOut)
		}
		if err := ValidateZFSDataset(target); err != nil {
			return "", err
		}
		return "", fmt.Errorf("no ZFS dataset or Btrfs subvolume mounted at %s", sharePath)
	}
	if err := ValidateZFSDataset(target); err != nil {
		return "", err
	}
	if err := ValidateZFSDataset(ds); err != nil {
		return "", err
	}
	if jobID == "" {
		return "", errors.New("replication needs the id of its job to name its snapshots")
	}
	stem := replSnapshotStem(jobID)
	snapName := stem + time.Now().UTC().Format(domain.SnapTimeLayout)
	if _, err := h.CreateSnapshot(ctx, filepath.Base(sharePath), sharePath, snapName); err != nil {
		return "", err
	}
	_, _ = fmt.Fprintf(logOut, "Created snapshot %s@%s for replication to %s\n", ds, snapName, target)

	// Discover latest common snapshot on local + destination for incremental send.
	localSnaps, localOK := listZFSSnapshots(ctx, "", ds)
	remoteSnaps, remoteOK := listZFSSnapshots(ctx, sshHost, target)
	baseSnap := ""
	if localOK && remoteOK {
		baseSnap = findLatestCommonSnapshot(zfsSnapshotNames(localSnaps), zfsSnapshotNames(remoteSnaps), snapName)
	}

	zfsBin := findTool("zfs")
	var sendCmd *toolCmd
	if baseSnap != "" {
		_, _ = fmt.Fprintf(logOut, "Sending incremental stream from %s@%s to %s@%s\n", ds, baseSnap, ds, snapName)
		sendCmd = stopGently(exec.CommandContext(ctx, zfsBin, "send", "-i", ds+"@"+baseSnap, ds+"@"+snapName))
	} else {
		_, _ = fmt.Fprintf(logOut, "No common snapshot on %s; sending initial full stream %s@%s\n", target, ds, snapName)
		sendCmd = stopGently(exec.CommandContext(ctx, zfsBin, "send", ds+"@"+snapName))
	}

	var recvCmd *toolCmd
	if sshHost != "" {
		sshBin := findTool("ssh")
		if sshBin == "" {
			return "", errors.New("ssh is not installed")
		}
		recvCmd = stopGently(exec.CommandContext(ctx, sshBin, append([]string{"-o", "BatchMode=yes", "--", sshHost, "zfs"}, zfsReceiveArgs(target, baseSnap != "")...)...))
	} else {
		recvCmd = stopGently(exec.CommandContext(ctx, zfsBin, zfsReceiveArgs(target, baseSnap != "")...))
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
	// Both commands write to the log at once, and each keeps its own last
	// words for the error message.
	log := &lockedWriter{w: logOut}
	var sendTail, recvTail tailBuffer
	recvOut := io.MultiWriter(log, &recvTail)
	sendCmd.Stdout = pw
	sendCmd.Stderr = io.MultiWriter(log, &sendTail)
	recvCmd.Stdin = pr
	recvCmd.Stdout = recvOut
	recvCmd.Stderr = recvOut

	if err := recvCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return "", err
	}
	if err := sendCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = recvCmd.Process.Kill()
		_ = recvCmd.Wait()
		return "", err
	}
	_ = pw.Close()
	_ = pr.Close()
	sendErr := sendCmd.Wait()
	recvErr := recvCmd.Wait()
	// A receive that stops early kills the send with a broken pipe, so the
	// receive's error is the one that says what went wrong.
	if recvErr != nil {
		return "", fmt.Errorf("zfs receive: %w: %s", recvErr, recvTail.String())
	}
	if sendErr != nil {
		return "", fmt.Errorf("zfs send: %w: %s", sendErr, sendTail.String())
	}

	// The new snapshot is what the next run starts from, so the job's older
	// ones can go from the share, and from the copy those beyond keepOnCopy,
	// but only once the new one is seen on the copy: until then the previous
	// one is the only snapshot both sides share.
	localSnaps, localOK = listZFSSnapshots(ctx, "", ds)
	remoteSnaps, remoteOK = listZFSSnapshots(ctx, sshHost, target)
	if !localOK || !remoteOK {
		_, _ = fmt.Fprintf(logOut, "Could not list the snapshots of %s and %s after the run; keeping the older replication snapshots until the next run\n", ds, target)
	} else if guid := zfsSnapshotGUID(localSnaps, snapName); guid == "" || guid != zfsSnapshotGUID(remoteSnaps, snapName) {
		return "", fmt.Errorf("zfs receive reported no error, but %s@%s is not on %s; the older replication snapshots were kept", ds, snapName, target)
	} else {
		// The share keeps only what the next run starts from; the copy keeps
		// a history to roll back to.
		pruneReplSnapshots(ctx, "", ds, stem, snapName, 1, localSnaps, logOut)
		pruneReplSnapshots(ctx, sshHost, target, stem, snapName, replKeepOnCopy(keepOnCopy), remoteSnaps, logOut)
	}
	if baseSnap != "" {
		return fmt.Sprintf("Replicated incrementally %s@%s..%s -> %s", ds, baseSnap, snapName, target), nil
	}
	return fmt.Sprintf("Replicated full %s@%s -> %s", ds, snapName, target), nil
}

// --- Phase 3: Remote Mounts (SMB / NFS) ---

// runDir is a variable for the tests. Only root can change anything in it.
var runDir = "/run/diskyard"

// shareTypes are the filesystem types of shares of other machines.
var shareTypes = []string{"cifs", "smb3", "nfs", "nfs4"}

// holdMountpoint opens the folder a share is mounted on and makes what is
// missing of its path.
func (h *LinuxHost) holdMountpoint(mountpoint string) (*os.File, error) {
	parent, err := RealPath(filepath.Dir(mountpoint))
	if err != nil {
		return nil, err
	}
	real := filepath.Join(parent, filepath.Base(mountpoint))
	if err := h.checkShareRoots(mountpoint, real); err != nil {
		return nil, err
	}
	fd, err := walkDirNoFollow(real, unix.O_PATH, 0o755)
	if err != nil {
		// mount follows a link to wherever it leads.
		if fi, lerr := os.Lstat(real); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a link, not a folder: choose another folder", mountpoint)
		}
		return nil, &os.PathError{Op: "mkdir", Path: mountpoint, Err: err}
	}
	return os.NewFile(uintptr(fd), mountpoint), nil
}

func (h *LinuxHost) MountRemote(ctx context.Context, m domain.RemoteMount, password string) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if err := ValidateMountSource(m.Protocol, m.Source); err != nil {
		return err
	}
	extraOpts, err := ValidateMountOptions(m.Protocol, m.Options)
	if err != nil {
		return err
	}
	if strings.ContainsAny(m.Username, "\x00\r\n") || strings.ContainsAny(password, "\x00\r\n") {
		return errors.New("mount credentials must not contain control characters")
	}
	// One whose server went away would keep whoever opens the folder waiting,
	// and with that server back there would be two on top of each other.
	if folder, types, err := mountedBelow(m.Mountpoint); err == nil && len(types) > 0 && slices.Contains(shareTypes, types[len(types)-1]) {
		return fmt.Errorf("a share of another machine is mounted on %s already", folder)
	}
	dir, err := h.holdMountpoint(m.Mountpoint)
	if err != nil {
		return err
	}
	defer dir.Close()
	var args []string
	if m.Protocol == "smb" {
		opts := []string{"vers=3.0", "nosuid", "nodev"}
		if m.Username != "" {
			credPath := filepath.Join(runDir, "cred-"+m.ID)
			_ = os.MkdirAll(runDir, 0o750)
			if err := writeAtomic(credPath, []byte(fmt.Sprintf("username=%s\npassword=%s\n", m.Username, password)), 0o600); err != nil {
				return fmt.Errorf("write smb credentials: %w", err)
			}
			// Only mount reads it.
			defer os.Remove(credPath)
			opts = append(opts, "credentials="+credPath)
		} else {
			opts = append(opts, "guest")
		}
		opts = append(opts, extraOpts...)
		args = []string{"-t", "cifs", "-o", strings.Join(opts, ","), "--", m.Source}
	} else {
		opts := []string{"_netdev", "nosuid", "nodev"}
		if len(extraOpts) > 0 {
			opts = append(opts, extraOpts...)
		}
		args = []string{"-t", "nfs", "-o", strings.Join(opts, ","), "--", m.Source}
	}
	return mountOnHeld(ctx, args, dir)
}

// mountOnHeld runs mount with args and has what it mounts appear on the folder
// open as dir. mount looks a path up again for itself, and whoever may rename
// a folder above it can have put a link to anywhere in its place by then. So
// mount gets a folder that is out of everyone's reach, and the kernel moves
// the result onto the open one.
func mountOnHeld(ctx context.Context, args []string, dir *os.File) error {
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		return err
	}
	at, err := os.MkdirTemp(runDir, "mount-")
	if err != nil {
		return err
	}
	defer leaveMountDir(ctx, at)
	_, stderr, code, err := runTool(ctx, "mount", append(args, at), "")
	if err != nil || code != 0 {
		return fmt.Errorf("mount failed: %s", strings.ReplaceAll(toolFailure(stderr, code, err), at, dir.Name()))
	}
	if _, types, err := mountsAt(at); err != nil {
		return fmt.Errorf("mount failed: cannot tell what is mounted: %w", err)
	} else if len(types) == 0 {
		return errors.New("mount failed: it reported no error, but nothing is mounted")
	}
	if err := copyMount(at, dir); err != nil {
		return fmt.Errorf("mount failed: %s: %w", dir.Name(), err)
	}
	return nil
}

// copyMount puts what is mounted on the folder from on the open folder onto
// too. It is a variable for the tests, which have nothing mounted.
var copyMount = func(from string, onto *os.File) error {
	tree, err := unix.OpenTree(unix.AT_FDCWD, from, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("open_tree: %w", err)
	}
	defer unix.Close(tree)
	if err := unix.MoveMount(tree, "", int(onto.Fd()), "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH); err != nil {
		return fmt.Errorf("move_mount: %w", err)
	}
	return nil
}

// leaveMountDir removes the folder at and what is mounted there. A mount that
// was stopped can leave a helper at work, which mounts something later.
func leaveMountDir(ctx context.Context, at string) {
	for range 3 {
		if _, types, err := mountsAt(at); err == nil && len(types) > 0 {
			// umount also takes it off the list mount keeps in /run/mount.
			_, _, _, _ = runTool(context.WithoutCancel(ctx), "umount", []string{"-c", "-i", "-l", "--", at}, "")
			_ = unix.Unmount(at, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)
		}
		if err := os.Remove(at); err == nil || errors.Is(err, fs.ErrNotExist) {
			return
		}
	}
	log.Printf("could not remove %s", at)
}

// MountedFolder is mountpoint without links when something is mounted there,
// and "" when nothing is. It does not touch the folder itself: a share whose
// server went away answers nobody.
func MountedFolder(mountpoint string) string {
	folder, types, err := mountedBelow(mountpoint)
	if err != nil || len(types) == 0 {
		return ""
	}
	return folder
}

func (h *LinuxHost) UnmountRemote(ctx context.Context, mountpoint string) error {
	if err := domain.ValidateAbsPath(mountpoint); err != nil {
		return err
	}
	folder, stack, err := mountsAt(mountpoint)
	if err != nil {
		return fmt.Errorf("cannot tell what is mounted on %s: %w", mountpoint, err)
	}
	if len(stack) == 0 {
		return nil
	}
	if fstype := stack[len(stack)-1]; !slices.Contains(shareTypes, fstype) {
		return fmt.Errorf("%s is not a share of another machine (%s is mounted there)", mountpoint, fstype)
	}
	p := findTool("umount")
	if p == "" {
		return errors.New("umount is not installed")
	}
	// umount looks its path up again, as mount does.
	fd, err := walkDirNoFollow(filepath.Dir(folder), unix.O_PATH, 0)
	if err != nil {
		return fmt.Errorf("umount failed: %w", &os.PathError{Op: "open", Path: filepath.Dir(folder), Err: err})
	}
	parent := os.NewFile(uintptr(fd), filepath.Dir(folder))
	defer parent.Close()
	// Without -c and -i umount asks the folder and the other machine first,
	// and one that is switched off never answers.
	cmd := exec.Command(p, "-c", "-i", "--", filepath.Join(heldArg(0), filepath.Base(folder)))
	cmd.Env = []string{"LC_ALL=C", "PATH=" + toolPath}
	cmd.ExtraFiles = []*os.File{parent}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("umount failed: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// The kernel takes a share off its folder at once and then writes what is
	// unsaved. That has no end while the other machine is off, and must not be
	// cut short while it is on.
	gone := func() bool {
		_, now, err := mountsAt(mountpoint)
		return err == nil && len(now) < len(stack)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	look := time.NewTicker(time.Second)
	defer look.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				return fmt.Errorf("umount failed: %s", cmp.Or(heldNames(cmd.ExtraFiles).Replace(strings.TrimSpace(stderr.String())), err.Error()))
			}
			return nil
		case <-look.C:
			if gone() {
				return nil
			}
		case <-ctx.Done():
			if gone() {
				return nil
			}
			_ = cmd.Process.Kill()
			return fmt.Errorf("umount failed: %w", ctx.Err())
		}
	}
}

// mountTable is a variable for the tests.
var mountTable = "/proc/self/mounts"

// mountsAt is mountpoint without links, and the types of the filesystems
// mounted there, the one on top last.
func mountsAt(mountpoint string) (string, []string, error) {
	// The folder itself is looked at last: one whose server went away does
	// not answer.
	folder, types, err := mountedBelow(mountpoint)
	if err != nil || len(types) > 0 {
		return folder, types, err
	}
	if folder, err = RealPath(mountpoint); err != nil {
		return "", nil, err
	}
	types, err = mountTypes(folder)
	return folder, types, err
}

// mountedBelow is mountsAt for a mountpoint that is no link itself. It looks
// only at the folders above it.
func mountedBelow(mountpoint string) (string, []string, error) {
	dir, err := RealPath(filepath.Dir(mountpoint))
	if err != nil {
		return "", nil, err
	}
	folder := filepath.Join(dir, filepath.Base(mountpoint))
	types, err := mountTypes(folder)
	return folder, types, err
}

// mountTypes are the types of the filesystems mounted on folder, which has no
// links.
func mountTypes(folder string) (types []string, err error) {
	mounts, err := os.ReadFile(mountTable)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(mounts)) {
		if f := strings.Fields(line); len(f) > 2 && unescapeMountPath(f[1]) == folder {
			types = append(types, f[2])
		}
	}
	return types, nil
}

// DatasetMountpoint is the mountpoint property of a ZFS dataset, or "" when
// there is no such dataset.
func (h *LinuxHost) DatasetMountpoint(ctx context.Context, ds string) (string, error) {
	if err := ValidateZFSDataset(ds); err != nil {
		return "", err
	}
	out, stderr, code, err := runTool(ctx, "zfs", []string{"list", "-Ho", "mountpoint", ds}, "")
	if err != nil {
		return "", err
	}
	if code != 0 {
		if strings.Contains(stderr, "does not exist") {
			return "", nil
		}
		return "", fmt.Errorf("zfs list %s: %s", ds, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

func (h *LinuxHost) IsMounted(ctx context.Context, mountpoint string) bool {
	if findTool("mountpoint") == "" {
		return false
	}
	_, _, code, err := runTool(ctx, "mountpoint", []string{"-q", mountpoint}, "")
	return err == nil && code == 0
}

// tailBuffer keeps the last part of a command's output for its error message.
type tailBuffer struct{ b []byte }

const (
	tailShown = 600
	// tailKept leaves room for a whole credential before the part shown, so
	// that masked never shows the end of one.
	tailKept = 32 << 10
)

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailKept {
		t.b = append(t.b[:0], t.b[len(t.b)-tailKept:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return lastPart(string(t.b)) }

// masked is String with mask applied before it is cut.
func (t *tailBuffer) masked(mask func(string) string) string { return lastPart(mask(string(t.b))) }

func lastPart(s string) string { return strings.TrimSpace(s[max(0, len(s)-tailShown):]) }
