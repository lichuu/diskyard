package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"diskyard/internal/domain"
	"diskyard/internal/jobs"
	"diskyard/internal/store"
)

// A deleted job takes its passwords and what its runs remembered with it.
func TestDeletedJobLeavesNothingBehind(t *testing.T) {
	_, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	put := func(id, kind string, spec map[string]any, secrets ...string) {
		t.Helper()
		raw, _ := json.Marshal(spec)
		if err := st.UpsertJob(ctx, domain.Job{ID: id, Name: id, Kind: kind, Enabled: true, Spec: raw}); err != nil {
			t.Fatal(err)
		}
		for _, name := range secrets {
			if err := st.PutSecret(ctx, name, []byte("k3y")); err != nil {
				t.Fatal(err)
			}
		}
		for _, flag := range []string{store.JobFlagSourceGuard, store.JobFlagPruned, store.JobFlagPruneChecked, store.JobFlagWatchResult} {
			if err := st.SetMetaFlag(ctx, flag+id, "x"); err != nil {
				t.Fatal(err)
			}
		}
	}
	report := jobs.ReportTokenName
	own := jobs.JobSecretName
	put("pull", jobs.PullSSHKind, map[string]any{"secretName": own("pull")}, own("pull"), report("pull"), "job:pull")
	put("pull2", jobs.PullSSHKind, map[string]any{}, own("pull2"), report("pull2"))
	put("indexed", "backup.restic", map[string]any{"repo": " /srv/a ", "secretName": own("indexed")}, own("indexed"), "restic:/srv/a")
	// The only copy of a repository's password, and one another job names.
	put("only", "backup.restic", map[string]any{"repo": "/srv/b", "secretName": own("only")}, own("only"), report("only"))
	put("shared", jobs.PullSSHKind, map[string]any{}, own("shared"), report("shared"))
	put("user", jobs.PullSSHKind, map[string]any{"SecretName": own("shared")})

	left := func() []string {
		t.Helper()
		b, err := st.ExportConfigBundle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return b.RedactedSecrets
	}
	for _, id := range []string{"pull", "indexed", "only", "shared"} {
		if err := st.DeleteJob(ctx, id); err != nil {
			t.Fatal(err)
		}
		for _, flag := range []string{store.JobFlagSourceGuard, store.JobFlagPruned, store.JobFlagPruneChecked, store.JobFlagWatchResult} {
			if v, err := st.GetMetaFlag(ctx, flag+id); err != nil || v != "" {
				t.Errorf("%s%s is left: %q %v", flag, id, v, err)
			}
		}
	}
	want := []string{own("only"), own("pull2"), report("pull2"), own("shared"), "restic:/srv/a"}
	slices.Sort(want)
	if got := left(); !slices.Equal(got, want) {
		t.Errorf("secrets left:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if v, _ := st.GetMetaFlag(ctx, store.JobFlagSourceGuard+"pull2"); v != "x" {
		t.Error("another job's record went too")
	}
	if err := st.DeleteJob(ctx, "pull"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("deleting it again: %v", err)
	}
}

// The password kept for a repository is the one typed last, for any of its
// jobs. A job's own copy goes only when it is that same one.
func TestDeletedJobLeavesTheRepositorysPassword(t *testing.T) {
	_, st, _, _ := newTestJobsEnv(t)
	ctx := context.Background()
	const repo = "/srv/a"
	add := func(id, password string) {
		t.Helper()
		if err := st.WithJobWrite(ctx, func(w *store.JobWrite) error {
			j := domain.Job{ID: id, Name: id, Kind: "backup.restic", Enabled: true, Spec: json.RawMessage(`{"repo":"` + repo + `"}`)}
			spec, err := jobs.SaveJobSecrets(ctx, w, j, password, nil, nil)
			if err != nil {
				return err
			}
			j.Spec = spec
			return w.SaveJob(ctx, j, false, false)
		}); err != nil {
			t.Fatal(err)
		}
	}
	add("a", "right")
	if err := st.PutSecret(ctx, "job:a", []byte("right")); err != nil {
		t.Fatal(err)
	}
	add("b", "typo")
	for _, id := range []string{"b", "a"} {
		if err := st.DeleteJob(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{
		"restic:" + repo: "typo", jobs.JobSecretName("b"): "", jobs.JobSecretName("a"): "right", "job:a": "right",
	} {
		if got, err := st.GetSecret(ctx, name); string(got) != want {
			t.Errorf("%s is %q (%v), want %q", name, got, err, want)
		}
	}
}
