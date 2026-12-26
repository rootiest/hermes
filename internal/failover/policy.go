// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package failover is the failover policy (docs/rollout/failover.md, M4b): the state machine of rootiest-hub's deploy/failover/core.sh and its two watchers, so
// that Hermes, when it takes over from them, behaves exactly as they do. It does no IO of its own. Step is given the state, what the checks found and
// the time, and acts through Effects (asking the owner, promoting, failing back, notifying), whose results it needs before it goes on: a request that
// could not be delivered does not start the approval clock.
//
// The policy, for one group (a home and its backup):
//
//   - Down means all three checks agree (public HTTPS gets no response, tailscale ping fails, Cloudflare reports the home's pool unhealthy). A pool
//     someone disabled means a human is in charge: nothing is done. Cloudflare unreadable 10 runs in a row says the decider is blind, once an hour;
//     unreadable during an outage under way (the other two still failing) it changes nothing (hermes #94).
//   - Down for Request: the owner is asked (Allow, Reject). Unanswered, the request is sent again every Resend with the same id. Allow acts at once;
//     Reject holds, and asks again with a new id every Remind; no answer in Approve acts. Recovery first cancels the request. A promotion that
//     fails is tried again after a backoff (1, 2, 4, 8, then every 15 minutes) and said once, again on a new error or after an hour (hermes #94).
//   - A promotion that did not end (Hermes died in it) is settled first (left.go): finished when it only goes forward, undone once the home is seen.
//   - Promoted, the home healthy for Failback: the owner is asked about failback the same way. The home going down again cancels it. A failback that
//     fails keeps serving and waits for the next reminder; one that fails once the home has the data is tried again after the same backoff, with
//     nobody asked again, until the home serves (left.go).
package failover

import (
	"errors"
	"fmt"
	"time"
)

// Check is what one check found.
type Check int

const (
	Up Check = iota
	Down
	Unknown // the check could not be made (only Cloudflare's can be unknown)
)

// Pool is what Cloudflare says about the home's pool.
type Pool int

const (
	PoolHealthy Pool = iota
	PoolUnhealthy
	PoolUnknown  // unreadable (token, network)
	PoolDisabled // someone disabled it: a human is in charge
)

// Verb is an answer.
type Verb string

const (
	Allow  Verb = "allow"
	Reject Verb = "reject"
)

// Answer is one answer from any channel, for the request with this id.
type Answer struct {
	ID   string
	Verb Verb
	At   time.Time
}

// Obs is what the checks found this run. While promoted only HTTP and Tailscale are read.
type Obs struct {
	HTTP, Tailscale Check
	Pool            Pool
	// Opinion is what the witnesses said when the decider's own ping failed (the second opinion; empty when none was asked). The policy does not
	// read it: a witness that reaches the home has already made Tailscale Up.
	Opinion string
	// Edge is the witnesses' view of the home's check URL at its public address (docs/flip.md, step 4), when HasEdge; EdgeViews is each one's.
	// Beside a pool it is only recorded; a group with none decides on it (NoPool, below).
	Edge      Check
	EdgeViews string
	HasEdge   bool
	// Held is the group's hold file (hermes failover hold): a person is in charge, as with a pool someone disabled.
	Held bool
	// NoPool is a group without a pool: Pool is then the witnesses' view (Edge) read as a pool's health, so the policy is unchanged.
	NoPool bool
	// AskOnly, when set, says why a promotion must be allowed by a person (docs/rollout/second-backup.md, D2: a later backup's copy older than it may promote on
	// its own, "its copy is 47 min old"): the request says it, and no answer is never taken as yes.
	AskOnly string
	// Behind, with Held, says that it is held only because a decider before this one can act: a promotion of this host's own that stopped short is
	// still undone once the home is seen, since no other decider knows of it.
	Behind bool
	// Left is what a plan this host's state does not know the end of has left, and LeftWhy why that is unclear (LeftUnclear).
	Left    Left
	LeftWhy string
}

// Kind is what a request asks about.
type Kind string

const (
	KindPromote  Kind = "promote"
	KindFailback Kind = "failback"
)

// Ask is one request to the owner, sent to every channel.
type Ask struct {
	Kind  Kind
	ID    string
	Mins  int  // how long the home has been down (or healthy)
	Held  bool // a reminder after a Reject: it says it will not act on its own
	Title string
	Body  string
}

// Note is a notification that needs no answer.
type Note struct {
	Title, Body, Priority string
	Tags                  []string
}

// Request statuses told to Home Assistant, so it clears the notification.
const (
	StatusHeld         = "held"
	StatusPromoted     = "promoted"
	StatusFailbackDone = "failback-done"
	StatusCancelled    = "cancelled"
)

