package alert

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type smtpOptions struct {
	starttls  bool // offer STARTTLS
	implicit  bool // TLS from the first byte
	authPlain bool // offer AUTH PLAIN (only once TLS is up, as real servers do)
	tempFail  int  // answer MAIL with 451 in this many sessions
	rejectTo  bool // answer RCPT with 550
}

type smtpSession struct {
	ehlo     string
	tls      bool
	authUser string
	authPass string
	from     string
	rcpt     []string
	data     string
	commands []string
}

type fakeSMTP struct {
	opt  smtpOptions
	port int
	cert tls.Certificate
	pool *x509.CertPool

	mu   sync.Mutex
	list []*smtpSession
}

func (f *fakeSMTP) sessions() []smtpSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []smtpSession
	for _, s := range f.list {
		out = append(out, *s)
	}
	return out
}

// testCert makes a self-signed certificate for 127.0.0.1.
func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake smtp"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(c)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func startSMTP(t *testing.T, opt smtpOptions) *fakeSMTP {
	t.Helper()
	f := &fakeSMTP{opt: opt}
	f.cert, f.pool = testCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f.port = ln.Addr().(*net.TCPAddr).Port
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

func (f *fakeSMTP) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	s := &smtpSession{}
	f.mu.Lock()
	f.list = append(f.list, s)
	n := len(f.list)
	f.mu.Unlock()
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{f.cert}}
	if f.opt.implicit {
		conn = tls.Server(conn, tlsCfg)
		s.tls = true
	}
	r := bufio.NewReader(conn)
	say := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
	say("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		s.commands = append(s.commands, line)
		f.mu.Unlock()
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			s.ehlo = arg
			lines := []string{"fake"}
			if f.opt.starttls && !s.tls {
				lines = append(lines, "STARTTLS")
			}
			if f.opt.authPlain && s.tls {
				lines = append(lines, "AUTH LOGIN PLAIN")
			}
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				say("250" + sep + l)
			}
		case "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(conn, tlsCfg)
			if err := tc.Handshake(); err != nil {
				return
			}
			conn, r, s.tls = tc, bufio.NewReader(tc), true
		case "AUTH":
			mech, b64, _ := strings.Cut(arg, " ")
			raw, err := base64.StdEncoding.DecodeString(b64)
			parts := strings.Split(string(raw), "\x00")
			if mech != "PLAIN" || err != nil || len(parts) != 3 {
				say("535 bad")
				continue
			}
			f.mu.Lock()
			s.authUser, s.authPass = parts[1], parts[2]
			f.mu.Unlock()
			say("235 ok")
		case "MAIL":
			if n <= f.opt.tempFail {
				say("451 try again later")
				continue
			}
			s.from = arg
			say("250 ok")
		case "RCPT":
			if f.opt.rejectTo {
				say("550 no such user")
				continue
			}
			s.rcpt = append(s.rcpt, arg)
			say("250 ok")
		case "DATA":
			say("354 go on")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			f.mu.Lock()
			s.data = b.String()
			f.mu.Unlock()
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		case "RSET", "NOOP":
			say("250 ok")
		default:
			say("502 unknown")
		}
	}
}

func emailConfig(f *fakeSMTP, mode string) Config {
	return Config{Email: &Email{
		Host: "127.0.0.1", Port: f.port, From: "nas@example.com",
		To: []string{"me@example.com", "you@example.com"}, TLS: mode,
	}}
}

func withAuth(t *testing.T, cfg Config) Config {
	t.Helper()
	e := *cfg.Email
	e.Username = "nas@example.com"
	e.PasswordFile = writeFile(t, "smtp.pass", "s3cret-pass\n", 0o600)
	cfg.Email = &e
	return cfg
}

func emailNotifier(f *fakeSMTP, cfg Config) *Notifier {
	n := testNotifier(cfg)
	n.rootCAs = f.pool
	return n
}

func parseMail(t *testing.T, data string) (*mail.Message, string) {
	t.Helper()
	m, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("not a valid message: %v\n%s", err, data)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(m.Body))
	if err != nil {
		t.Fatal(err)
	}
	return m, string(body)
}

