package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"diskyard/internal/system"
)

// LVM volume groups. vgs, pvs and lvs are run with fixed columns, JSON
// output and sizes in bytes. They read the LVM label and metadata from the
// physical volumes, so unlike the other backends they touch the disks:
//
//   - they are run only when lsblk lists a device with an LVM2_member
//     signature (udev's record; nothing is read from a disk for that), and
//     only on those devices (--devices), so no other disk is opened;
//   - they are run after the SMART reads, and not at all when a physical
//     volume is on a disk that SMART found asleep: reading the label would
//     wake it;
//   - they are not run when this process cannot see a physical volume's
//     device node (the packaged service's private /dev): the rows then come
//     from diskyard-smart.service, which runs these same commands outside
//     that /dev and writes them to a file (lvmfile.go).
//
// Locking (lvm2 2.03.16 in Debian 12 and Ubuntu 24.04, 2.03.4x in Arch):
// --readonly is not used, because it also turns off every question to the
// kernel (lvmcmdline.c sets activation off), so a volume's activity, the
// RAID health and the thin pool figures would read "unknown". A read-only
// /run (ProtectSystem=strict) makes plain locking fail outright (EROFS on
// the lock directory, file_locking.c), and --ignorelockingfailure still
// tries to make the lock files. --nolocking takes no lock and touches
// nothing under /run; the price is that a report taken while lvconvert or
// vgextend writes metadata may show the old or the new layout, which a
// status page can live with and the next read corrects. --nohints keeps it
// off /run/lvm/hints. log/report_command_log=0 keeps the output the same on
// 2.03.26 and later, which otherwise move messages into a "log" report.
// See DESIGN.md "Btrfs, LVM and disk replacement".

// The fixed column lists. lvm2 prints every value as a string in
// --reportformat json; the parsers also take numbers.
const (
	vgColumns = "vg_name,vg_uuid,vg_size,vg_free,vg_attr,pv_count,lv_count,vg_missing_pv_count"
	pvColumns = "pv_name,pv_uuid,vg_name,pv_size,pv_free,pv_attr"
	lvColumns = "vg_name,lv_name,lv_path,lv_dm_path,lv_size,lv_attr,segtype,pool_lv,lv_health_status,sync_percent,data_percent,metadata_percent"
)

// Thin pool thresholds. dmeventd, when it monitors a pool, logs its first
// warning at 80 % and unmounts the pool's volumes at 95 % when it cannot
// extend it (daemons/dmeventd/plugins/thin/dmeventd_thin.c, WARNING_THRESH
// and UMOUNT_THRESH). A pool that fills up stops or fails every write to its
// volumes, and full metadata can damage the pool, so metadata is raised at
// dmeventd's 80 %. Data is raised at 90 %: thin pools are often kept well
// filled on purpose (a Proxmox host's VM disks), and 80 % would be a
// standing alert there. From 95 % the sentence says it is critical.
const (
	thinDataWarn     = 90.0
	thinMetadataWarn = 80.0
	thinCritical     = 95.0
)

// lvmArgs is the argument list of one report command over devs.
func lvmArgs(columns string, devs []string) []string {
	return []string{"--reportformat", "json", "--units", "b", "--nosuffix", "--nolocking", "--nohints",
		"--config", "log/report_command_log=0", "--devices", strings.Join(devs, ","), "-o", columns}
}

// pvDevices lists the devices lsblk saw with an LVM signature, and the whole
// disks they are on. Only paths of the command-line shape are kept.
func pvDevices(t *blockTree) (devs []string, disks []string) {
	seenDisk := map[string]bool{}
	for _, n := range t.nodes {
		if n.fstype != "LVM2_member" || !devPathRe.MatchString(n.path) {
			continue
		}
		devs = append(devs, n.path)
		for _, d := range t.disksUnder(n) {
			if !seenDisk[d] {
				seenDisk[d] = true
				disks = append(disks, d)
			}
		}
	}
	sort.Strings(devs)
	sort.Strings(disks)
	if len(devs) > maxItems {
		devs = devs[:maxItems]
	}
	return devs, disks
}

