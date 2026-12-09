package history

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

// memFS is a fake host: files by path, and the names of directories.
type memFS struct {
	files map[string]string
	dirs  map[string][]string
}

func (m *memFS) ReadInto(path string, buf []byte) ([]byte, error) {
	s, ok := m.files[path]
	if !ok {
		return nil, fmt.Errorf("open %s: %w", path, os.ErrNotExist)
	}
	return append(buf[:0], s...), nil
}

func (m *memFS) ReadDirNames(path string) ([]string, error) {
	d, ok := m.dirs[path]
	if !ok {
		return nil, fmt.Errorf("open %s: %w", path, os.ErrNotExist)
	}
	return d, nil
}

func (m *memFS) Exists(path string) bool {
	_, ok := m.files[path]
	return ok
}

// host makes a fake host with disks sda and nvme0n1 (and loop0, which is
// left out) and the interfaces lo, vmbr0 and a tap in the bridge.
func host() *memFS {
	return &memFS{
		files: map[string]string{
			"/sys/class/net/vmbr0/operstate":    "up\n",
			"/sys/class/net/tap100i0/operstate": "up\n",
			"/sys/class/net/tap100i0/master":    "",
			"/proc/net/route":                   "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\nvmbr0\t0000A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n",
			"/proc/net/if_inet6":                "",
			"/proc/loadavg":                     "0.50 0.40 0.30 1/100 42\n",
			"/proc/meminfo":                     "MemTotal: 1000 kB\nMemAvailable: 250 kB\n",
		},
		dirs: map[string][]string{"/sys/block": {"loop0", "nvme0n1", "sda"}},
	}
}

// set writes the counters: per disk sectors read and written and busy
// milliseconds; per interface bytes in and out; CPU total and idle ticks.
func (m *memFS) set(disks map[string][3]uint64, ifaces map[string][2]uint64, cpuTotal, cpuIdle uint64) {
	var d strings.Builder
	for name, c := range disks {
		fmt.Fprintf(&d, "   8 0 %s 1 0 %d 0 1 0 %d 0 0 %d 0 0 0 0 0 0 0\n", name, c[0], c[1], c[2])
	}
	m.files["/proc/diskstats"] = d.String()
	var n strings.Builder
	n.WriteString("Inter-| head\n face | head\n")
	for name, c := range ifaces {
		fmt.Fprintf(&n, "%s: %d 0 0 0 0 0 0 0 %d 0 0 0 0 0 0 0\n", name, c[0], c[1])
	}
	m.files["/proc/net/dev"] = n.String()
	m.files["/proc/stat"] = fmt.Sprintf("cpu  %d 0 0 %d 0 0 0 0 0 0\n", cpuTotal-cpuIdle, cpuIdle)
}

var t0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func value(t *testing.T, r *Recorder, k Key, at time.Time) float64 {
	t.Helper()
	s := r.series[k]
	if s == nil {
		return math.NaN()
	}
	m, _ := s.tiers[0].at(tierSpecs[0], floorDiv(at.Unix(), 10))
	return float64(m)
}

