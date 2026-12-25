// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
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
	"mime/multipart"
	"net"
	"net/mail"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// smtpServer is a fake submission server: implicit TLS (smtps) or plain with STARTTLS (smtp), AUTH PLAIN, and one recorded message per session.
type smtpServer struct {
	t        *testing.T
	ln       net.Listener
	cert     tls.Certificate
	implicit bool // smtps: TLS from the first byte
	startTLS bool // smtp: offer STARTTLS
	user     string
	pass     string

	mu      sync.Mutex
	authed  []string // "user:pass" of each login attempt
	clear   []string // commands seen before TLS
	from    string
	rcpts   []string
	data    string
	clients int
}

func newTestCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true}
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

func startSMTP(t *testing.T, implicit, startTLS bool) (*smtpServer, *tls.Config) {
	t.Helper()
	cert, pool := newTestCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &smtpServer{t: t, ln: ln, cert: cert, implicit: implicit, startTLS: startTLS, user: "noreply@example.org", pass: "app-password-1"}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s, &tls.Config{RootCAs: pool}
}

func (s *smtpServer) endpoint() string {
	scheme := "smtp"
	if s.implicit {
		scheme = "smtps"
	}
	return scheme + "://" + s.ln.Addr().String()
}

func (s *smtpServer) serve(c net.Conn) {
	defer c.Close()
	s.mu.Lock()
	s.clients++
	s.mu.Unlock()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	secure := false
	if s.implicit {
		c = tls.Server(c, &tls.Config{Certificates: []tls.Certificate{s.cert}})
		secure = true
	}
	tp := textproto.NewConn(c)
	_ = tp.PrintfLine("220 fake ESMTP")
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		if !secure {
			s.mu.Lock()
			s.clear = append(s.clear, line)
			s.mu.Unlock()
		}
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			lines := []string{"fake", "AUTH PLAIN"}
			if s.startTLS && !secure {
				lines = append(lines, "STARTTLS")
			}
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				_ = tp.PrintfLine("250%s%s", sep, l)
			}
		case "STARTTLS":
			_ = tp.PrintfLine("220 go ahead")
			c = tls.Server(c, &tls.Config{Certificates: []tls.Certificate{s.cert}})
			tp = textproto.NewConn(c)
			secure = true
		case "AUTH":
			_, b64, _ := strings.Cut(arg, " ")
			raw, _ := base64.StdEncoding.DecodeString(b64)
			parts := strings.Split(string(raw), "\x00")
			if len(parts) != 3 {
				_ = tp.PrintfLine("501 bad")
				continue
			}
			s.mu.Lock()
			s.authed = append(s.authed, parts[1]+":"+parts[2])
			s.mu.Unlock()
			if parts[1] == s.user && parts[2] == s.pass {
				_ = tp.PrintfLine("235 ok")
			} else {
				_ = tp.PrintfLine("535 5.7.8 authentication failed")
			}
		case "MAIL":
			s.mu.Lock()
			s.from = arg
			s.mu.Unlock()
			_ = tp.PrintfLine("250 ok")
		case "RCPT":
			s.mu.Lock()
			s.rcpts = append(s.rcpts, arg)
			s.mu.Unlock()
			_ = tp.PrintfLine("250 ok")
		case "DATA":
			_ = tp.PrintfLine("354 go")
			b, _ := io.ReadAll(tp.DotReader())
			s.mu.Lock()
			s.data = string(b)
			s.mu.Unlock()
			_ = tp.PrintfLine("250 queued")
		case "QUIT":
			_ = tp.PrintfLine("221 bye")
			return
		default:
			_ = tp.PrintfLine("502 no")
		}
	}
}

func emailAdapter(tc *tls.Config) *EmailAdapter {
	return &EmailAdapter{User: "noreply@example.org", From: "Rootiest Hermes <noreply@example.org>", To: []string{"a@example.org", "B <b@example.net>"},
		Self: "h1", TLS: tc, Now: func() time.Time { return t0 }}
}

// readMail parses what the server received and decodes its quoted-printable body.
func readMail(t *testing.T, data string) (*mail.Message, string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("not a mail message: %v\n%s", err, data)
	}
	return msg, mailParts(t, msg)["text/plain"]
}

// mailParts are the decoded parts of a message, by type.
func mailParts(t *testing.T, msg *mail.Message) map[string]string {
	t.Helper()
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for r := multipart.NewReader(msg.Body, params["boundary"]); ; {
		p, err := r.NextPart() // decodes quoted-printable
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(p)
		if err != nil {
			t.Fatal(err)
		}
		kind, _, _ := strings.Cut(p.Header.Get("Content-Type"), ";")
		out[kind] = strings.ReplaceAll(string(b), "\r\n", "\n")
	}
}

