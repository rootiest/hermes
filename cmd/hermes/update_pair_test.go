// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// pairTestManifest is ntfy as it runs: live on Atlas and Heracles, its user database replicated from Heracles (the source) to Atlas (the
// receiver), and LiveSync's CouchDB on both, which replicates both ways.
const pairTestManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness}
  iolaus: {tailnet: 100.64.0.3, role: worker}
services:
  ntfy:
    compose: docker/ntfy
    live: [atlas, heracles]
    data: [{path: docker/ntfy/ntfy/lib/user.db, kind: sqlite}]
    replica: {from: heracles, to: [atlas], mode: on, install: true, schedule: every 5m}
  livesync: {compose: docker/livesync, live: [atlas, heracles]}
  wakapi: {compose: docker/wakapi, home: atlas}
`

// fakeCopy is one host of the pair in a test: its home, Hermes's data folder, state database and Docker, all fakes. log is shared by every
// host, so the order of what was done across the hosts can be checked.
type fakeCopy struct {
	name, home, data string
	db               *state.DB
	log              *[]string
	mu               *sync.Mutex
	running          string            // "old" or "new": the image the ntfy container runs
	tags             map[string]string // reference -> "old" or "new"
	healthy          bool              // the new version gets healthy
	oldHealthy       bool              // the old version gets healthy again (after a rollback)
	pullErr          error
	digest           string // the registry digest Docker lists for the pulled image
	agent            *pairAgent
}

func (f *fakeCopy) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*f.log = append(*f.log, f.name+": "+s)
}

func (f *fakeCopy) Up(_ context.Context, dir string, services ...string) error {
	f.running = f.tags["binwiederhier/ntfy:v2"]
	f.add("up " + f.running)
	return nil
}
func (f *fakeCopy) Stop(_ context.Context, dir string, services ...string) error {
	f.add("stop")
	return nil
}

type fakeCopyRoot struct{ f *fakeCopy }

func (r fakeCopyRoot) Run(_ context.Context, mounts []executor.Mount, script string) error {
	switch {
	case strings.Contains(script, "tar czf"):
		r.f.add("backup")
		for _, m := range mounts {
			if m.Container == "/b" {
				name := strings.SplitN(strings.SplitN(script, "tar czf /b/'", 2)[1], "'", 2)[0]
				return os.WriteFile(filepath.Join(m.Host, name), []byte("x"), 0o600)
			}
		}
	case strings.Contains(script, "tar xzpf"):
		r.f.add("restore")
	}
	return nil
}

const ntfyNew = "binwiederhier/ntfy@sha256:2c0f6a2b9e1d4c3b5a69788776655443322110ffeeddccbbaa99887766554433"

func newFakeCopy(t *testing.T, m *manifest.Manifest, name string, log *[]string, mu *sync.Mutex) *fakeCopy {
	t.Helper()
	root := t.TempDir()
	f := &fakeCopy{name: name, home: filepath.Join(root, "home"), data: filepath.Join(root, "data"), log: log, mu: mu, running: "old",
		tags: map[string]string{"binwiederhier/ntfy:v2": "old"}, healthy: true, oldHealthy: true, digest: ntfyNew}
	os.MkdirAll(filepath.Join(f.home, "docker/ntfy"), 0o755)
	os.WriteFile(filepath.Join(f.home, "docker/ntfy/compose.yaml"), []byte("services:\n  ntfy:\n    image: binwiederhier/ntfy:v2\n"), 0o644)
	db, err := state.Open(filepath.Join(f.data, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	steps := &executor.Steps{Home: f.home, Compose: f, Root: fakeCopyRoot{f},
		Health: func(context.Context, string) (string, error) {
			if (f.running == "new" && f.healthy) || (f.running == "old" && f.oldHealthy) {
				return "healthy", nil
			}
			return "unhealthy", nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil }}
	u := update.Updater{HomeDir: f.home, Steps: steps, HealthTries: 2,
		Pull: func(_ context.Context, from string) error {
			if f.pullErr != nil {
				return f.pullErr
			}
			f.add("pull " + from)
			return nil
		},
		Tag: func(_ context.Context, image, ref string) error {
			v := "old"
			if image == ntfyNew {
				v = "new"
			}
			f.tags[ref] = v
			return nil
		}}
	dir := filepath.Join(f.home, "docker/ntfy")
	f.agent = &pairAgent{m: m, self: name, home: f.home, data: f.data, maintPath: filepath.Join(f.data, "maintenance"),
		killed: func() bool { return false },
		openDB: func() (*state.DB, func(), error) { return f.db, func() {}, nil },
		planner: func(service string) *update.HomePlanner {
			return &update.HomePlanner{Self: name, HomeDir: f.home,
				Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
					return []standby.Use{{Service: "ntfy", Compose: "ntfy", Dir: dir, Ref: "binwiederhier/ntfy:v2"}}, nil, nil
				},
				Running: func(_ context.Context, _, compose string) (update.Running, error) {
					d := "binwiederhier/ntfy@sha256:0ld"
					if f.running == "new" {
						d = ntfyNew
					}
					return update.Running{Container: "ntfy", ImageID: "sha256:" + f.running, Digests: []string{d}, Healthy: true, State: "running"}, nil
				},
				Remote:     func(context.Context, string) (string, error) { return ntfyNew, nil },
				Locked:     func(string) string { return "" },
				HealthHTTP: func(string) string { return "" },
				Paths:      func(string) []string { return []string{"docker/ntfy/ntfy/lib/user.db"} },
				Compose: func(context.Context, string) (standby.Compose, error) {
					return standby.Compose{Services: map[string]standby.ComposeService{"ntfy": {Image: "binwiederhier/ntfy:v2"}}}, nil
				},
			}
		},
		updater: u,
		snapshot: func(_ context.Context, src, dst string) error {
			f.add("snapshot " + filepath.Base(src))
			return os.WriteFile(dst, []byte("snapshot"), 0o644)
		},
		inspect: func(_ context.Context, from string) (string, []string, error) {
			return "sha256:new-" + name, []string{f.digest}, nil
		},
		now: time.Now}
	return f
}

// pairWorld is the two copies of ntfy and a coordinator on coord; down makes a host not answer (an error from the channel).
type pairWorld struct {
	m      *manifest.Manifest
	copies map[string]*fakeCopy
	log    []string
	run    *pairRun
	down   map[string]string // host -> the phase from which it does not answer
	events []string
}

func newPairWorld(t *testing.T, coord string) *pairWorld {
	t.Helper()
	m, err := loadManifestFromString(pairTestManifest)
	if err != nil {
		t.Fatal(err)
	}
	w := &pairWorld{m: m, copies: map[string]*fakeCopy{}, down: map[string]string{}}
	mu := &sync.Mutex{}
	for _, h := range []string{"atlas", "heracles"} {
		w.copies[h] = newFakeCopy(t, m, h, &w.log, mu)
	}
	clock := time.Date(2026, 11, 27, 3, 0, 0, 0, time.UTC)
	w.run = &pairRun{m: m, self: coord, now: func() time.Time { clock = clock.Add(time.Minute); return clock },
		budget: w.copies[coord].agent.updater.BudgetPair,
		ask: func(ctx context.Context, host string, req api.PairRequest) (json.RawMessage, error) {
			if ph, ok := w.down[host]; ok && (ph == req.Phase || ph == "*") {
				return nil, errors.New("connection reset by peer")
			}
			c, ok := w.copies[host]
			if !ok {
				return nil, fmt.Errorf("no host %s", host)
			}
			return c.agent.Pair(ctx, coord, req)
		},
		record: func(service, detail string) { w.events = append(w.events, detail) }}
	return w
}

func (w *pairWorld) logged(s string) int {
	return slices.Index(w.log, s)
}

// `hermes update --dry-run ntfy` shows the whole pair with its order: Atlas (the replica's receiver) first, Heracles (its source) last.
func TestThePairsPlanShowsEveryCopyInOrder(t *testing.T) {
	w := newPairWorld(t, "heracles")
	p := w.run.plan(context.Background(), "ntfy")
	if p.Action != update.HomeUpdate || !slices.Equal(p.Order, []string{"atlas", "heracles"}) || p.Lead != "heracles" {
		t.Fatalf("%+v", p)
	}
	var out bytes.Buffer
	printPairPlan(&out, p)
	s := out.String()
	for _, want := range []string{"pair ntfy: atlas, then heracles (lead heracles): UPDATE", "1  atlas     receiver", "2  heracles  source"} {
		if !strings.Contains(s, want) {
			t.Errorf("want %q in:\n%s", want, s)
		}
	}
	if len(w.log) != 0 {
		t.Errorf("planning changes nothing: %v", w.log)
	}
	// a two-way share is refused without asking anyone
	if p := w.run.plan(context.Background(), "livesync"); p.Action != update.HomePaired || !strings.Contains(p.Detail, "both ways") || len(p.Copies) != 0 {
		t.Errorf("livesync: %+v", p)
	}
}

// `hermes update ntfy`: every copy prepared (pulled, archived) before anything stops, then Atlas, then Heracles, in one window; the replica's
// installs on Atlas are held meanwhile and resume after.
func TestThePairUpdatesEveryCopyReceiversFirst(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	p := w.run.plan(ctx, "ntfy")
	atlas := w.copies["atlas"]
	var out, errb bytes.Buffer
	// the hold is checked while Atlas is updated: the coordinator's ask is wrapped for it
	ask := w.run.ask
	heldDuringApply := false
	windows := 0
	w.run.ask = func(ctx context.Context, host string, req api.PairRequest) (json.RawMessage, error) {
		if req.Phase == api.PairApply {
			_, held := replicate.Held(filepath.Join(atlas.data, "replicas"), "ntfy", time.Now())
			heldDuringApply = heldDuringApply || held
			for _, c := range w.copies {
				if st, _ := maintenance.Read(c.agent.maintPath, time.Now()); st.Active && strings.Contains(st.Reason, "updating ntfy on atlas and heracles together") {
					windows++
				}
			}
		}
		return ask(ctx, host, req)
	}
	result, detail := w.run.apply(ctx, p, &out, &errb)
	if result != updApplied {
		t.Fatalf("%s %s\n%s\n%s", result, detail, out.String(), errb.String())
	}
	firstStop := len(w.log)
	for i, l := range w.log {
		if strings.HasSuffix(l, ": stop") {
			firstStop = i
			break
		}
	}
	for _, h := range []string{"atlas", "heracles"} {
		if i := w.logged(h + ": pull " + ntfyNew); i < 0 || i > firstStop {
			t.Errorf("%s pulls before anything stops: %v", h, w.log)
		}
		if i := w.logged(h + ": snapshot user.db"); i < 0 || i > firstStop {
			t.Errorf("%s's data is archived before anything stops: %v", h, w.log)
		}
		if w.copies[h].running != "new" {
			t.Errorf("%s runs the new version", h)
		}
	}
	if !(w.logged("atlas: stop") < w.logged("heracles: stop") && w.logged("atlas: up new") < w.logged("heracles: stop")) {
		t.Errorf("Atlas, the receiver, is updated before Heracles, the source, is stopped: %v", w.log)
	}
	if !heldDuringApply || windows != 4 {
		t.Errorf("the replica is held on Atlas and both windows are open while the copies are updated: %v %d", heldDuringApply, windows)
	}
	for _, c := range w.copies {
		if _, held := replicate.Held(filepath.Join(c.data, "replicas"), "ntfy", time.Now()); held {
			t.Errorf("%s: the hold ends with the update", c.name)
		}
		if st, _ := maintenance.Read(c.agent.maintPath, time.Now()); st.Active {
			t.Errorf("%s: the window ends with the update: %+v", c.name, st)
		}
		if _, err := os.Stat(c.agent.claimPath("ntfy")); err == nil {
			t.Errorf("%s: the claim ends with the update", c.name)
		}
		before, _ := filepath.Glob(filepath.Join(c.home, ".hermes-update/services/update-ntfy-*-before-*"))
		if len(before) != 2 {
			t.Errorf("%s keeps the snapshot and the compose file from before: %v", c.name, before)
		}
		evs, _ := c.db.FailoverEvents(ctx, "service:ntfy", time.Time{}, 0)
		if len(evs) < 2 {
			t.Errorf("%s records its part: %+v", c.name, evs)
		}
	}
	if !strings.Contains(out.String(), "every copy is updated (atlas, then heracles)") || len(w.events) != 1 || !strings.Contains(w.events[0], "applied") {
		t.Errorf("%s %v", out.String(), w.events)
	}
}

// A copy that is not healthy on the new version rolls back by itself; every copy updated before it is taken back too, with its data, newest
// first, and the replica resumes.
func TestAFailedCopyRollsBackEveryCopyAlreadyUpdated(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	p := w.run.plan(ctx, "ntfy")
	w.copies["heracles"].healthy = false
	var out, errb bytes.Buffer
	result, detail := w.run.apply(ctx, p, &out, &errb)
	if result != updRolledBack || !strings.Contains(detail, "atlas taken back") {
		t.Fatalf("%s %s\n%s\n%s", result, detail, out.String(), errb.String())
	}
	for _, h := range []string{"atlas", "heracles"} {
		if w.copies[h].running != "old" {
			t.Errorf("%s runs the old version again: %s", h, w.copies[h].running)
		}
	}
	// Heracles's own rollback first (its plan's undo), then Atlas's: its data restored, the old version started
	hr, ar := -1, -1
	for i, l := range w.log {
		if l == "heracles: restore" {
			hr = i
		}
		if l == "atlas: restore" {
			ar = i
		}
	}
	if hr < 0 || ar < 0 || ar < hr || w.log[len(w.log)-1] != "atlas: up old" {
		t.Errorf("the copies are taken back in the reverse order, with their data: %v", w.log)
	}
	if strings.Contains(detail, "not back as it was") {
		t.Errorf("Heracles runs the old version again: %s", detail)
	}
	plans, _ := w.copies["atlas"].db.Plans(ctx, "service:ntfy", 5)
	kinds := map[string]string{}
	for _, pl := range plans {
		kinds[pl.Kind] = pl.Status
	}
	if len(plans) != 2 || kinds["update"] != state.PlanDone || kinds["update-rollback"] != state.PlanDone {
		t.Errorf("Atlas: its update committed, its rollback is done: %+v", plans)
	}
	for _, c := range w.copies {
		if _, held := replicate.Held(filepath.Join(c.data, "replicas"), "ntfy", time.Now()); held {
			t.Errorf("%s: a clean rollback releases the hold", c.name)
		}
	}
}

// A copy that is not back as it was after its rollback makes the pair's update failed, whether or not a copy before it is taken back, and its
// claim stays for the person who looks at it.
func TestAPairSaysWhenACopyIsNotBackAfterItsRollback(t *testing.T) {
	for host, taken := range map[string]bool{"atlas": false, "heracles": true} {
		w := newPairWorld(t, "heracles")
		ctx := context.Background()
		p := w.run.plan(ctx, "ntfy")
		w.copies[host].healthy, w.copies[host].oldHealthy = false, false
		var out, errb bytes.Buffer
		result, detail := w.run.apply(ctx, p, &out, &errb)
		if result != updFailed || !strings.Contains(detail, "not back as it was (ntfy is not healthy") || !strings.Contains(detail, "needs a person") ||
			strings.Contains(detail, "atlas taken back") != taken {
			t.Errorf("%s: %s %s\n%s", host, result, detail, errb.String())
		}
		if w.copies["atlas"].running != "old" || w.copies["heracles"].running != "old" {
			t.Errorf("%s: every copy runs the version from before: %v", host, w.log)
		}
		if _, held := w.copies[host].agent.claim("ntfy"); !held {
			t.Errorf("%s: its claim stays until its time is up", host)
		}
	}
}

// A copy that cannot be prepared (its pull fails), or images that do not match after the pull, stop the update before anything is stopped
// on any host.
func TestNothingStopsWhenACopyCannotPullTheSameImage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(w *pairWorld)
		want   string
	}{
		{"pull fails", func(w *pairWorld) { w.copies["heracles"].pullErr = errors.New("toomanyrequests") }, "heracles could not be prepared"},
		{"digest differs", func(w *pairWorld) { w.copies["heracles"].digest = "binwiederhier/ntfy@sha256:something-else" }, "heracles's image for ntfy"},
		{"host down", func(w *pairWorld) { w.down["heracles"] = api.PairPrepare }, "heracles could not be prepared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPairWorld(t, "atlas")
			ctx := context.Background()
			p := w.run.plan(ctx, "ntfy")
			tc.break_(w)
			var out, errb bytes.Buffer
			result, detail := w.run.apply(ctx, p, &out, &errb)
			if result != updRefused || !strings.Contains(detail, tc.want) {
				t.Fatalf("%s %s\n%s", result, detail, errb.String())
			}
			for _, l := range w.log {
				if strings.HasSuffix(l, ": stop") {
					t.Errorf("nothing is stopped: %v", w.log)
				}
			}
			atlas := w.copies["atlas"]
			if _, held := replicate.Held(filepath.Join(atlas.data, "replicas"), "ntfy", time.Now()); held {
				t.Error("Atlas, prepared first, is released: its hold")
			}
			if st, _ := maintenance.Read(atlas.agent.maintPath, time.Now()); st.Active {
				t.Error("Atlas, prepared first, is released: its window")
			}
			if _, err := os.Stat(atlas.agent.claimPath("ntfy")); err == nil {
				t.Error("Atlas, prepared first, is released: its claim")
			}
		})
	}
}

// When the source's end is not known (it stopped answering during its update), the receiver stays on the new version, which is safe whatever
// the source ends on, and the claims and the hold stay until a person looks or their time is up.
func TestAnUnknownEndLeavesTheReceiverAndTheHold(t *testing.T) {
	w := newPairWorld(t, "atlas")
	ctx := context.Background()
	p := w.run.plan(ctx, "ntfy")
	w.down["heracles"] = api.PairApply
	var out, errb bytes.Buffer
	result, detail := w.run.apply(ctx, p, &out, &errb)
	if result != updFailed || !strings.Contains(detail, "needs a person") || !strings.Contains(detail, "atlas stays on the new version") {
		t.Fatalf("%s %s", result, detail)
	}
	atlas := w.copies["atlas"]
	if atlas.running != "new" || slices.Contains(w.log, "atlas: restore") {
		t.Errorf("Atlas is not taken back: %v", w.log)
	}
	if _, held := replicate.Held(filepath.Join(atlas.data, "replicas"), "ntfy", time.Now()); !held {
		t.Error("the hold stays: the source may run either version")
	}
	if _, ok := atlas.agent.claim("ntfy"); !ok {
		t.Error("the claim stays until its time is up")
	}
	// another pair update is refused meanwhile
	w.down = map[string]string{}
	if result, detail := w.run.apply(ctx, w.run.plan(ctx, "ntfy"), io.Discard, io.Discard); result != updRefused || !strings.Contains(detail, "holds ntfy here") {
		t.Errorf("a second pair update while the first one's claim holds: %s %s", result, detail)
	}
}

// A copy's agent answers only the pair's other live hosts, only for a pair that can be updated together, and only within a claim.
func TestTheAgentAnswersOnlyThePairsHosts(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	a := w.copies["atlas"].agent
	for _, tc := range []struct{ caller, service string }{{"iolaus", "ntfy"}, {"heracles", "livesync"}, {"heracles", "wakapi"}, {"heracles", "nope"}} {
		if _, err := a.Pair(ctx, tc.caller, api.PairRequest{Service: tc.service, Phase: api.PairPlan}); !errors.Is(err, api.ErrNotAllowed) {
			t.Errorf("%s asking for %s: %v", tc.caller, tc.service, err)
		}
	}
	items := json.RawMessage(`[{"service":"ntfy","compose":"ntfy","action":"update"}]`)
	if _, err := a.Pair(ctx, "heracles", api.PairRequest{Service: "ntfy", Phase: api.PairApply, Pair: "pair-ntfy-20261127T030405", Items: items}); err == nil ||
		!strings.Contains(err.Error(), "holds no claim") {
		t.Errorf("an apply that was not prepared: %v", err)
	}
	bad := json.RawMessage(`[{"service":"wakapi","action":"update"}]`)
	if _, err := a.Pair(ctx, "heracles", api.PairRequest{Service: "ntfy", Phase: api.PairPrepare, Pair: "pair-ntfy-20261127T030405", Items: bad,
		Hosts: []string{"atlas", "heracles"}, Budget: 60}); err == nil {
		t.Error("another service's item")
	}
	if b, err := a.Pair(ctx, "heracles", api.PairRequest{Service: "ntfy", Phase: api.PairRelease, Pair: "pair-ntfy-20261127T030405"}); err != nil || !strings.Contains(string(b), `"released":false`) {
		t.Errorf("a release with nothing to release: %s %v", b, err)
	}
	if !pairHost(w.m, "atlas") || pairHost(w.m, "iolaus") {
		t.Error("the hosts that answer POST /v1/update/pair")
	}
}

// The scheduled run reports a pair once, on its lead: the other copy's host says which host updates it, and its digest does not hold it.
func TestThePairIsReportedOnceOnItsLead(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	paired := func(host string) update.HomePlan {
		return update.HomePlan{Home: host, Items: []update.HomeItem{
			{Service: "ntfy", Compose: "ntfy", Ref: "binwiederhier/ntfy:v2.37.2", Current: "v2.37.2", Candidate: "v2.38.2", InRange: true,
				Action: update.HomePaired, Detail: "it runs on the other at the same time"},
			{Service: "livesync", Compose: "couchdb", Ref: "couchdb:3.4", Current: "3.4.2", Candidate: "3.4.3", InRange: true,
				Action: update.HomePaired, Detail: "it runs on the other at the same time"}}}
	}
	// Atlas is not the lead of ntfy (Heracles is) but is LiveSync's (its first live host)
	l := &localUpdate{m: w.m, self: "atlas", pairs: w.run}
	plan, pairs := l.withPairs(ctx, paired("atlas"), false)
	if plan.Items[0].Action != update.HomePair || !strings.Contains(plan.Items[0].Detail, "from heracles") {
		t.Errorf("ntfy on Atlas: %+v", plan.Items[0])
	}
	if len(pairs) != 1 || pairs[0].Service != "livesync" || plan.Items[1].Action != update.HomePaired || !strings.Contains(plan.Items[1].Detail, "both ways") ||
		!slices.Equal(plan.Items[1].Pair, []string{"atlas", "heracles"}) {
		t.Errorf("LiveSync is refused on its lead, with the reason: %+v %+v", plan.Items[1], pairs)
	}
	// on Heracles, ntfy's lead, the pair is planned whole and its line replaces the copy's
	l.self = "heracles"
	plan, pairs = l.withPairs(ctx, paired("heracles"), false)
	if len(pairs) != 1 || pairs[0].Service != "ntfy" || plan.Items[0].Action != update.HomeUpdate || !slices.Equal(plan.Items[0].Pair, []string{"atlas", "heracles"}) {
		t.Fatalf("ntfy on Heracles: %+v %+v", plan.Items, pairs)
	}
	if plan.Items[1].Action != update.HomePair {
		t.Errorf("LiveSync on Heracles: %+v", plan.Items[1])
	}
	// named on a host that is not its lead, the pair is run from there
	l.self = "atlas"
	if _, pairs = l.withPairs(ctx, paired("atlas"), true); len(pairs) != 2 || pairs[0].Action != update.HomeUpdate {
		t.Errorf("named: %+v", pairs)
	}
	// the digest: the pair is one item with its order; a PAIR line is nobody's held update
	if got := updateWhat("", plan.Items[0]); !strings.Contains(got, "(pair: atlas, then heracles)") {
		t.Errorf("%q", got)
	}
	task := &updateTask{self: "atlas", now: time.Now}
	task.planR = &updateReport{Plans: []update.HomePlan{{Home: "atlas", Items: []update.HomeItem{
		{Service: "ntfy", Compose: "ntfy", Candidate: "v2.38.2", InRange: true, Action: update.HomePair, Detail: "from heracles"}}}}}
	lines, _ := task.digestLines(state.Run{Applied: true, Status: state.StatusOK})
	for _, l := range lines {
		if l.section == "Held by a check" {
			t.Errorf("a PAIR line is not held: %+v", l)
		}
	}
}

// `hermes update ntfy` on the command line: the plan shows the pair, and the apply updates it after the host's own services, reporting one
// outcome per line of the pair.
func TestTheUpdateCommandRunsThePair(t *testing.T) {
	w := newPairWorld(t, "heracles")
	home := t.TempDir()
	t.Setenv("HOME", home)
	db, err := state.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	her := w.copies["heracles"]
	l := &localUpdate{m: w.m, self: "heracles", home: her.home, db: db, updater: her.agent.updater, killed: func() bool { return false },
		maintPath: filepath.Join(home, "maintenance"), pairs: w.run,
		planner: func(ids []string) *update.HomePlanner {
			h := her.agent.planner("ntfy")
			h.Live = func(string) []string { return []string{"atlas"} }
			h.Shares = func(string) bool { return true }
			return h
		}}
	ctx := context.Background()
	var out, errb bytes.Buffer
	if code := l.run(ctx, "ntfy", false, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	for _, want := range []string{"pair ntfy: atlas, then heracles", "updates 1 pairs, every copy together"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("want %q in:\n%s", want, out.String())
		}
	}
	if len(w.log) != 0 {
		t.Errorf("the dry run changes nothing: %v", w.log)
	}
	rep := &updateReport{}
	out.Reset()
	if code := l.run(withReport(ctx, rep), "ntfy", true, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errb.String(), out.String())
	}
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Result != updApplied || !slices.Equal(rep.Outcomes[0].Item.Pair, []string{"atlas", "heracles"}) {
		t.Errorf("one outcome for the pair: %+v", rep.Outcomes)
	}
	if w.copies["atlas"].running != "new" || her.running != "new" {
		t.Error("both copies are updated")
	}
	// the JSON plan has the pair
	out.Reset()
	if code := l.run(ctx, "ntfy", false, true, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	var all allPlans
	if err := json.Unmarshal(out.Bytes(), &all); err != nil || len(all.Pairs) != 1 || all.Pairs[0].Action != update.HomeCurrent {
		t.Errorf("the JSON plan: %v %s", err, out.String())
	}
}

func TestRequestPairSaysWhatTheOtherHostAnswered(t *testing.T) {
	var got api.PairRequest
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/update/pair" || r.Header.Get("X-Signed") != "yes" {
			http.Error(w, "bad", http.StatusTeapot)
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(status)
		switch status {
		case http.StatusOK:
			fmt.Fprint(w, `{"plan":"update-ntfy-20261127T030405","status":"done"}`)
		case http.StatusConflict:
			fmt.Fprint(w, `{"error":"the kill switch is set"}`)
		}
	}))
	defer srv.Close()
	sign := func(r *http.Request, _ []byte) error { r.Header.Set("X-Signed", "yes"); return nil }
	req := api.PairRequest{Service: "ntfy", Phase: api.PairApply, Pair: "pair-ntfy-20261127T030405", Items: json.RawMessage(`[]`)}
	b, err := requestPair(context.Background(), srv.URL+"/v1/update/pair", "atlas", sign, req)
	if err != nil || !strings.Contains(string(b), `"status":"done"`) || got.Phase != api.PairApply || got.Pair != req.Pair {
		t.Fatalf("%s %v %+v", b, err, got)
	}
	status = http.StatusConflict
	if _, err := requestPair(context.Background(), srv.URL+"/v1/update/pair", "atlas", sign, req); err == nil || !strings.Contains(err.Error(), "atlas answered 409 Conflict: the kill switch is set") {
		t.Errorf("409: %v", err)
	}
	status = http.StatusNotFound
	if _, err := requestPair(context.Background(), srv.URL+"/v1/update/pair", "atlas", sign, req); err == nil || !strings.Contains(err.Error(), "deploy it first") {
		t.Errorf("an older Hermes: %v", err)
	}
}
