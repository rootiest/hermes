// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package sim is the failover simulator (docs/rollout/failover.md, M4b; design.md section 11): one failover group on virtual hosts with a fake network, Cloudflare,
// clock and owner, running the real policy (internal/failover) once a simulated minute. The executor here is a model of the bash scripts' promote and
// failback (ordered steps that can be repeated, and a crash can be injected between them) until M4d brings the real one. The invariants of
// design.md section 3 are checked after every minute of every scenario; a broken one is recorded as a Violation.
//
// One minute is, in order: the scenario's events; answers that are due; every host's agent fencing its copies; traffic writing to the copies it
// reaches, and the standby pulling the home's data; the decider's run of the policy; the invariants.
package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/selffence"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Client is the name of the owner's own device in the network (it writes to the home over the tailnet, as a git push to Atlas by its tailnet name).
const Client = "client"

// Host is a virtual host.
type Host struct {
	Up       bool // false: crashed (or powered off)
	Hung     bool // up, answers ping, but nothing answers HTTP and Cloudflare's monitor fails
	Internet bool // reachable from the internet, and can reach it
	NoHermes bool // up, and answers ping, but its Hermes is down: it decides, fences and answers nothing
	NotTaken bool // the group is not taken over on it: its Hermes answers, and decides nothing
	Capacity int  // services it can start beyond what it runs (the backup's room, design.md 7.3)
	Copies   map[string]*Copy
}

// Copy is one host's copy of a service: running or not, and the newest write it holds.
type Copy struct {
	Running bool
	Started time.Time // when it was last started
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
	// Later are the group's backups after Backup, in order (docs/rollout/second-backup.md): each keeps a current copy, sent while the home is up and the group is at
	// home, and each is a decider after Decider, judging a promotion only while every decider before it cannot act (failover.Tier).
	Later          []string
	Services       []string
	Policy         failover.Config
	Owner          Owner
	Start          time.Time
	BackupCapacity int  // default: room for every service
	TailnetClient  bool // the owner's device writes to the home over the tailnet each minute it can reach it
	NoFencing      bool // turn the agents' fencing off (to prove the invariant check catches what fencing prevents)
	// Witnesses are the other hosts the decider asks to ping the home before it counts it down (the second opinion, docs/rollout/failover.md M4d).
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

	// Public DNS and the witnesses (docs/flip.md: no Cloudflare load balancer since hermes #175)
	Target        string // the host the group's target name points at: the home, or the backup a promotion pointed it at
	DNSDown       bool   // Cloudflare's DNS API cannot be reached by anyone: no plan can point the target, and no one can read it
	WitnessesDown bool   // no witness answers the decider (their Hermes down, or the tailnet): the third check is unknown
	Marker        bool   // a backup has the group's promoted marker: the group is promoted
	Epoch         int64
	Promotions    int
	Failbacks     int

	deciders []*decider // in the group's order: Decider, then Later
	ids      int
	asked    map[string]askRecord
	answers  map[string][]failover.Answer
	due      []dueAnswer
	latest   map[string]int // the newest write of each service
	version  int

	lastAction time.Time // the last completed promotion or failback: requests before it are spent

	selfFenceSt  selffence.State      // the home's self-fence
	owner        string               // the backup that holds the group ("" at home): the newest marker
	pulledAt     map[string]time.Time // when each backup's copy was last sent from the home
	promotedFrom map[string]int       // the promoted backup's newest write when it was promoted, per service
	// Unreplicated counts, per service, the writes the home took after the backup's last pull and before the promotion: the price of asynchronous
	// copies. They are not lost: they stay on the home's disk and a failback keeps that copy aside before it moves the backup's data home.
	Unreplicated map[string]int
	KeptAside    map[string]int // the home's copy a failback set aside, by its newest write

	// CrashIn crashes the decider before the CrashIn-th step its executor runs next (0: no crash), the end of a plan counting as one: it is done and
	// the policy's state is not saved; FailIn fails the decider's FailIn-th step once,
	// HomeFailIn the home's receive's (plans.go).
	CrashIn, FailIn, HomeFailIn int
	// FailUndo fails that many undos of the decider's plans, the next ones.
	FailUndo int
	// CrashUndo crashes the decider in the CrashUndo-th undo of its plans, before it has done anything or, with UndoDone, once it is done and not recorded.
	CrashUndo int
	UndoDone  bool
	// StopIn stops the decider's Hermes (a deploy: its plans' context is cancelled) as the StopIn-th step begins; it is back the next minute.
	StopIn   int
	stopPlan context.CancelFunc // stops the decider's plan in progress
	// BrokenStep makes every start step of the decider's plans whose name contains it fail, until it is cleared (a service that cannot start: its image
	// is missing); brokenLogged keeps the trace to one line a minute.
	BrokenStep   string
	brokenLogged int

	plans *plans

	Trace      []string
	Notes      []string
	Violations []Violation
	writers    map[string]map[string]bool // this minute: service -> hosts that took writes
}