// The HTML part says what the text says, as headings and tables, and nothing in a message becomes markup.
func TestEmailHTML(t *testing.T) {
	h := emailHTML(Message{Severity: manifest.SeverityNotice, Source: "heracles/digest", Body: "**Issues this week**\n- atlas: warn: <b>disk</b> & more\n- atlas: ROLLED BACK gitea\n- atlas: [Fixed] warn: was\n- 3 issues\n\nplain <script>alert(1)</script>",
		Rendered: []RenderedAction{{Label: "Allow", Confirm: "https://h/x?t=1&u=2"}, {Label: "Bad", Confirm: "javascript:alert(1)"}}}, "A <title>")
	for _, want := range []string{"A &lt;title&gt;</h1>", "Issues this week</h2>", ">atlas</th>", ">warn</span>: &lt;b&gt;disk&lt;/b&gt; &amp; more", ">ROLLED BACK</span> gitea", ">[Fixed]</span> <span", ">warn</span>: was", `colspan="2"`,
		"&lt;script&gt;", `href="https://h/x?t=1&amp;u=2"`, "heracles/digest · notice"} {
		if !strings.Contains(h, want) {
			t.Errorf("lacks %q:\n%s", want, h)
		}
	}
	withHead := emailHTML(Message{Body: "x", Data: map[string]string{"heading": "Weekly <b>", "date": "2026-12-07", "summary": "All clean"}}, "the subject")
	if !strings.Contains(withHead, "Weekly &lt;b&gt;</h1>") || !strings.Contains(withHead, "2026-12-07</td>") || !strings.Contains(withHead, "All clean</p>") || strings.Contains(withHead, "the subject</h1>") {
		t.Errorf("a header given in fields:\n%s", withHead)
	}
	if strings.Contains(h, "<script>") || strings.Contains(h, "javascript:") || strings.Count(h, ">atlas</th>") != 1 {
		t.Errorf("markup from the message, or a repeated label:\n%s", h)
	}
}

