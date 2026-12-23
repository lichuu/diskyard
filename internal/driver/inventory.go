package driver

// Storage inventory: which whole disks the machine has, what uses each one,
// and how healthy each disk and pool is. The parsing and the decisions live
// here, apart from the commands, so the Linux driver and the mock reach the
// same answers from the same facts, and tests can feed recorded output.

import (
	"context"
	"encoding/json"
	"fmt"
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

// blockDev is one node of `lsblk -J` tree output: a disk and, under it, its
// partitions and the devices built on them (RAID arrays, LVM volumes,
// encrypted volumes).
type blockDev struct {
	UUID        string
	ByID        string
	Name        string
	Path        string
	Type        string // disk | part | raid1 | lvm | crypt | rom | loop | ...
	Size        int64
	Model       string
	Serial      string
	Tran        string
	Rota        bool
	RO          bool
	FSType      string
	Label       string
	Mountpoints []string
	Children    []blockDev
}

// lsblkTreeArgs lists every block device with its holders nested under it.
// lsblk takes FSTYPE, LABEL, UUID and the mount points from udev and the
// kernel, so it reads nothing from the disks themselves and wakes none.
var lsblkTreeArgs = []string{"-J", "-b", "-o", "NAME,PATH,TYPE,SIZE,MODEL,SERIAL,ROTA,RO,TRAN,FSTYPE,LABEL,UUID,MOUNTPOINTS"}

// lsblkTreeArgsOld is for util-linux before 2.37, which has no MOUNTPOINTS.
var lsblkTreeArgsOld = []string{"-J", "-b", "-o", "NAME,PATH,TYPE,SIZE,MODEL,SERIAL,ROTA,RO,TRAN,FSTYPE,LABEL,UUID,MOUNTPOINT"}

// parseLsblkTree reads lsblk's JSON. lsblk 2.37 and later print numbers and
// booleans; older versions print every value as a string, so each field is
// read either way.
func parseLsblkTree(out string) ([]blockDev, error) {
	var doc struct {
		Blockdevices []json.RawMessage `json:"blockdevices"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, err
	}
	if doc.Blockdevices == nil {
		return nil, fmt.Errorf("lsblk printed no device list")
	}
	return parseLsblkNodes(doc.Blockdevices, 0), nil
}

func parseLsblkNodes(raws []json.RawMessage, depth int) []blockDev {
	if depth > 8 {
		return nil
	}
	devs := make([]blockDev, 0, len(raws))
	for _, raw := range raws {
		var f map[string]json.RawMessage
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		d := blockDev{
			UUID:   jsonText(f["uuid"]),
			Name:   jsonText(f["name"]),
			Path:   jsonText(f["path"]),
			Type:   jsonText(f["type"]),
			Model:  jsonText(f["model"]),
			Serial: jsonText(f["serial"]),
			Tran:   jsonText(f["tran"]),
			FSType: jsonText(f["fstype"]),
			Label:  jsonText(f["label"]),
			Rota:   jsonFlag(f["rota"]),
			RO:     jsonFlag(f["ro"]),
		}
		d.Size, _ = strconv.ParseInt(jsonText(f["size"]), 10, 64)
		if d.Path == "" && d.Name != "" {
			d.Path = "/dev/" + d.Name
		}
		var mps []*string
		if json.Unmarshal(f["mountpoints"], &mps) == nil {
			for _, mp := range mps {
				if mp != nil && *mp != "" {
					d.Mountpoints = append(d.Mountpoints, *mp)
				}
			}
		}
		if mp := jsonText(f["mountpoint"]); mp != "" {
			d.Mountpoints = append(d.Mountpoints, mp)
		}
		var kids []json.RawMessage
		if json.Unmarshal(f["children"], &kids) == nil {
			d.Children = parseLsblkNodes(kids, depth+1)
		}
		devs = append(devs, d)
	}
	return devs
}

// jsonText reads a JSON string or number as trimmed text; anything else is "".
func jsonText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// jsonFlag reads a JSON boolean, or "1"/"0" as older lsblk prints them.
func jsonFlag(raw json.RawMessage) bool {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	s := jsonText(raw)
	return s == "1" || s == "true"
}

// virtualDiskPrefixes are kernel names lsblk types "disk" that are not
// physical disks: loop devices, RAM disks, compressed RAM swap, ZFS volumes
// and network block devices.
var virtualDiskPrefixes = []string{"loop", "ram", "zram", "zd", "nbd"}

// isPhysicalDisk reports whether an lsblk top-level node is a physical
// whole disk. Optical drives (rom), device-mapper and md devices, loop and
// zram devices and empty card-reader slots are not.
func isPhysicalDisk(d blockDev) bool {
	if d.Type != "disk" || d.Name == "" || d.Size <= 0 {
		return false
	}
	for _, p := range virtualDiskPrefixes {
		if strings.HasPrefix(d.Name, p) {
			return false
		}
	}
	return true
}

// byIDRank orders /dev/disk/by-id names by how well they name the physical
// drive: the model-and-serial names first, the WWN and EUI ones after.
func byIDRank(name string) int {
	switch {
	case strings.HasPrefix(name, "nvme-eui."), strings.HasPrefix(name, "nvme-nvme."):
		return 6
	case strings.HasPrefix(name, "ata-"), strings.HasPrefix(name, "nvme-"):
		return 0
	case strings.HasPrefix(name, "usb-"):
		return 1
	case strings.HasPrefix(name, "scsi-SATA_"), strings.HasPrefix(name, "scsi-0ATA_"):
		return 3
	case strings.HasPrefix(name, "scsi-"):
		return 2
	case strings.HasPrefix(name, "virtio-"), strings.HasPrefix(name, "mmc-"):
		return 4
	case strings.HasPrefix(name, "wwn-"):
		return 5
	default:
		return 7
	}
}

var byIDPartRe = regexp.MustCompile(`-part[0-9]+$`)

// pickByID returns the best /dev/disk/by-id path for the whole disk at
// kernel path dev, given links (by-id link path -> kernel device path).
func pickByID(dev string, links map[string]string) string {
	var cands []string
	for link, target := range links {
		if target == dev && !byIDPartRe.MatchString(link) {
			cands = append(cands, link)
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		ri, rj := byIDRank(filepath.Base(cands[i])), byIDRank(filepath.Base(cands[j]))
		if ri != rj {
			return ri < rj
		}
		return cands[i] < cands[j]
	})
	if len(cands) == 0 {
		return ""
	}
	return cands[0]
}

// disksFromTree lists the physical whole disks with their identity. Health
// starts unknown; usage is set later by assignDiskUsage, once the pools are
// known.
func disksFromTree(tree []blockDev, links map[string]string) []domain.Disk {
	disks := []domain.Disk{}
	for _, n := range tree {
		if !isPhysicalDisk(n) {
			continue
		}
		disks = append(disks, domain.Disk{
			Name:       n.Name,
			Path:       n.Path,
			ByID:       pickByID(n.Path, links),
			Model:      n.Model,
			Serial:     n.Serial,
			Transport:  n.Tran,
			SizeBytes:  n.Size,
			Rotational: n.Rota,
			Health:     "unknown",
		})
	}
	return disks
}

// systemMounts are the mount points that make a disk the operating system's.
var systemMounts = map[string]bool{"/": true, "/boot": true, "/boot/efi": true, "/efi": true, "/usr": true, "/var": true}

// usageEnv is what assignDiskUsage needs besides the lsblk tree.
type usageEnv struct {
	links    map[string]string // /dev/disk/by-id link -> kernel device path
	rootPool string            // the ZFS pool / is on, if any
}

// assignDiskUsage sets InUseBy and Available on each disk. A disk is in use
// when anything on it or built on it is: the operating system, a pool it is
// a member of (matched through by-id links, partitions and mount points),
// swap, a mounted filesystem, or any partition, filesystem, RAID, LVM, ZFS
// or encryption signature, mounted or not. Only a disk with none of these
// that is writable and not failing is available.
func assignDiskUsage(disks []domain.Disk, tree []blockDev, pools []domain.Pool, env usageEnv) {
	nodes := map[string]blockDev{}
	for _, n := range tree {
		nodes[n.Path] = n
	}
	for i := range disks {
		d := &disks[i]
		n, ok := nodes[d.Path]
		if !ok {
			continue
		}
		reasons := diskUsage(n, pools, env)
		d.InUseBy = strings.Join(reasons, ", ")
		d.Available = len(reasons) == 0 && !n.RO && d.Health != "failing"
	}
}

func diskUsage(disk blockDev, pools []domain.Pool, env usageEnv) []string {
	paths := map[string]bool{}
	var mounts []string
	var signatures []string
	hasParts, swap := false, false
	var walk func(n blockDev, depth int)
	walk = func(n blockDev, depth int) {
		paths[n.Path] = true
		if depth > 0 && n.Type == "part" {
			hasParts = true
		}
		for _, mp := range n.Mountpoints {
			if mp == "[SWAP]" {
				swap = true
			} else {
				mounts = append(mounts, mp)
			}
		}
		switch n.FSType {
		case "":
		case "swap":
			swap = true
		case "zfs_member":
			signatures = append(signatures, "ZFS pool "+orUnknown(n.Label))
		case "linux_raid_member":
			name := ""
			for _, c := range n.Children {
				if strings.HasPrefix(c.Type, "raid") || c.Type == "linear" {
					name = c.Name
				}
			}
			signatures = append(signatures, "mdadm array "+orUnknown(name))
		case "LVM2_member":
			signatures = append(signatures, "LVM physical volume")
		case "btrfs":
			signatures = append(signatures, "Btrfs filesystem "+orUnknown(n.Label))
		case "crypto_LUKS":
			signatures = append(signatures, "encrypted volume (LUKS)")
		default:
			if len(n.Mountpoints) == 0 {
				signatures = append(signatures, n.FSType+" filesystem")
			}
		}
		for _, c := range n.Children {
			walk(c, depth+1)
		}
	}
	walk(disk, 0)

	isOS := false
	for _, mp := range mounts {
		if systemMounts[mp] {
			isOS = true
		}
	}
	var poolNames []string
	for _, p := range pools {
		if !poolUsesDisk(p, paths, mounts, env.links) {
			continue
		}
		poolNames = append(poolNames, poolLabel(p))
		if systemMounts[p.Mountpoint] || (p.Kind == "zfs" && p.Name == env.rootPool && env.rootPool != "") {
			isOS = true
		}
	}

	var reasons []string
	add := func(s string) {
		for _, r := range reasons {
			if r == s {
				return
			}
		}
		reasons = append(reasons, s)
	}
	if isOS {
		add("the operating system")
	}
	for _, p := range poolNames {
		add(p)
	}
	if isOS {
		// The OS disk's own mounts, swap and volumes need no listing.
		return reasons
	}
	if swap {
		add("swap")
	}
	shown := 0
	for _, mp := range mounts {
		if mountUnderPool(mp, pools) {
			continue
		}
		if shown < 2 {
			add("mounted at " + mp)
		}
		shown++
	}
	// A signature (filesystem, RAID, LVM, ZFS, LUKS) is the use only when
	// nothing above already says what the disk is for.
	if len(reasons) == 0 {
		for _, s := range signatures {
			add(s)
		}
	}
	if len(reasons) == 0 && hasParts {
		add("has partitions")
	}
	return reasons
}

func orUnknown(s string) string {
	if s == "" {
		return "(unnamed)"
	}
	return s
}

// mountUnderPool reports whether mp is a pool's own mount point, which the
// pool's name already describes.
func mountUnderPool(mp string, pools []domain.Pool) bool {
	for _, p := range pools {
		if p.Mountpoint != "" && p.Mountpoint == mp {
			return true
		}
	}
	return false
}

// poolLabel names a pool the way the disk list shows it as a disk's user.
func poolLabel(p domain.Pool) string {
	switch p.Kind {
	case "zfs":
		return "ZFS pool " + p.Name
	case "btrfs":
		return "Btrfs filesystem " + p.Name
	case "mdadm":
		return "mdadm array " + p.Name
	case "lvm":
		return "LVM volume group " + p.Name
	case "snapraid":
		return "SnapRAID array"
	case "mergerfs":
		return "mergerfs pool " + p.Name
	default:
		return p.Kind + " " + p.Name
	}
}

// poolUsesDisk reports whether one of the pool's members is the disk, one of
// its partitions or holders (paths), or a path on one of its mounted
// filesystems (SnapRAID and mergerfs members are folders).
func poolUsesDisk(p domain.Pool, paths map[string]bool, mounts []string, links map[string]string) bool {
	for _, m := range p.Members {
		for _, c := range []string{m.Path, "/dev/" + m.Name} {
			if c == "" || c == "/dev/" {
				continue
			}
			if t, ok := links[c]; ok {
				c = t
			}
			if paths[c] {
				return true
			}
		}
		if strings.HasPrefix(m.Path, "/") && !strings.HasPrefix(m.Path, "/dev/") {
			for _, part := range strings.Split(m.Path, ",") {
				for _, mp := range mounts {
					if mp != "/" && (part == mp || strings.HasPrefix(part, mp+"/")) {
						return true
					}
				}
			}
		}
	}
	return false
}

// zfsRootPool returns the ZFS pool the root filesystem is on, from
// /proc/mounts, or "".
func zfsRootPool(procMounts string) string {
	pool := ""
	for _, line := range strings.Split(procMounts, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] == "/" {
			pool = ""
			if f[2] == "zfs" {
				pool = strings.SplitN(f[0], "/", 2)[0]
			}
		}
	}
	return pool
}

// --- SMART ---

// smartctlArgs reads identity, the overall verdict, the attributes, the
// self-test log and the lifetime temperatures. --nocheck=standby leaves a disk in standby alone; smartctl
// then exits with bit 1 set and says so.
//
// For an NVMe drive, -c adds the temperature limits the drive states.
func smartctlArgs(path string) []string {
	args := []string{"--nocheck=standby", "-j", "-i", "-H", "-A", "-l", "selftest", "-l", "scttempsts"}
	if strings.HasPrefix(path, "/dev/nvme") {
		args = append(args, "-c")
	}
	return append(args, path)
}

// smartctl's exit status is a bit mask (smartctl(8), "RETURN VALUES").
const (
	smartBadArgs    = 1 << 0
	smartOpenFailed = 1 << 1
	smartFailing    = 1 << 3
	smartPrefailNow = 1 << 4
)

// smartSleepRe matches smartctl's note that it skipped a disk in a low-power
// mode, for example "Device is in STANDBY mode, exit(2)".
var smartSleepRe = regexp.MustCompile(`Device is in [A-Z_]+(?: \([A-Za-z]+\))? mode`)

type smartDoc struct {
	Smartctl struct {
		Messages []struct {
			String string `json:"string"`
		} `json:"messages"`
	} `json:"smartctl"`
	SmartSupport *struct {
		Available *bool `json:"available"`
	} `json:"smart_support"`
	SmartStatus *struct {
		Passed *bool `json:"passed"`
	} `json:"smart_status"`
	Temperature *struct {
		Current     *int64 `json:"current"`
		LifetimeMax *int64 `json:"lifetime_max"`
		OpLimitMax  *int64 `json:"op_limit_max"`
		CriticalMax *int64 `json:"critical_limit_max"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours *int64 `json:"hours"`
	} `json:"power_on_time"`
	ATA *struct {
		Table []struct {
			ID  int `json:"id"`
			Raw struct {
				Value  *int64 `json:"value"`
				String string `json:"string"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	SCSIGrownDefects *int64 `json:"scsi_grown_defect_list"`
	NVMe             *struct {
		AvailableSpare          *int64 `json:"available_spare"`
		AvailableSpareThreshold *int64 `json:"available_spare_threshold"`
		PercentageUsed          *int64 `json:"percentage_used"`
		MediaErrors             *int64 `json:"media_errors"`
		Temperature             *int64 `json:"temperature"`
		PowerOnHours            *int64 `json:"power_on_hours"`
	} `json:"nvme_smart_health_information_log"`
	ATASelfTest *struct {
		Standard struct {
			Table []struct {
				Status struct {
					Value  int    `json:"value"`
					String string `json:"string"`
					Passed *bool  `json:"passed"`
				} `json:"status"`
			} `json:"table"`
		} `json:"standard"`
	} `json:"ata_smart_self_test_log"`
	NVMeSelfTest *struct {
		Table []struct {
			Result struct {
				Value  int    `json:"value"`
				String string `json:"string"`
			} `json:"self_test_result"`
		} `json:"table"`
	} `json:"nvme_self_test_log"`
}

// parseSmartctl fills d's SMART fields and health from one smartctl run
// (stdout, stderr, exit status). A disk smartctl skipped because it is in
// standby is "asleep"; one it could not open or read is "unknown" with the
// reason in HealthNote, never asleep and never ok.
func parseSmartctl(d *domain.Disk, stdout, stderr string, code int) {
	var doc smartDoc
	jsonErr := json.Unmarshal([]byte(stdout), &doc)
	var msgs []string
	for _, m := range doc.Smartctl.Messages {
		msgs = append(msgs, m.String)
	}
	all := strings.Join(msgs, "\n") + "\n" + stdout + "\n" + stderr
	if code&smartOpenFailed != 0 && smartSleepRe.MatchString(all) {
		d.Health, d.HealthNote = "asleep", ""
		return
	}
	first := func(def string) string {
		for _, m := range msgs {
			if strings.TrimSpace(m) != "" {
				return def + ": " + strings.TrimSpace(m)
			}
		}
		if t := strings.TrimSpace(firstLine(stderr)); t != "" {
			return def + ": " + t
		}
		return def
	}
	switch {
	case code&smartBadArgs != 0:
		d.Health, d.HealthNote = "unknown", first("smartctl couldn't read this disk")
		return
	case jsonErr != nil:
		d.Health, d.HealthNote = "unknown", first("couldn't read smartctl's output")
		return
	case code&smartOpenFailed != 0:
		d.Health, d.HealthNote = "unknown", first("smartctl couldn't open the disk")
		return
	}

	if doc.Temperature != nil && doc.Temperature.Current != nil && *doc.Temperature.Current > 0 {
		d.TempC = intPtr(*doc.Temperature.Current)
	}
	if doc.Temperature != nil && doc.Temperature.LifetimeMax != nil && *doc.Temperature.LifetimeMax > 0 {
		d.MaxTempC = intPtr(*doc.Temperature.LifetimeMax)
	}
	if doc.PowerOnTime != nil && doc.PowerOnTime.Hours != nil {
		d.PowerHours = intPtr(*doc.PowerOnTime.Hours)
	}
	if doc.ATA != nil {
		for _, a := range doc.ATA.Table {
			switch a.ID {
			case 5:
				d.ReallocatedSectors = a.Raw.Value
			case 187:
				d.UncorrectableErrors = rawCount(a.Raw.Value, a.Raw.String)
			case 199:
				d.LinkErrors = a.Raw.Value
			case 197:
				d.PendingSectors = a.Raw.Value
			case 198:
				d.OfflineUncorrectable = a.Raw.Value
			}
		}
	}
	if doc.SCSIGrownDefects != nil && d.ReallocatedSectors == nil {
		d.ReallocatedSectors = doc.SCSIGrownDefects
	}
	if n := doc.NVMe; n != nil {
		d.MediaErrors = n.MediaErrors
		if n.PercentageUsed != nil {
			d.PercentageUsed = intPtr(*n.PercentageUsed)
		}
		if n.AvailableSpare != nil {
			d.AvailableSpare = intPtr(*n.AvailableSpare)
		}
		if n.AvailableSpareThreshold != nil {
			d.AvailableSpareThreshold = intPtr(*n.AvailableSpareThreshold)
		}
		if d.TempC == nil && n.Temperature != nil && *n.Temperature > 0 {
			d.TempC = intPtr(*n.Temperature)
		}
		if d.PowerHours == nil && n.PowerOnHours != nil {
			d.PowerHours = intPtr(*n.PowerOnHours)
		}
		if t := doc.Temperature; t != nil && t.OpLimitMax != nil && t.CriticalMax != nil {
			d.TempWarnC, d.TempCriticalC = intPtr(*t.OpLimitMax), intPtr(*t.CriticalMax)
		}
	}
	if st := doc.ATASelfTest; st != nil && len(st.Standard.Table) > 0 {
		s := st.Standard.Table[0].Status
		d.LastSelfTest = s.String
		d.LastSelfTestPassed = s.Passed
	} else if nt := doc.NVMeSelfTest; nt != nil && len(nt.Table) > 0 {
		r := nt.Table[0].Result
		d.LastSelfTest = r.String
		if r.Value != 15 { // 0xF: entry not used
			passed := r.Value < 5 || r.Value > 7 // 5-7: fatal error or failed segments
			d.LastSelfTestPassed = &passed
		}
	}

	verdict := domain.SMARTUnknown
	if doc.SmartStatus != nil && doc.SmartStatus.Passed != nil {
		verdict = domain.SMARTPassed
		if !*doc.SmartStatus.Passed {
			verdict = domain.SMARTFailed
		}
	}
	if code&(smartFailing|smartPrefailNow) != 0 {
		verdict = domain.SMARTFailed
	}
	if doc.SmartSupport != nil && doc.SmartSupport.Available != nil && !*doc.SmartSupport.Available {
		// Virtual disks, card readers and some USB adapters: no SMART at
		// all. smartctl still says "passed" for some of them without -i,
		// and QEMU reports a temperature of 0, so nothing here means much.
		*d = domain.Disk{Name: d.Name, Path: d.Path, ByID: d.ByID, Model: d.Model, Serial: d.Serial, Transport: d.Transport, SizeBytes: d.SizeBytes, Rotational: d.Rotational}
		d.Health, d.HealthNote = "unknown", "This disk does not report SMART health (virtual disk or adapter without SMART)"
		return
	}
	d.HealthNote = ""
	if verdict == domain.SMARTUnknown {
		d.HealthNote = first("smartctl gave no health verdict")
	}
	domain.JudgeDiskHealth(d, verdict)
}

// smartRawCountRe matches the smartctl raw string formats whose first number
// is the counter itself: raw48 ("214"), and raw16(raw16) and raw24(raw8),
// which print the counter and then the other fields of the raw value in
// brackets ("214 (0 3)").
var smartRawCountRe = regexp.MustCompile(`^(\d+)(?: \([\d ]+\))?$`)

// rawCount is a SMART attribute's count from its raw value and smartctl's
// rendering of it. Some drives pack several numbers into the 48-bit raw
// value; the whole value is then no count, and smartctl's drive database
// prints it in another format. A string in no format known to start with
// the count gives nil, as for a drive that does not report it. Without a
// string the value is taken as it is.
func rawCount(value *int64, str string) *int64 {
	str = strings.TrimSpace(str)
	if str == "" {
		return value
	}
	m := smartRawCountRe.FindStringSubmatch(str)
	if m == nil {
		return nil
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func intPtr(v int64) *int {
	i := int(v)
	return &i
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// diskProblems describes a disk's health problems for the report. Temperature
// is left to the alerts, which know the limits the owner set.
func diskProblems(d domain.Disk) []string {
	var out []string
	switch d.Health {
	case "failing":
		out = append(out, fmt.Sprintf("Disk %s is failing: %s", diskLabel(d), d.HealthNote))
	case "warning":
		out = append(out, fmt.Sprintf("Disk %s shows early signs of failure: %s", diskLabel(d), d.HealthNote))
	}
	return out
}

// diskLabel names a disk the way a person finds it in the case.
func diskLabel(d domain.Disk) string {
	if d.Serial != "" {
		return fmt.Sprintf("%s (serial %s)", d.Name, d.Serial)
	}
	return d.Name
}

// --- LVM ---

var (
	lvmVGArgs = []string{"--reportformat", "json", "--units", "b", "--nosuffix", "-o", "vg_name,vg_size,vg_free,vg_attr,vg_missing_pv_count"}
	lvmPVArgs = []string{"--reportformat", "json", "--units", "b", "--nosuffix", "-o", "pv_name,vg_name,pv_attr,pv_size"}
	lvmLVArgs = []string{"--reportformat", "json", "-o", "lv_name,vg_name,lv_attr,segtype,lv_health_status,data_percent,metadata_percent"}
)

// parseLVM builds LVM pools from vgs, pvs and lvs JSON reports. A volume
// group missing a physical volume (vg_attr "p", or a missing PV) or holding
// a partial RAID volume is degraded; a thin pool from 90 % data or 80 %
// metadata is a problem.
func parseLVM(vgsOut, pvsOut, lvsOut string) ([]domain.Pool, []string) {
	type row = map[string]string
	read := func(out, key string) []row {
		var doc struct {
			Report []map[string][]row `json:"report"`
		}
		if json.Unmarshal([]byte(out), &doc) != nil {
			return nil
		}
		var rows []row
		for _, r := range doc.Report {
			rows = append(rows, r[key]...)
		}
		return rows
	}
	num := func(s string) int64 {
		n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		return n
	}
	var pools []domain.Pool
	var problems []string
	idx := map[string]int{}
	for _, vg := range read(vgsOut, "vg") {
		size, free := num(vg["vg_size"]), num(vg["vg_free"])
		p := domain.Pool{
			Kind: "lvm", Name: vg["vg_name"], State: "online", Layout: "lvm",
			SizeBytes: size, FreeBytes: free, UsedBytes: size - free,
			Members: []domain.PoolMember{}, CanModify: true,
		}
		attr := vg["vg_attr"]
		missing := num(vg["vg_missing_pv_count"])
		if (len(attr) > 3 && attr[3] == 'p') || missing > 0 {
			p.State = "degraded"
			if missing > 0 {
				problems = append(problems, fmt.Sprintf("LVM volume group %s is missing %d physical volume(s)", p.Name, missing))
			} else {
				problems = append(problems, fmt.Sprintf("LVM volume group %s is partial: a physical volume is missing", p.Name))
			}
		}
		idx[p.Name] = len(pools)
		pools = append(pools, p)
	}
	for _, pv := range read(pvsOut, "pv") {
		i, ok := idx[pv["vg_name"]]
		if !ok {
			continue
		}
		attr := pv["pv_attr"]
		name := pv["pv_name"]
		m := domain.PoolMember{Name: filepath.Base(name), Path: name, State: "online"}
		if (len(attr) > 2 && attr[2] == 'm') || name == "[unknown]" || name == "" {
			m.State, m.Name, m.Path = "faulted", "missing", ""
			if pools[i].State == "online" {
				pools[i].State = "degraded"
				problems = append(problems, fmt.Sprintf("LVM volume group %s is missing a physical volume", pools[i].Name))
			}
		}
		pools[i].Members = append(pools[i].Members, m)
	}
	for _, lv := range read(lvsOut, "lv") {
		i, ok := idx[lv["vg_name"]]
		if !ok {
			continue
		}
		name := lv["vg_name"] + "/" + lv["lv_name"]
		if h := strings.TrimSpace(lv["lv_health_status"]); h != "" {
			problems = append(problems, fmt.Sprintf("LVM volume %s: %s", name, h))
			if pools[i].State == "online" {
				pools[i].State = "degraded"
			}
		}
		if lv["segtype"] == "thin-pool" {
			data, _ := strconv.ParseFloat(lv["data_percent"], 64)
			meta, _ := strconv.ParseFloat(lv["metadata_percent"], 64)
			if data >= 90 {
				problems = append(problems, fmt.Sprintf("LVM thin pool %s is %.0f%% full (data); writes stop when it is full", name, data))
			}
			if meta >= 80 {
				problems = append(problems, fmt.Sprintf("LVM thin pool %s metadata is %.0f%% full; writes stop when it is full", name, meta))
			}
		}
	}
	return pools, problems
}

// --- Btrfs ---

var btrfsStatRe = regexp.MustCompile(`^\[(.+)\]\.(write_io_errs|read_io_errs|flush_io_errs|corruption_errs|generation_errs)\s+(\d+)$`)

// applyBtrfsDeviceStats adds `btrfs device stats <mountpoint>` error counts
// to the pool's members (read; write and flush as write; corruption and
// generation as checksum) and returns a problem for each device with errors.
func applyBtrfsDeviceStats(p *domain.Pool, out string) []string {
	type errs struct{ read, write, flush, corrupt, gen int64 }
	stats := map[string]*errs{}
	var order []string
	for _, line := range strings.Split(out, "\n") {
		m := btrfsStatRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		e := stats[m[1]]
		if e == nil {
			e = &errs{}
			stats[m[1]] = e
			order = append(order, m[1])
		}
		n, _ := strconv.ParseInt(m[3], 10, 64)
		switch m[2] {
		case "read_io_errs":
			e.read = n
		case "write_io_errs":
			e.write = n
		case "flush_io_errs":
			e.flush = n
		case "corruption_errs":
			e.corrupt = n
		case "generation_errs":
			e.gen = n
		}
	}
	var problems []string
	for _, dev := range order {
		e := stats[dev]
		for i := range p.Members {
			if p.Members[i].Path == dev {
				p.Members[i].ReadErr = e.read
				p.Members[i].WriteErr = e.write + e.flush
				p.Members[i].CksumErr = e.corrupt + e.gen
			}
		}
		if e.read+e.write+e.flush+e.corrupt+e.gen > 0 {
			problems = append(problems, fmt.Sprintf("Btrfs filesystem %s: device %s has errors (read %d, write %d, flush %d, corruption %d, generation %d)",
				p.Name, dev, e.read, e.write, e.flush, e.corrupt, e.gen))
		}
	}
	return problems
}

var btrfsDfRe = regexp.MustCompile(`^(Data|Metadata),\s*([A-Za-z0-9]+):`)

// btrfsProfile reads the data and metadata profiles from `btrfs filesystem
// df` output: "raid1", or "raid0 data, raid1 metadata" when they differ.
func btrfsProfile(out string) string {
	var data, meta string
	for _, line := range strings.Split(out, "\n") {
		m := btrfsDfRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		if m[1] == "Data" {
			data = strings.ToLower(m[2])
		} else {
			meta = strings.ToLower(m[2])
		}
	}
	switch {
	case data == "":
		return ""
	case meta == "" || meta == data:
		return data
	default:
		return data + " data, " + meta + " metadata"
	}
}

var btrfsUsageGroupRe = regexp.MustCompile(`^(Data|Metadata|System|Data\+Metadata),([A-Za-z0-9]+): Size:(\d+), Used:(\d+)`)

// parseBtrfsUsage reads `btrfs filesystem usage -b <mountpoint>`: the
// devices' size and unallocated space, the metadata chunks and the global
// reserve, and how much metadata new chunks can still hold, worked out from
// each device's unallocated space and the metadata profile. With more than
// one metadata profile (a conversion stopped half way) the one that can
// allocate the least counts. Nil when the output has no metadata line.
//
// `filesystem usage` is read rather than `filesystem df`: df reports neither
// the unallocated space nor where it is, and only the room on each device
// says what a profile that needs several devices can still allocate.
func parseBtrfsUsage(out string) *domain.BtrfsAllocation {
	a := &domain.BtrfsAllocation{}
	var metaProfiles []string
	var unalloc []int64
	section, found := "", false
	firstInt := func(v string) int64 {
		f := strings.Fields(v)
		if len(f) == 0 {
			return 0
		}
		n, _ := strconv.ParseInt(f[0], 10, 64)
		return n
	}
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			section = ""
			continue
		}
		if m := btrfsUsageGroupRe.FindStringSubmatch(t); m != nil {
			section = m[1]
			size, _ := strconv.ParseInt(m[3], 10, 64)
			used, _ := strconv.ParseInt(m[4], 10, 64)
			switch m[1] {
			case "Metadata":
				found = true
				a.MetadataTotalBytes += size
				a.MetadataUsedBytes += used
				prof := strings.ToLower(m[2])
				if !slices.Contains(metaProfiles, prof) {
					metaProfiles = append(metaProfiles, prof)
				}
			case "Data+Metadata":
				found = true
			}
			continue
		}
		if t == "Unallocated:" {
			section = "Unallocated"
			continue
		}
		k, v, ok := strings.Cut(t, ":")
		if section == "" && ok {
			switch k {
			case "Device size":
				a.DeviceBytes = firstInt(v)
			case "Device unallocated":
				a.UnallocatedBytes = max(0, firstInt(v))
			case "Global reserve":
				a.GlobalReserveBytes = firstInt(v)
			}
			continue
		}
		if section == "Unallocated" {
			f := strings.Fields(t)
			if len(f) == 2 && f[0] != "missing" {
				n, err := strconv.ParseInt(f[1], 10, 64)
				if err == nil {
					unalloc = append(unalloc, max(0, n))
				}
			}
		}
	}
	if !found {
		return nil
	}
	a.MetadataAllocatableBytes = -1
	if len(metaProfiles) > 0 && len(unalloc) > 0 {
		for _, prof := range metaProfiles {
			n := domain.BtrfsAllocatable(prof, unalloc, 0)
			if n < 0 {
				a.MetadataAllocatableBytes = -1
				break
			}
			if a.MetadataAllocatableBytes < 0 || n < a.MetadataAllocatableBytes {
				a.MetadataAllocatableBytes = n
			}
		}
		a.MetadataProfile = strings.Join(metaProfiles, "+")
	}
	return a
}

// btrfsScrubMaxAge is how old the last Btrfs scrub may be before it is a
// problem (V1 used the same limit).
const btrfsScrubMaxAge = 35 * 24 * time.Hour

var btrfsUncorrectableRe = regexp.MustCompile(`(?i)uncorrectable:\s*(\d+)`)

// applyBtrfsScrubStatus sets the pool's last scrub from `btrfs scrub status
// <mountpoint>` and returns problems: never scrubbed, scrubbed too long ago,
// or errors found (uncorrectable ones degrade the pool).
func applyBtrfsScrubStatus(p *domain.Pool, out string, now time.Time) []string {
	var started, status, summary string
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "Scrub started":
			started = strings.Join(strings.Fields(v), " ")
		case "Status":
			status = v
		case "Error summary":
			summary = v
		}
	}
	if started == "" {
		return []string{fmt.Sprintf("Btrfs filesystem %s has never been scrubbed", p.Name)}
	}
	var problems []string
	if t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", started, time.Local); err == nil {
		p.LastScrub = t.UTC().Format(time.RFC3339)
		if now.Sub(t) > btrfsScrubMaxAge {
			problems = append(problems, fmt.Sprintf("Btrfs filesystem %s was last scrubbed %d days ago", p.Name, int(now.Sub(t).Hours()/24)))
		}
	} else {
		p.LastScrub = started
	}
	detail := strings.TrimSpace(status)
	if summary != "" {
		detail = strings.TrimSpace(detail + ", " + summary)
	}
	if detail != "" {
		p.LastScrub += " (" + strings.TrimPrefix(detail, ", ") + ")"
	}
	if status == "running" && p.State == "online" {
		p.State = "scrubbing"
	}
	if summary != "" && !strings.Contains(strings.ToLower(summary), "no errors") {
		problems = append(problems, fmt.Sprintf("Btrfs filesystem %s: the last scrub found errors (%s)", p.Name, summary))
		if m := btrfsUncorrectableRe.FindStringSubmatch(out); m != nil && m[1] != "0" && (p.State == "online" || p.State == "scrubbing") {
			p.State = "degraded"
		}
	}
	return problems
}

