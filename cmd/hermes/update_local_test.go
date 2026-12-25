// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const localManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas]}
services:
  pocket-id: {compose: docker/pocket-id, home: atlas, fallbacks: [heracles], failover: a}
  hub: {compose: docker/hub, live: [atlas, heracles], failover: b, standby_containers: {atlas: [hub-support]}}
  joplin: {compose: docker/joplin, home: atlas, failover: none, data: [{path: docker/joplin/data/postgres, kind: postgres}]}
  wakapi: {compose: docker/wakapi, home: atlas, failover: none}
  mattermost: {compose: docker/mattermost, home: heracles, failover: none}
`

// localCompose is the Docker of a local update: compose stop and up, recorded, and whether they run the new version.
type localCompose struct {
	log             []string
	healthy         bool                    // whether the new version becomes healthy
	oldDown         bool                    // the version from before is not healthy when it is started again
	tagNew, runsNew bool                    // what the tag names, and what the last up started
	during          func(what string) error // asked by each up and stop (nil: it succeeds)
}

func (c *localCompose) do(ctx context.Context, what, dir string, services []string) error {
	c.log = append(c.log, what+" "+filepath.Base(dir)+" "+strings.Join(services, ","))
	if c.during != nil {
		if err := c.during(what); err != nil {
			return err
		}
	}
	return ctx.Err() // as docker, which a canceled context kills
}

func (c *localCompose) Up(ctx context.Context, dir string, services ...string) error {
	c.runsNew = c.tagNew
	return c.do(ctx, "up", dir, services)
}
func (c *localCompose) Stop(ctx context.Context, dir string, services ...string) error {
	return c.do(ctx, "stop", dir, services)
}

type updateRoot struct{ log *[]string }

func (r updateRoot) Run(_ context.Context, mounts []executor.Mount, script string) error {
	if strings.Contains(script, "tar czf") {
		*r.log = append(*r.log, "backup")
		for _, m := range mounts {
			if m.Container == "/b" {
				name := strings.SplitN(strings.SplitN(script, "tar czf /b/'", 2)[1], "'", 2)[0]
				return os.WriteFile(filepath.Join(m.Host, name), []byte("x"), 0o600)
			}
		}
	}
	if strings.Contains(script, "tar xzpf") {
		*r.log = append(*r.log, "restore")
	}
	return nil
}

func newLocalUpdate(t *testing.T) (*localUpdate, *localCompose, *[]string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	m, err := loadManifestFromString(localManifest)
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(home, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := &localCompose{healthy: true}
	steps := &executor.Steps{Home: home, Compose: c, Root: updateRoot{&c.log},
		Health: func(context.Context, string) (string, error) {
			if (c.runsNew && c.healthy) || (!c.runsNew && !c.oldDown) {
				return "healthy", nil
			}
			return "unhealthy", nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil }}
	u := update.Updater{HomeDir: home, Steps: steps, HealthTries: 2,
		Pull: func(_ context.Context, from string) error { c.log = append(c.log, "pull "+from); return nil },
		Tag: func(_ context.Context, image, ref string) error {
			if !strings.HasSuffix(ref, ":hermes-prev") {
				c.tagNew = strings.HasSuffix(image, "sha256:new")
			}
			return nil
		}}
	var homeRuns []string
	l := &localUpdate{m: m, self: "atlas", home: home, db: db, updater: u, killed: func() bool { return false },
		maintPath: filepath.Join(home, "maintenance"),
		planner: func(ids []string) *update.HomePlanner {
			return &update.HomePlanner{Self: "atlas", HomeDir: home,
				Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
					var out []standby.Use
					for _, id := range ids {
						switch id {
						case "joplin":
							out = append(out, standby.Use{Service: "joplin", Compose: "joplin-app", Dir: home + "/docker/joplin", Ref: "joplin/server:3"},
								standby.Use{Service: "joplin", Compose: "joplin-db", Dir: home + "/docker/joplin", Ref: "postgres:16"})
						case "wakapi":
							out = append(out, standby.Use{Service: "wakapi", Compose: "wakapi", Dir: home + "/docker/wakapi", Ref: "ghcr.io/muety/wakapi:2"})
						}
					}
					return out, nil, nil
				},
				Running: func(_ context.Context, _, compose string) (update.Running, error) {
					return update.Running{Container: compose, ImageID: "sha256:old", Digests: []string{"x@sha256:old"}, Healthy: true, State: "running"}, nil
				},
				Remote: func(_ context.Context, ref string) (string, error) {
					if ref == "postgres:16" {
						return "x@sha256:old", nil
					}
					return strings.SplitN(ref, ":", 2)[0] + "@sha256:new", nil
				},
				Locked:     func(string) string { return "" },
				HealthHTTP: func(string) string { return "" },
				Paths:      func(s string) []string { return map[string][]string{"joplin": {"docker/joplin/data/postgres"}}[s] },
				Compose: func(_ context.Context, dir string) (standby.Compose, error) {
					if filepath.Base(dir) == "joplin" {
						return standby.Compose{Services: map[string]standby.ComposeService{"joplin-app": {Image: "joplin/server:3"},
							"joplin-db": {Image: "postgres:16", Volumes: []standby.ComposeVolume{{Type: "bind", Source: home + "/docker/joplin/data/postgres", Target: "/var/lib/postgresql/data"}}}}}, nil
					}
					return standby.Compose{Services: map[string]standby.ComposeService{"wakapi": {Image: "ghcr.io/muety/wakapi:2"}}}, nil
				},
			}
		},
		homeRun: func(_ context.Context, group string, only []string, apply bool, stdout, stderr io.Writer) int {
			homeRuns = append(homeRuns, group+" "+strings.Join(only, ",")+map[bool]string{true: " apply", false: " plan"}[apply])
			return 0
		}}
	return l, c, &homeRuns
}

// `hermes update --dry-run all` lists every local service with its action, plans each group this host is the home of through the home's update,
// and says why the rest is not updated here.
func TestUpdateAllDryRunListsEveryService(t *testing.T) {
	l, c, homeRuns := newLocalUpdate(t)
	var out, errb bytes.Buffer
	if code := l.run(context.Background(), "all", false, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	s := out.String()
	for _, want := range []string{"atlas: its services outside the failover groups", "joplin/joplin-app", "UPDATE", "joplin/joplin-db", "CURRENT", "wakapi",
		"`hermes update all` updates 2", "hub: group b's: updated on its home heracles"} {
		if !strings.Contains(s, want) {
			t.Errorf("want %q in:\n%s", want, s)
		}
	}
	if strings.Join(*homeRuns, ";") != "a  plan" {
		t.Errorf("group a is planned through its home's update: %v", *homeRuns)
	}
	if len(c.log) != 0 {
		t.Errorf("a dry run changes nothing: %v", c.log)
	}
}

// `hermes update <service>` updates one service outside the groups: its project is stopped with it (the Postgres sidecar is not archived live), the
// update is a plan keyed by the service, its events are its own, and the window is the run's.
func TestUpdateOneServiceAppliesWithItsSidecarStopped(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	var out, errb bytes.Buffer
	if code := l.run(context.Background(), "joplin", true, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errb.String(), out.String())
	}
	want := "pull joplin/server@sha256:new,stop joplin joplin-app,joplin-db,backup,up joplin joplin-app,joplin-db"
	if got := strings.Join(c.log, ","); got != want {
		t.Errorf("the update:\n got %s\nwant %s", got, want)
	}
	evs, _ := l.db.FailoverEvents(context.Background(), "service:joplin", time.Time{}, 0)
	if len(evs) != 1 || !strings.Contains(evs[0].Detail, "updated joplin/joplin-app") {
		t.Errorf("the event is the service's: %+v", evs)
	}
	if st, _ := maintenance.Read(l.maintPath, time.Now()); st.Active {
		t.Errorf("the window ends with the run: %+v", st)
	}
	if files, _ := filepath.Glob(filepath.Join(dataDir(), localPendingPrefix+"*")); len(files) != 0 {
		t.Errorf("nothing is left to carry on: %v", files)
	}
	if !strings.Contains(out.String(), "atlas: every update is done.") {
		t.Errorf("output: %s", out.String())
	}
}

// A new version that is not healthy is rolled back with its data, and a failed plan holds the service until a person looks.
func TestUpdateOneServiceRollsBackAndAFailedPlanHoldsIt(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	c.healthy = false
	var out, errb bytes.Buffer
	if code := l.run(context.Background(), "wakapi", true, false, &out, &errb); code != 1 || !strings.Contains(errb.String(), "the update of wakapi was rolled back") {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	ctx := context.Background()
	if err := l.db.CreatePlan(ctx, state.Plan{ID: "update-wakapi-x", Group: "service:wakapi", Kind: "update", Steps: []string{"x"}, Created: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := l.db.UpdatePlan(ctx, "update-wakapi-x", 0, state.PlanFailed, "boom", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	if code := l.run(ctx, "wakapi", true, false, &out, &errb); code != 1 || !strings.Contains(errb.String(), "failed and needs a person") {
		t.Errorf("a failed plan holds it: %d %s", code, errb.String())
	}
}

// An update that has begun runs to its end when its context is canceled in the middle: to the new version when that works, else back to the old
// one on its data from before, and its end is recorded.
func TestAnUpdateCanceledInTheMiddleEnds(t *testing.T) {
	broken := errors.New("exit status 1")
	for _, c := range []struct {
		name, at string // the compose call the cancel falls in
		fails    bool   // whether that call fails too
		want     string // the compose and data steps
		status   string
	}{
		{"in the stop", "stop", false, "stop,backup,up", state.PlanDone},
		{"in a stop that fails", "stop", true, "stop,up", state.PlanUndone},
		{"in the start", "up", false, "stop,backup,up", state.PlanDone},
		{"in a start that fails", "up", true, "stop,backup,up,stop,restore,up", state.PlanUndone},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, d, _ := newLocalUpdate(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d.during = func(what string) error {
				if what != c.at || ctx.Err() != nil {
					return nil
				}
				cancel()
				if c.fails {
					return broken
				}
				return nil
			}
			var out, errb bytes.Buffer
			l.run(ctx, "joplin", true, false, &out, &errb)
			var did []string
			for _, s := range d.log {
				if w, _, _ := strings.Cut(s, " "); w != "pull" {
					did = append(did, w)
				}
			}
			if got := strings.Join(did, ","); got != c.want {
				t.Errorf("the steps:\n got %s\nwant %s\n%s", got, c.want, errb.String())
			}
			plans, err := l.db.Plans(context.Background(), "service:joplin", 1)
			if err != nil || len(plans) != 1 || plans[0].Status != c.status {
				t.Fatalf("its end is recorded: %v %+v", err, plans)
			}
			if d.runsNew != (c.status == state.PlanDone) {
				t.Errorf("the new version runs: %v after %s", d.runsNew, plans[0].Status)
			}
			if left, _ := filepath.Glob(filepath.Join(dataDir(), localPendingPrefix+"*")); len(left) != 0 {
				t.Errorf("nothing is left to carry on: %v", left)
			}
			if ev, err := l.db.FailoverEvents(context.Background(), "service:joplin", time.Time{}, 5); err != nil || len(ev) != 1 {
				t.Errorf("its end is an event: %v %+v", err, ev)
			}
		})
	}
}

// A rollback says the old version runs again only when it does: healthy, its containers running, on the image from before.
func TestARollbackSaysWhetherTheOldVersionIsBack(t *testing.T) {
	run := func(t *testing.T, setup func(l *localUpdate, c *localCompose)) (updateOutcome, string) {
		l, c, _ := newLocalUpdate(t)
		c.healthy = false
		setup(l, c)
		rep := &updateReport{}
		var out, errb bytes.Buffer
		if code := l.run(withReport(context.Background(), rep), "joplin", true, false, &out, &errb); code != 1 || len(rep.Outcomes) != 1 {
			t.Fatalf("exit %d: %+v %s", code, rep.Outcomes, errb.String())
		}
		return rep.Outcomes[0], errb.String()
	}
	containers := func(app, db update.Running) func(*localUpdate, *localCompose) {
		return func(l *localUpdate, _ *localCompose) {
			l.updater.Running = func(_ context.Context, _, compose string) (update.Running, error) {
				if left, _ := filepath.Glob(filepath.Join(dataDir(), localPendingPrefix+"*")); len(left) != 1 {
					t.Errorf("the update is kept until its end is told: %v", left)
				}
				return map[string]update.Running{"joplin-app": app, "joplin-db": db}[compose], nil
			}
		}
	}
	old, other := update.Running{ImageID: "sha256:old", State: "running"}, update.Running{ImageID: "sha256:new", State: "running"}
	o, text := run(t, containers(old, old))
	if o.Result != updRolledBack || !strings.Contains(text, "it runs old again") || strings.Contains(text, "hermes-undone") {
		t.Errorf("back: %+v\n%s", o, text)
	}
	for why, setup := range map[string]func(*localUpdate, *localCompose){
		"joplin-app is not healthy":    func(_ *localUpdate, c *localCompose) { c.oldDown = true },
		"joplin-app is exited":         containers(update.Running{ImageID: "sha256:old", State: "exited"}, old),
		"joplin-db is not created":     containers(old, update.Running{}),
		"joplin-app runs new, not old": containers(other, old),
	} {
		o, text := run(t, setup)
		if o.Result != updFailed || !strings.Contains(o.Detail, why) || !strings.Contains(text, "is not back as it was ("+why) || strings.Contains(text, "runs old again") {
			t.Errorf("want %q: %+v\n%s", why, o, text)
		}
	}
	// what the new version wrote is named when the rollback moved it aside
	_, text = run(t, func(l *localUpdate, c *localCompose) {
		c.during = func(what string) error {
			if what == "up" && !c.runsNew {
				plans, _ := l.db.Plans(context.Background(), "service:joplin", 1)
				return os.MkdirAll(filepath.Join(l.home, "docker/joplin/data/postgres.hermes-undone-"+strings.TrimPrefix(plans[0].ID, "update-")), 0o755)
			}
			return nil
		}
	})
	if !strings.Contains(text, "what the new version wrote is in docker/joplin/data/postgres.hermes-undone-joplin-") {
		t.Errorf("the data moved aside: %s", text)
	}
}

// A group's service goes through its home's update (its standby follows); a service this host only holds a copy of, or that is not here, is refused.
func TestUpdateOfAServiceGoesWhereItBelongs(t *testing.T) {
	l, _, homeRuns := newLocalUpdate(t)
	var out, errb bytes.Buffer
	if code := l.run(context.Background(), "pocket-id", true, false, &out, &errb); code != 0 || strings.Join(*homeRuns, ";") != "a pocket-id apply" {
		t.Errorf("pocket-id goes through group a's home update: %d %v", code, *homeRuns)
	}
	for svc, want := range map[string]string{"hub": "group b's: updated on its home heracles", "mattermost": "does not run on atlas", "nope": "no service \"nope\""} {
		errb.Reset()
		if code := l.run(context.Background(), svc, true, false, &out, &errb); code != 1 || !strings.Contains(errb.String(), want) {
			t.Errorf("%s: %d %q, want %q", svc, code, errb.String(), want)
		}
	}
}

func TestUpdateUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := runUpdate(nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "all | <service>") || !strings.Contains(errb.String(), "hermes update services --home") {
		t.Errorf("%d %s", code, errb.String())
	}
	errb.Reset()
	if code := runUpdate([]string{"--json", "all"}, &out, &errb); code != 2 {
		t.Errorf("--json goes with --dry-run: %d", code)
	}
}

// The report an update run fills says what was planned and how each service ended: applied, rolled back, refused.
func TestTheUpdateReportSaysHowEachServiceEnded(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	rep := &updateReport{}
	ctx := withReport(context.Background(), rep)
	var out, errb bytes.Buffer
	if code := l.run(ctx, "joplin", true, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if len(rep.Plans) != 1 || rep.Plans[0].Count(update.HomeUpdate) != 1 {
		t.Errorf("the plan: %+v", rep.Plans)
	}
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Result != updApplied || rep.Outcomes[0].Item.Service != "joplin" || rep.Outcomes[0].Group != "" {
		t.Fatalf("applied: %+v", rep.Outcomes)
	}
	c.healthy = false
	rep = &updateReport{}
	if code := l.run(withReport(context.Background(), rep), "wakapi", true, false, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Result != updRolledBack || rep.Outcomes[0].Detail == "" {
		t.Fatalf("rolled back: %+v", rep.Outcomes)
	}
	// the rolled-back plan's record holds nothing; a running plan of it refuses the next one
	if err := l.db.CreatePlan(context.Background(), state.Plan{ID: "update-wakapi-y", Group: "service:wakapi", Kind: "update", Steps: []string{"x"}, Created: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	rep = &updateReport{}
	if code := l.run(withReport(context.Background(), rep), "wakapi", true, false, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if len(rep.Outcomes) != 1 || rep.Outcomes[0].Result != updRefused || !strings.Contains(rep.Outcomes[0].Detail, "is running here") {
		t.Errorf("refused: %+v", rep.Outcomes)
	}
	var nilRep *updateReport
	nilRep.plan(update.HomePlan{})
	nilRep.outcome("", update.HomeItem{}, updApplied, "")
	nilRep.note("x")
	nilRep.notFollowed("x", "y")
}

// Once an update commits, the service's older updates lose their files from before beyond the newest kept; a rollback removes nothing.
func TestACommittedUpdatePrunesOlderArchives(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	dir := filepath.Dir(l.updater.Archive("update-joplin-joplin-app-x"))
	os.MkdirAll(dir, 0o700)
	for _, n := range []string{"update-joplin-joplin-app-20261101T000000.tgz", "update-joplin-joplin-app-20261101T000000-compose.yaml",
		"update-joplin-joplin-app-20261110T000000.tgz", "update-wakapi-20261101T000000.tgz"} {
		os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600)
	}
	c.healthy = false
	var out, errb bytes.Buffer
	l.run(context.Background(), "joplin", true, false, &out, &errb)
	if _, err := os.Stat(filepath.Join(dir, "update-joplin-joplin-app-20261101T000000.tgz")); err != nil {
		t.Fatalf("a rollback removed an archive: %v", err)
	}
	c.healthy = true
	time.Sleep(1100 * time.Millisecond) // a plan's ID has the second it starts: the next update is another plan
	out.Reset()
	errb.Reset()
	if code := l.run(context.Background(), "joplin", true, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errb.String(), out.String())
	}
	if !strings.Contains(out.String(), "removed the files of") {
		t.Errorf("output: %s", out.String())
	}
	for n, want := range map[string]bool{"update-joplin-joplin-app-20261101T000000.tgz": false, "update-joplin-joplin-app-20261101T000000-compose.yaml": false,
		"update-joplin-joplin-app-20261110T000000.tgz": false, "update-wakapi-20261101T000000.tgz": true} {
		if _, err := os.Stat(filepath.Join(dir, n)); (err == nil) != want {
			t.Errorf("%s: kept %v, want %v", n, err == nil, want)
		}
	}
}

// hermes #284: an update of a service with no data makes no archive, and its event names none.
func TestAnUpdateWithNoDataNamesNoArchive(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	var out, errb bytes.Buffer
	if code := l.run(context.Background(), "wakapi", true, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errb.String(), out.String())
	}
	if slices.Contains(c.log, "backup") {
		t.Errorf("nothing to archive: %v", c.log)
	}
	evs, _ := l.db.FailoverEvents(context.Background(), "service:wakapi", time.Time{}, 0)
	if len(evs) != 1 || strings.Contains(evs[0].Detail, ".tgz") || !strings.Contains(evs[0].Detail, "there was no data to keep") {
		t.Errorf("the event names no archive: %+v", evs)
	}
}

// hermes #284: two images of one project are updated by one plan: one stop, one archive, one start, and an event for each image.
func TestTwoImagesOfOneProjectAreArchivedOnce(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	planner := l.planner
	l.planner = func(ids []string) *update.HomePlanner {
		h := planner(ids)
		h.Remote = func(_ context.Context, ref string) (string, error) {
			return strings.SplitN(ref, ":", 2)[0] + "@sha256:new", nil
		}
		return h
	}
	var out, errb bytes.Buffer
	if code := l.run(context.Background(), "joplin", true, false, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errb.String(), out.String())
	}
	want := "pull joplin/server@sha256:new,pull postgres@sha256:new,stop joplin joplin-app,joplin-db,backup,up joplin joplin-app,joplin-db"
	if got := strings.Join(c.log, ","); got != want {
		t.Errorf("the update:\n got %s\nwant %s", got, want)
	}
	evs, _ := l.db.FailoverEvents(context.Background(), "service:joplin", time.Time{}, 0)
	if len(evs) != 2 {
		t.Fatalf("an event for each image: %+v", evs)
	}
	for _, e := range evs {
		if !strings.Contains(e.Detail, "update-joplin-") || !strings.Contains(e.Detail, ".tgz") {
			t.Errorf("each names the one archive: %s", e.Detail)
		}
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(l.updater.Archive("x")), "*.tgz"))
	if len(files) != 1 {
		t.Errorf("one archive: %v", files)
	}
}

// hermes #366: a run asked to stop (the update task, when Hermes stops) finishes the service in progress and stops before the next one, saying why.
func TestUpdateAllStopsBeforeTheNextServiceWhenAsked(t *testing.T) {
	l, c, _ := newLocalUpdate(t)
	rep := &updateReport{}
	pulled := func() int {
		n := 0
		for _, s := range c.log {
			if strings.HasPrefix(s, "pull ") {
				n++
			}
		}
		return n
	}
	ctx := withStop(withReport(context.Background(), rep), func() bool { return pulled() > 0 }) // Hermes stops during the first update
	var out, errb bytes.Buffer
	if code := l.run(ctx, "all", true, false, &out, &errb); code != 1 {
		t.Fatalf("exit %d: %s\n%s", code, errb.String(), out.String())
	}
	if pulled() != 1 || len(rep.Outcomes) != 1 || rep.Outcomes[0].Result != updApplied {
		t.Errorf("the first service is updated to the end, the second not started: %v %+v", c.log, rep.Outcomes)
	}
	if len(rep.Notes) != 1 || !strings.HasPrefix(rep.Notes[0], "hermes was stopped before ") || !strings.HasSuffix(rep.Notes[0], "; the next run takes it") ||
		!strings.Contains(errb.String(), rep.Notes[0]) {
		t.Errorf("notes %q, stderr %s", rep.Notes, errb.String())
	}
	if files, _ := filepath.Glob(filepath.Join(dataDir(), localPendingPrefix+"*")); len(files) != 0 {
		t.Errorf("nothing is left half-done: %v", files)
	}
}
