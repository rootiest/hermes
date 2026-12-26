// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package sim

// The decider's promotion and failback are the real plans (failback.PromotePlan and FailbackPlan, docs/rollout/failover.md E4a), run by the real executor on a
// state database of its own, and the home's receive is the real receive plan run by the home's executor on its own (E3c). The world stands in for
// what the plans act on: the group's DNS target, Docker Compose on each host, a container's health, the home's public address, the helper container
// (which installs the data on the home) and the home's API (which runs its receive). A crash or a failure can be injected before any step, so the
// invariants are checked against the engine's undo, points of no return and resuming, not against a model of them.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// TempRoot is where worlds keep their state databases and files ("" is the system's temporary directory); a test points it at one it removes.
var TempRoot string

// simTarget is the group's target name (docs/flip.md): its A record is the address of the host that serves the group.
const simTarget = "svc-target.example.dev"

// marker is the backup's promoted marker, relative to its home directory; groupMarker the group's own, which a group with later backups needs
// (docs/rollout/second-backup.md), the same path on each.
const (
	marker      = "docker/standby/PROMOTED"
	groupMarker = "docker/failover/PROMOTED-SIM"
)

// plans is the home's machinery behind the plans, and what they are built from: the manifest, the home's executor and directory. Each decider has
// its own executor, directory and lending window (in its memory: a restart loses it).
type plans struct {
	dir       string
	group     string
	marker    string // the group's promoted marker on a backup: marker, or groupMarker with later backups
	m         *manifest.Manifest
	homeDB    *state.DB
	homeSteps *executor.Steps
	installed bool            // the home holds the backup's data, its own set aside
	aside     map[string]Copy // the home's own copies, set aside by the install
	from      string          // the backup whose data the home's receive installs
	// receivedEpoch is the epoch in which the home's receive was done: it holds the group again, and the fence leaves its copies alone
	receivedEpoch int64
}

// backups are the group's, in order.
func (w *World) backups() []string { return append([]string{w.c.Backup}, w.c.Later...) }

func (w *World) isBackup(h string) bool { return slices.Contains(w.backups(), h) }

func (w *World) setupPlans() {
	dir, err := os.MkdirTemp(TempRoot, "sim-")
	if err != nil {
		panic(err)
	}
	group := w.c.Policy.Group
	if group == "" {
		group = "a"
	}
	backups, own, mk := strings.Join(append([]string{w.c.Backup}, w.c.Later...), ", "), "", marker
	if len(w.c.Later) > 0 {
		own, mk = ", marker: "+groupMarker, groupMarker
	}
	var b strings.Builder
	fmt.Fprintf(&b, "version: 1\nhosts:\n  %s: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker}\n", w.c.Home)
	fmt.Fprintf(&b, "  %s: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: %s}\n", w.c.Backup, marker)
	for i, l := range w.c.Later {
		fmt.Fprintf(&b, "  %s: {tailnet: 100.64.1.%d, public: 192.0.2.%d, role: worker}\n", l, i+1, 101+i)
	}
	fmt.Fprintf(&b, "failover_groups:\n")
	fmt.Fprintf(&b, "  %s: {home: %s, backups: [%s]%s, check: {url: \"https://svc.example.dev/\"}, receive: {}, failback: {verify: [{url: \"https://svc.example.dev/\"}]}}\n",
		group, w.c.Home, backups, own)
	fmt.Fprintf(&b, "dns: {targets: [{name: %s, group: %s}], default: %s}\n", simTarget, group, simTarget)
	b.WriteString("services:\n")
	for _, s := range w.c.Services {
		fmt.Fprintf(&b, "  %s: {compose: docker/%s, home: %s, fallbacks: [%s], failover: %s}\n", s, s, w.c.Home, backups, group)
	}
	m, err := manifest.Parse(strings.NewReader(b.String()))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		panic(fmt.Sprintf("the simulator's manifest: %v\n%s", err, b.String()))
	}
	p := &plans{dir: dir, group: group, marker: mk, m: m, aside: map[string]Copy{}}
	if p.homeDB, err = state.Open(filepath.Join(dir, "home.db")); err != nil {
		panic(err)
	}
	noSleep := func(context.Context, time.Duration) error { return nil }
	now := func() time.Time { return w.Now }
	p.homeSteps = &executor.Steps{Home: filepath.Join(dir, "home"), Compose: compose{w, w.c.Home}, Health: w.health(w.c.Home), Sleep: noSleep, Root: root{w}, Now: now}
	w.plans = p
	// the first decider's files keep their names from before later backups, the others' are named after their host
	for i, b := range w.backups() {
		host, suffix := b, "-"+b
		if i == 0 {
			host, suffix = w.c.Decider, ""
		}
		d := &decider{host: host, backup: b, cfg: w.c.Policy, lend: filepath.Join(dir, "lend"+suffix), words: map[string]markerWord{},
			owner: w.c.Home, epoch: 1, since: w.c.Start}
		if i > 0 {
			d.cfg.Backup = strings.ToUpper(b[:1]) + b[1:]
		}
		if d.db, err = state.Open(filepath.Join(dir, "decider"+suffix+".db")); err != nil {
			panic(err)
		}
		d.lender = &replicate.Lender{Out: d.lend}
		d.steps = &executor.Steps{Home: filepath.Join(dir, "backup"+suffix), Compose: compose{w, b}, DNS: dns{w, host}, Health: w.health(b),
			HTTP: w.http(host), Sleep: noSleep, Root: root{w}, Room: w.room(b), Now: now}
		w.deciders = append(w.deciders, d)
	}
}

