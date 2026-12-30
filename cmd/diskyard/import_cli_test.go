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

// The preview ends with the command that imports. "diskyard import" exists
// too, but imports something else.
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
	if !strings.HasPrefix(hint, "diskyard share import NAME... ") {
		t.Errorf("the preview does not name the command that imports:\n%s", out)
	}
}
