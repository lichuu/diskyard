package storage

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func zfsFrom(t *testing.T, listFile, statusFile string, now time.Time) Pool {
	t.Helper()
	var list []zlist
	if listFile != "" {
		list = parseZpoolList(fixture(t, listFile))
	}
	status := parseZpoolStatus(fixture(t, statusFile), time.UTC)
	pools := zfsPools(list, status, nil, now)
	if len(pools) != 1 {
		t.Fatalf("%d pools", len(pools))
	}
	return pools[0]
}

func memberSummary(ms []Member) []string {
	var out []string
	for _, m := range ms {
		out = append(out, fmt.Sprintf("%s %s %s %d/%d/%d", m.Name, m.Role, m.State, deref(m.ReadErrors), deref(m.WriteErrors), deref(m.ChecksumErrors)))
	}
	return out
}

func TestParseZpoolList(t *testing.T) {
	l := parseZpoolList(fixture(t, "zpool_list.txt") + "faulty\t-\t-\t-\tFAULTED\nshort line\n\n")
	if len(l) != 2 {
		t.Fatalf("%+v", l)
	}
	if l[0].name != "tank" || *l[0].size != 3985729650688 || *l[0].alloc != 1215463768064 || *l[0].free != 2770265882624 || l[0].health != "ONLINE" {
		t.Errorf("tank = %+v", l[0])
	}
	if l[1].size != nil || l[1].health != "FAULTED" {
		t.Errorf("faulty = %+v", l[1])
	}
}

func TestZFSHealthyMirror(t *testing.T) {
	p := zfsFrom(t, "zpool_list.txt", "zpool_status_mirror.txt", testNow)
	if p.Name != "tank" || p.State != "healthy" || *p.SizeBytes != 3985729650688 || *p.UsedBytes != 1215463768064 || *p.FreeBytes != 2770265882624 {
		t.Errorf("pool = %+v", p)
	}
	want := []string{
		"ata-WDC_WD40EFRX-68N32N0_WD-TEST0000001 data healthy 0/0/0",
		"ata-WDC_WD40EFRX-68N32N0_WD-TEST0000002 data healthy 0/0/0",
	}
	if got := memberSummary(p.Members); !slices.Equal(got, want) {
		t.Errorf("members = %q", got)
	}
	c := p.LastCheck
	if c == nil || c.Kind != "scrub" || c.InProgress || c.FinishedAt == nil || *c.FinishedAt != "2025-11-09T03:36:46Z" || c.Errors == nil || *c.Errors != 0 {
		t.Errorf("lastCheck = %+v", c)
	}
	if len(p.problems) != 0 {
		t.Errorf("problems = %q", p.problems)
	}

	// The same pool 36 days after its scrub.
	p = zfsFrom(t, "zpool_list.txt", "zpool_status_mirror.txt", time.Date(2025, 12, 15, 4, 0, 0, 0, time.UTC))
	if !slices.Equal(p.problems, []string{"ZFS pool tank was last scrubbed on 2025-11-09, more than 35 days ago; start a scrub."}) {
		t.Errorf("stale scrub problems = %q", p.problems)
	}
	if p.State != "healthy" {
		t.Errorf("a stale scrub does not change the state: %q", p.State)
	}
}

