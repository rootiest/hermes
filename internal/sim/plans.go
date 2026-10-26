// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package sim

// The decider's promotion and failback are the real plans (failback.PromotePlan and FailbackPlan, docs/m4.md E4a), run by the real executor on a
// state database of its own, and the home's receive is the real receive plan run by the home's executor on its own (E3c). The world stands in for
// what the plans act on: Cloudflare's pool, Docker Compose on each host, a container's health, the home's public address, the helper container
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
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// TempRoot is where worlds keep their state databases and files ("" is the system's temporary directory); a test points it at one it removes.
var TempRoot string

const simPool = "f15a7c0dc359306842f7b06d06e9638c"

// marker is the backup's promoted marker, relative to its home directory; groupMarker the group's own, which a group with later backups needs
// (docs/m4g.md), the same path on each.
const (
	marker      = "docker/standby/PROMOTED"
	groupMarker = "docker/failover/PROMOTED-SIM"
)

// plans is the machinery behind the plans: the manifest they are built from, the two hosts' executors and directories, the backup's lending
// window (in its memory: a restart loses it).
type plans struct {
	dir          string
	group        string
	marker       string // the group's promoted marker on a backup: marker, or groupMarker with later backups
	m            *manifest.Manifest
	deciderDB    *state.DB
	homeDB       *state.DB
	lender       *replicate.Lender
	deciderSteps *executor.Steps
	homeSteps    *executor.Steps
	installed    bool            // the home holds the backup's data, its own set aside
	aside        map[string]Copy // the home's own copies, set aside by the install
	deciderDown  bool
	// receivedEpoch is the epoch in which the home's receive was done: it holds the group again, and the fence leaves its copies alone
	receivedEpoch int64
}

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
	fmt.Fprintf(&b, "cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}\nfailover_groups:\n")
	fmt.Fprintf(&b, "  %s: {home: %s, backups: [%s]%s, check: {url: \"https://svc.example.dev/\", pool: %s}, receive: {}, failback: {verify: [{url: \"https://svc.example.dev/\"}]}}\n",
		group, w.c.Home, backups, own, simPool)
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
	if p.deciderDB, err = state.Open(filepath.Join(dir, "decider.db")); err == nil {
		p.homeDB, err = state.Open(filepath.Join(dir, "home.db"))
	}
	if err != nil {
		panic(err)
	}
	p.lender = &replicate.Lender{Out: filepath.Join(dir, "lend")}
	noSleep := func(context.Context, time.Duration) error { return nil }
	p.deciderSteps = &executor.Steps{Home: filepath.Join(dir, "backup"), Compose: compose{w, w.c.Backup}, Pools: pools{w}, Health: w.health(w.c.Backup),
		HTTP: w.http, Sleep: noSleep, Root: root{w}, Room: w.room}
	p.homeSteps = &executor.Steps{Home: filepath.Join(dir, "home"), Compose: compose{w, w.c.Home}, Health: w.health(w.c.Home), Sleep: noSleep, Root: root{w}}
	w.plans = p
}

// Close removes what the world kept on disk.
func (w *World) Close() {
	w.plans.deciderDB.Close()
	w.plans.homeDB.Close()
	os.RemoveAll(w.plans.dir)
}

// syncMarker reads the backup's promoted marker from its file, as the pulls and the fences do; each change is a new epoch.
func (w *World) syncMarker() {
	_, err := os.Stat(filepath.Join(w.plans.deciderSteps.Home, w.plans.marker))
	if set := err == nil; set != w.Marker {
		w.Marker = set
		w.Epoch++
		w.ownerSince = w.Now
	}
}

// restarted is the decider's process coming back: what it kept in memory (the lending window) is gone.
func (w *World) restarted() {
	w.plans.lender = &replicate.Lender{Out: filepath.Join(w.plans.dir, "lend")}
}

// crashed is how a step that kills the decider unwinds the executor without it recording anything more, as a process that dies.
type crashed struct{}