// ErrStopped is what an effect returns when Hermes stops before its plan has ended (or as it would begin): nothing failed, nothing is said, and the
// next start's run comes to the same decision and carries the plan on.
var ErrStopped = errors.New("Hermes is stopping: the plan is carried on at the next start")

// Effects is everything the policy does to the world.
type Effects interface {
	NewID() string
	// Ask sends a request to every channel; nil when at least one took it.
	Ask(Ask) error
	// Answers are the answers heard on every channel for the request with this id.
	Answers(id string) []Answer
	Promote() error
	Failback() error
	// Abandon undoes what stands of the group's last plan of a kind (Obs.Left was LeftShort).
	Abandon(Kind) error
	Notify(Note)
	Status(id, status string)
	Log(string)
}

// Config names the group and holds the timings (zero ones take the defaults of core.sh).
type Config struct {
	Group, Home, Backup                        string
	What                                       string // what moves, for the messages: "the support desk"
	Request, Approve, Remind, Failback, Resend time.Duration
}

// Defaults are core.sh's.
const (
	DefaultRequest  = 3 * time.Minute
	DefaultApprove  = 30 * time.Minute
	DefaultRemind   = 60 * time.Minute
	DefaultFailback = 5 * time.Minute
	DefaultResend   = 5 * time.Minute
	// BlindAfter Cloudflare checks that could not be made in a row, the decider says it is blind, at most once per BlindEvery.
	BlindAfter = 10
	BlindEvery = time.Hour
)

func (c Config) withDefaults() Config {
	for _, d := range []struct {
		v   *time.Duration
		def time.Duration
	}{{&c.Request, DefaultRequest}, {&c.Approve, DefaultApprove}, {&c.Remind, DefaultRemind}, {&c.Failback, DefaultFailback}, {&c.Resend, DefaultResend}} {
		if *d.v <= 0 {
			*d.v = d.def
		}
	}
	return c
}

// Request is an open request to the owner.
type Request struct {
	ID       string
	At       time.Time // when this id was first delivered: the approval clock
	Sent     time.Time // when it was last delivered
	Rejected bool      // held: it never acts on its own, and asks again every Remind
	Remind   time.Time // when it was last held or asked again
	// Ignore: answers at or before this time do not count. A delivered request counts answers from a second before it; a failed failback ignores
	// the answer that started it, so that it waits for the next reminder instead of trying again every run.
	Ignore time.Time
}

// State is the policy's memory for one group, kept between runs.
type State struct {
	Promoted  bool
	DownSince time.Time // the home has been down by all three checks since (zero: it is not)
	Promote   *Request
	UpSince   time.Time // promoted, the home has answered since
	Failback  *Request
	CFFails   int       // Cloudflare checks that could not be made, in a row
	BlindAt   time.Time // when the decider last said it is blind
	// A promotion that failed is tried again after a backoff, and said once (hermes #94): Fails in a row, the next try not before Retry, and the
	// last "failover blocked" notice (when, and for which error).
	PromoteFails int       `json:",omitempty"`
	PromoteRetry time.Time `json:",omitzero"`
	BlockedAt    time.Time `json:",omitzero"`
	BlockedErr   string    `json:",omitempty"`
	// Undo is the undo of a plan that was cut short, tried again while it fails; Finish a failback the home has the data of.
	Undo   Retry `json:",omitzero"`
	Finish Retry `json:",omitzero"`
}

// Step is one run of the watcher. The state it is given is not changed: a run that dies half-way leaves the caller's copy as it was.
func Step(c Config, s State, o Obs, now time.Time, fx Effects) State {
	for _, r := range []**Request{&s.Promote, &s.Failback} {
		if *r != nil {
			cp := **r
			*r = &cp
		}
	}
	m := &machine{c: c.withDefaults(), s: s, now: now, fx: fx}
	m.step(o)
	return m.s
}

type machine struct {
	c       Config
	s       State
	now     time.Time
	fx      Effects
	askOnly string // this run's Obs.AskOnly
}

func (m *machine) logf(f string, a ...any) { m.fx.Log(fmt.Sprintf(f, a...)) }

func mins(d time.Duration) int { return int(d / time.Minute) }

