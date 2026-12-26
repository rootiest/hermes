// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/placement"
	"git.rootiest.dev/rootiest/hermes/internal/selffence"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// internetTargets are the independent places a home asks to tell whether it sees the internet: any one answering is enough.
var internetTargets = []string{"1.1.1.1:443", "8.8.8.8:443", "9.9.9.9:443"}

// selfFenceEvery is how often a home looks (docs/rollout/failover.md: 15 to 30 s, well inside the minute of margin).
var selfFenceEvery = 15 * time.Second

// selfFenceRecord is what a group's self-fence keeps beside the state database: its state, and the copies it stopped (the only ones it starts).
type selfFenceRecord struct {
	State   selffence.State `json:"state"`
	Stopped []fence.Copy    `json:"stopped,omitempty"`
	// Told says the owner was told that copies were stopped.
	Told bool `json:"told,omitempty"`
}

func selfFencePath(group string) string { return filepath.Join(dataDir(), "selffence-"+group+".json") }

func readSelfFence(path string) (selfFenceRecord, error) {
	var r selfFenceRecord
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

func writeSelfFence(path string, r selfFenceRecord) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// selfFencer is one group's self-fence on its home.
type selfFencer struct {
	group, home string
	mode        string
	after       time.Duration
	file        string
	look        func(ctx context.Context, needPool bool) selffence.Facts
	copies      func(ctx context.Context) ([]fence.Copy, error)
	stop, start func(ctx context.Context, copies []fence.Copy) error
	killed      func() bool
	received    func(ctx context.Context) bool // selffence.Facts.Received; nil: no
	record      func(ctx context.Context, detail string)
	notify      func(title, body string, critical bool)
	logf        func(string, ...any)
	lastWhy     string
	waits       time.Time        // since when it is cut off no longer and cannot tell whether the group moved
	waitsTold   bool             // and that the owner was told so
	lastFail    string           // the start that failed last: each is recorded once, and the first told
	unsaved     *selfFenceRecord // the record, while its file cannot be written
}

// load is the record: what could not be written last, else the file.
func (s *selfFencer) load() (selfFenceRecord, error) {
	if s.unsaved != nil {
		return *s.unsaved, nil
	}
	return readSelfFence(s.file)
}

func (s *selfFencer) save(rec selfFenceRecord) error {
	if err := writeSelfFence(s.file, rec); err != nil {
		s.unsaved = &rec
		return fmt.Errorf("writing %s: %w", s.file, err)
	}
	s.unsaved = nil
	return nil
}

// check is one look: the facts, the decision, and in mode on what it says to do. It returns the decision's reason.
func (s *selfFencer) check(ctx context.Context) (string, error) {
	rec, err := s.load()
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", s.file, err)
	}
	f := s.look(ctx, rec.State.Fenced)
	if err := ctx.Err(); err != nil {
		return "", err // the daemon is stopping: a look it cut short says nothing of the network
	}
	f.Killed = s.killed()
	f.Received = s.received != nil && s.received(ctx)
	next, act, why := selffence.Decide(rec.State, f, s.home, s.after)
	dry := s.mode != selffence.ModeOn
	switch act {
	case selffence.Stop, selffence.Keep:
		if dry && act == selffence.Keep {
			break
		}
		copies, err := s.copies(ctx)
		if err != nil {
			return "", fmt.Errorf("looking for the copies running here: %w", err)
		}
		list := copyList(copies)
		if dry {
			s.say(ctx, fmt.Sprintf("would stop %s (dry run): %s", orNothing(list), why))
			rec.Stopped = nil
			break
		}
		if len(copies) == 0 && act == selffence.Keep && (rec.Told || len(rec.Stopped) == 0) {
			break
		}
		// written before anything is stopped, so that a stop that fails half-way, or a daemon that ends in it, leaves no copy forgotten; what still
		// runs is stopped at the next look
		rec.State, rec.Stopped = next, addCopies(rec.Stopped, copies)
		if err := s.save(rec); err != nil {
			s.logf("self-fence: group %s: %v", s.group, err) // kept in memory: two writers are worse than copies a person has to start
		}
		if len(copies) > 0 {
			if err := s.stop(ctx, copies); err != nil {
				s.say(ctx, fmt.Sprintf("stopping %s failed (tried again at the next look): %v", list, err))
				return why, nil
			}
		}
		s.say(ctx, fmt.Sprintf("stopped %s: %s", orNothing(list), why))
		if len(rec.Stopped) == 0 || rec.Told {
			break
		}
		rec.Told, list = true, copyList(rec.Stopped)
		s.notify(fmt.Sprintf("%s stopped its copies of group %s: it is cut off", s.home, s.group),
			fmt.Sprintf("%s is cut off from what decides the group, so a backup may be promoted soon (%s): it stopped %s so that nothing writes to two copies. They start again by themselves once it can tell the group did not move.", s.home, why, orNothing(list)), true)
	case selffence.Start:
		list := copyList(rec.Stopped)
		if dry && len(rec.Stopped) == 0 { // what it stopped while it was on, it starts whatever its mode is now
			s.say(ctx, fmt.Sprintf("would start what it would have stopped again (dry run): %s", why))
			break
		}
		if len(rec.Stopped) > 0 {
			if err := s.start(ctx, rec.Stopped); err != nil {
				if fail := fmt.Sprintf("starting %s again failed (tried again at every look): %v", list, err); fail != s.lastFail {
					if s.lastFail == "" {
						s.notify(fmt.Sprintf("%s could not start its copies of group %s again", s.home, s.group), fail, true)
					}
					s.lastFail = fail
					s.say(ctx, fail)
				}
				return why, nil
			}
		}
		s.lastFail = ""
		s.say(ctx, fmt.Sprintf("started %s again: %s", orNothing(list), why))
		if len(rec.Stopped) > 0 {
			s.notify(fmt.Sprintf("%s started its copies of group %s again", s.home, s.group),
				fmt.Sprintf("%s is reachable again and the group did not move: %s run again.", s.home, list), false)
		}
		rec.Stopped, rec.Told = nil, false
	case selffence.Release:
		list := copyList(rec.Stopped)
		s.say(ctx, fmt.Sprintf("let go of %s: %s", orNothing(list), why))
		if len(rec.Stopped) > 0 {
			body, atHome := fmt.Sprintf("The group moved while %s was cut off: %s stay stopped there, and return through the failback.", s.home, list), saidAtHome(f, s.home)
			if atHome { // no failback comes
				body = fmt.Sprintf("The group is at home again by its decider's word, but it moved while %s was cut off, or may have, so another copy may be newer: %s stay stopped, and "+
					"nothing starts them unless a promotion was undone. Look at `hermes failover events -g %s` on its decider; when %s's data is the newest, start them with `docker compose up -d`.", s.home, list, s.group, s.home)
			}
			s.notify(fmt.Sprintf("%s's copies of group %s stay stopped", s.home, s.group), body, atHome)
		}
		rec.Stopped, rec.Told = nil, false
	default:
		if why != s.lastWhy && s.logf != nil && (rec.State.Fenced || !next.IsolatedSince.IsZero()) {
			s.logf("self-fence: group %s: %s", s.group, why)
		}
	}
	s.sayWaits(next, rec.Stopped, why)
	s.lastWhy = why
	rec.State = next
	return why, s.save(rec)
}

