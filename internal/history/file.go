package history

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"
)

// The saved history: one gzip-compressed JSON document. Each tier's buckets
// are little-endian float32s in ring order (base64 in JSON), so the file is
// a copy of memory, not a re-encoding of every value.
//
//	{"version": 1, "savedAt": "...", "since": "...",
//	 "series": [{"group": "disk", "subject": "sda", "metric": "read",
//	   "capacity": 0, "tiers": [{"step": 10, "last": N, "n": 1,
//	   "mean": "<base64>", "max": "<base64>"}, ...]}]}

// FileVersion is the version this build writes and the newest it reads.
const FileVersion = 1

// MaxFileBytes bounds the file once decompressed. The most it can hold,
// MaxSeries series at every tier, is about 8.6 MB; anything larger is not
// a file this build wrote.
const MaxFileBytes = 10 << 20

// ErrNewer is the error for a file written by a newer diskyard.
var ErrNewer = errors.New("it was written by a newer diskyard")

type fileDoc struct {
	Version int          `json:"version"`
	SavedAt time.Time    `json:"savedAt"`
	Since   time.Time    `json:"since"`
	Series  []fileSeries `json:"series"`
}

type fileSeries struct {
	Key
	Capacity float64    `json:"capacity,omitempty"`
	Tiers    []fileTier `json:"tiers"`
}

type fileTier struct {
	Step int64  `json:"step"`
	Last int64  `json:"last"`
	N    int32  `json:"n"`
	Mean []byte `json:"mean"`
	Max  []byte `json:"max,omitempty"`
}

func floatsBytes(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func bytesFloats(b []byte, n int) ([]float32, bool) {
	if len(b) != 4*n {
		return nil, false
	}
	v := make([]float32, n)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v, true
}

// Encode returns the history as the saved file's bytes, or nil when there
// is nothing to save yet.
func (r *Recorder) Encode(now time.Time) ([]byte, error) {
	r.mu.Lock()
	if r.since.IsZero() {
		r.mu.Unlock()
		return nil, nil
	}
	doc := fileDoc{Version: FileVersion, SavedAt: now.UTC(), Since: r.since, Series: make([]fileSeries, 0, len(r.series))}
	for k, s := range r.series {
		fs := fileSeries{Key: k, Capacity: s.capacity}
		for i, spec := range tierSpecs {
			t := &s.tiers[i]
			ft := fileTier{Step: spec.step, Last: t.last, N: t.n, Mean: floatsBytes(t.mean)}
			if t.max != nil {
				ft.Max = floatsBytes(t.max)
			}
			fs.Tiers = append(fs.Tiers, ft)
		}
		doc.Series = append(doc.Series, fs)
	}
	r.mu.Unlock()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(doc); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Decode replaces the history with the saved file's. A file this build
// cannot read whole is an error and changes nothing: ErrNewer for a newer
// version, any other error for a damaged one.
func (r *Recorder) Decode(data []byte) error {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("it is not a history file: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(zr, MaxFileBytes+1))
	if err != nil {
		return fmt.Errorf("it is cut short or damaged: %w", err)
	}
	if len(raw) > MaxFileBytes {
		return fmt.Errorf("it is larger than %d bytes", MaxFileBytes)
	}
	var probe struct {
		Version *int `json:"version"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("it is damaged: %w", err)
	}
	if probe.Version == nil || *probe.Version < 1 {
		return errors.New("it has no version")
	}
	if *probe.Version > FileVersion {
		return fmt.Errorf("%w (version %d; this one reads up to %d)", ErrNewer, *probe.Version, FileVersion)
	}
	var doc fileDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("it is damaged: %w", err)
	}
	if doc.Since.IsZero() {
		return errors.New("it does not say when the history began")
	}
	if len(doc.Series) > MaxSeries {
		return fmt.Errorf("it holds %d series, more than the %d there can be", len(doc.Series), MaxSeries)
	}
	out := map[Key]*series{}
	for _, fs := range doc.Series {
		if !knownKey(fs.Key) {
			return fmt.Errorf("it holds a series this build does not know (%s %q %s)", fs.Group, fs.Subject, fs.Metric)
		}
		if out[fs.Key] != nil {
			return fmt.Errorf("it holds the series %s %q %s twice", fs.Group, fs.Subject, fs.Metric)
		}
		if len(fs.Tiers) != numTiers || math.IsNaN(fs.Capacity) || fs.Capacity < 0 {
			return fmt.Errorf("the series %s %q %s is damaged", fs.Group, fs.Subject, fs.Metric)
		}
		s := &series{key: fs.Key, capacity: fs.Capacity}
		for i, spec := range tierSpecs {
			ft := fs.Tiers[i]
			mean, ok1 := bytesFloats(ft.Mean, spec.size)
			ok2 := true
			var peak []float32
			if i > 0 {
				peak, ok2 = bytesFloats(ft.Max, spec.size)
			} else if len(ft.Max) != 0 {
				ok2 = false
			}
			if ft.Step != spec.step || ft.Last < 0 || ft.N < 0 || !ok1 || !ok2 {
				return fmt.Errorf("the series %s %q %s is damaged", fs.Group, fs.Subject, fs.Metric)
			}
			s.tiers[i] = tier{last: ft.Last, n: ft.N, mean: mean, max: peak}
		}
		out[fs.Key] = s
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.series = out
	r.since = doc.Since
	r.prev = time.Time{}
	r.disks, r.ifaces = map[string]*diskState{}, map[string]*ifaceState{}
	r.members = time.Time{}
	return nil
}

// knownKey reports whether k is a series this build records.
func knownKey(k Key) bool {
	if k.Subject != "" && !validSubject(k.Subject) {
		return false
	}
	switch k.Group {
	case GroupDisk:
		return k.Metric == "read" || k.Metric == "write" || (k.Metric == "busy" && k.Subject != "")
	case GroupNet:
		return k.Metric == "in" || k.Metric == "out"
	case GroupSystem:
		return k.Subject == "" && (k.Metric == "cpu" || k.Metric == "load" || k.Metric == "memory")
	case GroupSpace:
		return k.Subject != "" && k.Metric == "used"
	case GroupClients:
		return k.Subject == "smb" && k.Metric == "connected"
	}
	return false
}
