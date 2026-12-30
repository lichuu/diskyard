package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"diskyard/internal/domain"
	"diskyard/internal/driver"
	"diskyard/internal/store"
)

func TestSaveShareChecksRevision(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Share CRUD + optimistic revision check
	sh := domain.Share{
		Name: "media",
		Path: "/srv/media",
		SMB:  domain.SMBConfig{Enabled: true, Browseable: true, Access: domain.AccessPublic},
	}
	host := driver.NewMock()
	saved, _, err := st.SaveShare(ctx, host, sh, true)
	if err != nil || saved.Revision != 1 {
		t.Fatalf("create share: %+v err=%v", saved, err)
	}
	sh = saved
	sh.Revision = 99
	if _, _, err := st.SaveShare(ctx, host, sh, false); !errors.Is(err, store.ErrStale) {
		t.Fatalf("expected ErrStale, got %v", err)
	}

	saved.Comment = "Updated"
	saved2, _, err := st.SaveShare(ctx, host, saved, false)
	if err != nil || saved2.Revision != 2 {
		t.Fatalf("update share: %+v err=%v", saved2, err)
	}
}

func TestUpgradePreV3DatabaseBackfillsShareIDsAndSequence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "upgrade.db")
	keyPath := filepath.Join(dir, "master.key")

	// Simulate an existing pre-v3 SQLite database with a share at revision=5 and NO id column.
	st1, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sh := domain.Share{Name: "legacy", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}
	host := driver.NewMock()
	saved, _, err := st1.SaveShare(ctx, host, sh, true)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	_ = st1.Close()

	// Manually blank out id and reset share_seq to 0 (simulating the pre-fix v3 migration bug).
	rawDB, err := store.OpenRawForTest(dbPath)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	_, _ = rawDB.Exec(`UPDATE shares SET id = '', revision = 7 WHERE name = ?`, saved.Name)
	_, _ = rawDB.Exec(`UPDATE config SET revision = 0 WHERE key = 'share_seq'`)
	_ = rawDB.Close()

	// Re-open through store.Open -> MUST backfill sh_... ID and bump share_seq >= 7!
	st2, err := store.Open(dbPath, keyPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()

	upgraded, err := st2.GetShare(ctx, "legacy")
	if err != nil {
		t.Fatalf("get upgraded: %v", err)
	}
	if upgraded.ID == "" {
		t.Fatal("upgraded share still has empty ID")
	}
	// Updating legacy share must advance strictly past revision 7.

	updated, _, err := st2.SaveShare(ctx, host, upgraded, false)
	if err != nil || updated.Revision <= 7 {
		t.Fatalf("expected revision > 7 after upgrade, got %+v err=%v", updated, err)
	}
}

func TestJobContentSinceSurvivesOnlySameContentSaves(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	j := domain.Job{ID: "j1", Name: "One", Kind: "backup.restic", Enabled: true, Spec: json.RawMessage(`{"repo":"/r","paths":["/a"]}`)}
	if err := st.UpsertJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	created, _ := st.GetJob(ctx, "j1")
	since := created.UpdatedAt
	save := func(j domain.Job) error {
		return st.WithJobWrite(ctx, func(w *store.JobWrite) error { return w.SaveJob(ctx, j, true, false) })
	}

	time.Sleep(time.Millisecond)
	created.Enabled = false
	if err := save(created); err != nil {
		t.Fatal(err)
	}
	paused, _ := st.GetJob(ctx, "j1")
	if paused.UpdatedAt == since || st.JobContentSince(ctx, paused) != since {
		t.Fatalf("pause: updated %s, content since %s, want %s", paused.UpdatedAt, st.JobContentSince(ctx, paused), since)
	}

	// A stale edit must not undo the pause or invalidate the backup evidence.
	created.Enabled = true
	if err := save(created); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale save: %v", err)
	}
	cur, _ := st.GetJob(ctx, "j1")
	if cur.Enabled || cur.UpdatedAt != paused.UpdatedAt || st.JobContentSince(ctx, cur) != since {
		t.Fatalf("stale save changed the job: %+v", cur)
	}

	// Any ordinary save is a change of content.
	time.Sleep(time.Millisecond)
	if err := save(cur); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if err := st.UpsertJob(ctx, cur); err != nil {
		t.Fatal(err)
	}
	cur, _ = st.GetJob(ctx, "j1")
	if st.JobContentSince(ctx, cur) != cur.UpdatedAt {
		t.Fatalf("ordinary save: content since %s, want %s", st.JobContentSince(ctx, cur), cur.UpdatedAt)
	}
}

func TestAuditEntryIsKeptWhenTheRequestIsCancelled(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "a.db"), filepath.Join(dir, "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := st.AppendAudit(ctx, domain.AuditEntry{Actor: "admin", Action: "share.delete", Target: "docs", Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	entries, err := st.ListAudit(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Target != "docs" {
		t.Fatalf("audit log: %+v", entries)
	}
}