// saidAtHome says whether the decider has the group at home and no host says that it has its marker.
func saidAtHome(f selffence.Facts, home string) bool {
	return f.Placement != nil && f.Placement.Owner == home && !f.Placement.Marker &&
		!slices.ContainsFunc(f.Later, func(l selffence.Later) bool { return l.Holds != nil && *l.Holds })
}

// selfFenceWaits is how long a home that is cut off no longer may leave its copies stopped, not able to tell whether the group moved, before the owner
// is told.
const selfFenceWaits = 10 * time.Minute

// sayWaits tells the owner, once, of copies that stay stopped because nobody can say whether the group moved.
func (s *selfFencer) sayWaits(st selffence.State, stopped []fence.Copy, why string) {
	switch {
	case !st.Fenced || !st.IsolatedSince.IsZero() || len(stopped) == 0:
		s.waits, s.waitsTold = time.Time{}, false
	case s.waits.IsZero():
		s.waits = st.Seen
	case !s.waitsTold && st.Seen.Sub(s.waits) >= selfFenceWaits:
		s.waitsTold = true
		s.notify(fmt.Sprintf("%s's copies of group %s stay stopped", s.home, s.group),
			fmt.Sprintf("%s: %s stay stopped on %s until it can tell (`hermes failover self-fence %s` there shows what it sees).", why, copyList(stopped), s.home, s.group), true)
	}
}

func (s *selfFencer) say(ctx context.Context, detail string) {
	if s.logf != nil {
		s.logf("self-fence: group %s: %s", s.group, detail)
	}
	if s.record != nil {
		s.record(ctx, detail)
	}
}

