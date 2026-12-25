// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const plansFleet = `
version: 1
hosts:
  atlas:
    tailnet: 100.64.0.1
    public: 192.0.2.1
    role: worker
    promoted_marker: docker/failover/PROMOTED-REV
    jobs: {standby-snapshot: {max_age: 30m}}
  heracles:
    tailnet: 100.64.0.2
    public: 192.0.2.2
    role: witness
    promoted_marker: docker/standby/PROMOTED
    jobs: {snapshot-rev: {max_age: 30m}}
cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}
failover_groups:
  a:
    home: atlas
    backups: [heracles]
    check: {url: "https://git.example.dev/", pool: f15a7c0dc359306842f7b06d06e9638c}
    receive: {pause_jobs: [standby-snapshot], start_first: [{service: pocket-id, healthy: pocket-id}]}
    promote: {stop: [runner]}
    failback:
      readable: [portainer]
      verify: [{url: "https://git.example.dev/"}, {url: "https://auth.example.dev/"}]
  b:
    home: heracles
    backups: [atlas]
    check: {url: "https://desk.example.dev/healthz", pool: c5b93953785a240c953572b533e77c92}
    receive: {start_first: [{service: hub, healthy: hub-support}], containers: {hub: [hub-support]}}
    failback: {verify: [{url: "https://desk.example.dev/healthz", status: 200}]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  pocket-id: {compose: docker/pocket-id, home: atlas, fallbacks: [heracles], failover: a}
  portainer:
    compose: docker/portainer
    home: atlas
    fallbacks: [heracles]
    failover: a
    data:
      - {path: docker/portainer/data/portainer.db, kind: boltdb, standby: docker/portainer/standby-data/portainer.db}
      - {path: docker/portainer/data, kind: files, exclude: [portainer.db], standby: docker/portainer/standby-data}
  runner: {compose: docker/act-runner, home: heracles, failover: none}
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
`

func names(p executor.Plan) string {
	var out []string
	for _, s := range p.Steps {
		n := s.Name
		if s.Commit {
			n += " <"
		}
		out = append(out, n)
	}
	return strings.Join(out, "\n")
}

func TestThePromotePlans(t *testing.T) {
	m := load(t, plansFleet)
	p, err := PromotePlan(Backup{M: m, Group: "a", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `pin the atlas pool
set the promoted marker docker/standby/PROMOTED
stop docker/act-runner
start docker/pocket-id
wait for pocket-id to be healthy <
start docker/gitea
start docker/portainer`
	if got := names(p); got != want || p.Kind != KindPromote || p.Group != "a" {
		t.Errorf("group a:\n%s", got)
	}
	for _, s := range p.Steps[:4] {
		if s.Undo == nil {
			t.Errorf("%s is undone if the promotion fails before it serves", s.Name)
		}
	}
	if !p.Steps[3].UndoFailed || p.Steps[5].UndoFailed {
		t.Error("a first start that fails part way stops what it started; the starts after the point of no return are not undone")
	}
	p, _ = PromotePlan(Backup{M: m, Group: "b", Self: "atlas", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if got := names(p); got != "pin the heracles pool\nset the promoted marker docker/failover/PROMOTED-REV\nstart docker/hub (hub-support)\nwait for hub-support to be healthy <" {
		t.Errorf("group b: the hub's standby container only:\n%s", got)
	}
	// without start_first, the first start is the point of no return
	g := m.FailoverGroups["b"]
	r := *g.Receive
	r.StartFirst = nil
	g.Receive = &r
	m.FailoverGroups["b"] = g
	p, _ = PromotePlan(Backup{M: m, Group: "b", Self: "atlas", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if got := names(p); !strings.HasSuffix(got, "start docker/hub (hub-support) <") {
		t.Errorf("no start_first:\n%s", got)
	}
}

func TestPlansRefuseWhatTheyCannotDo(t *testing.T) {
	m := load(t, plansFleet)
	st := &executor.Steps{}
	for name, b := range map[string]Backup{
		"not the first backup": {M: m, Group: "a", Self: "atlas", Steps: st},
		"no such group":        {M: m, Group: "z", Self: "atlas", Steps: st},
	} {
		if _, err := PromotePlan(b); err == nil {
			t.Errorf("promote, %s", name)
		}
		if _, err := FailbackPlan(b); err == nil {
			t.Errorf("failback, %s", name)
		}
	}
	nocheck := load(t, plansFleet)
	g := nocheck.FailoverGroups["a"]
	g.Check = nil
	nocheck.FailoverGroups["a"] = g
	if _, err := PromotePlan(Backup{M: nocheck, Group: "a", Self: "heracles", Steps: st}); err == nil || !strings.Contains(err.Error(), "no pool") {
		t.Errorf("no check: %v", err)
	}
	nomarker := load(t, plansFleet)
	h := nomarker.Hosts["heracles"]
	h.PromotedMarker = ""
	nomarker.Hosts["heracles"] = h
	if _, err := PromotePlan(Backup{M: nomarker, Group: "a", Self: "heracles", Steps: st}); err == nil || !strings.Contains(err.Error(), "no promoted marker") {
		t.Errorf("no marker: %v", err)
	}
	nofb := load(t, plansFleet)
	g = nofb.FailoverGroups["a"]
	g.Failback = nil
	nofb.FailoverGroups["a"] = g
	if _, err := FailbackPlan(Backup{M: nofb, Group: "a", Self: "heracles", Steps: st}); err == nil || !strings.Contains(err.Error(), "no failback block") {
		t.Errorf("no failback block: %v", err)
	}
	norecv := load(t, plansFleet)
	g = norecv.FailoverGroups["a"]
	g.Receive = nil
	norecv.FailoverGroups["a"] = g
	if _, err := FailbackPlan(Backup{M: norecv, Group: "a", Self: "heracles", Steps: st}); err == nil || !strings.Contains(err.Error(), "no receive block") {
		t.Errorf("no receive block: %v", err)
	}
}

func TestTheFailbackPlans(t *testing.T) {
	m := load(t, plansFleet)
	p, err := FailbackPlan(Backup{M: m, Group: "a", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `stop docker/gitea
stop docker/pocket-id
stop docker/portainer
hand docker/portainer/standby-data to Hermes's user
lend group a's standby copies to atlas
ask atlas to receive group a's data, and wait <
wait for https://git.example.dev/ to answer at 192.0.2.1
wait for https://auth.example.dev/ to answer at 192.0.2.1
close the lending window
unpin the atlas pool
clear the promoted marker docker/standby/PROMOTED
start docker/act-runner`
	if got := names(p); got != want || p.Kind != KindFailback {
		t.Errorf("group a:\n%s", got)
	}
	for _, s := range p.Steps[:3] {
		if s.Undo == nil {
			t.Errorf("%s: undone by starting the copies here again", s.Name)
		}
	}
	if p.Steps[len(p.Steps)-1].Undo != nil {
		t.Error("the runner's start is not undone")
	}
	for _, s := range p.Steps {
		if s.Redo != strings.HasPrefix(s.Name, "lend ") {
			t.Errorf("%s: redo %v (only the lending window is lost by a restart)", s.Name, s.Redo)
		}
	}
	p, _ = FailbackPlan(Backup{M: m, Group: "b", Self: "atlas", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	want = `stop docker/hub (hub-support)
lend group b's standby copies to heracles
ask heracles to receive group b's data, and wait <
wait for https://desk.example.dev/healthz to answer at 192.0.2.2
close the lending window
unpin the heracles pool
clear the promoted marker docker/failover/PROMOTED-REV`
	if got := names(p); got != want {
		t.Errorf("group b:\n%s", got)
	}
}

// The verify step accepts what the manifest says: below 500, or exactly the status.
func TestTheFailbackVerifiesWhatTheManifestSays(t *testing.T) {
	m := load(t, plansFleet)
	answer := 302
	var asked []string
	st := &executor.Steps{Home: "/h", Sleep: func(context.Context, time.Duration) error { return nil },
		HTTP: func(_ context.Context, u, addr string) (int, error) {
			asked = append(asked, u+" @"+addr)
			return answer, nil
		}}
	verify := func(group, self string) executor.Step {
		p, _ := FailbackPlan(Backup{M: m, Group: group, Self: self, HomeDir: "/h", Steps: st, HTTPTries: 1})
		var last executor.Step
		for _, s := range p.Steps {
			if strings.HasPrefix(s.Name, "wait for https://") {
				last = s
			}
		}
		if last.Do != nil {
			return last
		}
		t.Fatal("no check")
		return executor.Step{}
	}
	if err := verify("a", "heracles").Do(context.Background()); err != nil || asked[0] != "https://auth.example.dev/ @192.0.2.1" {
		t.Errorf("a redirect is alive: %v %v", err, asked)
	}
	if err := verify("b", "atlas").Do(context.Background()); err == nil {
		t.Error("the desk must answer 200, not 302")
	}
	answer = 200
	if err := verify("b", "atlas").Do(context.Background()); err != nil {
		t.Errorf("200: %v", err)
	}
}

type fakeAsker struct {
	answers []api.ReceiveStatus // in order, the last repeated
	errs    []error
	calls   []string
}

func (f *fakeAsker) next(kind string) (api.ReceiveStatus, error) {
	i := len(f.calls)
	f.calls = append(f.calls, kind)
	var err error
	if i < len(f.errs) {
		err = f.errs[i]
	}
	if err != nil {
		return api.ReceiveStatus{}, err
	}
	if i >= len(f.answers) {
		i = len(f.answers) - 1
	}
	return f.answers[i], nil
}

func (f *fakeAsker) Receive(_ context.Context, home, group, ref string) (api.ReceiveStatus, error) {
	return f.next("post " + home + " " + group + " " + ref)
}

func (f *fakeAsker) Status(context.Context, string, string, string) (api.ReceiveStatus, error) {
	return f.next("get")
}

// runAsk runs the step inside a plan after a step that can be undone, and says how the plan ended and whether that step was undone.
func runAsk(t *testing.T, a *fakeAsker, wait time.Duration) (executor.Result, bool, string) {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	undone := false
	ask := AskReceive(a, "atlas", "a", wait, time.Second, func(context.Context, time.Duration) error { return nil })
	p := executor.Plan{Group: "a", Kind: KindFailback, Steps: []executor.Step{
		{Name: "stop the copies", Do: func(context.Context) error { return nil }, Undo: func(context.Context) error { undone = true; return nil }}, ask}}
	res, err := (&executor.Runner{DB: db}).Run(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return res, undone, res.ID
}

func TestAskingTheHomeToReceive(t *testing.T) {
	st := func(s string) api.ReceiveStatus { return api.ReceiveStatus{Status: s, Error: "why"} }
	down := errors.New("connection refused")

	a := &fakeAsker{answers: []api.ReceiveStatus{st("starting"), st("running"), st("done")}}
	res, undone, id := runAsk(t, a, time.Minute)
	if res.Status != state.PlanDone || undone || len(a.calls) != 3 || a.calls[0] != "post atlas a "+id || a.calls[1] != "get" {
		t.Errorf("done: %+v %v %v", res, undone, a.calls)
	}

	for _, s := range []string{"undone", "refused"} {
		a = &fakeAsker{answers: []api.ReceiveStatus{st(s)}}
		if res, undone, _ := runAsk(t, a, time.Minute); res.Status != state.PlanUndone || !undone {
			t.Errorf("%s: the copies start here again: %+v %v", s, res, undone)
		}
	}

	a = &fakeAsker{answers: []api.ReceiveStatus{st("running"), st("failed")}}
	if res, undone, _ := runAsk(t, a, time.Minute); res.Status != state.PlanFailed || undone {
		t.Errorf("failed after the home served: nothing undone: %+v %v", res, undone)
	}

	a = &fakeAsker{answers: []api.ReceiveStatus{st("running"), st("unknown"), st("done")}}
	if res, _, _ := runAsk(t, a, time.Minute); res.Status != state.PlanDone || !strings.HasPrefix(a.calls[2], "post ") {
		t.Errorf("a home that lost the request is asked again: %+v %v", res, a.calls)
	}

	a = &fakeAsker{answers: []api.ReceiveStatus{st("running"), st("interrupted"), st("running"), st("done")}}
	if res, _, _ := runAsk(t, a, time.Minute); res.Status != state.PlanDone || !strings.HasPrefix(a.calls[2], "post ") || a.calls[3] != "get" {
		t.Errorf("a home whose Hermes restarted is asked again, once: %+v %v", res, a.calls)
	}

	stuck := api.ReceiveStatus{Plan: "p", Status: "interrupted", Error: "the kill switch is on"}
	a = &fakeAsker{answers: []api.ReceiveStatus{stuck, stuck, stuck, stuck, stuck}}
	if res, _, _ := runAsk(t, a, 3*time.Second); res.Status != state.PlanFailed || !strings.Contains(res.Err.Error(), "the kill switch is on") {
		t.Errorf("a home that cannot go on says why: %+v", res)
	}

	a = &fakeAsker{errs: []error{down, down, down, down}, answers: []api.ReceiveStatus{st("done")}}
	if res, undone, _ := runAsk(t, a, 3*time.Second); res.Status != state.PlanUndone || !undone || !strings.Contains(res.Err.Error(), "never answered") {
		t.Errorf("a home that never answered has not the request: %+v %v", res, undone)
	}

	a = &fakeAsker{errs: []error{nil, down, down, down, down}, answers: []api.ReceiveStatus{st("running")}}
	if res, undone, _ := runAsk(t, a, 3*time.Second); res.Status != state.PlanFailed || undone || !strings.Contains(res.Err.Error(), "may be serving") {
		t.Errorf("a home that answered and went silent may be serving: %+v %v", res, undone)
	}

	a = &fakeAsker{answers: []api.ReceiveStatus{st("running")}}
	if res, undone, _ := runAsk(t, a, 3*time.Second); res.Status != state.PlanFailed || undone {
		t.Errorf("still running at the end of the wait: %+v %v", res, undone)
	}

	if err := AskReceive(a, "atlas", "a", time.Second, time.Second, nil).Do(context.Background()); err == nil || !strings.Contains(err.Error(), "not in a plan") {
		t.Error("outside a plan there is no name for the request")
	}
}

// A plan resumed at its request to the home may have been heard before the restart: a home that does not answer now is not taken for one that
// never had the request, so the copies here are not started beside it.
func TestAResumedRequestToASilentHomeUndoesNothing(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, stop := context.WithCancel(context.Background())
	undone := false
	a := &fakeAsker{answers: []api.ReceiveStatus{{Status: "running"}}}
	plan := func(sleep func(context.Context, time.Duration) error) executor.Plan {
		return executor.Plan{Group: "a", Kind: KindFailback, Steps: []executor.Step{
			{Name: "stop the copies", Do: func(context.Context) error { return nil }, Undo: func(context.Context) error { undone = true; return nil }},
			AskReceive(a, "atlas", "a", 3*time.Second, time.Second, sleep)}}
	}
	r := &executor.Runner{DB: db}
	if res, err := r.Run(ctx, plan(func(ctx context.Context, _ time.Duration) error { stop(); return ctx.Err() })); err != nil || !errors.Is(res.Err, executor.ErrStopped) || undone {
		t.Fatalf("stopped while it waits: %+v %v %v", res, err, undone)
	}
	down := errors.New("connection refused")
	a.calls, a.errs = nil, []error{down, down, down, down}
	res, err := r.Continue(context.Background(), plan(func(context.Context, time.Duration) error { return nil }))
	if err != nil || res.Status != state.PlanFailed || undone || !strings.Contains(res.Err.Error(), "may be serving") {
		t.Errorf("%+v %v %v", res, err, undone)
	}
}

func TestMakeReadable(t *testing.T) {
	r := &fakeRoot{}
	if err := MakeReadable(r, "/home/r", []string{"docker/portainer/standby-data", "it's"}, 1000, 1001).Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.script, "for p in '/h/docker/portainer/standby-data' '/h/it'\\''s'; do") || !strings.Contains(r.script, "chown -R 1000:1001") ||
		len(r.mounts) != 1 || r.mounts[0].Host != "/home/r" || r.mounts[0].ReadOnly {
		t.Errorf("%s %+v", r.script, r.mounts)
	}
	for _, bad := range []string{"", "/etc", "a/../../etc", ".."} {
		if err := MakeReadable(r, "/home/r", []string{bad}, 1, 1).Do(context.Background()); err == nil {
			t.Errorf("%q", bad)
		}
	}
}

// The backup's signed request reaches the home's API and is answered.
func TestTheHTTPAskerSignsForTheHome(t *testing.T) {
	k, err := hostkey.Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := hostkey.ParsePublic(k.Public())
	recv := &stubReceiver{}
	srv := httptest.NewServer((&api.Server{Auth: host{"heracles"}, Receive: recv,
		Signed:   &hostkey.Verifier{Self: "atlas", Keys: func(h string) []ed25519.PublicKey { return map[string][]ed25519.PublicKey{"heracles": {pub}}[h] }},
		HostKeys: func(h string) bool { return h == "heracles" }}).Handler())
	defer srv.Close()
	a := HTTPAsker{URL: func(string) string { return srv.URL },
		Sign: func(req *http.Request, body []byte, target string) error {
			return k.SignRequest(req, body, "heracles", target, time.Now())
		}}
	st, err := a.Receive(context.Background(), "atlas", "a", "a-failback-1")
	if err != nil || st.Plan != "a-receive-a-failback-1" || recv.asked != "a heracles a-failback-1" {
		t.Fatalf("%+v %v %q", st, err, recv.asked)
	}
	if st, err := a.Status(context.Background(), "atlas", "a", "a-failback-1"); err != nil || st.Status != "running" {
		t.Errorf("%+v %v", st, err)
	}
	// signed for another host: refused, and said so
	a.Sign = func(req *http.Request, body []byte, target string) error {
		return k.SignRequest(req, body, "heracles", "hestia", time.Now())
	}
	if _, err := a.Receive(context.Background(), "atlas", "a", "a-failback-2"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("signed for another host: %v", err)
	}
}

type stubReceiver struct{ asked string }

func (s *stubReceiver) Receive(group, caller, ref string) (api.ReceiveStatus, error) {
	s.asked = group + " " + caller + " " + ref
	return api.ReceiveStatus{Plan: group + "-receive-" + ref, Status: "starting"}, nil
}

func (s *stubReceiver) Status(group, caller, ref string) (api.ReceiveStatus, error) {
	return api.ReceiveStatus{Plan: group + "-receive-" + ref, Status: "running"}, nil
}

func TestOnlyTheFirstHealthyCopyIsThePointOfNoReturn(t *testing.T) {
	m := load(t, strings.Replace(plansFleet, "start_first: [{service: pocket-id, healthy: pocket-id}]",
		"start_first: [{service: pocket-id, healthy: pocket-id}, {service: gitea, healthy: gitea}]", 1))
	p, err := PromotePlan(Backup{M: m, Group: "a", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range p.Steps {
		if s.Commit {
			n++
			if s.Name != "wait for pocket-id to be healthy" {
				t.Errorf("commit at %s", s.Name)
			}
		}
	}
	if n != 1 {
		t.Errorf("%d points of no return", n)
	}
}

func TestRoomOnTheBackup(t *testing.T) {
	y := strings.Replace(plansFleet, "    promoted_marker: docker/standby/PROMOTED\n", "    promoted_marker: docker/standby/PROMOTED\n    ram_mb: 2000\n", 1)
	y = strings.Replace(y, "  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}",
		"  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a, budget: {ram_mb: 900}}", 1)
	y = strings.Replace(y, "  pocket-id: {compose: docker/pocket-id, home: atlas, fallbacks: [heracles], failover: a}",
		"  pocket-id: {compose: docker/pocket-id, home: atlas, fallbacks: [heracles], failover: a, budget: {ram_mb: 100}}", 1)
	y = strings.Replace(y, "  runner: {compose: docker/act-runner, home: heracles, failover: none}",
		"  runner: {compose: docker/act-runner, home: heracles, failover: none, budget: {ram_mb: 4000}}\n  cache: {compose: docker/cache, home: heracles, failover: none, budget: {ram_mb: 500}}", 1)
	m := load(t, y)
	r, err := RoomOn(m, "a", "heracles")
	if err != nil {
		t.Fatal(err)
	}
	// the group 1000; the cache keeps running (500), the runner is stopped by the promotion; portainer has no budget, nor does the hub (live)
	if r.Group != 1000 || r.Others != 500 || r.Total != 2000 || r.Margin != 300 || strings.Join(r.Unbudgeted, ",") != "hub,portainer" {
		t.Errorf("%+v", r)
	}
	if !r.Fits() {
		t.Errorf("1500 of 1700 fits: %s", r)
	}
	if !strings.Contains(r.String(), "needs 1500 MB (the group 1000, what keeps running here 500) of 1700 MB after a margin of 300; 2 without a budget count as nothing: hub, portainer") {
		t.Errorf("%s", r)
	}
	if err := RoomCheck(m, "a", "heracles")(context.Background(), nil); err != nil {
		t.Errorf("fits: %v", err)
	}
	// a bigger host keeps 15 %
	big := load(t, strings.Replace(y, "ram_mb: 2000", "ram_mb: 10000", 1))
	if r, _ := RoomOn(big, "a", "heracles"); r.Margin != 1500 {
		t.Errorf("15 %% of 10000: %d", r.Margin)
	}
	// no room: refused, and said why
	tight := load(t, strings.Replace(y, "ram_mb: 2000", "ram_mb: 1700", 1))
	if err := RoomCheck(tight, "a", "heracles")(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "no room: needs 1500 MB") {
		t.Errorf("1500 of 1400: %v", err)
	}
	if r, _ := RoomOn(tight, "a", "heracles"); r.Margin != 300 {
		t.Errorf("at least 300 MB on a small host (15 %% of 1700 is 255): %d", r.Margin)
	}
	if r, _ := RoomOn(tight, "a", "heracles"); r.Fits() {
		t.Error("exactly what is left fits; one more does not")
	}
	exact := load(t, strings.Replace(y, "ram_mb: 2000", "ram_mb: 1800", 1))
	if r, _ := RoomOn(exact, "a", "heracles"); !r.Fits() {
		t.Errorf("1500 of exactly 1500: %s", r)
	}
	// a host without ram_mb cannot be judged
	if _, err := RoomOn(load(t, plansFleet), "a", "heracles"); err == nil || !strings.Contains(err.Error(), "no ram_mb") {
		t.Errorf("%v", err)
	}
	if err := RoomCheck(load(t, plansFleet), "a", "heracles")(context.Background(), nil); err == nil {
		t.Error("the check refuses what it cannot judge")
	}
}

// drillFleet adds a drill group to the fleet: the same first backup as group a, a marker of its own and no pool.
var drillFleet = strings.Replace(plansFleet, "services:\n", `  d:
    home: atlas
    backups: [heracles]
    drill: true
    marker: docker/failover/PROMOTED-DRILL
    receive: {}
    failback: {verify: [{url: "https://drill.example.dev/", status: 200}]}
services:
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
`, 1)

func TestADrillGroupsPlansPinNothingAndUseItsOwnMarker(t *testing.T) {
	m := load(t, drillFleet)
	p, err := PromotePlan(Backup{M: m, Group: "d", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(p); got != "set the promoted marker docker/failover/PROMOTED-DRILL\nstart docker/drill <" {
		t.Errorf("promote:\n%s", got)
	}
	p, err = FailbackPlan(Backup{M: m, Group: "d", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `stop docker/drill
lend group d's standby copies to atlas
ask atlas to receive group d's data, and wait <
wait for https://drill.example.dev/ to answer at 192.0.2.1
close the lending window
clear the promoted marker docker/failover/PROMOTED-DRILL`
	if got := names(p); got != want {
		t.Errorf("failback:\n%s", got)
	}
	// group a still pins its pool and uses the host's marker
	p, _ = PromotePlan(Backup{M: m, Group: "a", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}})
	if !strings.HasPrefix(names(p), "pin the atlas pool\nset the promoted marker docker/standby/PROMOTED\n") {
		t.Errorf("group a:\n%s", names(p))
	}
}

// A fake home that quiesces: stop is done at the second look, and the ref names the plan.
type stubQuiescer struct {
	asked  []string
	looks  int
	status string
}

func (s *stubQuiescer) Quiesce(group, caller, ref string, start bool) (api.ReceiveStatus, error) {
	s.asked = append(s.asked, group+" "+caller+" "+ref+" "+quiesceAction(start))
	return api.ReceiveStatus{Plan: group + "-quiesce-" + ref, Status: "starting"}, nil
}

func (s *stubQuiescer) QuiesceStatus(group, caller, ref string, start bool) (api.ReceiveStatus, error) {
	s.looks++
	st := s.status
	if st == "" && s.looks >= 2 {
		st = state.PlanDone
	} else if st == "" {
		st = state.PlanRunning
	}
	return api.ReceiveStatus{Plan: group + "-quiesce-" + ref, Status: st, Error: "a step failed"}, nil
}

func TestTheBackupAsksTheHomeToQuiesceAndWaits(t *testing.T) {
	k, err := hostkey.Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := hostkey.ParsePublic(k.Public())
	stub := &stubQuiescer{}
	srv := httptest.NewServer((&api.Server{Auth: host{"heracles"}, Quiesce: stub,
		Signed:   &hostkey.Verifier{Self: "atlas", Keys: func(h string) []ed25519.PublicKey { return map[string][]ed25519.PublicKey{"heracles": {pub}}[h] }},
		HostKeys: func(h string) bool { return h == "heracles" }}).Handler())
	defer srv.Close()
	a := HTTPAsker{URL: func(string) string { return srv.URL },
		Sign: func(req *http.Request, body []byte, target string) error {
			return k.SignRequest(req, body, "heracles", target, time.Now())
		}}
	if err := QuiesceHome(context.Background(), a, "atlas", "a", "drill-q-1", false, time.Millisecond, time.Second); err != nil {
		t.Fatal(err)
	}
	if len(stub.asked) != 1 || stub.asked[0] != "a heracles drill-q-1 stop" || stub.looks < 2 {
		t.Errorf("a signed stop, then looked at until done: %v %d", stub.asked, stub.looks)
	}
	if err := QuiesceHome(context.Background(), a, "atlas", "a", "drill-q-1", true, time.Millisecond, time.Second); err != nil || stub.asked[1] != "a heracles drill-q-1 start" {
		t.Errorf("a start: %v %v", err, stub.asked)
	}
	// a plan that ended badly is an error; so is one that never ends
	stub.status = state.PlanUndone
	if err := QuiesceHome(context.Background(), a, "atlas", "a", "drill-q-2", false, time.Millisecond, time.Second); err == nil || !strings.Contains(err.Error(), "undone") {
		t.Errorf("undone: %v", err)
	}
	stub.status = state.PlanRunning
	if err := QuiesceHome(context.Background(), a, "atlas", "a", "drill-q-3", false, time.Millisecond, 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("never done: %v", err)
	}
}

// scriptedQuiescer answers the looks in order (an error or a status), the last repeated, and says how it was asked.
type scriptedQuiescer struct {
	answers []any
	calls   []string
}

func (s *scriptedQuiescer) next(call string) (api.ReceiveStatus, error) {
	a := s.answers[min(len(s.calls), len(s.answers)-1)]
	s.calls = append(s.calls, call)
	if err, ok := a.(error); ok {
		return api.ReceiveStatus{}, err
	}
	return api.ReceiveStatus{Plan: "p", Status: a.(string)}, nil
}

func (s *scriptedQuiescer) Quiesce(context.Context, string, string, string, bool) (api.ReceiveStatus, error) {
	return s.next("post")
}

func (s *scriptedQuiescer) QuiesceStatus(context.Context, string, string, string, bool) (api.ReceiveStatus, error) {
	return s.next("get")
}

func TestAQuiesceOutlivesARestartOfTheHomesHermes(t *testing.T) {
	down := errors.New("connection refused")
	ask := func(answers ...any) (string, error) {
		q := &scriptedQuiescer{answers: answers}
		err := QuiesceHome(context.Background(), q, "atlas", "a", "q-1", false, time.Millisecond, 30*time.Millisecond)
		return strings.Join(q.calls, ","), err
	}
	if calls, err := ask("running", down, down, "interrupted", "running", "done"); err != nil || calls != "post,get,get,get,post,get" {
		t.Errorf("the same request carries the plan on: %s %v", calls, err)
	}
	if calls, err := ask(down); err == nil || calls != "post" {
		t.Errorf("a home that did not take the request: %s %v", calls, err)
	}
	if _, err := ask("running", down); err == nil || !errors.Is(err, down) {
		t.Errorf("a home that does not come back: %v", err)
	}
}

func TestThePromotionStartsByCheckingTheStandbyAndNeverStopsOnIt(t *testing.T) {
	m := load(t, plansFleet)
	b := Backup{M: m, Group: "a", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}}
	plain, err := PromotePlan(b)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(plain.Names(), "|"), "standby is ready") {
		t.Error("no report, no step")
	}
	called := 0
	b.StandbyReport = func(context.Context) { called++ }
	p, err := PromotePlan(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Steps) != len(plain.Steps)+1 || !strings.Contains(p.Steps[0].Name, "check the standby is ready") {
		t.Fatalf("one more step, the first: %v", p.Names())
	}
	if p.Steps[0].Commit || p.Steps[0].Optional || p.Steps[0].Undo != nil {
		t.Errorf("a plain step before anything is touched: %+v", p.Steps[0])
	}
	if err := p.Steps[0].Do(context.Background()); err != nil || called != 1 {
		t.Errorf("it reports and cannot fail: %v %d", err, called)
	}
}

// docs/flip.md, step 4: a group with a DNS target points it in its plans. While the group has a pool the pin routes and the record only follows:
// last and optional, so a DNS failure never undoes a promotion. With no pool the target is what routes: pointed where the pin was, undone by
// pointing it home, and required in the failback.
func TestThePlansPointTheGroupsTarget(t *testing.T) {
	dns := "dns:\n  targets: [{name: edge1.example.dev, group: a}, {name: edge2.example.dev, group: b}]\n  default: edge1.example.dev\n"
	m := load(t, plansFleet+dns)
	b := Backup{M: m, Group: "a", Self: "heracles", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}}
	p, err := PromotePlan(b)
	if err != nil {
		t.Fatal(err)
	}
	last := p.Steps[len(p.Steps)-1]
	if !strings.HasPrefix(names(p), "pin the atlas pool\n") || last.Name != "point edge1.example.dev at heracles" || !last.Optional || last.Undo != nil {
		t.Errorf("with a pool the record follows, last and optional:\n%s", names(p))
	}
	f, err := FailbackPlan(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(f); !strings.Contains(got, "unpin the atlas pool\npoint edge1.example.dev at atlas\nclear the promoted marker") {
		t.Errorf("failback with a pool:\n%s", got)
	}

	nopool := strings.Replace(plansFleet, ", pool: f15a7c0dc359306842f7b06d06e9638c", "", 1)
	m = load(t, nopool+dns)
	b.M = m
	if pool(m.FailoverGroups["a"]) != "" {
		t.Fatal("the fixture still has a pool")
	}
	p, err = PromotePlan(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(p); !strings.HasPrefix(got, "point edge1.example.dev at heracles\nset the promoted marker") || p.Steps[0].Undo == nil {
		t.Errorf("with no pool the target routes, first and undoable:\n%s", got)
	}
	f, _ = FailbackPlan(b)
	for _, s := range f.Steps {
		if s.Name == "point edge1.example.dev at atlas" && s.Optional {
			t.Error("with no pool, pointing the target home is required")
		}
	}
}

// group C's shape with its second backup (docs/rollout/second-backup.md): home prometheus, heracles then atlas, no pool, its DNS target; each backup has a runner of
// its own, and promote.stop names heracles's only (D4: atlas's keep running).
const twoBackupsFleet = `
version: 1
hosts:
  prometheus: {tailnet: 100.64.0.3, public: 192.0.2.3, role: worker}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: docker/standby/PROMOTED}
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
failover_groups:
  c:
    home: prometheus
    backups: [heracles, atlas]
    marker: docker/failover/PROMOTED-C
    check: {url: "https://git.example.dev/"}
    receive: {}
    promote: {stop: [runner-heracles]}
    failback: {verify: [{url: "https://git.example.dev/", status: 200}]}
