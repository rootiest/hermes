// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/ntfy"
	"git.rootiest.dev/rootiest/hermes/internal/pageapi"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const (
	// DefaultDedupeWindow is how long a message with the same key and severity as a delivered one is suppressed: what the bash alert.sh does per kind.
	DefaultDedupeWindow = time.Hour
	// DefaultTimeout bounds one Send, however many notifiers and endpoints it has to try.
	DefaultTimeout = 30 * time.Second
	// DefaultRelayTimeout bounds the ask to one other host.
	DefaultRelayTimeout = 5 * time.Second
	// HistoryAge is how long the log keeps a message.
	HistoryAge = 14 * 24 * time.Hour
	// DefaultAPIPort is the port of Hermes's API on every host.
	DefaultAPIPort = 8421
	// DefaultAlertAfter and DefaultExpireAfter are how long a queued message waits before /problems says so and before it is dropped.
	DefaultAlertAfter  = time.Hour
	DefaultExpireAfter = 24 * time.Hour

	maxBody      = 16 << 10
	maxTitle     = 256
	maxLink      = 500
	maxLinkLabel = 60
	maxUntil     = 90 * 24 * time.Hour // what the status page takes too
)

// defaultRoute is what the route over every notifier is called when the manifest declares no routes.
const defaultRoute = "default"

// legacySecret is the name under which the ntfy token of a host's M2 ntfy_env file is held.
const legacySecret = "legacy-ntfy-env"

// Message is what the function is asked to send.
type Message struct {
	Source   string   `json:"source,omitempty"`   // who is sending: a host, or host/component; the sending host by default
	Severity string   `json:"severity,omitempty"` // a step of the ladder (manifest.Severities); info by default
	Route    string   `json:"route,omitempty"`    // a named route instead of the severity's
	Key      string   `json:"key,omitempty"`      // messages with the same key and severity inside the dedupe window are sent once
	Title    string   `json:"title,omitempty"`
	Body     string   `json:"body"`
	Tags     []string `json:"tags,omitempty"`
	// NoDedupe sends the message even if one with the same key and severity was sent inside the window (and does not count it as a duplicate).
	NoDedupe bool `json:"no_dedupe,omitempty"`
	// Actions are buttons the message carries. They are refused until M4 adds the routes a press goes to (Engine.ActionsEnabled), and only for the
	// operations the manifest lists.
	Actions []Action `json:"actions,omitempty"`
	// Event names what the message reports for a machine to act on (docs/notify.md, events), such as failover.status, which Home Assistant uses to replace
	// a request's notification with its outcome; Data is its fields. A notifier that sends JSON carries both; the others send the title and body. An
	// event carries no actions.
	Event string            `json:"event,omitempty"`
	Data  map[string]string `json:"data,omitempty"`
	// Link is an https page the message is about: ntfy and the app open it when the notification is tapped, and an email shows it as a button with LinkLabel
	// on it. The other kinds show only the title and body, so the body names it too, on a line of its own. It is kept and relayed with the message.
	Link      string `json:"link,omitempty"`
	LinkLabel string `json:"link_label,omitempty"`
	// Until is when the message stops being worth anything: an app notifier has it withdrawn then, and the outbox drops it. Kept and relayed with the message.
	Until time.Time `json:"until,omitzero"`
	// NoQueue lets a message that nothing takes now fail, where it would be kept and retried: for one that is worthless later. Local only.
	NoQueue bool `json:"-"`
	// NoHold sends the message during this host's maintenance window too: for the answer to something the owner is waiting for. Local only.
	NoHold bool `json:"-"`
	// Rendered is Actions with their signed tokens, made by the engine just before the notifiers get the message: never read from a caller.
	Rendered []RenderedAction `json:"-"`
	// ID is what the first host called the message. A relay carries it, so the host that receives it recognises a message it has already taken; a host that
	// is given none makes one.
	ID string `json:"id,omitempty"`
	// Relay marks a message that arrived from another host because it could not send it: it is sent from here only, and never kept or passed on. It can only
	// make a receiver do less, so a caller gains nothing by setting it.
	Relay bool `json:"relay,omitempty"`
}

// Receipt says what became of a message.
type Receipt struct {
	ID              int64                 `json:"id,omitempty"`
	Status          string                `json:"status"`
	Route           string                `json:"route"`
	SuppressedBy    int64                 `json:"suppressed_by,omitempty"`
	SuppressedCount int                   `json:"suppressed_count,omitempty"`
	Duplicate       bool                  `json:"duplicate,omitempty"` // this host had already taken the message under its id
	Attempts        []state.NotifyAttempt `json:"attempts,omitempty"`
	Error           string                `json:"error,omitempty"`
}