type askRecord struct {
	at   time.Time
	kind failover.Kind
	by   string // the decider that asked
}

// decider is one host of the group's deciders: its policy's state and the machinery its plans run on.
type decider struct {
	host   string // the decider, and the backup its plans run on (the first decider's is Config.Backup)
	backup string
	cfg    failover.Config
	state  failover.State // saved after each complete run
	down   bool           // seen down at its last turn: what it kept in memory is gone when it returns
	db     *state.DB
	steps  *executor.Steps
	lender *replicate.Lender
	lend   string // the lending window's directory
	// words are what it last heard of each backup's marker (its own read from its file, the others' when it reaches them): a marker set while a
	// backup cannot be reached is not known to it (docs/rollout/second-backup.md, D3)
	words map[string]markerWord
	saved time.Time // when its state was last saved
	// owner, epoch and since are its own record of the placement (placement.Derive); skew is how far its clock is ahead of the home's
	owner string
	epoch int64
	since time.Time
	skew  time.Duration
	// silent is when each decider before it was first found with a silent Hermes, at every run since
	silent map[string]time.Time
	// startHome says that a promotion was undone under whose marker the home's fence may have stopped its copies: the home is asked to start them
	startHome bool
	// finishing: the plan this run carries on was decided before, so the checks of a decision do not apply to it
	finishing bool
	// hold is its hold file (hermes failover hold, docs/rollout/second-backup.md "A hold on every decider"): it survives a restart
	hold failover.HoldWord
}

// markerWord is a backup's marker as last heard: there (and not superseded), and since when.
type markerWord struct {
	present bool
	since   time.Time
}

// heardOwner is the owner as d's words say: the newest marker, a tie going to the earlier backup; "" for at home.
func (w *World) heardOwner(d *decider) string {
	owner, newest := "", time.Time{}
	for _, b := range w.backups() {
		if mw := d.words[b]; mw.present && (owner == "" || mw.since.After(newest)) {
			owner, newest = b, mw.since
		}
	}
	return owner
}

// hear updates d's words of every backup it reaches now.
func (w *World) hear(d *decider) {
	for _, o := range w.deciders {
		if o.backup == d.backup || w.reaches(d.host, o.backup) && !w.Hosts[o.backup].NoHermes {
			present, since := w.markerOn(o)
			d.words[o.backup] = markerWord{present, since}
		}
	}
	if owner := cmp.Or(w.heardOwner(d), w.c.Home); owner != d.owner {
		d.owner, d.epoch, d.since = owner, d.epoch+1, w.Now.Add(d.skew)
	}
}

// Hold is a person running hermes failover hold on decider host: its hold file is written, and each other decider it reaches takes it.
func (w *World) Hold(host, why string) {
	w.tellHold(host, failover.HoldWord{Held: true, Why: why, At: w.Now, By: host})
}

// Release is hermes failover release on decider host: its hold file is removed, and each other decider it reaches removes its own.
func (w *World) Release(host string) { w.tellHold(host, failover.HoldWord{}) }

func (w *World) tellHold(host string, word failover.HoldWord) {
	what := map[bool]string{true: "hold", false: "release"}[word.Held]
	for _, d := range w.deciders {
		switch {
		case d.host == host:
			d.hold = word
			w.logf("%s: %s %s", what, host, map[bool]string{true: "holds the group: " + word.Why, false: "releases the group"}[word.Held])
		case w.tailnet(host, d.host):
			d.hold = word
			w.logf("%s: %s takes it", what, d.host)
		default:
			w.logf("%s: %s does not take it", what, d.host)
		}
	}
}

