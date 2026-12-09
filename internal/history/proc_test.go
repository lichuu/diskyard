package history

import (
	"math"
	"testing"
)

// From a 6.8 kernel (17 counters), a 4.15 kernel (11 counters), and the
// short partition form of 2.6.25 and older (4 counters), with odd lines.
const diskstats = `   7       0 loop0 52 0 2118 12 0 0 0 0 0 20 12 0 0 0 0 0 0
   8       0 sda 228433 48871 22312702 93814 159937 263713 15934496 352930 0 182416 485262 0 0 0 0 15876 38517
   8       1 sda1 228250 48871 22305046 93756 159937 263713 15934496 352930 0 182304 446686 0 0 0 0 0 0
 259       0 nvme0n1 1543 0 98214 233 18 2 160 3 0 404 237
   8      17 sdb1 155 9938 23 56
 253       0 dm-0 1 2 3
garbage
   8      32 sdc 1 0 x 0 0 0 0 0 0 0 0
`

func TestParseDiskstats(t *testing.T) {
	got := map[string]diskCounters{}
	n := parseDiskstats([]byte(diskstats), nil, func(name []byte, c diskCounters) { got[string(name)] = c })
	// Every whole line is read (which names count is decided elsewhere);
	// the short form, the three-counter line, a bad number and garbage are not.
	if n != 4 || len(got) != 4 {
		t.Fatalf("read %d lines: %v", n, got)
	}
	if c := got["sda"]; c != (diskCounters{sectorsRead: 22312702, sectorsWritten: 15934496, ioTicks: 182416}) {
		t.Errorf("sda %+v", c)
	}
	if c := got["nvme0n1"]; c != (diskCounters{sectorsRead: 98214, sectorsWritten: 160, ioTicks: 404}) {
		t.Errorf("nvme0n1 (11 counters) %+v", c)
	}
	if _, ok := got["sdb1"]; ok || got["dm-0"] != (diskCounters{}) {
		t.Error("the short partition form was read")
	}
}

func TestParseNetDev(t *testing.T) {
	data := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1234 10 0 0 0 0 0 0 1234 10 0 0 0 0 0 0
enp3s0:18446744073709551615 1 0 0 0 0 0 0 99 1 0 0 0 0 0 0
vmbr0: 5 1 0 0 0 0 0 0 7 1 0 0 0 0 0 0
short: 1 2 3
bad: x 1 0 0 0 0 0 0 9 1 0 0 0 0 0 0
`
	got := map[string][2]uint64{}
	n := parseNetDev([]byte(data), nil, func(name []byte, rx, tx uint64) { got[string(name)] = [2]uint64{rx, tx} })
	if n != 3 {
		t.Fatalf("read %d: %v", n, got)
	}
	if got["enp3s0"] != [2]uint64{math.MaxUint64, 99} || got["vmbr0"] != [2]uint64{5, 7} || got["lo"] != [2]uint64{1234, 1234} {
		t.Errorf("%v", got)
	}
}

func TestParseStat(t *testing.T) {
	cases := []struct {
		data      string
		ok        bool
		total, id uint64
	}{
		{"cpu  10 1 5 100 4 1 1 2 7 0\ncpu0 1 1 1 1 1\n", true, 124, 104},
		{"cpu  10 0 5 100\n", true, 115, 100}, // 2.4: four counters
		{"cpu0 10 0 5 100\nintr 1\n", false, 0, 0},
		{"cpu  10 x 5 100\n", false, 0, 0},
		{"", false, 0, 0},
	}
	for _, c := range cases {
		got, ok := parseStat([]byte(c.data), nil)
		if ok != c.ok || (ok && (got.total != c.total || got.idle != c.id)) {
			t.Errorf("%q: %+v %v", c.data, got, ok)
		}
	}
}

func TestParseLoadavgAndMeminfo(t *testing.T) {
	if v, ok := parseLoadavg([]byte("0.52 0.58 0.59 1/389 12345\n"), nil); !ok || math.Abs(v-0.52) > 1e-9 {
		t.Errorf("load %v %v", v, ok)
	}
	if v, ok := parseLoadavg([]byte("12 0 0 1/1 1\n"), nil); !ok || v != 12 {
		t.Errorf("load %v %v", v, ok)
	}
	for _, bad := range []string{"", "x 1 2", "-1.0 1 1 1/1 1", "1.2.3 1 1"} {
		if _, ok := parseLoadavg([]byte(bad), nil); ok {
			t.Errorf("%q read", bad)
		}
	}
	total, avail, ok := parseMeminfo([]byte("MemTotal:       32768 kB\nMemFree:  100 kB\nMemAvailable:   16384 kB\n"), nil)
	if !ok || total != 32768*1024 || avail != 16384*1024 {
		t.Errorf("%d %d %v", total, avail, ok)
	}
	// Before 3.14 there is no MemAvailable: no reading, not a guess.
	if _, _, ok := parseMeminfo([]byte("MemTotal:       32768 kB\nMemFree:  100 kB\n"), nil); ok {
		t.Error("read without MemAvailable")
	}
	if _, _, ok := parseMeminfo([]byte("MemTotal: 1 kB\nMemAvailable: 2 kB\n"), nil); ok {
		t.Error("available above total was read")
	}
}

func TestNamesKeptAndLeftOut(t *testing.T) {
	for name, want := range map[string]bool{
		"sda": true, "sdab": true, "nvme0n1": true, "nvme10n2": true, "vda": true, "xvda": true, "mmcblk0": true, "hda": true,
		"nvme0c0n1": false, "loop0": false, "ram0": false, "zram0": false, "dm-0": false, "md127": false, "zd0": false,
		"nbd0": false, "sr0": false, "fd0": false, "mmcblk0boot0": false, "mmcblk0rpmb": false, "": false,
	} {
		if PhysicalDiskName(name) != want {
			t.Errorf("%q: want %v", name, want)
		}
	}
	// name, member, physical, up, address
	cases := []struct {
		name                          string
		member, physical, up, address bool
		want                          bool
	}{
		{"lo", false, false, true, true, false},
		{"enp3s0", true, true, true, false, false}, // the port under vmbr0
		{"vmbr0", false, false, true, true, true},
		{"tap100i0", true, false, true, false, false},
		{"veth101i0", true, false, true, false, false},
		{"fwbr102i0", false, false, true, false, false},
		{"eno1", false, true, true, false, true}, // plugged in, no address
		{"eno2", false, true, false, false, false},
		{"tailscale0", false, false, true, true, true},
	}
	for _, c := range cases {
		if Shown(c.name, c.member, c.physical, c.up, c.address) != c.want {
			t.Errorf("%s: want %v", c.name, c.want)
		}
	}
	routes := []byte("Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\nvmbr0\t0000A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n")
	inet6 := []byte("fe800000000000000000000000000001 02 40 20 80 fwbr102i0\n20010db8000000000000000000000001 03 40 00 80 tailscale0\n00000000000000000000000000000001 01 80 10 80       lo\n")
	got := addressedInterfaces(routes, inet6, nil)
	if !got["vmbr0"] || !got["tailscale0"] || got["fwbr102i0"] || got["lo"] || got["Iface"] || len(got) != 2 {
		t.Errorf("%v", got)
	}
}