// lvmRows are the rows of the three reports.
type lvmRows struct {
	vgs, pvs, lvs []map[string]json.RawMessage
}

// lvmTargets decides what an LVM read covers: installed is whether vgs, pvs
// and lvs are all there, devs the physical volumes lsblk found, and note
// why they are not read now (a physical volume's disk is asleep).
func lvmTargets(r system.Runner, t *blockTree, asleep map[string]bool) (installed bool, devs []string, note string) {
	if !r.Has("vgs") || !r.Has("pvs") || !r.Has("lvs") {
		return false, nil, ""
	}
	devs, disks := pvDevices(t)
	for _, d := range disks {
		if asleep[d] {
			return true, devs, fmt.Sprintf("LVM isn't read while %s is asleep.", d)
		}
	}
	return true, devs, ""
}

// sandboxNote is the lvm source's note when a physical volume's device node
// is hidden and there is no other way to read LVM (Options.LVM unset).
const sandboxNote = "LVM can't be read inside the service sandbox. Run \"sudo diskyard storage\" to see volume groups."

// lvmChangedNote: the reader's report covers other physical volumes than
// lsblk lists now (a disk came or went since).
const lvmChangedNote = "The physical volumes changed since the last LVM report. They show after the next one."

// probeLVM reads the volume groups on the physical volumes lsblk found.
// asleep names the disks SMART found asleep in this probe. When this
// process cannot see a physical volume's device node (opt.Hidden), the rows
// come from opt.LVM, the report diskyard-smart.service writes, and are made
// into pools here exactly as a direct read's are.
func probeLVM(ctx context.Context, r system.Runner, t *blockTree, asleep map[string]bool, mounts []mountEntry, opt Options) ([]Pool, Source) {
	src := Source{Name: "lvm"}
	pools := []Pool{}
	installed, devs, note := lvmTargets(r, t, asleep)
	if !installed {
		return pools, src
	}
	src.Available = true
	if len(devs) == 0 {
		return pools, src
	}
	if note != "" {
		src.Note = note
		return pools, src
	}
	hidden := false
	for _, d := range devs {
		hidden = hidden || opt.Hidden != nil && opt.Hidden(d)
	}
	var rows lvmRows
	if hidden {
		if opt.LVM == nil {
			src.Note = sandboxNote
			return pools, src
		}
		f, note, err := opt.LVM(ctx, devs)
		switch {
		case err != nil:
			src.Error = err.Error()
			return pools, src
		case f == nil:
			src.Note = note
			return pools, src
		}
		src.Note, src.Error = f.Note, f.Error
		if f.VGs == nil {
			// The reader did not read the volume groups; its note or error
			// says why.
			return pools, src
		}
		if !slices.Equal(f.Devices, devs) {
			src.Note, src.Error = lvmChangedNote, ""
			return pools, src
		}
		rows = f.rows()
	} else {
		var vgFailed bool
		rows, src.Error, vgFailed = readLVM(ctx, r, devs)
		if vgFailed {
			return pools, src
		}
	}
	pools = lvmPools(rows.vgs, rows.pvs, rows.lvs, t, mounts)
	if len(pools) > maxItems {
		pools = pools[:maxItems]
		src.Error = joinErr(src.Error, "only the first 256 volume groups are shown")
	}
	return pools, src
}

// readLVM runs vgs, pvs and lvs over devs. errText is the source's error;
// vgFailed is set when vgs failed, so there are no pools to show.
func readLVM(ctx context.Context, r system.Runner, devs []string) (rows lvmRows, errText string, vgFailed bool) {
	run := func(tool, columns, key string) ([]map[string]json.RawMessage, string) {
		if ctx.Err() != nil {
			return nil, "timed out"
		}
		res, err := r.Run(ctx, tool, lvmArgs(columns, devs), "")
		if err != nil {
			return nil, fmt.Sprintf("couldn't run %s: %v", tool, err)
		}
		out, cut := clip(res.Stdout)
		rows, perr := parseLVMReport(out, key)
		// vgs exits 5 when a volume group is partial, and still reports it.
		if perr != nil {
			msg := fmt.Sprintf("%s failed (exit %d): %s", tool, res.Code, firstLines(res.Stderr, 2))
			if res.Code == 0 {
				msg = fmt.Sprintf("couldn't read %s output: %v", tool, perr)
			}
			return nil, msg
		}
		if cut {
			return rows, clipNote
		}
		return rows, ""
	}
	var e1, e2, e3 string
	rows.vgs, e1 = run("vgs", vgColumns, "vg")
	rows.pvs, e2 = run("pvs", pvColumns, "pv")
	rows.lvs, e3 = run("lvs", lvColumns, "lv")
	for _, e := range []string{e1, e2, e3} {
		if e != "" {
			errText = joinErr(errText, e)
		}
	}
	return rows, errText, e1 != ""
}

