package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
)

func init() {
	// Extend allowlist for Phase 2 & 3 tools (still strictly fixed directories, no shell).
	for _, t := range []string{"restic", "rclone", "ssh", "mdadm", "pvcreate", "vgcreate", "vgextend", "lvcreate", "mount", "umount", "mountpoint", "findmnt"} {
		allowedTools[t] = true
	}
}

// --- Phase 3: Enhanced Storage Inspection (SMART + ZFS + Btrfs + mdadm + LVM) ---

func (h *LinuxHost) inspectExtraStorage(ctx context.Context, rep *domain.StorageReport) {
	// 1. SMART health with --nocheck=standby so sleeping disks are never woken.
	if findTool("smartctl") != "" {
		for i := range rep.Disks {
			d := &rep.Disks[i]
			if !domain.DevPathRe.MatchString(d.Path) {
				continue
			}
			// -i is what makes smartctl say whether the device has SMART at all.
			out, _, code, err := runTool(ctx, "smartctl", []string{"--nocheck=standby", "-j", "-i", "-H", "-A", d.Path}, "")
			if err != nil {
				continue
			}
			var temp, hours *int
			d.Health, temp, hours = parseSmartctl(out, code)
			if d.Health == "failing" {
				rep.Problems = append(rep.Problems, fmt.Sprintf("Disk %s failed SMART health check", d.Name))
			}
			if temp != nil {
				d.TempC = temp
				if *temp >= 55 {
					rep.Problems = append(rep.Problems, fmt.Sprintf("Disk %s temperature is high (%d°C)", d.Name, *temp))
				}
			}
			if hours != nil {
				d.PowerHours = hours
			}
		}
	}

	// 2. mdadm arrays from /proc/mdstat
	if raw, err := os.ReadFile("/proc/mdstat"); err == nil {
		pools, probs := parseMDStat(string(raw))
		rep.Pools = append(rep.Pools, pools...)
		rep.Problems = append(rep.Problems, probs...)
	}

	// 3. LVM volume groups via vgs --reportformat json
	if findTool("vgs") != "" {
		if out, _, code, err := runTool(ctx, "vgs", []string{"--reportformat", "json", "--units", "b", "--nosuffix", "-o", "vg_name,vg_size,vg_free"}, ""); err == nil && code == 0 {
			var parsed struct {
				Report []struct {
					VG []struct {
						Name string `json:"vg_name"`
						Size string `json:"vg_size"`
						Free string `json:"vg_free"`
					} `json:"vg"`
				} `json:"report"`
			}
			if json.Unmarshal([]byte(out), &parsed) == nil {
				for _, r := range parsed.Report {
					for _, vg := range r.VG {
						sz, _ := strconv.ParseInt(vg.Size, 10, 64)
						free, _ := strconv.ParseInt(vg.Free, 10, 64)
						rep.Pools = append(rep.Pools, domain.Pool{
							Kind: "lvm", Name: vg.Name, State: "online", Layout: "lvm",
							SizeBytes: sz, FreeBytes: free, UsedBytes: sz - free,
							Members: []domain.PoolMember{}, CanModify: true,
						})
					}
				}
			}
		}
	}

	// 4. Enrich ZFS pools with per-member status and error counts via `zpool status -P`
	if findTool("zpool") != "" {
		for i := range rep.Pools {
			if rep.Pools[i].Kind != "zfs" {
				continue
			}
			out, _, code, err := runTool(ctx, "zpool", []string{"status", "-P", rep.Pools[i].Name}, "")
			if err != nil || code != 0 {
				continue
			}
			probs := parseZPoolStatus(&rep.Pools[i], out)
			rep.Problems = append(rep.Problems, probs...)
		}
	}

	// 5. Btrfs filesystems via `btrfs filesystem show`
	if findTool("btrfs") != "" {
		if out, _, code, err := runTool(ctx, "btrfs", []string{"filesystem", "show"}, ""); err == nil && code == 0 {
			pools, probs := parseBtrfsShow(out)
			if fm, _, fcode, ferr := runTool(ctx, "findmnt", []string{"-rn", "-t", "btrfs", "-o", "SOURCE,TARGET"}, ""); ferr == nil && fcode == 0 {
				assignBtrfsMountpoints(pools, fm)
			}
			rep.Pools = append(rep.Pools, pools...)
			rep.Problems = append(rep.Problems, probs...)
		}
	}

	// 6. SnapRAID & mergerfs mixed-disk arrays
	h.inspectSnapRAIDAndMergerFS(ctx, rep)
}

