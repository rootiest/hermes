// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/jobs"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const receiveFleet = `
version: 1
hosts:
  atlas:
    tailnet: 100.64.0.1
    role: worker
    jobs: {standby-snapshot: {max_age: 30m}}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m}
failover_groups:
  a:
    home: atlas
    backups: [heracles]
    receive:
      pause_jobs: [standby-snapshot]
      start_first: [{service: pocket-id, healthy: pocket-id}]
      containers: {gitea: [server]}
      no_archive: [gitea]
services:
  gitea:
    compose: docker/gitea
    home: atlas
    fallbacks: [heracles]
    failover: a
    data:
      - {path: docker/gitea/data/gitea/gitea.db, kind: sqlite}
      - {path: docker/gitea/data, kind: files, exclude: [gitea/gitea.db*, gitea/queues]}
  pocket-id:
    compose: docker/pocket-id
    home: atlas
    fallbacks: [heracles]
    failover: a
    data:
      - {path: docker/pocket-id/data, kind: files}
`

func TestReceiveID(t *testing.T) {
	if id, err := ReceiveID("a", "a-failback-20261019t120000-ab12cd"); err != nil || id != "a-receive-a-failback-20261019t120000-ab12cd" {
		t.Errorf("%s %v", id, err)
	}
	// the executor's own ids: what a backup's plan is really called
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := (&executor.Runner{DB: db}).Run(context.Background(), executor.Plan{Group: "a", Kind: KindFailback,
		Steps: []executor.Step{{Name: "s", Do: func(context.Context) error { return nil }}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReceiveID("a", res.ID); err != nil {
		t.Errorf("a real plan id %q: %v", res.ID, err)
	}
	for _, bad := range []string{"", "../x", "a b", "-x", "a_b", strings.Repeat("a", 81)} {
		if _, err := ReceiveID("a", bad); err == nil {
			t.Errorf("%q", bad)
		}
	}
}

func TestArchivePaths(t *testing.T) {
	got := strings.Join(ArchivePaths(load(t, receiveFleet), "a"), " ")
	if got != "docker/gitea/data/gitea/gitea.db docker/pocket-id/data" {
		t.Errorf("gitea's database only (its tree is no_archive), pocket-id's tree: %s", got)
	}
	m := load(t, strings.Replace(receiveFleet, "      no_archive: [gitea]\n", "", 1))
	if got := strings.Join(ArchivePaths(m, "a"), " "); got != "docker/gitea/data docker/pocket-id/data" {
		t.Errorf("a database inside an archived tree is in it: %s", got)
	}
}

func TestTheReceivePlan(t *testing.T) {
	m := load(t, receiveFleet)
	p, err := ReceivePlan(Receive{M: m, Group: "a", HomeDir: "/home/r", DataDir: "/d", Bin: "/b", Steps: &executor.Steps{Home: "/home/r"},
		Stager: &replicate.Stager{}}, "a-receive-x")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"clear group a's earlier failback",
		"stop docker/gitea (server)",
		"stop docker/pocket-id",
		"pause the job standby-snapshot",
		"back up docker/gitea/data/gitea/gitea.db, docker/pocket-id/data to /home/r/.hermes-failback/a/before-a-receive-x.tgz",
		"stage group a's data from its backup",
		"install group a's staged data",
		"start docker/pocket-id",
		"wait for pocket-id to be healthy",
		"start docker/gitea (server)",
		"resume the job standby-snapshot",
	}
	if got := p.Names(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("steps:\n%s", strings.Join(got, "\n"))
	}
	if p.ID != "a-receive-x" || !p.Named || p.Kind != KindReceive || p.Group != "a" {
		t.Errorf("%+v", p)
	}
	for i, s := range p.Steps {
		if s.Commit != (i == 8) {
			t.Errorf("only pocket-id healthy is the point of no return: step %d %s", i+1, s.Name)
		}
		if strings.HasPrefix(s.Name, "stop ") && s.Undo != nil {
			t.Errorf("%s: undoing it starts nothing (the backup's copies run again)", s.Name)
		}
	}
	// without start_first, the first start is the point of no return
	m2 := load(t, strings.Replace(receiveFleet, "      start_first: [{service: pocket-id, healthy: pocket-id}]\n", "", 1))
	p2, _ := ReceivePlan(Receive{M: m2, Group: "a", HomeDir: "/h", Steps: &executor.Steps{}, Stager: &replicate.Stager{}}, "x")
	for _, s := range p2.Steps {
		if s.Commit != (s.Name == "start docker/gitea (server)") {
			t.Errorf("%s commit %v", s.Name, s.Commit)
		}
	}
	if _, err := ReceivePlan(Receive{M: load(t, fleet), Group: "a"}, "x"); err == nil {
		t.Error("a group without a receive block")
	}
}

// receiveRig is heracles lending group a, and atlas's receive plan with fake Docker: compose and health recorded, the helper container
// running the install in this process.
type receiveRig struct {
	t         *testing.T
	backup    string
	home      string
	lender    *replicate.Lender
	runner    *executor.Runner
	r         Receive
	did       []string
	unhealthy bool
}

type rigCompose struct{ rig *receiveRig }

func (c rigCompose) Up(_ context.Context, dir string, svcs ...string) error {
	c.rig.did = append(c.rig.did, "up "+filepath.Base(dir)+strings.Join(svcs, ","))
	return nil
}

func (c rigCompose) Stop(_ context.Context, dir string, svcs ...string) error {
	c.rig.did = append(c.rig.did, "stop "+filepath.Base(dir)+strings.Join(svcs, ","))
	return nil
}

type rigRoot struct{ rig *receiveRig }

func (rr rigRoot) Run(_ context.Context, mounts []executor.Mount, script string) error {
	switch {
	case strings.HasPrefix(script, "/hermes failover install-root"):
		spec, err := ReadInstallSpec(filepath.Join(rr.rig.home, ".hermes-failback/a/install.json"))
		if err != nil {
			return err
		}
		in := &Installer{Home: rr.rig.home, Chown: func(string, int, int) error { return nil },
			Owner: func(string) (int, int, fs.FileMode, error) { return 0, 0, 0o644, nil }}
		switch {
		case strings.HasSuffix(script, "--restore"):
			rr.rig.did = append(rr.rig.did, "restore")
			return in.Restore(spec)
		case strings.HasSuffix(script, "--clear"):
			return in.Clear(spec)
		}
		rr.rig.did = append(rr.rig.did, "install")
		return in.Install(spec)
	case strings.Contains(script, "tar czf"):
		rr.rig.did = append(rr.rig.did, "archive")
		return nil
	}
	return errors.New("unexpected script: " + script)
}

func newReceiveRig(t *testing.T) *receiveRig {
	t.Helper()
	g := &receiveRig{t: t, backup: t.TempDir(), home: t.TempDir()}
	m := load(t, receiveFleet)
	file(t, g.backup, "docker/gitea/data/gitea/conf/app.ini", "the backup's")
	file(t, g.backup, "docker/pocket-id/data/keys/k", "the backup's key")
	db, _ := os.Create(filepath.Join(g.backup, "docker/gitea/data/gitea/gitea.db")) // an empty file is an empty SQLite database
	db.Close()
	file(t, g.home, "docker/gitea/data/gitea/conf/app.ini", "the home's")
	file(t, g.home, "docker/gitea/data/gitea/queues/q", "the home's queue")
	file(t, g.home, "docker/pocket-id/data/keys/k", "the home's key")
	g.lender = &replicate.Lender{Out: filepath.Join(g.backup, ".lend")}
	if err := Lend(g.lender, m, "a", "atlas", g.backup, time.Hour).Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer((&api.Server{Auth: host{"atlas"}, Lend: g.lender}).Handler())
	t.Cleanup(srv.Close)
	sdb, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdb.Close() })
	g.runner = &executor.Runner{DB: sdb}
	steps := &executor.Steps{Home: g.home, Compose: rigCompose{g}, Root: rigRoot{g}, Sleep: func(context.Context, time.Duration) error { return nil },
		Health: func(_ context.Context, c string) (string, error) {
			if g.unhealthy {
				return "unhealthy", nil
			}
			return "healthy", nil
		}}
	g.r = Receive{M: m, Group: "a", HomeDir: g.home, DataDir: t.TempDir(), Bin: "/hermes", Steps: steps,
		Stager: &replicate.Stager{From: srv.URL, Dir: StageDir(g.home, "a"), Wait: time.Second}}
	return g
}

func (g *receiveRig) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(g.home, rel))
	if err != nil {
		return "<none>"
	}
	return string(b)
}

func (g *receiveRig) run(id string) executor.Result {
	g.t.Helper()
	p, err := ReceivePlan(g.r, id)
	if err != nil {
		g.t.Fatal(err)
	}
	res, err := g.runner.Run(context.Background(), p)
	if err != nil {
		g.t.Fatal(err)
	}
	return res
}

func TestTheHomeReceivesItsGroupsData(t *testing.T) {
	g := newReceiveRig(t)
	res := g.run("a-receive-1")
	if res.Status != state.PlanDone {
		t.Fatalf("%+v", res)
	}
	if g.read("docker/gitea/data/gitea/conf/app.ini") != "the backup's" || g.read("docker/pocket-id/data/keys/k") != "the backup's key" ||
		g.read("docker/gitea/data/gitea/queues/q") != "the home's queue" {
		t.Error("the backup's data, the home's excluded paths")
	}
	if _, err := os.Stat(filepath.Join(g.home, "docker/gitea/data/gitea/gitea.db")); err != nil {
		t.Error("gitea's database")
	}
	if got := strings.Join(g.did, " | "); got != "stop giteaserver | stop pocket-id | archive | install | up pocket-id | up giteaserver" {
		t.Errorf("did: %s", got)
	}
	if _, paused := jobs.Paused(jobs.PauseDir(g.r.DataDir), "standby-snapshot", time.Now()); paused {
		t.Error("the job is resumed")
	}
	// asked again: its end, nothing run
	g.did = nil
	if res := g.run("a-receive-1"); res.Status != state.PlanDone || len(g.did) != 0 {
		t.Errorf("again: %+v %v", res, g.did)
	}
}

func TestAReceiveThatFailsBeforeItServesPutsTheHomesBack(t *testing.T) {
	g := newReceiveRig(t)
	g.unhealthy = true
	res := g.run("a-receive-2")
	if res.Status != state.PlanUndone {
		t.Fatalf("%+v", res)
	}
	if g.read("docker/gitea/data/gitea/conf/app.ini") != "the home's" || g.read("docker/pocket-id/data/keys/k") != "the home's key" ||
		g.read("docker/gitea/data/gitea/queues/q") != "the home's queue" {
		t.Error("the home's own data is back")
	}
	// pocket-id started and was stopped again; nothing else was started: the backup's copies run again
	if got := strings.Join(g.did, " | "); got != "stop giteaserver | stop pocket-id | archive | install | up pocket-id | stop pocket-id | restore" {
		t.Errorf("did: %s", got)
	}
	if _, paused := jobs.Paused(jobs.PauseDir(g.r.DataDir), "standby-snapshot", time.Now()); paused {
		t.Error("the job's pause is lifted")
	}
}

func TestAReceiveFailsWhenTheWindowIsClosed(t *testing.T) {
	g := newReceiveRig(t)
	g.lender.Close()
	if res := g.run("a-receive-3"); res.Status != state.PlanUndone || res.Err == nil || !strings.Contains(res.Err.Error(), "stage") {
		t.Errorf("%+v", res)
	}
	if g.read("docker/gitea/data/gitea/conf/app.ini") != "the home's" {
		t.Error("untouched")
	}
}

func TestTheQuiesceAndUnquiescePlans(t *testing.T) {
	m := load(t, receiveFleet)
	r := Receive{M: m, Group: "a", HomeDir: "/home/r", DataDir: "/d", Bin: "/b", Steps: &executor.Steps{Home: "/home/r"}, Stager: &replicate.Stager{}}
	q, err := QuiescePlan(r, "a-quiesce-x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(q.Names(), "\n"); got != "stop docker/gitea (server)\nstop docker/pocket-id" {
		t.Errorf("a quiesce stops what a receive stops, and nothing else (no data is touched):\n%s", got)
	}
	if q.Kind != KindQuiesce || !q.Named || q.ID != "a-quiesce-x" {
		t.Errorf("%+v", q)
	}
	for _, s := range q.Steps {
		if s.Undo == nil || s.Commit {
			t.Errorf("%s: a failed quiesce starts the stopped ones again, and nothing is a point of no return", s.Name)
		}
	}
	u, err := UnquiescePlan(r, "a-unquiesce-x")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(u.Names(), "\n"); got != "start docker/pocket-id\nwait for pocket-id to be healthy\nstart docker/gitea (server)" {
		t.Errorf("the services that go first, healthy, then the rest:\n%s", got)
	}
	for _, s := range u.Steps {
		if s.Commit || s.Undo != nil {
			t.Errorf("%s: starting the home's services again is not a point of no return, and stops nothing when one does not start", s.Name)
		}
	}
	if _, err := QuiescePlan(Receive{M: load(t, fleet), Group: "a"}, "x"); err == nil {
		t.Error("a group without a receive block cannot be quiesced")
	}
	if id, err := QuiesceID("a", KindQuiesce, "drill-q-1"); err != nil || id != "a-quiesce-drill-q-1" {
		t.Errorf("%q %v", id, err)
	}
	if _, err := QuiesceID("a", "receive", "x"); err == nil {
		t.Error("only a quiesce or an unquiesce")
	}
	if _, err := QuiesceID("a", KindQuiesce, "../x"); err == nil {
		t.Error("a ref is a plain name")
	}
}
