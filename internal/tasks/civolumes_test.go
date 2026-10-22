// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func hex64(c byte) string { return strings.Repeat(string(c), 64) }

func ago(h float64) time.Time { return now0.Add(-time.Duration(h * float64(time.Hour))) }

// heraclesLike is an engine shaped like a CI host after a rough week.
func heraclesLike() *dockeract.Fake {
	return &dockeract.Fake{
		Now: func() time.Time { return now0 },
		VolumeList: []dockeract.Volume{
			{Name: "GITEA-ACTIONS-TASK-old", Created: ago(7)},   // failed job, not referenced, older than 6 h
			{Name: "GITEA-ACTIONS-TASK-new", Created: ago(1)},   // may still be running
			{Name: "GITEA-ACTIONS-TASK-used", Created: ago(10)}, // a container references it
			{Name: "GITEA-ACTIONS-TASK-nodate"},                 // creation time unknown: left alone
			{Name: "act-toolcache", Created: ago(500)},          // named data: never touched
			{Name: hex64('a'), Created: ago(30)},                // anonymous, old
			{Name: hex64('b'), Created: ago(2)},                 // anonymous, recent
			{Name: hex64('c'), Created: ago(90)},                // anonymous but a stopped standby container references it
			{Name: "livesync_data", Created: ago(900)},          // named
		},
		ContainerList: []dockeract.Container{
			{ID: "c1", Name: "GITEA-ACTIONS-TASK-used_job", State: "running", Created: ago(10), Volumes: []string{"GITEA-ACTIONS-TASK-used"}},
			{ID: "c2", Name: "GITEA-ACTIONS-TASK-dead_job", State: "exited", Created: ago(30)},               // old stopped CI container
			{ID: "c3", Name: "GITEA-ACTIONS-TASK-fresh_job", State: "exited", Created: ago(2)},               // stopped but recent
			{ID: "c4", Name: "GITEA-ACTIONS-TASK-made_job", State: "created", Created: ago(48)},              // never started
			{ID: "c5", Name: "pocket-id", State: "exited", Created: ago(100), Volumes: []string{hex64('c')}}, // a standby by design: not CI
			{ID: "c6", Name: "GITEA-ACTIONS-TASK-live_job", State: "running", Created: ago(100)},             // running: never
		},
	}
}

func civ(f *dockeract.Fake, s CIVolumesSettings) *CIVolumes {
	return &CIVolumes{Docker: f, Set: s, Now: func() time.Time { return now0 }}
}

func TestCIVolumesMatchesAtlasScript(t *testing.T) {
	// ci-prune.sh: volumes named GITEA-ACTIONS-TASK-* that no container references (dangling) and are older than 6 h. Nothing else.
	f := heraclesLike()
	p := civ(f, CIVolumesSettings{Volumes: 6 * time.Hour})
	plan, err := p.Plan(bg)
	if err != nil || !reflect.DeepEqual(ids(plan), []string{"volume GITEA-ACTIONS-TASK-old"}) {
		t.Fatalf("%v %v", ids(plan), err)
	}
	if !strings.Contains(plan.Note, "1 left alone because a container references them") {
		t.Errorf("note: %q", plan.Note)
	}
	out, _ := p.Apply(bg, plan)
	if out[0].State != state.ItemDone || len(f.VolumeList) != 8 {
		t.Errorf("%+v %d", out, len(f.VolumeList))
	}
}

