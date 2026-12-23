// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"context"
	"embed"
	"encoding/base64"
	"html/template"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

//go:embed web
var web embed.FS

var pages = template.Must(template.ParseFS(web, "web/*.html"))

const (
	// maxRequests is how many requests are kept: one is waiting at a time, the rest are how earlier ones ended.
	maxRequests = 16
	// keepRequest is how long after its expiry a request's page still says how it ended.
	keepRequest = time.Hour
	// deliveryMargin is how long before a release expires the page stops taking an approval: it still has to reach every host.
	deliveryMargin = 20 * time.Second
	// notifyTimeout bounds a notification, well under the time the workstation waits for an answer.
	notifyTimeout = 15 * time.Second
)

// Page is the page a release is approved on. It is a courier: the owner reads the release there and a passkey signs it, and each host checks that
// signature itself. It keeps its requests in memory: they live for minutes.
type Page struct {
	Site     string // its host name
	KeysPath string // this host's pinned keys: they say which passkeys to ask for, and let a bad approval be refused while the owner still looks
	Now      func() time.Time
	// Notify tells the owner. link is empty when there is nothing to open.
	Notify func(ctx context.Context, title, body, link string) error

	mu   sync.Mutex
	reqs map[string]*request
}

type request struct {
	Request
	rel    trust.Release
	status RequestStatus
}

// Routes adds the endpoints the workstation uses to mux, each behind allow.
func (p *Page) Routes(mux *http.ServeMux, allow func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("POST /v1/release/request", allow(func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if err := decode(w, r, &req); err != nil {
			answer(w, nil, err)
			return
		}
		st, err := p.Ask(r.Context(), req)
		answer(w, st, err)
	}))
	mux.HandleFunc("GET /v1/release/request/{page}", allow(func(w http.ResponseWriter, r *http.Request) {
		st, err := p.Status(r.PathValue("page"))
		answer(w, st, err)
	}))
	mux.HandleFunc("DELETE /v1/release/request/{page}", allow(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		delete(p.reqs, r.PathValue("page"))
		p.mu.Unlock()
		answer(w, map[string]bool{"ok": true}, nil)
	}))
	mux.HandleFunc("POST /v1/release/result", allow(func(w http.ResponseWriter, r *http.Request) {
		var res Result
		if err := decode(w, r, &res); err != nil {
			answer(w, nil, err)
			return
		}
		answer(w, map[string]bool{"ok": true}, p.tell(r.Context(), res))
	}))
}

func (p *Page) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Ask puts a release up for approval, and sends the owner the link when the request says so.
func (p *Page) Ask(ctx context.Context, req Request) (RequestStatus, error) {
	if !idRE.MatchString(req.Page) {
		return RequestStatus{}, refuse(http.StatusBadRequest, "not a page's name")
	}
	keys, err := trust.LoadOwnerKeys(p.KeysPath)
	if err != nil {
		return RequestStatus{}, refuse(http.StatusPreconditionFailed, "this host's owner keys: %v", err)
	}
	now := p.now()
	rel, err := offered(req.Statement, req.ReleaseSig, keys, p.Site, now)
	if err != nil {
		return RequestStatus{}, err
	}
	p.mu.Lock()
	for id, o := range p.reqs {
		if now.After(o.rel.Expires.Add(keepRequest)) {
			delete(p.reqs, id)
		}
	}
	if p.reqs == nil {
		p.reqs = map[string]*request{}
	}
	if _, ok := p.reqs[req.Page]; !ok {
		if len(p.reqs) >= maxRequests {
			p.mu.Unlock()
			return RequestStatus{}, refuse(http.StatusTooManyRequests, "too many requests are kept here")
		}
		p.reqs[req.Page] = &request{Request: req, rel: rel, status: RequestStatus{State: RequestWaiting}}
	}
	st := p.reqs[req.Page].status
	p.mu.Unlock()
	link := "https://" + p.Site + "/r/" + req.Page
	st.Link = link
	if req.Notify && p.Notify != nil {
		ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		defer cancel()
		body := "To " + strings.Join(rel.Hosts, ", ") + ". Digest " + trust.ShortDigest(req.Statement) + ". Expires " + rel.Expires.Format("15:04 UTC") + ".\n" + link
		if err := p.Notify(ctx, "Approve deploy "+rel.Version+"?", body, link); err != nil {
			log.Printf("release: the approval request was not sent: %v", err)
		} else {
			st.Notified = true
		}
	}
	return st, nil
}

// tell sends the owner how a deploy ended.
func (p *Page) tell(ctx context.Context, res Result) error {
	keys, err := trust.LoadOwnerKeys(p.KeysPath)
	if err != nil {
		return err
	}
	rel, err := trust.ParseRelease(res.Statement)
	if err != nil {
		return refuse(http.StatusBadRequest, "%v", err)
	}
	if err := trust.VerifyReleaseSig(res.Statement, res.ReleaseSig, keys); err != nil {
		return refuse(http.StatusForbidden, "%v", err)
	}
	if p.Notify == nil {
		return refuse(http.StatusServiceUnavailable, "this host sends no notifications")
	}
	title := "Deploy " + rel.Version + " is done"
	if !res.OK {
		title = "Deploy " + rel.Version + " did not finish"
	}
	ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
	defer cancel()
	return p.Notify(ctx, title, printable(res.Text), "")
}

// Status is where a request is, with the approval once there is one.
func (p *Page) Status(page string) (RequestStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.reqs[page]
	if !ok {
		return RequestStatus{}, refuse(http.StatusNotFound, "no such request")
	}
	return r.status, nil
}