// parseLVMReport reads `--reportformat json`: {"report": [{"vg": [...]}]}.
// lvm2 may add a "log" report; it is skipped.
func parseLVMReport(s, key string) ([]map[string]json.RawMessage, error) {
	var doc struct {
		Report []map[string]json.RawMessage `json:"report"`
	}
	if err := json.Unmarshal([]byte(s), &doc); err != nil {
		return nil, err
	}
	if doc.Report == nil {
		return nil, fmt.Errorf("no report in the output")
	}
	var out []map[string]json.RawMessage
	for _, part := range doc.Report {
		raw, ok := part[key]
		if !ok {
			continue
		}
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row != nil && len(out) < 16*maxItems {
				out = append(out, row)
			}
		}
	}
	return out, nil
}

// lvmPercent reads a percent column: "62.50", 62.5, or "" when it does not
// apply.
func lvmPercent(raw json.RawMessage) *float64 {
	s := jsonString(raw)
	if s == "" {
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 || f > 100.0001 {
		return nil
	}
	return &f
}

// lvLayout names an LV's kind from its segment type and attributes: linear,
// striped, raid1, raid5, mirror, thin-pool, thin, cache, snapshot...
func lvLayout(segtype, attr string) string {
	switch {
	case segtype != "":
		return segtype
	case strings.HasPrefix(attr, "t"):
		return "thin-pool"
	case strings.HasPrefix(attr, "V"):
		return "thin"
	}
	return "unknown"
}

// redundant reports whether a segment type keeps copies or parity.
func redundant(layout string) bool {
	return strings.HasPrefix(layout, "raid") && layout != "raid0" && layout != "raid0_meta" || layout == "mirror"
}

func lvmPools(vgRows, pvRows, lvRows []map[string]json.RawMessage, t *blockTree, mounts []mountEntry) []Pool {
	pools := []Pool{}
	byName := map[string]int{}
	for _, v := range vgRows {
		name := jsonString(v["vg_name"])
		if name == "" {
			continue
		}
		if _, dup := byName[name]; dup {
			continue
		}
		p := Pool{Name: name, Kind: "lvm", State: "healthy", Members: []Member{}, Volumes: []LogicalVolume{},
			UUID: jsonString(v["vg_uuid"]), SizeBytes: jsonInt(v["vg_size"]), FreeBytes: jsonInt(v["vg_free"])}
		if p.SizeBytes != nil && p.FreeBytes != nil {
			p.UsedBytes = ptr(*p.SizeBytes - *p.FreeBytes)
		}
		missing := jsonInt(v["vg_missing_pv_count"])
		attr := jsonString(v["vg_attr"])
		// vg_attr's fourth character is 'p' for a partial group.
		partial := len(attr) >= 4 && attr[3] == 'p'
		p.lvm = &lvmState{partial: partial}
		if missing != nil {
			p.lvm.missing = int(*missing)
		}
		byName[name] = len(pools)
		pools = append(pools, p)
	}
	for _, row := range pvRows {
		i, ok := byName[jsonString(row["vg_name"])]
		if !ok {
			continue
		}
		p := &pools[i]
		if len(p.Members) == maxItems {
			p.membersCut = true
			continue
		}
		name := jsonString(row["pv_name"])
		attr := jsonString(row["pv_attr"])
		m := Member{Name: name, Role: "data", State: "healthy"}
		// pv_attr's third character is 'm' for a missing device; its name
		// is then "[unknown]".
		if len(attr) >= 3 && attr[2] == 'm' || name == "[unknown]" || name == "" {
			m.State = "missing"
			if name == "" || name == "[unknown]" {
				m.Name = "missing (" + cutUUID(jsonString(row["pv_uuid"])) + ")"
			}
		} else if devPathRe.MatchString(name) {
			m.Path = name
			m.Disk = t.memberDisk(name)
		}
		p.Members = append(p.Members, m)
	}
	seenLV := map[string]bool{}
	for _, row := range lvRows {
		i, ok := byName[jsonString(row["vg_name"])]
		if !ok {
			continue
		}
		p := &pools[i]
		// segtype makes lvs print a row per segment; the first is kept.
		key := p.Name + "/" + jsonString(row["lv_name"])
		if len(p.Volumes) == maxItems || seenLV[key] {
			continue
		}
		seenLV[key] = true
		attr := jsonString(row["lv_attr"])
		lv := LogicalVolume{Name: jsonString(row["lv_name"]), SizeBytes: jsonInt(row["lv_size"]),
			Layout: lvLayout(jsonString(row["segtype"]), attr), Pool: jsonString(row["pool_lv"]),
			Health:      jsonString(row["lv_health_status"]),
			SyncPercent: lvmPercent(row["sync_percent"]), DataPercent: lvmPercent(row["data_percent"]),
			MetadataPercent: lvmPercent(row["metadata_percent"]), State: "healthy"}
		// lv_attr's fifth character is 'a' when the volume is active, and
		// 'X' when lvm2 could not ask the kernel (no device-mapper control
		// node): the volume may well be active, so it is not called inactive.
		lv.Active = len(attr) >= 5 && attr[4] == 'a'
		unasked := len(attr) >= 5 && attr[4] == 'X'
		if lv.Layout != "thin-pool" {
			for _, path := range []string{jsonString(row["lv_dm_path"]), jsonString(row["lv_path"])} {
				if path != "" {
					if mp := findMountAny(mounts, path); mp != "" {
						lv.Mountpoint = mp
						break
					}
				}
			}
		}
		// lv_health_status (lib/report/report.c _lvhealthstatus_disp); a
		// thin volume has none and says F in lv_attr's ninth character.
		switch lv.Health {
		case "", "writemostly":
			if len(attr) >= 9 && attr[8] == 'F' {
				lv.State, lv.Health = "failed", "failed"
			}
		case "partial":
			lv.State = "failed"
			if redundant(lv.Layout) {
				lv.State = "degraded"
			}
		case "refresh needed", "repair needed", "refresh or repair needed", "mismatches exist":
			lv.State = "degraded"
		case "failed", "out_of_data", "metadata_read_only", "error":
			lv.State = "failed"
		default:
			lv.State = "unknown"
		}
		if !lv.Active && lv.State == "healthy" {
			lv.State = "inactive"
			if unasked {
				lv.State = "unknown"
			}
		}
		p.Volumes = append(p.Volumes, lv)
	}
	for i := range pools {
		assessLVM(&pools[i])
	}
	return pools
}

func cutUUID(s string) string {
	if s == "" {
		return "no uuid"
	}
	if len(s) > 40 {
		return s[:40]
	}
	return s
}

// assessLVM writes a volume group's state, summary and problems.
func assessLVM(p *Pool) {
	label := "LVM volume group " + p.Name
	missing := 0
	for _, m := range p.Members {
		if m.State == "missing" {
			missing++
		}
	}
	if p.lvm != nil && p.lvm.missing > missing {
		missing = p.lvm.missing
	}
	var broken, degraded, syncing []string
	for _, lv := range p.Volumes {
		switch lv.State {
		case "failed":
			broken = append(broken, lv.Name)
		case "degraded":
			degraded = append(degraded, fmt.Sprintf("%s (%s)", lv.Name, lvHealthText(lv.Health)))
		}
		if redundant(lv.Layout) && lv.SyncPercent != nil && *lv.SyncPercent < 100 && lv.State == "healthy" {
			syncing = append(syncing, fmt.Sprintf("%s (%.1f%%)", lv.Name, *lv.SyncPercent))
		}
	}
	pvs := len(p.Members)
	switch {
	case missing > 0 && len(broken) > 0:
		p.State = "failed"
		p.Summary = fmt.Sprintf("Failed: %d of %d physical %s missing and %s can't be read.", missing, pvs, plural(pvs, "volume", "volumes")+" "+plural(missing, "is", "are"), listText(broken))
		p.addProblem("failed", fmt.Sprintf("%s lost %d physical %s and logical %s %s can't be read. Reconnect the missing disk before anything else.", label, missing, plural(missing, "volume", "volumes"), plural(len(broken), "volume", "volumes"), listText(broken)))
	case missing > 0:
		p.State = "degraded"
		what := "Replace or reconnect it."
		if missing > 1 {
			what = "Replace or reconnect them."
		}
		p.Summary = fmt.Sprintf("Degraded: %d of %d physical %s missing.", missing, pvs, plural(pvs, "volume", "volumes")+" "+plural(missing, "is", "are"))
		p.addProblem("degraded", fmt.Sprintf("%s is degraded: %d physical %s missing. %s", label, missing, plural(missing, "volume is", "volumes are"), what))
	case len(broken) > 0:
		p.State = "failed"
		p.Summary = fmt.Sprintf("Failed: logical %s %s can't be fully read.", plural(len(broken), "volume", "volumes"), listText(broken))
		p.addProblem("failed", fmt.Sprintf("%s has logical %s that can't be fully read: %s. Run lvs -a to see why.", label, plural(len(broken), "volume", "volumes"), listText(broken)))
	case len(degraded) > 0:
		p.State = "degraded"
		p.Summary = fmt.Sprintf("Degraded: %s.", listText(degraded))
		p.addProblem("degraded", fmt.Sprintf("%s has a degraded RAID volume: %s.", label, listText(degraded)))
	default:
		p.State = "healthy"
		lvs := len(p.Volumes)
		present := "its physical volume is present"
		if pvs != 1 {
			present = fmt.Sprintf("all %d physical volumes are present", pvs)
		}
		p.Summary = fmt.Sprintf("Healthy: %s, with %d logical %s.", present, lvs, plural(lvs, "volume", "volumes"))
		if len(syncing) > 0 {
			p.Summary = fmt.Sprintf("Healthy: %s, syncing %s.", present, listText(syncing))
		}
	}
	for _, lv := range p.Volumes {
		if lv.Layout != "thin-pool" {
			continue
		}
		key := lv.Name + ":"
		if lv.MetadataPercent != nil && *lv.MetadataPercent >= thinMetadataWarn {
			full := "nearly full"
			switch {
			case *lv.MetadataPercent >= 100:
				full = "full"
			case *lv.MetadataPercent >= thinCritical:
				full = "critically full"
			}
			p.addProblem(key+"thin-metadata-full", fmt.Sprintf("Thin pool %s/%s metadata is %s (%.0f%%). Extend it with lvextend --poolmetadatasize before it fills, or the pool can be damaged.", p.Name, lv.Name, full, *lv.MetadataPercent))
		}
		if lv.DataPercent != nil && *lv.DataPercent >= thinDataWarn {
			full := "nearly full"
			switch {
			case *lv.DataPercent >= 100:
				full = "full and writes to its volumes fail"
			case *lv.DataPercent >= thinCritical:
				full = "critically full"
			}
			p.addProblem(key+"thin-data-full", fmt.Sprintf("Thin pool %s/%s is %s (%.0f%% used). Extend it with lvextend or free space in its volumes.", p.Name, lv.Name, full, *lv.DataPercent))
		}
	}
}

func lvHealthText(h string) string {
	switch h {
	case "partial":
		return "a device is missing"
	case "refresh needed":
		return "device errors, run lvchange --refresh"
	case "repair needed", "refresh or repair needed":
		return "needs repair, run lvconvert --repair"
	case "mismatches exist":
		return "a scrub found mismatches"
	case "out_of_data":
		return "the thin pool is out of data space"
	case "metadata_read_only":
		return "the metadata went read-only"
	}
	return h
}