// syncHold is d's runner hearing the other deciders' holds over the tailnet, holding as it last heard them (failover.SyncHold).
func (w *World) syncHold(d *decider) {
	heard := map[string]failover.HoldWord{}
	for _, o := range w.deciders {
		if o != d && w.tailnet(d.host, o.host) {
			heard[o.host] = o.hold
		}
	}
	var change string
	if d.hold, change = failover.SyncHold(d.host, d.hold, heard); change != "" {
		w.logf("hold: %s: %s", d.host, change)
	}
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
		answers: map[string][]failover.Answer{}, latest: map[string]int{}, Epoch: 1, pulledAt: map[string]time.Time{}, Target: c.Home}
	w.promotedFrom, w.Unreplicated, w.KeptAside = map[string]int{}, map[string]int{}, map[string]int{}
	for _, h := range append(append([]string{c.Home, c.Backup, c.Decider}, c.Later...), c.Witnesses...) {
		if w.Hosts[h] == nil {
			w.Hosts[h] = &Host{Up: true, Internet: true, Copies: map[string]*Copy{}}
		}
	}
	w.Hosts[c.Backup].Capacity = c.BackupCapacity
	for _, b := range c.Later {
		w.Hosts[b].Capacity = len(c.Services)
	}
	for _, s := range c.Services {
		w.Hosts[c.Home].Copies[s] = &Copy{Running: true}
		w.Hosts[c.Backup].Copies[s] = &Copy{}
		for _, b := range c.Later {
			w.Hosts[b].Copies[s] = &Copy{}
		}
	}
	w.setupPlans()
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

// fence is each agent's boot guard, done continuously (docs/rollout/failover.md): the home stops its copies when it can see that the backup holds the group.
// It never starts anything, and a home that cannot see the backup changes nothing (fail static).
func (w *World) fence() {
	w.selfFence()
	if w.c.NoFencing {
		return
	}
	w.backupFence()
	home := w.Hosts[w.c.Home]
	if !home.Up {
		return
	}
	// the daemon's own policy (internal/fence), on the simulator's facts: the backup is heard when the tailnet reaches it, and a home whose receive of
	// this promotion's data is done holds the group again (docs/rollout/failover.md, E4c). The minute is the simulator's tick, so nothing needs to settle.
	facts := fence.Facts{Promoted: w.Marker, Owner: w.owner, Now: w.Now, Since: w.Now, ReceiveHolds: w.plans.receivedEpoch == w.Epoch}
	if w.Marker && w.tailnet(w.c.Home, w.owner) && !w.Hosts[w.owner].NoHermes {
		facts.Heard = w.Now
	}
	if !fence.Decide(facts, fence.Params{FreshFor: time.Minute}).Stop || fence.Spare(w.owner, w.said(w.owner), nil) != "" {
		return
	}
	for _, s := range w.c.Services {
		if home.Copies[s].Running {
			home.Copies[s].Running = false
			w.logf("fence: %s stops its copy of %s (the backup holds the group, epoch %d)", w.c.Home, s, w.Epoch)
		}
	}
}

// said is what a backup answers a fence that asks it right before a stop: its marker, and whether any of its copies runs.
func (w *World) said(host string) fence.Said {
	s := fence.Said{Copies: fence.CopiesStopped}
	for _, d := range w.deciders {
		if d.backup == host {
			s.Marker, _ = w.markerOn(d)
		}
	}
	for _, c := range w.Hosts[host].Copies {
		if c.Running {
			s.Copies = fence.CopiesRun
		}
	}
	return s
}

// backupFence is each backup's fence of a group with two (docs/rollout/second-backup.md, D3), the daemon's policy (fence.DecideBackup): a backup whose own promotion
// another backup's newer one superseded, back, stops its copies and marks its marker superseded, and fails the promotion plan a crash left running.
func (w *World) backupFence() {
	if len(w.deciders) < 2 {
		return
	}
	for _, d := range w.deciders {
		h := w.Hosts[d.backup]
		if !h.Up || h.NoHermes {
			continue
		}
		w.hear(d)
		own, _ := w.markerOn(d)
		f := fence.BackupFacts{Own: own, Owner: w.heardOwner(d), Now: w.Now, Since: w.Now}
		if f.Owner != "" && w.reaches(d.backup, f.Owner) && !w.Hosts[f.Owner].NoHermes {
			f.Heard = w.Now
		}
		if !fence.DecideBackup(f, d.backup, w.c.Home, fence.Params{FreshFor: time.Minute}).Stop || fence.Spare(f.Owner, w.said(f.Owner), nil) != "" {
			continue
		}
		for _, s := range w.c.Services {
			if c := h.Copies[s]; c.Running {
				c.Running = false
				h.Capacity++
			}
		}
		if err := executor.Supersede(filepath.Join(d.steps.Home, w.plans.marker), f.Owner, w.Now); err != nil {
			panic(err)
		}
		if pl, _ := d.db.RunningPlan(context.Background(), w.plans.group); pl != nil && pl.Kind == "promote" {
			_ = d.db.UpdatePlan(context.Background(), pl.ID, pl.Done, state.PlanFailed, "superseded by "+f.Owner, w.Now)
		}
		w.Notes = append(w.Notes, fmt.Sprintf("%s's promotion was superseded by %s's", d.backup, f.Owner))
		w.logf("fence: %s's promotion is superseded by %s's: it stops its copies and marks its marker superseded", d.backup, f.Owner)
		w.syncMarker()
	}
}

