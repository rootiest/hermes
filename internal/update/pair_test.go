// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const pairManifest = `version: 1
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
  three:
    compose: docker/three
    live: [atlas, heracles, iolaus]
    data: [{path: docker/three/db.sqlite, kind: sqlite}]
    replica: {from: heracles, to: [atlas], mode: on, schedule: every 5m}
  solo: {compose: docker/solo, live: [atlas]}
`

func pairManifestT(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(pairManifest))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestThePairsOrderIsTheReceiversThenTheSource(t *testing.T) {
	m := pairManifestT(t)
	order, lead, why := PairOrder(m, "ntfy")
	if why != "" || lead != "heracles" || !slices.Equal(order, []string{"atlas", "heracles"}) {
		t.Fatalf("ntfy: %v %q %q", order, lead, why)
	}
	if Role("atlas", lead) != PairReceiver || Role("heracles", lead) != PairSource {
		t.Error("the roles")
	}
	// CouchDB replicates both ways: no safe order, refused with the reason, reported by its first live host
	order, lead, why = PairOrder(m, "livesync")
	if order != nil || lead != "atlas" || !strings.Contains(why, "both ways") || !strings.Contains(why, "by hand") {
		t.Errorf("livesync: %v %q %q", order, lead, why)
	}
	if order, _, why = PairOrder(m, "three"); order != nil || !strings.Contains(why, "iolaus is neither") {
		t.Errorf("a copy outside the replica: %v %q", order, why)
	}
	if _, _, why = PairOrder(m, "solo"); !strings.Contains(why, "one host") {
		t.Errorf("one host: %q", why)
	}
}

func pairItem(host, compose, ref, action, from string) HomeItem {
	return HomeItem{Service: "ntfy", Compose: compose, Dir: "/home/" + host + "/docker/ntfy", Ref: ref, Container: compose, OldID: "sha256:old-" + host,
		From: from, Current: "v2.37.2", Candidate: "v2.38.2", Health: "docker", Action: action, Detail: action + " on " + host}
}

func ntfyPair(atlas, heracles []HomeItem) PairPlan {
	return PairPlan{Service: "ntfy", Lead: "heracles", Order: []string{"atlas", "heracles"}, Copies: []PairCopy{
		{Host: "atlas", Role: PairReceiver, Plan: HomePlan{Home: "atlas", Items: atlas}},
		{Host: "heracles", Role: PairSource, Plan: HomePlan{Home: "heracles", Items: heracles}}}}
}

func TestAPairUpdatesWhenEveryCopyEndsOnOneImage(t *testing.T) {
	p := ntfyPair(
		[]HomeItem{pairItem("atlas", "ntfy", "binwiederhier/ntfy:v2.37.2", HomeUpdate, "binwiederhier/ntfy@sha256:new"),
			pairItem("atlas", "mollysocket", "ghcr.io/mollyim/mollysocket:1.7.1", HomeCurrent, "ghcr.io/mollyim/mollysocket@sha256:same")},
		[]HomeItem{pairItem("heracles", "ntfy", "binwiederhier/ntfy:v2.37.2", HomeUpdate, "binwiederhier/ntfy@sha256:new")})
	JudgePair(&p)
	if p.Action != HomeUpdate || !strings.Contains(p.Detail, "atlas, then heracles") {
		t.Fatalf("%s %s", p.Action, p.Detail)
	}
	if len(p.Items) != 2 {
		t.Fatalf("one line per image across the copies: %+v", p.Items)
	}
	nt, ms := p.Items[0], p.Items[1]
	if nt.Compose != "ntfy" || !slices.Equal(nt.Pair, []string{"atlas", "heracles"}) || nt.Action != HomeUpdate || !strings.Contains(nt.Detail, "with its pair") {
		t.Errorf("ntfy: %+v", nt)
	}
	if ms.Compose != "mollysocket" || !slices.Equal(ms.Pair, []string{"atlas"}) || ms.Action != HomeCurrent || !strings.HasPrefix(ms.Detail, "on atlas only") {
		t.Errorf("mollysocket: %+v", ms)
	}
	if got := p.Updates("atlas"); len(got) != 1 || got[0].Compose != "ntfy" {
		t.Errorf("atlas updates ntfy: %+v", got)
	}
}

func TestAPairIsHeldWhenOneCopyCannotFollow(t *testing.T) {
	up := func(host string) HomeItem {
		return pairItem(host, "ntfy", "binwiederhier/ntfy:v2.37.2", HomeUpdate, "binwiederhier/ntfy@sha256:new")
	}
	// a copy that is not reachable
	p := ntfyPair([]HomeItem{up("atlas")}, nil)
	p.Copies[1].Err = "connection refused"
	JudgePair(&p)
	if p.Action != HomeUnknown || !strings.Contains(p.Detail, "heracles could not be asked") || p.Items[0].Action != HomeUnknown {
		t.Errorf("unreachable: %s %s %+v", p.Action, p.Detail, p.Items)
	}
	// a copy whose new version could not be told healthy
	no := up("heracles")
	no.Action, no.Detail = HomeNoHealth, "no healthcheck"
	p = ntfyPair([]HomeItem{up("atlas")}, []HomeItem{no})
	JudgePair(&p)
	if p.Action != HomeNoHealth || !strings.Contains(p.Detail, "on heracles, ntfy is NOHEALTH") {
		t.Errorf("held: %s %s", p.Action, p.Detail)
	}
	for _, it := range p.Items {
		if it.Action != HomeNoHealth {
			t.Errorf("every line is held: %+v", it)
		}
	}
	// copies that would end on two images
	other := up("heracles")
	other.From = "binwiederhier/ntfy@sha256:other"
	p = ntfyPair([]HomeItem{up("atlas")}, []HomeItem{other})
	JudgePair(&p)
	if p.Action != HomePaired || !strings.Contains(p.Detail, "would not end on one image") {
		t.Errorf("two images: %s %s", p.Action, p.Detail)
	}
	// one copy updated by hand to another image than the other would take
	cur := up("atlas")
	cur.Action, cur.From = HomeCurrent, "binwiederhier/ntfy@sha256:older"
	p = ntfyPair([]HomeItem{cur}, []HomeItem{up("heracles")})
	JudgePair(&p)
	if p.Action != HomePaired {
		t.Errorf("a copy on another image: %s %s", p.Action, p.Detail)
	}
	// a copy that has the service unread
	p = ntfyPair([]HomeItem{up("atlas")}, nil)
	p.Copies[1].Plan.Unread = []string{"ntfy: the compose directory is not on heracles"}
	JudgePair(&p)
	if p.Action != HomeUnknown || !strings.Contains(p.Detail, "compose directory") {
		t.Errorf("unread: %s %s", p.Action, p.Detail)
	}
}

// A copy that is behind (updated by hand, or a pair update stopped between its copies) is taken to the image the others run, alone.
func TestACopyBehindCatchesUpWithTheOthers(t *testing.T) {
	cur := pairItem("atlas", "ntfy", "binwiederhier/ntfy:v2.38.2", HomeCurrent, "binwiederhier/ntfy@sha256:new")
	up := pairItem("heracles", "ntfy", "binwiederhier/ntfy:v2.37.2", HomeUpdate, "binwiederhier/ntfy@sha256:new")
	p := ntfyPair([]HomeItem{cur}, []HomeItem{up})
	JudgePair(&p)
	if p.Action != HomeUpdate || !strings.Contains(p.Detail, "only heracles changes") || len(p.Updates("atlas")) != 0 || len(p.Updates("heracles")) != 1 {
		t.Fatalf("%s %s", p.Action, p.Detail)
	}
	if p.Items[0].Action != HomeUpdate || p.Items[0].Ref != up.Ref {
		t.Errorf("the line is the copy that updates: %+v", p.Items[0])
	}
	cur2 := pairItem("heracles", "ntfy", "binwiederhier/ntfy:v2.38.2", HomeCurrent, "binwiederhier/ntfy@sha256:new")
	p = ntfyPair([]HomeItem{cur}, []HomeItem{cur2})
	JudgePair(&p)
	if p.Action != HomeCurrent {
		t.Errorf("every copy current: %s %s", p.Action, p.Detail)
	}
}

func TestPairIDs(t *testing.T) {
	id := PairID("ntfy", time.Date(2026, 11, 27, 3, 4, 5, 0, time.UTC))
	if id != "pair-ntfy-20261127T030405" || PairStamp("ntfy", id) != "20261127T030405" {
		t.Fatalf("%s %s", id, PairStamp("ntfy", id))
	}
	if PairStamp("livesync", id) != "" || PairStamp("ntfy", "pair-ntfy-x") != "" {
		t.Error("not this service's, or no time")
	}
	if PairUpdateID("ntfy", "20261127T030405") != "update-ntfy-20261127T030405" || KeyOf(PairUpdateID("ntfy", "20261127T030405")) != "update-ntfy" {
		t.Error("a copy's update is an update of the service: its archives are pruned with the others")
	}
}

// rollbackDocker is the Docker of a rollback: what was done, in order, and a health that follows the image that runs.
type rollbackDocker struct {
	log     []string
	running string
	tags    map[string]string
}

func (d *rollbackDocker) Up(_ context.Context, dir string, services ...string) error {
	d.running = d.tags["binwiederhier/ntfy:v2.37.2"]
	d.log = append(d.log, "up "+strings.Join(services, ","))
	return nil
}
func (d *rollbackDocker) Stop(_ context.Context, dir string, services ...string) error {
	d.log = append(d.log, "stop "+strings.Join(services, ","))
	return nil
}

func TestTheRollbackOfACommittedCopyRestoresItsDataAndOldVersion(t *testing.T) {
	home := t.TempDir()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	d := &rollbackDocker{running: "sha256:new", tags: map[string]string{"binwiederhier/ntfy:v2.37.2": "sha256:new"}}
	steps := &executor.Steps{Home: home, Compose: d, Root: fakeRoot{&d.log},
		Health: func(context.Context, string) (string, error) {
			if d.running == "sha256:old" {
				return "healthy", nil
			}
			return "unhealthy", nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil }}
	u := Updater{HomeDir: home, Steps: steps, HealthTries: 2,
		Tag: func(_ context.Context, image, ref string) error {
			d.tags[ref] = image
			d.log = append(d.log, "tag "+ref+"="+image)
			return nil
		}}
	upd := PairUpdateID("ntfy", "20261127T030405")
	os.MkdirAll(filepath.Dir(u.Archive(upd)), 0o700)
	os.WriteFile(u.Archive(upd), []byte("x"), 0o600)
	it := HomeItem{Service: "ntfy", Compose: "ntfy", Dir: home + "/docker/ntfy", Ref: "binwiederhier/ntfy:v2.37.2", Container: "ntfy", OldID: "sha256:old",
		From: "binwiederhier/ntfy@sha256:new", Health: "docker", Paths: []string{"docker/ntfy/ntfy/lib/user.db"}, With: []string{"mollysocket"}, Action: HomeUpdate}
	plan := u.RollbackPlanFor(PairRollbackID("ntfy", "20261127T030405"), upd, []HomeItem{it})
	if plan.Group != "service:ntfy" || plan.Kind != "update-rollback" || !plan.Named {
		t.Errorf("one plan of the service at a time: %+v", plan)
	}
	commit := -1
	for i, s := range plan.Steps {
		if s.Commit {
			commit = i
		}
	}
	if commit < 0 || !strings.HasPrefix(plan.Steps[commit].Name, "stop") {
		t.Errorf("the stop is its point of no return: %v", plan.Names())
	}
	res, err := (&executor.Runner{DB: db}).Run(context.Background(), plan)
	if err != nil || res.Status != state.PlanDone {
		t.Fatalf("%v %+v", err, res)
	}
	want := "stop ntfy,mollysocket,restore,tag binwiederhier/ntfy:v2.37.2=sha256:old,up ntfy,mollysocket"
	if got := strings.Join(d.log, ","); got != want {
		t.Errorf("the steps:\n got %s\nwant %s", got, want)
	}

	// a moved compose file is put back; a failure after the stop is not undone (that would start the new version again)
	file := filepath.Join(home, "compose.yaml")
	os.WriteFile(file, []byte("image: binwiederhier/ntfy:v2.38.2\n"), 0o644)
	os.WriteFile(u.ComposeBackup(upd, file), []byte("image: binwiederhier/ntfy:v2.37.2\n"), 0o600)
	moved := it
	moved.To, moved.File, moved.Written = "binwiederhier/ntfy:v2.38.2", file, "binwiederhier/ntfy:v2.37.2"
	d.log, d.running, d.tags["binwiederhier/ntfy:v2.37.2"] = nil, "sha256:new", "sha256:new"
	res, err = (&executor.Runner{DB: db}).Run(context.Background(), u.RollbackPlanFor(PairRollbackID("ntfy", "20261127T040000"), upd, []HomeItem{moved}))
	if err != nil || res.Status != state.PlanFailed {
		t.Fatalf("still unhealthy: failed, needs a person: %v %+v", err, res)
	}
	if b, _ := os.ReadFile(file); string(b) != "image: binwiederhier/ntfy:v2.37.2\n" {
		t.Errorf("the compose file is put back: %s", b)
	}
	if slices.Contains(d.log, "tag binwiederhier/ntfy:v2.37.2=sha256:old") {
		t.Errorf("a moved tag is not pointed back: the file names the old tag again: %v", d.log)
	}
}

func TestThePairsBudgetCoversEveryCopyAndItsRollback(t *testing.T) {
	u := Updater{HealthTries: 60, HealthEvery: 5 * time.Second}
	one := pairItem("atlas", "ntfy", "binwiederhier/ntfy:v2.37.2", HomeUpdate, "binwiederhier/ntfy@sha256:new")
	p := ntfyPair([]HomeItem{one}, []HomeItem{one})
	if got, each := u.BudgetPair(p), u.BudgetAll([]HomeItem{one}, false); got != 10*time.Minute+4*each {
		t.Errorf("%s (each copy %s)", got, each)
	}
}
