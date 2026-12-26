// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Plan kinds of the first backup.
const (
	KindPromote  = "promote"
	KindFailback = "failback"
	KindMove     = "move"
)

// Asker asks a group's home to receive its data, and how the receive stands (docs/api.md, /v1/failover/receive).
type Asker interface {
	Receive(ctx context.Context, home, group, ref string) (api.ReceiveStatus, error)
	Status(ctx context.Context, home, group, ref string) (api.ReceiveStatus, error)
}

// HTTPAsker is the Asker over the hosts' API, the request signed with this host's key.
type HTTPAsker struct {
	URL    func(host string) string // the host's API, http://<tailnet>:<port>
	Sign   func(req *http.Request, body []byte, target string) error
	Client *http.Client
}

func (a HTTPAsker) do(req *http.Request) (api.ReceiveStatus, error) {
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return api.ReceiveStatus{}, fmt.Errorf("the home answered %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var st api.ReceiveStatus
	if err := json.Unmarshal(b, &st); err != nil {
		return api.ReceiveStatus{}, fmt.Errorf("the home's answer: %w", err)
	}
	return st, nil
}

// Receive is the signed POST.
func (a HTTPAsker) Receive(ctx context.Context, home, group, ref string) (api.ReceiveStatus, error) {
	body, _ := json.Marshal(map[string]string{"group": group, "ref": ref})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL(home)+"/v1/failover/receive", bytes.NewReader(body))
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := a.Sign(req, body, home); err != nil {
		return api.ReceiveStatus{}, fmt.Errorf("signing the request: %w", err)
	}
	return a.do(req)
}

// Status is the GET.
func (a HTTPAsker) Status(ctx context.Context, home, group, ref string) (api.ReceiveStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL(home)+"/v1/failover/receive/"+url.PathEscape(group)+"/"+url.PathEscape(ref), nil)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	return a.do(req)
}

// Quiesce is the signed POST that has the home stop (start false) or start (start true) the group's services, for a drill of a real group.
func (a HTTPAsker) Quiesce(ctx context.Context, home, group, ref string, start bool) (api.ReceiveStatus, error) {
	body, _ := json.Marshal(map[string]string{"group": group, "ref": ref, "action": quiesceAction(start)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL(home)+"/v1/failover/quiesce", bytes.NewReader(body))
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := a.Sign(req, body, home); err != nil {
		return api.ReceiveStatus{}, fmt.Errorf("signing the request: %w", err)
	}
	return a.do(req)
}

// QuiesceStatus is the GET.
func (a HTTPAsker) QuiesceStatus(ctx context.Context, home, group, ref string, start bool) (api.ReceiveStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL(home)+"/v1/failover/quiesce/"+url.PathEscape(group)+"/"+url.PathEscape(ref)+"?action="+quiesceAction(start), nil)
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	return a.do(req)
}

func quiesceAction(start bool) string {
	if start {
		return "start"
	}
	return "stop"
}

// Quiescer is what asking a home to stop or start the group's services needs: HTTPAsker.
type Quiescer interface {
	Quiesce(ctx context.Context, home, group, ref string, start bool) (api.ReceiveStatus, error)
	QuiesceStatus(ctx context.Context, home, group, ref string, start bool) (api.ReceiveStatus, error)
}