func (m *machine) step(o Obs) {
	m.askOnly = o.AskOnly
	if o.Held {
		// a person is in charge (hermes failover hold): nothing is started, asked or counted, promoted or not, as with a pool someone disabled
		if m.s.Promoted {
			m.clearFailback()
		} else {
			m.clearPromote()
			if o.Behind && o.seen() && (o.Left == LeftNothing || o.Left == LeftShort || o.Left == LeftUnclear) {
				m.settlePromotion(o)
			}
		}
		return
	}
	if m.s.Promoted {
		// the pool is pinned on purpose, so Cloudflare's view is irrelevant: watch for the home coming back
		if up := o.HTTP == Up && o.Tailscale == Up; !m.settleFailback(o, up) {
			m.stepPromoted(up)
		}
		return
	}
	if o.Pool == PoolUnknown {
		m.s.CFFails++
		if m.s.CFFails >= BlindAfter && (m.s.BlindAt.IsZero() || m.now.Sub(m.s.BlindAt) >= BlindEvery) {
			m.s.BlindAt = m.now
			body := fmt.Sprintf("The Cloudflare pool check has failed %d runs in a row (token revoked, expired or IP filtered?). "+
				"Automatic failover of %s cannot fire until fixed.", m.s.CFFails, m.c.What)
			if o.NoPool {
				body = fmt.Sprintf("No witness has answered for %d runs in a row (their Hermes down, or the tailnet?). Automatic failover of %s "+
					"cannot fire until one does.", m.s.CFFails, m.c.What)
			}
			m.fx.Notify(Note{Title: m.c.Backup + " watcher is blind", Priority: "default", Body: body})
		}
	} else {
		m.s.CFFails = 0
	}
	if o.Pool == PoolDisabled {
		m.clearPromote()
		return
	}
	if m.settlePromotion(o) {
		return
	}
	cf := Up
	switch o.Pool {
	case PoolUnhealthy:
		cf = Down
	case PoolUnknown:
		cf = Unknown
	}
	m.stepWatching(o.HTTP, o.Tailscale, cf)
}

func (m *machine) clearPromote() { m.s.clearPromote() }

func (s *State) clearPromote() {
	s.DownSince, s.Promote = time.Time{}, nil
	s.PromoteFails, s.PromoteRetry, s.BlockedAt, s.BlockedErr = 0, time.Time{}, time.Time{}, ""
}
func (m *machine) clearFailback() { m.s.UpSince, m.s.Failback = time.Time{}, nil }

func (m *machine) stepWatching(h, t, c Check) {
	// an outage under way is not ended by a Cloudflare check that could not be made while the other two still fail: no new information (hermes
	// #94; core.sh ended it, so a token problem during a real outage started the clock over). It never starts one.
	if h == Down && t == Down && (c == Down || (c == Unknown && !m.s.DownSince.IsZero())) {
		if m.s.DownSince.IsZero() {
			m.s.DownSince = m.now
			m.logf("%s down by all 3 checks; asking after %d min", m.c.Home, mins(m.c.Request))
		}
		down := m.now.Sub(m.s.DownSince)
		if m.s.Promote != nil || down >= m.c.Request {
			m.ask(&m.s.Promote, KindPromote, mins(down), m.promote)
		}
		return
	}
	// anything else is not an outage: one of the checks answers, or Cloudflare could not be asked and no outage was under way (as core.sh)
	if m.s.DownSince.IsZero() {
		return
	}
	n := mins(m.now.Sub(m.s.DownSince))
	m.logf("%s recovered before promotion (http=%s tailscale=%s cloudflare=%s)", m.c.Home, h, t, c)
	if r := m.s.Promote; r != nil {
		m.fx.Status(r.ID, StatusCancelled)
		m.fx.Notify(Note{Title: m.c.Home + " recovered", Priority: "default", Tags: []string{"white_check_mark"},
			Body: fmt.Sprintf("%s answers again after %d min; the failover request is cancelled and nothing was promoted.", m.c.Home, n)})
	}
	m.clearPromote()
}

func (m *machine) stepPromoted(up bool) {
	if !up {
		if !m.s.UpSince.IsZero() {
			m.logf("%s went down again before failback", m.c.Home)
			m.clearFailback()
		}
		return
	}
	if m.s.UpSince.IsZero() {
		m.s.UpSince = m.now
		m.logf("%s answers again; asking about failback after %d min", m.c.Home, mins(m.c.Failback))
	}
	healthy := m.now.Sub(m.s.UpSince)
	if m.s.Failback != nil || healthy >= m.c.Failback {
		m.ask(&m.s.Failback, KindFailback, mins(healthy), m.failback)
	}
}

// answer is the newest answer to r, from any channel; on a tie Reject wins (core.sh sorts "<time> <verb>" lines and takes the last).
func (m *machine) answer(r *Request) Verb {
	var best Answer
	for _, a := range m.fx.Answers(r.ID) {
		if a.ID != r.ID || !a.At.After(r.Ignore) || (a.Verb != Allow && a.Verb != Reject) {
			continue
		}
		if best.Verb == "" || a.At.After(best.At) || (a.At.Equal(best.At) && a.Verb == Reject) {
			best = a
		}
	}
	return best.Verb
}

