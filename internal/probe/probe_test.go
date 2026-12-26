// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const man = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker, promoted_marker: docker/failover/PROMOTED-REV}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
services:
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}}
  runner: {compose: docker/act-runner, home: heracles, paused_when_promoted: true}
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles]}
  quiet: {compose: docker/quiet, home: atlas, watch: ignore}
`

func testMan(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(man))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

func ctr(name, restart, state string, mods ...func(*catalog.Container)) catalog.Container {
	c := catalog.Container{Name: name, Restart: restart, State: state, Networks: []string{"caddy_net"}}
	for _, m := range mods {
		m(&c)
	}
	return c
}

func svc(id, role string, declared bool, cs ...catalog.Container) catalog.Service {
	return catalog.Service{ID: id, Role: role, Declared: declared, Compose: true, Containers: cs}
}

func TestProblems(t *testing.T) {
	m := testMan(t)
	exited := func(c *catalog.Container) { c.ExitCode = 137 }
	unhealthy := func(c *catalog.Container) { c.Health = "unhealthy" }
	noNet := func(c *catalog.Container) { c.Networks = nil; c.NetworkMode = "none" }
	sharedNet := func(c *catalog.Container) { c.Networks = nil; c.NetworkMode = "container:other" }
	hostNet := func(c *catalog.Container) { c.Networks = []string{"host"}; c.NetworkMode = "host" }
	watch := func(c *catalog.Container) { c.Heartbeat = "watch" }
	ignore := func(c *catalog.Container) { c.Heartbeat = "ignore" }

	tests := []struct {
		name     string
		self     string
		promoted bool
		svcs     []catalog.Service
		units    []catalog.Unit
		want     []string
	}{
		{"all well is empty", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "running"))}, nil, nil},
		{"exited with its code", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "unless-stopped", "exited", exited))}, nil, []string{"container gitea exited (code 137)"}},
		{"a state that is neither", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "restarting"))}, nil, []string{"container gitea restarting"}},
		{"unhealthy", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "running", unhealthy))}, nil, []string{"container gitea unhealthy"}},
		{"no network", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "running", noNet))}, nil, []string{"container gitea no network"}},
		{"sharing another container's network is fine", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "running", sharedNet))}, nil, nil},
		{"host networking is fine", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "running", hostNet))}, nil, nil},
		{"restart policy no is never reported", "atlas", false, []catalog.Service{svc("job", "", false, ctr("job", "no", "exited", exited))}, nil, nil},
		{"the watch label overrides the policy", "atlas", false, []catalog.Service{svc("job", "", false, ctr("job", "no", "exited", exited, watch))}, nil, []string{"container job exited (code 137)"}},
		{"the ignore label wins", "atlas", false, []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "exited", ignore))}, nil, nil},
		{"watch: ignore in the manifest", "atlas", false, []catalog.Service{svc("quiet", "owner", true, ctr("quiet", "always", "exited"))}, nil, nil},
		{"a standby service is expected stopped", "heracles", false, []catalog.Service{svc("gitea", "standby", true, ctr("gitea", "always", "exited"))}, nil, nil},
		{"and reported once the host is promoted", "heracles", true, []catalog.Service{svc("gitea", "standby", true, ctr("gitea", "always", "exited"))}, nil, []string{"container gitea exited (code 0)"}},
		{"a single standby container among live ones", "atlas", false, []catalog.Service{svc("hub", "live", true, ctr("hub-support", "unless-stopped", "exited"), ctr("hub-status", "unless-stopped", "running"))}, nil, nil},
		{"that container on another host is reported", "heracles", false, []catalog.Service{svc("hub", "live", true, ctr("hub-support", "unless-stopped", "exited"))}, nil, []string{"container hub-support exited (code 0)"}},
		{"paused when promoted", "heracles", true, []catalog.Service{svc("runner", "owner", true, ctr("act-runner", "unless-stopped", "exited"))}, nil, nil},
		{"but reported when not promoted", "heracles", false, []catalog.Service{svc("runner", "owner", true, ctr("act-runner", "unless-stopped", "exited"))}, nil, []string{"container act-runner exited (code 0)"}},
		{"units that are not active", "atlas", false, nil, []catalog.Unit{{Name: "act_runner", State: "failed"}, {Name: "ok", State: "active"}}, []string{"unit act_runner failed"}},
		{"lines are sorted", "atlas", false, []catalog.Service{svc("b", "", false, ctr("zz", "always", "exited")), svc("a", "", false, ctr("aa", "always", "exited"))}, nil,
			[]string{"container aa exited (code 0)", "container zz exited (code 0)"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Problems(&catalog.Snapshot{Services: tc.svcs, Units: tc.units}, Rules{Self: tc.self, Manifest: m, Promoted: tc.promoted})
			if !reflect.DeepEqual(got, tc.want) && !(len(got) == 0 && len(tc.want) == 0) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// groupMan has group a (promoted marker is the host's) and a drill group d with a marker of its own, both homed on atlas with heracles as the first backup.
const groupMan = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  d: {home: atlas, backups: [heracles], drill: true, marker: docker/standby/PROMOTED-DRILL}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
  runner: {compose: docker/act-runner, home: heracles, paused_when_promoted: true}
`