// QuiesceHome asks the home to stop (or start) the group's services, named by ref, and waits for it to say done. A request asked again with the
// same ref is the same plan, so this is safe to repeat. Anything but done within wait is an error (an undone plan started what it had stopped again).
// A home that took the request and then does not answer, or says its plan was interrupted, has a Hermes that restarts: it is asked again until wait.
func QuiesceHome(ctx context.Context, q Quiescer, home, group, ref string, start bool, every, wait time.Duration) error {
	st, err := q.Quiesce(ctx, home, group, ref, start)
	if err != nil {
		return fmt.Errorf("asking %s: %w", home, err)
	}
	for waited := time.Duration(0); ; waited += every {
		switch {
		case err != nil:
		case st.Status == state.PlanDone:
			return nil
		case st.Status == state.PlanUndone || st.Status == state.PlanFailed || st.Status == "refused":
			return fmt.Errorf("%s: the plan %s ended %s: %s", home, st.Plan, st.Status, st.Error)
		}
		if waited >= wait {
			if err != nil {
				return fmt.Errorf("asking %s, %s after it took the request: %w", home, wait, err)
			}
			return fmt.Errorf("%s: the plan %s was still %s after %s", home, st.Plan, st.Status, wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
		look := q.QuiesceStatus
		if err == nil && (st.Status == api.ReceiveInterrupted || st.Status == "unknown") {
			look = q.Quiesce // only the request carries an interrupted plan on
		}
		var now api.ReceiveStatus
		if now, err = look(ctx, home, group, ref, start); err == nil {
			st = now
		}
	}
}

// TailnetURL is a host's API on its tailnet address.
func TailnetURL(m *manifest.Manifest) func(string) string {
	return func(h string) string {
		return "http://" + net.JoinHostPort(m.Hosts[h].Tailnet, strconv.Itoa(api.DefaultPort))
	}
}

// AskReceive asks the home to receive the group's data, named after this plan, and waits for its receive to end (failback-*.sh's ssh to the
// forced-command key). Done passes; undone or refused (the home put its data back, or never began) fails, and this plan is undone: the backup's
// copies start again. A receive that failed after the home began to serve ends this plan without undoing it (two writers otherwise), and so
// does a home that stops answering after it has answered once, since it may be serving, or one a plan resumed at this step cannot reach; a home that
// never answered is taken not to have the request, and this plan is undone.
func AskReceive(a Asker, home, group string, wait, every time.Duration, sleep func(context.Context, time.Duration) error) executor.Step {
	return executor.Step{Name: fmt.Sprintf("ask %s to receive group %s's data, and wait", home, group), Do: func(ctx context.Context) error {
		if sleep == nil {
			sleep = func(ctx context.Context, d time.Duration) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(d):
					return nil
				}
			}
		}
		ref := executor.PlanID(ctx)
		if ref == "" {
			return errors.New("not in a plan: the request is named after it")
		}
		// a plan resumed at this step may have asked before the restart: a home that does not answer now may be serving
		heard, asked := executor.Again(ctx), false
		var last error
		for waited := time.Duration(0); ; waited += every {
			var st api.ReceiveStatus
			var err error
			if asked {
				st, err = a.Status(ctx, home, group, ref)
			} else {
				st, err = a.Receive(ctx, home, group, ref)
			}
			if err == nil {
				heard = true
				switch st.Status {
				case "done":
					return nil
				case "undone", "refused":
					return fmt.Errorf("%s's receive %s: %s", home, st.Status, st.Error)
				case "failed":
					return executor.NoReturn(fmt.Errorf("%s's receive failed after it began to serve: %s", home, st.Error))
				case "unknown", api.ReceiveInterrupted:
					asked = false // it has no record of the request, or a restart of its Hermes left the plan unfinished: asking again is the same plan
					if st.Error != "" {
						last = fmt.Errorf("%s: %s", st.Status, st.Error)
					}
				default:
					asked = true
				}
			} else {
				last = err
			}
			if waited >= wait {
				if !heard {
					return fmt.Errorf("%s never answered (%v): it cannot have the request", home, last)
				}
				return executor.NoReturn(fmt.Errorf("%s's receive did not end within %s (last: %v): it may be serving", home, wait, last))
			}
			if err := sleep(ctx, every); err != nil {
				return err
			}
		}
	}}
}

// MakeReadable hands standby copies a root process wrote 0600 (Portainer's) to Hermes's user before they are lent, in the helper container
// (failback-fwd.sh's chown). Nothing to undo: the next pull writes them again.
func MakeReadable(root executor.Root, homeDir string, paths []string, uid, gid int) executor.Step {
	return executor.Step{Name: "hand " + strings.Join(paths, ", ") + " to Hermes's user", Do: func(ctx context.Context) error {
		var q []string
		for _, p := range paths {
			if p == "" || strings.HasPrefix(p, "/") || strings.Contains("/"+p+"/", "/../") {
				return fmt.Errorf("not a path under the home directory: %q", p)
			}
			q = append(q, shQuote("/h/"+p))
		}
		script := fmt.Sprintf("set -e; for p in %s; do [ -e \"$p\" ] && chown -R %d:%d \"$p\"; done; true", strings.Join(q, " "), uid, gid)
		return root.Run(ctx, []executor.Mount{{Host: homeDir, Container: "/h"}}, script)
	}}
}