// --- ZFS datasets ---

type zfsRootDataset struct {
	used, avail int64
	mountpoint  string
}

// parseZFSRootDatasets reads `zfs list -Hp -d 0 -o name,used,avail,mountpoint`:
// each pool's top dataset, whose used + available is the space the pool
// can actually store (zpool list counts raidz parity as size).
func parseZFSRootDatasets(out string) map[string]zfsRootDataset {
	res := map[string]zfsRootDataset{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			continue
		}
		used, err1 := strconv.ParseInt(f[1], 10, 64)
		avail, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		mp := f[3]
		if mp == "none" || mp == "legacy" || mp == "-" || !strings.HasPrefix(mp, "/") {
			mp = ""
		}
		res[f[0]] = zfsRootDataset{used: used, avail: avail, mountpoint: mp}
	}
	return res
}

// --- mdadm ---

// mdLastCheck describes an md array's last check or repair from sysfs
// (md/last_sync_action and md/mismatch_cnt), or "" when there was none.
func mdLastCheck(lastAction, mismatches string) string {
	a := strings.TrimSpace(lastAction)
	if a != "check" && a != "repair" {
		return ""
	}
	n := strings.TrimSpace(mismatches)
	if n == "" {
		return "last " + a + " finished"
	}
	return fmt.Sprintf("last %s found %s mismatched sectors", a, n)
}

