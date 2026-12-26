// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// receiver runs this host's receive plans (docs/rollout/failover.md, M4d, E3c): a backup of a group this host is the home of asks, with a signed request, and
// the plan runs in the background; the backup looks at its status, and asks again when that says a restart interrupted the plan, which resumes it.
type receiver struct {
	ctx     context.Context
	m       *manifest.Manifest
	self    string
	home    string
	dataDir string
	bin     string
	db      *state.DB
	runner  *executor.Runner
	steps   *executor.Steps
	client  *http.Client
	sign    func(req *http.Request, body []byte, target string) error // the reads of the backup's lent copies; nil: no host key
	logf    func(string, ...any)
	// earlier says what a step cut short by a restart of Hermes still has at work here (earlierHelper); nil: not asked.
	earlier func(context.Context) error
	plans   sync.WaitGroup // those running in this process
	// build is failback.ReceivePlan unless a test sets it
	build func(failback.Receive, string) (executor.Plan, error)

	mu      sync.Mutex
	active  map[string]bool   // plans running in this process
	refused map[string]string // plans that could not start, and why
}

// startReceiver returns the receiver of a host that is the home of a group with a receive block, or nil.
func startReceiver(ctx context.Context, m *manifest.Manifest, self, home string) (*receiver, func()) {
	homeOf := false
	for _, g := range m.FailoverGroups {
		homeOf = homeOf || (g.Home == self && g.Receive != nil)
	}
	if !homeOf {
		return nil, func() {}
	}
	bin, err := os.Executable()
	if err == nil {
		bin, err = filepath.EvalSymlinks(bin)
	}
	if err != nil {
		log.Printf("hermes: receive: cannot find this binary (%v): this host cannot receive a failback", err)
		return nil, func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("hermes: receive: %v: this host cannot receive a failback", err)
		return nil, func() {}
	}
	killed := func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }
	ctx, cancel := context.WithCancel(ctx)
	r := &receiver{ctx: ctx, m: m, self: self, home: home, dataDir: dataDir(), bin: bin, db: db, logf: log.Printf,
		runner: &executor.Runner{DB: db, KillSwitch: killed, Logf: log.Printf},
		steps:  &executor.Steps{Home: home, Compose: executor.DockerCompose{}, Health: executor.DockerHealth, Root: executor.DockerRoot{}},
		client: &http.Client{Timeout: 10 * time.Minute}, sign: replicaSigner(m, self), earlier: earlierHelper(dockeract.New(dockeract.DefaultSocket), time.Now())}
	// a stopping Hermes ends the step it is on, and finishes an undo that has begun
	return r, func() { cancel(); r.plans.Wait(); db.Close() }
}

// earlierHelper is an error while a helper container from before started, when this Hermes began, still runs. Docker does not end it with the Hermes that
// started it, and the step it does must not be done again beside it.
func earlierHelper(d dockeract.API, started time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		cts, err := d.Containers(ctx)
		if err != nil {
			return err
		}
		for _, c := range cts {
			if c.State == "running" && strings.HasPrefix(c.Name, executor.HelperPrefix) && c.Created.Before(started) {
				return fmt.Errorf("the helper container %s, from before Hermes started, is still at work", c.Name)
			}
		}
		return nil
	}
}

// allowedCaller checks that this host is group's home and caller one of its backups.
func (r *receiver) allowedCaller(group, caller string) error {
	g, ok := r.m.FailoverGroups[group]
	if !ok || g.Home != r.self || g.Receive == nil || !slices.Contains(g.Backups, caller) {
		return fmt.Errorf("%w: %s is not a backup of a group %s receives", api.ErrNotAllowed, caller, r.self)
	}
	return nil
}

// allowed checks that, and gives the receive plan's id.
func (r *receiver) allowed(group, caller, ref string) (string, error) {
	if err := r.allowedCaller(group, caller); err != nil {
		return "", err
	}
	return failback.ReceiveID(group, ref)
}

func (r *receiver) plan(group, caller, id string) (executor.Plan, error) {
	build := r.build
	if build == nil {
		build = failback.ReceivePlan
	}
	return build(failback.Receive{M: r.m, Group: group, HomeDir: r.home, DataDir: r.dataDir, Bin: r.bin, Steps: r.steps,
		Stager: &replicate.Stager{From: "http://" + net.JoinHostPort(r.m.Hosts[caller].Tailnet, strconv.Itoa(api.DefaultPort)),
			Dir: failback.StageDir(r.home, group), Host: caller, Client: r.client, Sign: r.sign, Logf: r.logf}}, id)
}

// Receive starts the plan, or resumes it when it is recorded as running and not running here (a restart interrupted it).
func (r *receiver) Receive(group, caller, ref string) (api.ReceiveStatus, error) {
	id, err := r.allowed(group, caller, ref)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	return r.start(id, fmt.Sprintf("%s asks for group %s's data", caller, group), func() (executor.Plan, error) { return r.plan(group, caller, id) },
		func() { r.pruneArchives(group, id) })
}

