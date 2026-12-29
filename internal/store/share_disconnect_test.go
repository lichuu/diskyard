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