// findBlockDev returns the node named name anywhere in the tree.
func findBlockDev(tree []blockDev, name string) (blockDev, bool) {
	for _, n := range tree {
		if n.Name == name {
			return n, true
		}
		if c, ok := findBlockDev(n.Children, name); ok {
			return c, true
		}
	}
	return blockDev{}, false
}

// --- Orchestration ---

// storageProbe is how inventory reaches the machine. The Linux driver runs
// real commands; tests replay recorded output.
type storageProbe struct {
	has      func(tool string) bool
	run      func(ctx context.Context, tool string, args ...string) (stdout, stderr string, code int, err error)
	readFile func(path string) ([]byte, error)
	statfs   func(path string) (size, used, free int64, err error)
	byID     func() map[string]string // /dev/disk/by-id link -> kernel device path
	now      func() time.Time
}

// inventoryCache keeps what a scan must not re-read while a disk sleeps:
// each disk's last SMART reading, and the LVM and unmounted Btrfs pools
// whose reading would touch every disk.
type inventoryCache struct {
	mu        sync.Mutex
	smart     map[string]domain.Disk
	lvm       []domain.Pool
	lvmProbs  []string
	btrfsIdle []domain.Pool // Btrfs filesystems that were not mounted at the last full scan
	// btrfsAlloc is each mounted Btrfs filesystem's last chunk allocation,
	// by name: `btrfs filesystem usage` reads the chunk tree, which may not
	// be in memory, so it waits while a disk sleeps.
	btrfsAlloc map[string]domain.BtrfsAllocation
}