// A promotion of one group must not report the stopped standby copies of other groups, or of a drill group, on the same host (the 2026-10-23 drill: "Container drill
// on Heracles is down" from group A's promoted marker).
func TestProblemsJudgeStandbyCopiesByTheirOwnGroup(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(groupMan))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	mark := func(rel string) {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snap := &catalog.Snapshot{Services: []catalog.Service{
		svc("gitea", "standby", true, ctr("gitea", "always", "exited")),
		svc("drill", "standby", true, ctr("drill", "always", "exited")),
		svc("runner", "owner", true, ctr("act-runner", "unless-stopped", "exited")),
	}}
	rules := func(self string, promoted bool) Rules {
		return Rules{Self: self, Manifest: m, Promoted: promoted, GroupPromoted: GroupPromotedFunc(m, self, home)}
	}

	// nothing promoted: every standby copy is expected stopped, the runner is not
	if got := Problems(snap, rules("heracles", false)); !reflect.DeepEqual(got, []string{"container act-runner exited (code 0)"}) {
		t.Fatalf("nothing promoted: %q", got)
	}

	// group a promoted: its copy is reported, the drill group's is not, and the runner is paused
	mark("docker/standby/PROMOTED")
	if got := Problems(snap, rules("heracles", true)); !reflect.DeepEqual(got, []string{"container gitea exited (code 0)"}) {
		t.Fatalf("group a promoted: want only gitea, got %q", got)
	}
	// the old host-wide rule, for comparison, reported the drill group's copy too
	if got := Problems(snap, Rules{Self: "heracles", Manifest: m, Promoted: true}); len(got) != 2 {
		t.Fatalf("without GroupPromoted a promoted host reports every standby copy: %q", got)
	}

	// the drill group promoted (its own marker): its copy is reported, group a's is not
	os.Remove(filepath.Join(home, "docker/standby/PROMOTED"))
	mark("docker/standby/PROMOTED-DRILL")
	if got := Problems(snap, rules("heracles", false)); !reflect.DeepEqual(got, []string{"container act-runner exited (code 0)", "container drill exited (code 0)"}) {
		t.Fatalf("drill group promoted: want the drill copy (and the runner, which follows the host's own marker), got %q", got)
	}

	// a group is only promoted on one of its backups
	if GroupPromotedFunc(m, "atlas", home)("a") || GroupPromotedFunc(m, "heracles", home)("nope") {
		t.Fatal("promoted only on the group's backups, and only for a group that exists")
	}
	// ...any of them (docs/rollout/second-backup.md): a later backup with the group's marker serves it
	two := *m
	two.FailoverGroups = map[string]manifest.FailoverGroup{"c": {Home: "prometheus", Backups: []string{"heracles", "atlas"}, Marker: "docker/failover/PROMOTED-C"}}
	if GroupPromotedFunc(&two, "atlas", home)("c") {
		t.Fatal("no marker yet")
	}
	mark("docker/failover/PROMOTED-C")
	if !GroupPromotedFunc(&two, "atlas", home)("c") {
		t.Error("atlas, group c's second backup, has its marker: promoted there")
	}
}

