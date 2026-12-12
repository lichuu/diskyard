package jobs

import (
	"slices"
	"testing"
)

func TestAppendExtraToolDirs(t *testing.T) {
	base := []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}

	if got := appendExtraToolDirs(base, ""); !slices.Equal(got, base) {
		t.Fatalf("empty extra: got %v, want %v", got, base)
	}

	got := appendExtraToolDirs(base, "/run/current-system/sw/bin:/nix/store/abc-tools/bin/:relative:/:/usr/bin")
	want := []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin", "/run/current-system/sw/bin", "/nix/store/abc-tools/bin"}
	if !slices.Equal(got, want) {
		t.Fatalf("filtered extra: got %v, want %v", got, want)
	}
}