func diskKey(d domain.Disk) string {
	if d.Serial != "" {
		return "serial:" + d.Serial
	}
	return "name:" + d.Name
}

// inspect builds the storage report. While any disk is asleep it runs
// nothing that reads every block device (vgs/pvs/lvs, an unrestricted
// `btrfs filesystem show`), since that would spin the disk up; it reports
// the last LVM and unmounted-Btrfs results instead, and each sleeping disk
// with its last known health. extra adds the SnapRAID and mergerfs pools.
func (c *inventoryCache) inspect(ctx context.Context, p storageProbe, extra func(ctx context.Context, rep *domain.StorageReport, anyAsleep bool)) domain.StorageReport {
	now := time.Now()
	if p.now != nil {
		now = p.now()
	}
	rep := domain.StorageReport{
		Disks:     []domain.Disk{},
		Pools:     []domain.Pool{},
		Problems:  []string{},
		CheckedAt: now.UTC().Format(time.RFC3339),
	}
	var tree []blockDev
	if p.has("lsblk") {
		out, _, code, err := p.run(ctx, "lsblk", lsblkTreeArgs...)
		if err != nil || code != 0 {
			out, _, code, err = p.run(ctx, "lsblk", lsblkTreeArgsOld...)
		}
		if err == nil && code == 0 {
			if t, perr := parseLsblkTree(out); perr == nil {
				tree = t
			} else {
				rep.Problems = append(rep.Problems, "Couldn't read the disk list from lsblk: "+perr.Error())
			}
		}
	}
	links := map[string]string{}
	if p.byID != nil {
		links = p.byID()
	}
	rep.Disks = disksFromTree(tree, links)

	// 1. SMART health, without waking sleeping disks.
	anyAsleep := false
	hasSmart := p.has("smartctl")
	for i := range rep.Disks {
		d := &rep.Disks[i]
		if !hasSmart {
			d.HealthNote = "smartctl is not installed; install smartmontools to see disk health"
			continue
		}
		if !domain.DevPathRe.MatchString(d.Path) {
			continue
		}
		out, errOut, code, err := p.run(ctx, "smartctl", smartctlArgs(d.Path)...)
		if err != nil {
			d.HealthNote = "smartctl failed: " + err.Error()
			continue
		}
		parseSmartctl(d, out, errOut, code)
		c.mu.Lock()
		if c.smart == nil {
			c.smart = map[string]domain.Disk{}
		}
		if d.Health == "asleep" {
			anyAsleep = true
			if last, ok := c.smart[diskKey(*d)]; ok {
				id := *d
				*d = last
				d.Name, d.Path, d.ByID, d.Model, d.Serial, d.Transport, d.SizeBytes, d.Rotational = id.Name, id.Path, id.ByID, id.Model, id.Serial, id.Transport, id.SizeBytes, id.Rotational
				d.LastHealth = last.Health
				d.Health = "asleep"
				d.TempC = nil // a sleeping disk's old temperature means nothing now
			}
		} else if d.Health != "unknown" {
			c.smart[diskKey(*d)] = *d
		}
		c.mu.Unlock()
		rep.Problems = append(rep.Problems, diskProblems(*d)...)
	}

	// 2. ZFS: pools, usable space and mount point, members and last scrub.
	// zpool and zfs answer from the kernel module's memory.
	if p.has("zpool") {
		if out, _, code, err := p.run(ctx, "zpool", "list", "-Hp", "-o", "name,size,alloc,free,health"); err == nil && code == 0 {
			var roots map[string]zfsRootDataset
			if p.has("zfs") {
				if zout, _, zcode, zerr := p.run(ctx, "zfs", "list", "-Hp", "-d", "0", "-o", "name,used,avail,mountpoint"); zerr == nil && zcode == 0 {
					roots = parseZFSRootDatasets(zout)
				}
			}
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				f := strings.Split(line, "\t")
				if len(f) < 5 {
					continue
				}
				sz, _ := strconv.ParseInt(f[1], 10, 64)
				used, _ := strconv.ParseInt(f[2], 10, 64)
				free, _ := strconv.ParseInt(f[3], 10, 64)
				pool := domain.Pool{
					Kind: "zfs", Name: f[0], SizeBytes: sz, UsedBytes: used, FreeBytes: free,
					State: strings.ToLower(f[4]), CanScrub: true, CanModify: true, Members: []domain.PoolMember{},
				}
				if r, ok := roots[f[0]]; ok {
					pool.UsedBytes, pool.FreeBytes, pool.SizeBytes = r.used, r.avail, r.used+r.avail
					pool.Mountpoint = r.mountpoint
				}
				if sout, _, scode, serr := p.run(ctx, "zpool", "status", "-P", pool.Name); serr == nil && scode == 0 {
					rep.Problems = append(rep.Problems, parseZPoolStatus(&pool, sout)...)
					pool.Activity = zpoolActivity(sout)
				}
				rep.Pools = append(rep.Pools, pool)
			}
		}
	}

	// 3. mdadm arrays from /proc/mdstat, with the mounted filesystem's usage.
	if raw, err := p.readFile("/proc/mdstat"); err == nil {
		pools, probs := parseMDStat(string(raw))
		for i := range pools {
			md := &pools[i]
			if n, ok := findBlockDev(tree, md.Name); ok && len(n.Mountpoints) > 0 && n.Mountpoints[0] != "[SWAP]" {
				md.Mountpoint = n.Mountpoints[0]
				if size, used, free, err := p.statfs(md.Mountpoint); err == nil && size > 0 {
					md.SizeBytes, md.UsedBytes, md.FreeBytes = size, used, free
				}
			}
			md.Activity = mdActivity(func(f string) string {
				b, _ := p.readFile("/sys/block/" + md.Name + "/md/" + f)
				return string(b)
			})
			if md.LastScrub == "" {
				action, _ := p.readFile("/sys/block/" + md.Name + "/md/last_sync_action")
				mism, _ := p.readFile("/sys/block/" + md.Name + "/md/mismatch_cnt")
				md.LastScrub = mdLastCheck(string(action), string(mism))
			}
		}
		rep.Pools = append(rep.Pools, pools...)
		rep.Problems = append(rep.Problems, probs...)
	}

	// 4. LVM. vgs, pvs and lvs read the label of every block device, so
	// they wait while a disk sleeps; the last result stands in.
	if p.has("vgs") {
		if anyAsleep {
			c.mu.Lock()
			rep.Pools = append(rep.Pools, c.lvm...)
			rep.Problems = append(rep.Problems, c.lvmProbs...)
			c.mu.Unlock()
		} else if vout, _, vcode, verr := p.run(ctx, "vgs", lvmVGArgs...); verr == nil && vcode == 0 {
			var pvOut, lvOut string
			if p.has("pvs") {
				pvOut, _, _, _ = p.run(ctx, "pvs", lvmPVArgs...)
			}
			if p.has("lvs") {
				lvOut, _, _, _ = p.run(ctx, "lvs", lvmLVArgs...)
			}
			pools, probs := parseLVM(vout, pvOut, lvOut)
			c.mu.Lock()
			c.lvm, c.lvmProbs = append([]domain.Pool(nil), pools...), append([]string(nil), probs...)
			c.mu.Unlock()
			rep.Pools = append(rep.Pools, pools...)
			rep.Problems = append(rep.Problems, probs...)
		}
	}

	// 5. Btrfs. Mounted filesystems are read through the kernel; a full
	// scan for unmounted ones reads every block device and waits while a
	// disk sleeps.
	if p.has("btrfs") {
		args := []string{"filesystem", "show"}
		if anyAsleep {
			args = append(args, "--mounted")
		}
		if out, _, code, err := p.run(ctx, "btrfs", args...); err == nil && code == 0 {
			pools, probs := parseBtrfsShow(out)
			if p.has("findmnt") {
				if fm, _, fcode, ferr := p.run(ctx, "findmnt", "-rn", "-t", "btrfs", "-o", "SOURCE,TARGET"); ferr == nil && fcode == 0 {
					assignBtrfsMountpoints(pools, fm)
				}
			}
			var idle []domain.Pool
			for i := range pools {
				bp := &pools[i]
				if bp.Mountpoint == "" {
					idle = append(idle, *bp)
					continue
				}
				if size, used, free, err := p.statfs(bp.Mountpoint); err == nil && size > 0 {
					bp.SizeBytes, bp.UsedBytes, bp.FreeBytes = size, used, free
				}
				if dout, _, dcode, derr := p.run(ctx, "btrfs", "filesystem", "df", bp.Mountpoint); derr == nil && dcode == 0 {
					if prof := btrfsProfile(dout); prof != "" {
						bp.Layout = prof
					}
				}
				bp.Allocation = c.btrfsAllocation(ctx, p, bp, anyAsleep)
				if sout, _, _, serr := p.run(ctx, "btrfs", "device", "stats", bp.Mountpoint); serr == nil {
					probs = append(probs, applyBtrfsDeviceStats(bp, sout)...)
				}
				if sout, _, scode, serr := p.run(ctx, "btrfs", "scrub", "status", bp.Mountpoint); serr == nil && scode == 0 {
					probs = append(probs, applyBtrfsScrubStatus(bp, sout, now)...)
					bp.Activity = btrfsScrubActivity(sout)
				}
				if bp.Activity == nil {
					if rout, _, _, rerr := p.run(ctx, "btrfs", "replace", "status", "-1", bp.Mountpoint); rerr == nil {
						bp.Activity = btrfsReplaceActivity(rout)
					}
				}
				if bp.Activity == nil {
					if bout, _, _, berr := p.run(ctx, "btrfs", "balance", "status", bp.Mountpoint); berr == nil {
						bp.Activity = btrfsBalanceActivity(bout)
					}
				}
			}
			c.mu.Lock()
			if anyAsleep {
				for _, ip := range c.btrfsIdle {
					if !hasPool(pools, ip) {
						pools = append(pools, ip)
					}
				}
			} else {
				c.btrfsIdle = idle
			}
			c.mu.Unlock()
			rep.Pools = append(rep.Pools, pools...)
			rep.Problems = append(rep.Problems, probs...)
		}
	}

	// 6. SnapRAID and mergerfs.
	if extra != nil {
		extra(ctx, &rep, anyAsleep)
	}

	// 7. What uses each disk.
	rootPool := ""
	if raw, err := p.readFile("/proc/mounts"); err == nil {
		rootPool = zfsRootPool(string(raw))
	}
	assignDiskUsage(rep.Disks, tree, rep.Pools, usageEnv{links: links, rootPool: rootPool})
	procMounts, _ := p.readFile("/proc/mounts")
	fstab, _ := p.readFile(fstabPath)
	assignDiskFilesystems(rep.Disks, tree, parseProcMounts(string(procMounts)), string(fstab))
	return rep
}