// guard injects the scenario's crash or failure before a step: CrashIn kills the decider, FailIn fails a step of the decider's plan once,
// HomeFailIn a step of the home's receive.
func (w *World) guard(p executor.Plan, home bool) executor.Plan {
	steps := make([]executor.Step, len(p.Steps))
	for i, st := range p.Steps {
		do, name := st.Do, st.Name
		st.Do = func(ctx context.Context) error {
			if !home && w.CrashIn > 0 {
				if w.CrashIn--; w.CrashIn == 0 {
					w.Hosts[w.c.Decider].Up = false
					w.logf("CRASH: the decider dies before %s", name)
					panic(crashed{})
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
		steps[i] = st
	}
	p.Steps = steps
	return p
}

// buildPlan is the decider's plan of kind, built from the manifest as the decider builds it.
func (w *World) buildPlan(kind string) (executor.Plan, error) {
	p := w.plans
	b := failback.Backup{M: p.m, Group: p.group, Self: w.c.Backup, HomeDir: p.deciderSteps.Home, Steps: p.deciderSteps, Lender: p.lender,
		Asker: asker{w}, HealthTries: 1, HTTPTries: 1, ReceiveWait: time.Minute, PollEvery: time.Minute}
	if kind == failback.KindPromote {
		return failback.PromotePlan(b)
	}
	return failback.FailbackPlan(b)
}

// repair is the decider's minute-by-minute repair of a degraded promotion (docs/m4.md): while the group is promoted and no failback is under
// way, the optional steps the promotion failed are run again.
func (w *World) repair() {
	p := w.plans
	if !w.Hosts[w.c.Decider].Up || !w.state.Promoted || w.state.Failback != nil {
		return
	}
	plan, err := w.buildPlan(failback.KindPromote)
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
	res, err := (&executor.Runner{DB: p.deciderDB, Now: func() time.Time { return w.Now }, Logf: w.planLog}).Repair(context.Background(), w.guard(plan, false))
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
func (w *World) runPlan(kind string) (err error) {
	p := w.plans
	defer w.syncMarker()
	plan, err := w.buildPlan(kind)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if running, _ := p.deciderDB.RunningPlan(ctx, p.group); running != nil {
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
	res, err := (&executor.Runner{DB: p.deciderDB, Now: func() time.Time { return w.Now }, Logf: w.planLog}).Continue(ctx, w.guard(plan, false))
	if err != nil {
		return err
	}
	if res.Status != state.PlanDone {
		w.logf("the %s plan ended %s: %v", kind, res.Status, res.Err)
		return fmt.Errorf("%s: %w", res.Status, res.Err)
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

// pools is Cloudflare's API: only the home's pool, reached by the decider over the internet.
type pools struct{ w *World }

func (p pools) SetEnabled(_ context.Context, pool string, enabled bool) error {
	w := p.w
	if !w.Hosts[w.c.Decider].Internet || w.CFDown {
		return errors.New("Cloudflare unreachable")
	}
	if pool != simPool {
		return fmt.Errorf("no pool %s", pool)
	}
	w.Pinned = !enabled
	if enabled {
		w.logf("unpin the pool")
	} else {
		w.logf("pin the pool to the backup")
	}
	return nil
}

// compose is Docker Compose on one host: a service's directory is docker/<service>.
type compose struct {
	w    *World
	host string
}

func (c compose) service(dir string) string { return path.Base(filepath.ToSlash(dir)) }

func (c compose) where() string {
	if c.host == c.w.c.Backup {
		return "on the backup"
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
	if !cp.Running && c.host == w.c.Backup {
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
	cp.Running = true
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
		if c.host == w.c.Backup {
			h.Capacity++
		}
	}
	w.logf("stop %s %s", s, c.where())
	return nil
}

// room is the backup's room check: the copies it would start must fit its capacity.
func (w *World) room(_ context.Context, services []string) error {
	b := w.Hosts[w.c.Backup]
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

// health is a container's health check on a host: healthy while its copy runs.
func (w *World) health(host string) func(context.Context, string) (string, error) {
	return func(_ context.Context, container string) (string, error) {
		if c := w.Hosts[host].Copies[container]; c != nil && c.Running && w.Hosts[host].Up {
			return "healthy", nil
		}
		return "unhealthy", nil
	}
}

// http is a URL fetched at the home's public address: it answers while the home is on the internet and runs every copy.
func (w *World) http(context.Context, string, string) (int, error) {
	home := w.Hosts[w.c.Home]
	if !home.Up || home.Hung || !home.Internet || !w.Hosts[w.c.Decider].Internet {
		return 0, errors.New("no answer")
	}
	for _, s := range w.c.Services {
		if !home.Copies[s].Running {
			return 502, nil
		}
	}
	return 200, nil
}

// root is the helper container: on the home it installs the backup's data (the home's own set aside, kept as KeptAside when it holds writes
// the backup lacks) and puts the home's back; the rest it does (clearing, handing files over, archiving) changes nothing the world models.
type root struct{ w *World }

func (r root) Run(_ context.Context, _ []executor.Mount, script string) error {
	w, p := r.w, r.w.plans
	home, b := w.Hosts[w.c.Home], w.Hosts[w.c.Backup]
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

// asker is the home's API: the receive request runs the home's receive plan, at once.
type asker struct{ w *World }

func (a asker) reach(home string) error {
	w := a.w
	if !w.Hosts[home].Up || !w.tailnet(w.c.Backup, home) {
		return errors.New("the home cannot be reached")
	}
	return nil
}

func (a asker) Receive(ctx context.Context, home, group, ref string) (api.ReceiveStatus, error) {
	if err := a.reach(home); err != nil {
		return api.ReceiveStatus{}, err
	}
	w, p := a.w, a.w.plans
	id, err := failback.ReceiveID(group, ref)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	plan, err := failback.ReceivePlan(failback.Receive{M: p.m, Group: group, HomeDir: p.homeSteps.Home, DataDir: filepath.Join(p.dir, "homedata"),
		Bin: "/hermes", Steps: p.homeSteps, Stager: &replicate.Stager{Dir: failback.StageDir(p.homeSteps.Home, group)}, HealthTries: 1}, id)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	res, err := (&executor.Runner{DB: p.homeDB, Now: func() time.Time { return w.Now }, Logf: w.planLog}).Run(ctx, w.guard(plan, true))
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
