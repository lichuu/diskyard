package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"diskyard/internal/system"
)

// The disk health report: what diskyard-smart.service writes, because the
// sandboxed web service can open no disk itself (see DESIGN.md, "Disk health
// through a helper unit"). The web service runs as root and reads it, so it
// is parsed strictly: one JSON object of at most MaxHealthFile bytes, no
// unknown field, every string bounded and free of control characters, every
// path of the shape a command line accepts, and only the disks the reader
// of the file lists itself are taken from it (Fill).

// HealthFileVersion is the only version ParseHealthFile accepts.
const HealthFileVersion = 1

// MaxHealthFile is the largest health report accepted.
const MaxHealthFile = 1 << 20

const (
	maxHealthText = 2000 // a health error, the lsblk or smartctl note
	maxHealthName = 255  // a disk's name or serial
)

// HealthFile is the disk health reader's report.
type HealthFile struct {
	Version int `json:"version"`
	// ReadAt is when the reader finished, UTC.
	ReadAt time.Time `json:"readAt"`
	// LsblkError is the lsblk source's error; Disks is null when lsblk
	// could not list the disks.
	LsblkError string `json:"lsblkError"`
	// SmartctlInstalled is false when the reader found no smartctl; every
	// disk's Health is then null.
	SmartctlInstalled bool `json:"smartctlInstalled"`
	// SmartctlError says the reader ran out of time; per-disk failures are
	// in each disk's Health.
	SmartctlError string           `json:"smartctlError"`
	Disks         []HealthFileDisk `json:"disks"`
}

// HealthFileDisk is one disk in the report: who it is, and the same Health
// the storage report gives.
type HealthFileDisk struct {
	Name   string  `json:"name"`
	Path   string  `json:"path"`
	Serial string  `json:"serial"`
	Health *Health `json:"health"`
}

// ReadHealth lists the disks and reads each one's SMART health, exactly as
// Probe does (the same commands, arguments, limits and path check), for the
// disk health reader. It finishes within ctx's deadline as far as the tools
// allow; disks not reached keep a null Health and SmartctlError says so.
func ReadHealth(ctx context.Context, r system.Runner, now func() time.Time) HealthFile {
	disks, _, lsblkSrc := listDisks(ctx, r, lsblkArgs)
	f := HealthFile{Version: HealthFileVersion, LsblkError: lsblkSrc.Error}
	if r.Has("smartctl") {
		f.SmartctlInstalled = true
		ptrs := make([]*Disk, len(disks))
		for i := range disks {
			ptrs[i] = &disks[i]
		}
		f.SmartctlError = readSMART(ctx, r, ptrs)
	} else {
		f.SmartctlError = smartMissing
	}
	if disks != nil {
		f.Disks = make([]HealthFileDisk, 0, len(disks))
	}
	for _, d := range disks {
		f.Disks = append(f.Disks, HealthFileDisk{Name: d.Name, Path: d.Path, Serial: d.Serial, Health: d.Health})
	}
	f.ReadAt = now().UTC()
	return f
}

// ParseHealthFile reads a health report strictly; now is the time it is
// read at, and a report from more than five minutes after it is refused (a
// clock that jumped back, or a forgery that would never go stale).
func ParseHealthFile(data []byte, now time.Time) (HealthFile, error) {
	var f HealthFile
	if len(data) > MaxHealthFile {
		return f, fmt.Errorf("it is larger than %d KiB", MaxHealthFile>>10)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return HealthFile{}, fmt.Errorf("it is not a valid report: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return HealthFile{}, errors.New("it is not a valid report: there is more after the report")
	}
	if err := f.check(now); err != nil {
		return HealthFile{}, err
	}
	return f, nil
}

func (f *HealthFile) check(now time.Time) error {
	if f.Version != HealthFileVersion {
		return fmt.Errorf("it is version %d, and this diskyard reads version %d; install the same diskyard binary for both units", f.Version, HealthFileVersion)
	}
	if f.ReadAt.IsZero() {
		return errors.New("it does not say when it was read")
	}
	if f.ReadAt.After(now.Add(5 * time.Minute)) {
		return fmt.Errorf("it says it was read at %s, which is in the future", f.ReadAt.UTC().Format(time.RFC3339))
	}
	if !cleanText(f.LsblkError, maxHealthText) || !cleanText(f.SmartctlError, maxHealthText) {
		return errors.New("a note in it is too long or holds control characters")
	}
	if len(f.Disks) > maxItems {
		return fmt.Errorf("it lists more than %d disks", maxItems)
	}
	seen := map[string]bool{}
	for i, d := range f.Disks {
		switch {
		case !devPathRe.MatchString(d.Path):
			return fmt.Errorf("disk %d has a path of an unexpected form", i+1)
		case seen[d.Path]:
			return fmt.Errorf("it lists %s twice", d.Path)
		case d.Name == "" || !cleanText(d.Name, maxHealthName) || !cleanText(d.Serial, maxHealthName):
			return fmt.Errorf("the name or serial of %s is empty, too long or holds control characters", d.Path)
		}
		seen[d.Path] = true
		if h := d.Health; h != nil {
			switch h.Status {
			case "ok", "failing", "unknown", "asleep", "unsupported":
			default:
				return fmt.Errorf("the health of %s has an unknown status", d.Path)
			}
			if !cleanText(h.Error, maxHealthText) || !cleanText(h.Note, maxHealthText) {
				return fmt.Errorf("the health error of %s is too long or holds control characters", d.Path)
			}
		}
		if d.Health != nil && !f.SmartctlInstalled {
			return fmt.Errorf("it gives the health of %s but says smartctl is not installed", d.Path)
		}
	}
	return nil
}

// cleanText is true for valid UTF-8 of at most max bytes without control
// characters.
func cleanText(s string, max int) bool {
	if len(s) > max || !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

// Fill sets the Health of each disk the report lists as the same disk (the
// same path, name and serial), and returns the disks it does not list. A
// disk in the report that is not among disks is ignored, so the report can
// never add a disk.
func (f HealthFile) Fill(disks []*Disk) (missing []*Disk) {
	byPath := make(map[string]HealthFileDisk, len(f.Disks))
	for _, d := range f.Disks {
		byPath[d.Path] = d
	}
	for _, d := range disks {
		got, ok := byPath[d.Path]
		if !ok || got.Name != d.Name || got.Serial != d.Serial {
			missing = append(missing, d)
			continue
		}
		if got.Health != nil {
			h := *got.Health
			d.Health = &h
		}
	}
	return missing
}