// parseSmartctl turns `smartctl -j -i -H -A` output into a disk health
// (ok | failing | asleep | unknown), temperature and power-on hours.
//
// Health is "ok" only when the device itself answered a health check. Virtual
// disks, USB bridges and RAID controllers often have no SMART at all, and
// smartctl still exits 0 for them (without -i it even prints "passed": true
// for a SCSI device that lacks SMART), so a missing or unsupported status is
// "unknown", never "ok".
func parseSmartctl(out string, code int) (health string, tempC, powerHours *int) {
	// smartctl exit status 2 with --nocheck=standby: the disk is asleep.
	if code == 2 {
		return "asleep", nil, nil
	}
	var sc struct {
		SmartSupport *struct {
			Available bool `json:"available"`
		} `json:"smart_support"`
		SmartStatus *struct {
			Passed *bool `json:"passed"`
		} `json:"smart_status"`
		Temperature struct {
			Current int `json:"current"`
		} `json:"temperature"`
		PowerOnTime struct {
			Hours int `json:"hours"`
		} `json:"power_on_time"`
	}
	if json.Unmarshal([]byte(out), &sc) != nil {
		return "unknown", nil, nil
	}
	health = "unknown"
	supported := sc.SmartSupport == nil || sc.SmartSupport.Available
	if supported && sc.SmartStatus != nil && sc.SmartStatus.Passed != nil {
		if *sc.SmartStatus.Passed {
			health = "ok"
		} else {
			health = "failing"
		}
	}
	if sc.Temperature.Current > 0 {
		t := sc.Temperature.Current
		tempC = &t
	}
	if sc.PowerOnTime.Hours > 0 {
		h := sc.PowerOnTime.Hours
		powerHours = &h
	}
	return health, tempC, powerHours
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
			if strings.Contains(strings.ToLower(scan), "scrub") || strings.Contains(strings.ToLower(scan), "resilver") {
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
			for i := 0; i < unlisted; i++ {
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
			if mp, ok := byDev[m.Path]; ok && m.Path != "" {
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
	snapDir := filepath.Join(sharePath, ".snapshots")
	entries, err := os.ReadDir(snapDir)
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
		// A snapshot's directory mtime is the share's mtime when it was taken,
		// so ask Btrfs for the real creation time and only fall back to mtime.
		var at time.Time
		if haveBtrfs {
			if out, _, code, err := runTool(ctx, "btrfs", []string{"subvolume", "show", filepath.Join(snapDir, de.Name())}, ""); err == nil && code == 0 {
				at, _ = parseBtrfsCreationTime(out)
			}
		}
		if at.IsZero() {
			if info, _ := de.Info(); info != nil {
				at = info.ModTime()
			}
		}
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
				return domain.Snapshot{}, fmt.Errorf("zfs snapshot: %s %v", strings.TrimSpace(stderr), err)
			}
			return domain.Snapshot{Name: snapName, Share: shareName, Backend: "zfs", Dataset: ds, CreatedAt: time.Now().UTC().Format(time.RFC3339)}, nil
		}
	}
	if findTool("btrfs") != "" {
		snapDir, err := btrfsSnapDir(sharePath, true)
		if err != nil {
			return domain.Snapshot{}, err
		}
		dest := filepath.Join(snapDir, snapName)
		_, stderr, code, err := runTool(ctx, "btrfs", []string{"subvolume", "snapshot", "-r", sharePath, dest}, "")
		if err != nil || code != 0 {
			return domain.Snapshot{}, fmt.Errorf("btrfs snapshot: %s %v", strings.TrimSpace(stderr), err)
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
				return fmt.Errorf("zfs destroy: %s %v", strings.TrimSpace(stderr), err)
			}
			return nil
		}
	}
	if findTool("btrfs") != "" {
		snapDir, err := btrfsSnapDir(sharePath, false)
		if err != nil {
			return err
		}
		dest := filepath.Join(snapDir, snapName)
		_, stderr, code, err := runTool(ctx, "btrfs", []string{"subvolume", "delete", dest}, "")
		if err != nil || code != 0 {
			return fmt.Errorf("btrfs subvolume delete: %s %v", strings.TrimSpace(stderr), err)
		}
		return nil
	}
	return errors.New("snapshot backend not available")
}

