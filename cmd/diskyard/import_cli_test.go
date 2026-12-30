package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"diskyard/internal/domain"
)

// The preview ends with the command that imports, so it has to be one that
// exists.
func TestImportPreviewNamesTheCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"importable": []domain.ImportableShare{
			{Share: domain.Share{Name: "films", Path: "/srv/films"}, Source: "/etc/samba/smb.conf"},
		}})
	}))
	defer srv.Close()

	root := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
	registerOperationalCommands(root, cliOpener{})
	out, err := runRootCmd(t, root, "share", "import", "--url", srv.URL)
	if err != nil {
		t.Fatalf("preview: %v (%s)", err, out)
	}
	_, hint, _ := strings.Cut(out, "To import: ")
	name, _, ok := strings.Cut(hint, " NAME...")
	if !ok {
		t.Fatalf("no command in the preview:\n%s", out)
	}
	args := strings.Fields(name)
	if cmd, rest, err := root.Find(args[1:]); err != nil || len(rest) != 0 || cmd.CommandPath() != name {
		t.Errorf("the preview names %q, which is no command (%v)", name, err)
	}
}
