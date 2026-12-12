package driver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"diskyard/internal/domain"
)

func paths(list []domain.FolderEntry, err error) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, f := range list {
		out = append(out, f.Path)
	}
	return out, err
}

// The mock must list folders the way the Linux host does: one level at a
// time, so the console has to browse into a folder to see its children, and
// a path outside the share roots is an error.
func TestListFoldersMockMatchesLinux(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	for _, p := range []string{"tank", "tank/family", "tank/family/photos", "media"} {
		if err := os.Mkdir(filepath.Join(root, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	roots := []string{root}
	mock := NewMock()
	for _, p := range []string{"tank", "tank/family", "tank/family/photos", "media"} {
		if err := mock.CreateFolder(ctx, roots, filepath.Join(root, p), "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	linux := NewLinux()

	for _, tc := range []struct {
		path string
		want []string
	}{
		{"", []string{"media", "tank"}},
		{"tank", []string{"tank/family"}},
		{"tank/family", []string{"tank/family/photos"}},
	} {
		path := ""
		if tc.path != "" {
			path = filepath.Join(root, tc.path)
		}
		for name, list := range map[string]func(context.Context, []string, string) ([]string, error){
			"linux": func(ctx context.Context, roots []string, p string) ([]string, error) {
				return paths(linux.ListFolders(ctx, roots, p))
			},
			"mock": func(ctx context.Context, roots []string, p string) ([]string, error) {
				return paths(mock.ListFolders(ctx, roots, p))
			},
		} {
			got, err := list(ctx, roots, path)
			if err != nil {
				t.Fatalf("%s %q: %v", name, tc.path, err)
			}
			want := make([]string, len(tc.want))
			for i, w := range tc.want {
				want[i] = filepath.Join(root, w)
			}
			if len(got) != len(want) {
				t.Fatalf("%s %q: got %v, want %v", name, tc.path, got, want)
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("%s %q: got %v, want %v", name, tc.path, got, want)
				}
			}
		}
	}

	if _, err := linux.ListFolders(ctx, roots, "/etc"); err == nil {
		t.Fatal("linux: listing outside the share roots must fail")
	}
	if _, err := mock.ListFolders(ctx, roots, "/etc"); err == nil {
		t.Fatal("mock: listing outside the share roots must fail")
	}
}