func zfsDatasetForPath(ctx context.Context, path string) (string, error) {
	out, _, code, err := runTool(ctx, "zfs", []string{"list", "-Ho", "name,mountpoint"}, "")
	if err != nil || code != 0 {
		return "", err
	}
	clean := filepath.Clean(path)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) == 2 && filepath.Clean(f[1]) == clean {
			return f[0], nil
		}
	}
	return "", nil
}

// --- Phase 2: Cloud Remotes & Mirrors (rclone managed cleanly via diskyard) ---

const rcloneConfigPath = "/etc/diskyard/rclone.conf"

func (h *LinuxHost) ListCloudRemotes(ctx context.Context) ([]domain.CloudRemote, error) {
	if findTool("rclone") == "" || !fileExists(rcloneConfigPath) {
		return []domain.CloudRemote{}, nil
	}
	out, _, code, err := runTool(ctx, "rclone", []string{"config", "dump", "--config", rcloneConfigPath}, "")
	if err != nil || code != 0 {
		return []domain.CloudRemote{}, nil
	}
	var dump map[string]map[string]string
	if err := json.Unmarshal([]byte(out), &dump); err != nil {
		return nil, err
	}
	res := make([]domain.CloudRemote, 0, len(dump))
	for name, kv := range dump {
		res = append(res, domain.CloudRemote{
			Name:      name,
			Provider:  kv["type"],
			Endpoint:  kv["endpoint"],
			Region:    kv["region"],
			HasSecret: kv["secret_access_key"] != "" || kv["key"] != "" || kv["pass"] != "",
		})
	}
	return res, nil
}

var (
	sshUserRe       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,31}$`)
	sshHostLabelRe  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	zfsDatasetRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,255}$`)
	smbSourceRe     = regexp.MustCompile(`^//[A-Za-z0-9._:\[\]-]+/[^\s\x00-\x1f]+$`)
	nfsSourceRe     = regexp.MustCompile(`^[A-Za-z0-9._:\[\]-]+:/[^\s\x00-\x1f]*$`)
	mountVersRe     = regexp.MustCompile(`^(2\.0|2\.1|3|3\.0|3\.11|4|4\.0|4\.1|4\.2)$`)
	mountDigitsRe   = regexp.MustCompile(`^[0-9]{1,9}$`)
	mountIDRe       = regexp.MustCompile(`^[0-9]{1,7}$`)
	mountModeRe     = regexp.MustCompile(`^0[0-7]{3}$`)
	mountDomainRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)
	cloudOptionKeys = map[string]bool{
		"provider":            true,
		"access_key_id":       true,
		"account":             true,
		"endpoint":            true,
		"region":              true,
		"acl":                 true,
		"storage_class":       true,
		"location_constraint": true,
		"force_path_style":    true,
		"host":                true,
		"port":                true,
		"user":                true,
		"url":                 true,
		"vendor":              true,
		"bearer_token":        true,
		"bucket":              true,
		"hard_delete":         true,
		"chunk_size":          true,
		"upload_cutoff":       true,
		"no_check_bucket":     true,
	}
	cloudProviders = map[string]bool{
		"s3":     true,
		"b2":     true,
		"sftp":   true,
		"webdav": true,
		"local":  true,
	}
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

