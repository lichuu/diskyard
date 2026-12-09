package history

import (
	"bytes"
	"math"
)

// The parsers below read the kernel's own text files. They allocate nothing
// for a line: fields are walked in place, and a name is handed to the caller
// as a slice of the file's bytes. A line they do not understand is skipped,
// never guessed at.

// fields splits line at runs of spaces and tabs into out, reusing it.
func fields(line []byte, out [][]byte) [][]byte {
	out = out[:0]
	i := 0
	for i < len(line) {
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		j := i
		for j < len(line) && line[j] != ' ' && line[j] != '\t' {
			j++
		}
		if j > i {
			out = append(out, line[i:j])
		}
		i = j
	}
	return out
}

// lines calls fn for each line of data, without its newline.
func lines(data []byte, fn func(line []byte)) {
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			fn(data)
			return
		}
		fn(data[:i])
		data = data[i+1:]
	}
}

// parseUint reads a decimal counter; ok is false for anything else.
func parseUint(b []byte) (uint64, bool) {
	if len(b) == 0 || len(b) > 20 {
		return 0, false
	}
	var n uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if n > (^uint64(0)-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

// diskCounters are the counters of one /proc/diskstats line that the
// history uses. Sectors are always 512 bytes there, whatever the disk's own
// sector size.
type diskCounters struct {
	sectorsRead, sectorsWritten, ioTicks uint64
}

// parseDiskstats calls fn for every line of /proc/diskstats it can read:
// "major minor name" and at least 11 counters (every kernel since 2.6; 4.18
// adds 4 for discards and 5.5 two for flushes, which are ignored). The
// counters used are the 3rd (sectors read), 7th (sectors written) and 10th
// (milliseconds the device had I/O in flight). It returns how many lines it
// read.
func parseDiskstats(data []byte, scratch [][]byte, fn func(name []byte, c diskCounters)) int {
	n := 0
	lines(data, func(line []byte) {
		f := fields(line, scratch)
		if len(f) < 14 {
			return
		}
		if _, ok := parseUint(f[0]); !ok {
			return
		}
		r, ok1 := parseUint(f[5])
		w, ok2 := parseUint(f[9])
		t, ok3 := parseUint(f[12])
		if !ok1 || !ok2 || !ok3 {
			return
		}
		n++
		fn(f[2], diskCounters{sectorsRead: r, sectorsWritten: w, ioTicks: t})
	})
	return n
}

// parseNetDev calls fn for every interface line of /proc/net/dev: "name:"
// then 8 receive and 8 transmit counters. The name and the first counter
// can touch ("eth0:123") when the counter is wide. It returns how many lines
// it read.
func parseNetDev(data []byte, scratch [][]byte, fn func(name []byte, rx, tx uint64)) int {
	n := 0
	lines(data, func(line []byte) {
		colon := bytes.IndexByte(line, ':')
		if colon < 0 {
			return // the two header lines
		}
		name := bytes.TrimSpace(line[:colon])
		if len(name) == 0 {
			return
		}
		f := fields(line[colon+1:], scratch)
		if len(f) < 16 {
			return
		}
		rx, ok1 := parseUint(f[0])
		tx, ok2 := parseUint(f[8])
		if !ok1 || !ok2 {
			return
		}
		n++
		fn(name, rx, tx)
	})
	return n
}

// cpuTimes is the first line of /proc/stat: the time all CPUs together
// spent, in clock ticks. Guest time is already counted in user and nice.
type cpuTimes struct {
	total, idle uint64
}

// parseStat reads the "cpu" line of /proc/stat: user nice system idle
// iowait irq softirq steal (later fields, guest time, are counted in the
// first two already). Idle is idle plus iowait. ok is false without a line
// of at least four counters.
func parseStat(data []byte, scratch [][]byte) (t cpuTimes, ok bool) {
	lines(data, func(line []byte) {
		if ok || !bytes.HasPrefix(line, []byte("cpu ")) {
			return
		}
		f := fields(line, scratch)
		if len(f) < 5 {
			return
		}
		var v [8]uint64
		for i := 1; i < len(f) && i <= 8; i++ {
			n, good := parseUint(f[i])
			if !good {
				return
			}
			v[i-1] = n
		}
		for _, n := range v {
			t.total += n
		}
		t.idle = v[3] + v[4]
		ok = true
	})
	return t, ok
}

// parseLoadavg reads the one-minute load average, the first field of
// /proc/loadavg.
func parseLoadavg(data []byte, scratch [][]byte) (float64, bool) {
	f := fields(bytes.TrimSpace(data), scratch)
	if len(f) < 3 {
		return 0, false
	}
	return parseDecimal(f[0])
}

// parseDecimal reads "12.34" (the kernel prints two decimals) without
// allocating.
func parseDecimal(b []byte) (float64, bool) {
	whole, frac, _ := bytes.Cut(b, []byte("."))
	w, ok := parseUint(whole)
	if !ok {
		return 0, false
	}
	v := float64(w)
	if len(frac) > 0 {
		if len(frac) > 6 {
			frac = frac[:6]
		}
		f, ok := parseUint(frac)
		if !ok {
			return 0, false
		}
		v += float64(f) / math.Pow10(len(frac))
	}
	return v, true
}

// parseMeminfo reads MemTotal and MemAvailable from /proc/meminfo, in
// bytes. ok is false when either is missing (MemAvailable is there since
// Linux 3.14) or when available exceeds total.
func parseMeminfo(data []byte, scratch [][]byte) (total, available uint64, ok bool) {
	var haveT, haveA bool
	lines(data, func(line []byte) {
		var dst *uint64
		var have *bool
		switch {
		case bytes.HasPrefix(line, []byte("MemTotal:")):
			dst, have = &total, &haveT
		case bytes.HasPrefix(line, []byte("MemAvailable:")):
			dst, have = &available, &haveA
		default:
			return
		}
		f := fields(line, scratch)
		if len(f) != 3 || string(f[2]) != "kB" {
			return
		}
		n, good := parseUint(f[1])
		if !good || n > 1<<50 {
			return
		}
		*dst, *have = n*1024, true
	})
	return total, available, haveT && haveA && available <= total && total > 0
}
