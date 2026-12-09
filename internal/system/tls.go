package system

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"
)

// tlsCheckEvery is how often, at most, a handshake looks at the certificate
// and key files for a renewal.
const tlsCheckEvery = 5 * time.Second

// CertFiles serves the certificate in tls_cert and tls_key and loads them
// again when either file changes, so a renewal by certbot or acme.sh needs
// no restart. A new pair that does not load leaves the old one serving and
// is logged once.
type CertFiles struct {
	CertPath, KeyPath string
	Log               *log.Logger
	// Now is replaceable so tests can move the clock.
	Now func() time.Time

	mu        sync.Mutex
	cert      *tls.Certificate
	seen      [2]os.FileInfo // the files as last looked at
	lastCheck time.Time
}

// LoadCertFiles loads the pair once; an error here stops serve, since there
// is no older pair to fall back on.
func LoadCertFiles(certPath, keyPath string, logger *log.Logger) (*CertFiles, error) {
	c := &CertFiles{CertPath: certPath, KeyPath: keyPath, Log: logger, Now: time.Now}
	seen, err := c.stat()
	if err != nil {
		return nil, err
	}
	cert, err := loadPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	c.cert, c.seen, c.lastCheck = cert, seen, c.Now()
	return c, nil
}

// TLSConfig is the server side: TLS 1.2 at least, the certificate from
// GetCertificate.
func (c *CertFiles) TLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: c.GetCertificate}
}

// GetCertificate returns the current pair, first loading a new one if the
// files changed since they were last looked at (at most every few seconds).
func (c *CertFiles) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.Now()
	if now.Sub(c.lastCheck) < tlsCheckEvery && !now.Before(c.lastCheck) {
		return c.cert, nil
	}
	c.lastCheck = now
	seen, err := c.stat()
	if err != nil {
		// A file missing for a moment during a renewal: keep serving, say
		// so once until the files change again.
		if c.seen[0] != nil {
			c.seen = [2]os.FileInfo{}
			c.Log.Printf("tls: %v; still serving the certificate loaded before", err)
		}
		return c.cert, nil
	}
	if c.seen[0] != nil && sameFile(seen[0], c.seen[0]) && sameFile(seen[1], c.seen[1]) {
		return c.cert, nil
	}
	c.seen = seen
	cert, err := loadPair(c.CertPath, c.KeyPath)
	if err != nil {
		c.Log.Printf("tls: the certificate files changed but do not load (%v); still serving the certificate loaded before", err)
		return c.cert, nil
	}
	c.cert = cert
	c.Log.Printf("tls: loaded the new certificate from %s, valid until %s", c.CertPath, cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
	return c.cert, nil
}

func (c *CertFiles) stat() ([2]os.FileInfo, error) {
	var out [2]os.FileInfo
	for i, p := range []string{c.CertPath, c.KeyPath} {
		fi, err := os.Stat(p)
		if err != nil {
			return out, err
		}
		out[i] = fi
	}
	return out, nil
}

// sameFile reports whether the file is unchanged: the same inode (a renewal
// that writes a new file and renames it, or moves a symbolic link, makes a
// new one), the same size and the same modification time.
func sameFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// loadPair reads the certificate and the key. The key must not be readable
// by group or others, as for the single sign-on client secret.
func loadPair(certPath, keyPath string) (*tls.Certificate, error) {
	key, err := readKeyFile(keyPath)
	if err != nil {
		return nil, err
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("tls_cert: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, key)
	if err != nil {
		return nil, fmt.Errorf("tls_cert %s and tls_key %s do not make a pair: %w", certPath, keyPath, err)
	}
	if cert.Leaf == nil {
		if cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
			return nil, fmt.Errorf("tls_cert %s: %w", certPath, err)
		}
	}
	return &cert, nil
}

func readKeyFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("tls_key: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("tls_key: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("tls_key %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("tls_key %s is readable by group or others (mode %04o); run chmod 600 on it", path, fi.Mode().Perm())
	}
	const max = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, fmt.Errorf("tls_key: %w", err)
	}
	if len(data) > max {
		return nil, fmt.Errorf("tls_key %s is larger than 1 MiB", path)
	}
	return data, nil
}
