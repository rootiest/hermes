// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// fleet is today's shape: group a (home atlas, backup heracles, the witness) and group b (home heracles, backup atlas), the hub live on both.
const fleet = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, edge: true, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, edge: true, promoted_marker: docker/standby/PROMOTED}
  prometheus: {tailnet: 100.64.0.3, role: worker}
  hestia: {tailnet: 100.64.0.9, role: standalone}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
`

func TestTheGroupsOfToday(t *testing.T) {
	m := parse(t, fleet)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := m.GroupServices("a"); !slices.Equal(got, []string{"gitea", "memos"}) {
		t.Errorf("group a: %v", got)
	}
	if got := m.GroupServices("b"); !slices.Equal(got, []string{"hub"}) {
		t.Errorf("group b: %v", got)
	}
	// the witness decides, except for the group whose home it is: no host judges its own outage
	if d := m.Decider("a"); d != "heracles" {
		t.Errorf("decider of a: %q", d)
	}
	if d := m.Decider("b"); d != "atlas" {
		t.Errorf("decider of b: %q", d)
	}
	if d := m.Decider("zz"); d != "" {
		t.Errorf("an unknown group has no decider: %q", d)
	}
	if notes := m.Lint(); len(notes) != 0 && strings.Contains(strings.Join(notes, "\n"), "failover") {
		t.Errorf("nothing is adopted or uncovered: %v", notes)
	}
}

func TestAForgottenServiceIsAdopted(t *testing.T) {
	m := parse(t, fleet+`
  vaultwarden: {compose: docker/vw, home: atlas, fallbacks: [heracles]}
  wakapi: {compose: docker/wakapi, home: atlas}
  runner: {compose: docker/runner, home: atlas, failover: none}
  immich: {compose: docker/immich, home: hestia}
  mattermost: {compose: docker/mm, home: prometheus, fallbacks: [atlas]}
  caddy: {compose: docker/caddy, live: [atlas, heracles]}
`)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]Membership{
		"vaultwarden": {Group: "a", Adopted: true},       // a copy is kept on heracles: it moves with a, and is noted
		"wakapi":      {Uncovered: true, Candidate: "a"}, // no copy on heracles: it is not promoted, and is noted
		"runner":      {},                                // left out on purpose, silently
		"immich":      {},                                // a standalone host never fails over
		"mattermost":  {},                                // no group has prometheus as its home
		"caddy":       {},                                // live services run everywhere
		"gitea":       {Group: "a"},                      // explicit
	} {
		if got := m.Membership(id); got != want {
			t.Errorf("%s: %+v, want %+v", id, got, want)
		}
	}
	if got := m.GroupServices("a"); !slices.Equal(got, []string{"gitea", "memos", "vaultwarden"}) {
		t.Errorf("group a with the adopted service: %v", got)
	}
	notes := strings.Join(m.Lint(), "\n")
	for _, want := range []string{
		"services.vaultwarden.failover: not set, so it fails over with group a",
		"services.wakapi.failover: not set, and it has no copy on heracles, so it would not come back if atlas failed over",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
	for _, quiet := range []string{"runner", "immich", "mattermost", "caddy", "gitea"} {
		if strings.Contains(notes, "services."+quiet+".failover") {
			t.Errorf("%s is noted:\n%s", quiet, notes)
		}
	}
}

func TestAdoptionPicksTheLargestGroupThenTheFirstName(t *testing.T) {
	y := `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: p}
  prometheus: {tailnet: 100.64.0.3, role: worker, promoted_marker: q}
failover_groups:
  x: {home: atlas, backups: [prometheus]}
  y: {home: atlas, backups: [heracles]}
services:
  one: {compose: docker/one, home: atlas, fallbacks: [heracles], failover: y}
  two: {compose: docker/two, home: atlas, fallbacks: [heracles, prometheus]}