func TestZFSDegradedRaidz2WithSpare(t *testing.T) {
	p := zfsFrom(t, "zpool_list_degraded.txt", "zpool_status_raidz2_degraded.txt", testNow)
	if p.State != "degraded" {
		t.Errorf("state = %q", p.State)
	}
	want := []string{
		"ata-ST8000VN004-2M2101_WTEST0001 data healthy 0/0/0",
		"ata-ST8000VN004-2M2101_WTEST0002 data healthy 0/0/0",
		"ata-ST8000VN004-2M2101_WTEST0003 data failed 23/112/0",
		"ata-ST8000VN004-2M2101_WTEST0007 spare healthy 0/0/0",
		"ata-ST8000VN004-2M2101_WTEST0004 data healthy 0/0/0",
		"ata-ST8000VN004-2M2101_WTEST0005 data healthy 0/0/0",
		"ata-ST8000VN004-2M2101_WTEST0006 data healthy 0/0/4",
		"nvme-Samsung_SSD_980_PRO_1TB_S5TESTNX000004-part1 log healthy 0/0/0",
		"nvme-Samsung_SSD_980_PRO_1TB_S5TESTNX000004-part2 cache healthy 0/0/0",
		"ata-ST8000VN004-2M2101_WTEST0008 spare spare 0/0/0",
	}
	if got := memberSummary(p.Members); !slices.Equal(got, want) {
		t.Errorf("members:\n%s", strings.Join(got, "\n"))
	}
	if p.Members[9].ReadErrors != nil {
		t.Error("a spare's error counts are not shown by zpool and must be null")
	}
	c := p.LastCheck
	if c == nil || c.Kind != "rebuild" || c.InProgress || c.FinishedAt == nil || *c.FinishedAt != "2025-11-10T09:15:02Z" {
		t.Errorf("lastCheck = %+v", c)
	}
	if p.Summary != "Degraded: ata-ST8000VN004-2M2101_WTEST0003 (failed); replace or reconnect it." {
		t.Errorf("summary = %q", p.Summary)
	}
	if len(p.problems) != 2 || !strings.Contains(p.problems[1], "4 checksum") {
		t.Errorf("problems = %q", p.problems)
	}
}

func TestZFSScrubInProgress(t *testing.T) {
	p := zfsFrom(t, "zpool_list.txt", "zpool_status_scrub.txt", testNow)
	c := p.LastCheck
	if c == nil || c.Kind != "scrub" || !c.InProgress || c.FinishedAt != nil || c.PercentDone == nil || *c.PercentDone != 32.28 {
		t.Errorf("lastCheck = %+v", c)
	}
	if p.State != "healthy" || p.Summary != "Healthy: all 2 devices are online; a scrub is running (32.3% done)." {
		t.Errorf("state %q summary %q", p.State, p.Summary)
	}
	if len(p.problems) != 0 {
		t.Errorf("problems = %q", p.problems)
	}
}

func TestZFSResilver(t *testing.T) {
	p := zfsFrom(t, "", "zpool_status_resilver.txt", testNow)
	if p.State != "degraded" || p.SizeBytes != nil {
		t.Errorf("pool = %+v", p)
	}
	want := []string{
		"9418034871256541234 data missing 0/0/0",
		"ata-WDC_WD40EFRX-68N32N0_WD-TEST0000009 data rebuilding 0/0/0",
		"ata-WDC_WD40EFRX-68N32N0_WD-TEST0000002 data healthy 0/0/0",
	}
	if got := memberSummary(p.Members); !slices.Equal(got, want) {
		t.Errorf("members:\n%s", strings.Join(got, "\n"))
	}
	c := p.LastCheck
	if c == nil || c.Kind != "rebuild" || !c.InProgress || c.PercentDone == nil || *c.PercentDone != 10.02 {
		t.Errorf("lastCheck = %+v", c)
	}
	if p.Summary != "Degraded and resilvering (10.0% done); leave it running and do not remove any disk." {
		t.Errorf("summary = %q", p.Summary)
	}
	if !slices.Equal(p.problems, []string{"ZFS pool tank is degraded and resilvering (10.0% done); leave it running and do not remove any disk."}) {
		t.Errorf("problems = %q", p.problems)
	}
}

