// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestOneHoldsTheLockAndTheOtherWaitsOrGivesUp(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".watch.lock")
	release, err := lockFile(p, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile(p, 0); !errors.Is(err, failover.ErrLockBusy) {
		t.Fatalf("a held lock is busy at once with no wait: %v", err)
	}
	start := time.Now()
	if _, err := lockFile(p, 300*time.Millisecond); !errors.Is(err, failover.ErrLockBusy) || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("and after the wait: %v in %v", err, time.Since(start))
	}
	go func() { time.Sleep(200 * time.Millisecond); release() }()
	r2, err := lockFile(p, 3*time.Second)
	if err != nil {
		t.Fatalf("a lock let go while waiting is taken: %v", err)
	}
	r2()
}

func TestWhatAHostMayTakeOver(t *testing.T) {
	y := strings.Replace(shadowManifest, "b: {home: heracles, backups: [atlas]}",
		"b: {home: heracles, backups: [atlas], check: {url: https://status.example.dev/healthz, pool: c5b93953785a240c953572b533e77c92}}", 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	h, err := handoverFor(m, "b", "atlas", home, nil)
	if err != nil {
		t.Fatalf("group b is decided and run from Atlas: %v", err)
	}
	if h.Marker != filepath.Join(home, "m-rev") || h.Group != "b" {
		t.Errorf("the group's marker: %+v", h)
	}
	if _, err = handoverFor(m, "a", "heracles", home, nil); err != nil {
		t.Errorf("group a on Heracles: %v", err)
	}
	for name, c := range map[string]struct{ group, self, want string }{
		"another host's group": {"b", "heracles", "is decided by [atlas]"},
		"no such group":        {"zz", "atlas", "no failover group"},
	} {
		if _, err := handoverFor(m, c.group, c.self, home, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

const realDrillManifest = `
version: 1
hosts:
  atlas: {nickname: Atlas, tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: m-rev}
  heracles: {nickname: Heracles, tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: m}
cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}
failover_groups:
  b: {home: heracles, backups: [atlas], check: {url: https://status.example.dev/healthz, pool: c5b93953785a240c953572b533e77c92}, receive: {}}
services:
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
`

func TestADrillOfARealGroupNeedsItTakenOverAndIdleAndStopsNothingOtherwise(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	mf := filepath.Join(home, "manifest.yaml")
	if err := os.WriteFile(mf, []byte(realDrillManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := failoverDrill(append([]string{"--manifest", mf, "--host", "atlas"}, args...), &out, &errb)
		return code, errb.String()
	}
	if code, msg := run("start", "b"); code != 1 || !strings.Contains(msg, "Hermes does not decide group b yet") {
		t.Errorf("not taken over: %d %q", code, msg)
	}
	if err := failover.WriteTakeover(failover.TakeoverPath(dataDir(), "b"), failover.Takeover{Since: time.Now(), By: "test"}); err != nil {
		t.Fatal(err)
	}
	// promoted in the live state: not idle, and nothing is asked of the home
	db, err := state.Open(defaultStatePath())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(failover.State{Promoted: true})
	if err := db.SaveShadow(context.Background(), failover.LiveStateKey("b"), b, time.Now()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if code, msg := run("start", "b"); code != 1 || !strings.Contains(msg, "is not idle") || !strings.Contains(msg, "promoted") {
		t.Errorf("promoted: %d %q", code, msg)
	}
	if _, on, _ := failover.ReadDrill(failover.DrillPath(dataDir(), "b")); on {
		t.Error("no drill mode is written when the home could not be stopped")
	}
	if _, on, _ := failover.ReadQuiesced(failover.QuiescedPath(dataDir(), "b")); on {
		t.Error("and nothing is recorded as stopped")
	}
	if code, msg := run("home", "b"); code != 1 || !strings.Contains(msg, "drill mode is not on") {
		t.Errorf("home before start: %d %q", code, msg)
	}
	// a group on another host's decider
	if code, msg := runDrillAs(mf, "heracles", "start", "b"); code != 1 || !strings.Contains(msg, "is decided by [atlas]") {
		t.Errorf("%d %q", code, msg)
	}
}

func runDrillAs(mf, host string, args ...string) (int, string) {
	var out, errb bytes.Buffer
	code := failoverDrill(append([]string{"--manifest", mf, "--host", host}, args...), &out, &errb)
	return code, errb.String()
}

func TestAGroupsPlansCanPinItsPool(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(realDrillManifest))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	p := groupPlans{m: m, group: "b", self: "atlas", home: t.TempDir()}
	st := p.backup().Steps
	// everything a promotion or a failback calls on: the simulator builds its own Steps, so only this catches one the daemon leaves out
	if st.Compose == nil || st.Health == nil || st.HTTP == nil || st.Root == nil {
		t.Errorf("a real decider's steps need Docker (compose, health, the helper container) and an HTTP check: %+v", st)
	}
	if st.Pools == nil {
		t.Error("a decider's plans pin and unpin the pool through Cloudflare: without it the first promotion panicked (2026-10-22)")
	}
	m.Cloudflare = nil
	if p.backup().Steps.Pools != nil {
		t.Error("and with no cloudflare block there is none to give")
	}
}

func TestTheStandbyReporterTellsAndNeverStopsAPromotion(t *testing.T) {
	var titles []string
	var critical []bool
	notify := func(title, body string, c bool) {
		titles = append(titles, title+"|"+body)
		critical = append(critical, c)
	}
	run := func(rep standby.Report, err error) func(context.Context) (standby.Report, error) {
		return func(context.Context) (standby.Report, error) { return rep, err }
	}
	ctx := context.Background()
	standbyReporter(run(standby.Report{}, nil), "a", "heracles", notify)(ctx)
	if len(titles) != 0 {
		t.Errorf("a ready standby says nothing: %v", titles)
	}
	standbyReporter(run(standby.Report{}, errors.New("docker is down")), "a", "heracles", notify)(ctx)
	if len(titles) != 0 {
		t.Errorf("a check that could not run is logged and does not stop anything: %v", titles)
	}
	standbyReporter(run(standby.Report{Results: []standby.Result{{Service: "kutt", Check: "image", Status: standby.Warn, Detail: "would be pulled"}}}, nil), "a", "heracles", notify)(ctx)
	if len(titles) != 1 || critical[0] || !strings.Contains(titles[0], "kutt: image: would be pulled") {
		t.Errorf("a warning is told, not critical: %v %v", titles, critical)
	}
	standbyReporter(run(standby.Report{Results: []standby.Result{{Service: "gitea", Check: "network", Status: standby.Fail, Detail: "hooks_net does not exist"}}}, nil), "a", "heracles", notify)(ctx)
	if len(titles) != 2 || !critical[1] || !strings.Contains(titles[1], "FAIL gitea: network") || !strings.Contains(titles[1], "promotion goes on") {
		t.Errorf("a failure is critical, names the service, and says the promotion goes on: %v %v", titles, critical)
	}
}

func TestTheStandingStandbyCheckBecomesDriftFindingsAndClearsWhenFixed(t *testing.T) {
	reports := make(chan standby.Report, 4)
	runs := make(chan struct{}, 8)
	w := &standbyWatch{latest: map[string]standby.Report{}, groups: []string{"a"}, every: time.Millisecond, first: time.Millisecond,
		run: func(context.Context, string) (standby.Report, error) {
			runs <- struct{}{}
			select {
			case r := <-reports:
				return r, nil
			default:
				return standby.Report{}, errors.New("nothing more")
			}
		}}
	reports <- standby.Report{Group: "a", Results: []standby.Result{
		{Service: "gitea", Check: "network", Status: standby.OK, Detail: "fine"},
		{Service: "gitea", Check: "network", Status: standby.Fail, Detail: "external network hooks_net does not exist on heracles"},
		{Service: "kutt/server", Check: "build", Status: standby.Warn, Detail: "would build"},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	<-runs
	var got []catalog.Drift
	for i := 0; i < 200 && len(got) == 0; i++ {
		time.Sleep(5 * time.Millisecond)
		got = w.drift()
	}
	if len(got) != 2 {
		t.Fatalf("a failure and a caveat, nothing for the ok: %+v", got)
	}
	if got[0].Severity != catalog.Warn || got[0].Code != "standby-not-ready" || got[0].Service != "gitea" || !strings.Contains(got[0].Message, "hooks_net") || !strings.Contains(got[0].Message, "group a") {
		t.Errorf("a failing check is a warning naming the service: %+v", got[0])
	}
	if got[1].Severity != catalog.Info || got[1].Code != "standby-caveat" || got[1].Service != "kutt" {
		t.Errorf("a caveat is information, under the manifest's service: %+v", got[1])
	}
	// fixed: the next run is clean and the findings go
	reports <- standby.Report{Group: "a", Results: []standby.Result{{Service: "gitea", Check: "network", Status: standby.OK, Detail: "fine"}}}
	for i := 0; i < 400 && len(w.drift()) != 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if d := w.drift(); len(d) != 0 {
		t.Errorf("a clean report clears the findings: %+v", d)
	}
}

// A takeover is refused while the standby runs other images than the home (nothing is down, so it is synced first); other warnings do not refuse.
func TestATakeoverRefusesImageSkew(t *testing.T) {
	rep := standby.Report{Results: []standby.Result{
		{Service: "gitea", Check: "network", Status: standby.Fail, Detail: "hooks_net does not exist"},
		{Service: "pocket-id", Check: "skew", Status: standby.Warn, Detail: "another image here"},
		{Service: "kutt", Check: "image", Status: standby.Warn, Detail: "would be pulled"},
		{Check: standby.HomeUnasked, Status: standby.Warn, Detail: "the home could not be asked"},
	}}
	got := strings.Join(takeoverProblems(rep, "a"), "\n")
	if !strings.Contains(got, "home: the home could not be asked") {
		t.Errorf("a home that could not be asked refuses a takeover (skew was not judged):\n%s", got)
	}
	if !strings.Contains(got, "gitea: network") || !strings.Contains(got, "pocket-id: skew") || !strings.Contains(got, "--sync-standby a") || strings.Contains(got, "kutt") {
		t.Errorf("failures and skew refuse, other warnings do not:\n%s", got)
	}
}

// The standing check tells the owner when the standby comes to run other images than the home, once per change, not every half hour.
func TestTheStandingCheckTellsOfSkewOncePerChange(t *testing.T) {
	skew := func(d string) standby.Report {
		return standby.Report{Group: "a", Results: []standby.Result{{Service: "pocket-id", Check: "skew", Status: standby.Warn, Detail: d}}}
	}
	reports := make(chan standby.Report, 8)
	for _, r := range []standby.Report{skew("one"), skew("one"), skew("one"), skew("two"), skew("two"), {Group: "a"}, skew("two"), skew("two")} {
		reports <- r
	}
	var mu sync.Mutex
	var told []string
	done := make(chan struct{})
	w := &standbyWatch{latest: map[string]standby.Report{}, groups: []string{"a"}, every: time.Millisecond, first: time.Millisecond, self: "heracles",
		homeOf: func(string) string { return "atlas" },
		notify: func(title, body string) { mu.Lock(); told = append(told, title+" | "+body); mu.Unlock() },
		run: func(context.Context, string) (standby.Report, error) {
			select {
			case r := <-reports:
				return r, nil
			default:
				select {
				case <-done:
				default:
					close(done)
				}
				return standby.Report{}, errors.New("nothing more")
			}
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	<-done
	cancel()
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 3 || !strings.Contains(told[0], "heracles runs other images than atlas for group a") || !strings.Contains(told[0], "--sync-standby a") ||
		!strings.Contains(told[1], "two") || !strings.Contains(told[2], "two") {
		t.Errorf("told when it appears, when it changes, and when it comes back after a clean run:\n%s", strings.Join(told, "\n"))
	}
}

// A home that cannot be asked (restarting in a deploy) is not skew: nothing is told, and what was told before stands, also across a restart.
func TestTheStandingCheckIgnoresAnUnaskedHomeAndRemembersWhatItTold(t *testing.T) {
	skew := func(d string) standby.Report {
		return standby.Report{Group: "a", Results: []standby.Result{{Service: "pocket-id", Check: "skew", Status: standby.Warn, Detail: d}}}
	}
	unasked := standby.Report{Group: "a", Results: []standby.Result{{Check: standby.HomeUnasked, Status: standby.Warn, Detail: "connection refused"}}}
	path := filepath.Join(t.TempDir(), "standby-skew.json")
	run := func(reports ...standby.Report) []string {
		ch := make(chan standby.Report, len(reports))
		for _, r := range reports {
			ch <- r
		}
		var mu sync.Mutex
		var told []string
		done := make(chan struct{})
		w := &standbyWatch{latest: map[string]standby.Report{}, groups: []string{"a"}, every: time.Millisecond, first: time.Millisecond, self: "atlas",
			homeOf: func(string) string { return "heracles" }, path: path,
			notify: func(title, body string) { mu.Lock(); told = append(told, title+" | "+body); mu.Unlock() },
			run: func(context.Context, string) (standby.Report, error) {
				select {
				case r := <-ch:
					return r, nil
				default:
					select {
					case <-done:
					default:
						close(done)
					}
					return standby.Report{}, errors.New("nothing more")
				}
			}}
		ctx, cancel := context.WithCancel(context.Background())
		go w.Run(ctx)
		<-done
		cancel()
		mu.Lock()
		defer mu.Unlock()
		return told
	}
	if told := run(unasked); len(told) != 0 {
		t.Errorf("an unasked home was told as skew: %v", told)
	}
	if told := run(skew("one"), unasked, skew("one"), skew("one")); len(told) != 1 {
		t.Errorf("want the skew told once, an unasked home between changing nothing: %v", told)
	}
	// A restart (a deploy) with the same skew: not told again.
	if told := run(unasked, skew("one"), skew("one")); len(told) != 0 {
		t.Errorf("a restart told the same skew again: %v", told)
	}
	if told := run(skew("two"), skew("two")); len(told) != 1 || !strings.Contains(told[0], "two") {
		t.Errorf("a change after a restart is told: %v", told)
	}
}

// Skew that a second look does not find again (a deploy that had replaced the image on one host only) is never told, and the second look comes
// after w.again, not at the next standing run.
func TestTheStandingCheckTellsSkewOnlyWhenASecondLookFindsIt(t *testing.T) {
	skew := func(d string) standby.Report {
		return standby.Report{Group: "b", Results: []standby.Result{{Service: "hub/hub-support", Check: "skew", Status: standby.Warn, Detail: d}}}
	}
	clean := standby.Report{Group: "b"}
	for _, tc := range []struct {
		name    string
		reports []standby.Report
		want    []string
	}{
		{"gone at the second look", []standby.Report{skew("one"), clean}, nil},
		{"still there", []standby.Report{skew("one"), skew("one")}, []string{"one"}},
		{"another skew starts over", []standby.Report{skew("one"), skew("two"), skew("two")}, []string{"two"}},
		{"back to what was told", []standby.Report{skew("one"), skew("one"), skew("two"), skew("one"), skew("two"), clean}, []string{"one"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var told []string
			n := 0
			w := &standbyWatch{latest: map[string]standby.Report{}, groups: []string{"b"}, every: time.Hour, first: time.Millisecond, again: time.Millisecond,
				self: "atlas", homeOf: func(string) string { return "heracles" },
				notify: func(_, body string) { told = append(told, body) }}
			w.run = func(context.Context, string) (standby.Report, error) {
				r := tc.reports[n]
				if n++; n == len(tc.reports) {
					cancel() // the last report is still judged, then Run ends
				}
				return r, nil
			}
			// a run that found nothing new waits w.every: shorten it only where a case goes on after one
			if len(tc.reports) > 3 {
				w.every = time.Millisecond
			}
			w.Run(ctx)
			if n != len(tc.reports) {
				t.Fatalf("%d of %d looks were made: the second look did not come early", n, len(tc.reports))
			}
			if len(told) != len(tc.want) {
				t.Fatalf("told %q, want %q", told, tc.want)
			}
			for i, s := range tc.want {
				if !strings.Contains(told[i], s) {
					t.Errorf("told %q, want %q", told[i], s)
				}
			}
		})
	}
}

func TestTakeoverUndoOnAHost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	mf := filepath.Join(home, "manifest.yaml")
	if err := os.WriteFile(mf, []byte(tierManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	wait := undoWait
	undoWait = 0
	defer func() { undoWait = wait }()
	run := func(host string, args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := failoverTakeover(append([]string{"--manifest", mf, "--host", host, "--undo"}, args...), &out, &errb)
		return code, out.String() + errb.String()
	}
	file := failover.TakeoverPath(dataDir(), "c")
	taken := func() bool { _, on, _ := failover.ReadTakeover(file); return on }
	take := func() {
		t.Helper()
		if err := failover.WriteTakeover(file, failover.Takeover{Since: time.Now(), By: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	take()
	if code, msg := run("atlas", "zz"); code != 1 || !strings.Contains(msg, `no failover group "zz"`) {
		t.Errorf("%d %q", code, msg)
	}
	if code, msg := run("atlas", "c", "--check"); code != 0 || !strings.Contains(msg, "can be undone now") || !taken() {
		t.Errorf("--check changes nothing: %d %q", code, msg)
	}
	release, err := lockFile(liveRunLock("c"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if code, msg := run("atlas", "c"); code != 1 || !strings.Contains(msg, "in progress") || !taken() {
		t.Errorf("a run is under way: %d %q", code, msg)
	}
	release()
	if code, msg := run("atlas", "c"); code != 0 || !strings.Contains(msg, "heracles may still promote it") || taken() {
		t.Errorf("%d %q", code, msg)
	}
	if code, msg := run("atlas", "c"); code != 1 || !strings.Contains(msg, "not taken over here") {
		t.Errorf("again: %d %q", code, msg)
	}
	// a host that the manifest no longer has decide the group, with the marker of when it held it: the file is a leftover
	take()
	os.MkdirAll(filepath.Join(home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(home, "docker/failover/PROMOTED-C"), nil, 0o644)
	if code, msg := run("atlas", "c"); code != 1 || !strings.Contains(msg, "marker is set") {
		t.Errorf("a backup with its marker: %d %q", code, msg)
	}
	if code, msg := run("prometheus", "c"); code != 0 || taken() || strings.Contains(msg, "promote") {
		t.Errorf("the home: %d %q", code, msg)
	}
}