func TestRates(t *testing.T) {
	fs := host()
	r := New(fs)
	ifs := map[string][2]uint64{"lo": {0, 0}, "vmbr0": {1000, 2000}, "tap100i0": {0, 0}}
	fs.set(map[string][3]uint64{"sda": {100, 200, 1000}, "nvme0n1": {0, 0, 0}, "loop0": {9, 9, 9}}, ifs, 1000, 800)
	r.Sample(t0)
	// Nothing to compare with yet: no rate, a gap.
	if v := value(t, r, Key{GroupDisk, "sda", "read"}, t0); !math.IsNaN(v) {
		t.Fatalf("first sample gave a rate: %v", v)
	}
	if r.series[Key{GroupDisk, "loop0", "read"}] != nil || r.series[Key{GroupNet, "tap100i0", "in"}] != nil || r.series[Key{GroupNet, "lo", "in"}] != nil {
		t.Fatalf("recorded what is left out: %v", r.series)
	}
	at := t0.Add(10 * time.Second)
	ifs["vmbr0"] = [2]uint64{11000, 2000}
	fs.set(map[string][3]uint64{"sda": {100 + 2000, 200 + 400, 1000 + 5000}, "nvme0n1": {20, 0, 100}, "loop0": {9, 9, 9}}, ifs, 2000, 1600)
	r.Sample(at)
	checks := map[Key]float64{
		{GroupDisk, "sda", "read"}:      2000 * 512 / 10,
		{GroupDisk, "sda", "write"}:     400 * 512 / 10,
		{GroupDisk, "sda", "busy"}:      50,
		{GroupDisk, "nvme0n1", "read"}:  20 * 512 / 10,
		{GroupDisk, "", "read"}:         2020 * 512 / 10,
		{GroupNet, "vmbr0", "in"}:       1000,
		{GroupNet, "vmbr0", "out"}:      0,
		{GroupNet, "", "in"}:            1000,
		{GroupSystem, "", "cpu"}:        20,
		{GroupSystem, "", "load"}:       0.5,
		{GroupSystem, "", "memory"}:     750 * 1024,
		{GroupDisk, "nvme0n1", "write"}: 0,
	}
	for k, want := range checks {
		if v := value(t, r, k, at); math.Abs(v-want) > want*1e-6+1e-6 {
			t.Errorf("%v = %v, want %v", k, v, want)
		}
	}
	if c := r.series[Key{GroupSystem, "", "memory"}].capacity; c != 1000*1024 {
		t.Errorf("memory capacity %v", c)
	}

	// A reboot or a disk that went and came back: counters lower than
	// before give a gap, never a negative rate or a spike.
	at2 := at.Add(10 * time.Second)
	ifs["vmbr0"] = [2]uint64{5, 5}
	fs.set(map[string][3]uint64{"sda": {10, 10, 10}, "nvme0n1": {40, 0, 200}}, ifs, 3000, 2400)
	r.Sample(at2)
	for _, k := range []Key{{GroupDisk, "sda", "read"}, {GroupDisk, "sda", "busy"}, {GroupNet, "vmbr0", "in"}} {
		if v := value(t, r, k, at2); !math.IsNaN(v) {
			t.Errorf("%v after a reset = %v, want a gap", k, v)
		}
	}
	if v := value(t, r, Key{GroupDisk, "nvme0n1", "read"}, at2); v != 20*512/10 {
		t.Errorf("the other disk = %v", v)
	}
	// From the reset values on, rates again.
	at3 := at2.Add(10 * time.Second)
	fs.set(map[string][3]uint64{"sda": {30, 10, 10}, "nvme0n1": {40, 0, 200}}, ifs, 4000, 3200)
	r.Sample(at3)
	if v := value(t, r, Key{GroupDisk, "sda", "read"}, at3); v != 20*512/10 {
		t.Errorf("after the reset = %v", v)
	}

	// A disk missing from one sample starts again when it is back.
	at4 := at3.Add(10 * time.Second)
	fs.set(map[string][3]uint64{"nvme0n1": {40, 0, 200}}, ifs, 5000, 4000)
	r.Sample(at4)
	at5 := at4.Add(10 * time.Second)
	fs.set(map[string][3]uint64{"sda": {1e6, 10, 10}, "nvme0n1": {40, 0, 200}}, ifs, 6000, 4800)
	r.Sample(at5)
	if v := value(t, r, Key{GroupDisk, "sda", "read"}, at5); !math.IsNaN(v) {
		t.Errorf("a disk back after a gap = %v, want a gap", v)
	}

	// A pause longer than 2.5 samples (diskyard stopped, the machine
	// slept) is a gap, not a line across it.
	at6 := at5.Add(5 * time.Minute)
	fs.set(map[string][3]uint64{"sda": {2e6, 10, 10}, "nvme0n1": {40, 0, 200}}, ifs, 7000, 5600)
	r.Sample(at6)
	if v := value(t, r, Key{GroupDisk, "sda", "read"}, at6); !math.IsNaN(v) {
		t.Errorf("after a pause = %v", v)
	}
	// The clock going back adds nothing.
	r.Sample(at6.Add(-time.Hour))

	// A counter that jumps by more than any disk moves is dropped.
	at7 := at6.Add(10 * time.Second)
	fs.set(map[string][3]uint64{"sda": {2e6 + 1e12, 10, 10}, "nvme0n1": {40, 0, 200}}, ifs, 8000, 6400)
	r.Sample(at7)
	if v := value(t, r, Key{GroupDisk, "sda", "read"}, at7); !math.IsNaN(v) {
		t.Errorf("a wrapped counter = %v", v)
	}
}

