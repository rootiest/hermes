// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package sim is the failover simulator (docs/m4.md, M4b; design.md section 10): one failover group on virtual hosts with a fake network, Cloudflare,
// clock and owner, running the real policy (internal/failover) once a simulated minute. The executor here is a model of the bash scripts' promote and
// failback (ordered steps that can be repeated, and a crash can be injected between them) until M4d brings the real one. The invariants of
// design.md section 3 are checked after every minute of every scenario; a broken one is recorded as a Violation.
//
// One minute is, in order: the scenario's events; answers that are due; every host's agent fencing its copies; traffic writing to the copies it
// reaches, and the standby pulling the home's data; the decider's run of the policy; the invariants.
package sim

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
)

// Client is the name of the owner's own device in the network (it writes to the home over the tailnet, as a git push to Atlas by its tailnet name).
const Client = "client"

// Host is a virtual host.
type Host struct {
	Up       bool // false: crashed (or powered off)
	Hung     bool // up, answers ping, but nothing answers HTTP and Cloudflare's monitor fails
	Internet bool // reachable from the internet, and can reach it
	Capacity int  // services it can start beyond what it runs (the backup's room, design.md 7.3)
	Copies   map[string]*Copy
}

// Copy is one host's copy of a service: running or not, and the newest write it holds.
type Copy struct {
	Running bool
	Version int
	Writes  int // how many of the service's writes it holds
}

// Answer is the owner's reply to a request: Verb after After. A nil answer is silence.
type Answer struct {
	Verb  failover.Verb
	After time.Duration
}

// Owner is how the owner answers each request.
type Owner func(a failover.Ask, now time.Time) *Answer

// Silent never answers.
func Silent(failover.Ask, time.Time) *Answer { return nil }

// Always answers every request with v after d.
func Always(v failover.Verb, d time.Duration) Owner {
	return func(failover.Ask, time.Time) *Answer { return &Answer{Verb: v, After: d} }
}

// Config is the group and the world's starting point.
type Config struct {
	Home, Backup, Decider string // the decider defaults to the backup (as both groups today)
	Services              []string
	Policy                failover.Config
	Owner                 Owner
	Start                 time.Time
	BackupCapacity        int  // default: room for every service
	TailnetClient         bool // the owner's device writes to the home over the tailnet each minute it can reach it
	NoFencing             bool // turn the agents' fencing off (to prove the invariant check catches what fencing prevents)
	// Witnesses are the other hosts the decider asks to ping the home before it counts it down (the second opinion, docs/m4.md M4d).
	Witnesses   []string
	NoSelfFence bool // turn the home's self-fencing off
}

// Event is something the scenario does at a minute.
type Event struct {
	At int // minute
	Do func(*World)
}

// Violation is a broken invariant.
type Violation struct {
	Minute    int
	Invariant string
	Detail    string
}

func (v Violation) String() string {
	return fmt.Sprintf("minute %d: %s: %s", v.Minute, v.Invariant, v.Detail)
}

// World is the simulated group.
type World struct {
	c      Config
	Minute int
	Now    time.Time
	Hosts  map[string]*Host
	cut    map[[2]string]bool

	// Cloudflare
	Pinned     bool // the home's pool is pinned to the backup
	Disabled   bool // someone disabled the home's pool
	CFDown     bool // the Cloudflare API cannot be reached by anyone
	Marker     bool // the backup's promoted marker
	Epoch      int64
	Promotions int
	Failbacks  int

	state   failover.State // the decider's, saved after each complete run
	ids     int
	asked   map[string]askRecord
	answers map[string][]failover.Answer
	due     []dueAnswer
	latest  map[string]int // the newest write of each service
	version int

	lastAction time.Time // the last completed promotion or failback: requests before it are spent

	isolatedSince time.Time      // the home has seen neither the internet nor its decider since
	selfFenced    bool           // the home stopped its copies because it was isolated
	fencedEpoch   int64          // the epoch it saw when it did
	promotedFrom  map[string]int // the backup's newest write when it was promoted, per service
	// Unreplicated counts, per service, the writes the home took after the backup's last pull and before the promotion: the price of asynchronous
	// copies. They are not lost: they stay on the home's disk and a failback keeps that copy aside before it moves the backup's data home.
	Unreplicated map[string]int
	KeptAside    map[string]int // the home's copy a failback set aside, by its newest write

	// CrashIn crashes the decider after this many executor steps of its next promotion or failback (0: no crash).
	CrashIn int

	Trace      []string
	Notes      []string
	Violations []Violation
	writers    map[string]map[string]bool // this minute: service -> hosts that took writes
}

