package system

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// selfSigned makes a certificate for 127.0.0.1 with the given serial and
// returns it and its key, both PEM.
func selfSigned(t *testing.T, serial int64) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "diskyard test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"shares.example.com"},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})
}

// replace writes data to path the way certbot and acme.sh do it: a new file
// renamed over the old one.
func replace(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

type tlsFixture struct {
	dir, cert, key string
	logs           *syncBuffer
	now            time.Time
	files          *CertFiles
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newTLSFixture(t *testing.T) *tlsFixture {
	t.Helper()
	dir := t.TempDir()
	f := &tlsFixture{dir: dir, cert: filepath.Join(dir, "fullchain.pem"), key: filepath.Join(dir, "privkey.pem"), logs: &syncBuffer{}, now: time.Now()}
	c, k := selfSigned(t, 1)
	replace(t, f.cert, c, 0o644)
	replace(t, f.key, k, 0o600)
	files, err := LoadCertFiles(f.cert, f.key, log.New(f.logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	files.Now = func() time.Time { return f.now }
	f.files = files
	return f
}

func (f *tlsFixture) serial(t *testing.T) int64 {
	t.Helper()
	c, err := f.files.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Leaf.SerialNumber.Int64()
}

func TestTLSConfigValidation(t *testing.T) {
	tests := []struct {
		name      string
		cert, key string
		want      string
	}{
		{"neither", "", "", ""},
		{"both", "/etc/letsencrypt/live/example.com/fullchain.pem", "/etc/letsencrypt/live/example.com/privkey.pem", ""},
		{"cert only", "/etc/ssl/diskyard.pem", "", "tls_cert is set but tls_key is not; set tls_key"},
		{"key only", "", "/etc/ssl/diskyard.key", "tls_key is set but tls_cert is not; set tls_cert"},
		{"relative cert", "diskyard.pem", "/etc/ssl/diskyard.key", "tls_cert must be a clean absolute path"},
		{"unclean key", "/etc/ssl/diskyard.pem", "/etc/ssl/../ssl/diskyard.key", "tls_key must be a clean absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			c.TLSCert, c.TLSKey = tt.cert, tt.key
			err := c.Validate()
			if tt.want == "" && err != nil {
				t.Fatalf("want valid, got %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("want %q, got %v", tt.want, err)
			}
			if tt.want == "" && c.TLS() != (tt.cert != "") {
				t.Fatalf("TLS() = %v", c.TLS())
			}
		})
	}
}

func TestTLSConfigLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	in := `{"listen": "0.0.0.0:443", "tls_cert": "/etc/ssl/a.pem", "tls_key": "/etc/ssl/a.key"}`
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil || !c.TLS() || c.TLSCert != "/etc/ssl/a.pem" || c.TLSKey != "/etc/ssl/a.key" {
		t.Fatalf("got %+v, %v", c, err)
	}
}

func TestTLSKeyMustBePrivate(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	c, k := selfSigned(t, 1)
	replace(t, cert, c, 0o644)
	replace(t, key, k, 0o640)
	_, err := LoadCertFiles(cert, key, log.New(io.Discard, "", 0))
	if err == nil || !strings.Contains(err.Error(), "readable by group or others (mode 0640); run chmod 600") {
		t.Fatalf("got %v", err)
	}
	if err := os.Chmod(key, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCertFiles(cert, key, log.New(io.Discard, "", 0)); err != nil {
		t.Fatalf("0600 key refused: %v", err)
	}
	// A key that does not belong to the certificate.
	_, other := selfSigned(t, 2)
	replace(t, key, other, 0o600)
	if _, err := LoadCertFiles(cert, key, log.New(io.Discard, "", 0)); err == nil || !strings.Contains(err.Error(), "do not make a pair") {
		t.Fatalf("mismatched pair: %v", err)
	}
	if _, err := LoadCertFiles(filepath.Join(dir, "missing.pem"), key, log.New(io.Discard, "", 0)); err == nil {
		t.Fatal("a missing certificate loaded")
	}
}

func TestTLSReloadsChangedFiles(t *testing.T) {
	f := newTLSFixture(t)
	if got := f.serial(t); got != 1 {
		t.Fatalf("serial %d", got)
	}
	c, k := selfSigned(t, 2)
	replace(t, f.cert, c, 0o644)
	replace(t, f.key, k, 0o600)
	// Not looked at again within the interval.
	f.now = f.now.Add(time.Second)
	if got := f.serial(t); got != 1 {
		t.Fatalf("reloaded within the interval: serial %d", got)
	}
	f.now = f.now.Add(tlsCheckEvery)
	if got := f.serial(t); got != 2 {
		t.Fatalf("not reloaded: serial %d", got)
	}
	if !strings.Contains(f.logs.String(), "loaded the new certificate") {
		t.Fatalf("logs: %q", f.logs.String())
	}
}

func TestTLSBadRenewalKeepsOldPairAndLogsOnce(t *testing.T) {
	f := newTLSFixture(t)
	// Half a renewal: a new certificate with the old key.
	c, k := selfSigned(t, 3)
	replace(t, f.cert, c, 0o644)
	for range 3 {
		f.now = f.now.Add(tlsCheckEvery)
		if got := f.serial(t); got != 1 {
			t.Fatalf("serving serial %d, want the old 1", got)
		}
	}
	if n := strings.Count(f.logs.String(), "do not load"); n != 1 {
		t.Fatalf("logged %d times: %q", n, f.logs.String())
	}
	// The key arrives: the new pair is served.
	replace(t, f.key, k, 0o600)
	f.now = f.now.Add(tlsCheckEvery)
	if got := f.serial(t); got != 3 {
		t.Fatalf("serial %d after the key arrived", got)
	}
	// A key made readable by others is refused like a broken pair.
	c4, k4 := selfSigned(t, 4)
	replace(t, f.cert, c4, 0o644)
	replace(t, f.key, k4, 0o644)
	f.now = f.now.Add(tlsCheckEvery)
	if got := f.serial(t); got != 3 {
		t.Fatalf("served a pair whose key others can read: serial %d", got)
	}
	// Files gone for a moment: keep serving, log once.
	if err := os.Remove(f.key); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.now = f.now.Add(tlsCheckEvery)
		if got := f.serial(t); got != 3 {
			t.Fatalf("serial %d with the key missing", got)
		}
	}
	if n := strings.Count(f.logs.String(), "still serving"); n != 3 {
		t.Fatalf("want 3 still-serving lines, got %d: %q", n, f.logs.String())
	}
}

// TestServesHTTPSAndPicksUpARenewal serves over a real TLS listener, as
// "diskyard serve" does with tls_cert and tls_key, and checks that a new
// connection after a renewal gets the new certificate.
func TestServesHTTPSAndPicksUpARenewal(t *testing.T) {
	f := newTLSFixture(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:   http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }),
		TLSConfig: f.files.TLSConfig(),
		ErrorLog:  log.New(io.Discard, "", 0),
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })

	get := func(maxVersion uint16) (*http.Response, error) {
		tr := &http.Transport{
			// The certificate is self-signed: read it, do not trust it.
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10, MaxVersion: maxVersion},
			DisableKeepAlives: true,
		}
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get("https://" + ln.Addr().String() + "/")
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		return resp, err
	}
	resp, err := get(0)
	if err != nil {
		t.Fatal(err)
	}
	if resp.TLS == nil || resp.TLS.PeerCertificates[0].SerialNumber.Int64() != 1 {
		t.Fatalf("first connection: %+v", resp.TLS)
	}
	if _, err := get(tls.VersionTLS11); err == nil {
		t.Fatal("TLS 1.1 accepted")
	}

	c, k := selfSigned(t, 7)
	replace(t, f.cert, c, 0o644)
	replace(t, f.key, k, 0o600)
	f.now = f.now.Add(tlsCheckEvery)
	resp, err = get(0)
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.TLS.PeerCertificates[0].SerialNumber.Int64(); got != 7 {
		t.Fatalf("after renewal the server sent serial %d", got)
	}
}
