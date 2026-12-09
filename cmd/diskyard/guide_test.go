package main

import (
	"context"
	"strings"
	"testing"

	"diskyard/internal/demo"
)

// storage replace and storage add print steps from the demo host's report
// and run none of them.
func TestStorageGuideCommands(t *testing.T) {
	dir := devDir(t)
	if _, err := demo.Open(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	run := func(want int, args ...string) string {
		t.Helper()
		code, out, errOut := runCLI("", append(args, "--dev", dir)...)
		if code != want {
			t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, want, out, errOut)
		}
		return out + errOut
	}
	const member = "ata-WDC_WD80EFZZ-68BTXN0_WD-DEMO0003"
	out := run(0, "storage", "replace", "tank", member)
	for _, want := range []string{"/dev/sdk", "yes", "/dev/sdd", "no: smaller than the disk it replaces (8.0 TB)", "/dev/sda", "no: in ZFS pool tank"} {
		if !strings.Contains(out, want) {
			t.Errorf("candidates lack %q:\n%s", want, out)
		}
	}
	out = run(0, "storage", "replace", "zfs:tank", member, "sdk")
	for _, want := range []string{
		"1. Connect the new disk, sdk (8.0 TB, WDC WD80EFZZ-68BTXN0, serial WD-DEMO0013)",
		"(Optional) Only if you must take the old disk out",
		"   Warning: This erases sdk: ZFS writes a new partition table and label on it.\n     zpool replace tank " + member + " /dev/disk/by-id/ata-WDC_WD80EFZZ-68BTXN0_WD-DEMO0013\n",
		"diskyard runs none of this",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("steps lack %q:\n%s", want, out)
		}
	}
	out = run(0, "storage", "add", "srv", "sdk")
	if !strings.Contains(out, "btrfs device add /dev/disk/by-id/ata-WDC_WD80EFZZ-68BTXN0_WD-DEMO0013 /srv") {
		t.Errorf("add:\n%s", out)
	}
	out = run(0, "storage", "replace", "vg0", "/dev/sdj1", "sdk")
	if !strings.Contains(out, "diskyard does not write out LVM steps") || strings.Contains(out, "runs none of this") {
		t.Errorf("lvm:\n%s", out)
	}
	if out := run(1, "storage", "replace", "tank", member, "sda"); !strings.Contains(out, "Disk sda cannot be the new disk: in ZFS pool tank.") {
		t.Errorf("refusal:\n%s", out)
	}
	run(2, "storage", "replace", "tank")
	run(2, "storage", "add")
}