// Engine sends messages for one host.
type Engine struct {
	Manifest *manifest.Manifest
	Self     string
	Secrets  *Secrets
	Store    *state.DB // nil: nothing is logged, and dedupe and rate limits do not apply
	Client   *http.Client
	Now      func() time.Time
	Timeout  time.Duration
	// Adapters replaces the adapter of a notifier by name (tests, the simulator).
	Adapters map[string]Adapter
	// APIPort is the port of the other hosts' Hermes API, which relay talks to (default 8421).
	APIPort int
	// Sign signs a request to another host (relay) as this host, for target; nil sends it unsigned (a host with no key yet).
	Sign func(req *http.Request, body []byte, target string) error
	// Key is this host's identity key, which signs the action tokens of the buttons it sends; nil (no key yet) means it carries no actions.
	Key *hostkey.Key
	// RelayTimeout bounds the ask to one other host (default 5 s).
	RelayTimeout time.Duration
	// AlertAfter is how long a queued message waits before /problems says so (default 1 h), ExpireAfter how long before it is dropped (default 24 h).
	AlertAfter, ExpireAfter time.Duration
	// ActionsEnabled lets a message carry actions. It stays false until M4 serves the routes a button press goes to: a button that leads nowhere is worse
	// than none.
	ActionsEnabled bool
	// Relay is whether other hosts are asked to send what this one could not (the manifest's notifications.relay, default true).
	Relay bool
	// Maintenance says whether this host is in a maintenance window (docs/maintenance.md); nil means never. While it is, a message below critical that
	// this host originated is logged as held and not sent. Asked at each Send, so a window opened or closed with the CLI applies to a running daemon.
	Maintenance func(now time.Time) maintenance.State

	drainMu sync.Mutex

	// credMu guards what Reload replaces: secrets, Key and Sign. Set Key and Sign directly only before the engine runs. The notifiers never change after New.
	credMu    sync.RWMutex
	legacyEnv string // the ntfy_env file the one notifier was made from, whose token Reload reads again; "" when the manifest declares notifiers

	notifiers map[string]manifest.Notifier
	policy    manifest.Notifications
	secrets   map[string]string
}

// Config is what New needs.
type Config struct {
	Manifest *manifest.Manifest
	Self     string
	Home     string // resolves a relative ntfy_env
	Secrets  *Secrets
	Store    *state.DB
}

// New builds the engine for host cfg.Self. A manifest that declares no notifiers but whose host has the M2 ntfy_env file gets one ntfy notifier made from
// that file and a route to it for every severity, so a host keeps notifying as it did until its manifest is moved to declared notifiers.
func New(cfg Config) (*Engine, error) {
	m := cfg.Manifest
	if m == nil {
		return nil, errors.New("notify: no manifest")
	}
	h, ok := m.Hosts[cfg.Self]
	if !ok {
		return nil, fmt.Errorf("notify: host %q is not in the manifest", cfg.Self)
	}
	e := &Engine{Manifest: m, Self: cfg.Self, Secrets: cfg.Secrets, Store: cfg.Store, Client: &http.Client{Timeout: attemptTimeout},
		Now: func() time.Time { return time.Now().UTC() }, Timeout: DefaultTimeout, Adapters: map[string]Adapter{},
		APIPort: DefaultAPIPort, RelayTimeout: DefaultRelayTimeout, AlertAfter: DefaultAlertAfter, ExpireAfter: DefaultExpireAfter, Relay: true,
		notifiers: map[string]manifest.Notifier{}, secrets: map[string]string{}}
	if cfg.Secrets != nil {
		for k, v := range cfg.Secrets.Notifiers {
			e.secrets[k] = v
		}
	}
	for id, n := range m.Notifiers {
		if n.Kind == manifest.NotifierApp && m.StatusPage != nil { // where it posts, and the token it posts with, are the status page's
			n.Endpoints, n.Secret = nil, m.StatusPage.Secret
			for _, p := range pageapi.PagesOf(m) {
				n.Endpoints = append(n.Endpoints, p.URL)
			}
		}
		e.notifiers[id] = n
	}
	if m.Notifications != nil {
		e.policy = *m.Notifications
		if r := e.policy.Relay; r != nil {
			e.Relay = *r
		}
		if o := e.policy.Outbox; o != nil {
			if d, err := time.ParseDuration(o.AlertAfter); err == nil && d > 0 {
				e.AlertAfter = d
			}
			if d, err := time.ParseDuration(o.ExpireAfter); err == nil && d > 0 {
				e.ExpireAfter = d
			}
		}
	}
	if len(e.notifiers) == 0 && h.Notify != nil && h.Notify.NtfyEnv != "" {
		path := h.Notify.NtfyEnv
		if !filepath.IsAbs(path) && cfg.Home != "" {
			path = filepath.Join(cfg.Home, path)
		}
		s, err := ntfy.FromEnvFile(path)
		if err != nil {
			return nil, err
		}
		e.notifiers["ntfy"] = manifest.Notifier{Kind: manifest.NotifierNtfy, Topic: s.Topic, Endpoints: []string{s.URL}, Secret: legacySecret}
		e.secrets[legacySecret] = s.Token
		e.legacyEnv = path
		e.policy = manifest.Notifications{}
	}
	return e, nil
}