func TestCIVolumesMatchesHeraclesScript(t *testing.T) {
	// maintain.sh: the same volume sweep, `docker container prune --filter until=24h` (here narrowed to CI containers) and `docker volume prune`
	// (anonymous volumes no container references; here also with an age).
	f := heraclesLike()
	p := civ(f, CIVolumesSettings{Volumes: 6 * time.Hour, Containers: 24 * time.Hour, AnonymousVolumes: 24 * time.Hour})
	plan, err := p.Plan(bg)
	want := []string{
		"container GITEA-ACTIONS-TASK-dead_job",
		"container GITEA-ACTIONS-TASK-made_job",
		"volume GITEA-ACTIONS-TASK-old",
		"volume " + hex64('a'),
	}
	if err != nil || !reflect.DeepEqual(ids(plan), want) {
		t.Fatalf("plan:\n got  %v\n want %v (%v)", ids(plan), want, err)
	}
	out, err := p.Apply(bg, plan)
	if err != nil {
		t.Fatal(err)
	}
	for i, o := range out {
		if o.State != state.ItemDone {
			t.Errorf("%s: %+v", plan.Items[i].ID, o)
		}
	}
	var vols, conts []string
	for _, v := range f.VolumeList {
		vols = append(vols, v.Name)
	}
	for _, c := range f.ContainerList {
		conts = append(conts, c.Name)
	}
	wantVols := []string{"GITEA-ACTIONS-TASK-new", "GITEA-ACTIONS-TASK-used", "GITEA-ACTIONS-TASK-nodate", "act-toolcache", hex64('b'), hex64('c'), "livesync_data"}
	wantConts := []string{"GITEA-ACTIONS-TASK-used_job", "GITEA-ACTIONS-TASK-fresh_job", "pocket-id", "GITEA-ACTIONS-TASK-live_job"}
	if !sameSet(vols, wantVols) || !sameSet(conts, wantConts) {
		t.Errorf("left:\n volumes %v\n containers %v", vols, conts)
	}
}

func sameSet(a, b []string) bool {
	m := map[string]int{}
	for _, x := range a {
		m[x]++
	}
	for _, x := range b {
		m[x]--
	}
	for _, n := range m {
		if n != 0 {
			return false
		}
	}
	return true
}

func TestCIVolumesRulesAreOffUnlessSet(t *testing.T) {
	f := heraclesLike()
	plan, err := civ(f, CIVolumesSettings{}).Plan(bg)
	if err != nil || len(plan.Items) != 0 {
		t.Errorf("all rules off: %v %v", ids(plan), err)
	}
	plan, _ = civ(f, CIVolumesSettings{Containers: 24 * time.Hour}).Plan(bg)
	if got := ids(plan); len(got) != 2 || !strings.HasPrefix(got[0], "container ") {
		t.Errorf("containers only: %v", got)
	}
	plan, _ = civ(f, CIVolumesSettings{AnonymousVolumes: 24 * time.Hour}).Plan(bg)
	if got := ids(plan); !reflect.DeepEqual(got, []string{"volume " + hex64('a')}) {
		t.Errorf("anonymous only: %v", got)
	}
	s, err := CIVolumesSettingsFrom(manifest.CIVolumesConfig{})
	if err != nil || s.Volumes != 6*time.Hour || s.Containers != 0 || s.AnonymousVolumes != 0 {
		t.Errorf("manifest defaults: %+v %v", s, err)
	}
	s, _ = CIVolumesSettingsFrom(manifest.CIVolumesConfig{VolumesOlderThan: "12h", ContainersOlderThan: "24h", AnonymousVolumesOlderThan: "48h"})
	if s.Volumes != 12*time.Hour || s.Containers != 24*time.Hour || s.AnonymousVolumes != 48*time.Hour {
		t.Errorf("manifest overrides: %+v", s)
	}
}

func TestCIVolumesAgeBoundaryAndUnknownAge(t *testing.T) {
	f := &dockeract.Fake{Now: func() time.Time { return now0 }, VolumeList: []dockeract.Volume{
		{Name: "GITEA-ACTIONS-TASK-edge", Created: ago(6)}, // exactly 6 h: not older than 6 h
		{Name: "GITEA-ACTIONS-TASK-justover", Created: ago(6).Add(-time.Second)},
	}}
	plan, _ := civ(f, CIVolumesSettings{Volumes: 6 * time.Hour}).Plan(bg)
	if got := ids(plan); !reflect.DeepEqual(got, []string{"volume GITEA-ACTIONS-TASK-justover"}) {
		t.Errorf("%v", got)
	}
}