// ValidateCloudRemote validates rclone remote provider and option keys/values
// against a strict allowlist to block arbitrary rclone flags or command execution.
func ValidateCloudRemote(remote domain.CloudRemote) error {
	if !domain.RemoteNameRe.MatchString(remote.Name) {
		return fmt.Errorf("invalid remote name %q", remote.Name)
	}
	if !cloudProviders[remote.Provider] {
		return fmt.Errorf("unsupported cloud provider %q", remote.Provider)
	}
	for label, val := range map[string]string{"endpoint": remote.Endpoint, "region": remote.Region, "bucket": remote.Bucket} {
		if val == "" {
			continue
		}
		if strings.HasPrefix(val, "-") || strings.ContainsAny(val, "\x00\r\n") {
			return fmt.Errorf("invalid cloud remote %s %q", label, val)
		}
	}
	for k, v := range remote.Options {
		if !cloudOptionKeys[k] {
			return fmt.Errorf("disallowed cloud remote option %q", k)
		}
		if strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("invalid value for cloud remote option %q", k)
		}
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

func (h *LinuxHost) SaveCloudRemote(ctx context.Context, remote domain.CloudRemote, secret string) error {
	if err := ValidateCloudRemote(remote); err != nil {
		return err
	}
	if strings.ContainsAny(secret, "\x00\r\n") {
		return errors.New("cloud remote secret must not contain control characters")
	}
	if findTool("rclone") == "" {
		return errors.New("rclone is not installed")
	}
	_ = os.MkdirAll(filepath.Dir(rcloneConfigPath), 0o700)
	args := []string{"config", "create", "--config", rcloneConfigPath, remote.Name, remote.Provider}
	if remote.Endpoint != "" {
		args = append(args, "endpoint="+remote.Endpoint)
	}
	if remote.Region != "" {
		args = append(args, "region="+remote.Region)
	}
	for k, v := range remote.Options {
		args = append(args, k+"="+v)
	}
	if secret != "" {
		switch remote.Provider {
		case "s3":
			args = append(args, "secret_access_key="+secret)
		case "b2":
			args = append(args, "key="+secret)
		default:
			args = append(args, "pass="+secret)
		}
	}
	_, stderr, code, err := runTool(ctx, "rclone", args, "")
	if err != nil || code != 0 {
		return fmt.Errorf("rclone config create: %s %v", strings.TrimSpace(stderr), err)
	}
	_ = os.Chmod(rcloneConfigPath, 0o600)
	return nil
}

func (h *LinuxHost) DeleteCloudRemote(ctx context.Context, name string) error {
	if !domain.RemoteNameRe.MatchString(name) {
		return fmt.Errorf("invalid remote name %q", name)
	}
	if findTool("rclone") == "" {
		return errors.New("rclone is not installed")
	}
	_, stderr, code, err := runTool(ctx, "rclone", []string{"config", "delete", "--config", rcloneConfigPath, name}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("rclone config delete: %s %v", strings.TrimSpace(stderr), err)
	}
	return nil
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
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Stdout, cmd.Stderr = logOut, logOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rclone %s failed: %w", mode, err)
	}
	return fmt.Sprintf("Mirrored %s -> %s:%s (%s)", srcPath, remoteName, destPath, mode), nil
}

// --- Phase 2: Restic Backups & Side-by-Side Restore ---

func resticJobTag(jobID string) string {
	if jobID == "" {
		return "diskyard-job:default"
	}
	return "diskyard-job:" + jobID
}