func TestReadFailureIsNoted(t *testing.T) {
	fs := host()
	r := New(fs)
	r.Sample(t0)
	v := r.View(Ranges["hour"], t0)
	joined := strings.Join(v.Notes, "\n")
	if !strings.Contains(joined, "/proc/diskstats could not be read") || !strings.Contains(joined, "/proc/stat could not be read") {
		t.Fatalf("notes %q", v.Notes)
	}
	fs.set(nil, nil, 1, 1)
	r.Sample(t0.Add(10 * time.Second))
	v = r.View(Ranges["hour"], t0.Add(10*time.Second))
	if strings.Contains(strings.Join(v.Notes, "\n"), "/proc/diskstats") {
		t.Fatalf("a read that works again is still noted: %q", v.Notes)
	}
}

func TestDownsamplingAndView(t *testing.T) {
	r := New(host())
	k := Key{GroupSystem, "", "cpu"}
	s := r.get(k)
	r.since = t0
	// Six samples in one minute: 10, 20, ... 60; then nothing for a minute;
	// then one sample.
	for i := 0; i < 6; i++ {
		s.add(t0.Add(time.Duration(i)*10*time.Second).Unix(), float64(10*(i+1)))
	}
	s.add(t0.Add(2*time.Minute).Unix(), 5)
	m, p := s.tiers[1].at(tierSpecs[1], t0.Unix()/60)
	if m != 35 || p != 60 {
		t.Fatalf("minute: mean %v peak %v", m, p)
	}
	if m, _ := s.tiers[1].at(tierSpecs[1], t0.Unix()/60+1); !math.IsNaN(float64(m)) {
		t.Fatalf("the empty minute is %v, want a gap", m)
	}
	m, p = s.tiers[2].at(tierSpecs[2], t0.Unix()/900)
	if math.Abs(float64(m)-215.0/7) > 1e-4 || p != 60 {
		t.Fatalf("15 minutes: mean %v peak %v", m, p)
	}

	now := t0.Add(2*time.Minute + 5*time.Second)
	v := r.View(Ranges["hour"], now)
	if len(v.Series) != 1 || v.Step != 10 || len(v.Series[0].Mean) != 360 || v.Series[0].Peak != nil {
		t.Fatalf("hour view %+v", v)
	}
	sv := v.Series[0]
	if *sv.Now != 5 || *sv.Max != 60 || math.Abs(*sv.Average-215.0/7) > 1e-9 || sv.Unit != "%" {
		t.Errorf("now %v avg %v max %v", *sv.Now, *sv.Average, *sv.Max)
	}
	if !v.End.Equal(now) || v.Start.Unix()%10 != 0 || v.End.Sub(v.Start) > time.Hour+10*time.Second {
		t.Errorf("span %v - %v", v.Start, v.End)
	}
	// The day view joins two minutes a point: the first point holding the
	// six samples (12:00 and 12:01) and the next one sample.
	d := r.View(Ranges["day"], now)
	dv := d.Series[0]
	if d.Step != 120 || len(dv.Mean) != 720 {
		t.Fatalf("day view step %d len %d", d.Step, len(dv.Mean))
	}
	last := len(dv.Mean) - 1
	if dv.Mean[last] != 5 || dv.Mean[last-1] != 35 || dv.Peak[last-1] != 60 || !math.IsNaN(float64(dv.Mean[0])) {
		t.Errorf("day points %v %v %v", dv.Mean[last-1], dv.Peak[last-1], dv.Mean[last])
	}
	// Long after, "now" is null but the average stays.
	later := r.View(Ranges["day"], now.Add(10*time.Minute))
	if later.Series[0].Now != nil || later.Series[0].Average == nil {
		t.Errorf("stale now %v", later.Series[0].Now)
	}
	// Nothing in range: the series is not listed.
	if v := r.View(Ranges["hour"], now.Add(2*time.Hour)); len(v.Series) != 0 {
		t.Errorf("old series listed: %d", len(v.Series))
	}
	// JSON: gaps are null.
	b, err := Numbers{1.5, float32(math.NaN()), 1e9}.MarshalJSON()
	if err != nil || string(b) != "[1.5,null,1e+09]" {
		t.Errorf("%s %v", b, err)
	}
}