// Close removes what the world kept on disk.
func (w *World) Close() {
	for _, d := range w.deciders {
		d.db.Close()
	}
	w.plans.homeDB.Close()
	os.RemoveAll(w.plans.dir)
}

// syncMarker reads each backup's promoted marker from its file, as the pulls and the fences do: the owner is the backup whose marker is newest (a
// tie goes to the earlier backup, as placement.Derive has it); each change of owner is a new epoch.
func (w *World) syncMarker() {
	owner, newest := "", time.Time{}
	for _, d := range w.deciders {
		if present, t := w.markerOn(d); present && (owner == "" || t.After(newest)) {
			owner, newest = d.backup, t
		}
	}
	if owner != w.owner {
		w.owner, w.Marker = owner, owner != ""
		w.Epoch++
	}
}

// markerOn is d's backup's promoted marker as its file says: there and not superseded (a superseded one is no owner's), and since when.
func (w *World) markerOn(d *decider) (bool, time.Time) {
	b, err := os.ReadFile(filepath.Join(d.steps.Home, w.plans.marker))
	if err != nil || executor.MarkerSuperseded(b) != "" {
		return false, time.Time{}
	}
	return true, executor.MarkerTime(b)
}

// supersededOn is who superseded d's backup's marker ("" when no one did, or it has none).
func (w *World) supersededOn(d *decider) string {
	b, err := os.ReadFile(filepath.Join(d.steps.Home, w.plans.marker))
	if err != nil {
		return ""
	}
	return executor.MarkerSuperseded(b)
}

// restarted is a decider's process coming back: what it kept in memory (the lending window) is gone.
func (w *World) restarted(d *decider) {
	d.lender = &replicate.Lender{Out: d.lend}
}

// crashed is how a step that kills the decider unwinds the executor without it recording anything more, as a process that dies.
type crashed struct{}