func TestReadVitals(t *testing.T) {
	d := t.TempDir()
	put := func(rel, content string) {
		p := filepath.Join(d, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("proc/meminfo", "MemTotal:       12288000 kB\nMemAvailable:    4608000 kB\nSwapTotal:       4096000 kB\nSwapFree:        3686400 kB\n")
	put("proc/pressure/memory", "some avg10=0.50 avg60=0.12 avg300=0.04 total=123\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	put("proc/loadavg", "0.13 0.08 0.07 1/200 1234\n")
	put("sys/class/hwmon/hwmon0/name", "nvme\n")
	put("sys/class/hwmon/hwmon0/temp1_input", "30000\n")
	put("sys/class/hwmon/hwmon1/name", "coretemp\n")
	put("sys/class/hwmon/hwmon1/temp1_input", "41500\n")
	v := ReadVitals(filepath.Join(d, "proc"), filepath.Join(d, "sys"), "/")
	lines := v.Lines()
	want := []string{"mem_avail_pct 37", "swap_used_pct 10", "psi_some 0.12", "psi_full 0.00", "temp 41"}
	if !reflect.DeepEqual(lines[:5], want) {
		t.Errorf("first lines:\n got %q\nwant %q", lines[:5], want)
	}
	if !strings.HasPrefix(lines[5], "load 0.13 ") || !strings.HasPrefix(lines[6], "disk_used_pct ") || !strings.HasPrefix(lines[7], "root_ro ") || len(lines) != 8 {
		t.Errorf("load and disk lines: %q", lines[5:])
	}
}

func TestVitalsLeaveOutWhatIsMissing(t *testing.T) {
	v := ReadVitals(t.TempDir(), t.TempDir(), "/")
	for _, l := range v.Lines() {
		if strings.HasPrefix(l, "mem_") || strings.HasPrefix(l, "swap_") || strings.HasPrefix(l, "psi_") || strings.HasPrefix(l, "temp") || strings.HasPrefix(l, "load") {
			t.Errorf("%q should not be reported without its source file", l)
		}
	}
}

func TestCeilPercentMatchesDf(t *testing.T) {
	for _, tc := range []struct {
		used, avail uint64
		want        int
		ok          bool
	}{{0, 0, 0, false}, {1, 99, 1, true}, {1, 100, 1, true}, {50, 50, 50, true}, {333, 667, 34, true}, {100, 0, 100, true}, {63, 937, 7, true}} {
		got, ok := ceilPercent(tc.used, tc.avail)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ceilPercent(%d, %d) = %d, %v; want %d, %v", tc.used, tc.avail, got, ok, tc.want, tc.ok)
		}
	}
}

func TestOnline(t *testing.T) {
	var asked []string
	dialer := func(okHost string) DialFunc {
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			asked = append(asked, addr)
			if strings.HasPrefix(addr, okHost) {
				c1, c2 := net.Pipe()
				go c2.Close()
				return c1, nil
			}
			return nil, errors.New("unreachable")
		}
	}
	if !Online(context.Background(), dialer("cloudflare.com")) || !reflect.DeepEqual(asked, []string{"google.com:443", "cloudflare.com:443"}) {
		t.Errorf("the second name must be tried when the first fails: asked %v", asked)
	}
	if Online(context.Background(), dialer("nowhere")) {
		t.Error("offline when neither name connects")
	}
}

type fakeSource struct {
	view        *catalog.View
	attempt, ok time.Time
	err         error
}

func (f *fakeSource) Latest() *catalog.View                     { return f.view }
func (f *fakeSource) ScanStatus() (time.Time, time.Time, error) { return f.attempt, f.ok, f.err }

func serve(t *testing.T, s *Server, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func TestPages(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	home := t.TempDir()
	m := testMan(t)
	view := &catalog.View{Snapshot: &catalog.Snapshot{
		Services: []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "exited"))},
		Units:    []catalog.Unit{{Name: "act_runner", State: "failed"}},
	}}
	src := &fakeSource{view: view, attempt: now.Add(-10 * time.Second), ok: now.Add(-10 * time.Second)}
	online := true
	s := &Server{Source: src, Manifest: m, Self: "atlas", Home: home, Proc: t.TempDir(), Sys: t.TempDir(), Root: "/",
		Online: func() bool { return online }, Now: func() time.Time { return now }}

	if code, body := serve(t, s, "/"); code != 200 || body != "ok\n" {
		t.Errorf("/ = %d %q", code, body)
	}
	online = false
	if _, body := serve(t, s, "/"); body != "unhealthy\n" {
		t.Errorf("/ offline = %q", body)
	}
	if _, body := serve(t, s, "/problems"); body != "container gitea exited (code 0)\nunit act_runner failed\n" {
		t.Errorf("/problems = %q", body)
	}
	if _, body := serve(t, s, "/vitals"); !strings.HasPrefix(body, "beat "+strconv.FormatInt(now.Add(-10*time.Second).Unix(), 10)+"\n") {
		t.Errorf("/vitals must begin with the loop's clock: %q", body)
	}
	if code, body := serve(t, s, "/health"); code != 200 || body != "" {
		t.Errorf("/health = %d %q (gitea is not running)", code, body)
	}
	if code, body := serve(t, s, "/checks"); code != 200 || body != "" {
		t.Errorf("/checks = %d %q (empty until M1b)", code, body)
	}
	if code, body := serve(t, s, "/notices"); code != 200 || body != "" {
		t.Errorf("/notices = %d %q (no source: empty)", code, body)
	}
	s.Notices = func(context.Context) []string {
		return []string{"task restic-copy pending: due 2026-11-29 03:00 UTC, stale after 2026-12-01 03:00 UTC"}
	}
	if _, body := serve(t, s, "/notices"); body != "task restic-copy pending: due 2026-11-29 03:00 UTC, stale after 2026-12-01 03:00 UTC\n" {
		t.Errorf("/notices = %q", body)
	}
	s.Notices = nil

	// Promoted: the marker file turns the standby rules on.
	os.MkdirAll(filepath.Join(home, "docker", "failover"), 0o755)
	os.WriteFile(filepath.Join(home, "docker", "failover", "PROMOTED-REV"), nil, 0o644)
	if !s.promoted() {
		t.Error("the marker exists, so the host is promoted")
	}

	// Docker stopped answering: say so, and keep the units from the last good scan.
	src.err = errors.New("docker: connection refused")
	src.attempt = now.Add(-2 * time.Second)
	if _, body := serve(t, s, "/problems"); body != "docker daemon not answering\nunit act_runner failed\n" {
		t.Errorf("/problems with docker down = %q", body)
	}

	// No successful scan for five minutes: stale, and no vitals (but the clock line stays, which is how a frozen host is seen).
	src.ok = now.Add(-6 * time.Minute)
	src.err = nil
	if _, body := serve(t, s, "/problems"); !strings.HasPrefix(body, "report heartbeat stale") {
		t.Errorf("/problems stale = %q", body)
	}
	if _, body := serve(t, s, "/vitals"); strings.Count(body, "\n") != 1 || !strings.HasPrefix(body, "beat ") {
		t.Errorf("/vitals stale = %q", body)
	}
	if _, body := serve(t, s, "/health"); body != "" {
		t.Errorf("/health stale = %q, want nothing", body)
	}
	// Never scanned at all.
	src.ok, src.attempt = time.Time{}, time.Time{}
	if _, body := serve(t, s, "/problems"); !strings.HasPrefix(body, "report heartbeat stale") {
		t.Errorf("/problems before the first scan = %q", body)
	}
}