func TestEmailStartTLS(t *testing.T) {
	f := startSMTP(t, smtpOptions{starttls: true, authPlain: true})
	cfg := emailConfig(f, "starttls")
	cfg = withAuth(t, cfg)
	res := emailNotifier(f, cfg).Send(context.Background(), []Event{evRaised, evResolved})
	if len(res) != 1 || !res[0].OK || res[0].Destination != "email" {
		t.Fatalf("%+v", res)
	}
	ss := f.sessions()
	if len(ss) != 1 {
		t.Fatalf("%d sessions", len(ss))
	}
	s := ss[0]
	if !s.tls || s.authUser != "nas@example.com" || s.authPass != "s3cret-pass" || s.ehlo != "nas" {
		t.Fatalf("session %+v", s)
	}
	if s.from != "FROM:<nas@example.com>" || strings.Join(s.rcpt, ",") != "TO:<me@example.com>,TO:<you@example.com>" {
		t.Fatalf("envelope %q %q", s.from, s.rcpt)
	}
	// The password went only after STARTTLS.
	sawTLS := false
	for _, c := range s.commands {
		if c == "STARTTLS" {
			sawTLS = true
		}
		if strings.HasPrefix(c, "AUTH") && !sawTLS {
			t.Fatal("AUTH before STARTTLS")
		}
	}

	m, body := parseMail(t, s.data)
	h := m.Header
	if h.Get("From") != "nas@example.com" || h.Get("To") != "me@example.com, you@example.com" ||
		h.Get("Subject") != "diskyard on nas: 1 new problem, 1 problem resolved" ||
		h.Get("MIME-Version") != "1.0" || h.Get("Content-Type") != "text/plain; charset=utf-8" ||
		h.Get("Content-Transfer-Encoding") != "quoted-printable" {
		t.Fatalf("headers %v", h)
	}
	if d, err := h.Date(); err != nil || !d.Equal(t0) {
		t.Fatalf("date %v %v", d, err)
	}
	if !regexp.MustCompile(`^<[0-9a-f]{32}@example\.com>$`).MatchString(h.Get("Message-ID")) {
		t.Fatalf("message id %q", h.Get("Message-ID"))
	}
	want := "New:\r\n- Disk WD-ABC123 is failing.\r\n\r\nResolved:\r\n- The Samba service is stopped.\r\n"
	if body != want {
		t.Fatalf("body %q", body)
	}
}

func TestEmailRefusesWithoutStartTLS(t *testing.T) {
	f := startSMTP(t, smtpOptions{starttls: false, authPlain: true})
	cfg := emailConfig(f, "starttls")
	cfg = withAuth(t, cfg)
	res := emailNotifier(f, cfg).Send(context.Background(), []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "doesn't offer STARTTLS, so nothing was sent") {
		t.Fatalf("%+v", res)
	}
	ss := f.sessions()
	if len(ss) != 1 {
		t.Fatalf("%d sessions: a refusal must not be retried", len(ss))
	}
	for _, c := range ss[0].commands {
		if strings.HasPrefix(c, "AUTH") || strings.HasPrefix(c, "MAIL") || strings.HasPrefix(c, "DATA") {
			t.Fatalf("sent %q to a server without STARTTLS", c)
		}
	}
	if strings.Contains(res.Error, "s3cret") {
		t.Fatal(res.Error)
	}
}

func TestEmailImplicitTLS(t *testing.T) {
	f := startSMTP(t, smtpOptions{implicit: true, authPlain: true})
	cfg := emailConfig(f, "tls")
	cfg = withAuth(t, cfg)
	if res := emailNotifier(f, cfg).Send(context.Background(), []Event{evRaised})[0]; !res.OK {
		t.Fatal(res.Error)
	}
	s := f.sessions()[0]
	if !s.tls || s.authPass != "s3cret-pass" || s.data == "" {
		t.Fatalf("%+v", s)
	}

	// The system roots do not know the test certificate.
	n := emailNotifier(f, cfg)
	n.rootCAs = nil
	if res := n.Send(context.Background(), []Event{evRaised})[0]; res.OK || !strings.Contains(res.Error, "couldn't verify the mail server's certificate") {
		t.Fatalf("%+v", res)
	}
}

func TestEmailNoAuthPlain(t *testing.T) {
	f := startSMTP(t, smtpOptions{starttls: true, authPlain: false})
	cfg := emailConfig(f, "starttls")
	cfg = withAuth(t, cfg)
	res := emailNotifier(f, cfg).Send(context.Background(), []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "AUTH PLAIN") || f.sessions()[0].from != "" {
		t.Fatalf("%+v", res)
	}
}

func TestEmailNoneToLoopback(t *testing.T) {
	f := startSMTP(t, smtpOptions{})
	cfg := emailConfig(f, "none")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if res := emailNotifier(f, cfg).Send(context.Background(), []Event{evRaised})[0]; !res.OK {
		t.Fatal(res.Error)
	}
	if s := f.sessions()[0]; s.tls || s.authUser != "" || s.data == "" {
		t.Fatalf("%+v", s)
	}
}

