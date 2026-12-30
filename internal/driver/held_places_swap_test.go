package driver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// As in held_swap_test.go, a folder is swapped for a link to a victim folder
// once Diskyard has checked it: here for new subvolumes, mount points and the
// folder list.

// ensureSwap installs a btrfs stand-in that swaps at moment.
func ensureSwap(t *testing.T, moment, swapped, victim string) {
	t.Helper()
	fakeTools(t, map[string]string{"btrfs": fmt.Sprintf(`case "$1 $2" in
%q) mv %q %q && ln -s %q %q || exit 9 ;;
esac
case "$1 $2" in
"subvolume show") [ -e "$3/.subvolume" ] ;;
"subvolume create") mkdir "$3" && touch "$3/.subvolume" ;;
"quota enable") touch "$3/.quota" ;;
"qgroup limit") echo "$3" > "$4/.limit" ;;
*) exit 2 ;;
esac
`, moment, swapped, swapped+".held", victim, swapped)})
}

func TestEnsureSubvolumeKeepsToTheCheckedFolder(t *testing.T) {
	for _, tc := range []struct {
		moment, swap, below string
		there               bool // the subvolume exists already
		quota               int
		limit               string
	}{
		{"subvolume create", "team", "new", false, 5, "5G\n"},
		{"subvolume create", "team", "new", false, 0, ""},
		{"quota enable", "team", "new", false, 5, "5G\n"},
		{"quota enable", "team/new", "", false, 5, "5G\n"},
		{"quota enable", "team/new", "", true, 5, "5G\n"},
		{"subvolume show", "team", "new", true, 0, "none\n"},
	} {
		t.Run(fmt.Sprintf("%s, %s, there %v, quota %d", tc.moment, tc.swap, tc.there, tc.quota), func(t *testing.T) {
			base := t.TempDir()
			path, swapped, victim := filepath.Join(base, "team/new"), filepath.Join(base, tc.swap), filepath.Join(base, "victim")
			layFiles(t, map[string]string{filepath.Join(base, "team/mine"): "", filepath.Join(victim, "theirs"): ""})
			if tc.there {
				layFiles(t, map[string]string{filepath.Join(path, ".subvolume"): "", filepath.Join(victim, tc.below, ".subvolume"): ""})
			}
			before := contentOf(t, victim)
			ensureSwap(t, tc.moment, swapped, victim)
			if err := NewLinux().EnsureShareDataset(context.Background(), []string{base}, path, "btrfs", tc.quota); err != nil {
				t.Error(err)
			}
			wantUntouched(t, victim, before)
			after := filepath.Join(swapped+".held", tc.below)
			if _, err := os.Stat(filepath.Join(after, ".subvolume")); err != nil {
				t.Error(err)
			}
			if limit, _ := os.ReadFile(filepath.Join(after, ".limit")); string(limit) != tc.limit {
				t.Errorf("limit %q, want %q", limit, tc.limit)
			}
		})
	}
}