// Backup is what the first backup's plans are built from.
type Backup struct {
	M       *manifest.Manifest
	Group   string
	Self    string // the backup the plans run on: any of the group's (docs/rollout/second-backup.md)
	HomeDir string
	Steps   *executor.Steps
	Lender  *replicate.Lender
	Asker   Asker
	// StandbyReport makes the standby readiness check and records and tells what it found (docs/rollout/failover.md). It is the promotion's first step and it never
	// stops the promotion: a promotion with a known gap (a service that cannot start) beats none. nil: no such step.
	StandbyReport func(ctx context.Context)
	// WaitInstalls waits for the installs into these services' standby copies that run on this host to end. A promotion calls it once its marker is set
	// (which starts no more of them) and before it starts the copies, and goes on whatever it finds. nil: not waited for.
	WaitInstalls func(ctx context.Context, services []string)
	// Quiet asks the home to stop (and, undone, start) the group's services: a move's first change (docs/rollout/gitea-move.md). HTTPAsker.
	Quiet Quiescer
	// LastCopy takes the stopped home's last copy of a service's data and installs it here: a move's (docs/rollout/gitea-move.md).
	LastCopy func(ctx context.Context, service string) error
	// Ran says which copy of the group has run on this host since a time ("" for none): a promotion that has started one is not undone by a later run,
	// since that copy may hold writes no other has. nil: not looked at.
	Ran func(ctx context.Context, since time.Time) (string, error)
	UID int // Hermes's user, for MakeReadable
	GID int
	// waits (defaults: 20 tries 3 s apart for a container's health, 12 tries 5 s apart for a URL, 2 h for the lending window, 1 h for the
	// home's receive, polled every 10 s)
	HealthTries int
	HealthEvery time.Duration
	HTTPTries   int
	HTTPEvery   time.Duration
	LendFor     time.Duration
	ReceiveWait time.Duration
	PollEvery   time.Duration
}

func (b Backup) defaults() Backup {
	if b.HealthTries <= 0 {
		b.HealthTries = 20
	}
	if b.HealthEvery <= 0 {
		b.HealthEvery = 3 * time.Second
	}
	if b.HTTPTries <= 0 {
		b.HTTPTries = 12
	}
	if b.HTTPEvery <= 0 {
		b.HTTPEvery = 5 * time.Second
	}
	if b.LendFor <= 0 {
		b.LendFor = 2 * time.Hour
	}
	if b.ReceiveWait <= 0 {
		b.ReceiveWait = time.Hour
	}
	if b.PollEvery <= 0 {
		b.PollEvery = 10 * time.Second
	}
	return b
}

// copyOn is where a service of the group runs its copy on the backup: its compose directory there and, for a live service (the hub), only its
// standby containers.
func (b Backup) copyOn(id string) (string, []string) {
	s := b.M.Services[id]
	if s.Home == "" {
		return s.ComposeDir(b.Self), s.StandbyContainers[b.Self]
	}
	return s.ComposeDir(b.Self), nil
}

func (b Backup) group() (manifest.FailoverGroup, error) {
	g, ok := b.M.FailoverGroups[b.Group]
	switch {
	case !ok:
		return g, fmt.Errorf("no failover group %q", b.Group)
	case !slices.Contains(g.Backups, b.Self):
		return g, fmt.Errorf("%s is not a backup of group %s", b.Self, b.Group)
	case g.Check == nil && !g.Drill:
		return g, fmt.Errorf("group %s has no check: no pool to pin", b.Group)
	case b.M.GroupMarker(b.Group) == "":
		return g, fmt.Errorf("group %s has no promoted marker on %s", b.Group, b.Self)
	}
	return g, nil
}

// stopHere are the group's promote.stop services that run on this backup: the list names them for every backup, and each stops and starts only
// its own (docs/rollout/second-backup.md; the compose directory alone could be another host's service of the same name).
func (b Backup) stopHere(g manifest.FailoverGroup) []string {
	var out []string
	if g.Promote != nil {
		for _, id := range g.Promote.Stop {
			if b.M.Services[id].Home == b.Self {
				out = append(out, id)
			}
		}
	}
	return out
}

// DNSSettle is how long past the target's TTL a failback waits, after pointing the target home, before it starts what the promotion stopped:
// resolvers and clients hold an answer a little past its TTL.
const DNSSettle = 30 * time.Second

