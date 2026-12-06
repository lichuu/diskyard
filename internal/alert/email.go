package alert

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ehloRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252})$`)

// headerLine writes one header, refusing a value that holds a line break or
// another control character. Everything that reaches a header has already
// been checked or cleaned; this is the last guard against header injection.
func headerLine(b *bytes.Buffer, name, value string) error {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("the %s header would contain a line break or control character; nothing was sent", name)
		}
	}
	b.WriteString(name + ": " + value + "\r\n")
	return nil
}

// buildMail writes the whole message: headers, then the body as
// quoted-printable UTF-8 text.
func buildMail(e *Email, msg message, now time.Time) ([]byte, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	domain := e.From[strings.LastIndexByte(e.From, '@')+1:]
	var b bytes.Buffer
	for _, h := range [][2]string{
		{"Date", now.Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(id) + "@" + domain + ">"},
		{"From", e.From},
		{"To", strings.Join(e.To, ", ")},
		// Encoded only when it is not plain ASCII (RFC 2047).
		{"Subject", mime.QEncoding.Encode("utf-8", msg.Subject)},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
		{"Auto-Submitted", "auto-generated"},
	} {
		if err := headerLine(&b, h[0], h[1]); err != nil {
			return nil, err
		}
	}
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	body := strings.ReplaceAll(msg.Body, "\n", "\r\n")
	if _, err := qp.Write([]byte(body)); err != nil {
		return nil, err
	}
	if err := qp.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (n *Notifier) ehloName() string {
	if ehloRe.MatchString(n.host) {
		return n.host
	}
	return "localhost"
}

func (n *Notifier) sendEmail(ctx context.Context, e *Email, events []Event) error {
	var password string
	if e.Username != "" {
		var err error
		if password, err = readSecret("password_file", e.PasswordFile); err != nil {
			return err
		}
	}
	data, err := buildMail(e, compose(n.host, events), n.now())
	if err != nil {
		return err
	}
	err = n.retry(ctx, func(ctx context.Context) error { return n.smtpOnce(ctx, e, password, data) })
	if err != nil && password != "" {
		err = errors.New(strings.ReplaceAll(err.Error(), password, "[redacted]"))
	}
	return err
}

// smtpError classifies a failure: SMTP 4xx replies and network failures are
// worth another attempt, anything else is not.
func smtpError(step string, err error) error {
	var tp *textproto.Error
	if errors.As(err, &tp) {
		e := fmt.Errorf("the mail server refused %s: %d %s", step, tp.Code, clean(tp.Msg))
		if tp.Code >= 400 && tp.Code < 500 {
			return &transient{e}
		}
		return e
	}
	var cv *tls.CertificateVerificationError
	if errors.As(err, &cv) {
		return fmt.Errorf("the mail server's certificate could not be verified: %v", cv.Err)
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return &transient{fmt.Errorf("talking to the mail server failed at %s: %v", step, err)}
	}
	return fmt.Errorf("talking to the mail server failed at %s: %v", step, err)
}

// smtpOnce makes one delivery attempt within n.timeout.
func (n *Notifier) smtpOnce(ctx context.Context, e *Email, password string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()
	addr := net.JoinHostPort(e.Host, strconv.Itoa(e.port()))
	tlsCfg := &tls.Config{ServerName: e.Host, RootCAs: n.rootCAs, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{}
	var conn net.Conn
	var err error
	if e.mode() == TLSImplicit {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return smtpError("connecting", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl) // a failure here shows up as a later I/O error
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	c, err := smtp.NewClient(conn, e.Host)
	if err != nil {
		_ = conn.Close() // the greeting error is the one worth reporting
		return smtpError("the greeting", err)
	}
	defer func() { _ = c.Close() }() // after Quit this only frees the socket
	if err := c.Hello(n.ehloName()); err != nil {
		return smtpError("EHLO", err)
	}
	if e.mode() == TLSStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New(`the mail server does not offer STARTTLS, so nothing was sent: diskyard does not send a password or a message unencrypted. Use a server that offers STARTTLS, or tls "tls" on port 465`)
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return smtpError("STARTTLS", err)
		}
	}
	if e.Username != "" {
		ok, mechs := c.Extension("AUTH")
		if !ok || !slicesContainsFold(strings.Fields(mechs), "PLAIN") {
			return errors.New("the mail server does not offer AUTH PLAIN, the only sign-in diskyard uses; nothing was sent")
		}
		// PlainAuth itself also refuses to run without TLS.
		if err := c.Auth(smtp.PlainAuth("", e.Username, password, e.Host)); err != nil {
			return smtpError("the sign-in", err)
		}
	}
	if err := c.Mail(e.From); err != nil {
		return smtpError("the sender", err)
	}
	for _, to := range e.To {
		if err := c.Rcpt(to); err != nil {
			return smtpError("the recipient "+to, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return smtpError("DATA", err)
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Close() // the write error is the one worth reporting
		return smtpError("the message", err)
	}
	if err := w.Close(); err != nil {
		return smtpError("the message", err)
	}
	// The message was accepted at the end of DATA; a failed QUIT does not
	// unsend it, and a retry would send it twice.
	_ = c.Quit()
	return nil
}

func slicesContainsFold(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}