// Reload replaces the engine's credentials while it runs: the notifier secrets (s, nil for none), this host's key and what signs requests with it (nil for
// none), and the token of the ntfy_env file of a host that has no declared notifiers, which is read again (its topic and URL are read only at start). It is
// what a restart would load, without the restart. When the ntfy_env cannot be read nothing is replaced.
func (e *Engine) Reload(s *Secrets, key *hostkey.Key, sign func(req *http.Request, body []byte, target string) error) error {
	secrets := map[string]string{}
	if s != nil {
		for k, v := range s.Notifiers {
			secrets[k] = v
		}
	}
	e.credMu.Lock()
	defer e.credMu.Unlock()
	if e.legacyEnv != "" {
		env, err := ntfy.FromEnvFile(e.legacyEnv)
		if err != nil {
			return err
		}
		secrets[legacySecret] = env.Token
	}
	e.Secrets, e.secrets, e.Key, e.Sign = s, secrets, key, sign
	return nil
}

// hostKey is this host's key and what signs requests with it, as they are now.
func (e *Engine) hostKey() (*hostkey.Key, func(req *http.Request, body []byte, target string) error) {
	e.credMu.RLock()
	defer e.credMu.RUnlock()
	return e.Key, e.Sign
}

func (e *Engine) now() time.Time { return e.Now().UTC() }

