package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"diskyard/internal/system"
)

// lsblkArgs lists whole disks only (--nodeps), sizes in bytes.
var lsblkArgs = []string{"--json", "--bytes", "--nodeps", "-o", "NAME,PATH,SIZE,MODEL,SERIAL,ROTA,TYPE,TRAN"}

// smartctlArgs reads identity, the overall health verdict and the attributes
// of one disk. --nocheck=standby makes smartctl leave a disk in standby or
// sleep alone (it then exits with bit 1 set); nothing here starts a test or
// changes a setting. path has already matched devPathRe.
func smartctlArgs(path string) []string {
	return []string{"--json=c", "--nocheck=standby", "--info", "--health", "--attributes", path}
}

// Name prefixes of devices lsblk calls disks that are not physical disks:
// loop devices, RAM disks, compressed RAM swap, ZFS volumes and network block
// devices.
var virtualPrefixes = []string{"loop", "ram", "zram", "zd", "nbd"}

// listDisks runs lsblk with args (lsblkArgs or lsblkTreeArgs) and returns
// the whole disks and lsblk's output, for the tree.
func listDisks(ctx context.Context, r system.Runner, args []string) ([]Disk, string, Source) {
	src := Source{Name: "lsblk"}
	if !r.Has("lsblk") {
		src.Error = "lsblk is not installed (it is part of util-linux), so the disks cannot be listed"
		return nil, "", src
	}
	src.Available = true
	res, err := r.Run(ctx, "lsblk", args, "")
	if err != nil {
		src.Error = "could not list the disks: " + err.Error()
		return nil, "", src
	}
	if res.Code != 0 {
		src.Error = fmt.Sprintf("lsblk failed (exit %d): %s", res.Code, firstLines(res.Stderr, 2))
		return nil, "", src
	}
	out, cut := clip(res.Stdout)
	disks, err := parseLsblk(out)
	if err != nil {
		src.Error = "could not read the disk list from lsblk: " + err.Error()
		if cut {
			src.Error = joinErr(src.Error, clipNote)
		}
		return nil, "", src
	}
	if len(disks) > maxItems {
		disks = disks[:maxItems]
		src.Error = "there are more than 256 disks; only the first 256 are shown"
	}
	return disks, out, src
}

// parseLsblk reads lsblk's JSON. Newer lsblk (util-linux 2.37 and later)
// prints numbers and booleans; older versions print every value as a string,
// so each field is read either way. Devices that are not of type "disk", or
// are virtual (virtualPrefixes), are skipped.
func parseLsblk(s string) ([]Disk, error) {
	var doc struct {
		Blockdevices []map[string]json.RawMessage `json:"blockdevices"`
	}
	if err := json.Unmarshal([]byte(s), &doc); err != nil {
		return nil, err
	}
	if doc.Blockdevices == nil {
		return nil, fmt.Errorf("there is no device list in its output")
	}
	disks := []Disk{}
	for _, dev := range doc.Blockdevices {
		if len(disks) > maxItems {
			break
		}
		if jsonString(dev["type"]) != "disk" {
			continue
		}
		name := jsonString(dev["name"])
		if name == "" || isVirtual(name) {
			continue
		}
		d := Disk{
			Name:       name,
			Path:       jsonString(dev["path"]),
			SizeBytes:  jsonInt(dev["size"]),
			Model:      jsonString(dev["model"]),
			Serial:     jsonString(dev["serial"]),
			Rotational: jsonBool(dev["rota"]),
			Transport:  jsonString(dev["tran"]),
			Pools:      []PoolRef{},
		}
		if d.Path == "" {
			d.Path = "/dev/" + name
		}
		disks = append(disks, d)
	}
	return disks, nil
}