func TestCIVolumesApplyRechecks(t *testing.T) {
	f := heraclesLike()
	p := civ(f, CIVolumesSettings{Volumes: 6 * time.Hour, Containers: 24 * time.Hour, AnonymousVolumes: 24 * time.Hour})
	plan, _ := p.Plan(bg)
	// Between plan and apply: a container starts using the old volume, one planned container is started again, another is already gone, and a volume fails.
	f.ContainerList = append(f.ContainerList, dockeract.Container{ID: "c9", Name: "retry_job", State: "running", Volumes: []string{"GITEA-ACTIONS-TASK-old"}})
	for i := range f.ContainerList {
		if f.ContainerList[i].Name == "GITEA-ACTIONS-TASK-dead_job" {
			f.ContainerList[i].State = "running"
		}
	}
	for i, c := range f.ContainerList {
		if c.Name == "GITEA-ACTIONS-TASK-made_job" {
			f.ContainerList = append(f.ContainerList[:i], f.ContainerList[i+1:]...)
			break
		}
	}
	f.Fail = map[string]error{"RemoveVolume " + hex64('a'): errors.New("disk on fire")}
	out, _ := p.Apply(bg, plan)
	got := map[string]Outcome{}
	for i, it := range plan.Items {
		got[it.ID] = out[i]
	}
	if o := got["GITEA-ACTIONS-TASK-old"]; o.State != state.ItemSkipped || !strings.Contains(o.Err, "retry_job") {
		t.Errorf("a volume that gained a container: %+v", o)
	}
	if o := got["GITEA-ACTIONS-TASK-dead_job"]; o.State != state.ItemSkipped || !strings.Contains(o.Err, "running") {
		t.Errorf("a container that is running again: %+v", o)
	}
	if o := got["GITEA-ACTIONS-TASK-made_job"]; o.State != state.ItemSkipped || o.Err != "already gone" {
		t.Errorf("already gone: %+v", o)
	}
	if o := got[hex64('a')]; o.State != state.ItemFailed || o.Err != "disk on fire" {
		t.Errorf("a real failure: %+v", o)
	}
	for _, c := range f.ContainerList {
		if c.Name == "GITEA-ACTIONS-TASK-dead_job" && c.State == "running" {
			return
		}
	}
	t.Error("the container that is running again must still exist")
}

func TestCIVolumesClosedSetGuard(t *testing.T) {
	p := civ(heraclesLike(), CIVolumesSettings{Volumes: 6 * time.Hour})
	for _, it := range []Item{
		{Kind: "volume", ID: "act-toolcache"},
		{Kind: "volume", ID: hex64('a')},                // anonymous rule is off
		{Kind: "container", ID: "GITEA-ACTIONS-TASK-x"}, // container rule is off
		{Kind: "image", ID: "sha256:aa"},
	} {
		if p.closedSet(it) {
			t.Errorf("%+v must be outside the closed set", it)
		}
	}
	if !p.closedSet(Item{Kind: "volume", ID: "GITEA-ACTIONS-TASK-1"}) {
		t.Error("a CI volume is inside it")
	}
	p.Set = CIVolumesSettings{Volumes: 6 * time.Hour, Containers: time.Hour, AnonymousVolumes: time.Hour}
	if !p.closedSet(Item{Kind: "volume", ID: hex64('f')}) || !p.closedSet(Item{Kind: "container", ID: "GITEA-ACTIONS-TASK-1_job"}) || p.closedSet(Item{Kind: "container", ID: "pocket-id"}) {
		t.Error("with the rules on, CI containers and anonymous volumes are inside, other containers are not")
	}
}