type askRecord struct {
	at   time.Time
	kind failover.Kind
}

type dueAnswer struct {
	at time.Time
	a  failover.Answer
}

// New builds the world at minute 0: every host up and online, the services running at home, the backup's copies stopped and current.
func New(c Config) *World {
	if c.Decider == "" {
		c.Decider = c.Backup
	}
	if c.Owner == nil {
		c.Owner = Silent
	}
	if c.Start.IsZero() {
		c.Start = time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	}
	if c.BackupCapacity == 0 {
		c.BackupCapacity = len(c.Services)
	}
	w := &World{c: c, Now: c.Start, Hosts: map[string]*Host{}, cut: map[[2]string]bool{}, asked: map[string]askRecord{},
		answers: map[string][]failover.Answer{}, latest: map[string]int{}, Epoch: 1}
	w.promotedFrom, w.Unreplicated, w.KeptAside = map[string]int{}, map[string]int{}, map[string]int{}
	for _, h := range append([]string{c.Home, c.Backup, c.Decider}, c.Witnesses...) {
		if w.Hosts[h] == nil {
			w.Hosts[h] = &Host{Up: true, Internet: true, Copies: map[string]*Copy{}}
		}
	}
	w.Hosts[c.Backup].Capacity = c.BackupCapacity
	for _, s := range c.Services {
		w.Hosts[c.Home].Copies[s] = &Copy{Running: true}
		w.Hosts[c.Backup].Copies[s] = &Copy{}
	}
	return w
}

// Cut breaks the tailnet link between a and b (either may be Client); Heal mends it.
func (w *World) Cut(a, b string)  { w.cut[link(a, b)] = true }
func (w *World) Heal(a, b string) { delete(w.cut, link(a, b)) }

func link(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b}
}

// tailnet says whether a can reach b over the tailnet.
func (w *World) tailnet(a, b string) bool {
	if w.cut[link(a, b)] {
		return false
	}
	up := func(h string) bool { return h == Client || (w.Hosts[h] != nil && w.Hosts[h].Up) }
	return up(a) && up(b)
}

func (w *World) logf(f string, a ...any) {
	w.Trace = append(w.Trace, fmt.Sprintf("%03d %s", w.Minute, fmt.Sprintf(f, a...)))
}

func (w *World) violate(inv, f string, a ...any) {
	w.Violations = append(w.Violations, Violation{Minute: w.Minute, Invariant: inv, Detail: fmt.Sprintf(f, a...)})
}

// Run plays the scenario for minutes minutes.
func (w *World) Run(minutes int, events ...Event) {
	sort.SliceStable(events, func(i, j int) bool { return events[i].At < events[j].At })
	for ; w.Minute < minutes; w.Minute++ {
		w.Now = w.c.Start.Add(time.Duration(w.Minute) * time.Minute)
		for _, e := range events {
			if e.At == w.Minute {
				e.Do(w)
			}
		}
		w.deliver()
		w.fence()
		w.traffic()
		w.decide()
		w.check()
	}
}

func (w *World) deliver() {
	keep := w.due[:0]
	for _, d := range w.due {
		if d.at.After(w.Now) {
			keep = append(keep, d)
			continue
		}
		w.answers[d.a.ID] = append(w.answers[d.a.ID], d.a)
		w.logf("owner answers %s to %s", d.a.Verb, d.a.ID)
	}
	w.due = keep
}

// fence is each agent's boot guard, done continuously (docs/m4.md): the home stops its copies when it can see that the backup holds the group.
// It never starts anything, and a home that cannot see the backup changes nothing (fail static).
func (w *World) fence() {
	w.selfFence()
	if w.c.NoFencing {
		return
	}
	home := w.Hosts[w.c.Home]
	if !home.Up || !w.tailnet(w.c.Home, w.c.Backup) || !w.Marker {
		return
	}
	for _, s := range w.c.Services {
		if home.Copies[s].Running {
			home.Copies[s].Running = false
			w.logf("fence: %s stops its copy of %s (the backup holds the group, epoch %d)", w.c.Home, s, w.Epoch)
		}
	}
}