// btrfsAllocation reads how a mounted Btrfs filesystem's disks are divided
// into chunks. While a disk sleeps it gives the last reading instead.
func (c *inventoryCache) btrfsAllocation(ctx context.Context, p storageProbe, bp *domain.Pool, anyAsleep bool) *domain.BtrfsAllocation {
	if anyAsleep {
		c.mu.Lock()
		a, ok := c.btrfsAlloc[bp.Name]
		c.mu.Unlock()
		if !ok {
			return nil
		}
		return &a
	}
	out, _, code, err := p.run(ctx, "btrfs", "filesystem", "usage", "-b", bp.Mountpoint)
	if err != nil || code != 0 {
		return nil
	}
	a := parseBtrfsUsage(out)
	if a == nil {
		return nil
	}
	c.mu.Lock()
	if c.btrfsAlloc == nil {
		c.btrfsAlloc = map[string]domain.BtrfsAllocation{}
	}
	c.btrfsAlloc[bp.Name] = *a
	c.mu.Unlock()
	return a
}

func hasPool(pools []domain.Pool, p domain.Pool) bool {
	for _, q := range pools {
		if q.Kind == p.Kind && q.Name == p.Name {
			return true
		}
	}
	return false
}

// --- SnapRAID status ---

// snapRAIDStatusMaxAge is how long a `snapraid status` reading is used
// before it is read again. The command loads the whole content file, which
// can be gigabytes and sits on the data disks, so it is never run on every
// scan, never while a disk sleeps, and never in the scan's own time.
const snapRAIDStatusMaxAge = 6 * time.Hour