// decide ends a request that waits, once. An approval is checked first, so the owner sees at once why one would be refused.
func (p *Page) decide(page string, a *trust.Approval) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.reqs[page]
	if !ok {
		return refuse(http.StatusNotFound, "no such request")
	}
	if r.status.State != RequestWaiting {
		return refuse(http.StatusConflict, "the request was %s already", r.status.State)
	}
	if err := r.rel.CheckTime(p.now()); err != nil {
		return refuse(http.StatusConflict, "%v", err)
	}
	if a == nil {
		r.status = RequestStatus{State: RequestRejected}
		return nil
	}
	if !p.now().Before(r.rel.Expires.Add(-deliveryMargin)) {
		return refuse(http.StatusConflict, "it is too late for the approval to reach the hosts in time; nothing was changed")
	}
	keys, err := trust.LoadOwnerKeys(p.KeysPath)
	if err != nil {
		return err
	}
	if _, err := trust.VerifyApproval(trust.Challenge(r.Statement), *a, sitePasskeys(keys, p.Site)); err != nil {
		return refuse(http.StatusForbidden, "%v", err)
	}
	r.status = RequestStatus{State: RequestApproved, Approval: a}
	return nil
}

// Handler serves the page itself, for browsers. It listens on its own port, which the reverse proxy forwards to: nothing of the API is on it.
func (p *Page) Handler() http.Handler {
	mux := http.NewServeMux()
	static := func(name, typ string) http.HandlerFunc {
		b, err := web.ReadFile("web/" + name)
		if err != nil {
			panic(err)
		}
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", typ)
			_, _ = w.Write(b)
		}
	}
	mux.HandleFunc("GET /style.css", static("style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /page.js", static("page.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /passkey", func(w http.ResponseWriter, r *http.Request) {
		render(w, "passkey.html", map[string]string{"Site": p.Site})
	})
	mux.HandleFunc("POST /passkey/line", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			AuthenticatorData []byte `json:"authenticator_data"`
			Comment           string `json:"comment"`
		}
		if err := decode(w, r, &in); err != nil {
			answer(w, nil, err)
			return
		}
		if len(in.Comment) > 40 {
			in.Comment = ""
		}
		k, err := trust.PasskeyFromAttested(p.Site, in.AuthenticatorData, strings.Join(strings.Fields(printable(in.Comment)), "-"))
		if err != nil {
			answer(w, nil, refuse(http.StatusBadRequest, "%v", err))
			return
		}
		answer(w, map[string]string{"line": k.Line(), "fingerprint": k.Fingerprint()}, nil)
	})
	mux.HandleFunc("GET /r/{page}", p.show)
	mux.HandleFunc("GET /r/{page}/state", func(w http.ResponseWriter, r *http.Request) {
		st, err := p.Status(r.PathValue("page"))
		answer(w, map[string]string{"state": st.State}, err)
	})
	mux.HandleFunc("POST /r/{page}/approve", func(w http.ResponseWriter, r *http.Request) {
		var a trust.Approval
		err := decode(w, r, &a)
		if err == nil {
			err = p.decide(r.PathValue("page"), &a)
		}
		answer(w, map[string]bool{"ok": true}, err)
	})
	mux.HandleFunc("POST /r/{page}/reject", func(w http.ResponseWriter, r *http.Request) {
		answer(w, map[string]bool{"ok": true}, p.decide(r.PathValue("page"), nil))
	})
	return p.guard(mux)
}

// guard answers only for the page's own name, and takes a POST only from the page itself.
func (p *Page) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Cache-Control", "no-store")
		if r.Host != p.Site {
			http.Error(w, "not here", http.StatusMisdirectedRequest)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && (r.Header.Get("Origin") != "https://"+p.Site || r.Header.Get("Content-Type") != "application/json") {
			answer(w, nil, refuse(http.StatusForbidden, "not from this page"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (p *Page) show(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	q, ok := p.reqs[r.PathValue("page")]
	var state string
	if ok {
		state = q.status.State
	}
	p.mu.Unlock()
	if !ok {
		http.Error(w, "There is no such request here: it expired, or the deploy ended.", http.StatusNotFound)
		return
	}
	keys, err := trust.LoadOwnerKeys(p.KeysPath)
	if err != nil {
		http.Error(w, "This host's owner keys cannot be read.", http.StatusInternalServerError)
		return
	}
	var creds []string
	for _, k := range sitePasskeys(keys, p.Site) {
		creds = append(creds, base64.StdEncoding.EncodeToString(k.CredentialID))
	}
	type line struct{ Class, Text string }
	var changes []line
	if q.Changes != "" {
		for _, l := range strings.Split(strings.TrimRight(printable(q.Changes), "\n"), "\n") {
			c := ""
			switch {
			case strings.HasPrefix(l, "+"):
				c = "add"
			case strings.HasPrefix(l, "-"):
				c = "del"
			}
			changes = append(changes, line{c, l})
		}
	}
	render(w, "approve.html", map[string]any{
		"Page": q.Page, "Site": p.Site, "Credentials": strings.Join(creds, ","), "Expires": q.rel.Expires.Add(-deliveryMargin).Unix(), "State": state,
		"Version": q.rel.Version, "ManifestOnly": q.rel.ManifestOnly(), "Digest": trust.ShortDigest(q.Statement), "Statement": string(q.Statement),
		"Source": printables(q.Source), "Hosts": q.rel.Hosts, "Skipped": printables(q.Skipped), "Commits": printables(q.Commits), "Changes": changes,
	})
}

func render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := pages.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("release: %s: %v", name, err)
	}
}

// printable replaces what would not show, or would show text in another order than it is in (control and format characters, such as the bidirectional
// ones), so that a commit or a manifest cannot look like something it is not.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

func printables(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = printable(s)
	}
	return out
}