// guard injects the scenario's crash or failure before a step: CrashIn kills the decider, FailIn fails a step of the decider's plan once,
// HomeFailIn a step of the home's receive.
func (w *World) guard(p executor.Plan, home bool, d *decider) executor.Plan {
	steps := make([]executor.Step, len(p.Steps))
	for i, st := range p.Steps {
		do, name := st.Do, st.Name
		st.Do = func(ctx context.Context) error {
			if !home && w.CrashIn > 0 {
				if w.CrashIn--; w.CrashIn == 0 {
					w.Hosts[d.host].Up = false
					w.logf("CRASH: the decider dies before %s", name)
					panic(crashed{})
				}
			}
			if !home && w.StopIn > 0 {
				if w.StopIn--; w.StopIn == 0 {
					w.logf("STOP: the decider's Hermes is stopped as %s begins", name)
					w.stopPlan()
					w.restarted(d)
					return ctx.Err()
				}
			}
			if !home && w.BrokenStep != "" && strings.HasPrefix(name, "start ") && strings.Contains(name, w.BrokenStep) {
				if w.brokenLogged != w.Minute {
					w.brokenLogged = w.Minute
					w.logf("FAIL: %s fails (it is broken)", name)
				}
				return errors.New("broken")
			}
			n := &w.FailIn
			if home {
				n = &w.HomeFailIn
			}
			if *n > 0 {
				if *n--; *n == 0 {
					w.logf("FAIL: %s fails", name)
					return errors.New("injected failure")
				}
			}
			return do(ctx)
		}
		if undo := st.Undo; undo != nil && !home {
			st.Undo = func(ctx context.Context) error {
				if w.FailUndo > 0 {
					w.FailUndo--
					w.logf("FAIL: undoing %s fails", name)
					return errors.New("injected failure")
				}
				if w.CrashUndo > 0 {
					if w.CrashUndo--; w.CrashUndo == 0 {
						if w.UndoDone {
							_ = undo(ctx)
						}
						w.Hosts[d.host].Up = false
						w.logf("CRASH: the decider dies in the undo of %s", name)
						panic(crashed{})
					}
				}
				return undo(ctx)
			}
		}
		steps[i] = st
	}
	p.Steps = steps
	return p
}

// runner runs decider d's plans.
func (w *World) runner(d *decider) *executor.Runner {
	return &executor.Runner{DB: d.db, Now: func() time.Time { return w.Now }, Logf: w.planLog}
}

// abandon undoes what stands of d's last plan of kind, as the live decider does.
func (w *World) abandon(d *decider, kind string) (err error) {
	defer w.syncMarker()
	plan, err := w.buildPlan(d, kind)
	if err != nil {
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(crashed); !ok {
				panic(r)
			}
			err = errCrashed
		}
	}()
	res, err := w.runner(d).Abandon(context.Background(), w.guard(plan, false, d), "the home answers again", false)
	if err != nil {
		return err
	}
	if res.Status != state.PlanUndone {
		return fmt.Errorf("%s: %w", res.Status, res.Err)
	}
	w.logf("the %s plan is undone", kind)
	return nil
}

// startHome is the live decider's reconcileQuiesced: after an undone promotion the home starts its copies, once it can hear that the marker is gone.
func (w *World) startHome(d *decider, o failover.Obs) {
	home := w.Hosts[w.c.Home]
	if !d.startHome || d.state.Promoted || d.state.Promote != nil || (o.Held && !o.Behind) || o.Left != failover.LeftNothing || w.Marker || !home.Up || !w.tailnet(d.host, w.c.Home) {
		return
	}
	d.startHome = false
	for _, s := range w.c.Services {
		_ = compose{w, w.c.Home}.Up(context.Background(), s)
	}
}

// buildPlan is decider d's plan of kind, built from the manifest as the decider builds it, on its backup.
func (w *World) buildPlan(d *decider, kind string) (executor.Plan, error) {
	b := w.backup(d)
	if kind == failback.KindPromote {
		return failback.PromotePlan(b)
	}
	return failback.FailbackPlan(b)
}

// backup is what d's plans are built from.
func (w *World) backup(d *decider) failback.Backup {
	p := w.plans
	return failback.Backup{M: p.m, Group: p.group, Self: d.backup, HomeDir: d.steps.Home, Steps: d.steps, Lender: d.lender,
		Asker: asker{w, d.backup}, HealthTries: 1, HTTPTries: 1, ReceiveWait: time.Minute, PollEvery: time.Minute, Ran: w.ran(d.backup)}
}

// ran is failback.Backup.Ran on a backup: a copy that runs there, or has been started since.
func (w *World) ran(host string) func(context.Context, time.Time) (string, error) {
	return func(_ context.Context, since time.Time) (string, error) {
		for _, s := range w.c.Services {
			if c := w.Hosts[host].Copies[s]; c.Running || (!c.Started.IsZero() && !c.Started.Before(since)) {
				return s + " runs on " + host, nil
			}
		}
		return "", nil
	}
}