services:
  gitea: {compose: docker/gitea, home: prometheus, fallbacks: [heracles, atlas], failover: c}
  runner-heracles: {compose: docker/act-runner, home: heracles, failover: none}
  runner-atlas: {compose: docker/act-runner, home: atlas, failover: none}
dns:
  targets: [{name: edge3.example.dev, group: c}]
  default: edge3.example.dev
`

// The plans run on any backup: each points the target at itself, sets the group's marker there, and stops (and starts again) only the
// promote.stop services whose home it is. Before, atlas's plans would have stopped docker/act-runner, by directory, as heracles's runner.
func TestThePlansOnASecondBackup(t *testing.T) {
	m := load(t, twoBackupsFleet)
	b := Backup{M: m, Group: "c", Self: "atlas", HomeDir: "/h", Steps: &executor.Steps{Home: "/h"}}
	p, err := PromotePlan(b)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(p), "point edge3.example.dev at atlas\nset the promoted marker docker/failover/PROMOTED-C\nstart docker/gitea <"; got != want {
		t.Errorf("atlas's promotion:\n%s", got)
	}
	f, err := FailbackPlan(b)
	if err != nil {
		t.Fatal(err)
	}
	want := `stop docker/gitea
lend group c's standby copies to prometheus
ask prometheus to receive group c's data, and wait <
wait for https://git.example.dev/ to answer at 192.0.2.3
close the lending window
point edge3.example.dev at prometheus
clear the promoted marker docker/failover/PROMOTED-C`
	if got := names(f); got != want {
		t.Errorf("atlas's failback: nothing it stopped, so nothing to wait for or start:\n%s", got)
	}
	b.Self = "heracles"
	if p, _ = PromotePlan(b); !strings.Contains(names(p), "set the promoted marker docker/failover/PROMOTED-C\nstop docker/act-runner\nstart docker/gitea <") {
		t.Errorf("heracles's promotion stops its runner:\n%s", names(p))
	}
	b.Self = "prometheus"
	if _, err := PromotePlan(b); err == nil || !strings.Contains(err.Error(), "not a backup of group c") {
		t.Errorf("the home runs no promotion: %v", err)
	}
}

// hermes #189: after pointing the target home, the failback waits the target's TTL and a margin before it starts what the promotion stopped (the
// runner, which reaches Gitea by its public name), so the runner does not connect to this host's own Caddy, answering 502 now, and stay stuck.
func TestTheFailbackWaitsForDNSBeforeItStartsTheRunner(t *testing.T) {
	m := load(t, twoBackupsFleet)
	var slept []time.Duration
	st := &executor.Steps{Home: "/h", Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}
	f, err := FailbackPlan(Backup{M: m, Group: "c", Self: "heracles", HomeDir: "/h", Steps: st})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(f); !strings.HasSuffix(got, "point edge3.example.dev at prometheus\nclear the promoted marker docker/failover/PROMOTED-C\n"+
		"wait 1m30s for the old answers for edge3.example.dev to expire\nstart docker/act-runner") {
		t.Errorf("the runner starts after the wait:\n%s", got)
	}
	wait := f.Steps[len(f.Steps)-2]
	if wait.Undo != nil || wait.Commit || wait.Optional {
		t.Errorf("the wait is a plain step: %+v", wait)
	}
	if err := wait.Do(context.Background()); err != nil || len(slept) != 1 || slept[0] != 90*time.Second {
		t.Errorf("it waits the TTL (60 s) and 30 s: %v %v", slept, err)
	}
	// with no target (a pool alone routes), nothing to wait for: as before
	m = load(t, plansFleet)
	if f, _ = FailbackPlan(Backup{M: m, Group: "a", Self: "heracles", HomeDir: "/h", Steps: st}); strings.Contains(names(f), "wait 1m30s") {
		t.Errorf("no target, no wait:\n%s", names(f))
	}
}