// ask sends the request once, then honours the answer or the timeout (core.sh's ask_cycle).
func (m *machine) ask(slot **Request, kind Kind, n int, act func(why string, n int)) {
	if *slot == nil {
		id := m.fx.NewID()
		if err := m.fx.Ask(m.request(kind, id, n, false)); err != nil {
			m.logf("could not deliver the %s request (%v); retrying next run", kind, err)
			return
		}
		*slot = &Request{ID: id, At: m.now, Sent: m.now, Ignore: m.now.Add(-2 * time.Second)}
		if kind == KindPromote && m.askOnly != "" {
			m.logf("asked the owner (%s request %s); never automatic: %s", kind, id, m.askOnly)
		} else {
			m.logf("asked the owner (%s request %s); automatic in %d min without an answer", kind, id, mins(m.c.Approve))
		}
	}
	r := *slot
	switch m.answer(r) {
	case Allow:
		act("you allowed it", n)
		return
	case Reject:
		if !r.Rejected {
			r.Rejected, r.Remind = true, m.now
			m.logf("owner rejected %s request %s; holding", kind, r.ID)
			m.fx.Status(r.ID, StatusHeld)
			m.fx.Notify(Note{Title: string(kind) + " held", Priority: "default", Tags: []string{"pause_button"},
				Body: fmt.Sprintf("%s will not act on its own. You will be asked again in %d min while it still applies.", m.c.Backup, mins(m.c.Remind))})
		}
	}
	switch {
	case r.Rejected:
		if m.now.Sub(r.Remind) >= m.c.Remind {
			id := m.fx.NewID()
			if m.fx.Ask(m.request(kind, id, n, true)) == nil {
				r.ID, r.At, r.Sent, r.Remind, r.Ignore = id, m.now, m.now, m.now, m.now.Add(-2*time.Second)
			}
		}
	case m.now.Sub(r.At) >= m.c.Approve && (kind != KindPromote || m.askOnly == ""):
		act(fmt.Sprintf("no answer in %d min", mins(m.c.Approve)), n)
	case m.now.Sub(r.Sent) >= m.c.Resend:
		// still no answer: say it again (same id) in case the first copy never reached a connected client
		if m.fx.Ask(m.request(kind, r.ID, n, false)) == nil {
			r.Sent = m.now
			m.logf("no answer yet; re-sent %s request %s", kind, r.ID)
		}
	}
}

// request is the text of a request, shared by every channel (core.sh's request_text).
func (m *machine) request(kind Kind, id string, n int, held bool) Ask {
	a := Ask{Kind: kind, ID: id, Mins: n, Held: held}
	approve := mins(m.c.Approve)
	if kind == KindFailback {
		a.Title = fmt.Sprintf("%s is back: move %s home?", m.c.Home, m.c.What)
		a.Body = fmt.Sprintf("%s has been healthy for %d min. %s will copy the newest data back and return traffic, with a short interruption of %s, "+
			"automatically in %d min unless you answer. Request %s.", m.c.Home, n, m.c.Backup, m.c.What, approve, id)
	} else {
		a.Title = fmt.Sprintf("%s is down: allow failover?", m.c.Home)
		a.Body = fmt.Sprintf("%s has been unreachable for %d min (all 3 checks agree). %s will pin DNS and take over %s automatically in %d min "+
			"unless you answer. Request %s.", m.c.Home, n, m.c.Backup, m.c.What, approve, id)
		if m.askOnly != "" {
			a.Body = fmt.Sprintf("%s has been unreachable for %d min (all 3 checks agree). %s can take over %s, but %s: it will not act on its own. "+
				"Allow it? Request %s.", m.c.Home, n, m.c.Backup, m.c.What, m.askOnly, id)
		}
	}
	if held {
		a.Body = fmt.Sprintf("Still waiting on this decision after %d min; held at your request. It will not act on its own. Allow it now? Request %s.", n, id)
	}
	return a
}

// promoteBackoff is how long a failed promotion waits before the next try: 1, 2, 4, 8 minutes, then every 15 (hermes #94).
func promoteBackoff(fails int) time.Duration {
	d := time.Minute
	for i := 1; i < fails && d < 15*time.Minute; i++ {
		d *= 2
	}
	return min(d, 15*time.Minute)
}

// BlockedEvery is how often a promotion that keeps failing with the same error is said again.
const BlockedEvery = time.Hour