// snapRAIDFailedStatusMaxAge is the same for a reading that failed: what was
// in its way may be gone soon.
const snapRAIDFailedStatusMaxAge = 15 * time.Minute

type snapRAIDStatusCache struct {
	mu      sync.Mutex
	out     string
	code    int
	at      time.Time
	have    bool
	running bool
	// whole says that every disk of the array was mounted when the reading
	// started.
	whole bool
}

// status returns the last `snapraid status` output, if there is one, and
// starts a new reading in the background when the last is missing or older
// than snapRAIDStatusMaxAge and mayRead (no disk asleep) allows it. whole says
// that every disk of the array is mounted: a reading that failed without one,
// as when the machine starts, is dropped once they all are. done, if not nil,
// is called when that background reading ends.
func (c *snapRAIDStatusCache) status(now time.Time, mayRead, whole bool, read func() (string, int, error), done func()) (string, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.have && c.code != 0 && whole && !c.whole {
		c.have, c.out, c.code = false, "", 0
	}
	maxAge := snapRAIDStatusMaxAge
	if c.code != 0 {
		maxAge = snapRAIDFailedStatusMaxAge
	}
	if mayRead && !c.running && (!c.have || now.Sub(c.at) > maxAge) {
		c.running = true
		go func() {
			out, code, err := read()
			c.mu.Lock()
			if err == nil {
				c.out, c.code, c.at, c.have, c.whole = out, code, now, true, whole
			}
			c.running = false
			c.mu.Unlock()
			if done != nil {
				done()
			}
		}()
	}
	return c.out, c.code, c.have
}

// invalidate drops the last reading after a sync or scrub changed what
// `snapraid status` says, so the page never shows the state from before it.
func (c *snapRAIDStatusCache) invalidate() {
	c.mu.Lock()
	c.have, c.out, c.code = false, "", 0
	c.mu.Unlock()
}