func (h *LinuxHost) RunResticBackup(ctx context.Context, jobID, repo, password string, paths []string, keepDaily, keepWeekly int, logOut io.Writer) (string, error) {
	p := findTool("restic")
	if p == "" {
		return "", errors.New("restic is not installed")
	}
	tag := resticJobTag(jobID)
	env := []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "RESTIC_REPOSITORY=" + repo, "RESTIC_PASSWORD=" + password}
	args := append([]string{"backup", "--tag", tag}, paths...)
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = logOut, logOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("restic backup failed: %w", err)
	}
	if keepDaily > 0 || keepWeekly > 0 {
		// Strictly scope retention to THIS job's tag so snapshots from other jobs or tools are never deleted.
		fargs := []string{"forget", "--prune", "--tag", tag, "--group-by", "host,tags"}
		if keepDaily > 0 {
			fargs = append(fargs, "--keep-daily", strconv.Itoa(keepDaily))
		}
		if keepWeekly > 0 {
			fargs = append(fargs, "--keep-weekly", strconv.Itoa(keepWeekly))
		}
		fcmd := exec.CommandContext(ctx, p, fargs...)
		fcmd.Env = env
		fcmd.Stdout, fcmd.Stderr = logOut, logOut
		if err := fcmd.Run(); err != nil {
			return "", fmt.Errorf("restic forget failed: %w", err)
		}
	}
	return fmt.Sprintf("Backed up %d path(s) to %s (tag %s)", len(paths), repo, tag), nil
}

func (h *LinuxHost) ListBackupSnapshots(ctx context.Context, repo, password string) ([]domain.BackupSnapshot, error) {
	p := findTool("restic")
	if p == "" {
		return []domain.BackupSnapshot{}, nil
	}
	cmd := exec.CommandContext(ctx, p, "snapshots", "--json")
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "RESTIC_REPOSITORY=" + repo, "RESTIC_PASSWORD=" + password}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("restic snapshots: %w", err)
	}
	var raw []struct {
		ShortID  string   `json:"short_id"`
		ID       string   `json:"id"`
		Time     string   `json:"time"`
		Hostname string   `json:"hostname"`
		Paths    []string `json:"paths"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	res := make([]domain.BackupSnapshot, 0, len(raw))
	for _, r := range raw {
		id := r.ShortID
		if id == "" {
			id = r.ID
		}
		res = append(res, domain.BackupSnapshot{ID: id, Time: r.Time, Hostname: r.Hostname, Paths: r.Paths})
	}
	return res, nil
}

func (h *LinuxHost) RestoreBackup(ctx context.Context, req domain.BackupRestoreRequest, password string, logOut io.Writer) (string, error) {
	if err := domain.ValidateAbsPath(req.TargetDir); err != nil {
		return "", err
	}
	p := findTool("restic")
	if p == "" {
		return "", errors.New("restic is not installed")
	}
	if err := os.MkdirAll(req.TargetDir, 0o755); err != nil {
		return "", err
	}
	// Reserve a private directory even for simultaneous restores to the same parent.
	safeTarget, err := os.MkdirTemp(req.TargetDir, "diskyard-restore-"+time.Now().UTC().Format("20060102-150405")+"-")
	if err != nil {
		return "", err
	}
	args := []string{"restore", req.SnapshotID, "--target", safeTarget}
	if req.Include != "" {
		args = append(args, "--include", req.Include)
	}
	cmd := exec.CommandContext(ctx, p, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "RESTIC_REPOSITORY=" + req.Repo, "RESTIC_PASSWORD=" + password}
	var tail tailBuffer
	if logOut == nil {
		logOut = io.Discard
	}
	out := io.MultiWriter(logOut, &tail)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("restic restore failed: %w: %s", err, tail.String())
	}
	return "Restored snapshot " + req.SnapshotID + " into " + safeTarget, nil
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
			_, _ = fmt.Fprintf(logOut, "Could not remove old replication snapshot %s@%s: %s %v\n", ds, name, strings.TrimSpace(stderr), err)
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
	if strings.Contains(dir, "..") || strings.ContainsAny(dir, " \t\r\n\x00;\\|&$`'\"<>?*[](){}") {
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
// Btrfs stream locally (`btrfs receive <targetDir>`) or over SSH
// (`ssh -o BatchMode=yes -- <sshHost> btrfs receive <targetDir>`).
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
	return btrfsBin, []string{"receive", targetDir}, nil
}