func (m *machine) promote(why string, n int) {
	if m.now.Before(m.s.PromoteRetry) {
		return // a failed promotion waits out its backoff; the request stands
	}
	m.logf("down %d min: promoting (%s)", n, why)
	err := m.fx.Promote()
	if errors.Is(err, ErrStopped) {
		m.logf("promotion: %v", err)
		return
	}
	if err != nil {
		m.blocked(err, fmt.Sprintf("%s has been down %d min but promotion failed", m.c.Home, n))
		return
	}
	m.tookOver(fmt.Sprintf("%s was down %d min (%s). %s now runs on %s. You will be asked before it moves home.", m.c.Home, n, why, m.c.What, m.c.Backup))
}

// blocked notes a promotion that failed: the request stands, so it is tried again, after a backoff (hermes #94; core.sh tried every run, with a
// notice each time). what begins the notice.
func (m *machine) blocked(err error, what string) {
	m.s.PromoteFails++
	wait := promoteBackoff(m.s.PromoteFails)
	m.s.PromoteRetry = m.now.Add(wait)
	m.logf("promotion failed (%d in a row): %v; trying again in %d min", m.s.PromoteFails, err, mins(wait))
	if e := err.Error(); m.s.PromoteFails == 1 || e != m.s.BlockedErr || m.now.Sub(m.s.BlockedAt) >= BlockedEvery {
		m.s.BlockedAt, m.s.BlockedErr = m.now, e
		m.fx.Notify(Note{Title: m.c.Backup + " failover blocked", Priority: "high", Tags: []string{"warning"},
			Body: fmt.Sprintf("%s: %v. Hermes tries again by itself (next in %d min; you are told again if the error changes, or in an hour).", what, err, mins(wait))})
	}
}

// tookOver makes the group promoted, and says so.
func (m *machine) tookOver(body string) {
	if r := m.s.Promote; r != nil {
		m.fx.Status(r.ID, StatusPromoted)
	}
	m.clearPromote()
	m.s.Promoted, m.s.Undo = true, Retry{}
	m.fx.Notify(Note{Title: fmt.Sprintf("%s took over %s", m.c.Backup, m.c.What), Priority: "high", Tags: []string{"white_check_mark"}, Body: body})
}

func (m *machine) failback(why string, n int) {
	m.logf("healthy %d min: failing back (%s)", n, why)
	m.fx.Notify(Note{Title: "Moving " + m.c.What + " back to " + m.c.Home, Priority: "default", Tags: []string{"arrows_counterclockwise"},
		Body: fmt.Sprintf("Starting now (%s). Expect a short interruption.", why)})
	err := m.fx.Failback()
	if errors.Is(err, ErrStopped) {
		m.logf("failback: %v", err)
		return
	}
	if err != nil {
		m.failbackFailed(err)
		return
	}
	m.wentHome(fmt.Sprintf("Failback complete (%s).", why))
}

func (c Check) String() string {
	switch c {
	case Up:
		return "up"
	case Down:
		return "down"
	}
	return "unknown"
}

// Channel is one way of asking the owner (ntfy buttons, Home Assistant through MQTT).
type Channel interface {
	Send(Ask) error
	Answers(id string) []Answer
}

// Channels asks on every channel and hears from every one (core.sh's send_request and latest_reply): a request is delivered when one channel took
// it, and the newest answer from any of them counts.
type Channels []Channel

// Ask sends to every channel; nil when one took it.
func (cs Channels) Ask(a Ask) error {
	var errs []error
	took := false
	for _, c := range cs {
		if err := c.Send(a); err != nil {
			errs = append(errs, err)
		} else {
			took = true
		}
	}
	switch {
	case took:
		return nil
	case len(errs) == 0:
		return errors.New("no channel to ask on")
	}
	return errors.Join(errs...)
}

// Answers are every channel's answers for id.
func (cs Channels) Answers(id string) []Answer {
	var out []Answer
	for _, c := range cs {
		out = append(out, c.Answers(id)...)
	}
	return out
}

// SelfFenceMargin is how much earlier than the earliest promotion an isolated home stops its own copies (docs/rollout/failover.md, M4d).
const SelfFenceMargin = time.Minute

// SelfFenceAfter is how long a home may see neither the internet nor its decider before it stops its own copies of the group. It is derived from
// the request delay, so that it always comes first: the backup cannot be promoted before the home has been down Request, and the home has stopped
// SelfFenceMargin before that (never less than zero).
func SelfFenceAfter(c Config) time.Duration {
	if d := c.withDefaults().Request - SelfFenceMargin; d > 0 {
		return d
	}
	return 0
}
