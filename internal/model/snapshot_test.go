package model

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSnapshotName(t *testing.T) {
	at := time.Date(2026, 3, 1, 4, 5, 6, 789, time.FixedZone("x", 3600))
	name := SnapshotName(SnapDaily, at)
	if name != "diskyard-daily_2026-03-01_03.05.06Z" {
		t.Fatalf("name %q", name)
	}
	kind, got, ok := ParseSnapshotName(name)
	if !ok || kind != SnapDaily || !got.Equal(at.Truncate(time.Second)) || got.Location() != time.UTC {
		t.Fatalf("parse: %q %v %v", kind, got, ok)
	}
	if _, _, ok := ParseSnapshotName(SnapshotName(SnapManual, at)); !ok {
		t.Error("manual names parse")
	}
	for _, bad := range []string{
		"",
		"autosnap_2026-03-01_03:05:06_daily",
		"diskyard-daily",
		"diskyard-yearly_2026-03-01_03.05.06Z",
		"diskyard-daily_2026-03-01_03.05.06",
		"diskyard-daily_2026-3-01_03.05.06Z",
		"diskyard-daily_2026-03-01_03.05.06Z ",
		"diskyard-daily_2026-02-30_03.05.06Z",
		"Diskyard-daily_2026-03-01_03.05.06Z",
		"diskyard-daily_2026-03-01_03.05.06Z/..",
	} {
		if _, _, ok := ParseSnapshotName(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	if SnapRank(SnapFrequent) != 0 || SnapRank(SnapMonthly) != 4 || SnapRank(SnapManual) != -1 || SnapRank("x") != -1 {
		t.Error("ranks")
	}
}

// Samba's shadow_copy2 splits a name at the first delimiter, matches the
// part before it against snapprefix, and reads the rest, delimiter
// included, with format. Every name diskyard makes must pass that, and the
// format must say the same time as the name.
func TestSambaSnapshotSettings(t *testing.T) {
	prefix := regexp.MustCompile(SambaSnapPrefix)
	at := time.Date(2026, 12, 31, 23, 59, 58, 0, time.UTC)
	for _, kind := range append([]string{SnapManual}, SnapPeriods...) {
		name := SnapshotName(kind, at)
		head, rest, ok := strings.Cut(name, SambaSnapDelimiter)
		if !ok || !prefix.MatchString(head) {
			t.Errorf("%s: prefix %q does not match", name, head)
		}
		got := strings.NewReplacer("%Y", "2026", "%m", "12", "%d", "31", "%H", "23", "%M", "59", "%S", "58").Replace(SambaSnapFormat)
		if "_"+rest != got {
			t.Errorf("%s: rest %q, format gives %q", name, rest, got)
		}
	}
	if prefix.MatchString("autosnap") || prefix.MatchString("diskyard-") {
		t.Error("prefix is too wide")
	}
}

func TestShadowParams(t *testing.T) {
	s := Share{Name: "media", Path: "/tank/media"}
	if s.ShadowParams() != nil {
		t.Error("off gives nothing")
	}
	s.SMB.PreviousVersions, s.SMB.PreviousVersionsFrom = true, VersionsBtrfs
	got := map[string]string{}
	for _, p := range s.ShadowParams() {
		got[p[0]] = p[1]
	}
	if got["shadow:snapdir"] != ".snapshots" || got["shadow:mountpoint"] != "/tank/media" || got["shadow:localtime"] != "no" {
		t.Errorf("%v", got)
	}
}

func TestPreviousVersionsValidate(t *testing.T) {
	base := validShare
	s := base()
	s.SMB.PreviousVersions = true
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "ZFS dataset or a Btrfs subvolume") {
		t.Errorf("no source: %v", err)
	}
	s.SMB.PreviousVersionsFrom = VersionsZFS
	if err := s.Validate(); err != nil {
		t.Errorf("zfs: %v", err)
	}
	if mods := strings.Join(s.SMB.VFSModules(), " "); !strings.Contains(mods, "shadow_copy2") {
		t.Errorf("modules %q", mods)
	}
	s = base()
	s.SMB.PreviousVersionsFrom = VersionsZFS
	if err := s.Validate(); err == nil {
		t.Error("a source with versions off")
	}
}
