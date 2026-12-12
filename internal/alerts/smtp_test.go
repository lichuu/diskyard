package alerts

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"diskyard/internal/domain"
)

// testCert returns a self-signed server certificate for 127.0.0.1.
func testCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// fakeSMTP is a minimal SMTP server: plain, STARTTLS or implicit TLS, with
// optional AUTH PLAIN. It records what clients send.
type fakeSMTP struct {
	addr     string
	mode     string // none | starttls | tls
	user     string
	pass     string
	cert     tls.Certificate
	mu       sync.Mutex
	rcpts    []string
	from     string
	data     string
	authed   bool
	tlsSeen  bool
	received chan struct{}
}

func newFakeSMTP(t *testing.T, mode, user, pass string) *fakeSMTP {
	t.Helper()
	cert := testCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{addr: ln.Addr().String(), mode: mode, user: user, pass: pass, cert: cert, received: make(chan struct{}, 10)}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	if f.mode == "tls" {
		tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{f.cert}})
		if err := tc.Handshake(); err != nil {
			return
		}
		c = tc
		f.mu.Lock()
		f.tlsSeen = true
		f.mu.Unlock()
	}
	r := bufio.NewReader(c)
	w := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
	w("220 fake ESMTP")
	secure := f.mode == "tls"
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		cmd := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			w("250-fake")
			if f.mode == "starttls" && !secure {
				w("250-STARTTLS")
			}
			if f.user != "" {
				w("250-AUTH PLAIN")
			}
			w("250 8BITMIME")
		case cmd == "STARTTLS":
			w("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{f.cert}})
			if err := tc.Handshake(); err != nil {
				return
			}
			c, r, secure = tc, bufio.NewReader(tc), true
			f.mu.Lock()
			f.tlsSeen = true
			f.mu.Unlock()
		case strings.HasPrefix(cmd, "AUTH PLAIN"):
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line[len("AUTH PLAIN"):]))
			parts := strings.Split(string(raw), "\x00")
			if len(parts) == 3 && parts[1] == f.user && parts[2] == f.pass {
				f.mu.Lock()
				f.authed = true
				f.mu.Unlock()
				w("235 ok")
			} else {
				w("535 bad credentials")
			}
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			if f.user != "" && !f.authed {
				w("530 auth required")
				continue
			}
			f.mu.Lock()
			f.from = line[len("MAIL FROM:"):]
			f.mu.Unlock()
			w("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			addr := line[len("RCPT TO:"):]
			if strings.Contains(addr, ",") {
				w("501 bad address")
				continue
			}
			f.mu.Lock()
			f.rcpts = append(f.rcpts, addr)
			f.mu.Unlock()
			w("250 ok")
		case cmd == "DATA":
			w("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			w("250 queued")
			f.received <- struct{}{}
		case cmd == "QUIT":
			w("221 bye")
			return
		default:
			w("250 ok")
		}
	}
}

func TestSMTPModesRecipientsAndAuth(t *testing.T) {
	for _, tc := range []struct {
		name, mode, port string
		user, pass       string
	}{
		{"plain", "none", "", "", ""},
		{"plain-auth-localhost", "none", "", "nas", "pw"},
		{"starttls-auth", "starttls", "", "nas", "pw"},
		{"implicit-tls-auth", "tls", "", "nas", "pw"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSMTP(t, tc.mode, tc.user, tc.pass)
			// Each fake gets its own certificate; trust that one.
			pool := x509.NewCertPool()
			leaf, _ := x509.ParseCertificate(srv.cert.Certificate[0])
			pool.AddCert(leaf)
			e := &Engine{smtpTLS: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
			cfg := map[string]string{"from": "nas@example.com", "to": "a@example.com, b@example.com;c@example.com", "tls": tc.mode}
			if tc.user != "" {
				cfg["username"] = tc.user
			}
			r := domain.AlertRoute{Name: "mail", Kind: "smtp", Endpoint: srv.addr, Config: cfg}
			if err := r.Validate(); err != nil {
				t.Fatal(err)
			}
			if err := e.deliver(t.Context(), r, tc.pass, notification{Kind: eventRaised, Level: "critical", Text: "Disk sda — failing"}); err != nil {
				t.Fatalf("send: %v", err)
			}
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if strings.Join(srv.rcpts, " ") != "<a@example.com> <b@example.com> <c@example.com>" {
				t.Fatalf("each recipient must get its own RCPT TO, got %q", srv.rcpts)
			}
			if (tc.mode != "none") != srv.tlsSeen {
				t.Fatalf("mode %s: tls=%v", tc.mode, srv.tlsSeen)
			}
			for _, h := range []string{"Date: ", "Message-ID: <", "Content-Type: text/plain; charset=utf-8", "Subject: ", "To: a@example.com, b@example.com, c@example.com"} {
				if !strings.Contains(srv.data, h) {
					t.Fatalf("message lacks %q:\n%s", h, srv.data)
				}
			}
			if !strings.Contains(srv.data, "=E2=80=94") {
				t.Fatalf("non-ASCII body must be quoted-printable:\n%s", srv.data)
			}
		})
	}
}

// Port 465 means implicit TLS even without a tls setting, as V1 did.
func TestSMTPSecurityDefaults(t *testing.T) {
	if got := domain.SMTPSecurity("mail.example.com:465", nil); got != domain.SMTPTLS {
		t.Fatalf("465: %s", got)
	}
	if got := domain.SMTPSecurity("mail.example.com:587", nil); got != domain.SMTPStartTLS {
		t.Fatalf("587: %s", got)
	}
	if got := domain.SMTPSecurity("mail.example.com:465", map[string]string{"tls": "none"}); got != domain.SMTPNone {
		t.Fatalf("explicit setting must win: %s", got)
	}
}

// STARTTLS is required when asked for: a server that does not offer it
// gets nothing, and never the password in the clear.
func TestSMTPStartTLSRequired(t *testing.T) {
	srv := newFakeSMTP(t, "none", "nas", "pw")
	e := &Engine{}
	r := domain.AlertRoute{Kind: "smtp", Endpoint: srv.addr, Config: map[string]string{"from": "nas@example.com", "to": "a@example.com", "tls": "starttls", "username": "nas"}}
	err := e.deliver(t.Context(), r, "pw", notification{Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("want STARTTLS refusal, got %v", err)
	}
	if srv.authed {
		t.Fatal("password sent without TLS")
	}
}

// A server that accepts and never speaks (an implicit-TLS port spoken to in
// plain text, a firewall black hole) must fail within the send timeout.
func TestSMTPBlackHoleTimesOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	e := &Engine{SendTimeout: 300 * time.Millisecond}
	r := domain.AlertRoute{Kind: "smtp", Endpoint: ln.Addr().String(), Config: map[string]string{"from": "nas@example.com", "to": "a@example.com", "tls": "none"}}
	start := time.Now()
	err = e.SendTest(t.Context(), r)
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("black hole held the sender for %s", d)
	}
}

func TestParseMailRecipients(t *testing.T) {
	got, err := domain.ParseMailRecipients("a@example.com, B@example.com ;a@example.com\nc@example.com")
	if err != nil || strings.Join(got, "|") != "a@example.com|B@example.com|c@example.com" {
		t.Fatalf("got %v %v", got, err)
	}
	for _, bad := range []string{"", "not-an-address", "a@example.com, Bob <b@example.com>", "a@example.com\r\nBcc: x@example.com"} {
		if _, err := domain.ParseMailRecipients(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
