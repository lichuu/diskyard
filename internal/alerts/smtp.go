package alerts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"os"
	"regexp"
	"strings"
	"time"

	"diskyard/internal/domain"
)

var ehloNameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252})$`)

// sendMail delivers one message over SMTP in the route's security mode:
// implicit TLS ("tls", port 465), STARTTLS ("starttls", required, never
// downgraded) or plain ("none"). Every recipient gets its own RCPT TO. The
// whole exchange, dial included, is bounded by ctx: the connection is closed
// as soon as ctx ends, so a server that accepts and never speaks cannot hold
// the sender.
func (e *Engine) sendMail(ctx context.Context, r domain.AlertRoute, password, subject, text string) error {
	addr := strings.TrimSpace(r.Endpoint)
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return errors.New("smtp endpoint must be host:port")
	}
	from, err := mailAddress(r.Config["from"])
	if err != nil {
		return fmt.Errorf("smtp from: %w", err)
	}
	to, err := domain.ParseMailRecipients(r.Config["to"])
	if err != nil {
		return fmt.Errorf("smtp to: %w", err)
	}
	mode := domain.SMTPSecurity(addr, r.Config)
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.sendTimeout())
		defer cancel()
	}
	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if e.smtpTLS != nil {
		tlsCfg = e.smtpTLS.Clone()
		tlsCfg.ServerName = host
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var conn net.Conn
	switch mode {
	case domain.SMTPTLS:
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	case domain.SMTPStartTLS, domain.SMTPNone:
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	default:
		return fmt.Errorf("unknown smtp security %q", mode)
	}
	if err != nil {
		return fmt.Errorf("connect to mail server %s: %w", addr, err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return smtpErr(ctx, "greeting", err)
	}
	defer c.Close()
	if err := c.Hello(ehloName()); err != nil {
		return smtpErr(ctx, "EHLO", err)
	}
	if mode == domain.SMTPStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("the mail server does not offer STARTTLS, so nothing was sent; use security TLS (port 465) or a server that supports STARTTLS")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return smtpErr(ctx, "STARTTLS", err)
		}
	}
	if user := strings.TrimSpace(r.Config["username"]); user != "" {
		if ok, _ := c.Extension("AUTH"); !ok {
			return errors.New("the mail server does not offer sign-in (AUTH); remove the user name or use another port")
		}
		// PlainAuth refuses to send the password unencrypted except to
		// this host.
		if err := c.Auth(smtp.PlainAuth("", user, password, host)); err != nil {
			return smtpErr(ctx, "sign-in", err)
		}
	}
	msg, err := buildMail(from, to, subject, text, time.Now())
	if err != nil {
		return err
	}
	if err := c.Mail(from); err != nil {
		return smtpErr(ctx, "MAIL FROM", err)
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return smtpErr(ctx, "RCPT TO "+rcpt, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return smtpErr(ctx, "DATA", err)
	}
	if _, err := w.Write(msg); err != nil {
		return smtpErr(ctx, "DATA", err)
	}
	if err := w.Close(); err != nil {
		return smtpErr(ctx, "DATA", err)
	}
	_ = c.Quit()
	return nil
}

func smtpErr(ctx context.Context, step string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("mail server did not answer %s in time: %w", step, ctx.Err())
	}
	return fmt.Errorf("mail server refused %s: %w", step, err)
}

func mailAddress(s string) (string, error) {
	addrs, err := domain.ParseMailRecipients(s)
	if err != nil {
		return "", err
	}
	if len(addrs) != 1 {
		return "", errors.New("exactly one address is required")
	}
	return addrs[0], nil
}

func ehloName() string {
	h, _ := os.Hostname()
	if ehloNameRe.MatchString(h) {
		return h
	}
	return "localhost"
}

// buildMail writes the headers and a quoted-printable UTF-8 body. Addresses
// were parsed and the subject cleaned, so nothing here can start a new
// header line.
func buildMail(from string, to []string, subject, text string, now time.Time) ([]byte, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	dom := from[strings.LastIndexByte(from, '@')+1:]
	var b bytes.Buffer
	for _, h := range [][2]string{
		{"Date", now.Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(id) + "@" + dom + ">"},
		{"From", from},
		{"To", strings.Join(to, ", ")},
		{"Subject", mime.QEncoding.Encode("utf-8", cleanText(subject, "diskyard alert"))},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
		{"Auto-Submitted", "auto-generated"},
	} {
		if strings.ContainsAny(h[1], "\r\n") {
			return nil, fmt.Errorf("the %s header contains a line break; nothing was sent", h[0])
		}
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	if _, err := qp.Write([]byte(strings.ReplaceAll(text, "\n", "\r\n") + "\r\n")); err != nil {
		return nil, err
	}
	if err := qp.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