func TestExtraProblemLinesAreShownInEveryState(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	view := &catalog.View{Snapshot: &catalog.Snapshot{
		Services: []catalog.Service{svc("gitea", "owner", true, ctr("gitea", "always", "exited"))},
		Units:    []catalog.Unit{{Name: "act_runner", State: "failed"}},
	}}
	src := &fakeSource{view: view, attempt: now.Add(-5 * time.Second), ok: now.Add(-5 * time.Second)}
	extra := []string{"task disk-guard low: 5.2 GB free on /var/lib/docker (under 6.0 GB), stopped: runner"}
	s := &Server{Source: src, Manifest: testMan(t), Self: "atlas", Home: t.TempDir(), Proc: t.TempDir(), Sys: t.TempDir(), Root: "/",
		Online: func() bool { return true }, Now: func() time.Time { return now },
		Extra: func(context.Context) []string { return extra }}

	want := "container gitea exited (code 0)\ntask disk-guard low: 5.2 GB free on /var/lib/docker (under 6.0 GB), stopped: runner\nunit act_runner failed\n"
	if _, body := serve(t, s, "/problems"); body != want {
		t.Errorf("a normal scan, sorted with the task line: %q", body)
	}
	src.err = errors.New("docker: connection refused")
	if _, body := serve(t, s, "/problems"); !strings.Contains(body, "docker daemon not answering\n") || !strings.Contains(body, "task disk-guard low") {
		t.Errorf("Docker down: %q", body)
	}
	src.err, src.ok = nil, now.Add(-6*time.Minute)
	if _, body := serve(t, s, "/problems"); !strings.HasPrefix(body, "report heartbeat stale") || !strings.Contains(body, "task disk-guard low") {
		t.Errorf("a stale scan still reports the full disk: %q", body)
	}
	extra = nil
	src.ok = now.Add(-5 * time.Second)
	if _, body := serve(t, s, "/problems"); body != "container gitea exited (code 0)\nunit act_runner failed\n" {
		t.Errorf("no extra lines: %q", body)
	}
	s.Extra = nil
	if _, body := serve(t, s, "/problems"); body != "container gitea exited (code 0)\nunit act_runner failed\n" {
		t.Errorf("no hook at all: %q", body)
	}
}

