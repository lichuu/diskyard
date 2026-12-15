package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/driver"
	"diskyard/internal/store"

	"github.com/spf13/cobra"
)

func TestUnraidImportCLI(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db.sqlite")
	root := t.TempDir()
	unraid := filepath.Join("..", "..", "internal", "unraid", "testdata", "basic")
	passwd := filepath.Join(unraid, "smbpasswd")

	// The fixture's share folders, real on disk and known to the host, under
	// a root that contains nothing else — the way /mnt/user would be.
	ctx := context.Background()
	for _, name := range []string{"crlf", "films", "papers"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	op := cliOpener{
		openStore: func() (*store.Store, error) { return store.Open(dbPath, "") },
		openAll: func() (*store.Store, driver.Host, error) {
			st, err := store.Open(dbPath, "")
			if err != nil {
				return nil, nil, err
			}
			host := driver.NewMock()
			for _, name := range []string{"crlf", "films", "papers"} {
				if err := host.CreateFolder(ctx, []string{root}, filepath.Join(root, name), "", "", ""); err != nil {
					return nil, nil, err
				}
			}
			cfg, err := st.GetConfig(ctx)
			if err != nil {
				return nil, nil, err
			}
			cfg.ShareRoots = []string{root}
			if err := st.SaveConfig(ctx, cfg); err != nil {
				return nil, nil, err
			}
			return st, host, nil
		},
	}
	t.Cleanup(closeLocalTransports)
	// Flag values persist in the command struct between runs, so every run
	// gets a fresh root command.
	newRoot := func() *cobra.Command {
		c := &cobra.Command{Use: "diskyard", SilenceUsage: true, SilenceErrors: true}
		registerOperationalCommands(c, op)
		return c
	}

	// A preview shows the table, the notes and the users, and imports nothing.
	out, err := runRootCmd(t, newRoot(), "import", "unraid", "--from", unraid, "--root", root, "--passwords-from", passwd)
	if err != nil {
		t.Fatalf("preview: %v (%s)", err, out)
	}
	for _, want := range []string{
		"SHARE", "FOLDER", "WHO CAN USE IT",
		"films", "papers", "archive", "secret",
		"everyone reads; ann write",
		"192.0.2.10 rw, 192.0.2.0/24 ro",
		"archive: cannot import: its folder",
		"secret: cannot import: it is exported neither over SMB nor NFS",
		"papers: warning: Unraid kept new files on fast storage first",
		"ghost",
		"ann (uid 1000): password kept from",
		"kim (uid 1002): set a password with: diskyard user add kim",
		"NEW FILES OVER SMB",
		"--keep-ownership: unraid-nobody:users (99:100), files 0666, folders 0777",
		"add --create-owner to create unraid-nobody",
		"Nothing was imported.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview missing %q:\n%s", want, out)
		}
	}

	// Without --from the command says what is missing.
	if _, err := runRootCmd(t, newRoot(), "import", "unraid"); err == nil || !strings.Contains(err.Error(), "--from") {
		t.Errorf("missing --from: %v", err)
	}

	// Keeping the ownership without confirming the account refuses.
	if _, err := runRootCmd(t, newRoot(), "import", "unraid", "--from", unraid, "--root", root, "--passwords-from", passwd, "--apply", "--keep-ownership"); err == nil || !strings.Contains(err.Error(), "confirm creating unraid-nobody") {
		t.Errorf("unconfirmed owner: %v", err)
	}

	// The import creates the users and the shares whose folders exist.
	out, err = runRootCmd(t, newRoot(), "import", "unraid", "--from", unraid, "--root", root, "--passwords-from", passwd, "--apply", "--keep-ownership", "--create-owner")
	if err != nil {
		t.Fatalf("apply: %v (%s)", err, out)
	}
	for _, want := range []string{
		"Created account unraid-nobody (user ID 99)",
		"Imported: crlf, films, papers",
		"Created users: ann, sam",
		"Needs a password: kim, ted",
		"skipped archive: its folder",
		"skipped secret:",
		"warning: papers: Unraid kept new files on fast storage first",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("apply missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "skipped odd:") && !strings.Contains(out, "skipped odd") {
		t.Errorf("apply should skip odd:\n%s", out)
	}

	// A second import refuses: the shares already exist.
	if _, err := runRootCmd(t, newRoot(), "import", "unraid", "--from", unraid, "--root", root, "--apply"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("second import: %v", err)
	}
}
