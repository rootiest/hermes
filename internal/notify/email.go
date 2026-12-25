// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// EmailAdapter sends a message as an email through an SMTP submission server. The endpoint is smtps://host:port (TLS from the first byte, port 465) or
// smtp://host:port (STARTTLS, which is required: mail and the password are never sent in the clear). The secret is the SMTP password of User.
type EmailAdapter struct {
	User string   // the SMTP login; "" sends without one
	From string   // "Name <address>": the From header and the envelope sender
	To   []string // the recipients
	Self string   // this host, the name it greets the server with
	// TLS is the base TLS configuration (tests give their own roots); nil uses the system's. The server name is always the endpoint's host.
	TLS *tls.Config
	Now func() time.Time
}

// Send delivers m to every recipient in one SMTP transaction: either every recipient is accepted, or the message is not sent.
func (a *EmailAdapter) Send(ctx context.Context, endpoint, secret string, m Message) error {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "smtps" && u.Scheme != "smtp") || u.Hostname() == "" || u.Port() == "" {
		return errors.New("email: the endpoint must be smtps://host:port or smtp://host:port")
	}
	from, err := mail.ParseAddress(a.From)
	if err != nil {
		return fmt.Errorf("email: the sender %q is not an address", a.From)
	}
	var to []*mail.Address
	for _, r := range a.To {
		addr, err := mail.ParseAddress(r)
		if err != nil {
			return fmt.Errorf("email: the recipient %q is not an address", r)
		}
		to = append(to, addr)
	}
	if len(to) == 0 {
		return errors.New("email: no recipients")
	}
	raw, err := a.compose(m, from, to)
	if err != nil {
		return fmt.Errorf("email: %w", err)
	}
	where := u.Host
	if err := a.transact(ctx, u, secret, from.Address, to, raw); err != nil {
		return fmt.Errorf("email %s: %w", where, err)
	}
	return nil
}

// transact runs one SMTP session: connect, secure, log in, hand over the message, quit.
func (a *EmailAdapter) transact(ctx context.Context, u *url.URL, secret, from string, to []*mail.Address, raw []byte) error {
	host := u.Hostname()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(attemptTimeout)
	}
	d := net.Dialer{Deadline: deadline}
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) }) // a cancelled send stops at once, not at the deadline
	defer stop()
	cfg := a.tlsConfig(host)
	if u.Scheme == "smtps" {
		tc := tls.Client(conn, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("TLS: %w", err)
		}
		conn = tc
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()
	helo := a.Self
	if helo == "" {
		helo = "localhost"
	}
	if err := c.Hello(helo); err != nil {
		return err
	}
	if u.Scheme == "smtp" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("the server does not offer STARTTLS, and mail is never sent in the clear")
		}
		if err := c.StartTLS(cfg); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if a.User != "" {
		if err := c.Auth(smtp.PlainAuth("", a.User, secret, host)); err != nil {
			return fmt.Errorf("login as %s: %w", a.User, err)
		}
	}
	if err := c.Mail(from); err != nil {
		return fmt.Errorf("sender %s: %w", from, err)
	}
	for _, r := range to {
		if err := c.Rcpt(r.Address); err != nil {
			return fmt.Errorf("recipient %s: %w", r.Address, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = c.Quit() // the message was taken at the end of DATA; a failed QUIT changes nothing
	return nil
}

func (a *EmailAdapter) tlsConfig(host string) *tls.Config {
	cfg := &tls.Config{}
	if a.TLS != nil {
		cfg = a.TLS.Clone()
	}
	cfg.ServerName = host
	if cfg.MinVersion < tls.VersionTLS12 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

// emailSubjectTags marks the subject of the messages that need a person, so an inbox shows them before it is opened. A message with a link is a question, whose title
// asks it: nothing is wrong, so it is not tagged a warning.
var emailSubjectTags = map[string]string{manifest.SeverityWarn: "[warn] ", manifest.SeverityCritical: "[CRITICAL] "}

// compose builds the message: the text in UTF-8 and the same as HTML (emailHTML), with the title as the subject and a footer naming the source and the severity. The
// message's link follows the text, and an action is a link to its confirmation page (email has no buttons, and a link never acts on GET).
func (a *EmailAdapter) compose(m Message, from *mail.Address, to []*mail.Address) ([]byte, error) {
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	m.Body = bodyWithoutLink(m) // the link is shown below, once
	title := oneLine(m.Title)
	if title == "" {
		title = oneLine(firstLine(m.Body))
	}
	if title == "" {
		title = "Hermes notification"
	}
	subject := title
	if m.Link == "" || m.Severity != manifest.SeverityWarn {
		subject = emailSubjectTags[m.Severity] + title
	}
	recipients := make([]string, len(to))
	for i, r := range to {
		recipients[i] = r.String()
	}
	id, err := messageID(from.Address)
	if err != nil {
		return nil, err
	}
	var h bytes.Buffer
	header := func(k, v string) { h.WriteString(k + ": " + v + "\r\n") }
	header("From", from.String())
	header("To", strings.Join(recipients, ", "))
	header("Subject", mime.QEncoding.Encode("utf-8", subject))
	header("Date", now().Format(time.RFC1123Z))
	header("Message-ID", id)
	header("MIME-Version", "1.0")
	parts := multipart.NewWriter(&h)
	header("Content-Type", `multipart/alternative; boundary="`+parts.Boundary()+`"`)
	header("Auto-Submitted", "auto-generated") // RFC 3834: vacation responders and the like do not answer it
	if m.Severity != "" {
		header("X-Hermes-Severity", oneLine(m.Severity))
	}
	if m.Source != "" {
		header("X-Hermes-Source", mime.QEncoding.Encode("utf-8", oneLine(m.Source)))
	}
	if m.Severity == manifest.SeverityCritical {
		header("Importance", "high")
		header("X-Priority", "1")
	}
	h.WriteString("\r\n")

	text := m.Body
	if text == "" {
		text = m.Title
	}
	var links []string
	if m.Link != "" {
		links = append(links, linkLabel(m)+": "+m.Link)
	}
	for _, r := range m.Rendered {
		links = append(links, oneLine(r.Label)+": "+r.Confirm)
	}
	if len(links) > 0 {
		text = strings.TrimRight(text, "\n") + "\n\n" + strings.Join(links, "\n")
	}
	text = strings.TrimRight(text, "\n") + "\n\n-- \n" + footer(m) + "\n"
	for _, p := range []struct{ kind, text string }{{"text/plain", text}, {"text/html", emailHTML(m, title)}} { // the last part is the preferred one
		w, err := parts.CreatePart(textproto.MIMEHeader{"Content-Type": {p.kind + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}})
		if err != nil {
			return nil, err
		}
		qp := quotedprintable.NewWriter(w)
		if _, err := qp.Write([]byte(strings.ReplaceAll(p.text, "\r\n", "\n"))); err != nil {
			return nil, err
		}
		if err := qp.Close(); err != nil {
			return nil, err
		}
	}
	if err := parts.Close(); err != nil {
		return nil, err
	}
	return h.Bytes(), nil
}

// oneLine folds s into one line of single spaces, so text from a caller can never start a header of its own.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// messageID is a fresh Message-ID in the sender's domain.
func messageID(sender string) (string, error) {
	_, domain, ok := strings.Cut(sender, "@")
	if !ok || domain == "" {
		domain = "hermes.invalid"
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "<" + hex.EncodeToString(b) + ".hermes@" + domain + ">", nil
}