func TestEmailHeaderInjection(t *testing.T) {
	f := startSMTP(t, smtpOptions{starttls: true})
	cfg := emailConfig(f, "starttls")
	evil := Event{Kind: Raised, Key: "disk:sda:failing", At: t0,
		Text: "Disk sda is failing.\r\nBcc: evil@example.com\r\nSubject: hi\r\n\r\nbody"}
	if res := emailNotifier(f, cfg).Send(context.Background(), []Event{evil})[0]; !res.OK {
		t.Fatal(res.Error)
	}
	m, body := parseMail(t, f.sessions()[0].data)
	if m.Header.Get("Bcc") != "" || len(m.Header["Subject"]) != 1 || m.Header.Get("Subject") != "diskyard on nas: 1 new problem" {
		t.Fatalf("header injected: %v", m.Header)
	}
	if body != "New:\r\n- Disk sda is failing. Bcc: evil@example.com Subject: hi body\r\n" {
		t.Fatalf("body %q", body)
	}
	if rc := f.sessions()[0].rcpt; len(rc) != 2 {
		t.Fatalf("recipients %v", rc)
	}

	// The last guard: a header value with a line break is refused, and
	// nothing is sent.
	var b bytes.Buffer
	if err := headerLine(&b, "Subject", "a\r\nBcc: evil@example.com"); err == nil || b.Len() != 0 {
		t.Fatalf("headerLine accepted a line break: %v", err)
	}
	bad := *cfg.Email
	bad.To = []string{"me@example.com\r\nBcc: evil@example.com"}
	before := len(f.sessions())
	res := emailNotifier(f, Config{Email: &bad}).Send(context.Background(), []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "line break") || len(f.sessions()) != before {
		t.Fatalf("%+v, %d sessions", res, len(f.sessions()))
	}
}

func TestEmailNonASCIISubject(t *testing.T) {
	f := startSMTP(t, smtpOptions{starttls: true})
	cfg := emailConfig(f, "starttls")
	n := emailNotifier(f, cfg)
	n.host = "nås-01"
	if res := n.Send(context.Background(), []Event{{Kind: Raised, Key: "k", Text: "Disk Ü is failing.", At: t0}})[0]; !res.OK {
		t.Fatal(res.Error)
	}
	s := f.sessions()[0]
	if s.ehlo != "localhost" {
		t.Fatalf("EHLO %q", s.ehlo)
	}
	m, body := parseMail(t, s.data)
	raw := m.Header.Get("Subject")
	if !strings.HasPrefix(raw, "=?utf-8?q?") {
		t.Fatalf("subject not encoded: %q", raw)
	}
	dec, err := new(mime.WordDecoder).DecodeHeader(raw)
	if err != nil || dec != "diskyard on nås-01: 1 new problem" {
		t.Fatalf("decoded %q %v", dec, err)
	}
	if body != "New:\r\n- Disk Ü is failing.\r\n" {
		t.Fatalf("body %q", body)
	}
	for _, l := range strings.Split(s.data, "\r\n") {
		for _, c := range []byte(l) {
			if c >= 0x80 {
				t.Fatalf("raw 8-bit byte in the message: %q", l)
			}
		}
	}
}

func TestEmailRetries(t *testing.T) {
	f := startSMTP(t, smtpOptions{starttls: true, tempFail: 1})
	cfg := emailConfig(f, "starttls")
	if res := emailNotifier(f, cfg).Send(context.Background(), []Event{evRaised})[0]; !res.OK {
		t.Fatal(res.Error)
	}
	if ss := f.sessions(); len(ss) != 2 || ss[1].data == "" {
		t.Fatalf("%d sessions", len(ss))
	}

	f = startSMTP(t, smtpOptions{starttls: true, rejectTo: true})
	cfg = emailConfig(f, "starttls")
	res := emailNotifier(f, cfg).Send(context.Background(), []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "refused the recipient me@example.com: 550 no such user") || len(f.sessions()) != 1 {
		t.Fatalf("%+v, %d sessions", res, len(f.sessions()))
	}

	// Nothing listening: a network error, retried, then reported.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	res = testNotifier(Config{Email: &Email{Host: "127.0.0.1", Port: port, From: "nas@example.com", To: []string{"me@example.com"}, TLS: "none"}}).
		Send(context.Background(), []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "tried 3 times") {
		t.Fatalf("%+v", res)
	}
}

func TestEmailPasswordFilePermissions(t *testing.T) {
	f := startSMTP(t, smtpOptions{starttls: true, authPlain: true})
	cfg := emailConfig(f, "starttls")
	cfg = withAuth(t, cfg)
	e := *cfg.Email
	e.PasswordFile = writeFile(t, "loose.pass", "s3cret-pass", 0o644)
	res := emailNotifier(f, Config{Email: &e}).Send(context.Background(), []Event{evRaised})[0]
	if res.OK || !strings.Contains(res.Error, "readable by group or others") || len(f.sessions()) != 0 {
		t.Fatalf("%+v", res)
	}
}
