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