// Whatever the engine holds, ci-volumes never removes a named volume that is not a CI volume, a volume a container references, a running container,
// or a container that is not a CI job container.
func TestCIVolumesProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(20261017))
	names := []string{"GITEA-ACTIONS-TASK-a", "GITEA-ACTIONS-TASK-b", "act-toolcache", "livesync_data", "portainer_data", hex64('a'), hex64('b'), hex64('0')}
	for iter := 0; iter < 400; iter++ {
		f := &dockeract.Fake{Now: func() time.Time { return now0 }}
		for _, n := range names {
			if rng.Intn(3) > 0 {
				v := dockeract.Volume{Name: n}
				if rng.Intn(5) > 0 {
					v.Created = ago(float64(rng.Intn(200)))
				}
				f.VolumeList = append(f.VolumeList, v)
			}
		}
		for i := 0; i < rng.Intn(6); i++ {
			ct := dockeract.Container{ID: fmt.Sprintf("c%d", i), Created: ago(float64(rng.Intn(200))), State: []string{"running", "exited", "created", "dead"}[rng.Intn(4)]}
			ct.Name = []string{"GITEA-ACTIONS-TASK-j" + ct.ID, "pocket-id", "standby-" + ct.ID}[rng.Intn(3)]
			for _, n := range names {
				if rng.Intn(6) == 0 {
					ct.Volumes = append(ct.Volumes, n)
				}
			}
			f.ContainerList = append(f.ContainerList, ct)
		}
		set := CIVolumesSettings{Volumes: 6 * time.Hour, Containers: time.Duration(rng.Intn(2)) * 24 * time.Hour, AnonymousVolumes: time.Duration(rng.Intn(2)) * 24 * time.Hour}
		beforeV := append([]dockeract.Volume(nil), f.VolumeList...)
		beforeC := append([]dockeract.Container(nil), f.ContainerList...)
		refs := referenced(beforeC)
		p := civ(f, set)
		plan, err := p.Plan(bg)
		if err != nil {
			t.Fatalf("iteration %d: %v", iter, err)
		}
		if _, err := p.Apply(bg, plan); err != nil {
			t.Fatal(err)
		}
		left := map[string]bool{}
		for _, v := range f.VolumeList {
			left["v:"+v.Name] = true
		}
		for _, c := range f.ContainerList {
			left["c:"+c.Name] = true
		}
		for _, v := range beforeV {
			if left["v:"+v.Name] {
				continue
			}
			_, referenced := refs[v.Name]
			ci := strings.HasPrefix(v.Name, ciVolumePrefix)
			anon := anonVolumeRE.MatchString(v.Name)
			if referenced || (!ci && !anon) || (anon && set.AnonymousVolumes == 0) || v.Created.IsZero() {
				t.Fatalf("iteration %d: removed volume %s (referenced %v, ci %v, anon %v, set %+v)", iter, v.Name, referenced, ci, anon, set)
			}
		}
		for _, c := range beforeC {
			if left["c:"+c.Name] {
				continue
			}
			if c.State == "running" || !strings.HasPrefix(c.Name, ciContainerPrefix) || set.Containers == 0 {
				t.Fatalf("iteration %d: removed container %s (%s, %+v)", iter, c.Name, c.State, set)
			}
		}
	}
}

func TestForHostBuildsCIVolumes(t *testing.T) {
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"a": {Maintenance: &manifest.Maintenance{CIVolumes: &manifest.CIVolumesConfig{
		TaskConfig: manifest.TaskConfig{Mode: "dry-run", Schedule: "every 1h"}, ContainersOlderThan: "24h"}}}}}
	entries, err := ForHost(m, "a", Deps{Docker: heraclesLike(), Now: func() time.Time { return now0 }})
	if err != nil || len(entries) != 1 || entries[0].Task.Name() != "ci-volumes" || entries[0].Cfg.Mode != manifest.ModeDryRun {
		t.Fatalf("%v %v", entries, err)
	}
	plan, err := entries[0].Task.Plan(bg)
	if err != nil || len(plan.Items) != 3 { // the old CI volume and two old stopped CI containers
		t.Errorf("%v %v", ids(plan), err)
	}
}

