package driver

import (
	"slices"
	"testing"
)

func TestAppendExtraToolDirs(t *testing.T) {
	base := []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"}

	if got := appendExtraToolDirs(base, ""); !slices.Equal(got, base) {
		t.Fatalf("empty extra: got %v, want %v", got, base)
	}

	got := appendExtraToolDirs(base, "/run/current-system/sw/bin:/nix/store/abc-tools/bin/:relative:./tmp:/:/usr/bin: :../bad")
	want := []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin", "/run/current-system/sw/bin", "/nix/store/abc-tools/bin"}
	if !slices.Equal(got, want) {
		t.Fatalf("filtered extra: got %v, want %v", got, want)
	}
}

func TestTestparmArgsIncludesConfPath(t *testing.T) {
	conf := "/tmp/diskyard-test/diskyard.conf.new"
	args := testparmArgs(conf)
	if len(args) < 2 || args[0] != "-s" || args[len(args)-1] != conf {
		t.Fatalf("unexpected testparmArgs(%q): %v", conf, args)
	}
}