func (e *Engine) redact(s string) string {
	e.credMu.RLock()
	defer e.credMu.RUnlock()
	for _, v := range e.secrets {
		if len(v) >= minSecretLen {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return s
}

// normalize checks and fills in a message: the severity must be a step of the ladder, and the text bounded.
func (e *Engine) normalize(m Message) (Message, manifest.Severity, error) {
	if strings.TrimSpace(m.Body) == "" && strings.TrimSpace(m.Title) == "" {
		return m, manifest.Severity{}, errors.New("a notification needs a title or a body")
	}
	if len(m.Body) > maxBody || len(m.Title) > maxTitle {
		return m, manifest.Severity{}, fmt.Errorf("a notification is at most %d bytes of body and %d of title", maxBody, maxTitle)
	}
	if m.Severity == "" {
		m.Severity = manifest.SeverityInfo
	}
	sev, ok := manifest.SeverityByName(m.Severity)
	if !ok {
		return m, sev, fmt.Errorf("unknown severity %q (want %s)", m.Severity, strings.Join(manifest.SeverityNames(), ", "))
	}
	if m.Source == "" {
		m.Source = e.Self
	}
	if err := e.checkActions(m.Actions); err != nil {
		return m, sev, err
	}
	if err := checkEvent(m); err != nil {
		return m, sev, err
	}
	if err := checkLink(m, e.now()); err != nil {
		return m, sev, err
	}
	return m, sev, nil
}

// checkLink bounds the link, its label and the message's end. The link goes into a header (ntfy), a page and a mail, so it is a plain https URL and nothing else,
// its scheme in lower case, as an email's button and a page want it.
func checkLink(m Message, now time.Time) error {
	if m.Link != "" {
		u, err := url.Parse(m.Link)
		switch {
		case len(m.Link) > maxLink:
			return fmt.Errorf("a link is at most %d bytes", maxLink)
		case err != nil || !strings.HasPrefix(m.Link, "https://") || u.Hostname() == "" || strings.ContainsFunc(m.Link, func(r rune) bool { return r <= 0x20 || r > 0x7e }):
			return errors.New("a link is an https URL")
		case u.User != nil:
			return errors.New("a link carries no user or password")
		}
	}
	switch {
	case utf8.RuneCountInString(m.LinkLabel) > maxLinkLabel || strings.ContainsFunc(m.LinkLabel, unicode.IsControl):
		return fmt.Errorf("a link's label is at most %d characters on one line", maxLinkLabel)
	case m.Until.IsZero():
		return nil
	case !m.Until.After(now):
		return errors.New("the message's until has passed")
	case m.Until.Sub(now) > maxUntil:
		return fmt.Errorf("the message's until is more than %d days away", maxUntil/(24*time.Hour))
	}
	return nil
}

// linkLabel is what a message's link is called where it is shown as a button.
func linkLabel(m Message) string {
	if l := oneLine(m.LinkLabel); l != "" {
		return l
	}
	return "Open the page"
}

// bodyWithoutLink is the body without the lines that are only the message's link, for a kind that shows the link itself.
func bodyWithoutLink(m Message) string {
	if m.Link == "" {
		return m.Body
	}
	var keep []string
	for line := range strings.Lines(m.Body) {
		if strings.TrimSpace(line) != m.Link {
			keep = append(keep, line)
		}
	}
	return strings.TrimRight(strings.Join(keep, ""), "\r\n")
}

var eventRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z][a-z0-9_-]*)*$`)

const (
	maxEvent     = 64
	maxEventData = 16
	maxDataValue = 256
)

// checkEvent bounds an event: a dotted lower-case name, a few short fields, and no actions (a message is a request, an alert or an event).
func checkEvent(m Message) error {
	if m.Event == "" {
		if len(m.Data) > 0 {
			return errors.New("data needs an event")
		}
		return nil
	}
	switch {
	case len(m.Event) > maxEvent || !eventRE.MatchString(m.Event):
		return fmt.Errorf("not an event name: %q (lower-case words joined by dots)", m.Event)
	case len(m.Actions) > 0:
		return errors.New("an event carries no actions")
	case len(m.Data) > maxEventData:
		return fmt.Errorf("an event carries at most %d fields", maxEventData)
	}
	for k, v := range m.Data {
		if k == "" || len(k) > maxEvent || len(v) > maxDataValue {
			return fmt.Errorf("event field %q: names of 1 to %d bytes, values of at most %d", k, maxEvent, maxDataValue)
		}
	}
	return nil
}

// storedEvent is how the outbox keeps an event, and a message's link and end. They share its column because a column of their own would be a newer schema, which an older
// Hermes refuses: a host that was rolled back would lose its notifications, where this way the older one reads what it knows.
type storedEvent struct {
	Event     string            `json:"event"`
	Data      map[string]string `json:"data,omitempty"`
	Link      string            `json:"link,omitempty"`
	LinkLabel string            `json:"link_label,omitempty"`
	Until     time.Time         `json:"until,omitzero"`
}

// Send delivers a message by the manifest's routes and logs what happened. An error is returned only when the message is not valid or the log cannot be
// written; a message that no notifier took is a Receipt with the status "failed".
func (e *Engine) Send(ctx context.Context, m Message) (Receipt, error) {
	m, sev, err := e.normalize(m)
	if err != nil {
		return Receipt{}, err
	}
	if e.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.Timeout)
		defer cancel()
	}
	routeName, route, err := e.resolveRoute(m.Route, sev)
	if err != nil {
		return Receipt{}, err
	}
	now := e.now()
	if m.ID == "" {
		m.ID = e.newID()
	}
	rec := state.NotifyMessage{Created: now, Source: m.Source, Severity: m.Severity, Route: routeName, Key: m.Key, Title: m.Title, Body: m.Body, Tags: m.Tags, OriginID: m.ID}
	if len(m.Actions) > 0 {
		b, _ := json.Marshal(m.Actions)
		rec.ActionsJSON = string(b)
	}
	if m.Event != "" || m.Link != "" || !m.Until.IsZero() {
		b, _ := json.Marshal(storedEvent{Event: m.Event, Data: m.Data, Link: m.Link, LinkLabel: m.LinkLabel, Until: m.Until})
		rec.EventJSON = string(b)
	}

	if e.Store != nil {
		// a message this host already took under this id (a relay or a retry that arrived twice) is answered with what became of it, not sent again
		if prior, found, err := e.Store.FindOrigin(ctx, m.ID); err != nil {
			return Receipt{}, err
		} else if found && (prior.Status == state.NotifyDelivered || prior.Status == state.NotifyQueued || prior.Status == state.NotifySuppressed) {
			return Receipt{ID: prior.ID, Status: prior.Status, Route: prior.Route, Duplicate: true}, nil
		}
	}
	if why, held := e.heldByMaintenance(m, sev, now); held {
		// before dedupe and the rate limit, which count only what was sent: a held message must not make the first one after the window look like a repeat
		rec.Status, rec.LastError = state.NotifyHeld, why
		rc := Receipt{Status: rec.Status, Route: routeName, Error: why}
		if e.Store != nil {
			rid, err := e.Store.RecordNotify(ctx, rec)
			rc.ID = rid
			return rc, err
		}
		return rc, nil
	}
	if e.Store != nil && m.Key != "" && !m.NoDedupe {
		if id, n, dup, err := e.Store.CheckDedupe(ctx, m.Key, m.Severity, now.Add(-e.dedupeWindow())); err != nil {
			return Receipt{}, err
		} else if dup {
			rec.Status, rec.SuppressedCount = state.NotifySuppressed, n
			rid, err := e.Store.RecordNotify(ctx, rec)
			return Receipt{ID: rid, Status: rec.Status, Route: routeName, SuppressedBy: id, SuppressedCount: n}, err
		}
	}
	if e.Store != nil && sev.Name != manifest.SeverityCritical {
		limited, why, err := e.rateLimited(ctx, m.Key, now)
		if err != nil {
			return Receipt{}, err
		}
		if limited {
			rec.Status, rec.LastError = state.NotifyRateLimited, why
			if m.Relay { // the host that asked owns the message and will ask again: one row per ask would fill the log
				return Receipt{Status: rec.Status, Route: routeName, Error: why}, nil
			}
			rid, err := e.Store.RecordNotify(ctx, rec)
			return Receipt{ID: rid, Status: rec.Status, Route: routeName, Error: why}, err
		}
	}

	attempts, delivered, lastErr := e.attempt(ctx, m, route)
	rec.Attempts = attempts
	rc := Receipt{Route: routeName, Attempts: attempts, Error: lastErr}
	switch {
	case delivered:
		rec.Status, rec.LastError = state.NotifyDelivered, lastErr // under "all" lastErr names the notifiers that did not take it
	case e.Store != nil && !m.Relay && !m.NoQueue:
		// this host owns the message now: it is kept and retried until it expires. A relayed message is never kept by the host it was relayed to: the host
		// that asked owns it and will ask again, and two owners retrying each other is how a message becomes thousands.
		rec.Status, rec.LastError = state.NotifyQueued, lastErr
		rec.NextRetry, rec.Expires = now.Add(backoff(0)), now.Add(e.expireAfter())
		if !m.Until.IsZero() && m.Until.Before(rec.Expires) { // it is worth nothing after its own end
			rec.Expires = m.Until
		}
	default:
		rec.Status, rec.LastError = state.NotifyFailed, lastErr
	}
	rc.Status = rec.Status
	if m.Relay && !delivered {
		return rc, nil // not kept and not logged: the sender's attempt records why, and asks again
	}
	if e.Store != nil {
		// the log is written even when the send ran out of time: that is when it matters most
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		id, err := e.Store.RecordNotify(lctx, rec)
		if err != nil {
			return rc, err
		}
		rc.ID = id
		_, _ = e.Store.PruneNotifications(lctx, now.Add(-HistoryAge))
	}
	return rc, nil
}

// heldByMaintenance says whether m is held back by this host's maintenance window, and why. Four things go through regardless: a critical message
// (a failover, a full disk: a planned restart must not hide a real one), a message with actions or a link (a question the owner has to answer), one that asks not
// to be held (NoHold: the end of something the owner is waiting for), and a relayed message (another host's, which that host chose to send and which reached this
// one only because its own channels failed).
func (e *Engine) heldByMaintenance(m Message, sev manifest.Severity, now time.Time) (string, bool) {
	if e.Maintenance == nil || m.Relay || m.NoHold || len(m.Actions) > 0 || m.Link != "" || sev.Name == manifest.SeverityCritical {
		return "", false
	}
	st := e.Maintenance(now)
	if !st.Active {
		return "", false
	}
	why := "maintenance until " + st.Until.UTC().Format("15:04 UTC")
	if st.Reason != "" {
		why += ": " + st.Reason
	}
	return why, true
}

// attempt tries to get a message out: this host's notifiers, then (unless it arrived by relay, or relay is off) the other hosts, one after another.
func (e *Engine) attempt(ctx context.Context, m Message, route manifest.NotifyRoute) (attempts []state.NotifyAttempt, delivered bool, lastErr string) {
	local := m
	if len(m.Actions) > 0 { // tokens are made fresh for every try, so a message that waited in the outbox is pressable for the full ttl
		rendered, err := e.render(m)
		if err != nil {
			return nil, false, err.Error()
		}
		local.Rendered = rendered
	}
	attempts, delivered, lastErr = e.deliver(ctx, local, route)
	if delivered || m.Relay || !e.relayOn() {
		return attempts, delivered, lastErr
	}
	ra, ok, rerr := e.relay(ctx, m)
	attempts = append(attempts, ra...)
	if ok {
		return attempts, true, ""
	}
	if rerr != "" {
		lastErr += "; relay: " + rerr
	}
	return attempts, false, lastErr
}

// resolveRoute picks the route for a message. A named route must exist. Otherwise the route named after the severity serves it; a severity with no route
// of its own uses the nearest higher one (so a message is never quieter than the manifest meant), then the nearest lower. With no routes declared every
// notifier is one route ("default"), in name order.
func (e *Engine) resolveRoute(requested string, sev manifest.Severity) (string, manifest.NotifyRoute, error) {
	if len(e.notifiers) == 0 {
		return "", manifest.NotifyRoute{}, errors.New("no notifiers are declared in the manifest (and this host has no ntfy_env)")
	}
	var name string
	var r manifest.NotifyRoute
	switch {
	case requested != "":
		var ok bool
		if r, ok = e.policy.Routes[requested]; !ok {
			return "", r, fmt.Errorf("unknown route %q", requested)
		}
		name = requested
	case len(e.policy.Routes) == 0:
		ids := make([]string, 0, len(e.notifiers))
		for id := range e.notifiers {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		name, r = defaultRoute, manifest.NotifyRoute{Notifiers: manifest.Steps(ids...)}
	default:
		for _, cand := range ladderFrom(sev) {
			if rr, ok := e.policy.Routes[cand]; ok {
				name, r = cand, rr
				break
			}
		}
		if name == "" {
			return "", r, fmt.Errorf("no route serves severity %s: the manifest's routes are named otherwise (use --route)", sev.Name)
		}
	}
	if r.Deliver == "" {
		r.Deliver = manifest.DeliverFirst
		if sev.Name == manifest.SeverityCritical {
			r.Deliver = manifest.DeliverAll
		}
	}
	return name, r, nil
}

// Withdrawer is an adapter that can take back a message it sent.
type Withdrawer interface {
	Withdraw(ctx context.Context, endpoint, secret, id string) error
}

// Withdraw takes back the message sent as id through route, on the notifiers of it that can (an app notifier, on every page); the others are left out. A message that
// was never sent there is no error. The error names each page that did not do it.
func (e *Engine) Withdraw(ctx context.Context, route, id string) error {
	r, ok := e.policy.Routes[route]
	if !ok {
		return fmt.Errorf("unknown route %q", route)
	}
	var failed []string
	for _, nid := range r.NotifierIDs() {
		n := e.notifiers[nid]
		w, ok := e.adapterFor(nid, n).(Withdrawer)
		if !ok {
			continue
		}
		secret, ok := e.secretFor(n)
		if !ok {
			failed = append(failed, fmt.Sprintf("%s: this host has no secret %q", nid, n.Secret))
			continue
		}
		wctx, cancel := context.WithTimeout(ctx, attemptTimeout)
		for i, err := range onEach(n.Endpoints, func(ep string) error { return w.Withdraw(wctx, ep, secret, id) }) {
			if err != nil {
				failed = append(failed, fmt.Sprintf("%s: %s: %s", nid, e.pageHost(n.Endpoints[i]), e.redact(err.Error())))
			}
		}
		cancel()
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

// pageHost names the host whose copy of the status page is at endpoint.
func (e *Engine) pageHost(endpoint string) string {
	for _, p := range pageapi.PagesOf(e.Manifest) {
		if p.URL == endpoint {
			return p.Host
		}
	}
	return endpoint
}

func severityOf(name string) (manifest.Severity, bool) { return manifest.SeverityByName(name) }

// ladderFrom lists severity names to try for a message: its own, then each higher one, then each lower one, nearest first.
func ladderFrom(sev manifest.Severity) []string {
	out := []string{sev.Name}
	for _, s := range manifest.Severities {
		if s.Rank > sev.Rank {
			out = append(out, s.Name)
		}
	}
	for i := len(manifest.Severities) - 1; i >= 0; i-- {
		if s := manifest.Severities[i]; s.Rank < sev.Rank {
			out = append(out, s.Name)
		}
	}
	return out
}

func (e *Engine) dedupeWindow() time.Duration {
	if d := e.policy.Dedupe; d != nil && d.Window != "" {
		if w, err := time.ParseDuration(d.Window); err == nil && w > 0 {
			return w
		}
	}
	return DefaultDedupeWindow
}

func (e *Engine) rateLimited(ctx context.Context, key string, now time.Time) (bool, string, error) {
	r := e.policy.Rate
	if r == nil {
		return false, "", nil
	}
	for _, c := range []struct{ spec, key, label string }{{r.PerKey, key, "per_key"}, {r.Global, "", "global"}} {
		if c.spec == "" || (c.label == "per_key" && key == "") {
			continue
		}
		limit, per, err := manifest.ParseRate(c.spec)
		if err != nil {
			return false, "", err
		}
		n, err := e.Store.CountSent(ctx, c.key, now.Add(-per))
		if err != nil {
			return false, "", err
		}
		if n >= limit {
			return true, fmt.Sprintf("the %s rate limit %s is reached (%d sent)", c.label, c.spec, n), nil
		}
	}
	return false, "", nil
}

func (e *Engine) adapterFor(id string, n manifest.Notifier) Adapter {
	if a, ok := e.Adapters[id]; ok {
		return a
	}
	switch n.Kind {
	case manifest.NotifierNtfy:
		return &NtfyAdapter{Topic: n.Topic, Client: e.Client}
	case manifest.NotifierMQTT:
		return &MQTTAdapter{Topic: n.Topic, User: n.MQTTUser(e.Self), Payload: n.Payload, Self: e.Self}
	case manifest.NotifierMattermost:
		return &MattermostAdapter{Client: e.Client, Buttons: n.MattermostButtons(), Channel: n.Channel}
	case manifest.NotifierEmail:
		return &EmailAdapter{User: n.User, From: n.From, To: n.To, Self: e.Self}
	case manifest.NotifierApp:
		return &AppAdapter{To: n.To, Client: e.Client, At: e.now()}
	}
	return failAdapter{fmt.Errorf("the notifier kind %q is not built", n.Kind)}
}

type failAdapter struct{ err error }

func (a failAdapter) Send(context.Context, string, string, Message) error { return a.err }

// secretFor is the credential of a notifier; the bool is false when it names a secret this host does not have.
func (e *Engine) secretFor(n manifest.Notifier) (string, bool) {
	if n.Secret == "" {
		return "", true
	}
	e.credMu.RLock()
	defer e.credMu.RUnlock()
	v, ok := e.secrets[n.Secret]
	return v, ok
}

// deliver tries the route's steps in order. A step is a notifier, or a fallback group of notifiers tried in order until one takes the message; each
// notifier tries its endpoints in order. With "first" it stops at the first step that takes the message; with "all" it goes on through every step and
// the message counts as delivered when at least one took it, the error naming those that did not. A notifier that took it on some of its pages only
// (deliverVia) is named in the error either way.
func (e *Engine) deliver(ctx context.Context, m Message, r manifest.NotifyRoute) (attempts []state.NotifyAttempt, delivered bool, lastErr string) {
	var failed []string
	for _, step := range r.Notifiers {
		took, missed := false, ""
		for _, id := range step {
			at, ok, why := e.deliverVia(ctx, id, m)
			attempts = append(attempts, at...)
			if !ok || why != "" {
				why = id + ": " + why
				failed = append(failed, why)
			}
			if ok {
				took, missed = true, why
				break
			}
		}
		if took {
			delivered = true
			if r.Deliver != manifest.DeliverAll {
				return attempts, true, missed
			}
		}
	}
	if delivered {
		return attempts, true, strings.Join(failed, "; ") // under "all", or a group that fell back: delivered, but not everywhere first time
	}
	if len(failed) == 0 {
		failed = append(failed, "the route has no notifiers")
	}
	return attempts, false, strings.Join(failed, "; ")
}

// deliverVia sends m through one notifier and says whether it was taken and, if it was not, why. A notifier's endpoints are ways to the same place, tried in order until
// one takes the message, except an app notifier's: those are the copies of the status page, which each keep their own messages, so all are told at once. One that took it
// is enough, and why names the ones that did not.
func (e *Engine) deliverVia(ctx context.Context, id string, m Message) (attempts []state.NotifyAttempt, took bool, why string) {
	n, ok := e.notifiers[id]
	if !ok {
		return nil, false, "not declared"
	}
	secret, ok := e.secretFor(n)
	if !ok {
		return nil, false, fmt.Sprintf("this host has no secret %q", n.Secret)
	}
	a := e.adapterFor(id, n)
	record := func(ep string, err error) string {
		at := state.NotifyAttempt{At: e.now(), Notifier: id, Endpoint: ep, OK: err == nil}
		if err != nil {
			at.Error = e.redact(err.Error())
		}
		attempts = append(attempts, at)
		return at.Error
	}
	if n.Kind == manifest.NotifierApp && len(n.Endpoints) > 0 {
		if m.Relay { // the host that asked waits only so long, and must hear that one page has the message while another says nothing
			rctx, cancel := context.WithTimeout(ctx, e.relayTimeout())
			defer cancel()
			ctx = rctx
		}
		actx, cancel := attemptContext(ctx)
		defer cancel()
		var missed []string
		for i, err := range onEach(n.Endpoints, func(ep string) error { return a.Send(actx, ep, secret, m) }) {
			why := record(n.Endpoints[i], err)
			if err == nil {
				took = true
				continue
			}
			missed = append(missed, e.pageHost(n.Endpoints[i])+": "+why)
		}
		return attempts, took, strings.Join(missed, "; ")
	}
	why = "no endpoints"
	for _, ep := range n.Endpoints {
		if ctx.Err() != nil {
			return attempts, false, ctx.Err().Error()
		}
		actx, cancel := attemptContext(ctx)
		err := a.Send(actx, ep, secret, m)
		cancel()
		why = record(ep, err)
		if err == nil {
			return attempts, true, ""
		}
	}
	return attempts, false, why
}

// attemptContext bounds one try at one endpoint: attemptTimeout, but never more than half of the time that is left. A server that accepts the connection and then says
// nothing would otherwise use up the whole send, and the next endpoint, the next notifier and the other hosts would never get a turn.
func attemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	d := attemptTimeout
	if end, ok := ctx.Deadline(); ok {
		d = min(d, time.Until(end)/2)
	}
	return context.WithTimeout(ctx, d)
}

// CheckEntry is what Check found out about one endpoint.
type CheckEntry struct {
	Notifier string `json:"notifier"`
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
	Status   string `json:"status"` // "ok" (a probe was sent and taken), "configured" (nothing was sent), "fail"
	Error    string `json:"error,omitempty"`
}

// Check looks at every notifier of the manifest: that this host has its secret, and, when probe is true, that each endpoint takes a message (an info one,
// published quietly). Without probe nothing leaves the host, and an endpoint that looks right is "configured", not "ok".
func (e *Engine) Check(ctx context.Context, probe bool) []CheckEntry {
	ids := make([]string, 0, len(e.notifiers))
	for id := range e.notifiers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []CheckEntry
	for _, id := range ids {
		n := e.notifiers[id]
		secret, ok := e.secretFor(n)
		if !ok {
			out = append(out, CheckEntry{Notifier: id, Kind: n.Kind, Status: "fail", Error: fmt.Sprintf("this host has no secret %q", n.Secret)})
			continue
		}
		a := e.adapterFor(id, n)
		// an app notifier's message ends by itself, so that nothing of the check stays on the page
		msg := Message{ID: e.newID(), Source: e.Self, Severity: manifest.SeverityInfo, Title: "hermes notify check", Body: "hermes notify check from " + e.Self, Until: e.now().Add(probeFor)}
		for _, ep := range n.Endpoints {
			entry := CheckEntry{Notifier: id, Kind: n.Kind, Endpoint: ep, Status: "configured"}
			if probe {
				cctx, cancel := context.WithTimeout(ctx, attemptTimeout)
				err := a.Send(cctx, ep, secret, msg)
				cancel()
				if err != nil {
					entry.Status, entry.Error = "fail", e.redact(err.Error())
				} else {
					entry.Status = "ok"
				}
			}
			out = append(out, entry)
		}
	}
	return out
}