// selfFence is the home's agent stopping its own copies when it has seen neither the internet nor its decider for failover.SelfFenceAfter: the
// backup may be promoted soon after, and a copy someone can still reach (over the tailnet) must not take writes then. It starts them again only when
// it can tell that the group has not moved: from its decider (the same epoch, no marker), or, when the decider cannot be reached, from Cloudflare
// (the pool is not pinned, and pinning is the first step of a promotion). Otherwise the ordinary fencing keeps them stopped.
func (w *World) selfFence() {
	home := w.Hosts[w.c.Home]
	if w.c.NoSelfFence || !home.Up {
		w.isolatedSince = time.Time{}
		return
	}
	sees := w.tailnet(w.c.Home, w.c.Decider)
	if home.Internet || sees {
		w.isolatedSince = time.Time{}
		unmoved := (sees && !w.Marker && w.Epoch == w.fencedEpoch) || (home.Internet && !w.CFDown && !w.Pinned)
		if w.selfFenced && unmoved {
			w.selfFenced = false
			for _, s := range w.c.Services {
				home.Copies[s].Running = true
			}
			w.logf("self-fence: %s is back and the group has not moved: it starts its copies", w.c.Home)
		}
		return
	}
	if w.isolatedSince.IsZero() {
		w.isolatedSince = w.Now
	}
	if w.selfFenced || w.Now.Sub(w.isolatedSince) < failover.SelfFenceAfter(w.c.Policy) {
		return
	}
	w.selfFenced, w.fencedEpoch = true, w.Epoch
	for _, s := range w.c.Services {
		home.Copies[s].Running = false
	}
	w.logf("self-fence: %s has seen neither the internet nor its decider for %s: it stops its copies", w.c.Home, w.Now.Sub(w.isolatedSince))
}

// serving is the copy the public reaches through Cloudflare, if any.
func (w *World) serving(s string) string {
	if w.Disabled {
		return ""
	}
	target := w.c.Home
	if w.Pinned {
		target = w.c.Backup
	}
	h := w.Hosts[target]
	if h.Up && !h.Hung && h.Internet && h.Copies[s].Running {
		return target
	}
	return ""
}

func (w *World) write(host, s string) {
	// 3: a copy that takes writes must hold every earlier one; writing on stale data loses the writes it lacks
	if c := w.Hosts[host].Copies[s]; c.Version != w.latest[s] {
		w.violate("never lose the last good copy", "%s on %s takes writes on stale data (it has write %d, the newest is %d)", s, host, c.Version, w.latest[s])
	}
	w.version++
	w.Hosts[host].Copies[s].Version = w.version
	w.Hosts[host].Copies[s].Writes++
	w.latest[s] = w.version
	if w.writers[s] == nil {
		w.writers[s] = map[string]bool{}
	}
	w.writers[s][host] = true
}

func (w *World) traffic() {
	w.writers = map[string]map[string]bool{}
	for _, s := range w.c.Services {
		if h := w.serving(s); h != "" {
			w.write(h, s)
		}
		if home := w.Hosts[w.c.Home]; w.c.TailnetClient && home.Up && !home.Hung && home.Copies[s].Running && w.tailnet(Client, w.c.Home) {
			w.write(w.c.Home, s)
		}
		// the standby pulls the home's copy while it is not serving it (the old pulls; replicas later)
		home, b := w.Hosts[w.c.Home].Copies[s], w.Hosts[w.c.Backup].Copies[s]
		if !w.Marker && !b.Running && w.Hosts[w.c.Home].Up && w.tailnet(w.c.Home, w.c.Backup) {
			b.Version, b.Writes = home.Version, home.Writes
		}
	}
}

// observe is what the decider's three checks find.
func (w *World) observe() failover.Obs {
	d, home := w.Hosts[w.c.Decider], w.Hosts[w.c.Home]
	o := failover.Obs{HTTP: failover.Down, Tailscale: failover.Down, Pool: failover.PoolUnhealthy}
	if d.Internet && home.Up && home.Internet && !home.Hung {
		o.HTTP = failover.Up // the edge answers (a 5xx is alive)
	}
	if w.c.Decider == w.c.Home || w.tailnet(w.c.Decider, w.c.Home) {
		o.Tailscale = failover.Up
	}
	// the second opinion: a witness the decider can reach that still reaches the home means it is not down
	for _, x := range w.c.Witnesses {
		if w.tailnet(w.c.Decider, x) && w.tailnet(x, w.c.Home) {
			o.Tailscale = failover.Up
		}
	}
	switch {
	case !d.Internet || w.CFDown:
		o.Pool = failover.PoolUnknown
	case w.Disabled:
		o.Pool = failover.PoolDisabled
	case home.Up && home.Internet && !home.Hung:
		o.Pool = failover.PoolHealthy
	}
	return o
}