func isVirtual(name string) bool {
	for _, p := range virtualPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// jsonString reads a JSON string or number as trimmed text; anything else,
// null included, is "".
func jsonString(raw json.RawMessage) string {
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

// jsonInt reads a JSON integer, or a string holding one.
func jsonInt(raw json.RawMessage) *int64 {
	s := jsonString(raw)
	if s == "" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

// jsonBool reads a JSON boolean, or "1"/"0" as older lsblk prints them.
func jsonBool(raw json.RawMessage) *bool {
	// Unmarshalling null into a bool succeeds and leaves it false.
	if t := strings.TrimSpace(string(raw)); t == "" || t == "null" {
		return nil
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return &b
	}
	switch jsonString(raw) {
	case "1", "true":
		return ptr(true)
	case "0", "false":
		return ptr(false)
	}
	return nil
}

// smartctl's exit status is a bit mask (smartctl(8), "RETURN VALUES").
const (
	smartBadArgs      = 1 << 0 // the command line did not parse
	smartOpenFailed   = 1 << 1 // open failed, no IDENTIFY, or a low-power mode with --nocheck
	smartCmdFailed    = 1 << 2 // some SMART or ATA command failed, or a checksum error
	smartFailing      = 1 << 3 // SMART status says DISK FAILING
	smartPrefailNow   = 1 << 4 // prefail attributes at or below threshold now
	smartThresholdWas = 1 << 5 // some attribute was at or below threshold in the past
	smartErrorLog     = 1 << 6 // the device error log has errors
	smartSelfTestLog  = 1 << 7 // the self-test log has errors
)

// usbBridgeRe matches smartctl's word that it has no way to SMART through a
// USB adapter: "Unknown USB bridge [0x3346:0x1009 (0x510)]" for one
// missing from its drive database, "Unsupported USB bridge [...]" for one
// listed there as without pass-through. Both come with exit status 1 and
// no other output. "USB bridge [...] type is ambiguous" is not matched:
// smartctl could reach that disk if told which way.
var usbBridgeRe = regexp.MustCompile(`(?:Unknown|Unsupported) USB bridge \[[^\]\n]*\]`)

// sleepRe matches smartctl's note that it skipped a disk in a low-power mode,
// for example "Device is in STANDBY mode, exit(2)".
var sleepRe = regexp.MustCompile(`Device is in [A-Z_]+(?: \([A-Za-z]+\))? mode`)

type smartJSON struct {
	Smartctl struct {
		Messages []struct {
			String   string `json:"string"`
			Severity string `json:"severity"`
		} `json:"messages"`
	} `json:"smartctl"`
	SmartStatus *struct {
		Passed *bool `json:"passed"`
	} `json:"smart_status"`
	Temperature *struct {
		Current *int64 `json:"current"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours *int64 `json:"hours"`
	} `json:"power_on_time"`
	ATA *struct {
		Table []struct {
			ID  int `json:"id"`
			Raw struct {
				Value *int64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		PercentageUsed *int64 `json:"percentage_used"`
		MediaErrors    *int64 `json:"media_errors"`
		Temperature    *int64 `json:"temperature"`
		PowerOnHours   *int64 `json:"power_on_hours"`
	} `json:"nvme_smart_health_information_log"`
	SCSIGrownDefects *int64 `json:"scsi_grown_defect_list"`
	// SmartSupport is smartctl's own finding for ATA and SCSI devices:
	// available false is "SMART support is: Unavailable - device lacks SMART
	// capability." in its text output.
	SmartSupport *struct {
		Available *bool `json:"available"`
		Enabled   *bool `json:"enabled"`
	} `json:"smart_support"`
}

// noSmartPrefixes are the kernel names of disks that have no SMART at all
// and that smartctl cannot even classify ("Unable to detect device type"):
// virtio and Xen virtual disks, and SD and eMMC cards on a native reader.
var noSmartPrefixes = []string{"vd", "xvd", "mmcblk"}

// diskHealth is parseSmart for disk d, with the two judgements that need to
// know the disk. A USB disk that smartctl says lacks SMART stays unknown:
// the bridge, not the drive behind it, is what smartctl saw (one smartctl
// cannot get through at all is unsupported, with a Note, by parseSmart). And a virtual
// disk or card reader smartctl cannot classify is unsupported, not unknown.
func diskHealth(d *Disk, stdout, stderr string, code int) Health {
	h, msgs := parseSmartMsgs(stdout, stderr, code)
	switch {
	case h.Status == "unsupported" && d.Transport == "usb" && h.Note == "":
		return Health{Status: "unknown", Error: noVerdict(msgs)}
	case h.Status == "unknown" && code&smartBadArgs != 0 && hasPrefix(d.Name, noSmartPrefixes) &&
		strings.Contains(strings.Join(msgs, "\n")+"\n"+stdout+"\n"+stderr, "Unable to detect device type"):
		return Health{Status: "unsupported"}
	}
	return h
}

func hasPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// noVerdict is the error of a disk smartctl read without a health verdict.
func noVerdict(msgs []string) string {
	e := "smartctl gave no health verdict for this disk"
	if len(msgs) > 0 {
		e += ": " + firstLines(strings.Join(msgs, "\n"), 2)
	}
	return e
}

// parseSmart turns one smartctl run into a Health. code is the real exit
// status; the JSON's own copy of it is not trusted over it.
func parseSmart(stdout, stderr string, code int) Health {
	h, _ := parseSmartMsgs(stdout, stderr, code)
	return h
}

// parseSmartMsgs is parseSmart, also returning smartctl's messages.
func parseSmartMsgs(stdout, stderr string, code int) (h Health, msgs []string) {
	h = Health{Status: "unknown"}
	var doc smartJSON
	jsonErr := json.Unmarshal([]byte(stdout), &doc)
	for _, m := range doc.Smartctl.Messages {
		msgs = append(msgs, m.String)
	}

	// A disk in standby is reported as asleep and nothing more: the point of
	// --nocheck=standby is that smartctl did not touch it.
	if code&smartOpenFailed != 0 && (sleepRe.MatchString(strings.Join(msgs, "\n")) ||
		sleepRe.MatchString(stdout) || sleepRe.MatchString(stderr)) {
		h.Status = "asleep"
		return h, msgs
	}
	if code&smartBadArgs != 0 {
		// Bit 0 is also what smartctl exits with when it cannot work out how
		// to talk to a disk ("/dev/sdi: Unknown USB bridge [...]"), which is
		// common for USB sticks and enclosures. Only output that is not JSON
		// at all means a smartctl too old for --json.
		if m := usbBridgeRe.FindString(strings.Join(msgs, "\n")); m != "" && jsonErr == nil && code == smartBadArgs {
			return Health{Status: "unsupported", Note: "The USB adapter this disk is connected through does not pass SMART on to smartctl (" + m +
				"), so its health cannot be read. Nothing is known to be wrong; to see its health, connect the disk directly or through an adapter that supports SAT."}, msgs
		}
		switch {
		case len(msgs) > 0:
			h.Error = "smartctl could not read this disk: " + firstLines(strings.Join(msgs, "\n"), 1)
		case jsonErr == nil:
			h.Error = "smartctl could not read this disk"
		default:
			h.Error = "smartctl did not accept its options; smartmontools 7.0 or later is needed"
			if t := firstLines(stderr+"\n"+stdout, 1); t != "" {
				h.Error += " (" + t + ")"
			}
		}
		return h, msgs
	}
	if jsonErr != nil {
		h.Error = "could not read smartctl's output"
		if t := firstLines(stderr+"\n"+stdout, 1); t != "" {
			h.Error += ": " + t
		}
		return h, msgs
	}
	if code&smartOpenFailed != 0 {
		h.Error = "smartctl could not open the disk"
		if len(msgs) > 0 {
			h.Error += ": " + firstLines(strings.Join(msgs, "\n"), 2)
		}
		return h, msgs
	}

	if doc.Temperature != nil {
		h.TemperatureC = doc.Temperature.Current
	}
	if doc.PowerOnTime != nil {
		h.PowerOnHours = doc.PowerOnTime.Hours
	}
	if doc.ATA != nil {
		for _, a := range doc.ATA.Table {
			switch a.ID {
			case 5:
				h.ReallocatedSectors = a.Raw.Value
			case 197:
				h.PendingSectors = a.Raw.Value
			}
		}
	}
	if doc.SCSIGrownDefects != nil && h.ReallocatedSectors == nil {
		h.ReallocatedSectors = doc.SCSIGrownDefects
	}
	if n := doc.NVMe; n != nil {
		h.PercentageUsed = n.PercentageUsed
		h.MediaErrors = n.MediaErrors
		if h.TemperatureC == nil {
			h.TemperatureC = n.Temperature
		}
		if h.PowerOnHours == nil {
			h.PowerOnHours = n.PowerOnHours
		}
	}

	var passed *bool
	if doc.SmartStatus != nil {
		passed = doc.SmartStatus.Passed
	}
	switch {
	case code&(smartFailing|smartPrefailNow) != 0 || (passed != nil && !*passed):
		h.Status = "failing"
	case passed != nil:
		h.Status = "ok"
	case doc.SmartSupport != nil && doc.SmartSupport.Available != nil && !*doc.SmartSupport.Available:
		// smartctl opened the device, took its options, answered in JSON
		// and says the device lacks SMART (a virtual disk, a card reader):
		// a definite answer, with nothing more to know. Its other numbers
		// (QEMU reports a temperature of 0) mean nothing then.
		h = Health{Status: "unsupported"}
	default:
		// SMART present but switched off, or a USB bridge smartctl cannot
		// see through.
		h.Error = noVerdict(msgs)
	}
	return h, msgs
}

const smartMissing = "smartctl is not installed, so disk health is unknown; install smartmontools to see it"

// Options change how Probe reads the disks' SMART health. The zero value
// reads every disk here, as Probe does.
type Options struct {
	// Hidden reports that the device node at path is not in this process's
	// /dev (the sandboxed web service has a private /dev), so smartctl
	// cannot open it here.
	Hidden func(path string) bool
	// Elsewhere fills in Health for the hidden disks from somewhere else:
	// the report diskyard-smart.service writes. Both must be set for either
	// to be used.
	Elsewhere func(ctx context.Context, hidden []*Disk) Elsewhere
}

// Elsewhere is what Options.Elsewhere adds to the report: notes for the
// smartctl source's error, and problems of its own (a health reader that is
// not installed or has stopped reporting).
type Elsewhere struct {
	Notes  []string
	Alerts []Alert
}

// probeSMART fills in Health for each disk: the ones this process can open
// one smartctl at a time, until the context is done, then the hidden ones
// through opt.Elsewhere.
func probeSMART(ctx context.Context, r system.Runner, disks []Disk, opt Options) (Source, []Alert) {
	src := Source{Name: "smartctl"}
	if !r.Has("smartctl") {
		src.Error = smartMissing
		return src, nil
	}
	src.Available = true
	var here, hidden []*Disk
	for i := range disks {
		d := &disks[i]
		if opt.Hidden != nil && opt.Elsewhere != nil && devPathRe.MatchString(d.Path) && opt.Hidden(d.Path) {
			hidden = append(hidden, d)
		} else {
			here = append(here, d)
		}
	}
	if note := readSMART(ctx, r, here); note != "" {
		// As before: when the time ran out, the disks not reached say
		// nothing more.
		src.Error = note
		return src, nil
	}
	var alerts []Alert
	if len(hidden) > 0 {
		e := opt.Elsewhere(ctx, hidden)
		for _, n := range e.Notes {
			src.Error = joinErr(src.Error, n)
		}
		alerts = e.Alerts
	}
	unread := 0
	for _, d := range disks {
		// A USB disk whose bridge smartctl cannot see through is normal, not
		// a fault of the smartctl source; the disk itself says why.
		if h := d.Health; h != nil && h.Status == "unknown" && h.Error != "" && d.Transport != "usb" {
			unread++
		}
	}
	if unread > 0 {
		src.Error = joinErr(src.Error, fmt.Sprintf("could not read the health of %d of %d disks; each disk says why", unread, len(disks)))
	}
	return src, alerts
}

// readSMART runs smartctl on each disk, one at a time, and sets its Health.
// It returns a note when the context ran out before every disk was read;
// those disks keep a null Health.
func readSMART(ctx context.Context, r system.Runner, disks []*Disk) string {
	ranOut := func(i int) string {
		return fmt.Sprintf("stopped before reading %d of %d disks because the time ran out", len(disks)-i, len(disks))
	}
	for i, d := range disks {
		if ctx.Err() != nil {
			return ranOut(i)
		}
		if !devPathRe.MatchString(d.Path) {
			d.Health = &Health{Status: "unknown", Error: "not checked: the device path has an unexpected form"}
			continue
		}
		res, err := r.Run(ctx, "smartctl", smartctlArgs(d.Path), "")
		if err != nil {
			if ctx.Err() != nil {
				return ranOut(i)
			}
			d.Health = &Health{Status: "unknown", Error: err.Error()}
			continue
		}
		out, cut := clip(res.Stdout)
		h := diskHealth(d, out, res.Stderr, res.Code)
		if cut && h.Status == "unknown" {
			h.Error = joinErr(h.Error, clipNote)
		}
		d.Health = &h
	}
	return ""
}

// describeDisk names a disk the way a person finds it in the case.
func describeDisk(d Disk) string {
	var extra []string
	if d.Model != "" {
		extra = append(extra, d.Model)
	}
	if d.Serial != "" {
		extra = append(extra, "serial "+d.Serial)
	}
	if len(extra) == 0 {
		return "Disk " + d.Name
	}
	return fmt.Sprintf("Disk %s (%s)", d.Name, strings.Join(extra, ", "))
}

func diskProblems(d Disk) []string {
	var out []string
	for _, a := range diskAlerts(d) {
		out = append(out, a.Text)
	}
	return out
}

// diskAlerts gives a disk's problems keyed disk:<serial, or name when there
// is none>:<condition>.
func diskAlerts(d Disk) []Alert {
	h := d.Health
	if h == nil {
		return nil
	}
	id := d.Serial
	if id == "" {
		id = d.Name
	}
	name := describeDisk(d)
	var out []Alert
	add := func(cond, text string) { out = append(out, Alert{Key: "disk:" + id + ":" + cond, Text: text}) }
	if h.Status == "failing" {
		add("failing", name+" is failing its SMART health check; copy its data off and replace it.")
	}
	if n := h.PendingSectors; n != nil && *n > 0 {
		add("pending", fmt.Sprintf("%s has %d %s it could not read, waiting to be reallocated; check the pool it belongs to and watch the number.", name, *n, plural(int(min(*n, 2)), "sector", "sectors")))
	}
	if n := h.ReallocatedSectors; n != nil && *n > 0 {
		add("reallocated", fmt.Sprintf("%s has reallocated %d %s; replace it if the number keeps growing.", name, *n, plural(int(min(*n, 2)), "sector", "sectors")))
	}
	if n := h.MediaErrors; n != nil && *n > 0 {
		add("media-errors", fmt.Sprintf("%s reports %d media %s; make sure its data is backed up and consider replacing it.", name, *n, plural(int(min(*n, 2)), "error", "errors")))
	}
	if n := h.PercentageUsed; n != nil && *n >= 100 {
		add("worn", fmt.Sprintf("%s has used %d%% of its rated write endurance; plan to replace it.", name, *n))
	}
	return out
}