func TestRingWrapsAndClears(t *testing.T) {
	spec := tierSpecs[0]
	tr := newTier(spec, false)
	base := t0.Unix()
	for i := int64(0); i < 400; i++ {
		tr.add(spec, base+i*10, float32(i))
	}
	if m, _ := tr.at(spec, (base+399*10)/10); m != 399 {
		t.Fatalf("newest %v", m)
	}
	if m, _ := tr.at(spec, (base+39*10)/10); !math.IsNaN(float64(m)) {
		t.Fatalf("a bucket older than the ring = %v", m)
	}
	if m, _ := tr.at(spec, (base+40*10)/10); m != 40 {
		t.Fatalf("the oldest kept %v", m)
	}
	// A jump of more than the ring clears it all.
	tr.add(spec, base+10000*10, 1)
	if m, _ := tr.at(spec, (base+9999*10)/10); !math.IsNaN(float64(m)) {
		t.Fatalf("after a jump %v", m)
	}
}

func TestCaps(t *testing.T) {
	r := New(host())
	for i := 0; i < MaxPools; i++ {
		r.get(Key{GroupSpace, fmt.Sprintf("pool%02d", i), "used"}).add(t0.Unix()+int64(i)*10, 1)
	}
	// A new pool past the cap takes the place of the one seen longest ago.
	if s := r.get(Key{GroupSpace, "newpool", "used"}); s == nil {
		t.Fatal("no room made")
	}
	if r.series[Key{GroupSpace, "pool00", "used"}] != nil || r.series[Key{GroupSpace, "pool01", "used"}] == nil {
		t.Fatal("the wrong pool was dropped")
	}
	n := 0
	for k := range r.series {
		if k.Group == GroupSpace {
			n++
		}
	}
	if n != MaxPools {
		t.Fatalf("%d pools", n)
	}
	// More disks than the cap: the first 32 by name, and a note.
	fs := host()
	var names []string
	for i := 0; i < 40; i++ {
		names = append(names, fmt.Sprintf("sd%c%c", 'a'+i/26, 'a'+i%26))
	}
	fs.dirs["/sys/block"] = names
	fs.set(nil, nil, 1, 1)
	r2 := New(fs)
	r2.Sample(t0)
	if len(r2.disks) != MaxDisks || r2.disks["sdaa"] == nil || r2.disks["sdbn"] != nil {
		t.Fatalf("%d disks", len(r2.disks))
	}
	if !strings.Contains(strings.Join(r2.View(Ranges["hour"], t0).Notes, " "), "Only the first 32 disks") {
		t.Error("no note")
	}
}

func filled(t *testing.T) *Recorder {
	t.Helper()
	fs := host()
	r := New(fs)
	r.Extra = func() []Reading {
		return []Reading{{Key: Key{GroupSpace, "tank", "used"}, Value: 4e12, Capacity: 8e12}}
	}
	for i := 0; i < 5; i++ {
		fs.set(map[string][3]uint64{"sda": {uint64(i) * 1000, 0, 0}}, map[string][2]uint64{"vmbr0": {uint64(i) * 100, 0}}, uint64(i+1)*1000, uint64(i+1)*500)
		r.Sample(t0.Add(time.Duration(i) * 10 * time.Second))
	}
	return r
}

func TestFileRoundTrip(t *testing.T) {
	r := filled(t)
	data, err := r.Encode(t0)
	if err != nil {
		t.Fatal(err)
	}
	back := New(host())
	if err := back.Decode(data); err != nil {
		t.Fatal(err)
	}
	now := t0.Add(time.Minute)
	for _, name := range []string{"hour", "day", "month", "year"} {
		a, _ := json.Marshal(r.View(Ranges[name], now).Series)
		b, _ := json.Marshal(back.View(Ranges[name], now).Series)
		if !bytes.Equal(a, b) {
			t.Fatalf("%s differs after the round trip", name)
		}
	}
	if !back.Since().Equal(r.Since()) {
		t.Fatalf("since %v %v", back.Since(), r.Since())
	}
	if len(data) > MaxFileBytes {
		t.Fatalf("file %d bytes", len(data))
	}
	// An empty recorder has nothing to save.
	if d, err := New(host()).Encode(t0); d != nil || err != nil {
		t.Fatalf("%v %v", d, err)
	}
}

