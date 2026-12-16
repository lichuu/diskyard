package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/pflag"
)

const (
	defaultServeListen = "127.0.0.1:8480"
	// serveSettingsFile is where the packaged diskyard-web.service reads
	// the DISKYARD_* settings from (EnvironmentFile=). Named in errors so
	// a bad value points at the file to fix.
	serveSettingsFile = "/etc/diskyard/diskyard.env"
	// tlsCopyCert and tlsCopyKey are the names `diskyard serve copy-tls`
	// gives the copies it makes in the service's runtime directory.
	tlsCopyCert = "tls-cert.pem"
	tlsCopyKey  = "tls-key.pem"
)

// serveSettings are the network settings of `diskyard serve`.
type serveSettings struct {
	ListenAddr     string
	TLSCert        string
	TLSKey         string
	SecureCookies  bool
	TrustedProxies []netip.Prefix
}

type serveFlagValues struct {
	ListenAddr        string
	TLSCert           string
	TLSKey            string
	SecureCookies     bool
	TrustedProxiesRaw string
}

// resolveServeSettings takes each setting from its flag when the flag was
// given, else from its DISKYARD_* environment variable (the packaged unit
// loads them from /etc/diskyard/diskyard.env), else the default. An empty
// variable counts as unset. Every error names the flag or variable to fix.
func resolveServeSettings(flags *pflag.FlagSet, fv serveFlagValues, lookupEnv func(string) (string, bool)) (serveSettings, error) {
	pick := func(flag, flagVal, env, def string) (string, string) {
		if flags != nil && flags.Changed(flag) {
			return strings.TrimSpace(flagVal), "--" + flag
		}
		if lookupEnv != nil {
			if v, ok := lookupEnv(env); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v), env + " in " + serveSettingsFile
			}
		}
		return def, "--" + flag
	}

	var s serveSettings
	listen, src := pick("listen", fv.ListenAddr, "DISKYARD_LISTEN", defaultServeListen)
	if err := validateListenAddr(listen); err != nil {
		return s, fmt.Errorf("%s: %w", src, err)
	}
	s.ListenAddr = listen

	cert, certSrc := pick("tls-cert", fv.TLSCert, "DISKYARD_TLS_CERT", "")
	key, keySrc := pick("tls-key", fv.TLSKey, "DISKYARD_TLS_KEY", "")
	switch {
	case cert != "" && key == "":
		return s, fmt.Errorf("%s is set but the TLS key is not: set --tls-key (DISKYARD_TLS_KEY) too, or neither to serve plain HTTP", certSrc)
	case key != "" && cert == "":
		return s, fmt.Errorf("%s is set but the TLS certificate is not: set --tls-cert (DISKYARD_TLS_CERT) too, or neither to serve plain HTTP", keySrc)
	}
	for _, p := range [][2]string{{cert, certSrc}, {key, keySrc}} {
		if p[0] != "" && (!filepath.IsAbs(p[0]) || filepath.Clean(p[0]) != p[0]) {
			return s, fmt.Errorf("%s: %q must be a clean absolute path", p[1], p[0])
		}
	}
	s.TLSCert, s.TLSKey = cert, key

	cookies, cookieSrc := pick("secure-cookies", strconv.FormatBool(fv.SecureCookies), "DISKYARD_SECURE_COOKIES", "true")
	secure, err := strconv.ParseBool(cookies)
	if err != nil {
		return s, fmt.Errorf("%s: %q is not true or false", cookieSrc, cookies)
	}
	// Serving HTTPS itself, the cookie is always HTTPS-only.
	s.SecureCookies = secure || cert != ""

	proxies, proxySrc := pick("trusted-proxies", fv.TrustedProxiesRaw, "DISKYARD_TRUSTED_PROXIES", "")
	if s.TrustedProxies, err = parseTrustedProxies(proxies); err != nil {
		return s, fmt.Errorf("%s: %w", proxySrc, err)
	}
	return s, nil
}

// validateListenAddr wants host:port with an explicit host, so Diskyard
// never listens on every interface unless asked to with 0.0.0.0 or [::].
func validateListenAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q is not host:port, such as %s", addr, defaultServeListen)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("listen address %q: the port must be a number from 1 to 65535", addr)
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("listen address %q has no host: use 127.0.0.1:%d for this machine only, an address of this machine such as 192.168.1.10:%d, or 0.0.0.0:%d for every interface", addr, port, port, port)
	}
	return nil
}

// tlsFiles returns the certificate and key files serve reads, after
// checking that they load as a pair. The packaged unit first runs
// `diskyard serve copy-tls` as root, which copies them into the service's
// runtime directory: the originals are often readable by root only
// (certbot's are). Those copies are preferred when they are there.
func tlsFiles(s serveSettings, runtimeDir string) (string, string, error) {
	if s.TLSCert == "" {
		return "", "", nil
	}
	cert, key := s.TLSCert, s.TLSKey
	if runtimeDir != "" {
		c, k := filepath.Join(runtimeDir, tlsCopyCert), filepath.Join(runtimeDir, tlsCopyKey)
		if fileExists(c) && fileExists(k) {
			cert, key = c, k
		}
	}
	if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return "", "", fmt.Errorf("can't read the TLS certificate %s or key %s as user %d: %w (diskyard-web.service copies them as root before it starts; run by hand, make them readable by this user)", s.TLSCert, s.TLSKey, os.Geteuid(), err)
		}
		return "", "", fmt.Errorf("TLS certificate %s and key %s: %w", s.TLSCert, s.TLSKey, err)
	}
	return cert, key, nil
}

// copyTLS copies the configured certificate and key into dir, owned by
// dir's owner (the service user) and readable by it only. Without TLS it
// removes copies left from before. The unit runs it as root, before serve.
func copyTLS(s serveSettings, dir string) error {
	cert, key := filepath.Join(dir, tlsCopyCert), filepath.Join(dir, tlsCopyKey)
	for _, p := range []string{cert, key} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if s.TLSCert == "" {
		return nil
	}
	certPEM, err := os.ReadFile(s.TLSCert)
	if err != nil {
		return fmt.Errorf("TLS certificate (DISKYARD_TLS_CERT): %w", err)
	}
	keyPEM, err := os.ReadFile(s.TLSKey)
	if err != nil {
		return fmt.Errorf("TLS key (DISKYARD_TLS_KEY): %w", err)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return fmt.Errorf("TLS certificate %s and key %s don't load as a pair: %w", s.TLSCert, s.TLSKey, err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	owner, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("can't read the owner of %s", dir)
	}
	for p, data := range map[string][]byte{cert: certPEM, key: keyPEM} {
		if err := writeOwned(p, data, int(owner.Uid), int(owner.Gid)); err != nil {
			return err
		}
	}
	return nil
}

// writeOwned creates p for uid and gid. The folder's owner can put things in
// it meanwhile, so a file or link already there is refused, not followed.
func writeOwned(p string, data []byte, uid, gid int) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chown(uid, gid)
	}
	return errors.Join(err, f.Close())
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
