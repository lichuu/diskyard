//go:build realtools

package driver

// Prints the mount placement_view.go generates for the rule the environment
// describes, read against the machine it runs on: /proc/mounts and the real
// `mergerfs --version`. test/placement_view_realtools.sh mounts exactly that
// and checks what mergerfs then does. Run it inside a container with the
// branches already mounted, e.g.
//
//	DISKYARD_PLACEMENT_CLIENT=/srv/view DISKYARD_PLACEMENT_PRIMARY=/srv/fast/data \
//	DISKYARD_PLACEMENT_RESERVE_PRIMARY=16777216 ... ./placement.test
//
// DISKYARD_PLACEMENT_VERSION stands in for a build that reports no version of
// its own, which is what Debian's does, so the script can still ask about the
// behaviour of the version it installed.

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"diskyard/internal/domain"
)

func envInt(t *testing.T, name string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(os.Getenv(name), 10, 64)
	if err != nil {
		t.Fatalf("%s = %q, want a number of bytes", name, os.Getenv(name))
	}
	return n
}

func TestPlacementViewSpec(t *testing.T) {
	rule := domain.PlacementRule{
		ClientPath: os.Getenv("DISKYARD_PLACEMENT_CLIENT"),
		Primary: domain.PlacementTier{
			Directories:  []string{os.Getenv("DISKYARD_PLACEMENT_PRIMARY")},
			ReserveBytes: envInt(t, "DISKYARD_PLACEMENT_RESERVE_PRIMARY"),
		},
		Direction: "to_secondary",
	}
	if sec := os.Getenv("DISKYARD_PLACEMENT_SECONDARY"); sec != "" {
		rule.Secondary = &domain.PlacementTier{
			Directories:  []string{sec},
			ReserveBytes: envInt(t, "DISKYARD_PLACEMENT_RESERVE_SECONDARY"),
		}
	}
	mounts, err := os.ReadFile("/proc/mounts")
	if err != nil {
		t.Fatalf("/proc/mounts: %v", err)
	}
	out, err := exec.Command("mergerfs", "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("mergerfs --version: %v\n%s", err, out)
	}
	versionOut := string(out)
	if _, known := parseMergerFSVersion(versionOut); !known {
		// Debian builds report "mergerfs vunknown"; say so rather than
		// pretending the version gate was met.
		t.Logf("mergerfs reports no version: %q", strings.TrimSpace(versionOut))
		if fake := os.Getenv("DISKYARD_PLACEMENT_VERSION"); fake != "" {
			versionOut = "mergerfs v" + fake + "\n"
			t.Logf("asked about the installed %s instead", fake)
		}
	}
	v, err := placementViewFor(rule, os.Getenv("DISKYARD_PLACEMENT_ID"), versionOut, string(mounts))
	if err != nil {
		t.Fatalf("placementViewFor: %v", err)
	}
	ver, known := parseMergerFSVersion(versionOut)
	shown := "unknown"
	if known {
		shown = ver.String()
	}
	fmt.Printf("VERSION %s\n", shown)
	fmt.Printf("FSTAB %s\n", v.fstabLine())
	fmt.Printf("OPTIONS %s\n", strings.Join(v.Options, ","))
	fmt.Printf("BRANCHES %s\n", v.BranchSpec)
	fmt.Printf("MOUNT %s\n", strings.Join(v.mountArgs(), " "))
	fmt.Printf("UNIT %s\n", v.mountUnit())
}