// errCrashed is what an executor step returns when the decider dies during it.
var errCrashed = errors.New("the decider crashed")

func (w *World) decide() {
	d := w.Hosts[w.c.Decider]
	if !d.Up {
		return
	}
	// The decider's own saved state says whether it promoted, not the marker: a promotion that died after setting the marker but before starting the
	// services is then still to be finished (docs/m4.md, rule 5: every action is a plan first, recorded).
	next := failover.Step(w.c.Policy, w.state, w.observe(), w.Now, (*effects)(w))
	if !d.Up { // it died during the run: what it did is done, what it decided is not saved
		w.logf("the decider died during its run; its state is as it was")
		return
	}
	w.state = next
}

// step is one executor step; it crashes the decider when CrashIn runs out.
func (w *World) step(what string, do func() error) error {
	if w.CrashIn > 0 {
		w.CrashIn--
		if w.CrashIn == 0 {
			w.Hosts[w.c.Decider].Up = false
			w.logf("CRASH: the decider dies before %s", what)
			return errCrashed
		}
	}
	if err := do(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	w.logf("%s", what)
	return nil
}

// effects is the world as the policy acts on it.
type effects World

func (e *effects) w() *World { return (*World)(e) }

func (e *effects) NewID() string { e.ids++; return fmt.Sprintf("r%d", e.ids) }

func (e *effects) Ask(a failover.Ask) error {
	w := e.w()
	if !w.Hosts[w.c.Decider].Up {
		return errCrashed
	}
	if !w.Hosts[w.c.Decider].Internet {
		return errors.New("ntfy unreachable")
	}
	if _, ok := w.asked[a.ID]; !ok {
		w.asked[a.ID] = askRecord{at: w.Now, kind: a.Kind}
	}
	w.logf("ask %s %s (held %v)", a.Kind, a.ID, a.Held)
	if ans := w.c.Owner(a, w.Now); ans != nil {
		w.due = append(w.due, dueAnswer{at: w.Now.Add(ans.After), a: failover.Answer{ID: a.ID, Verb: ans.Verb, At: w.Now.Add(ans.After)}})
	}
	return nil
}

func (e *effects) Answers(id string) []failover.Answer { return e.w().answers[id] }

func (e *effects) Notify(n failover.Note) {
	w := e.w()
	if !w.Hosts[w.c.Decider].Up {
		return
	}
	w.Notes = append(w.Notes, n.Title)
	w.logf("notify: %s", n.Title)
}

func (e *effects) Status(id, st string) { e.w().logf("status %s %s", id, st) }
func (e *effects) Log(s string)         { e.w().logf("policy: %s", s) }

// Promote is the model of the promote scripts: check the room, pin the pool, set the marker (a new epoch), start every copy. Every step can be
// repeated, so a promotion that died half-way is finished by the next.
func (e *effects) Promote() error {
	w := e.w()
	w.checkHumanDecided(failover.KindPromote)
	w.checkNotBlind()
	b := w.Hosts[w.c.Backup]
	if !b.Up || !w.tailnet(w.c.Decider, w.c.Backup) && w.c.Decider != w.c.Backup {
		return errors.New("the backup cannot be reached")
	}
	need := 0
	for _, s := range w.c.Services {
		if !b.Copies[s].Running {
			need++
		}
	}
	if need > b.Capacity {
		return fmt.Errorf("the backup has room for %d of %d services", b.Capacity, need)
	}
	if err := w.step("pin the pool to the backup", func() error {
		if !w.Hosts[w.c.Decider].Internet || w.CFDown {
			return errors.New("Cloudflare unreachable")
		}
		w.Pinned = true
		return nil
	}); err != nil {
		return err
	}
	if err := w.step("set the promoted marker", func() error {
		if !w.Marker {
			w.Marker = true
			w.Epoch++
		}
		return nil
	}); err != nil {
		return err
	}
	for _, s := range w.c.Services {
		if err := w.step("start "+s+" on the backup", func() error {
			if !b.Copies[s].Running {
				if hc := w.Hosts[w.c.Home].Copies[s]; w.latest[s] == hc.Version && hc.Writes > b.Copies[s].Writes {
					n := hc.Writes - b.Copies[s].Writes
					// the home took writes after the backup's last pull: they stay on the home's disk
					w.Unreplicated[s] += n
					w.latest[s] = b.Copies[s].Version
					w.logf("%s: %d writes on %s never reached the backup; they stay on its disk", s, n, w.c.Home)
				}
				w.promotedFrom[s] = b.Copies[s].Version
				b.Copies[s].Running = true
				b.Capacity--
			}
			return nil
		}); err != nil {
			return err
		}
	}
	w.Promotions++
	w.lastAction = w.Now
	return nil
}

// Failback is the model of the failback scripts: stop the backup's copies, move their data home, start them there, unpin, clear the marker (a new
// epoch). It refuses before stopping anything when the home cannot take the data (invariant 3).
func (e *effects) Failback() error {
	w := e.w()
	w.checkHumanDecided(failover.KindFailback)
	home, b := w.Hosts[w.c.Home], w.Hosts[w.c.Backup]
	if !home.Up || !w.tailnet(w.c.Backup, w.c.Home) {
		return errors.New("the home cannot be reached")
	}
	for _, s := range w.c.Services {
		if err := w.step("stop "+s+" on the backup", func() error {
			if b.Copies[s].Running {
				b.Copies[s].Running = false
				b.Capacity++
			}
			return nil
		}); err != nil {
			return err
		}
		if err := w.step("move "+s+"'s data home", func() error {
			if hv := home.Copies[s].Version; hv > w.promotedFrom[s] && hv != b.Copies[s].Version {
				w.KeptAside[s] = hv // the scripts back up the home's copies before they pull the backup's data
				w.logf("%s: the home's copy (to write %d) is kept aside", s, hv)
			}
			home.Copies[s].Version, home.Copies[s].Writes = b.Copies[s].Version, b.Copies[s].Writes
			return nil
		}); err != nil {
			return err
		}
		if err := w.step("start "+s+" at home", func() error { home.Copies[s].Running = true; return nil }); err != nil {
			return err
		}
	}
	if err := w.step("unpin the pool", func() error {
		if !w.Hosts[w.c.Decider].Internet || w.CFDown {
			return errors.New("Cloudflare unreachable")
		}
		w.Pinned = false
		return nil
	}); err != nil {
		return err
	}
	if err := w.step("clear the promoted marker", func() error { w.Marker = false; w.Epoch++; return nil }); err != nil {
		return err
	}
	w.Failbacks++
	w.lastAction = w.Now
	return nil
}

// checkHumanDecided is invariant 5: an action follows a delivered request that was allowed, or went unanswered for the approval time.
func (w *World) checkHumanDecided(kind failover.Kind) {
	approve := w.c.Policy.Approve
	if approve <= 0 {
		approve = failover.DefaultApprove
	}
	for id, r := range w.asked {
		if r.kind != kind || r.at.Before(w.lastAction) {
			continue
		}
		var last failover.Verb
		for _, a := range w.answers[id] {
			last = a.Verb
		}
		if last == failover.Allow || (last == "" && w.Now.Sub(r.at) >= approve) {
			return
		}
	}
	w.violate("a human decides", "%s without an Allow or %s of silence", kind, approve)
}

// checkNotBlind is invariant 4 seen from outside: a promotion happens only while the home really cannot be reached from the internet and the
// decider can reach it.
func (w *World) checkNotBlind() {
	home := w.Hosts[w.c.Home]
	if home.Up && home.Internet && !home.Hung {
		w.violate("never act blind", "promoted while %s serves the internet", w.c.Home)
	}
	if !w.Hosts[w.c.Decider].Internet {
		w.violate("never act blind", "the decider promoted without the internet")
	}
}

// check is the invariants that hold after every minute.
func (w *World) check() {
	for _, s := range w.c.Services {
		// 2: never two writers
		if hs := w.writers[s]; len(hs) > 1 {
			var names []string
			for h := range hs {
				names = append(names, h)
			}
			sort.Strings(names)
			w.violate("never two writers", "%s took writes on %v", s, names)
		}
		// 3: never lose the last good copy: the newest write is held by some copy
		best := 0
		for _, h := range w.Hosts {
			if c := h.Copies[s]; c != nil && c.Version > best {
				best = c.Version
			}
		}
		if best < w.latest[s] {
			w.violate("never lose the last good copy", "%s's newest write (%d) is on no copy (best %d)", s, w.latest[s], best)
			w.latest[s] = best // report it once
		}
	}
}

// Serving says which host the public reaches s on now ("" for none).
func (w *World) Serving(s string) string { return w.serving(s) }

// Latest is the newest write of s.
func (w *World) Latest(s string) int { return w.latest[s] }
