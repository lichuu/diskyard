package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/system"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"1048576": 1 << 20, "500G": 500 << 30, "1.5T": 3 << 39, "2GiB": 2 << 30, "64m": 64 << 20, "1KB": 1024} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
	for _, in := range []string{"", "G", "-1G", "0", "NaN", "Inf", "1.5X", "2E", "9000P"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestVolumeAndSnapshotCommands(t *testing.T) {
	dir := devDir(t)
	if err := os.MkdirAll(filepath.Join(dir, "mnt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := system.WriteFakeVolumes(filepath.Join(dir, "volumes.json"), system.FakeVolumeData{
		Datasets: []system.FakeDataset{{Name: "tank", Mountpoint: "/mnt"}},
	}); err != nil {
		t.Fatal(err)
	}
	run := func(want int, args ...string) string {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out, errOut)
		}
		return out + errOut
	}
	run(0, "folder", "add", "/mnt/films", "--as", "dataset", "--limit", "1G")
	run(0, "share", "add", "films", "--path", "/mnt/films", "--public", "--previous-versions", "--nfs", "192.0.2.0/24", "--nfs-snapshots")
	if out := run(0, "share", "show", "films"); !strings.Contains(out, "browse snapshots") || !strings.Contains(out, "previous versions") {
		t.Errorf("show:\n%s", out)
	}
	if out := run(0, "volume", "list"); !strings.Contains(out, "tank/films") || !strings.Contains(out, "1.0 GiB") {
		t.Errorf("volume list:\n%s", out)
	}
	run(0, "volume", "limit", "films", "2G")
	run(0, "snapshot", "take", "films")
	out := run(0, "snapshot", "list", "films")
	if !strings.Contains(out, "diskyard-manual_") || !strings.Contains(out, "browse snapshots (NFS): on. Under the mount, in .zfs/snapshot") {
		t.Errorf("snapshot list:\n%s", out)
	}
	run(1, "snapshot", "rm", "films", "autosnap_x")
	run(0, "folder", "add", "/mnt/films/sub")
	if out := run(1, "share", "add", "sub", "--path", "/mnt/films/sub", "--public", "--nfs", "192.0.2.1", "--nfs-snapshots"); !strings.Contains(out, "Share \"sub\" can't use NFS snapshot browsing. /mnt/films/sub is a folder inside ZFS dataset tank/films") {
		t.Errorf("a plain folder:\n%s", out)
	}
	run(0, "share", "set", "films", "--nfs-snapshots=false")
	if data, _ := os.ReadFile(filepath.Join(dir, "etc/exports.d/diskyard.exports")); strings.Contains(string(data), "crossmnt") || !strings.Contains(string(data), "/mnt/films") {
		t.Errorf("exports:\n%s", data)
	}
}
