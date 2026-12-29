package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

// unraidFixtureRoot makes the fixture's share folders real: they exist on
// disk (so the folder check passes) and the host knows them inside a
// ShareRoot that contains only this root (so applying passes too), the way
// /mnt/user would on a real server.
func unraidFixtureRoot(t *testing.T, st *store.Store, host *driver.MockHost) string {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	for _, name := range []string{"crlf", "films", "papers", "vault"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := host.CreateFolder(ctx, []string{root}, filepath.Join(root, name), "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := st.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ShareRoots = []string{root}
	if err := st.SaveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestImportUnraidShares(t *testing.T) {
	ctx := context.Background()
	st, _ := openGuardStore(t)
	host := driver.NewMock()
	dir := "../unraid/testdata/basic"
	root := unraidFixtureRoot(t, st, host)
	passwd := filepath.Join(dir, "smbpasswd")

	if _, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root}); !errors.Is(err, store.ErrNothingSelected) {
		t.Fatalf("no names: err = %v, want ErrNothingSelected", err)
	}
	if _, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: "", Root: root, All: true}); err == nil || !strings.Contains(err.Error(), "name the Unraid config folder") {
		t.Fatalf("no dir: err = %v", err)
	}
	if _, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"nope"}}); err == nil || !strings.Contains(err.Error(), `no share "nope"`) {
		t.Fatalf("unknown name: err = %v", err)
	}
	if got := shareNames(t, st); len(got) != 0 {
		t.Fatalf("refused imports stored %v", got)
	}

	// All: the three shares whose folders exist are imported; the rest are
	// skipped with reasons. ann and sam keep their passwords from the file;
	// kim has none and ted's hash is broken, so both need a new one.
	res, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, All: true, PasswordsFile: passwd})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"crlf", "films", "papers"}; !slices.Equal(res.Imported, want) {
		t.Fatalf("imported = %v, want %v", res.Imported, want)
	}
	for _, skipped := range []struct{ name, why string }{
		{"archive", "does not exist yet"}, // /mnt/cold/archive is not here
		{"odd", "guests"},
		{"secret", "neither over SMB nor NFS"},
	} {
		if !slices.ContainsFunc(res.Skipped, func(s string) bool { return strings.HasPrefix(s, skipped.name+":") && strings.Contains(s, skipped.why) }) {
			t.Errorf("skipped = %v, missing %s: %s", res.Skipped, skipped.name, skipped.why)
		}
	}
	if want := []string{"ann", "sam"}; !slices.Equal(res.Created, want) {
		t.Errorf("created = %v, want %v", res.Created, want)
	}
	if want := []string{"kim", "ted"}; !slices.Equal(res.NeedsPassword, want) {
		t.Errorf("needs password = %v, want %v", res.NeedsPassword, want)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "papers: Unraid kept new files on fast storage first")
	}) {
		t.Errorf("warnings = %v", res.Warnings)
	}

	// The shares landed with their Unraid shapes.
	papers, err := st.GetShare(ctx, "papers")
	if err != nil {
		t.Fatal(err)
	}
	if papers.SMB.Access != domain.AccessPrivate || papers.SMB.Users["ann"] != domain.PermRW || papers.SMB.Users["sam"] != domain.PermRO {
		t.Errorf("papers SMB = %+v", papers.SMB)
	}
	if !papers.NFS.Enabled || papers.NFS.FSID != 7 || len(papers.NFS.Clients) != 2 {
		t.Errorf("papers NFS = %+v", papers.NFS)
	}
	archive := domain.Share{} // archive was skipped, so it is not there
	if _, err := st.GetShare(ctx, "archive"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("archive: err = %v, want not found (%+v)", err, archive)
	}

	// The users exist now.
	users, err := host.ListUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ann", "sam"} {
		if !slices.ContainsFunc(users, func(u domain.ShareUser) bool { return u.Name == want }) {
			t.Errorf("users = %v, missing %s", users, want)
		}
	}

	// Importing a share again refuses instead of replacing.
	if _, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"films"}}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("second import: err = %v, want already exists", err)
	}
}

func TestImportUnraidSharesAcknowledgesRestrictions(t *testing.T) {
	ctx := context.Background()
	st, _ := openGuardStore(t)
	host := driver.NewMock()
	dir := "../unraid/testdata/restricted"
	root := unraidFixtureRoot(t, st, host)

	_, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, All: true})
	if err == nil || !strings.Contains(err.Error(), "sec=krb5") || !strings.Contains(err.Error(), "acknowledge") {
		t.Fatalf("unacknowledged restriction: err = %v", err)
	}
	if got := shareNames(t, st); len(got) != 0 {
		t.Fatalf("refused import stored %v", got)
	}

	res, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, All: true, Acknowledge: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Imported, []string{"vault"}) {
		t.Fatalf("imported = %v", res.Imported)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "vault (acknowledged): ") && strings.Contains(w, "sec=krb5")
	}) {
		t.Errorf("warnings = %v", res.Warnings)
	}
}