// repair is the decider's minute-by-minute repair of a degraded promotion (docs/rollout/failover.md): while the group is promoted and no failback is under
// way, the optional steps the promotion failed are run again.
func (w *World) repair(d *decider) {
	if !w.Hosts[d.host].Up || !d.state.Promoted || d.state.Failback != nil {
		return
	}
	plan, err := w.buildPlan(d, failback.KindPromote)
	if err != nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(crashed); !ok {
				panic(r)
			}
		}
	}()
	res, err := w.runner(d).Repair(context.Background(), w.guard(plan, false, d))
	switch {
	case errors.Is(err, executor.ErrNothingToRepair):
	case err != nil:
		w.logf("repair: %v", err)
	case len(res.Degraded) > 0:
		w.logf("repair: still not started: %s", degradedNames(res.Degraded))
	default:
		w.logf("repair: everything the promotion could not start is started")
	}
}

func degradedNames(f []executor.Failure) string {
	var names []string
	for _, x := range f {
		names = append(names, x.Step)
	}
	return strings.Join(names, ", ")
}

// runPlan builds the decider's plan of kind, resumes the one a crash interrupted, and runs it.
func (w *World) runPlan(d *decider, kind string) (err error) {
	p := w.plans
	defer w.syncMarker()
	plan, err := w.buildPlan(d, kind)
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	w.stopPlan = stop
	if running, _ := d.db.RunningPlan(ctx, p.group); running != nil {
		if running.Kind != kind {
			return fmt.Errorf("a %s is still running", running.Kind)
		}
		w.logf("resuming the %s", kind)
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(crashed); !ok {
				panic(r)
			}
			err = errCrashed
		}
	}()
	res, err := w.runner(d).Continue(ctx, w.guard(plan, false, d))
	if err != nil {
		return err
	}
	if errors.Is(res.Err, executor.ErrStopped) {
		return failover.ErrStopped
	}
	if res.Status != state.PlanDone {
		w.logf("the %s plan ended %s: %v", kind, res.Status, res.Err)
		err := fmt.Errorf("%s: %w", res.Status, res.Err)
		switch {
		case kind != failback.KindFailback:
			return err
		case errors.Is(err, executor.ErrPastNoReturn):
			return fmt.Errorf("%w: %w", failover.ErrHomeHasIt, err)
		case res.Status != state.PlanUndone:
			return fmt.Errorf("%w: %w", failover.ErrNotUndone, err)
		}
		return fmt.Errorf("%w; %w", err, failover.ErrUndone)
	}
	if w.CrashIn > 0 {
		if w.CrashIn--; w.CrashIn == 0 {
			w.Hosts[d.host].Up = false
			w.logf("CRASH: the decider dies as its %s plan is done", kind)
			return errCrashed
		}
	}
	if len(res.Degraded) > 0 { // done, and promoted: the policy does not see it as a failure, the repair loop picks the rest up
		w.logf("the %s plan is done, degraded: not started: %s", kind, degradedNames(res.Degraded))
	}
	return nil
}

// planIDRE is a plan's id in the executor's log: random, so the trace shows it as <plan>, and two runs of a scenario compare equal.
var planIDRE = regexp.MustCompile(`[a-z0-9]+-(promote|failback|receive)-[0-9]{8}T[0-9]{6}-[0-9a-f]+`)

// planLog keeps what the executor says about carrying a plan on (the rest is in the trace already, in the world's terms).
func (w *World) planLog(f string, a ...any) {
	if msg := fmt.Sprintf(f, a...); strings.Contains(msg, "carrying it on") {
		w.logf("%s", planIDRE.ReplaceAllString(msg, "<plan>"))
	}
}

// dns is Cloudflare's DNS API: only the group's target, reached by a decider over the internet, its A record a host's public address.
type dns struct {
	w       *World
	decider string
}