// Shapes written inline: never scrubbed, data errors, a failed pool,
// several pools in one output, dRAID with a distributed spare, and the
// older "0 days" duration.
func TestZFSInline(t *testing.T) {
	text := "  pool: alpha\n state: ONLINE\n  scan: none requested\nconfig:\n\n" +
		"\tNAME        STATE     READ WRITE CKSUM\n" +
		"\talpha       ONLINE       0     0     0\n" +
		"\t  sda       ONLINE       0     0     0\n\n" +
		"errors: 3 data errors, use '-v' for a list\n\n" +
		"  pool: beta\n state: SUSPENDED\nstatus: One or more devices are faulted in response to IO failures.\n" +
		"action: Make sure the affected devices are connected, then run 'zpool clear'.\n" +
		"  scan: scrub repaired 0B in 0 days 00:10:00 with 2 errors on Sat Nov  1 01:00:00 2025\nconfig:\n\n" +
		"\tNAME        STATE     READ WRITE CKSUM\n" +
		"\tbeta        SUSPENDED    0     0     0\n" +
		"\t  sdb       FAULTED      3     0     0  too many errors\n\n" +
		"errors: List of errors unavailable: pool I/O is currently suspended\n\n" +
		"  pool: gamma\n state: ONLINE\n  scan: scrub canceled on Sun Nov 16 10:00:00 2025\nconfig:\n\n" +
		"\tNAME                 STATE     READ WRITE CKSUM\n" +
		"\tgamma                ONLINE       0     0     0\n" +
		"\t  draid2:4d:9c:1s-0  ONLINE       0     0     0\n" +
		"\t    sdc              ONLINE       0     0     0\n" +
		"\t    sdd              ONLINE       0     0     0\n" +
		"\tspecial\n" +
		"\t  mirror-1           ONLINE       0     0     0\n" +
		"\t    nvme0n1p3        ONLINE       0     0     0\n" +
		"\t    nvme1n1p3        ONLINE       0     0     0\n" +
		"\tspares\n" +
		"\t  draid2-0-0         AVAIL\n\n" +
		"errors: No known data errors\n"
	status := parseZpoolStatus(text, time.UTC)
	pools := zfsPools(nil, status, []mountEntry{{"alpha", "/alpha", "zfs"}}, testNow)
	if len(pools) != 3 {
		t.Fatalf("%d pools", len(pools))
	}
	a, b, g := pools[0], pools[1], pools[2]

	if a.Mountpoint != "/alpha" || a.LastCheck == nil || !a.LastCheck.never || a.LastCheck.FinishedAt != nil {
		t.Errorf("alpha = %+v %+v", a, a.LastCheck)
	}
	wantA := []string{
		"ZFS pool alpha has permanent errors in 3 files; zpool status -v alpha lists them, restore them from a backup.",
		"ZFS pool alpha has never been scrubbed; start a scrub.",
	}
	if !slices.Equal(a.problems, wantA) {
		t.Errorf("alpha problems = %q", a.problems)
	}

	if b.State != "failed" || !strings.HasPrefix(b.Summary, "Failed: the pool cannot be used (sdb (failed))") {
		t.Errorf("beta = %q %q", b.State, b.Summary)
	}
	if b.LastCheck == nil || *b.LastCheck.FinishedAt != "2025-11-01T01:00:00Z" || *b.LastCheck.Errors != 2 {
		t.Errorf("beta lastCheck = %+v", b.LastCheck)
	}
	if len(b.problems) != 3 {
		t.Errorf("beta problems = %q", b.problems)
	}

	wantG := []string{"sdc data healthy 0/0/0", "sdd data healthy 0/0/0", "nvme0n1p3 data healthy 0/0/0", "nvme1n1p3 data healthy 0/0/0", "draid2-0-0 spare spare 0/0/0"}
	if got := memberSummary(g.Members); !slices.Equal(got, wantG) {
		t.Errorf("gamma members = %q", got)
	}
	if !slices.Equal(g.problems, []string{"The last scrub of ZFS pool gamma was canceled; start a new one."}) {
		t.Errorf("gamma problems = %q", g.problems)
	}
}

func TestZFSUnknownState(t *testing.T) {
	pools := zfsPools([]zlist{{name: "x", health: "WEIRD"}}, nil, nil, testNow)
	if pools[0].State != "unknown" || pools[0].Summary == "" || len(pools[0].Members) != 0 || pools[0].Members == nil {
		t.Errorf("%+v", pools[0])
	}
}