// selfFence is the home's agent stopping its own copies when it has seen neither the internet nor its decider for failover.SelfFenceAfter, and
// starting them again once it can tell the group has not moved: the policy is selffence.Decide, the daemon's own.
func (w *World) selfFence() {
	home := w.Hosts[w.c.Home]
	if w.c.NoSelfFence || !home.Up {
		w.selfFenceSt.IsolatedSince = time.Time{}
		return
	}
	f := selffence.Facts{Now: w.Now, Internet: home.Internet, Received: w.Marker && w.plans.receivedEpoch == w.Epoch}
	for i, d := range w.deciders {
		answers := w.tailnet(w.c.Home, d.host) && !w.Hosts[d.host].NoHermes
		online, own := w.Hosts[d.host].Internet, false
		if answers {
			own, _ = w.markerOn(d)
		}
		switch {
		case i == 0 && answers:
			f.Decider, f.Placement = true, w.placementOf(d, own)
			if len(w.deciders) > 1 {
				f.DeciderOnline, f.DeciderAbstains = &online, w.Hosts[d.host].NotTaken
			}
		case i > 0 && answers:
			f.Later = append(f.Later, selffence.Later{Host: d.host, Answers: true, Online: &online, Holds: &own, Abstains: w.Hosts[d.host].NotTaken})
		case i > 0:
			f.Later = append(f.Later, selffence.Later{Host: d.host})
		}
	}
	if home.Internet && !w.DNSDown {
		// with no pool, the group's target says whether a promotion began (docs/flip.md, step 4): pointed away from the home, it did
		moved := w.Moved()
		f.PoolPinned = &moved
	}
	var act selffence.Action
	var why string
	w.selfFenceSt, act, why = selffence.Decide(w.selfFenceSt, f, w.c.Home, failover.SelfFenceAfter(w.c.Policy))
	switch act {
	case selffence.Stop:
		for _, s := range w.c.Services {
			home.Copies[s].Running = false
		}
		w.logf("self-fence: %s stops its copies: %s", w.c.Home, why)
	case selffence.Keep:
		for _, s := range w.c.Services {
			if home.Copies[s].Running {
				home.Copies[s].Running = false
				w.logf("self-fence: %s stops its copy of %s again: %s", w.c.Home, s, why)
			}
		}
	case selffence.Start:
		for _, s := range w.c.Services {
			home.Copies[s].Running = true
		}
		w.logf("self-fence: %s is back and the group has not moved: it starts its copies", w.c.Home)
	case selffence.Release:
		w.logf("self-fence: %s is back and the group moved: its copies are the fence's and the failback's", w.c.Home)
	}
}

// placementOf is what d answers the home about the group: the owner as its last run heard it (not what the world knows), and its own marker.
func (w *World) placementOf(d *decider, own bool) *selffence.Placement {
	return &selffence.Placement{Host: d.host, Owner: d.owner, Epoch: d.epoch, Since: d.since, Age: w.Now.Add(d.skew).Sub(d.since), Marker: own}
}

// Moved says whether the group's target points away from the home.
func (w *World) Moved() bool { return w.Target != w.c.Home }

// serving is the copy the public reaches through the group's target name, if any.
func (w *World) serving(s string) string {
	h := w.Hosts[w.Target]
	if h.Up && !h.Hung && h.Internet && h.Copies[s].Running {
		return w.Target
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
		// each backup's standby is sent the home's copy while the group is at home and it does not run one (the replica's to: [heracles, atlas])
		home := w.Hosts[w.c.Home].Copies[s]
		for _, b := range w.backups() {
			if c := w.Hosts[b].Copies[s]; !w.Marker && !c.Running && w.Hosts[w.c.Home].Up && w.tailnet(w.c.Home, b) {
				c.Version, c.Writes = home.Version, home.Writes
				w.pulledAt[b] = w.Now
			}
		}
	}
}

