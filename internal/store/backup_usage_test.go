package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diskyard/internal/domain"
)

func TestBackupUsageStore(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		t.Helper()
		st, err := Open(filepath.Join(dir, "d.db"), filepath.Join(dir, "k"))
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	ctx := context.Background()
	const repo = "rest:https://user:pa55word@h/nas"
	now := time.Now()
	old := int64(15)
	save := func(cur int64, old *int64, at time.Time) {
		t.Helper()
		if err := st.SaveRepoSize(ctx, repo, domain.RepoSize{CurrentBytes: cur, OldBytes: old, Method: "restic"}, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, ok, err := st.RepoSize(ctx, repo); ok || err != nil {
		t.Fatal(ok, err)
	}
	save(100, &old, now.Add(-400*24*time.Hour))
	save(200, &old, now.Add(-48*time.Hour))
	save(500, &old, now)
	save(300, nil, now) // the last one of the day, after a prune
	if err := st.PruneOldMetrics(ctx, now); err != nil {
		t.Fatal(err)
	}
	h, err := st.RepoSizeHistory(ctx, repo+"/", now.Add(-365*24*time.Hour))
	if err != nil || len(h) != 2 || h[0].CurrentBytes != 200 || h[0].OldBytes == nil || h[1].CurrentBytes != 300 || h[1].OldBytes != nil {
		t.Fatalf("history %+v, %v", h, err)
	}
	size, at, ok, err := st.RepoSize(ctx, repo)
	if err != nil || !ok || size.CurrentBytes != 300 || size.OldBytes != nil || at == "" {
		t.Fatalf("%+v %s %v %v", size, at, ok, err)
	}
	series, err := st.QueryMetrics(ctx, "daily", 0)
	if err != nil {
		t.Fatal(err)
	}
	for name := range series {
		if strings.Contains(name, "nas") || strings.Contains(name, "pa55word") {
			t.Errorf("a metric names the repository: %s", name)
		}
	}
	var kept string
	if err := st.db.QueryRow(`SELECT repo FROM backup_repo_sizes`).Scan(&kept); err != nil || kept != "rest:https://h/nas" {
		t.Errorf("kept %q, %v", kept, err)
	}

	// The default price until one is set; none stays none.
	const b2 = "b2:bucket:nas"
	if p, err := st.RepoPrice(ctx, b2); err != nil || p.PerTB == nil || *p.PerTB != 6.95 || p.FreeGB != 10 {
		t.Fatalf("%+v %v", p, err)
	}
	if err := st.SetRepoPrice(ctx, b2, domain.RepoPrice{}); err != nil {
		t.Fatal(err)
	}
	if p, err := st.RepoPrice(ctx, b2); err != nil || p.PerTB != nil || p.FreeGB != 0 {
		t.Fatalf("%+v %v", p, err)
	}

	// What a run added goes with its job, and only for its repository.
	if err := st.UpsertJob(ctx, domain.Job{ID: "j", Name: "j", Kind: "backup.restic", Spec: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"j", "gone"} {
		if err := st.SaveBackupAdded(ctx, id, repo, 7, now); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	st = open() // the migration runs again
	defer st.Close()
	if n, _, err := st.BackupAdded(ctx, "j", repo); err != nil || n == nil || *n != 7 {
		t.Fatal(n, err)
	}
	if n, _, _ := st.BackupAdded(ctx, "j", b2); n != nil {
		t.Error("another repository has it too")
	}
	if n, _, _ := st.BackupAdded(ctx, "gone", repo); n != nil {
		t.Error("kept for a job that is not there")
	}
	if err := st.DeleteJob(ctx, "j"); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := st.BackupAdded(ctx, "j", repo); n != nil {
		t.Error("kept after the job was deleted")
	}
}