`
	m := parse(t, y)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := m.Membership("two"); got != (Membership{Group: "y", Adopted: true}) {
		t.Errorf("the group with more members: %+v", got)
	}
	// a tie (no members in either): the name that sorts first, x, whose backup prometheus holds a copy
	m = parse(t, strings.Replace(y, "failover: y", "failover: none", 1))
	if got := m.Membership("two"); got != (Membership{Group: "x", Adopted: true}) {
		t.Errorf("a tie: %+v", got)
	}
}

func TestFailoverProblems(t *testing.T) {
	for name, c := range map[string]struct{ old, new, want string }{
		"unknown group":             {"failover: a}", "failover: c}", `unknown failover group "c"`},
		"another home":              {"memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}", "memos: {compose: docker/memos, home: prometheus, failover: a}", "group a's home is atlas"},
		"other fallbacks":           {"memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}", "memos: {compose: docker/memos, home: atlas, fallbacks: [prometheus], failover: a}", "must start with group a's backups"},
		"the backups after another": {"memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}", "memos: {compose: docker/memos, home: atlas, fallbacks: [prometheus, heracles], failover: a}", "must start with group a's backups"},
		"live, not on every host":   {"live: [atlas, heracles]", "live: [heracles, prometheus]", "must run on atlas"},
		"live, no standby":          {"standby_containers: {atlas: [hub-support]}, ", "", "needs standby_containers on atlas"},
		"unknown home":              {"a: {home: atlas,", "a: {home: zeus,", `failover_groups.a.home: unknown host "zeus"`},
		"standalone home":           {"a: {home: atlas,", "a: {home: hestia,", "standalone and never fails over"},
		"no backups":                {"b: {home: heracles, backups: [atlas]}", "b: {home: heracles, backups: []}", "at least one backup"},
		"home as backup":            {"backups: [atlas]}", "backups: [heracles]}", "is the home host"},
		"twice":                     {"backups: [atlas]}", "backups: [atlas, atlas]}", "listed twice"},
		"standalone backup":         {"backups: [atlas]}", "backups: [hestia]}", "standalone and cannot take over"},
		"no marker":                 {"role: witness, edge: true, promoted_marker: docker/standby/PROMOTED}", "role: witness, edge: true}", "needs a promoted_marker"},
		"a group named none":        {"b: {home: heracles", "none: {home: heracles", `not be "none"`},
		"one marker, two groups":    {"b: {home: heracles, backups: [atlas]}", "b: {home: heracles, backups: [atlas]}\n  c: {home: prometheus, backups: [heracles]}", "already the first backup of group a"},
	} {
		y := strings.Replace(fleet, c.old, c.new, 1)
		if y == fleet {
			t.Fatalf("%s: the edit did not apply", name)
		}
		err := parse(t, y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestGroupChecks(t *testing.T) {
	const pool = "f15a7c0dc359306842f7b06d06e9638c"
	good := strings.Replace(fleet, "atlas: {tailnet: 100.64.0.1,", "atlas: {tailnet: 100.64.0.1, public: 192.0.2.1,", 1) +
		"cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}\n"
	good = strings.Replace(good, "a: {home: atlas, backups: [heracles]}", "a: {home: atlas, backups: [heracles], check: {url: https://git.example.dev/, pool: "+pool+"}}", 1)
	m := parse(t, good)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if c := m.FailoverGroups["a"].Check; c == nil || c.URL != "https://git.example.dev/" || c.Pool != pool || m.Cloudflare.Account != "eb787f141a97e19e9c8c8ac51f5a6814" {
		t.Errorf("parsed: %+v %+v", c, m.Cloudflare)
	}
	for name, c := range map[string]struct{ old, new, want string }{
		"http":             {"url: https://git.example.dev/", "url: http://git.example.dev/", "check.url: must be an https:// URL"},
		"a port":           {"url: https://git.example.dev/", "url: https://git.example.dev:8443/", "check.url: must be an https:// URL"},
		"a pool name":      {"pool: " + pool, "pool: atlas", "check.pool: must be a Cloudflare pool id"},
		"no public":        {"public: 192.0.2.1, ", "", `the home "atlas" has no public address`},
		"no account":       {"cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}\n", "", "needs the top-level cloudflare block"},
		"a bad account":    {"account: eb787f141a97e19e9c8c8ac51f5a6814", "account: rootiest", "cloudflare.account: must be a Cloudflare account id"},
		"a bad token path": {"account: eb787f141a97e19e9c8c8ac51f5a6814}", "account: eb787f141a97e19e9c8c8ac51f5a6814, token: ../token}", "cloudflare.token"},
	} {
		y := strings.Replace(good, c.old, c.new, 1)
		if y == good {
			t.Fatalf("%s: the edit did not apply", name)
		}
		if err := parse(t, y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestGroupReceive(t *testing.T) {
	good := strings.Replace(fleet, "atlas: {tailnet: 100.64.0.1,", "atlas: {jobs: {standby-snapshot: {max_age: 30m}}, tailnet: 100.64.0.1,", 1)
	good = strings.Replace(good, "a: {home: atlas, backups: [heracles]}",
		"a: {home: atlas, backups: [heracles], receive: {pause_jobs: [standby-snapshot], start_first: [{service: memos, healthy: memos-app}], containers: {gitea: [server]}, no_archive: [gitea]}}", 1)
	m := parse(t, good)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	r := m.FailoverGroups["a"].Receive
	if r == nil || r.PauseJobs[0] != "standby-snapshot" || r.StartFirst[0] != (StartFirst{Service: "memos", Healthy: "memos-app"}) || r.Containers["gitea"][0] != "server" || r.NoArchive[0] != "gitea" {
		t.Errorf("parsed: %+v", r)
	}
	for name, c := range map[string]struct{ old, new, want string }{
		"another host's job":     {"pause_jobs: [standby-snapshot]", "pause_jobs: [pull-rev]", `"pull-rev" is not a job of the home atlas`},
		"first, another group's": {"service: memos,", "service: hub,", `start_first: "hub" is not a service of group a`},
		"first, twice":           {"start_first: [{service: memos, healthy: memos-app}]", "start_first: [{service: memos, healthy: m}, {service: memos, healthy: m}]", `"memos" is listed twice`},
		"first, no container":    {"healthy: memos-app", "healthy: ''", "healthy must name a container"},
		"containers, unknown":    {"containers: {gitea: [server]}", "containers: {nope: [server]}", `containers: "nope" is not a service of group a`},
		"containers, empty":      {"containers: {gitea: [server]}", "containers: {gitea: []}", "name at least one compose service"},
		"containers, bad name":   {"containers: {gitea: [server]}", "containers: {gitea: [Server]}", `"Server" is not a compose service name`},
		"no_archive, unknown":    {"no_archive: [gitea]", "no_archive: [hub]", `no_archive: "hub" is not a service of group a`},
	} {
		y := strings.Replace(good, c.old, c.new, 1)
		if y == good {
			t.Fatalf("%s: the edit did not apply", name)
		}
		if err := parse(t, y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestGroupPromoteAndFailback(t *testing.T) {
	const pool = "f15a7c0dc359306842f7b06d06e9638c"
	good := strings.Replace(fleet, "atlas: {tailnet: 100.64.0.1,", "atlas: {tailnet: 100.64.0.1, public: 192.0.2.1,", 1) +
		"  runner: {compose: docker/act-runner, home: heracles, failover: none}\n"
	good = strings.Replace(good, "services:\n", "cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}\nservices:\n", 1)
	good = strings.Replace(good, "a: {home: atlas, backups: [heracles]}", "a: {home: atlas, backups: [heracles], check: {url: https://git.example.dev/, pool: "+pool+"}, "+
		"promote: {stop: [runner]}, failback: {readable: [memos], verify: [{url: https://git.example.dev/}, {url: https://desk.example.dev/healthz, status: 200}]}}", 1)
	m := parse(t, good)
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	g := m.FailoverGroups["a"]
	if g.Promote.Stop[0] != "runner" || g.Failback.Readable[0] != "memos" || g.Failback.Verify[1] != (Verify{URL: "https://desk.example.dev/healthz", Status: 200}) {
		t.Errorf("parsed: %+v %+v", g.Promote, g.Failback)
	}
	for name, c := range map[string]struct{ old, new, want string }{
		"stop, unknown":       {"stop: [runner]", "stop: [nope]", `promote.stop: unknown service "nope"`},
		"stop, not on backup": {"stop: [runner]", "stop: [gitea]", `"gitea" does not run on a backup of the group ([heracles])`},
		"readable, elsewhere": {"readable: [memos]", "readable: [hub]", `failback.readable: "hub" is not a service of group a`},
		"verify, none":        {"verify: [{url: https://git.example.dev/}, {url: https://desk.example.dev/healthz, status: 200}]", "verify: []", "at least one URL"},
		"verify, http":        {"{url: https://git.example.dev/}, {url", "{url: http://git.example.dev/}, {url", "failback.verify: must be an https:// URL"},
		"verify, a 5xx":       {"status: 200", "status: 503", "status must be an HTTP status below 500"},
		"failback, no check":  {"check: {url: https://git.example.dev/, pool: " + pool + "}, ", "", "needs the group's check"},
	} {
		y := strings.Replace(good, c.old, c.new, 1)
		if y == good {
			t.Fatalf("%s: the edit did not apply", name)
		}
		if err := parse(t, y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestADrillGroupHasAMarkerOfItsOwnAndMayHaveNoPool(t *testing.T) {
	const fleet = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker}
  heracles: {tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: docker/standby/PROMOTED}
cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}
failover_groups:
  a: {home: atlas, backups: [heracles], check: {url: "https://git.example.dev/", pool: f15a7c0dc359306842f7b06d06e9638c}}
  d:
    home: atlas
    backups: [heracles]
    drill: true
    marker: docker/failover/PROMOTED-DRILL
    failback: {verify: [{url: "https://drill.example.dev/"}]}
services:
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
`
	m := parse(t, fleet)
	if err := m.Validate(); err != nil {
		t.Fatalf("a drill group beside group a, on the same first backup: %v", err)
	}
	if m.GroupMarker("d") != "docker/failover/PROMOTED-DRILL" || m.GroupMarker("a") != "docker/standby/PROMOTED" || m.GroupMarker("zz") != "" {
		t.Errorf("markers: %q %q", m.GroupMarker("d"), m.GroupMarker("a"))
	}
	for name, c := range map[string]struct{ from, to, want string }{
		"drill without a marker":       {"    marker: docker/failover/PROMOTED-DRILL\n", "", "a drill group needs a marker of its own"},
		"the bash scripts' marker":     {"marker: docker/failover/PROMOTED-DRILL", "marker: docker/standby/PROMOTED", "which the bash scripts read"},
		"a marker outside home":        {"marker: docker/failover/PROMOTED-DRILL", "marker: ../x", "failover_groups.d.marker"},
		"no pool, not a drill":         {"    drill: true\n", "    check: {url: \"https://d.example.dev/\"}\n", "failover_groups.d.check.pool"},
		"failback without check":       {"    drill: true\n", "", "needs the group's check"},
		"two groups on one own marker": {"  a: {home: atlas, backups: [heracles], check:", "  a: {home: atlas, backups: [heracles], marker: docker/failover/PROMOTED-DRILL, check:", "is group a's marker too"},
		"two on the host's marker":     {"    marker: docker/failover/PROMOTED-DRILL\n", "", "already the first backup of group a"},
	} {
		y := strings.Replace(fleet, c.from, c.to, 1)
		if y == fleet {
			t.Fatalf("%s: the fixture did not change", name)
		}
		if err := parse(t, y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
	// a drill group may have a check with no pool
	y := strings.Replace(fleet, "    drill: true\n", "    drill: true\n    check: {url: \"https://drill.example.dev/\"}\n", 1)
	if err := parse(t, y).Validate(); err != nil {
		t.Errorf("a drill check without a pool: %v", err)
	}
}

// The bash watchers are retired (docs/rollout/bash-failover-retirement.md, Phase 3): a group's watcher key is refused, as any unknown field is, so a manifest that
// still names one is caught by `hermes manifest check` and the deploy, not silently ignored.
func TestAGroupsBashWatcherIsRetired(t *testing.T) {
	const fleet = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  b: {home: heracles, backups: [atlas], watcher: {script: docker/failover/watch-rev.sh}}
services:
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
`
	if _, err := Parse(strings.NewReader(fleet)); err == nil || !strings.Contains(err.Error(), "watcher") {
		t.Errorf("a watcher key is refused: %v", err)
	}
}

func TestAGroupsFenceMode(t *testing.T) {
	const fleet = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles], fence: on}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`
	if err := parse(t, fleet).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "dry-run"} {
		if err := parse(t, strings.Replace(fleet, "fence: on", "fence: "+mode, 1)).Validate(); err != nil {
			t.Errorf("%s: %v", mode, err)
		}
	}
	err := parse(t, strings.Replace(fleet, "fence: on", "fence: yes", 1)).Validate()
	if err == nil || !strings.Contains(err.Error(), "failover_groups.a.fence") {
		t.Errorf("an unknown mode: %v", err)
	}
	drill := strings.Replace(fleet, "fence: on}", "fence: on, drill: true, marker: docker/failover/PROMOTED-DRILL}", 1)
	err = parse(t, drill).Validate()
	if err == nil || !strings.Contains(err.Error(), "a drill group has no fence") {
		t.Errorf("a drill group: %v", err)
	}
}

