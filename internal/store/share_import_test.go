package store_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func shareNames(t *testing.T, st *store.Store) []string {
	t.Helper()
	list, err := st.ListShares(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, sh := range list {
		out = append(out, sh.Name)
	}
	return out
}

// The mock host offers the demo's hand-written shares: legacy-archive
// (private, plus an NFS export), scans (hosts allow: a restriction) and
// [homes] (unsupported).
func TestImportSharesNeedsNamesOrAllAndAcknowledgedRestrictions(t *testing.T) {
	ctx := context.Background()
	st, _ := openGuardStore(t)
	host := driver.NewMock()

	if _, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{}); !errors.Is(err, store.ErrNothingSelected) {
		t.Fatalf("no names: err = %v, want ErrNothingSelected", err)
	}
	if got := shareNames(t, st); len(got) != 0 {
		t.Fatalf("no names imported %v", got)
	}

	_, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{Names: []string{"scans"}})
	if err == nil || !strings.Contains(err.Error(), "hosts allow") {
		t.Fatalf("restricted share: err = %v, want a refusal naming hosts allow", err)
	}
	if _, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{Names: []string{"homes"}}); err == nil || !strings.Contains(err.Error(), "cannot be imported") {
		t.Fatalf("[homes]: err = %v", err)
	}
	if _, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{Names: []string{"nope"}}); err == nil {
		t.Fatal("unknown name imported")
	}
	if _, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{All: true}); err == nil || !strings.Contains(err.Error(), "scans") {
		t.Fatalf("all with an unacknowledged restriction: err = %v", err)
	}
	if got := shareNames(t, st); len(got) != 0 {
		t.Fatalf("refused imports stored %v", got)
	}

	res, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{Names: []string{"legacy-archive"}})
	if err != nil {
		t.Fatalf("import legacy-archive: %v", err)
	}
	if !slices.Equal(res.Imported, []string{"legacy-archive"}) || len(res.RemoveFrom) != 2 {
		t.Fatalf("result = %+v", res)
	}
	sh, err := st.GetShare(ctx, "legacy-archive")
	if err != nil {
		t.Fatal(err)
	}
	if !sh.NFS.Enabled || !sh.NFS.Clients[0].ReadOnly {
		t.Fatalf("exports line without options must import read-only: %+v", sh.NFS)
	}

	res, err = st.ImportShares(ctx, host, domain.ImportSharesRequest{All: true, Acknowledge: []string{"scans"}})
	if err != nil {
		t.Fatalf("all, acknowledged: %v", err)
	}
	if !slices.Equal(res.Imported, []string{"scans"}) || !slices.ContainsFunc(res.Skipped, func(s string) bool { return strings.HasPrefix(s, "homes:") }) {
		t.Fatalf("result = %+v", res)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "acknowledged") && strings.Contains(w, "hosts allow") }) {
		t.Fatalf("acknowledged restriction not reported: %v", res.Warnings)
	}
	hist, err := st.ListShareHistory(ctx, "scans", 10)
	if err != nil || len(hist) == 0 || hist[0].Action != "import" {
		t.Fatalf("history = %+v, %v", hist, err)
	}
}

func TestDeclarativeLockRefusesChangesNamingTheFile(t *testing.T) {
	ctx := context.Background()
	st, _ := openGuardStore(t)
	host := driver.NewMock()
	media, _, err := st.SaveShare(ctx, host, guardShare, true)
	if err != nil {
		t.Fatal(err)
	}
	job := domain.Job{ID: "job-a", Name: "a", Kind: "snapshot.create", Schedule: "0 * * * *", Spec: []byte(`{}`)}
	if err := st.UpsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	lock := &store.DeclarativeLock{Source: "/etc/diskyard/declarative.json", Shares: []string{"Media"}, Jobs: []string{"job-a"}}
	if err := st.SetDeclarativeLock(ctx, lock); err != nil {
		t.Fatal(err)
	}

	media.Comment = "changed"
	_, _, err = st.SaveShare(ctx, host, media, false)
	if !errors.Is(err, store.ErrDeclarative) || !strings.Contains(err.Error(), "/etc/diskyard/declarative.json") {
		t.Fatalf("update of a managed share: err = %v", err)
	}
	if _, err := st.DeleteShare(ctx, host, media); !errors.Is(err, store.ErrDeclarative) {
		t.Fatalf("delete of a managed share: err = %v", err)
	}
	if err := st.DeleteJob(ctx, "job-a"); !errors.Is(err, store.ErrDeclarative) {
		t.Fatalf("delete of a managed job: err = %v", err)
	}
	// Objects the file does not manage stay editable.
	other := guardShare
	other.Name, other.Path = "docs", "/srv/documents"
	if _, _, err := st.SaveShare(ctx, host, other, true); err != nil {
		t.Fatalf("unmanaged share: %v", err)
	}
	// The reconciler itself may change them.
	if _, _, err := st.SaveShare(store.WithDeclarativeApply(ctx), host, media, false); err != nil {
		t.Fatalf("declarative apply refused: %v", err)
	}

	// With prune the file is the whole truth: nothing may be added.
	lock.Prune = true
	if err := st.SetDeclarativeLock(ctx, lock); err != nil {
		t.Fatal(err)
	}
	extra := guardShare
	extra.Name, extra.Path = "extra", "/srv/backups"
	if _, _, err := st.SaveShare(ctx, host, extra, true); !errors.Is(err, store.ErrDeclarative) {
		t.Fatalf("create under prune: err = %v", err)
	}
	if _, err := st.ImportShares(ctx, host, domain.ImportSharesRequest{Names: []string{"legacy-archive"}}); !errors.Is(err, store.ErrDeclarative) {
		t.Fatalf("import under prune: err = %v", err)
	}

	// Started without a file: unlocked.
	if err := st.SetDeclarativeLock(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SaveShare(ctx, host, extra, true); err != nil {
		t.Fatalf("after clearing the lock: %v", err)
	}
}