// observe is what decider dh's three checks find. The third is the witnesses' view of the home (docs/flip.md, step 4), read as a pool's health
// was: the decider asks them over the tailnet, which needs its internet.
func (w *World) observe(dh string) failover.Obs {
	d, home := w.Hosts[dh], w.Hosts[w.c.Home]
	o := failover.Obs{HTTP: failover.Down, Tailscale: failover.Down, Pool: failover.PoolUnhealthy, NoPool: true, HasEdge: true, Edge: failover.Down}
	if d.Internet && home.Up && home.Internet && !home.Hung {
		o.HTTP = failover.Up // the edge answers (a 5xx is alive)
	}
	if dh == w.c.Home || w.reaches(dh, w.c.Home) {
		o.Tailscale = failover.Up
	}
	switch {
	case !d.Internet || w.WitnessesDown:
		o.Pool, o.Edge, o.EdgeViews = failover.PoolUnknown, failover.Unknown, "no witness answered"
	case home.Up && home.Internet && !home.Hung:
		o.Pool, o.Edge = failover.PoolHealthy, failover.Up
	}
	return o
}

// reaches says whether a sees b over the tailnet, itself or through a witness it reaches that reaches b (the second opinion).
func (w *World) reaches(a, b string) bool {
	if w.tailnet(a, b) {
		return true
	}
	for _, x := range w.c.Witnesses {
		if x != a && x != b && w.tailnet(a, x) && w.tailnet(x, b) {
			return true
		}
	}
	return false
}

// errCrashed is what an executor step returns when the decider dies during it.
var errCrashed = errors.New("the decider crashed")

// CopyLag is how far behind the home a later backup's copy may be, when the home went down, for it to promote without a person (docs/rollout/second-backup.md, D2).
const CopyLag = 30 * time.Minute

// decide is each decider's run, in the group's order: the first that can act decides, a later one only while every one before it cannot act
// (failover.Tier), and a later one whose copy lags asks and never acts on silence.
func (w *World) decide() {
	for i, d := range w.deciders {
		h := w.Hosts[d.host]
		if !h.Up || h.NoHermes {
			d.down = true
			continue
		}
		if h.NotTaken {
			continue
		}
		if d.down {
			d.down = false
			w.restarted(d)
		}
		if len(w.deciders) > 1 { // as the live runner's Shared
			d.state, _ = failover.Resume(d.state, d.saved, w.Now)
		}
		o := w.observe(d.host)
		w.hear(d)
		w.syncHold(d)
		o.Held = d.hold.Held
		tf := failover.TierFacts{Self: d.host, Home: w.c.Home, Owner: w.c.Home, Promoted: d.state.Promoted, Internet: h.Internet && !w.DNSDown,
			Superseded: w.supersededOn(d)}
		if owner := w.heardOwner(d); owner != "" {
			tf.Owner = owner
		}
		for _, a := range w.deciders[:i] {
			ah := failover.Judge(a.host, w.look(d, a.host))
			o.AskOnly = cmp.Or(o.AskOnly, ah.Silent)
			tf.Ahead = append(tf.Ahead, ah)
		}
		if held, ahead, _ := failover.Tier(tf); held {
			o.Held, o.Behind = true, ahead && !o.Held
			if d.state.Promoted { // as the live runner: a decider held while its state says it holds the group does not hold it
				d.state = failover.State{}
			}
		}
		if i > 0 {
			down := d.state.DownSince
			if down.IsZero() {
				down = w.Now
			}
			if lag := down.Sub(w.pulledAt[d.backup]); lag > CopyLag && o.AskOnly == "" {
				o.AskOnly = fmt.Sprintf("its copy is %d min behind", int(lag/time.Minute))
			}
		}
		// The decider's own saved state says whether it promoted, not the marker: a promotion that died after setting the marker but before
		// starting the services is then still to be finished (docs/rollout/failover.md, rule 5: every action is a plan first, recorded).
		if !o.Held || o.Behind {
			o.Left, o.LeftWhy = failback.Unsettled(context.Background(), w.runner(d), w.backup(d), d.state.Promoted)
		}
		d.finishing = o.Left != failover.LeftNothing
		next := failover.Step(d.cfg, d.state, o, w.Now, &effects{w, d})
		if !h.Up { // it died during the run: what it did is done, what it decided is not saved
			w.logf("the decider died during its run; its state is as it was")
			continue
		}
		switch {
		case next.Promoted && !d.state.Promoted:
			w.Promotions++
			w.lastAction = w.Now
		case !next.Promoted && d.state.Promoted:
			w.Failbacks++
			w.lastAction = w.Now
		}
		d.state, d.saved = next, w.Now
		if o.Left == failover.LeftNothing {
			w.repair(d)
		}
		w.startHome(d, o)
	}
}

