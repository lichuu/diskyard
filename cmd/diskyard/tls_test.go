package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"diskyard/internal/system"
)

// serve refuses half a TLS config, and a key others can read, before it
// listens.
func TestServeRefusesBadTLSConfig(t *testing.T) {
	path, cfg := testConfig(t)
	dir := filepath.Dir(path)
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	for _, p := range []string{cert, key} {
		if err := os.WriteFile(p, []byte("not a real pem\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg.AdminPasswordHash = "x"

	cfg.TLSCert = cert
	if err := system.SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLI("", "serve", "--config", path, "--listen", "127.0.0.1:0")
	if code != 1 || !strings.Contains(stderr, "tls_cert is set but tls_key is not; set tls_key") {
		t.Fatalf("cert only: exit %d, %s", code, stderr)
	}

	cfg.TLSKey = key
	if err := system.SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCLI("", "serve", "--config", path, "--listen", "127.0.0.1:0")
	if code != 1 || !strings.Contains(stderr, "is readable by group or others (mode 0644); run chmod 600") {
		t.Fatalf("open key: exit %d, %s", code, stderr)
	}

	if err := os.Chmod(key, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runCLI("", "serve", "--config", path, "--listen", "127.0.0.1:0")
	if code != 1 || !strings.Contains(stderr, "do not make a pair") {
		t.Fatalf("not a pair: exit %d, %s", code, stderr)
	}
}
