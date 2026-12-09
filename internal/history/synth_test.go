package history

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// dirFS reads a fake host's files under a directory, as System does with
// its Root.
type dirFS string

func (d dirFS) ReadInto(path string, buf []byte) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(string(d), path))
	if err != nil {
		return nil, err
	}
	return append(buf[:0], b...), nil
}

func (d dirFS) ReadDirNames(path string) ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(string(d), path))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out, nil
}

func (d dirFS) Exists(path string) bool {
	_, err := os.Lstat(filepath.Join(string(d), path))
	return err == nil
}

// The pretend server's files go through the real parsers and give back the
// model's own rates, with the Proxmox-like interfaces left out as on a real
// host.
func TestFakeHostThroughTheParsers(t *testing.T) {
	dir := t.TempDir()
	m := DemoModel()
	r := New(dirFS(dir))
	at := t0
	for i := 0; i < 2; i++ {
		if err := WriteFakeHost(dir, m, at); err != nil {
			t.Fatal(err)
		}
		r.Sample(at)
		at = at.Add(10 * time.Second)
	}
	last := t0.Add(10 * time.Second)
	got := map[string]bool{}
	for k := range r.series {
		got[k.Group+" "+k.Subject] = true
	}
	for _, want := range []string{"disk sda", "disk nvme0n1", "disk sdd", "net vmbr0", "net tailscale0", "system "} {
		if !got[want] {
			t.Errorf("%q not recorded: %v", want, got)
		}
	}
	for _, left := range []string{"disk loop0", "disk zram0", "disk dm-0", "disk sda1", "net lo", "net enp3s0", "net tap100i0", "net veth101i0", "net fwbr102i0"} {
		if got[left] {
			t.Errorf("%q recorded", left)
		}
	}
	// The rate over 10 s is the model's mean over them; compare with its
	// value in the middle, which is close for waves of 70 s and longer.
	mid := float64(t0.Unix()) + 5
	for _, k := range []Key{{GroupDisk, "sda", "read"}, {GroupNet, "vmbr0", "in"}, {GroupSystem, "", "cpu"}, {GroupDisk, "", "write"}} {
		want := m.rate(k, mid)
		v := value(t, r, k, last)
		if math.Abs(v-want) > want*0.1 {
			t.Errorf("%v = %v, model %v", k, v, want)
		}
	}
	if v := value(t, r, Key{GroupDisk, "sdd", "read"}, last); v != 0 {
		t.Errorf("the sleeping disk reads %v", v)
	}
}

func TestSeedIsDeterministicAndFull(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 3, 7, 0, time.UTC)
	seeded := func() *Recorder {
		r := New(host())
		r.Seed(DemoModel(), now, 400)
		return r
	}
	a, b := seeded(), seeded()
	for _, name := range []string{"hour", "day", "month", "year"} {
		va, vb := a.View(Ranges[name], now), b.View(Ranges[name], now)
		ja, _ := json.Marshal(va)
		jb, _ := json.Marshal(vb)
		if !bytes.Equal(ja, jb) {
			t.Fatalf("%s: two seeds differ", name)
		}
		if len(va.Series) == 0 {
			t.Fatalf("%s: nothing seeded", name)
		}
		for _, s := range va.Series {
			gaps := 0
			for _, x := range s.Mean {
				if math.IsNaN(float64(x)) {
					gaps++
				}
			}
			// At most the point in progress and the oldest, partly before the
			// ring, are empty.
			if gaps > 2 {
				t.Errorf("%s %v: %d gaps", name, s.Key, gaps)
			}
		}
	}
	if !a.Since().Equal(now.Add(-400 * 24 * time.Hour)) {
		t.Errorf("since %v", a.Since())
	}
	// A pool read later gets a past that fills towards its size, so the
	// forecast has something to say.
	a.Extra = func() []Reading {
		return []Reading{{Key: Key{GroupSpace, "tank", "used"}, Value: 12e12, Capacity: 24e12}}
	}
	a.FS = host()
	a.Sample(now)
	v := a.View(Ranges["year"], now)
	var space *SeriesView
	for i := range v.Series {
		if v.Series[i].Group == GroupSpace {
			space = &v.Series[i]
		}
	}
	if space == nil || space.FullIn == nil || space.FullIn.Days < 400 || space.FullIn.Days > 900 {
		t.Fatalf("space %+v", space)
	}
}

func BenchmarkSeed(b *testing.B) {
	now := time.Date(2026, 6, 1, 10, 3, 7, 0, time.UTC)
	for i := 0; i < b.N; i++ {
		New(host()).Seed(DemoModel(), now, 730)
	}
}
