package store

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentFirstOpenUsesOneMasterKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	start := make(chan struct{})
	var wg sync.WaitGroup
	boxes := make([]*SecretBox, 32)
	for i := range boxes {
		wg.Go(func() {
			<-start
			box, err := OpenSecretBox(path)
			if err != nil {
				t.Error(err)
				return
			}
			boxes[i] = box
		})
	}
	close(start)
	wg.Wait()
	reopened, err := OpenSecretBox(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range boxes {
		if b == nil {
			continue
		}
		nonce := make([]byte, b.aead.NonceSize())
		rand.Read(nonce)
		if _, err := reopened.aead.Open(nil, nonce, b.aead.Seal(nil, nonce, []byte("fixture"), nil), nil); err != nil {
			t.Fatal("a concurrent opener encrypted data the persisted key cannot read")
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("unexpected files: %v (%v)", files, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("master key permissions: %v (%v)", info, err)
	}
}

func TestMissingOrReplacedKeyCannotSplitAnExistingStore(t *testing.T) {
	dir := t.TempDir()
	db, key := filepath.Join(dir, "diskyard.db"), filepath.Join(dir, "master.key")
	st, err := Open(db, key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	if err := st.PutSecret(ctx, "test", []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SnapshotSettings(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(key, key+".saved"); err != nil {
		t.Fatal(err)
	}
	refuse := func() {
		t.Helper()
		if other, err := Open(db, key); err == nil {
			other.Close()
			t.Error("opened encrypted store with a different key")
		}
	}
	refuse()
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Error("created a replacement key for an encrypted store")
	}
	if _, err := OpenSecretBox(key); err != nil {
		t.Fatal(err)
	}
	refuse()
	if _, err := st.SnapshotSettings(ctx); err == nil {
		t.Error("backed up the wrong master key")
	}
	backup := st.SettingsBackupDir()
	cp, err := Open(filepath.Join(backup, "diskyard.db"), filepath.Join(backup, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()
	if got, err := cp.GetSecret(ctx, "test"); err != nil || string(got) != "fixture" {
		t.Fatal("prior settings backup is unreadable")
	}
}

func TestUnreadableSecretReturnsError(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.PutSecret(t.Context(), "fixture", []byte("value")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("UPDATE secrets SET nonce = X'' WHERE name = 'fixture'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecret(t.Context(), "fixture"); err == nil {
		t.Fatal("corrupt record accepted")
	}
}