func TestAGroupsSelfFenceMode(t *testing.T) {
	const fleet = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles], self_fence: on}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
`
	for _, mode := range []string{"on", "off", "dry-run"} {
		if err := parse(t, strings.Replace(fleet, "self_fence: on", "self_fence: "+mode, 1)).Validate(); err != nil {
			t.Errorf("%s: %v", mode, err)
		}
	}
	if err := parse(t, strings.Replace(fleet, "self_fence: on", "self_fence: yes", 1)).Validate(); err == nil || !strings.Contains(err.Error(), "failover_groups.a.self_fence") {
		t.Errorf("an unknown mode: %v", err)
	}
	drill := strings.Replace(fleet, "self_fence: on}", "self_fence: on, drill: true, marker: docker/failover/PROMOTED-DRILL}", 1)
	if err := parse(t, drill).Validate(); err == nil || !strings.Contains(err.Error(), "a drill group has no self-fence") {
		t.Errorf("a drill group: %v", err)
	}
}

// docs/rollout/gitea-move.md, P1: a group member may keep a copy on more hosts than the group's backups (a planned move's target), after them.
func TestAnExtraFallbackAfterTheGroupsBackups(t *testing.T) {
	y := strings.Replace(fleet, "memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}",
		"memos: {compose: docker/memos, home: atlas, fallbacks: [heracles, prometheus], failover: a}", 1)
	if y == fleet {
		t.Fatal("the edit did not apply")
	}
	if err := parse(t, y).Validate(); err != nil {
		t.Errorf("a copy after the backups: %v", err)
	}
}

// A group may name its own decider (docs/rollout/gitea-move.md): one of its backups, when the witness is none of them (the rule gives the witness, heracles). It can
// name no other host: a live decider is a backup, where the plans run (docs/rollout/second-backup.md: any of them, which then decides first).
func TestAGroupMayNameItsFirstBackupAsItsDecider(t *testing.T) {
	const c = "  c: {home: atlas, backups: [prometheus], marker: docker/failover/PROMOTED-C%s}\n"
	with := func(extra string) string {
		return strings.Replace(fleet, "  b: {home: heracles, backups: [atlas]}\n", "  b: {home: heracles, backups: [atlas]}\n"+fmt.Sprintf(c, extra), 1)
	}
	m := parse(t, with(""))
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := m.Decider("c"); got != "heracles" {
		t.Fatalf("the rule gives the witness, which is not c's first backup: %s", got)
	}
	m = parse(t, with(", decider: prometheus"))
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := m.Decider("c"); got != "prometheus" {
		t.Errorf("the group's own: %s", got)
	}
	for name, c := range map[string]struct{ extra, want string }{
		"unknown":      {", decider: zeus", `decider: unknown host "zeus"`},
		"standalone":   {", decider: hestia", "standalone and cannot judge"},
		"the home":     {", decider: atlas", "decider must see it from outside"},
		"not a backup": {", decider: heracles", "must be one of the group's backups [prometheus]"},
	} {
		if err := parse(t, with(c.extra)).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A group's second backup (docs/rollout/second-backup.md): its deciders are its decider, then its other backups in order; it needs a marker of its own, kept on every
// backup, which no other group uses on any of them.
func TestASecondBackup(t *testing.T) {
	with := func(c string) string {
		return strings.Replace(fleet, "  b: {home: heracles, backups: [atlas]}\n", "  b: {home: heracles, backups: [atlas]}\n"+c, 1)
	}
	const c = "  c: {home: prometheus, backups: [heracles, atlas], marker: docker/failover/PROMOTED-C}\n"
	m := parse(t, with(c))
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	for g, want := range map[string][]string{
		"a":  {"heracles"},          // the witness, its one backup
		"b":  {"atlas"},             // the witness's own group: its backup
		"c":  {"heracles", "atlas"}, // the witness, then the second backup
		"zz": nil,
	} {
		if got := m.Deciders(g); !slices.Equal(got, want) {
			t.Errorf("deciders of %s: %v, want %v", g, got, want)
		}
	}
	// a decider that is not a backup (the witness, for a group it does not back up) comes first, and every backup follows it
	m = parse(t, with("  c: {home: prometheus, backups: [atlas], marker: docker/failover/PROMOTED-C}\n"))
	if got := m.Deciders("c"); !slices.Equal(got, []string{"heracles", "atlas"}) {
		t.Errorf("deciders of a group the witness does not back up: %v", got)
	}

	// promote.stop may name a service of any backup: each stops only its own
	m = parse(t, with(c)+"  runner-atlas: {compose: docker/act-runner, home: atlas, failover: none}\n")
	g := m.FailoverGroups["c"]
	g.Promote = &GroupPromote{Stop: []string{"runner-atlas"}}
	m.FailoverGroups["c"] = g
	if err := m.Validate(); err != nil {
		t.Errorf("a second backup's service in promote.stop: %v", err)
	}
	g.Promote.Stop = []string{"hub"} // a live service: the home of none
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), `"hub" does not run on a backup of the group ([heracles atlas])`) {
		t.Errorf("a service on no backup: %v", err)
	}

	for name, c := range map[string]struct{ group, want string }{
		"no marker of its own": {"  c: {home: prometheus, backups: [heracles, atlas]}\n", "a group with a second backup needs a marker of its own"},
		// atlas is the second backup of c and the first of d: one file cannot say which of the two it holds
		"a marker shared on the second backup": {c + "  d: {home: prometheus, backups: [atlas], marker: docker/failover/PROMOTED-C}\n",
			`is group c's marker too on atlas`},
	} {
		if err := parse(t, with(c.group)).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// failoverNote is the first Lint note about that field, "" when there is none.
func failoverNote(m *Manifest, where string) string {
	for _, n := range m.Lint() {
		if strings.HasPrefix(n, where+": ") {
			return n
		}
	}
	return ""
}

// The host that judges a group has to be one of its backups, where the plans run: left to the rule, it can be a witness that is not, and no one would promote.
func TestAJudgedGroupNeedsADeciderAmongItsBackups(t *testing.T) {
	with := func(c string) *Manifest {
		y := strings.Replace(fleet, "  prometheus: {", "  daedalus: {tailnet: 100.64.0.4, role: worker, public: 203.0.113.4}\n  prometheus: {", 1)
		y = strings.Replace(y, "failover_groups:\n", "failover_groups:\n  c: {home: daedalus, marker: docker/failover/PROMOTED-C, "+c+"}\n", 1)
		return parse(t, y+"dns: {targets: [{name: edge3.example.org, group: c}]}\n")
	}
	const check = `, check: {url: "https://git.example.org/"}`
	const where = "failover_groups.c.decider"
	for name, c := range map[string]struct{ group, fails, note string }{
		"the witness is no backup":      {"backups: [prometheus]" + check, "heracles, the witness, would judge", ""},
		"the backup is named":           {"backups: [prometheus], decider: prometheus" + check, "", ""},
		"the witness is second":         {"backups: [prometheus, heracles]" + check, "", "before the first backup prometheus"},
		"second, and the first named":   {"backups: [prometheus, heracles], decider: prometheus" + check, "", ""},
		"second, and named itself":      {"backups: [prometheus, heracles], decider: heracles" + check, "", ""},
		"the witness is first":          {"backups: [heracles, prometheus]" + check, "", ""},
		"nobody judges a group with no": {"backups: [prometheus]", "", ""},
		"a drill group":                 {"drill: true, backups: [prometheus]" + check, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := with(c.group)
			err := m.Validate()
			got := ""
			if err != nil {
				got = err.Error()
			}
			if (c.fails == "" && strings.Contains(got, where)) || !strings.Contains(got, c.fails) {
				t.Errorf("Validate: %v, want %q", err, c.fails)
			}
			if c.fails != "" {
				return
			}
			if n := failoverNote(m, where); (n == "") != (c.note == "") || !strings.Contains(n, c.note) {
				t.Errorf("Lint: %q, want %q", n, c.note)
			}
		})
	}
}

