package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"diskyard/internal/system"
)

// The LVM report: what diskyard-smart.service writes beside the disk health
// report, because vgs, pvs and lvs must open the physical volumes and the
// sandboxed web service can open no disk (see DESIGN.md, "Btrfs, LVM and
// disk replacement", "Sandbox"). It holds the rows of the three reports as
// lvm2 printed them, so the web service makes them into pools with its own
// lsblk tree and mounts, exactly as a direct read does. The web service runs as root
// and reads it, so it is parsed as strictly as the health report: one JSON
// object of at most MaxLVMFile bytes, no unknown field, only the fixed
// columns, every value bounded and free of control characters, and names of
// the shape lvm2 itself allows.

// LVMFileVersion is the only version ParseLVMFile accepts.
const LVMFileVersion = 1

// MaxLVMFile is the largest LVM report accepted: three outputs of at most
// 1 MiB each (maxOutput), and room for the rest.
const MaxLVMFile = 4 << 20

// maxLVMRows bounds each report's rows, as parseLVMReport does.
const maxLVMRows = 16 * maxItems

// LVMFile is the LVM reader's report.
type LVMFile struct {
	Version int `json:"version"`
	// ReadAt is when the reader finished, UTC.
	ReadAt time.Time `json:"readAt"`
	// Devices are the physical volumes the reader found and read
	// (--devices), sorted; the web service uses the report only when its
	// own lsblk lists the same.
	Devices []string `json:"devices"`
	// Note and Error are the lvm source's, as a direct read gives them.
	Note  string `json:"note"`
	Error string `json:"error"`
	// VGs, PVs and LVs are the rows of vgs, pvs and lvs, each a map from
	// the fixed column to its value. VGs is null when the volume groups
	// were not read; Note or Error then says why.
	VGs []map[string]string `json:"vgs"`
	PVs []map[string]string `json:"pvs"`
	LVs []map[string]string `json:"lvs"`
}

// lvmNameRe is a volume group or logical volume name as lvm2 allows it
// (lib/misc/lvm-string.c validate_name): letters, digits and "+_.-", not
// starting with a hyphen, at most 127 characters.
var lvmNameRe = regexp.MustCompile(`^[A-Za-z0-9+_.][A-Za-z0-9+_.-]{0,126}$`)

// readLVMForFile is the LVM half of the reader: the same decision and the
// same commands as probeLVM, with the rows kept as text. canOpen, when set,
// tries to open a device read-only; a physical volume it refuses is not
// read, so a device the reader's sandbox does not let in is never reported
// as a missing physical volume.
func readLVMForFile(ctx context.Context, r system.Runner, t *blockTree, asleep map[string]bool, canOpen func(string) error) LVMFile {
	f := LVMFile{Version: LVMFileVersion}
	installed, devs, note := lvmTargets(r, t, asleep)
	f.Devices = devs
	switch {
	case !installed:
		f.Error = "vgs, pvs and lvs aren't all installed"
		return f
	case len(devs) == 0:
		f.VGs, f.PVs, f.LVs = []map[string]string{}, []map[string]string{}, []map[string]string{}
		return f
	case note != "":
		f.Note = note
		return f
	}
	if canOpen != nil {
		for _, d := range devs {
			if err := canOpen(d); err != nil {
				var pe *fs.PathError
				if errors.As(err, &pe) {
					err = pe.Err
				}
				f.Error = fmt.Sprintf("diskyard-smart.service can't open %s: %v", d, err)
				return f
			}
		}
	}
	rows, errText, vgFailed := readLVM(ctx, r, devs)
	f.Error = errText
	if vgFailed {
		return f
	}
	f.VGs = textRows(rows.vgs, vgColumns)
	f.PVs = textRows(rows.pvs, pvColumns)
	f.LVs = textRows(rows.lvs, lvColumns)
	return f
}

// textRows keeps the fixed columns of each row, as text.
func textRows(rows []map[string]json.RawMessage, columns string) []map[string]string {
	cols := strings.Split(columns, ",")
	out := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		m := map[string]string{}
		for _, c := range cols {
			if raw, ok := row[c]; ok {
				m[c] = jsonString(raw)
			}
		}
		out = append(out, m)
	}
	return out
}

