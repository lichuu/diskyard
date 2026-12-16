package driver

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
)

// testPacks makes n data packs of size bytes each, with random IDs.
func testPacks(rng *rand.Rand, n int, size int64) []rusticPack {
	packs := make([]rusticPack, n)
	for i := range packs {
		var id [8]byte
		binary.BigEndian.PutUint64(id[:], rng.Uint64())
		packs[i] = rusticPack{key: binary.BigEndian.Uint64(id[:]), size: size, bucket: binary.LittleEndian.Uint32(id[:]), data: true}
	}
	return packs
}

// rusticSelects is the packs Rustic 0.12 reads of --read-data-subset=n/m:
// rustic_core's id.as_u32() % m == n % m.
func rusticSelects(packs []rusticPack, n, m int) int {
	c := 0
	for _, p := range packs {
		if p.bucket%uint32(m) == uint32(n%m) {
			c++
		}
	}
	return c
}

// subsetShare is the share of a percentage or size, in percent.
func subsetShare(t *testing.T, subset string, packs []rusticPack) float64 {
	t.Helper()
	var total int64
	for _, p := range packs {
		total += p.size
	}
	var pct float64
	switch {
	case strings.HasSuffix(subset, "%"):
		if _, err := fmt.Sscanf(subset, "%g%%", &pct); err != nil {
			t.Fatal(err)
		}
	default:
		size, err := parseSubsetSize(subset)
		if err != nil {
			t.Fatal(err)
		}
		size = min(size, total)
		pct = float64(size) / float64(total) * 100
	}
	return pct
}

// resticReads is how many of n packs restic 0.18 reads of a share
// (cmd_check.go: selectRandomPacksByPercentage).
func resticReads(n int, pct float64) int {
	k := int(float64(n) * pct / 100)
	if n > 0 && k < 1 {
		k = 1
	}
	return k
}

func TestPlanRusticReadReadsAllForTheWhole(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	packs := testPacks(rng, 40, 16<<20)
	for _, subset := range []string{"100%", "100.0%", "1/1", "640M", "1T", "60%", "50.1%"} {
		plan, err := planRusticRead(subset, packs, rng.IntN)
		if err != nil {
			t.Fatalf("%s: %v", subset, err)
		}
		if plan.m != 1 || plan.read != 40 || plan.readBytes != 40*16<<20 {
			t.Errorf("%s: %+v, want every pack", subset, plan)
		}
		if got := plan.describe(subset); got != "Subset "+subset+": Rustic reads every pack (40, 671 MB)" {
			t.Errorf("%s: %q", subset, got)
		}
	}
}

func TestPlanRusticReadTinyRepository(t *testing.T) {
	// One small data pack and one tree pack: restic reads one of them
	// for any percentage or size; Rustic reads both, as no group would
	// surely hold the data pack.
	rng := rand.New(rand.NewPCG(3, 4))
	two := append(testPacks(rng, 1, 900), testPacks(rng, 1, 300)...)
	two[1].data = false
	for _, subset := range []string{"5%", "0.01%", "50%", "1M", "1", "899"} {
		for range 50 {
			plan, err := planRusticRead(subset, two, rng.IntN)
			if err != nil {
				t.Fatal(err)
			}
			if plan.m != 1 || plan.read != 2 || plan.readData != 1 {
				t.Fatalf("%s of one data pack: %+v", subset, plan)
			}
		}
	}
	// No pack at all, or only trees: nothing to read, nothing goes wrong.
	for _, packs := range [][]rusticPack{nil, two[1:]} {
		plan, err := planRusticRead("5%", packs, rng.IntN)
		if err != nil || plan.m != 1 || plan.read != len(packs) {
			t.Errorf("%d packs: %+v, %v", len(packs), plan, err)
		}
	}
	plan, _ := planRusticRead("5%", nil, rng.IntN)
	if got := plan.describe("5%"); got != "Subset 5%: Rustic reads every pack (0, 0 B)" {
		t.Errorf("%q", got)
	}
}

func TestPlanRusticReadPercentagesAndSizes(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	for _, count := range []int{2, 3, 7, 20, 100, 1000, 5000} {
		packs := testPacks(rng, count, 4<<20)
		trees := testPacks(rng, count/5, 1<<20)
		for i := range trees {
			trees[i].data = false
		}
		packs = append(packs, trees...)
		total := int64(count)*4<<20 + int64(len(trees))<<20
		for _, subset := range []string{"0.001%", "0.5%", "1%", "5%", "10%", "12.5%", "33.3%", "33.34%", "49%", "50%", "1", "1k", "4M", "5M", "100M", "1G"} {
			pct := subsetShare(t, subset, packs)
			for range 20 {
				plan, err := planRusticRead(subset, packs, rng.IntN)
				if err != nil {
					t.Fatalf("%s: %v", subset, err)
				}
				if plan.read < resticReads(len(packs), pct) || plan.readData < resticReads(count, min(pct, 100)) {
					t.Fatalf("%s of %d packs: %+v, restic reads %d", subset, len(packs), plan, resticReads(len(packs), pct))
				}
				if plan.packs != len(packs) || plan.data != count || plan.bytes != total {
					t.Fatalf("%s: %+v", subset, plan)
				}
				if plan.m == 1 && count >= 1000 && pct <= 10 {
					t.Fatalf("%s of %d packs reads every pack", subset, count)
				}
				if plan.m == 1 {
					if plan.read != len(packs) || plan.readBytes != total {
						t.Fatalf("%s: %+v", subset, plan)
					}
					continue
				}
				// What Rustic will really read of the group passed to it.
				if got := rusticSelects(packs, plan.n, plan.m); got != plan.read {
					t.Fatalf("%s: plan says %d packs, Rustic reads %d", subset, plan.read, got)
				}
				if plan.n < 1 || plan.n > plan.m || plan.readData == 0 {
					t.Fatalf("%s: %+v", subset, plan)
				}
				// m is no larger than the share asked for allows.
				if float64(plan.m) > math.Floor(100/pct) {
					t.Fatalf("%s: group of %d is a smaller share than asked", subset, plan.m)
				}
			}
		}
	}
}