// leakyHost is Heracles's engine as found on 2026-10-22: job networks nothing is on, holding the address pool, beside networks that must never go.
func leakyHost() *dockeract.Fake {
	return &dockeract.Fake{
		Now: func() time.Time { return now0 },
		NetworkList: []dockeract.Network{
			{ID: "n-old", Name: "GITEA-ACTIONS-TASK-1836-WORKFLOW-CI-JOB-test-aa-test-network", Driver: "bridge", Created: ago(300)}, // the leak
			{ID: "n-old2", Name: "GITEA-ACTIONS-TASK-1837-WORKFLOW-CI-JOB-test-bb-test-network", Driver: "bridge", Created: ago(280)},
			{ID: "n-new", Name: "GITEA-ACTIONS-TASK-1900-WORKFLOW-CI-JOB-test-cc-test-network", Driver: "bridge", Created: ago(1)}, // a job may be starting
			{ID: "n-busy", Name: "GITEA-ACTIONS-TASK-1901-WORKFLOW-CI-JOB-test-dd-test-network", Driver: "bridge", Created: ago(300), Attached: []string{"c-live"}},
			{ID: "n-held", Name: "GITEA-ACTIONS-TASK-1902-WORKFLOW-CI-JOB-test-ee-test-network", Driver: "bridge", Created: ago(300)}, // a stopped, recent container is configured on it
			{ID: "n-gone", Name: "GITEA-ACTIONS-TASK-1903-WORKFLOW-CI-JOB-test-ff-test-network", Driver: "bridge", Created: ago(300)}, // only an old stopped container is on it
			{ID: "n-nodate", Name: "GITEA-ACTIONS-TASK-1904-WORKFLOW-CI-JOB-test-gg-test-network", Driver: "bridge"},                  // creation time unknown
			{ID: "b", Name: "bridge", Driver: "bridge", Created: ago(5000)},                                                           // never
			{ID: "h", Name: "hooks_net", Driver: "bridge", Created: ago(5000)},
			{ID: "c", Name: "caddy_net", Driver: "bridge", Created: ago(5000)},
			{ID: "d", Name: "dockge_default", Driver: "bridge", Created: ago(5000)},
		},
		ContainerList: []dockeract.Container{
			{ID: "c-live", Name: "GITEA-ACTIONS-TASK-1901_job", State: "running", Created: ago(2)}, // the network's endpoint list is the only thing that says it is in use
			{ID: "c-held", Name: "GITEA-ACTIONS-TASK-1902_job", State: "exited", Created: ago(2), Networks: []string{"GITEA-ACTIONS-TASK-1902-WORKFLOW-CI-JOB-test-ee-test-network"}},
			{ID: "c-dead", Name: "GITEA-ACTIONS-TASK-1903_job", State: "exited", Created: ago(300), Networks: []string{"GITEA-ACTIONS-TASK-1903-WORKFLOW-CI-JOB-test-ff-test-network"}},
			{ID: "c-hub", Name: "hub-support", State: "exited", Created: ago(500), Networks: []string{"hooks_net", "caddy_net"}},
		},
	}
}

func TestCINetworksArePlannedOnlyWhenAJobLeftThemBehind(t *testing.T) {
	f := leakyHost()
	plan, err := civ(f, CIVolumesSettings{Networks: 24 * time.Hour}).Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"network GITEA-ACTIONS-TASK-1836-WORKFLOW-CI-JOB-test-aa-test-network",
		"network GITEA-ACTIONS-TASK-1837-WORKFLOW-CI-JOB-test-bb-test-network",
	}
	if got := ids(plan); !reflect.DeepEqual(got, want) {
		t.Fatalf("only the old networks nothing is on (not the young, the attached, the one a stopped container is configured on, the undated, bridge, hooks_net, caddy_net, dockge_default):\n%v", got)
	}
	if !strings.Contains(plan.Note, "2 job networks") || !strings.Contains(plan.Note, "left alone because a container") {
		t.Errorf("the note counts them and what was left alone: %q", plan.Note)
	}
	if p, _ := civ(f, CIVolumesSettings{}).Plan(bg); len(p.Items) != 0 {
		t.Errorf("the rule is off unless set: %v", ids(p))
	}
}

func TestANetworkFreedByTheContainersRuleGoesInTheSameRun(t *testing.T) {
	f := leakyHost()
	plan, err := civ(f, CIVolumesSettings{Containers: 24 * time.Hour, Networks: 24 * time.Hour}).Plan(bg)
	if err != nil {
		t.Fatal(err)
	}
	got := ids(plan)
	i, j := indexOf(got, "container GITEA-ACTIONS-TASK-1903_job"), indexOf(got, "network GITEA-ACTIONS-TASK-1903-WORKFLOW-CI-JOB-test-ff-test-network")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("the old stopped job container is removed, then its network, in one plan: %v", got)
	}
	if indexOf(got, "network GITEA-ACTIONS-TASK-1902-WORKFLOW-CI-JOB-test-ee-test-network") >= 0 {
		t.Errorf("a network a container that stays is configured on is not: %v", got)
	}
	out, err := civ(f, CIVolumesSettings{Containers: 24 * time.Hour, Networks: 24 * time.Hour}).Apply(bg, plan)
	if err != nil {
		t.Fatal(err)
	}
	for k, o := range out {
		if o.State != state.ItemDone {
			t.Errorf("%s: %+v", got[k], o)
		}
	}
	left, _ := f.Networks(bg)
	for _, n := range left {
		if strings.HasPrefix(n.Name, "GITEA-ACTIONS-") && n.ID != "n-new" && n.ID != "n-busy" && n.ID != "n-held" && n.ID != "n-nodate" {
			t.Errorf("a leaked network is still there: %s", n.Name)
		}
	}
	if len(left) != 8 { // 11 networks less the three removed (n-old, n-old2, n-gone)
		t.Errorf("%d networks left, want 8: %+v", len(left), left)
	}
}

