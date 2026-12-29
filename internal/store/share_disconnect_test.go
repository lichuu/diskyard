package store_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

type disconnectHost struct {
	*driver.MockHost
	names []string
}

func (h *disconnectHost) DisconnectShareClients(_ context.Context, name string) error {
	h.names = append(h.names, name)
	return nil
}

// Samba asks who may do what only when a client connects. Whichever way a
// share takes access from someone, its clients have to connect again.
func TestNarrowedSharesDisconnectTheirClients(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host := &disconnectHost{MockHost: driver.NewMock()}
	check := func(step string, warnings []string, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		told := 0
		for _, w := range warnings {
			if strings.HasPrefix(w, "Disconnected SMB clients of") {
				told++
			}
		}
		if !slices.Equal(host.names, want) || told != len(want) {
			t.Errorf("%s: disconnected %q, want %q; warnings %q", step, host.names, want, warnings)
		}
		host.names = nil
	}
	save := func(step string, sh domain.Share, create bool, want ...string) domain.Share {
		t.Helper()
		saved, res, err := st.SaveShare(ctx, host, sh, create)
		check(step, res.Warnings, err, want...)
		return saved
	}
	users := func(names ...string) map[string]string {
		m := map[string]string{}
		for _, n := range names {
			m[n] = domain.PermRW
		}
		return m
	}

	media := domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPrivate, Users: users("alice")}}
	media = save("create", media, true)
	docs := save("create another", domain.Share{Name: "docs", Path: "/srv/backups", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPrivate, Users: users("alice", "bob")}}, true)
	onlyAlice, err := st.ExportConfigBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	media.SMB.Users = users("alice", "bob")
	media = save("add bob", media, false)

	history, err := st.ListShareHistory(ctx, "media", 10)
	if err != nil {
		t.Fatal(err)
	}
	withBob, withoutBob := history[0].ID, history[1].ID
	_, res, err := st.RollbackShare(ctx, host, "media", withoutBob, "admin")
	check("restore the version without bob", res.Warnings, err, "media")
	_, res, err = st.RollbackShare(ctx, host, "media", withBob, "admin")
	check("restore the version with bob", res.Warnings, err)

	sum, err := st.ImportConfigBundle(ctx, host, onlyAlice, "admin")
	check("import settings without bob", sum.Warnings, err, "media")
	sum, err = st.ImportConfigBundle(ctx, host, onlyAlice, "admin")
	check("import the same settings", sum.Warnings, err)
	onlyAlice.Shares = slices.DeleteFunc(onlyAlice.Shares, func(sh domain.Share) bool { return sh.Name == "media" })
	sum, err = st.ImportConfigBundle(ctx, host, onlyAlice, "admin")
	check("import settings without the share", sum.Warnings, err, "media")

	docs, err = st.GetShare(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	docs.Name = "papers"
	docs = save("rename", docs, false, "docs")
	docs.SMB.Users = users("alice")
	docs = save("remove bob", docs, false, "papers")
	docs.Comment = "new"
	docs = save("new comment", docs, false)
	res, err = st.DeleteShare(ctx, host, docs)
	check("delete", res.Warnings, err, "papers")
}

// The path of a request can hold a letter that only folds to one of the name.
// The share it finds is the one that is deleted.
func TestDeleteShareFoundByAFoldedName(t *testing.T) {
	ctx := t.Context()
	st, _ := openGuardStore(t)
	host := driver.NewMock()
	book, _, err := st.SaveShare(ctx, host, domain.Share{Name: "book", Path: "/srv/media", SMB: guardShare.SMB}, true)
	if err != nil {
		t.Fatal(err)
	}
	book.Name = "boo\u212a" // the Kelvin sign
	if _, err := st.DeleteShare(ctx, host, book); err != nil {
		t.Fatal(err)
	}
	if left, err := st.ListShares(ctx); err != nil || len(left) != 0 {
		t.Errorf("still there: %+v %v", left, err)
	}
}

type limitHost struct {
	*driver.MockHost
	asked, unlimited int
}

func (h *limitHost) saw(ctx context.Context) {
	h.asked++
	if _, ok := ctx.Deadline(); !ok {
		h.unlimited++
	}
}

func (h *limitHost) Status(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.HostStatus, error) {
	h.saw(ctx)
	return h.MockHost.Status(ctx, cfg, shares)
}

func (h *limitHost) InspectShareFolder(ctx context.Context, _ []string, _ string) (domain.ShareFolder, error) {
	h.saw(ctx)
	return domain.ShareFolder{FSType: "zfs", OwnDataset: true}, nil
}

// The database is locked while the host is asked, so a host that does not
// answer must not be waited for without end.
func TestShareChangesDoNotWaitForeverForTheHost(t *testing.T) {
	st, _ := openGuardStore(t)
	host := &limitHost{MockHost: driver.NewMock()}
	sh := guardShare
	sh.SMB.PreviousVersions = true
	if _, _, err := st.SaveShare(t.Context(), host, sh, true); err != nil {
		t.Fatal(err)
	}
	if host.asked != 2 || host.unlimited != 0 {
		t.Errorf("asked %d times, %d of them without a time limit", host.asked, host.unlimited)
	}
}
