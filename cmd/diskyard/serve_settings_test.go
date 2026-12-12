package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
)

func TestResolveServeSettings(t *testing.T) {
	makeFlags := func(args ...string) (*pflag.FlagSet, serveFlagValues) {
		fs := pflag.NewFlagSet("serve", pflag.ContinueOnError)
		var fv serveFlagValues
		fs.StringVar(&fv.ListenAddr, "listen", defaultServeListen, "")
		fs.StringVar(&fv.TLSCert, "tls-cert", "", "")
		fs.StringVar(&fv.TLSKey, "tls-key", "", "")
		fs.BoolVar(&fv.SecureCookies, "secure-cookies", true, "")
		fs.StringVar(&fv.TrustedProxiesRaw, "trusted-proxies", "", "")
		if err := fs.Parse(args); err != nil {
			t.Fatalf("parse flags %v: %v", args, err)
		}
		return fs, fv
	}
	envMap := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	t.Run("defaults_loopback_only", func(t *testing.T) {
		fs, fv := makeFlags()
		got, err := resolveServeSettings(fs, fv, envMap(nil))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ListenAddr != "127.0.0.1:8480" {
			t.Fatalf("ListenAddr = %q, want 127.0.0.1:8480", got.ListenAddr)
		}
		if !got.SecureCookies {
			t.Fatalf("SecureCookies = false, want true")
		}
		if got.TLSCert != "" || got.TLSKey != "" || len(got.TrustedProxies) != 0 {
			t.Fatalf("unexpected non-empty defaults: %+v", got)
		}
	})

	t.Run("env_overrides_defaults", func(t *testing.T) {
		fs, fv := makeFlags()
		got, err := resolveServeSettings(fs, fv, envMap(map[string]string{
			"DISKYARD_LISTEN":          "192.168.1.10:8443",
			"DISKYARD_TLS_CERT":        "/etc/diskyard/fullchain.pem",
			"DISKYARD_TLS_KEY":         "/etc/diskyard/privkey.pem",
			"DISKYARD_SECURE_COOKIES":  "false",
			"DISKYARD_TRUSTED_PROXIES": "127.0.0.1, ::1",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ListenAddr != "192.168.1.10:8443" {
			t.Fatalf("ListenAddr = %q", got.ListenAddr)
		}
		if got.TLSCert != "/etc/diskyard/fullchain.pem" || got.TLSKey != "/etc/diskyard/privkey.pem" {
			t.Fatalf("TLS = %q / %q", got.TLSCert, got.TLSKey)
		}
		// Direct TLS always forces Secure cookies on.
		if !got.SecureCookies {
			t.Fatalf("SecureCookies = false with TLS enabled, want true")
		}
		wantProxies := []netip.Prefix{
			netip.MustParsePrefix("127.0.0.1/32"),
			netip.MustParsePrefix("::1/128"),
		}
		if len(got.TrustedProxies) != len(wantProxies) || got.TrustedProxies[0] != wantProxies[0] || got.TrustedProxies[1] != wantProxies[1] {
			t.Fatalf("TrustedProxies = %v, want %v", got.TrustedProxies, wantProxies)
		}
	})

	t.Run("env_secure_cookies_false_without_tls", func(t *testing.T) {
		fs, fv := makeFlags()
		got, err := resolveServeSettings(fs, fv, envMap(map[string]string{
			"DISKYARD_LISTEN":         "0.0.0.0:8480",
			"DISKYARD_SECURE_COOKIES": "false",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.SecureCookies {
			t.Fatalf("SecureCookies = true, want false")
		}
	})

	t.Run("flags_override_env", func(t *testing.T) {
		fs, fv := makeFlags(
			"--listen", "127.0.0.1:9000",
			"--secure-cookies=true",
			"--trusted-proxies", "10.0.0.0/8",
		)
		got, err := resolveServeSettings(fs, fv, envMap(map[string]string{
			"DISKYARD_LISTEN":          "0.0.0.0:8480",
			"DISKYARD_SECURE_COOKIES":  "false",
			"DISKYARD_TRUSTED_PROXIES": "127.0.0.1",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ListenAddr != "127.0.0.1:9000" {
			t.Fatalf("ListenAddr = %q, want flag value", got.ListenAddr)
		}
		if !got.SecureCookies {
			t.Fatalf("SecureCookies = false, want flag value true")
		}
		if len(got.TrustedProxies) != 1 || got.TrustedProxies[0] != netip.MustParsePrefix("10.0.0.0/8") {
			t.Fatalf("TrustedProxies = %v, want [10.0.0.0/8]", got.TrustedProxies)
		}
	})

	t.Run("empty_env_keeps_loopback_default", func(t *testing.T) {
		fs, fv := makeFlags()
		got, err := resolveServeSettings(fs, fv, envMap(map[string]string{
			"DISKYARD_LISTEN": "",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ListenAddr != "127.0.0.1:8480" {
			t.Fatalf("ListenAddr = %q, want loopback default", got.ListenAddr)
		}
	})

	badCases := []struct {
		name    string
		args    []string
		env     map[string]string
		wantErr string
	}{
		{
			name:    "implicit_all_interfaces_rejected",
			env:     map[string]string{"DISKYARD_LISTEN": ":8480"},
			wantErr: "DISKYARD_LISTEN in /etc/diskyard/diskyard.env: listen address \":8480\" has no host",
		},
		{
			name:    "flag_implicit_all_interfaces_rejected",
			args:    []string{"--listen", ":8480"},
			wantErr: "--listen: listen address \":8480\" has no host",
		},
		{
			name:    "missing_port",
			env:     map[string]string{"DISKYARD_LISTEN": "127.0.0.1"},
			wantErr: "is not host:port",
		},
		{
			name:    "port_out_of_range",
			env:     map[string]string{"DISKYARD_LISTEN": "127.0.0.1:70000"},
			wantErr: "from 1 to 65535",
		},
		{
			name:    "port_zero",
			env:     map[string]string{"DISKYARD_LISTEN": "127.0.0.1:0"},
			wantErr: "from 1 to 65535",
		},
		{
			name:    "tls_cert_without_key",
			env:     map[string]string{"DISKYARD_TLS_CERT": "/etc/ssl/cert.pem"},
			wantErr: "DISKYARD_TLS_CERT in /etc/diskyard/diskyard.env is set but the TLS key is not",
		},
		{
			name:    "tls_key_without_cert",
			args:    []string{"--tls-key", "/etc/ssl/key.pem"},
			wantErr: "--tls-key is set but the TLS certificate is not",
		},
		{
			name:    "bad_secure_cookies_env",
			env:     map[string]string{"DISKYARD_SECURE_COOKIES": "maybe"},
			wantErr: "DISKYARD_SECURE_COOKIES",
		},
		{
			name:    "bad_trusted_proxies_env",
			env:     map[string]string{"DISKYARD_TRUSTED_PROXIES": "not-an-ip"},
			wantErr: "DISKYARD_TRUSTED_PROXIES in /etc/diskyard/diskyard.env: invalid trusted proxy",
		},
		{
			name:    "relative_tls_path",
			env:     map[string]string{"DISKYARD_TLS_CERT": "cert.pem", "DISKYARD_TLS_KEY": "/etc/ssl/key.pem"},
			wantErr: "must be a clean absolute path",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			fs, fv := makeFlags(tc.args...)
			_, err := resolveServeSettings(fs, fv, envMap(tc.env))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func writeSelfSigned(t *testing.T, dir, name string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{name}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, keyFile := filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return cert, keyFile
}

// The packaged unit runs `serve copy-tls` as root so serve, as _diskyard,
// can use a key only root can read (certbot's); serve then reads the copies.
func TestCopyTLSAndServeUsesTheCopies(t *testing.T) {
	src, runtimeDir := t.TempDir(), t.TempDir()
	cert, key := writeSelfSigned(t, src, "nas")
	s := serveSettings{TLSCert: cert, TLSKey: key}

	if err := copyTLS(s, runtimeDir); err != nil {
		t.Fatalf("copyTLS: %v", err)
	}
	for _, f := range []string{tlsCopyCert, tlsCopyKey} {
		fi, err := os.Stat(filepath.Join(runtimeDir, f))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("copy %s: %v, mode %v; want 0600", f, err, fi)
		}
	}
	gotCert, gotKey, err := tlsFiles(s, runtimeDir)
	if err != nil || gotCert != filepath.Join(runtimeDir, tlsCopyCert) || gotKey != filepath.Join(runtimeDir, tlsCopyKey) {
		t.Fatalf("tlsFiles = %q, %q, %v; want the copies", gotCert, gotKey, err)
	}
	// Run by hand, without the unit's runtime directory: the originals.
	if gotCert, _, err := tlsFiles(s, ""); err != nil || gotCert != cert {
		t.Fatalf("tlsFiles without runtime dir = %q, %v", gotCert, err)
	}

	// A certificate and key that don't belong together stop the start.
	_, otherKey := writeSelfSigned(t, src, "other")
	if err := copyTLS(serveSettings{TLSCert: cert, TLSKey: otherKey}, runtimeDir); err == nil || !strings.Contains(err.Error(), "don't load as a pair") {
		t.Fatalf("mismatched pair: %v", err)
	}
	if _, _, err := tlsFiles(serveSettings{TLSCert: cert, TLSKey: otherKey}, ""); err == nil {
		t.Fatal("tlsFiles accepted a mismatched pair")
	}

	// TLS turned off again: no copy of the key is left behind.
	if err := copyTLS(serveSettings{}, runtimeDir); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(runtimeDir, tlsCopyKey)) || fileExists(filepath.Join(runtimeDir, tlsCopyCert)) {
		t.Fatal("copies were left after TLS was turned off")
	}
}