// listLocalBtrfsSnapshots lists snapshot directories in dir ordered oldest-first.
func listLocalBtrfsSnapshots(ctx context.Context, dir string) []string {
	entries, err := os.ReadDir(dir)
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
		var at time.Time
		if haveBtrfs {
			if out, _, code, err := runTool(ctx, "btrfs", []string{"subvolume", "show", filepath.Join(dir, de.Name())}, ""); err == nil && code == 0 {
				at, _ = parseBtrfsCreationTime(out)
			}
		}
		if at.IsZero() {
			if info, _ := de.Info(); info != nil {
				at = info.ModTime()
			}
		}
		items = append(items, dated{name: de.Name(), at: at})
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

func listTargetBtrfsSnapshots(ctx context.Context, sshHost, targetDir string) ([]string, bool) {
	if sshHost != "" {
		out, _, code, err := runTool(ctx, "ssh", []string{"-o", "BatchMode=yes", "--", sshHost, "ls", "-1", targetDir}, "")
		if err != nil || code != 0 {
			return nil, false
		}
		return parseBtrfsRemoteSnapshots(out), true
	}
	entries, err := os.ReadDir(targetDir)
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
func pruneLocalBtrfsReplSnapshots(ctx context.Context, snapDir, stem, keep string, snaps []string, logOut io.Writer) {
	for _, name := range replSnapshotsToRemove(snaps, stem, keep, 1) {
		full := filepath.Join(snapDir, name)
		if _, stderr, code, err := runTool(ctx, "btrfs", []string{"subvolume", "delete", full}, ""); err != nil || code != 0 {
			_, _ = fmt.Fprintf(logOut, "Could not remove old Btrfs replication snapshot %s: %s %v\n", full, strings.TrimSpace(stderr), err)
			continue
		}
		_, _ = fmt.Fprintf(logOut, "Removed old Btrfs replication snapshot %s\n", full)
	}
}

// pruneTargetBtrfsReplSnapshots removes the job's older snapshots from the
// copy, keeping the keepN newest and always newest, the one just sent, which
// the next run sends against. The names carry the time, so sorted they are
// oldest first.
func pruneTargetBtrfsReplSnapshots(ctx context.Context, sshHost, targetDir, stem, newest string, keepN int, snaps []string, logOut io.Writer) {
	sorted := slices.Clone(snaps)
	slices.Sort(sorted)
	for _, name := range replSnapshotsToRemove(sorted, stem, newest, keepN) {
		deleteTargetBtrfsSubvolume(ctx, sshHost, targetDir, name, logOut)
	}
}

// deleteTargetBtrfsSubvolume removes one of the job's subvolumes on the copy.
// Names are checked against SnapNameRe, and targetDir against
// ValidateBtrfsTargetDir, so the ssh command line carries no shell
// metacharacters.
func deleteTargetBtrfsSubvolume(ctx context.Context, sshHost, targetDir, name string, logOut io.Writer) {
	if !domain.SnapNameRe.MatchString(name) {
		return
	}
	full := path.Join(targetDir, name)
	var stderr string
	var code int
	var err error
	if sshHost != "" {
		_, stderr, code, err = runTool(ctx, "ssh", []string{"-o", "BatchMode=yes", "--", sshHost, "btrfs", "subvolume", "delete", full}, "")
	} else {
		_, stderr, code, err = runTool(ctx, "btrfs", []string{"subvolume", "delete", full}, "")
	}
	if err != nil || code != 0 {
		_, _ = fmt.Fprintf(logOut, "Could not remove Btrfs replication snapshot %s on the copy: %s %v\n", full, strings.TrimSpace(stderr), err)
		return
	}
	_, _ = fmt.Fprintf(logOut, "Removed Btrfs replication snapshot %s on the copy\n", full)
}

// btrfsSnapDir returns <sharePath>/.snapshots, creating it when create is set.
// Share users can write to the share, so .snapshots may have been planted as
// a symlink; btrfs run as root would then create or delete subvolumes
// wherever it points. Anything but a real directory is refused.
func btrfsSnapDir(sharePath string, create bool) (string, error) {
	snapDir := filepath.Join(sharePath, ".snapshots")
	if create {
		if err := os.Mkdir(snapDir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("create snapshot dir %s: %w", snapDir, err)
		}
	}
	fi, err := os.Lstat(snapDir)
	if err != nil {
		return "", fmt.Errorf("snapshot dir %s: %w", snapDir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("snapshot dir %s is not a plain directory (symlinks are refused)", snapDir)
	}
	return snapDir, nil
}

func (h *LinuxHost) runBtrfsReplication(ctx context.Context, jobID, sharePath, targetDir, sshHost string, keepOnCopy int, logOut io.Writer) (string, error) {
	if err := ValidateBtrfsTargetDir(targetDir); err != nil {
		return "", err
	}
	btrfsBin := findTool("btrfs")
	if btrfsBin == "" {
		return "", errors.New("btrfs is not installed")
	}
	snapDir, err := btrfsSnapDir(sharePath, true)
	if err != nil {
		return "", err
	}

	stem := "repl-"
	if jobID != "" {
		stem = replSnapshotStem(jobID)
	}
	snapName := stem + time.Now().UTC().Format(domain.SnapTimeLayout)
	snapPath := filepath.Join(snapDir, snapName)
	if _, stderr, code, err := runTool(ctx, "btrfs", []string{"subvolume", "snapshot", "-r", sharePath, snapPath}, ""); err != nil || code != 0 {
		return "", fmt.Errorf("btrfs snapshot %s: %s %v", snapPath, strings.TrimSpace(stderr), err)
	}
	_, _ = fmt.Fprintf(logOut, "Created read-only Btrfs snapshot %s for replication to %s\n", snapPath, targetDir)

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
			if after, ok := listTargetBtrfsSnapshots(cleanupCtx, sshHost, targetDir); ok && slices.Contains(after, snapName) {
				deleteTargetBtrfsSubvolume(cleanupCtx, sshHost, targetDir, snapName, logOut)
			}
		}
		if _, stderr, code, err := runTool(cleanupCtx, "btrfs", []string{"subvolume", "delete", snapPath}, ""); err != nil || code != 0 {
			_, _ = fmt.Fprintf(logOut, "Could not remove unsent Btrfs snapshot %s: %s %v\n", snapPath, strings.TrimSpace(stderr), err)
			return
		}
		_, _ = fmt.Fprintf(logOut, "Removed unsent Btrfs snapshot %s\n", snapPath)
	}()

	if sshHost == "" {
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return "", fmt.Errorf("prepare target dir %s: %w", targetDir, err)
		}
	}

	localSnaps := listLocalBtrfsSnapshots(ctx, snapDir)
	remoteSnaps, remoteOK := listTargetBtrfsSnapshots(ctx, sshHost, targetDir)
	remoteBefore, remoteListedBefore = remoteSnaps, remoteOK
	parentSnap := ""
	if remoteOK {
		parentSnap = selectBtrfsParentSnapshot(localSnaps, remoteSnaps, snapName)
	}

	sendArgs := buildBtrfsSendArgs(snapDir, parentSnap, snapName)
	if parentSnap != "" {
		_, _ = fmt.Fprintf(logOut, "Sending incremental Btrfs stream from %s to %s\n", parentSnap, snapName)
	} else {
		_, _ = fmt.Fprintf(logOut, "No common Btrfs snapshot on %s; sending initial full stream %s\n", targetDir, snapName)
	}
	sendCmd := exec.CommandContext(ctx, btrfsBin, sendArgs...)

	recvProg, recvArgs, err := buildBtrfsReceiveCommand(btrfsBin, findTool("ssh"), targetDir, sshHost)
	if err != nil {
		return "", err
	}
	recvCmd := exec.CommandContext(ctx, recvProg, recvArgs...)

	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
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
		return "", err
	}
	_ = pw.Close()
	_ = pr.Close()
	sendErr := sendCmd.Wait()
	recvErr := recvCmd.Wait()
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
		if postRemote, ok := listTargetBtrfsSnapshots(ctx, sshHost, targetDir); ok && slices.Contains(postRemote, snapName) {
			pruneLocalBtrfsReplSnapshots(ctx, snapDir, stem, snapName, listLocalBtrfsSnapshots(ctx, snapDir), logOut)
			pruneTargetBtrfsReplSnapshots(ctx, sshHost, targetDir, stem, snapName, replKeepOnCopy(keepOnCopy), postRemote, logOut)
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
	var sendCmd *exec.Cmd
	if baseSnap != "" {
		_, _ = fmt.Fprintf(logOut, "Sending incremental stream from %s@%s to %s@%s\n", ds, baseSnap, ds, snapName)
		sendCmd = exec.CommandContext(ctx, zfsBin, "send", "-i", ds+"@"+baseSnap, ds+"@"+snapName)
	} else {
		_, _ = fmt.Fprintf(logOut, "No common snapshot on %s; sending initial full stream %s@%s\n", target, ds, snapName)
		sendCmd = exec.CommandContext(ctx, zfsBin, "send", ds+"@"+snapName)
	}

	var recvCmd *exec.Cmd
	if sshHost != "" {
		sshBin := findTool("ssh")
		if sshBin == "" {
			return "", errors.New("ssh is not installed")
		}
		recvCmd = exec.CommandContext(ctx, sshBin, append([]string{"-o", "BatchMode=yes", "--", sshHost, "zfs"}, zfsReceiveArgs(target, baseSnap != "")...)...)
	} else {
		recvCmd = exec.CommandContext(ctx, zfsBin, zfsReceiveArgs(target, baseSnap != "")...)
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
	if err := os.MkdirAll(m.Mountpoint, 0o755); err != nil {
		return err
	}
	var args []string
	if m.Protocol == "smb" {
		opts := []string{"vers=3.0", "nosuid", "nodev"}
		if m.Username != "" {
			credPath := filepath.Join("/run/diskyard", "cred-"+m.ID)
			_ = os.MkdirAll("/run/diskyard", 0o750)
			if err := writeAtomic(credPath, []byte(fmt.Sprintf("username=%s\npassword=%s\n", m.Username, password)), 0o600); err != nil {
				return fmt.Errorf("write smb credentials: %w", err)
			}
			opts = append(opts, "credentials="+credPath)
		} else {
			opts = append(opts, "guest")
		}
		opts = append(opts, extraOpts...)
		args = []string{"-t", "cifs", "-o", strings.Join(opts, ","), "--", m.Source, m.Mountpoint}
	} else {
		opts := []string{"_netdev", "nosuid", "nodev"}
		if len(extraOpts) > 0 {
			opts = append(opts, extraOpts...)
		}
		args = []string{"-t", "nfs", "-o", strings.Join(opts, ","), "--", m.Source, m.Mountpoint}
	}
	_, stderr, code, err := runTool(ctx, "mount", args, "")
	if err != nil || code != 0 {
		return fmt.Errorf("mount failed: %s %v", strings.TrimSpace(stderr), err)
	}
	return nil
}

func (h *LinuxHost) UnmountRemote(ctx context.Context, mountpoint string) error {
	if err := domain.ValidateAbsPath(mountpoint); err != nil {
		return err
	}
	// Only an explicit "not a mountpoint" is safe to treat as already detached.
	_, stderr, code, err := runTool(ctx, "mountpoint", []string{"-q", "--", mountpoint}, "")
	if err == nil && code == 32 {
		return nil
	}
	if err != nil || code != 0 {
		return fmt.Errorf("cannot verify mountpoint: %s %v", strings.TrimSpace(stderr), err)
	}
	_, stderr, code, err = runTool(ctx, "umount", []string{mountpoint}, "")
	if err != nil || code != 0 {
		return fmt.Errorf("umount failed: %s %v", strings.TrimSpace(stderr), err)
	}
	return nil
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

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 600 {
		t.b = t.b[len(t.b)-600:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return strings.TrimSpace(string(t.b)) }