// pool is the home's Cloudflare pool the plan pins and unpins; "" for a drill group without one, whose plans pin nothing.
func pool(g manifest.FailoverGroup) string {
	if g.Check == nil {
		return ""
	}
	return g.Check.Pool
}

// startCopies starts the group's copies here, the start_first ones first, each waited for until healthy; the first wait (or, with none, the
// first start) is the point of no return: from then on the copies serve.
func (b Backup) startCopies(g manifest.FailoverGroup) []executor.Step {
	var first []manifest.StartFirst
	if g.Receive != nil {
		first = g.Receive.StartFirst
	}
	var steps []executor.Step
	started := map[string]bool{}
	for i, f := range first {
		started[f.Service] = true
		dir, cs := b.copyOn(f.Service)
		steps = append(steps, b.Steps.Start(dir, cs...))
		w := b.Steps.WaitHealthy(f.Healthy, b.HealthTries, b.HealthEvery)
		w.Commit = i == 0
		steps = append(steps, w)
	}
	committed := len(first) > 0
	for _, id := range b.M.GroupServices(b.Group) {
		if started[id] {
			continue
		}
		dir, cs := b.copyOn(id)
		st := b.Steps.Start(dir, cs...)
		if !committed {
			st.Commit, committed = true, true
		}
		steps = append(steps, st)
	}
	// Once a copy serves (the point of no return) the rest are independent: one that fails to start is recorded and the plan goes on (the old
	// promote.sh looped over the services, so a broken one cost only itself), and the plan ends degraded with the list; Repair runs them again.
	committed = false
	for i := range steps {
		if committed {
			steps[i].Optional = true
		}
		committed = committed || steps[i].Commit
	}
	return steps
}

// markPromoted is the step that sets the promotion's marker, which no install begins after, and lets those that run end (WaitInstalls).
func (b Backup) markPromoted() executor.Step {
	st := b.Steps.SetMarker(b.M.GroupMarker(b.Group))
	if b.WaitInstalls == nil {
		return st
	}
	var replicated []string
	for _, id := range b.M.GroupServices(b.Group) {
		if b.M.Services[id].Replica != nil {
			replicated = append(replicated, id)
		}
	}
	set := st.Do
	st.Do = func(ctx context.Context) error {
		if err := set(ctx); err != nil {
			return err
		}
		b.WaitInstalls(ctx, replicated)
		return nil
	}
	return st
}

// PromotePlan is the first backup's promotion (promote.sh, promote-rev.sh): pin the home's pool first (a recovering home cannot take traffic back
// before its data is brought up to date; with no pool, point the group's DNS target here instead), set the promoted marker (the pulls stop overwriting the copies) and let an install that runs end, stop what must not run while it
// serves (the CI runner), start the copies. Once the first copy is healthy it serves: the point of no return.
func PromotePlan(b Backup) (executor.Plan, error) {
	b = b.defaults()
	g, err := b.group()
	if err != nil {
		return executor.Plan{}, err
	}
	var steps []executor.Step
	if b.StandbyReport != nil {
		steps = append(steps, executor.Step{Name: "check the standby is ready (told, and the promotion goes on)", Do: func(ctx context.Context) error {
			b.StandbyReport(ctx)
			return nil
		}})
	}
	if b.Steps.Room != nil {
		steps = append(steps, b.Steps.CheckRoom(b.M.GroupServices(b.Group)))
	}
	target, home, here := b.M.DNS.GroupTarget(b.Group), b.M.Hosts[g.Home].Public, b.M.Hosts[b.Self].Public
	p := pool(g)
	if p != "" {
		steps = append(steps, b.Steps.Pin(p, g.Home))
	}
	if target != "" && p == "" {
		// with no pool, the group's target is what routes (docs/flip.md, step 4): pointed first, as the pin was, and undone by pointing it home
		steps = append(steps, b.Steps.PointTarget(target, here, b.Self, home))
	}
	steps = append(steps, b.markPromoted())
	for _, id := range b.stopHere(g) {
		steps = append(steps, b.Steps.Stop(b.M.Services[id].ComposeDir(b.Self)))
	}
	copies := b.startCopies(g)
	for i := range copies {
		// a start that fails part way leaves some of its containers running, and the undo clears the marker that keeps the replica off their data
		copies[i].UndoFailed = copies[i].Undo != nil
		if copies[i].Undo != nil {
			copies[i].Keep = b.Ran
		}
		if copies[i].Commit {
			break
		}
	}
	steps = append(steps, copies...)
	if target != "" && p != "" {
		// while a load balancer answers for the target, the pin routes and the record only follows (for when the load balancer goes): last, and
		// a failure is the plan's to report, not to undo the promotion for
		st := b.Steps.PointTarget(target, here, b.Self, "")
		st.Optional = true
		steps = append(steps, st)
	}
	return executor.Plan{Group: b.Group, Kind: KindPromote, Steps: steps, Over: []string{KindFailback, KindMove}}, nil
}