func TestPlanRusticReadDrawsEveryPack(t *testing.T) {
	// Over many runs every pack is read at some point, not only those
	// in the fuller groups.
	rng := rand.New(rand.NewPCG(7, 8))
	packs := testPacks(rng, 50, 1<<20)
	seen := map[uint64]bool{}
	for range 2000 {
		plan, err := planRusticRead("10%", packs, rng.IntN)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range packs {
			if p.bucket%uint32(plan.m) == uint32(plan.n%plan.m) {
				seen[p.key] = true
			}
		}
	}
	if len(seen) != len(packs) {
		t.Fatalf("read %d of %d packs over 2000 checks", len(seen), len(packs))
	}
}

func TestPlanRusticReadGroups(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 10))
	packs := testPacks(rng, 30, 1000)
	covered := 0
	for n := 1; n <= 4; n++ {
		subset := fmt.Sprintf("%d/4", n)
		plan, err := planRusticRead(subset, packs, rng.IntN)
		if err != nil {
			t.Fatal(err)
		}
		if plan.n != n || plan.m != 4 || plan.read != rusticSelects(packs, n, 4) {
			t.Fatalf("%s: %+v", subset, plan)
		}
		covered += plan.read
	}
	if covered != 30 {
		t.Fatalf("groups 1/4 to 4/4 read %d of 30 packs", covered)
	}

	// A group that holds no pack reads nothing, and the log says so.
	two := []rusticPack{{key: 1, size: 10, bucket: 0, data: true}, {key: 2, size: 10, bucket: 1, data: true}}
	plan, err := planRusticRead("2/4", two, rng.IntN)
	if err != nil || plan.read != 0 || plan.n != 2 || plan.m != 4 {
		t.Fatalf("%+v, %v", plan, err)
	}
	if got := plan.describe("2/4"); got != "Subset 2/4: Rustic reads no pack: group 2/4 holds none of the 2 packs, so only the structure is checked" {
		t.Fatalf("%q", got)
	}
	plan, _ = planRusticRead("4/4", two, rng.IntN)
	if plan.read != 1 || plan.n != 4 {
		t.Fatalf("4/4: %+v", plan)
	}
	if got := plan.describe("4/4"); got != "Subset 4/4: Rustic reads group 4/4, 1 of 2 packs (1 of 2 with file data, 10 B of 20 B)" {
		t.Fatalf("%q", got)
	}
}

func TestPlanRusticReadRefusesInvalid(t *testing.T) {
	packs := testPacks(rand.New(rand.NewPCG(11, 12)), 5, 10)
	for _, subset := range []string{"", "0%", "0.0%", "101%", "-5%", "0/3", "4/3", "1/0", "0", "1/99999999999", "1P", "x", "5%%", "1/2/3", "99999999999T"} {
		if plan, err := planRusticRead(subset, packs, func(int) int { return 0 }); err == nil {
			t.Errorf("%q was accepted: %+v", subset, plan)
		}
	}
}

func TestParseSubsetSize(t *testing.T) {
	for in, want := range map[string]int64{"1": 1, "500": 500, "1k": 1024, "2K": 2048, "500M": 500 << 20, "3g": 3 << 30, "1T": 1 << 40} {
		if got, err := parseSubsetSize(in); err != nil || got != want {
			t.Errorf("%s = %d, %v; want %d", in, got, err, want)
		}
	}
}

func TestReadRusticIndexPacks(t *testing.T) {
	id := func(prefix string) string { return prefix + strings.Repeat("0", 64-len(prefix)) }
	out := "Data PackId(" + id("0300000001") + ") 17172699 \n" +
		"Tree PackId(" + id("ff") + ") 1279 2026-12-01 03:00:00\n" +
		"\n" +
		"Data PackId(" + id("0300000001") + ") 17172699 \n" // listed by two index files
	packs, err := readRusticIndexPacks(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(packs) != 2 {
		t.Fatalf("%+v", packs)
	}
	if packs[0].bucket != 3 || packs[0].size != 17172699 || packs[1].bucket != 0xff || packs[1].size != 1279 {
		t.Fatalf("%+v", packs)
	}
	for _, bad := range []string{
		"Data PackId(" + id("03") + ")\n",
		"Data " + id("03") + " 10\n",
		"Blob PackId(" + id("03") + ") 10\n",
		"Data PackId(" + id("03")[:63] + ") 10\n",
		"[INFO] something\n",
	} {
		if _, err := readRusticIndexPacks(strings.NewReader(bad)); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}