// A group served by another host leaves its home's copies stopped on purpose (a promotion stops them, so does the fence and a planned move): /problems
// does not tell the home off for them. A group that moves only some containers (receive.containers) is excused for those alone.
func TestProblemsExpectAPromotedGroupsHomeToBeStopped(t *testing.T) {
	const man = `
version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: docker/standby/PROMOTED}
failover_groups:
  a: {home: atlas, backups: [heracles]}
  b: {home: heracles, backups: [atlas], marker: docker/failover/PROMOTED-B, receive: {containers: {hub: [hub-support]}}}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  vault: {compose: docker/vw, home: atlas, fallbacks: [heracles], failover: a}
  hub: {compose: docker/hub, live: [atlas, heracles], standby_containers: {atlas: [hub-support]}, failover: b}
  wakapi: {compose: docker/wakapi, home: atlas, failover: none}
`
	m, err := manifest.Parse(strings.NewReader(man))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	rules := func(self string) Rules {
		return Rules{Self: self, Manifest: m, GroupAway: GroupAwayFunc(m, self, func() map[string]string { return owners })}
	}
	atlas := &catalog.Snapshot{Services: []catalog.Service{
		svc("gitea", "owner", true, ctr("gitea", "unless-stopped", "exited")),
		svc("vault", "owner", true, ctr("vaultwarden", "unless-stopped", "exited")),
		svc("wakapi", "owner", true, ctr("wakapi", "unless-stopped", "exited")),
	}}
	all := []string{"container gitea exited (code 0)", "container vaultwarden exited (code 0)", "container wakapi exited (code 0)"}
	if got := Problems(atlas, rules("atlas")); !reflect.DeepEqual(got, all) {
		t.Fatalf("nothing recorded: every stopped container is a problem: %q", got)
	}
	owners["a"] = "atlas"
	if got := Problems(atlas, rules("atlas")); !reflect.DeepEqual(got, all) {
		t.Errorf("served by its home: %q", got)
	}
	owners["a"] = "heracles" // group a is served by heracles: atlas's copies of it are stopped on purpose, a service in no group is not excused
	if got := Problems(atlas, rules("atlas")); !reflect.DeepEqual(got, []string{"container wakapi exited (code 0)"}) {
		t.Errorf("group a away: %q", got)
	}
	if got := Problems(atlas, rules("heracles")); !reflect.DeepEqual(got, all) {
		t.Errorf("only the home is excused, not another host: %q", got)
	}

	// group b (home heracles) served by atlas: only hub-support, the container that moves, is excused: hub-status stopped is still a problem
	heracles := &catalog.Snapshot{Services: []catalog.Service{
		svc("hub", "live", true, ctr("hub-support", "unless-stopped", "exited"), ctr("hub-status", "unless-stopped", "exited")),
	}}
	if got := Problems(heracles, rules("heracles")); len(got) != 2 {
		t.Fatalf("group b at home: %q", got)
	}
	owners["b"] = "atlas"
	if got := Problems(heracles, rules("heracles")); !reflect.DeepEqual(got, []string{"container hub-status exited (code 0)"}) {
		t.Errorf("group b away: want hub-status only, got %q", got)
	}
	if GroupAwayFunc(m, "atlas", nil)("a") || GroupAwayFunc(m, "atlas", func() map[string]string { return owners })("nope") {
		t.Error("no owners, or no such group, is not away")
	}
}