// MovePlan is a planned move of the group to its first backup (docs/rollout/gitea-move.md, P2): the owner's command, not a decision, and a promotion's steps but
// for two things. The home stops the group's services first, so nothing writes there any more; and each service's data is the stopped home's last
// copy, taken and installed now, not the standby's last scheduled one. The promoted marker is set before that copy, so that this host's own
// replica keeps away from what it installs (and, once the copies run, never installs over them). Before the first copy is healthy, any failure
// undoes the steps done: the copies stopped here, the marker cleared, the home's services started again. After it the group's target is pointed
// here. What follows a move is the manifest's: the group's home becomes this host.
func MovePlan(b Backup) (executor.Plan, error) {
	b = b.defaults()
	g, err := b.group()
	if err != nil {
		return executor.Plan{}, err
	}
	if g.Receive == nil {
		return executor.Plan{}, fmt.Errorf("group %s has no receive block: its home cannot be asked to stop its services", b.Group)
	}
	if b.Quiet == nil || b.LastCopy == nil {
		return executor.Plan{}, fmt.Errorf("a move needs a way to ask %s to stop and to take its last copy", g.Home)
	}
	if pool(g) != "" {
		return executor.Plan{}, fmt.Errorf("group %s has a Cloudflare pool: a move points the group's DNS target, so the group must have none", b.Group)
	}
	target := b.M.DNS.GroupTarget(b.Group)
	if target == "" {
		return executor.Plan{}, fmt.Errorf("group %s has no DNS target to point here", b.Group)
	}
	services := b.M.GroupServices(b.Group)
	for _, id := range services {
		if b.M.Services[id].Replica == nil {
			return executor.Plan{}, fmt.Errorf("%s has no replica: nothing would bring its data here", id)
		}
	}
	home, here := b.M.Hosts[g.Home].Public, b.M.Hosts[b.Self].Public
	var steps []executor.Step
	if b.Steps.Room != nil {
		steps = append(steps, b.Steps.CheckRoom(services))
	}
	steps = append(steps, executor.Step{Name: "check " + target + " points at " + g.Home, Do: func(ctx context.Context) error {
		if b.Steps.DNS == nil {
			return executor.ErrNoDNS
		}
		now, err := b.Steps.DNS.Address(ctx, target)
		if err != nil {
			return err
		}
		if now != home {
			return fmt.Errorf("%s points at %q, not %s's %s: the group is not at home", target, now, g.Home, home)
		}
		return nil
	}})
	// the request is named by the plan, so a resumed plan asks the same request again, and its undo starts what that one stopped
	quiet := func(start bool) func(context.Context) error {
		return func(ctx context.Context) error {
			id := executor.PlanID(ctx)
			if id == "" {
				return errors.New("the move's plan has no id to name its request to the home by")
			}
			return QuiesceHome(ctx, b.Quiet, g.Home, b.Group, "move-"+id, start, 2*time.Second, 5*time.Minute)
		}
	}
	// a failed step's own Undo is never run: a stop that did not end in time (the home's plan still running) waits for it to end, whichever way,
	// and starts the home again itself, so that a failed move never leaves the home stopped
	stop := func(ctx context.Context) error {
		err := quiet(false)(ctx)
		if err == nil {
			return nil
		}
		id := "move-" + executor.PlanID(ctx)
		_ = QuiesceHome(ctx, b.Quiet, g.Home, b.Group, id, false, 5*time.Second, 15*time.Minute)
		if serr := quiet(true)(ctx); serr != nil {
			return errors.Join(err, fmt.Errorf("starting %s's services again failed too, start them by hand: %w", g.Home, serr))
		}
		return err
	}
	steps = append(steps, executor.Step{Name: "stop the group's services on " + g.Home, Do: stop, Undo: quiet(true)})
	steps = append(steps, b.Steps.SetMarker(b.M.GroupMarker(b.Group)))
	for _, id := range services {
		steps = append(steps, executor.Step{Name: "take " + g.Home + "'s last copy of " + id + " and install it here",
			Do: func(ctx context.Context) error { return b.LastCopy(ctx, id) }})
	}
	// before the point of no return, a start that fails part way (compose up started some containers) stops what it started itself: its own Undo
	// is never run, and the undo of the steps before it starts the home again, so a half-started copy here would be a second writer
	copies := b.startCopies(g)
	for i := range copies {
		do, undo := copies[i].Do, copies[i].Undo
		if undo != nil {
			copies[i].Do = func(ctx context.Context) error {
				err := do(ctx)
				if err != nil {
					if uerr := undo(ctx); uerr != nil {
						return errors.Join(err, fmt.Errorf("stopping what it started: %w", uerr))
					}
				}
				return err
			}
		}
		if copies[i].Commit {
			break
		}
	}
	steps = append(steps, copies...)
	steps = append(steps, b.Steps.PointTarget(target, here, b.Self, ""))
	return executor.Plan{Group: b.Group, Kind: KindMove, Steps: steps}, nil
}