func TestEmailOverImplicitTLS(t *testing.T) {
	s, tc := startSMTP(t, true, false)
	m := Message{Source: "h1", Severity: manifest.SeverityCritical, Title: "Witness silent — ünïcode", Body: "line one\n.\nline three",
		Rendered: []RenderedAction{{Label: "Allow", Confirm: "https://h2.example/v1/act/confirm?t=abc"}}}
	if err := emailAdapter(tc).Send(context.Background(), s.endpoint(), "app-password-1", m); err != nil {
		t.Fatalf("send: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.Join(s.authed, ",") != "noreply@example.org:app-password-1" {
		t.Errorf("login: %v", s.authed)
	}
	if s.from != "FROM:<noreply@example.org>" || strings.Join(s.rcpts, ",") != "TO:<a@example.org>,TO:<b@example.net>" {
		t.Errorf("envelope: %q %v", s.from, s.rcpts)
	}
	msg, body := readMail(t, s.data)
	subject, _ := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if subject != "[CRITICAL] Witness silent — ünïcode" {
		t.Errorf("subject: %q", subject)
	}
	for k, want := range map[string]string{"Auto-Submitted": "auto-generated", "X-Hermes-Severity": "critical", "Importance": "high",
		"Date": t0.Format(time.RFC1123Z)} {
		if got := msg.Header.Get(k); got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	if !strings.HasSuffix(msg.Header.Get("Message-ID"), ".hermes@example.org>") {
		t.Errorf("message id: %q", msg.Header.Get("Message-ID"))
	}
	if !strings.Contains(msg.Header.Get("To"), "b@example.net") || !strings.Contains(msg.Header.Get("From"), "Rootiest Hermes") {
		t.Errorf("addresses: %q %q", msg.Header.Get("From"), msg.Header.Get("To"))
	}
	// a line holding only a dot survives the SMTP transparency rule; the action is a link; the footer names the source and severity
	for _, want := range []string{"line one\n.\nline three", "Allow: https://h2.example/v1/act/confirm?t=abc", "\n-- \nh1 · critical"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}

func TestEmailOverSTARTTLS(t *testing.T) {
	s, tc := startSMTP(t, false, true)
	if err := emailAdapter(tc).Send(context.Background(), s.endpoint(), "app-password-1", Message{Severity: manifest.SeverityInfo, Body: "hello"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == "" {
		t.Fatal("nothing delivered")
	}
	for _, l := range s.clear {
		if strings.HasPrefix(strings.ToUpper(l), "AUTH") || strings.HasPrefix(strings.ToUpper(l), "MAIL") {
			t.Errorf("sent before TLS: %q", l)
		}
	}
	msg, _ := readMail(t, s.data)
	if got := msg.Header.Get("Subject"); got != "hello" {
		t.Errorf("a message without a title takes its subject from the body: %q", got)
	}
	if msg.Header.Get("Importance") != "" {
		t.Error("only critical is marked important")
	}
}

// A server that does not offer STARTTLS is refused before the password or the message leaves the host.
func TestEmailNeverSendsInTheClear(t *testing.T) {
	s, tc := startSMTP(t, false, false)
	err := emailAdapter(tc).Send(context.Background(), s.endpoint(), "app-password-1", Message{Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("want a STARTTLS refusal, got %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.authed) > 0 || s.data != "" {
		t.Errorf("login or message went out in the clear: %v %q", s.authed, s.data)
	}
}

func TestEmailRefusesAnUntrustedCertificate(t *testing.T) {
	s, _ := startSMTP(t, true, false)
	err := emailAdapter(nil).Send(context.Background(), s.endpoint(), "app-password-1", Message{Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("want a TLS error, got %v", err)
	}
}

func TestEmailWrongPassword(t *testing.T) {
	s, tc := startSMTP(t, true, false)
	err := emailAdapter(tc).Send(context.Background(), s.endpoint(), "wrong-password", Message{Body: "x"})
	if err == nil || !strings.Contains(err.Error(), "535") || !strings.Contains(err.Error(), "login as noreply@example.org") {
		t.Fatalf("want a login failure, got %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data != "" {
		t.Error("a message went out without a login")
	}
}

// Text from a caller can never add a header: a title with line breaks stays one Subject line.
func TestEmailTitleCannotInjectHeaders(t *testing.T) {
	s, tc := startSMTP(t, true, false)
	if err := emailAdapter(tc).Send(context.Background(), s.endpoint(), "app-password-1", Message{Title: "hi\r\nBcc: evil@example.com", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	msg, _ := readMail(t, s.data)
	if msg.Header.Get("Bcc") != "" || msg.Header.Get("Subject") != "hi Bcc: evil@example.com" {
		t.Errorf("headers: %v", msg.Header)
	}
}

func TestEmailBadEndpointOrAddresses(t *testing.T) {
	a := emailAdapter(nil)
	for _, ep := range []string{"https://x", "smtps://", "smtps://x"} {
		if err := a.Send(context.Background(), ep, "pw-123456", Message{Body: "x"}); err == nil {
			t.Errorf("%s: want an error", ep)
		}
	}
	a.To = nil
	if err := a.Send(context.Background(), "smtps://127.0.0.1:1", "pw-123456", Message{Body: "x"}); err == nil || !strings.Contains(err.Error(), "no recipients") {
		t.Errorf("no recipients: %v", err)
	}
}

// The engine builds an email adapter from an email notifier and redacts the password from what it logs.
func TestEngineSendsEmail(t *testing.T) {
	s, tc := startSMTP(t, true, false)
	s.pass = "tk_secret_value" // the rig's secret "tok"
	n := manifest.Notifier{Kind: manifest.NotifierEmail, Endpoints: []string{s.endpoint()}, User: "noreply@example.org", Secret: "tok",
		From: "Hermes <noreply@example.org>", To: []string{"a@example.org"}}
	r := newRig(t, map[string]manifest.Notifier{"mail": n}, nil)
	delete(r.e.Adapters, "mail")
	a, ok := r.e.adapterFor("mail", n).(*EmailAdapter)
	if !ok || a.User != "noreply@example.org" || a.From != n.From || a.Self != "h1" {
		t.Fatalf("adapter: %#v", r.e.adapterFor("mail", n))
	}
	a.TLS = tc
	r.e.Adapters["mail"] = a
	if rc := r.send(Message{Body: "hello"}); rc.Status != "delivered" {
		t.Fatalf("receipt: %+v", rc)
	}
	s.mu.Lock()
	s.pass = "something-else"
	s.mu.Unlock()
	rc := r.send(Message{Body: "again", NoDedupe: true})
	if rc.Status == "delivered" || strings.Contains(rc.Error, "tk_secret_value") || !strings.Contains(rc.Error, "535") {
		t.Fatalf("a refused login is reported without the password: %+v", rc)
	}
}

// The link of a message is a button, and a line of its own in the text, once: the body names it too, for the kinds that show only a body.
func TestEmailLink(t *testing.T) {
	link := "https://hermes.example.org/r/abc?x=1&y=2"
	send := func(m Message) (subject, plain, html string) {
		t.Helper()
		s, tc := startSMTP(t, true, false)
		if err := emailAdapter(tc).Send(context.Background(), s.endpoint(), "app-password-1", m); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		msg, err := mail.ReadMessage(strings.NewReader(s.data))
		if err != nil {
			t.Fatal(err)
		}
		parts := mailParts(t, msg)
		return msg.Header.Get("Subject"), parts["text/plain"], parts["text/html"]
	}
	m := Message{Source: "h1/release", Severity: manifest.SeverityWarn, Title: "Approve deploy abc1234?", Body: "To atlas, heracles.\n" + link, Link: link, LinkLabel: "Open the approval page"}
	subject, plain, h := send(m)
	if subject != "Approve deploy abc1234?" {
		t.Errorf("a question is not tagged a warning: %q", subject)
	}
	if plain != "To atlas, heracles.\n\nOpen the approval page: "+link+"\n\n-- \nh1/release · warn\n" {
		t.Errorf("text:\n%s", plain)
	}
	button := `<a href="https://hermes.example.org/r/abc?x=1&amp;y=2" class="btn"`
	if !strings.Contains(h, button) || !strings.Contains(h, ">Open the approval page</a>") || strings.Count(h, "/r/abc") != 1 {
		t.Errorf("html:\n%s", h)
	}
	// no label, a line that says more than the link, and buttons after it
	m.LinkLabel, m.Severity, m.Title = "", manifest.SeverityCritical, ""
	m.Body = link + "\nor see " + link + " later"
	m.Rendered = []RenderedAction{{Label: "Allow", Confirm: "https://h2.example/confirm"}}
	subject, plain, h = send(m)
	if subject != "[CRITICAL] or see "+link+" later" || !strings.HasPrefix(plain, "or see "+link+" later\n\nOpen the page: "+link+"\nAllow: https://h2.example/confirm\n") {
		t.Errorf("%q:\n%s", subject, plain)
	}
	if strings.Count(h, `class="btn"`) != 2 || !strings.Contains(h, ">Open the page</a>") {
		t.Errorf("html:\n%s", h)
	}
	// nothing in the link or its label can add to the page or to the headers
	m = Message{Severity: manifest.SeverityWarn, Title: "t\r\nBcc: x@example.org", Body: "b", Link: `https://h.example.org/"><i>`, LinkLabel: `<b>"Open"</b>`}
	if subject, plain, h = send(m); subject != "t Bcc: x@example.org" || !strings.Contains(plain, `<b>"Open"</b>: https://h.example.org/"><i>`) ||
		!strings.Contains(h, `<a href="https://h.example.org/&#34;&gt;&lt;i&gt;" class="btn"`) || !strings.Contains(h, `>&lt;b&gt;&#34;Open&#34;&lt;/b&gt;</a>`) {
		t.Errorf("%q\n%s\n%s", subject, plain, h)
	}
	// without a link nothing changes
	if subject, plain, h = send(Message{Severity: manifest.SeverityWarn, Title: "disk", Body: "full\n" + link}); subject != "[warn] disk" || !strings.HasPrefix(plain, "full\n"+link) || strings.Contains(h, `class="btn"`) {
		t.Errorf("%q:\n%s", subject, plain)
	}
}

// A mail server that takes the connection and then says nothing must not use up the time of what comes after it.
func TestAMailServerThatHangsLeavesTimeForTheNextNotifier(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var conns []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	}()
	silent := "smtps://" + ln.Addr().String()
	n := manifest.Notifier{Kind: manifest.NotifierEmail, Endpoints: []string{silent, silent}, From: "Hermes <noreply@example.org>", To: []string{"a@example.org"}}
	r := newRig(t, map[string]manifest.Notifier{"mail": n, "ntfy": ntfyN("")}, &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"info": {Notifiers: manifest.Steps("mail", "ntfy")}}})
	delete(r.e.Adapters, "mail")
	r.e.Timeout = time.Second
	start := time.Now()
	rc := r.send(Message{Body: "hello"})
	if rc.Status != state.NotifyDelivered || len(rc.Attempts) != 3 || rc.Attempts[0].OK || rc.Attempts[1].OK || !rc.Attempts[2].OK || len(r.sink.Deliveries()) != 1 {
		t.Fatalf("%+v", rc)
	}
	if took := time.Since(start); took < 700*time.Millisecond {
		t.Errorf("each try gets half of what is left (500 ms, then 250): %s", took)
	}
	// and the other hosts are still asked when it is the only notifier
	peers, port := newPeers(t, "b")
	n.Endpoints = []string{silent}
	r = newRig(t, map[string]manifest.Notifier{"mail": n}, nil)
	delete(r.e.Adapters, "mail")
	r.e.Timeout, r.e.APIPort = 2*time.Second, port
	r.e.Manifest.Hosts["b"] = manifest.Host{Tailnet: peers[0].addr()}
	if rc := r.send(Message{Body: "hello"}); rc.Status != state.NotifyDelivered || len(peers[0].asks()) != 1 {
		t.Errorf("%+v", rc)
	}
}