// Run looks every selfFenceEvery until ctx ends.
func (s *selfFencer) Run(ctx context.Context) {
	failing := ""
	for {
		if _, err := s.check(ctx); err != nil && err.Error() != failing {
			failing = err.Error()
			s.logf("self-fence: group %s: %v", s.group, err)
		} else if err == nil {
			failing = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(selfFenceEvery):
		}
	}
}

// addCopies is had with the copies of more that it lacks.
func addCopies(had, more []fence.Copy) []fence.Copy {
	out := slices.Clone(had)
	for _, c := range more {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func copyList(copies []fence.Copy) string {
	names := make([]string, len(copies))
	for i, c := range copies {
		names[i] = c.String()
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func orNothing(list string) string {
	if list == "" {
		return "nothing (no copy was running)"
	}
	return list
}

// selfFenceLook gathers one look's facts for a group on its home: the internet targets and the decider at once, and Cloudflare when needPool.
func selfFenceLook(m *manifest.Manifest, group, home string) func(ctx context.Context, needPool bool) selffence.Facts {
	g := m.FailoverGroups[group]
	decider := m.Decider(group)
	var probes *failover.Probes
	if g.Check != nil && g.Check.Pool != "" && m.Cloudflare != nil {
		probes = &failover.Probes{Account: m.Cloudflare.Account, Pool: g.Check.Pool, Token: tokenFile(m, home)}
	}
	// with no pool, the group's DNS target says the same (docs/flip.md, step 4): at the home, no promotion began; anywhere else, it did
	var target string
	var dns executor.DNS
	if g.Check != nil && g.Check.Pool == "" {
		if target = m.DNS.GroupTarget(group); target != "" {
			dns = executor.CloudflareDNS{Token: edgeTokenFile(m, home), TTL: m.DNS.TargetTTL()}
		}
	}
	var later []string
	if ds := m.Deciders(group); len(ds) > 1 {
		later = ds[1:]
	}
	client := &http.Client{Timeout: 5 * time.Second} // longer than a decider's own look at the internet takes (anyAnswers)
	return func(ctx context.Context, needPool bool) selffence.Facts {
		f := selffence.Facts{Now: time.Now().UTC(), Later: make([]selffence.Later, len(later))}
		var wg sync.WaitGroup
		for i, h := range later {
			wg.Add(1)
			go func() { defer wg.Done(); f.Later[i] = askLater(ctx, m, client, h, group) }()
		}
		wg.Add(2)
		go func() { defer wg.Done(); f.Internet = anyAnswers(ctx, internetTargets) }()
		go func() {
			defer wg.Done()
			if v, err := askView(ctx, m, client, decider, len(later) > 0); err == nil {
				// it answers, whether or not it knows the group's owner yet
				f.Decider, f.DeciderOnline, f.DeciderAbstains = true, v.Internet, decidesOf(v, group) == failover.DecidesNo
				f.Placement, _ = groupPlacement(v, group)
			} else if pub := m.Hosts[decider].Public; pub != "" {
				f.Decider = anyAnswers(ctx, []string{net.JoinHostPort(pub, "443")})
			}
		}()
		wg.Wait()
		if needPool && f.Internet && dns != nil {
			if addr, err := dns.Address(ctx, target); err == nil && addr != "" {
				pinned := addr != m.Hosts[g.Home].Public
				f.PoolPinned = &pinned
			}
		}
		if needPool && f.Internet && probes != nil {
			switch probes.ReadPool(ctx) {
			case failover.PoolDisabled:
				t := true
				f.PoolPinned = &t
			case failover.PoolHealthy, failover.PoolUnhealthy:
				p := false
				f.PoolPinned = &p
			}
		}
		return f
	}
}

// anyAnswers says whether a TCP connection to any of the addresses is accepted within 3 seconds.
func anyAnswers(ctx context.Context, addrs []string) bool {
	ok := make(chan bool, len(addrs))
	for _, a := range addrs {
		go func(a string) {
			d := net.Dialer{Timeout: 3 * time.Second}
			c, err := d.DialContext(ctx, "tcp", a)
			if err == nil {
				c.Close()
			}
			ok <- err == nil
		}(a)
	}
	for range addrs {
		if <-ok {
			return true
		}
	}
	return false
}

// askLater is what one of the group's deciders after the first says: whether it sees the internet, and its own promoted marker for the group.
func askLater(ctx context.Context, m *manifest.Manifest, c *http.Client, name, group string) selffence.Later {
	l := selffence.Later{Host: name}
	v, err := askView(ctx, m, c, name, true)
	if err != nil {
		return l
	}
	l.Answers, l.Online, l.Abstains = true, v.Internet, decidesOf(v, group) == failover.DecidesNo
	for _, gm := range v.Markers {
		if gm.Group == group {
			l.Holds = &gm.Present
		}
	}
	return l
}

// groupPlacement is the decider's view of the group in its answer.
func groupPlacement(v placement.View, group string) (*selffence.Placement, error) {
	for _, g := range v.Groups {
		if g.Name == group {
			if g.Owner == "" {
				return nil, errors.New("the decider has no owner for the group yet")
			}
			return &selffence.Placement{Host: v.Host, Owner: g.Owner, Epoch: g.Epoch, Since: g.Since, Age: v.TakenAt.Sub(g.Since), Marker: deciderMarker(v, group)}, nil
		}
	}
	return nil, fmt.Errorf("the decider does not know group %s", group)
}

// deciderMarker is whether the decider has the group's promoted marker: its word for the group among its markers (it has one for each group it backs
// up), else, from a build that has only one, that one. The single marker is the first group's the decider is the first backup of, so read alone it
// could be another group's (Atlas's is group B's, docs/rollout/second-backup.md).
func deciderMarker(v placement.View, group string) bool {
	for _, gm := range v.Markers {
		if gm.Group == group {
			return gm.Present
		}
	}
	return len(v.Markers) == 0 && v.Marker != nil && v.Marker.Present
}

// said is a host's yes or no, or that it did not say.
func said(b *bool) string {
	if b == nil {
		return "not said"
	}
	return fmt.Sprint(*b)
}

// selfFenceStart is `docker compose up -d` of the copies the self-fence stopped, one compose directory at a time.
func selfFenceStart(ctx context.Context, copies []fence.Copy) error {
	byDir := map[string][]string{}
	for _, c := range copies {
		byDir[c.Dir] = append(byDir[c.Dir], c.Compose)
	}
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	var failed []string
	for _, d := range dirs {
		if err := (executor.DockerCompose{}).Up(ctx, d, byDir[d]...); err != nil {
			failed = append(failed, err.Error())
		}
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

// selfFencerFor builds one group's self-fence on this host, its home.
func selfFencerFor(m *manifest.Manifest, group, self, home string, db *state.DB, docker dockeract.API, send func(title, body string, critical bool)) *selfFencer {
	g := m.FailoverGroups[group]
	mode := g.SelfFence
	if mode == "" {
		mode = selffence.ModeDryRun
	}
	s := &selfFencer{group: group, home: g.Home, mode: mode, after: failover.SelfFenceAfter(policyConfig(m, group, "")), file: selfFencePath(group),
		look: selfFenceLook(m, group, home), copies: fenceCopies(m, group, self, home, docker), stop: fenceStop, start: selfFenceStart,
		killed: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		notify: func(title, body string, critical bool) {
			if send != nil {
				send(title, body, critical)
			}
		},
		logf: log.Printf}
	if db != nil {
		s.received = func(ctx context.Context) bool { return receivedBack(ctx, db, group, g.Home) }
		s.record = func(ctx context.Context, detail string) {
			if err := db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: "self-fence", Detail: detail}); err != nil {
				log.Printf("self-fence: group %s: recording an event: %v", group, err)
			}
		}
	}
	return s
}

// receivedBack says whether this home's receive of the group's present promotion is done, the failback not having ended yet (selffence.Facts.Received).
func receivedBack(ctx context.Context, db *state.DB, group, home string) bool {
	places, err := db.Placements(ctx)
	p := places[group]
	if err != nil || p.Owner == "" || p.Owner == home {
		return false
	}
	plans, err := db.Plans(ctx, group, 20)
	if err != nil {
		return false
	}
	for _, pl := range plans {
		if pl.Kind == failback.KindReceive && pl.Status == state.PlanDone && !pl.Created.Before(p.Since) {
			return true
		}
	}
	return false
}

// selfFenceMode is the mode the self-fence runs in: a group turned off while its copies are stopped still has them to start, which a dry run does.
func selfFenceMode(mode, file string) string {
	if mode == selffence.ModeOff {
		if rec, err := readSelfFence(file); err != nil || len(rec.Stopped) > 0 {
			return selffence.ModeDryRun
		}
	}
	return mode
}

// startSelfFence runs the self-fence of each real group whose home is this host (docs/rollout/failover.md, "The self-fence"); `self_fence: off` leaves a group
// out and the default is a dry run.
func startSelfFence(ctx context.Context, m *manifest.Manifest, self, home string, docker dockeract.API, e *notify.Engine) func() {
	groups := fenceGroups(m, self)
	if len(groups) == 0 {
		return func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("self-fence: %v; this host's copies are not self-fenced", err)
		return func() {}
	}
	var send func(title, body string, critical bool)
	if e != nil {
		send = func(title, body string, critical bool) {
			sev := manifest.SeverityWarn
			if critical {
				sev = manifest.SeverityCritical
			}
			if _, err := e.Send(context.Background(), notify.Message{Source: self + "/self-fence", Severity: string(sev), Title: title, Body: body}); err != nil {
				log.Printf("self-fence: notifying: %v", err)
			}
		}
	}
	for _, name := range groups {
		mode := selfFenceMode(m.FailoverGroups[name].SelfFence, selfFencePath(name))
		if mode == selffence.ModeOff {
			log.Printf("self-fence: group %s: off in the manifest", name)
			continue
		}
		s := selfFencerFor(m, name, self, home, db, docker, send)
		if m.FailoverGroups[name].SelfFence == selffence.ModeOff {
			s.mode = mode
		}
		log.Printf("self-fence: group %s: %s; looking every %s (stops its copies after %s cut off from the internet and %s)", name, s.mode, selfFenceEvery, s.after, strings.Join(m.Deciders(name), ", "))
		go s.Run(ctx)
	}
	return func() { db.Close() }
}

const selfFenceUsage = "usage: hermes failover self-fence [--manifest FILE] [--host H] <group>   (on the group's home; read-only)"

// failoverSelfFence is `hermes failover self-fence <group>`: what the home's self-fence sees now and would decide. Read-only.
func failoverSelfFence(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover self-fence", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, selfFenceUsage)
		return 2
	}
	group := fs.Arg(0)
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	g, ok := m.FailoverGroups[group]
	switch {
	case !ok:
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return 1
	case g.Drill || g.Home != self:
		fmt.Fprintf(stderr, "hermes: %s is not group %s's home: its self-fence runs on %s\n", self, group, g.Home)
		return 1
	}
	home, _ := os.UserHomeDir()
	s := selfFencerFor(m, group, self, home, nil, dockeract.New(dockeract.DefaultSocket), nil)
	rec, err := readSelfFence(s.file)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	f := s.look(context.Background(), true)
	f.Killed = s.killed()
	_, act, why := selffence.Decide(rec.State, f, s.home, s.after)
	fmt.Fprintf(stdout, "group %s: home %s, decider %s, self-fence %s (stops after %s cut off)\n", group, g.Home, m.Decider(group), s.mode, s.after)
	fmt.Fprintf(stdout, "  sees the internet: %v; sees its decider: %v", f.Internet, f.Decider)
	if f.Placement != nil {
		fmt.Fprintf(stdout, " (owner %s since %s UTC, marker set: %v)", f.Placement.Owner, f.Placement.Since.UTC().Format("2006-01-02 15:04"), f.Placement.Marker)
	}
	fmt.Fprintln(stdout)
	if len(f.Later) > 0 {
		fmt.Fprintf(stdout, "  its decider sees the internet: %s\n", said(f.DeciderOnline))
		if f.DeciderAbstains {
			fmt.Fprintln(stdout, "  its decider says that it does not decide the group: the next one does")
		}
	}
	for _, l := range f.Later {
		if !l.Answers {
			fmt.Fprintf(stdout, "  %s, a later decider, does not answer\n", l.Host)
			continue
		}
		fmt.Fprintf(stdout, "  %s, a later decider, answers; it sees the internet: %s; its marker is set: %s\n", l.Host, said(l.Online), said(l.Holds))
	}
	if f.PoolPinned != nil {
		fmt.Fprintf(stdout, "  the home's pool is pinned: %v\n", *f.PoolPinned)
	}
	if rec.State.Fenced {
		fmt.Fprintf(stdout, "  fenced since a cut that began %s UTC; stopped: %s\n", rec.State.From.UTC().Format("2006-01-02 15:04:05"), orNothing(copyList(rec.Stopped)))
	}
	if act == selffence.None || act == selffence.Keep {
		fmt.Fprintf(stdout, "decision: nothing (%s)\n", why)
	} else {
		fmt.Fprintf(stdout, "decision: %s (%s)\n", act, why)
	}
	return 0
}