func (d dns) reach(name string) error {
	if !d.w.Hosts[d.decider].Internet || d.w.DNSDown {
		return errors.New("Cloudflare unreachable")
	}
	if name != simTarget {
		return fmt.Errorf("no record %s", name)
	}
	return nil
}

func (d dns) Address(_ context.Context, name string) (string, error) {
	if err := d.reach(name); err != nil {
		return "", err
	}
	return d.w.plans.m.Hosts[d.w.Target].Public, nil
}

func (d dns) Point(_ context.Context, name, addr string) error {
	w := d.w
	if err := d.reach(name); err != nil {
		return err
	}
	for h, host := range w.plans.m.Hosts {
		if host.Public == addr {
			w.Target = h
			switch h {
			case w.c.Home:
				w.logf("point the target home")
			case w.c.Backup:
				w.logf("point the target at the backup")
			default:
				w.logf("point the target at %s", h)
			}
			return nil
		}
	}
	return fmt.Errorf("no host has the address %s", addr)
}

// compose is Docker Compose on one host: a service's directory is docker/<service>.
type compose struct {
	w    *World
	host string
}

func (c compose) service(dir string) string { return path.Base(filepath.ToSlash(dir)) }

func (c compose) where() string {
	switch {
	case c.host == c.w.c.Backup:
		return "on the backup"
	case c.w.isBackup(c.host):
		return "on " + c.host
	}
	return "at home"
}

func (c compose) Up(_ context.Context, dir string, _ ...string) error {
	w, s := c.w, c.service(dir)
	h := w.Hosts[c.host]
	if !h.Up {
		return fmt.Errorf("%s is down", c.host)
	}
	cp := h.Copies[s]
	if cp == nil {
		return fmt.Errorf("no %s on %s", s, c.host)
	}
	if !cp.Running && w.isBackup(c.host) {
		if h.Capacity <= 0 {
			return fmt.Errorf("the backup has no room for %s", s)
		}
		if hc := w.Hosts[w.c.Home].Copies[s]; w.latest[s] == hc.Version && hc.Writes > cp.Writes {
			n := hc.Writes - cp.Writes
			// the home took writes after the backup's last pull: they stay on the home's disk
			w.Unreplicated[s] += n
			w.latest[s] = cp.Version
			w.logf("%s: %d writes on %s never reached the backup; they stay on its disk", s, n, w.c.Home)
		}
		w.promotedFrom[s] = cp.Version
		h.Capacity--
	}
	if !cp.Running {
		cp.Running, cp.Started = true, w.Now
	}
	w.logf("start %s %s", s, c.where())
	return nil
}

func (c compose) Stop(_ context.Context, dir string, _ ...string) error {
	w, s := c.w, c.service(dir)
	h := w.Hosts[c.host]
	if !h.Up {
		return fmt.Errorf("%s is down", c.host)
	}
	if cp := h.Copies[s]; cp != nil && cp.Running {
		cp.Running = false
		if w.isBackup(c.host) {
			h.Capacity++
		}
	}
	w.logf("stop %s %s", s, c.where())
	return nil
}

// room is a backup's room check: the copies it would start must fit its capacity.
func (w *World) room(host string) func(context.Context, []string) error {
	return func(_ context.Context, services []string) error {
		b := w.Hosts[host]
		need := 0
		for _, s := range services {
			if !b.Copies[s].Running {
				need++
			}
		}
		if need > b.Capacity {
			return fmt.Errorf("the backup has room for %d of %d services", b.Capacity, need)
		}
		return nil
	}
}

// health is a container's health check on a host: healthy while its copy runs.
func (w *World) health(host string) func(context.Context, string) (string, error) {
	return func(_ context.Context, container string) (string, error) {
		if c := w.Hosts[host].Copies[container]; c != nil && c.Running && w.Hosts[host].Up {
			return "healthy", nil
		}
		return "unhealthy", nil
	}
}

// http is a URL fetched by a decider at the home's public address: it answers while both are on the internet and the home runs every copy.
func (w *World) http(decider string) func(context.Context, string, string) (int, error) {
	return func(context.Context, string, string) (int, error) {
		home := w.Hosts[w.c.Home]
		if !home.Up || home.Hung || !home.Internet || !w.Hosts[decider].Internet {
			return 0, errors.New("no answer")
		}
		for _, s := range w.c.Services {
			if !home.Copies[s].Running {
				return 502, nil
			}
		}
		return 200, nil
	}
}