// look is what decider d finds of host, a decider before it, as the daemon's probes do.
func (w *World) look(d *decider, host string) failover.Seen {
	h := w.Hosts[host]
	s := failover.Seen{Answers: w.tailnet(d.host, host) && !h.NoHermes, Decides: failover.DecidesYes, Pings: w.tailnet(d.host, host), Reached: w.reaches(d.host, host),
		Sign: w.Moved() || w.DNSDown || !h.NoHermes}
	if h.NotTaken {
		s.Decides = failover.DecidesNo
	}
	if s.Answers {
		delete(d.silent, host)
		return s
	}
	if d.silent[host].IsZero() {
		if d.silent == nil {
			d.silent = map[string]time.Time{}
		}
		d.silent[host] = w.Now
	}
	s.Silent = w.Now.Sub(d.silent[host])
	return s
}

// effects is the world as one decider's policy acts on it.
type effects struct {
	w *World
	d *decider
}

func (e *effects) NewID() string { e.w.ids++; return fmt.Sprintf("r%d", e.w.ids) }

func (e *effects) Ask(a failover.Ask) error {
	w := e.w
	if !w.Hosts[e.d.host].Up {
		return errCrashed
	}
	if !w.Hosts[e.d.host].Internet {
		return errors.New("ntfy unreachable")
	}
	if _, ok := w.asked[a.ID]; !ok {
		w.asked[a.ID] = askRecord{at: w.Now, kind: a.Kind, by: e.d.host}
	}
	w.logf("ask %s %s (held %v)", a.Kind, a.ID, a.Held)
	if ans := w.c.Owner(a, w.Now); ans != nil {
		w.due = append(w.due, dueAnswer{at: w.Now.Add(ans.After), a: failover.Answer{ID: a.ID, Verb: ans.Verb, At: w.Now.Add(ans.After)}})
	}
	return nil
}

func (e *effects) Answers(id string) []failover.Answer { return e.w.answers[id] }

func (e *effects) Notify(n failover.Note) {
	w := e.w
	if !w.Hosts[e.d.host].Up {
		return
	}
	w.Notes = append(w.Notes, n.Title)
	w.logf("notify: %s", n.Title)
}

func (e *effects) Status(id, st string) { e.w.logf("status %s %s", id, st) }
func (e *effects) Log(s string)         { e.w.logf("policy: %s", s) }

// Promote is the real promotion plan (plans.go), after the checks of a human decision and of blindness.
func (e *effects) Promote() error {
	w := e.w
	if !e.d.finishing {
		w.checkHumanDecided(e.d, failover.KindPromote)
		w.checkNotBlind(e.d)
	}
	return w.runPlan(e.d, failback.KindPromote)
}

// Failback is the real failback plan, the home's receive with it.
func (e *effects) Failback() error {
	w := e.w
	w.checkHumanDecided(e.d, failover.KindFailback)
	return w.runPlan(e.d, failback.KindFailback)
}

// Abandon undoes what stands of the decider's last promotion.
func (e *effects) Abandon(kind failover.Kind) error {
	e.d.startHome = e.d.startHome || kind == failover.KindPromote
	return e.w.abandon(e.d, string(kind))
}

// checkHumanDecided is invariant 5: an action follows a delivered request that was allowed, or went unanswered for the approval time.
func (w *World) checkHumanDecided(d *decider, kind failover.Kind) {
	approve := w.c.Policy.Approve
	if approve <= 0 {
		approve = failover.DefaultApprove
	}
	for id, r := range w.asked {
		if r.kind != kind || r.by != d.host || r.at.Before(w.lastAction) {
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
func (w *World) checkNotBlind(d *decider) {
	home := w.Hosts[w.c.Home]
	if home.Up && home.Internet && !home.Hung {
		w.violate("never act blind", "promoted while %s serves the internet", w.c.Home)
	}
	if !w.Hosts[d.host].Internet {
		w.violate("never act blind", "the decider %s promoted without the internet", d.host)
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

// Owner is the backup that holds the group, "" when it is at home.
func (w *World) Owner() string {
	if !w.Marker {
		return ""
	}
	return w.owner
}

// Latest is the newest write of s.
func (w *World) Latest(s string) int { return w.latest[s] }