// FailbackPlan is the first backup's failback (failback-fwd.sh, failback-rev.sh): stop the copies here (their data is now at rest; undone by
// starting them), hand root-only standby files to Hermes's user, lend the copies to the home, ask it to receive and wait (its receive done is the
// point of no return: before it, any failure starts the copies here again), check that the home answers at its public address, close the window,
// unpin the home's pool, clear the marker, start the CI runner again. The bash scripts started the copies here again when that check failed after
// the home had taken the data: the simulator showed it can leave two writers, or none.
func FailbackPlan(b Backup) (executor.Plan, error) {
	b = b.defaults()
	g, err := b.group()
	if err != nil {
		return executor.Plan{}, err
	}
	if g.Failback == nil || len(g.Failback.Verify) == 0 {
		return executor.Plan{}, fmt.Errorf("group %s has no failback block: nothing says how the home is checked", b.Group)
	}
	if g.Receive == nil {
		return executor.Plan{}, fmt.Errorf("group %s has no receive block: its home cannot receive", b.Group)
	}
	var steps []executor.Step
	for _, id := range b.M.GroupServices(b.Group) {
		dir, cs := b.copyOn(id)
		steps = append(steps, b.Steps.Stop(dir, cs...))
	}
	var readable []string
	for _, id := range g.Failback.Readable {
		for _, d := range b.M.Services[id].Data {
			if p := BackupPath(d); !slices.Contains(readable, p) {
				readable = append(readable, p)
			}
		}
	}
	var outer []string // a path inside another is handed over with it
	for _, p := range readable {
		inside := false
		for _, o := range readable {
			if _, in := under(o, p); in {
				inside = true
			}
		}
		if !inside {
			outer = append(outer, p)
		}
	}
	if readable = outer; len(readable) > 0 {
		steps = append(steps, MakeReadable(b.Steps.Root, b.HomeDir, readable, b.UID, b.GID))
	}
	// The home's receive done is the point of no return: the home has passed its own (its copies serve), so starting the copies here again
	// after it could make two writers. A home that then does not answer at its public address is a person's to look at, not undone.
	ask := AskReceive(b.Asker, g.Home, b.Group, b.ReceiveWait, b.PollEvery, b.Steps.Sleep)
	ask.Commit = true
	ask.Keep = func(context.Context, time.Time) (string, error) {
		return g.Home + " may have the data, and serve it", nil
	}
	steps = append(steps, Lend(b.Lender, b.M, b.Group, g.Home, b.HomeDir, b.LendFor), ask)
	public := b.M.Hosts[g.Home].Public
	for _, v := range g.Failback.Verify {
		ok := executor.Below500
		if v.Status != 0 {
			want := v.Status
			ok = func(code int) bool { return code == want }
		}
		steps = append(steps, b.Steps.WaitHTTP(v.URL, public, ok, b.HTTPTries, b.HTTPEvery))
	}
	steps = append(steps, EndLend(b.Lender))
	p := pool(g)
	if p != "" {
		steps = append(steps, b.Steps.Unpin(p, g.Home))
	}
	if target := b.M.DNS.GroupTarget(b.Group); target != "" {
		// the group's target home again: what routes when there is no pool; with one, the record only follows, and a failure is reported
		st := b.Steps.PointTarget(target, public, g.Home, "")
		st.Optional = p != ""
		steps = append(steps, st)
	}
	steps = append(steps, b.Steps.ClearMarker(b.M.GroupMarker(b.Group)))
	stopped := b.stopHere(g)
	if target := b.M.DNS.GroupTarget(b.Group); target != "" && len(stopped) > 0 {
		// what the promotion stopped (the CI runner) reaches the group's services by their public names: started while an answer from before the
		// target moved home is still held, it connects to this host's own Caddy, which answers 502 now, and stays stuck there (hermes #189)
		ttl := time.Duration(b.M.DNS.TargetTTL())*time.Second + DNSSettle
		steps = append(steps, b.Steps.Wait(ttl, "for the old answers for "+target+" to expire"))
	}
	for _, id := range stopped {
		st := b.Steps.Start(b.M.Services[id].ComposeDir(b.Self))
		st.Undo = nil
		steps = append(steps, st)
	}
	return executor.Plan{Group: b.Group, Kind: KindFailback, Steps: steps, Over: []string{KindPromote}}, nil
}