// Every case in which a promotion would start a service without a current copy of its data is a note, with a way to say that it is meant.
func TestAGroupServiceWithDataAndNoCopyIsANote(t *testing.T) {
	const data = ", data: [{path: docker/memos/memos.db, kind: sqlite}]"
	const on = ", replica: {mode: on, install: true, schedule: every 5m"
	const field = "services.memos.replica"
	for name, c := range map[string]struct{ extra, where, note string }{
		"no data":              {"", field, ""},
		"data that is not any": {", data: [{kind: none}]", field, ""},
		"copied":               {data + on + "}", field, ""},
		"no replica":           {data, field, "start it on heracles without a copy of its data: it has no replica block"},
		"off":                  {data + ", replica: {mode: off, schedule: every 5m}", field, "installs nothing"},
		"not installed":        {data + ", replica: {mode: on, schedule: every 5m}", field, "installs nothing"},
		"copied elsewhere":     {data + on + ", to: [prometheus]}", field, "replica.to does not name heracles"},
		"from another host":    {data + on + ", from: prometheus, to: [heracles]}", field + ".from", "prometheus is not the home of group a, atlas"},
		"meant":                {data + ", standby_copy: none", field, ""},
	} {
		t.Run(name, func(t *testing.T) {
			y := strings.Replace(fleet, "memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}",
				"memos: {compose: docker/memos, home: atlas, fallbacks: [heracles, prometheus], failover: a"+c.extra+"}", 1)
			m := parse(t, y)
			if err := m.Validate(); err != nil {
				t.Fatal(err)
			}
			if n := failoverNote(m, c.where); (n == "") != (c.note == "") || !strings.Contains(n, c.note) {
				t.Errorf("Lint: %q, want %q", n, c.note)
			}
		})
	}
	for extra, want := range map[string]string{
		", standby_copy: maybe":             `must be "none" or left out`,
		data + on + "}, standby_copy: none": "keep one of them",
		data + on + "}, standby_copy: \"\"": "",
	} {
		err := parse(t, strings.Replace(fleet, "fallbacks: [heracles], failover: a}\n  hub", "fallbacks: [heracles], failover: a"+extra+"}\n  hub", 1)).Validate()
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", extra, err, want)
		}
	}
}