func indexOf(l []string, s string) int {
	for i, x := range l {
		if x == s {
			return i
		}
	}
	return -1
}

func TestANetworkThatBecameBusyIsSkippedAtApply(t *testing.T) {
	f := leakyHost()
	set := CIVolumesSettings{Networks: 24 * time.Hour}
	plan, _ := civ(f, set).Plan(bg)
	// between the plan and the apply a job starts on the first network, and the second is removed by somebody else
	for k := range f.NetworkList {
		if f.NetworkList[k].ID == "n-old" {
			f.NetworkList[k].Attached = []string{"c-new"}
		}
	}
	// a created container is configured on the second one: no endpoint yet, so the engine would not refuse; only a look at the containers does
	f.ContainerList = append(f.ContainerList, dockeract.Container{ID: "c-new2", Name: "GITEA-ACTIONS-TASK-1905_job", State: "created", Created: ago(0.1),
		Networks: []string{"GITEA-ACTIONS-TASK-1837-WORKFLOW-CI-JOB-test-bb-test-network"}})
	out, err := civ(f, set).Apply(bg, plan)
	if err != nil {
		t.Fatal(err)
	}
	if out[0].State != state.ItemSkipped || out[1].State != state.ItemSkipped || !strings.Contains(out[1].Err, "a container is on it now") {
		t.Errorf("busy now is skipped, not forced and not a failure: %+v", out)
	}
	if n, _ := f.Networks(bg); len(n) != 11 {
		t.Errorf("nothing was removed: %d", len(n))
	}
	// and one somebody else removed is skipped as gone
	f2 := leakyHost()
	plan2, _ := civ(f2, set).Plan(bg)
	f2.NetworkList = removeNet(f2.NetworkList, "n-old2")
	out2, _ := civ(f2, set).Apply(bg, plan2)
	if out2[0].State != state.ItemDone || out2[1].State != state.ItemSkipped || !strings.Contains(out2[1].Err, "gone") {
		t.Errorf("gone is skipped: %+v", out2)
	}
}

func removeNet(l []dockeract.Network, id string) []dockeract.Network {
	var out []dockeract.Network
	for _, n := range l {
		if n.ID != id {
			out = append(out, n)
		}
	}
	return out
}

func TestAFailedNetworkRemovalIsReportedAndTheRestGoOn(t *testing.T) {
	f := leakyHost()
	f.Fail = map[string]error{"RemoveNetwork n-old": errors.New("docker said no")}
	set := CIVolumesSettings{Networks: 24 * time.Hour}
	plan, _ := civ(f, set).Plan(bg)
	out, _ := civ(f, set).Apply(bg, plan)
	if out[0].State != state.ItemFailed || !strings.Contains(out[0].Err, "docker said no") || out[1].State != state.ItemDone {
		t.Errorf("the failure is the item's, the next one is still removed: %+v", out)
	}
}

func TestOnlyCINetworksCanBeInAPlan(t *testing.T) {
	c := civ(leakyHost(), CIVolumesSettings{Networks: 24 * time.Hour})
	for _, name := range []string{"bridge", "hooks_net", "caddy_net", "host", "none", "act-runner_default", "gitea-actions-lower"} {
		if c.closedSet(Item{Kind: "network", ID: name}) {
			t.Errorf("%s is outside what ci-volumes may remove", name)
		}
	}
	if !c.closedSet(Item{Kind: "network", ID: "GITEA-ACTIONS-TASK-1-WORKFLOW-x-test-network"}) {
		t.Error("a job network is inside")
	}
	if civ(leakyHost(), CIVolumesSettings{}).closedSet(Item{Kind: "network", ID: "GITEA-ACTIONS-TASK-1"}) {
		t.Error("with the rule off nothing is")
	}
}