func TestAuditEntryIsKeptWhileTheDatabaseIsHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "a.db"), filepath.Join(dir, "a.key"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		appended := make(chan error, 1)
		if err := st.WithJobWrite(t.Context(), func(*store.JobWrite) error {
			go func() {
				appended <- st.AppendAudit(t.Context(), domain.AuditEntry{Actor: "admin", Action: "share.delete", Target: "docs", Outcome: "ok"})
			}()
			time.Sleep(time.Hour) // on the test's own clock
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-appended; err != nil {
			t.Errorf("append: %v", err)
		}
		entries, err := st.ListAudit(t.Context(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Target != "docs" {
			t.Fatalf("audit log: %+v", entries)
		}
	})
}

func TestLostAuditEntryIsLoggedWithoutItsDetail(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "a.db"), filepath.Join(dir, "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	err = st.AppendAudit(context.Background(), domain.AuditEntry{Actor: "eve\nforged line", Action: "auth.login", Outcome: "denied", Detail: "SECRETKEY"})
	if err == nil {
		t.Fatal("a closed store took the entry")
	}
	got := logged.String()
	for _, want := range []string{`"auth.login"`, `"eve\nforged line"`, err.Error()} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %s: %q", want, got)
		}
	}
	if strings.Count(got, "\n") != 1 || strings.Contains(got, "SECRETKEY") {
		t.Errorf("log: %q", got)
	}
}

func TestRenameShareSkipsUnreadableJobs(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "diskyard.db")
	st, err := store.Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host := driver.NewMock()
	sh, _, err := st.SaveShare(ctx, host, domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}, true)
	if err != nil {
		t.Fatal(err)
	}
	for id, spec := range map[string]string{"broken": "{}", "linked": `{"shareName":"media"}`} {
		if err := st.UpsertJob(ctx, domain.Job{ID: id, Name: id, Kind: "backup.restic", Spec: json.RawMessage(spec)}); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := store.OpenRawForTest(path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE jobs SET spec_json='{' WHERE id='broken'`); err != nil {
		t.Fatal(err)
	}
	sh.Name = "films"
	if _, _, err := st.SaveShare(ctx, host, sh, false); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"broken": "{", "linked": `{"shareName":"films"}`} {
		if job, err := st.GetJob(ctx, id); err != nil || string(job.Spec) != want {
			t.Errorf("%s after rename: %s, %v", id, job.Spec, err)
		}
	}
}

type readingShareHost struct {
	*driver.MockHost
	st *store.Store
}

func (h readingShareHost) ApplyShares(ctx context.Context, cfg domain.SystemConfig, shares []domain.Share) (domain.ApplyResult, error) {
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	current, err := h.st.ListShares(readCtx)
	if err != nil {
		return domain.ApplyResult{}, err
	}
	if len(current) != 0 {
		return domain.ApplyResult{}, errors.New("uncommitted share visible during apply")
	}
	return h.MockHost.ApplyShares(ctx, cfg, shares)
}

func TestListSharesDuringApply(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "diskyard.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	host := readingShareHost{driver.NewMock(), st}
	sh := domain.Share{Name: "media", Path: "/srv/media", SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}
	if _, _, err := st.SaveShare(t.Context(), host, sh, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetShare(t.Context(), sh.Name); err != nil {
		t.Fatal(err)
	}
}

func TestSimultaneousDatabaseOpen(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "diskyard.db")
		if upgrade {
			st, err := store.Open(path, "")
			if err != nil {
				t.Fatal(err)
			}
			st.Close()
			db, err := store.OpenRawForTest(path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("ALTER TABLE shares DROP COLUMN no_backup")
			db.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		done := make(chan error)
		for range 8 {
			go func() {
				<-start
				st, err := store.Open(path, "")
				if err == nil {
					_, err = st.ListShares(t.Context())
					st.Close()
				}
				done <- err
			}()
		}
		close(start)
		for range 8 {
			if err := <-done; err != nil {
				t.Errorf("open (upgrade=%t): %v", upgrade, err)
			}
		}
	}
}

// Nobody shows the cookie of most sessions that have ended, so signing in
// removes them.
func TestSigningInRemovesEndedSessions(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "d.db")
	st, err := store.Open(path, filepath.Join(dir, "k"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	add := func(name string, ends time.Duration) {
		t.Helper()
		if err := st.CreateSession(ctx, store.Session{TokenHash: []byte(name), Actor: "ada", Role: "admin", AuthMethod: "password", ExpiresAt: time.Now().Add(ends)}); err != nil {
			t.Fatal(err)
		}
	}
	add("ended", -time.Hour)
	add("open", time.Hour)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var names string
	if err := db.QueryRow(`SELECT group_concat(CAST(token_hash AS TEXT)) FROM sessions`).Scan(&names); err != nil || names != "open" {
		t.Errorf("sessions kept: %q %v", names, err)
	}
}