func TestImportUnraidSharesKeepsOwnership(t *testing.T) {
	ctx := context.Background()
	dir := "../unraid/testdata/basic"

	t.Run("off by default", func(t *testing.T) {
		st, _ := openGuardStore(t)
		host := driver.NewMock()
		root := unraidFixtureRoot(t, st, host)
		if _, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"films"}}); err != nil {
			t.Fatal(err)
		}
		films, err := st.GetShare(ctx, "films")
		if err != nil {
			t.Fatal(err)
		}
		if films.SMB.ForceUser != "" || films.SMB.ForceGroup != "" || films.SMB.ForceCreateMode != "" {
			t.Errorf("films SMB = %+v, want no forced owner", films.SMB)
		}
	})

	t.Run("creating the account needs confirmation", func(t *testing.T) {
		st, _ := openGuardStore(t)
		host := driver.NewMock()
		root := unraidFixtureRoot(t, st, host)
		_, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"films"}, KeepOwnership: true})
		if err == nil || !strings.Contains(err.Error(), "confirm creating unraid-nobody") {
			t.Fatalf("err = %v, want a request to confirm", err)
		}
		if got := shareNames(t, st); len(got) != 0 {
			t.Fatalf("refused import stored %v", got)
		}
		imp, err := host.InspectUnraidShares(ctx, dir, root)
		if err != nil {
			t.Fatal(err)
		}
		if imp.Ownership.UserExists {
			t.Fatal("a refused import created the account")
		}
	})

	t.Run("confirmed", func(t *testing.T) {
		st, _ := openGuardStore(t)
		host := driver.NewMock()
		root := unraidFixtureRoot(t, st, host)
		res, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{
			Dir: dir, Root: root, Names: []string{"films", "papers"}, KeepOwnership: true, CreateOwner: true,
			PasswordsFile: filepath.Join(dir, "smbpasswd"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.CreatedOwner != "unraid-nobody" {
			t.Errorf("created owner = %q", res.CreatedOwner)
		}
		for _, name := range []string{"films", "papers"} {
			sh, err := st.GetShare(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			got := sh.SMB
			if got.ForceUser != "unraid-nobody" || got.ForceGroup != "users" || got.CreateMask != "0666" || got.ForceCreateMode != "0666" ||
				got.DirectoryMask != "0777" || got.ForceDirectoryMode != "0777" {
				t.Errorf("%s SMB = %+v", name, got)
			}
		}
		// Who may connect, read and write is the original's.
		papers, _ := st.GetShare(ctx, "papers")
		if papers.SMB.Access != domain.AccessPrivate || len(papers.SMB.Users) != 2 || papers.SMB.Users["ann"] != domain.PermRW || papers.SMB.Users["sam"] != domain.PermRO {
			t.Errorf("papers access = %s %v", papers.SMB.Access, papers.SMB.Users)
		}
		// NFS keeps the clients' own options.
		if c := papers.NFS.Clients; len(c) != 2 || c[0].Squash != domain.SquashNone || c[1].Squash != domain.SquashRoot || c[0].AnonUID != nil {
			t.Errorf("papers NFS clients = %+v", c)
		}
		// A second import uses the account now there and creates none.
		res, err = st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"crlf"}, KeepOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.CreatedOwner != "" {
			t.Errorf("created owner again: %q", res.CreatedOwner)
		}
	})

	t.Run("a failed import names the accounts it leaves", func(t *testing.T) {
		st, _ := openGuardStore(t)
		host := driver.NewMock()
		root := unraidFixtureRoot(t, st, host)
		req := domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"films"}}
		if _, err := st.ImportUnraidShares(ctx, host, req); err != nil {
			t.Fatal(err)
		}
		req.KeepOwnership, req.CreateOwner, req.PasswordsFile = true, true, filepath.Join(dir, "smbpasswd")
		res, err := st.ImportUnraidShares(ctx, host, req)
		if err == nil || !strings.Contains(err.Error(), "already exists (no share was imported, but the account unraid-nobody and the share users ann, sam had been created before and stay)") {
			t.Errorf("err = %v", err)
		}
		if res.CreatedOwner != "unraid-nobody" || !slices.Equal(res.Created, []string{"ann", "sam"}) || len(res.Imported) != 0 {
			t.Errorf("result = %+v", res)
		}
	})

	t.Run("an account with ID 99 is used", func(t *testing.T) {
		st, _ := openGuardStore(t)
		host := driver.NewMock()
		host.SetAccount("nfsnobody", 99)
		root := unraidFixtureRoot(t, st, host)
		res, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"films"}, KeepOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		films, _ := st.GetShare(ctx, "films")
		if res.CreatedOwner != "" || films.SMB.ForceUser != "nfsnobody" {
			t.Errorf("created %q, force user %q", res.CreatedOwner, films.SMB.ForceUser)
		}
	})

	t.Run("ID or name taken", func(t *testing.T) {
		for _, tc := range []struct {
			name, account string
			uid           int
			want          string
		}{
			{"name", "unraid-nobody", 1500, "already exists with user ID 1500"},
		} {
			st, _ := openGuardStore(t)
			host := driver.NewMock()
			host.SetAccount(tc.account, tc.uid)
			root := unraidFixtureRoot(t, st, host)
			_, err := st.ImportUnraidShares(ctx, host, domain.ImportUnraidRequest{Dir: dir, Root: root, Names: []string{"films"}, KeepOwnership: true, CreateOwner: true})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
			}
			if got := shareNames(t, st); len(got) != 0 {
				t.Errorf("%s: stored %v", tc.name, got)
			}
		}
	})
}