// rows gives the report's rows as probeLVM's own reads give them.
func (f *LVMFile) rows() lvmRows {
	conv := func(in []map[string]string) []map[string]json.RawMessage {
		out := make([]map[string]json.RawMessage, 0, len(in))
		for _, row := range in {
			m := make(map[string]json.RawMessage, len(row))
			for k, v := range row {
				raw, _ := json.Marshal(v) // a string always marshals
				m[k] = raw
			}
			out = append(out, m)
		}
		return out
	}
	return lvmRows{vgs: conv(f.VGs), pvs: conv(f.PVs), lvs: conv(f.LVs)}
}

// ParseLVMFile reads an LVM report strictly; now is the time it is read at,
// and a report from more than five minutes after it is refused, as for the
// health report.
func ParseLVMFile(data []byte, now time.Time) (LVMFile, error) {
	var f LVMFile
	if len(data) > MaxLVMFile {
		return f, fmt.Errorf("it's larger than %d KiB", MaxLVMFile>>10)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return LVMFile{}, fmt.Errorf("it isn't a valid report: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return LVMFile{}, errors.New("it isn't a valid report: there's data after the report")
	}
	if err := f.check(now); err != nil {
		return LVMFile{}, err
	}
	return f, nil
}

func (f *LVMFile) check(now time.Time) error {
	if f.Version != LVMFileVersion {
		return fmt.Errorf("it's version %d, but this diskyard reads version %d. Install the same diskyard binary for both units", f.Version, LVMFileVersion)
	}
	if f.ReadAt.IsZero() {
		return errors.New("it doesn't say when it was read")
	}
	if f.ReadAt.After(now.Add(5 * time.Minute)) {
		return fmt.Errorf("its read time, %s, is in the future", f.ReadAt.UTC().Format(time.RFC3339))
	}
	if !cleanText(f.Note, maxHealthText) || !cleanText(f.Error, maxHealthText) {
		return errors.New("a note in it is too long or has control characters")
	}
	if len(f.Devices) > maxItems {
		return fmt.Errorf("it lists more than %d devices", maxItems)
	}
	seen := map[string]bool{}
	for i, d := range f.Devices {
		switch {
		case !devPathRe.MatchString(d):
			return fmt.Errorf("device %d has an unexpected path", i+1)
		case seen[d]:
			return fmt.Errorf("it lists %s twice", d)
		}
		seen[d] = true
	}
	if f.VGs == nil {
		if f.Note == "" && f.Error == "" {
			return errors.New("it has no volume groups and doesn't say why")
		}
		if f.PVs != nil || f.LVs != nil {
			return errors.New("it has volumes but no volume groups")
		}
		return nil
	}
	for _, part := range []struct {
		what    string
		rows    []map[string]string
		columns string
	}{{"volume group", f.VGs, vgColumns}, {"physical volume", f.PVs, pvColumns}, {"logical volume", f.LVs, lvColumns}} {
		if len(part.rows) > maxLVMRows {
			return fmt.Errorf("it lists more than %d %ss", maxLVMRows, part.what)
		}
		allowed := map[string]bool{}
		for _, c := range strings.Split(part.columns, ",") {
			allowed[c] = true
		}
		for i, row := range part.rows {
			for k, v := range row {
				if !allowed[k] {
					return fmt.Errorf("%s %d has an unexpected column", part.what, i+1)
				}
				if !cleanText(v, maxHealthText) {
					return fmt.Errorf("%s %d has a value that is too long or has control characters", part.what, i+1)
				}
			}
			// pool_lv is left to cleanText: a cache volume's pool is a
			// hidden volume, printed in brackets.
			for _, k := range []string{"vg_name", "lv_name"} {
				if v := row[k]; v != "" && !lvmNameRe.MatchString(v) {
					return fmt.Errorf("%s %d has an unexpected name", part.what, i+1)
				}
			}
		}
	}
	return nil
}