func TestHealth(t *testing.T) {
	up := func(name, health string) catalog.Container {
		return catalog.Container{Name: name, State: "running", Health: health}
	}
	snap := &catalog.Snapshot{Services: []catalog.Service{
		{ID: "vaultwarden", Declared: true, Hostnames: []string{"vault.rootiest.dev"}, Containers: []catalog.Container{up("vaultwarden", "unhealthy")}},
		{ID: "ntfy", Declared: true, Hostnames: []string{"ntfy.rootiest.dev", "molly.rootiest.dev"},
			Containers: []catalog.Container{up("ntfy", "healthy"), up("mollysocket", "starting")}},
		{ID: "portainer-agent", Declared: true, Containers: []catalog.Container{up("portainer_agent", "")}},
		{ID: "gitea", Declared: true, Hostnames: []string{"git.rootiest.dev"}, Containers: []catalog.Container{{Name: "gitea", State: "exited"}}},
		{ID: "stray", Containers: []catalog.Container{up("stray", "healthy")}},
		{ID: "runner", Declared: true, Containers: []catalog.Container{{Name: "job", State: "running", Ephemeral: true}}},
	}}
	want := []string{
		"ntfy mollysocket starting ntfy.rootiest.dev,molly.rootiest.dev",
		"ntfy ntfy healthy ntfy.rootiest.dev,molly.rootiest.dev",
		"portainer-agent portainer_agent none -",
		"vaultwarden vaultwarden unhealthy vault.rootiest.dev",
	}
	if got := Health(snap); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Health =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestVitalsReadARaspberryPisSoC(t *testing.T) {
	d := t.TempDir()
	for p, content := range map[string]string{"sys/class/hwmon/hwmon0/name": "cpu_thermal\n", "sys/class/hwmon/hwmon0/temp1_input": "31641\n",
		"sys/class/hwmon/hwmon1/name": "rpi_volt\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(d, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, p), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v := ReadVitals(filepath.Join(d, "proc"), filepath.Join(d, "sys"), "/")
	if v.Temp == nil || *v.Temp != 31 {
		t.Errorf("temp = %v, want 31", v.Temp)
	}
}