// Describe is a plan in one line, for a record: how many steps, each by name, and where the point of no return is.
func Describe(p executor.Plan) string {
	names := p.Names()
	commit := ""
	for i, s := range p.Steps {
		if s.Commit {
			commit = fmt.Sprintf("; the point of no return is step %d", i+1)
			break
		}
	}
	return fmt.Sprintf("the %s plan, %d steps: %s%s", p.Kind, len(names), strings.Join(names, "; "), commit)
}

// Room is a promotion's room check on its backup (design.md 7.3, the owner's choice of 2026-10-19): the group's memory budgets and those of
// what keeps running on the backup (its own services and live ones, less what the promotion stops) must fit in the backup's memory less a margin
// of 15 %, at least 300 MB, for the host and Hermes. A service without a budget counts as nothing, and is named.
type Room struct {
	Group, Others int      // MB: the group's budgets, and those of what keeps running here
	Unbudgeted    []string // services counted as nothing
	Total, Margin int      // MB: the host's memory, and the margin kept free
}

// Fits says whether the promotion has room.
func (r Room) Fits() bool { return r.Group+r.Others <= r.Total-r.Margin }

func (r Room) String() string {
	s := fmt.Sprintf("needs %d MB (the group %d, what keeps running here %d) of %d MB after a margin of %d", r.Group+r.Others, r.Group, r.Others, r.Total-r.Margin, r.Margin)
	if len(r.Unbudgeted) > 0 {
		s += fmt.Sprintf("; %d without a budget count as nothing: %s", len(r.Unbudgeted), strings.Join(r.Unbudgeted, ", "))
	}
	return s
}

// RoomOn is the room a promotion of group needs on host self, from the manifest.
func RoomOn(m *manifest.Manifest, group, self string) (Room, error) {
	total := m.Hosts[self].RAMMB
	if total <= 0 {
		return Room{}, fmt.Errorf("the manifest gives %s no ram_mb: its room cannot be judged", self)
	}
	r := Room{Total: total, Margin: max(total*15/100, 300)}
	var stop []string
	if g := m.FailoverGroups[group]; g.Promote != nil {
		stop = g.Promote.Stop
	}
	for _, id := range sortedServices(m) {
		s := m.Services[id]
		in := m.Membership(id).Group == group
		here := s.Home == self || slices.Contains(s.Live, self)
		if !in && (!here || slices.Contains(stop, id)) {
			continue
		}
		mb := s.Budget.RAMMB
		switch {
		case mb <= 0:
			r.Unbudgeted = append(r.Unbudgeted, id)
		case in:
			r.Group += mb
		default:
			r.Others += mb
		}
	}
	return r, nil
}

func sortedServices(m *manifest.Manifest) []string {
	ids := make([]string, 0, len(m.Services))
	for id := range m.Services {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// RoomCheck is Steps.Room for host self: a promotion that has no room is refused before anything is pinned.
func RoomCheck(m *manifest.Manifest, group, self string) func(context.Context, []string) error {
	return func(context.Context, []string) error {
		r, err := RoomOn(m, group, self)
		if err != nil {
			return err
		}
		if !r.Fits() {
			return fmt.Errorf("no room: %s", r)
		}
		return nil
	}
}