// root is the helper container: on the home it installs the backup's data (the home's own set aside, kept as KeptAside when it holds writes
// the backup lacks) and puts the home's back; the rest it does (clearing, handing files over, archiving) changes nothing the world models.
type root struct{ w *World }

func (r root) Run(_ context.Context, _ []executor.Mount, script string) error {
	w, p := r.w, r.w.plans
	home, b := w.Hosts[w.c.Home], w.Hosts[p.from]
	switch {
	case !strings.Contains(script, "install-root") || strings.HasSuffix(script, "--clear"):
		return nil
	case strings.HasSuffix(script, "--restore"):
		if p.installed {
			for _, s := range w.c.Services {
				c := p.aside[s]
				home.Copies[s].Version, home.Copies[s].Writes = c.Version, c.Writes
			}
			p.installed = false
			w.logf("put the home's own data back")
		}
		return nil
	}
	if p.installed {
		return nil
	}
	for _, s := range w.c.Services {
		hc := home.Copies[s]
		p.aside[s] = Copy{Version: hc.Version, Writes: hc.Writes}
		if hv := hc.Version; hv > w.promotedFrom[s] && hv != b.Copies[s].Version {
			w.KeptAside[s] = hv
			w.logf("%s: the home's copy (to write %d) is kept aside", s, hv)
		}
		hc.Version, hc.Writes = b.Copies[s].Version, b.Copies[s].Writes
		w.logf("move %s's data home", s)
	}
	p.installed = true
	return nil
}

// asker is the home's API, asked by a backup: the receive request runs the home's receive plan, at once, on that backup's data.
type asker struct {
	w    *World
	from string
}

func (a asker) reach(home string) error {
	w := a.w
	if !w.Hosts[home].Up || !w.tailnet(a.from, home) {
		return errors.New("the home cannot be reached")
	}
	return nil
}

func (a asker) Receive(ctx context.Context, home, group, ref string) (api.ReceiveStatus, error) {
	if err := a.reach(home); err != nil {
		return api.ReceiveStatus{}, err
	}
	w, p := a.w, a.w.plans
	p.from = a.from
	id, err := failback.ReceiveID(group, ref)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	plan, err := failback.ReceivePlan(failback.Receive{M: p.m, Group: group, HomeDir: p.homeSteps.Home, DataDir: filepath.Join(p.dir, "homedata"),
		Bin: "/hermes", Steps: p.homeSteps, Stager: &replicate.Stager{Dir: failback.StageDir(p.homeSteps.Home, group)}, HealthTries: 1}, id)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	res, err := (&executor.Runner{DB: p.homeDB, Now: func() time.Time { return w.Now }, Logf: w.planLog}).Run(ctx, w.guard(plan, true, nil))
	if err != nil {
		return api.ReceiveStatus{Plan: id, Status: "refused", Error: err.Error()}, nil
	}
	if res.Status == state.PlanDone {
		p.installed = false // the backup's data is the home's own now: the next failback sets it aside afresh
	}
	if res.Status == state.PlanDone || (res.Err != nil && strings.Contains(res.Err.Error(), "point of no return")) {
		p.receivedEpoch = w.Epoch // past its point of no return the home holds the group again, finished or not
	}
	return a.Status(ctx, home, group, ref)
}

func (a asker) Status(ctx context.Context, home, group, ref string) (api.ReceiveStatus, error) {
	if err := a.reach(home); err != nil {
		return api.ReceiveStatus{}, err
	}
	id, _ := failback.ReceiveID(group, ref)
	rec, err := a.w.plans.homeDB.GetPlan(ctx, id)
	if err != nil || rec == nil {
		return api.ReceiveStatus{Plan: id, Status: "unknown"}, err
	}
	return api.ReceiveStatus{Plan: id, Status: rec.Status, Error: rec.Error}, nil
}