func gz(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestDamagedAndNewerFiles(t *testing.T) {
	good, err := filled(t).Encode(t0)
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	zr, _ := gzip.NewReader(bytes.NewReader(good))
	_, _ = raw.ReadFrom(zr)
	plain := raw.String()
	cases := map[string][]byte{
		"not gzip":       []byte("{}"),
		"cut short":      good[:len(good)/2],
		"not json":       gz(t, "hello"),
		"no version":     gz(t, `{"since":"2026-01-01T00:00:00Z","series":[]}`),
		"no since":       gz(t, `{"version":1,"series":[]}`),
		"unknown field":  gz(t, strings.Replace(plain, `"version":1`, `"version":1,"extra":2`, 1)),
		"unknown series": gz(t, strings.Replace(plain, `"metric":"busy"`, `"metric":"heat"`, 1)),
		"wrong step":     gz(t, strings.Replace(plain, `"step":10,`, `"step":11,`, 1)),
		"short tier":     gz(t, strings.Replace(plain, `"mean":"`, `"mean":"AAAA`, 1)),
	}
	for name, data := range cases {
		r := filled(t)
		before, _ := json.Marshal(r.View(Ranges["hour"], t0).Series)
		err := r.Decode(data)
		if err == nil || errors.Is(err, ErrNewer) {
			t.Errorf("%s: %v", name, err)
		}
		after, _ := json.Marshal(r.View(Ranges["hour"], t0).Series)
		if !bytes.Equal(before, after) {
			t.Errorf("%s: a refused file changed the history", name)
		}
	}
	newer := gz(t, strings.Replace(plain, `"version":1`, `"version":2`, 1))
	if err := New(host()).Decode(newer); !errors.Is(err, ErrNewer) {
		t.Errorf("newer: %v", err)
	}
}

func TestForecast(t *testing.T) {
	now := time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)
	today := now.Unix() / 86400
	mk := func(f func(day int) float64, days int) *series {
		s := newSeries(Key{GroupSpace, "tank", "used"})
		s.capacity = 1000
		for d := -days + 1; d <= 0; d++ {
			s.add((today+int64(d))*86400+3600, f(d))
		}
		return s
	}
	// 1 a day from 500, now 500 at day 0: 500 days to full.
	f := mk(func(d int) float64 { return 500 + float64(d) }, 30).forecast(now)
	if f == nil || math.Abs(f.Days-500) > 1 || f.BasedOnDays != 30 || f.BytesPerDay != 1 {
		t.Fatalf("steady %+v", f)
	}
	for name, s := range map[string]*series{
		"too few days": mk(func(d int) float64 { return 500 + float64(d) }, 13),
		"flat":         mk(func(d int) float64 { return 500 }, 30),
		"falling":      mk(func(d int) float64 { return 500 - float64(d) }, 30),
		"tiny growth":  mk(func(d int) float64 { return 500 + 0.001*float64(d) }, 30),
		"noisy":        mk(func(d int) float64 { return 500 + 0.2*float64(d) + 40*math.Sin(float64(d)*2.1) }, 30),
		"too far":      mk(func(d int) float64 { return 10 + 0.4*float64(d) }, 30),
	} {
		if f := s.forecast(now); f != nil {
			t.Errorf("%s: %+v", name, f)
		}
	}
	for days, want := range map[float64]string{0.4: "1 day", 9: "9 days", 20: "3 weeks", 150: "5 months", 800: "2 years"} {
		if got := DurationText(days); got != want {
			t.Errorf("%v: %q", days, got)
		}
	}
}

// Sampling allocates nothing that grows: the files are read into one
// buffer and parsed in place.
func TestSampleAllocations(t *testing.T) {
	fs := host()
	fs.set(map[string][3]uint64{"sda": {1, 1, 1}, "nvme0n1": {1, 1, 1}}, map[string][2]uint64{"vmbr0": {1, 1}, "lo": {1, 1}}, 100, 50)
	r := New(fs)
	r.memberMore = 1 << 30
	at := t0
	r.Sample(at)
	allocs := testing.AllocsPerRun(200, func() {
		at = at.Add(10 * time.Second)
		r.Sample(at)
	})
	// memFS copies into the buffer without allocating; what is left is
	// the closures handed to the parsers.
	if allocs > 4 {
		t.Fatalf("%v allocations a sample", allocs)
	}
}

func BenchmarkSample(b *testing.B) {
	fs := host()
	var disks = map[string][3]uint64{}
	names := []string{}
	for i := 0; i < 12; i++ {
		n := fmt.Sprintf("sd%c", 'a'+i)
		names = append(names, n)
		disks[n] = [3]uint64{1, 1, 1}
	}
	fs.dirs["/sys/block"] = names
	fs.set(disks, map[string][2]uint64{"vmbr0": {1, 1}}, 100, 50)
	r := New(fs)
	r.memberMore = 1 << 30
	at := t0
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		at = at.Add(10 * time.Second)
		r.Sample(at)
	}
}