// pruneArchives removes the archives earlier receives of the group left on this home (~/.hermes-failback/<group>/before-*.tgz) once the receive id has
// succeeded, keeping the newest failback.ArchivesKept: each is a whole copy of the group's data. The archive of a receive that failed, still
// runs, or left a service not started is kept, and so is id's own. Failing to remove one is said and changes nothing else.
func (r *receiver) pruneArchives(group, id string) {
	protect := func(plan string) bool {
		if plan == id {
			return true
		}
		rec, err := r.db.GetPlan(r.ctx, plan)
		return err != nil || (rec != nil && ((rec.Status != state.PlanDone && rec.Status != state.PlanUndone) || executor.DecodeDegraded(rec.Error) != nil))
	}
	removed, err := failback.PruneArchives(r.home, group, failback.ArchivesKept, protect)
	if len(removed) > 0 {
		r.logf("hermes: receive %s: removed %d older archive(s) of group %s (the newest %d kept): %s", id, len(removed), group, failback.ArchivesKept,
			strings.Join(removed, ", "))
	}
	if err != nil {
		r.logf("hermes: receive %s: removing older archives: %v", id, err)
	}
}

// start runs the plan in the background unless it already runs here, and reports how it stands. done, when set, runs once the plan has ended with every
// step done.
func (r *receiver) start(id, why string, build func() (executor.Plan, error), done func()) (api.ReceiveStatus, error) {
	r.mu.Lock()
	if r.active == nil {
		r.active, r.refused = map[string]bool{}, map[string]string{}
	}
	start := !r.active[id]
	if start {
		r.active[id] = true
		delete(r.refused, id)
	}
	r.mu.Unlock()
	if start {
		p, err := build()
		if err != nil {
			r.mu.Lock()
			delete(r.active, id)
			r.mu.Unlock()
			return api.ReceiveStatus{}, err
		}
		r.logf("hermes: receive: %s (%s)", why, id)
		r.plans.Add(1)
		go func() {
			defer r.plans.Done()
			var res executor.Result
			err := r.clear(id)
			if err == nil {
				res, err = r.runner.Run(r.ctx, p)
			}
			switch {
			case err != nil:
				r.logf("hermes: receive %s did not start: %v", id, err)
			case res.Err != nil:
				r.logf("hermes: receive %s: %s: %v", id, res.Status, res.Err)
			default:
				r.logf("hermes: receive %s: %s", id, res.Status)
				if done != nil && res.Status == state.PlanDone && len(res.Degraded) == 0 {
					done()
				}
			}
			r.mu.Lock()
			delete(r.active, id)
			if err != nil {
				r.refused[id] = err.Error()
			}
			r.mu.Unlock()
		}()
	}
	return r.status(id)
}

// clear says why the plan cannot be carried on yet: it was cut short, and what it had started is still at work. The backup asks again.
func (r *receiver) clear(id string) error {
	if r.earlier == nil {
		return nil
	}
	if rec, err := r.db.GetPlan(r.ctx, id); err != nil || rec == nil || rec.Status != state.PlanRunning {
		return err
	}
	return r.earlier(r.ctx)
}

// quiesceID is the id of the quiesce (or, with start, unquiesce) plan a backup asks for.
func (r *receiver) quiesceID(group, caller, ref string, start bool) (string, error) {
	if err := r.allowedCaller(group, caller); err != nil {
		return "", err
	}
	kind := failback.KindQuiesce
	if start {
		kind = failback.KindUnquiesce
	}
	return failback.QuiesceID(group, kind, ref)
}

// Quiesce stops this host's services of the group (or starts them again) for a drill (docs/rollout/failover.md, M4e).
func (r *receiver) Quiesce(group, caller, ref string, start bool) (api.ReceiveStatus, error) {
	id, err := r.quiesceID(group, caller, ref, start)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	build := failback.QuiescePlan
	what := "stops"
	if start {
		build, what = failback.UnquiescePlan, "starts"
	}
	return r.start(id, fmt.Sprintf("%s asks this host to %s group %s's services (a drill)", caller, strings.TrimSuffix(what, "s"), group), func() (executor.Plan, error) {
		return build(failback.Receive{M: r.m, Group: group, HomeDir: r.home, DataDir: r.dataDir, Bin: r.bin, Steps: r.steps}, id)
	}, nil)
}

// QuiesceStatus reports it.
func (r *receiver) QuiesceStatus(group, caller, ref string, start bool) (api.ReceiveStatus, error) {
	id, err := r.quiesceID(group, caller, ref, start)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	return r.status(id)
}

// Status reports the plan.
func (r *receiver) Status(group, caller, ref string) (api.ReceiveStatus, error) {
	id, err := r.allowed(group, caller, ref)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	return r.status(id)
}

func (r *receiver) status(id string) (api.ReceiveStatus, error) {
	r.mu.Lock()
	why, refused := r.refused[id]
	running := r.active[id]
	r.mu.Unlock()
	rec, err := r.db.GetPlan(context.Background(), id)
	switch {
	case err != nil:
		return api.ReceiveStatus{}, err
	case rec != nil && rec.Status == state.PlanRunning && !running:
		// recorded as running and not run by this process: a restart interrupted it, and only the request again (Receive, Quiesce) carries it on.
		// why says that it did ask and the plan could not go on (the kill switch)
		return api.ReceiveStatus{Plan: id, Status: api.ReceiveInterrupted, Done: rec.Done, Steps: len(rec.Steps), Error: cmp.Or(why, executor.ErrorText(rec.Error))}, nil
	case rec != nil:
		return api.ReceiveStatus{Plan: id, Status: rec.Status, Done: rec.Done, Steps: len(rec.Steps), Error: executor.ErrorText(rec.Error)}, nil
	case refused:
		return api.ReceiveStatus{Plan: id, Status: "refused", Error: why}, nil
	case running:
		return api.ReceiveStatus{Plan: id, Status: "starting"}, nil
	}
	return api.ReceiveStatus{Plan: id, Status: "unknown"}, nil
}
