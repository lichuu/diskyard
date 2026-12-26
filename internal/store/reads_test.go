package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// slowHost stands in for host tools that take their time: ApplyShares says it
// was entered and returns when released. No other host call is expected.
type slowHost struct {
	ShareHost
	entered, release chan struct{}
}

func (h slowHost) ApplyShares(context.Context, domain.SystemConfig, []domain.Share) (domain.ApplyResult, error) {
	h.entered <- struct{}{}
	<-h.release
	return domain.ApplyResult{}, nil
}

func (h slowHost) InspectImportableShares(context.Context, domain.SystemConfig, []domain.Share) ([]domain.ImportableShare, error) {
	return nil, nil
}

func openReads(t *testing.T, dbPath string) *Store {
	t.Helper()
	st, err := Open(dbPath, filepath.Join(filepath.Dir(dbPath), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func testSession(hash string) Session {
	return Session{TokenHash: []byte(hash), Actor: "admin", Role: "admin", AuthMethod: "password", ExpiresAt: time.Now().Add(time.Hour)}
}

func TestReadsShowTheStateBeforeASaveThatIsUnderWay(t *testing.T) {
	ctx, reading := t.Context(), ForReading(t.Context())
	st := openReads(t, filepath.Join(t.TempDir(), "d.db"))
	if err := st.CreateSession(ctx, testSession("one")); err != nil {
		t.Fatal(err)
	}
	host := slowHost{entered: make(chan struct{}), release: make(chan struct{})}
	saved := make(chan error, 1)
	go func() {
		_, _, err := st.SaveShare(ctx, host, domain.Share{Name: "media", Path: "/srv/media",
			SMB: domain.SMBConfig{Enabled: true, Access: domain.AccessPublic}}, true)
		saved <- err
	}()
	<-host.entered

	// The first read of this store: its connection is opened during the save.
	soon, cancel := context.WithTimeout(reading, 3*time.Second)
	defer cancel()
	if _, err := st.GetSession(soon, []byte("one")); err != nil {
		t.Errorf("session during a save: %v", err)
	}
	if list, err := st.ListShares(soon); err != nil || len(list) != 0 {
		t.Errorf("shares during a save: %+v, %v", list, err)
	}
	if list, err := st.ListShareHistory(soon, "media", 10); err != nil || len(list) != 0 {
		t.Errorf("history during a save: %+v, %v", list, err)
	}
	// Any other read keeps waiting for the save, as a later write needs.
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if _, err := st.ListShares(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("an ordinary read did not wait for the save: %v", err)
	}

	host.release <- struct{}{}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if list, err := st.ListShares(reading); err != nil || len(list) != 1 {
		t.Errorf("shares after the save: %+v, %v", list, err)
	}
}

// Every reader must see what was committed before its read began, whichever
// connection or process wrote it: a session signed out stays signed out.
func TestReadsSeeEveryCommittedWrite(t *testing.T) {
	ctx, reading := t.Context(), ForReading(t.Context())
	dbPath := filepath.Join(t.TempDir(), "d.db")
	web, cli := openReads(t, dbPath), openReads(t, dbPath)
	everyReader := func(what string, want error, hash string) {
		t.Helper()
		var wg sync.WaitGroup
		for range 2 * maxReaders {
			wg.Go(func() {
				if _, err := web.GetSession(reading, []byte(hash)); !errors.Is(err, want) {
					t.Errorf("%s: got %v, want %v", what, err, want)
				}
			})
		}
		wg.Wait()
	}
	for i := range 100 {
		writer, hash := web, fmt.Sprint(i)
		if i%2 == 1 {
			writer = cli
		}
		if err := writer.CreateSession(ctx, testSession(hash)); err != nil {
			t.Fatal(err)
		}
		everyReader("signed in", nil, hash)
		if err := writer.DeleteSession(ctx, []byte(hash)); err != nil {
			t.Fatal(err)
		}
		everyReader("signed out", ErrNotFound, hash)
		if t.Failed() {
			return
		}
	}
}

// A client that disconnects in the middle of a read must not leave a
// statement open: it would pin that connection to an old snapshot.
func TestACanceledReadDoesNotPinAReader(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "d.db")
	st, cli := openReads(t, dbPath), openReads(t, dbPath)
	for i := range 500 {
		if err := st.AppendAudit(ctx, domain.AuditEntry{Actor: "a", Action: fmt.Sprint(i), Outcome: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	for round := range 20 {
		// Hold every reader in the middle of its rows, then hang up on all.
		gone, hangUp := context.WithCancel(ForReading(ctx))
		var open []*sql.Rows
		for range maxReaders {
			rows, err := st.reader(gone).QueryContext(gone, `SELECT id FROM audit_log`)
			if err != nil {
				t.Fatal(err)
			}
			if !rows.Next() {
				t.Fatal("no rows")
			}
			open = append(open, rows)
		}
		hangUp()
		for st.reads.Stats().InUse > 0 { // database/sql closes the rows
			time.Sleep(100 * time.Microsecond)
		}
		for _, rows := range open {
			if err := rows.Err(); !errors.Is(err, context.Canceled) {
				t.Fatalf("the read was not canceled: %v", err)
			}
		}

		// And at any other moment of a request.
		var wg sync.WaitGroup
		for range 5 * maxReaders {
			wg.Go(func() {
				gone, hangUp := context.WithTimeout(ForReading(ctx), rand.N(time.Millisecond))
				defer hangUp()
				_, _ = st.ListAudit(gone, 500)
			})
		}
		wg.Wait()

		hash := fmt.Sprint("after ", round)
		if err := cli.CreateSession(ctx, testSession(hash)); err != nil {
			t.Fatal(err)
		}
		// All readers at once, so that each connection answers.
		var conns []*sql.Conn
		for range maxReaders {
			c, err := st.reads.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, c)
		}
		for i, c := range conns {
			var n int
			if err := c.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, []byte(hash)).Scan(&n); err != nil || n != 1 {
				t.Errorf("round %d: reader %d is behind: %d, %v", round, i, n, err)
			}
			c.Close()
		}
		if t.Failed() {
			return
		}
	}
	// Nothing keeps the WAL from being folded in completely.
	var busy, frames, done int
	if err := st.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &done); err != nil || busy != 0 {
		t.Errorf("checkpoint: busy %d, %v", busy, err)
	}
}

func TestReadersCannotWriteOrCreate(t *testing.T) {
	dir := t.TempDir()
	st := openReads(t, filepath.Join(dir, "d.db"))
	if _, err := st.reads.Exec(`DELETE FROM sessions`); err == nil {
		t.Error("a reader wrote to the database")
	}
	// The readers open late. If the file is gone by then, they must fail and
	// not start an empty database in its place.
	gone := openReads(t, filepath.Join(dir, "gone.db"))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(gone.dbPath + suffix)
	}
	if _, err := gone.GetConfig(ForReading(t.Context())); err == nil {
		t.Error("read a database that is gone")
	}
	if _, err := os.Stat(gone.dbPath); err == nil {
		t.Error("a reader created the database")
	}
}

// SQLite starts the WAL over only when no reader is in it, so readers that
// never pause let it grow. The first pause must end that, and Close must still
// fold it into the database file.
func TestThePauseOfReadersEndsWALGrowth(t *testing.T) {
	ctx, reading := t.Context(), ForReading(t.Context())
	dbPath := filepath.Join(t.TempDir(), "d.db")
	st := openReads(t, dbPath)
	detail := string(make([]byte, 3000))
	write := func(n int) int64 {
		t.Helper()
		for range n {
			if err := st.AppendAudit(ctx, domain.AuditEntry{Actor: "a", Action: "x", Outcome: "ok", Detail: detail}); err != nil {
				t.Fatal(err)
			}
		}
		fi, err := os.Stat(dbPath + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range maxReaders {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := st.ListAudit(reading, 100); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	busy := write(400)
	close(stop)
	wg.Wait()
	// Some 20 MB more: without starting over, the file would hold it all.
	after := write(1000)
	t.Logf("WAL: %d KiB with readers, %d KiB after %d more writes", busy>>10, after>>10, 1000)
	if after > busy+8<<20 {
		t.Errorf("the WAL went on growing without readers: %d MiB, then %d MiB", busy>>20, after>>20)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dbPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Close left the WAL behind: %v", err)
	}
}

func TestReadsOfADatabaseInMemory(t *testing.T) {
	st, err := Open(":memory:", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateSession(t.Context(), testSession("one")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSession(ForReading(t.Context()), []byte("one")); err != nil {
		t.Error(err)
	}
}
