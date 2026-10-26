// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const shadowManifest = `
version: 1
hosts:
  atlas: {nickname: Atlas, tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: m-rev}
  heracles: {nickname: Heracles, tailnet: 100.64.0.2, public: 192.0.2.2, role: witness, promoted_marker: m}
cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}
failover_groups:
  a: {home: atlas, backups: [heracles], check: {url: https://git.example.dev/, pool: f15a7c0dc359306842f7b06d06e9638c}}
  b: {home: heracles, backups: [atlas]}
services:
  gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}
  memos: {compose: docker/memos, home: atlas, fallbacks: [heracles], failover: a}
`

func TestWhichGroupsAHostShadows(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(shadowManifest))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := shadowGroups(m, "heracles"); len(got) != 1 || got[0] != "a" {
		t.Errorf("heracles decides a, which has a check: %v", got)
	}
	if got := shadowGroups(m, "atlas"); len(got) != 0 {
		t.Errorf("atlas decides b, which has none: %v", got)
	}
	if c := policyConfig(m, "a", "heracles"); c.Home != "Atlas" || c.Backup != "Heracles" || c.What != "gitea, memos" {
		t.Errorf("names: %+v", c)
	}
	if c := policyConfig(m, "a", "prometheus"); c.Backup != "Heracles" {
		t.Errorf("a host that is no backup of the group names the first: %+v", c)
	}
	home := t.TempDir()
	tok := tokenFile(m, home)
	if _, err := tok(); err == nil {
		t.Error("no token file yet")
	}
	os.MkdirAll(filepath.Join(home, ".config/hermes"), 0o700)
	os.WriteFile(filepath.Join(home, manifest.DefaultCloudflareToken), []byte("secret\n"), 0o600)
	if v, err := tok(); err != nil || v != "secret" {
		t.Errorf("token read afresh and trimmed: %q %v", v, err)
	}
}

func TestFailoverStatusAndEvents(t *testing.T) {
	sp := filepath.Join(t.TempDir(), "state.db")
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	st, _ := json.Marshal(failover.State{DownSince: at, Promote: &failover.Request{ID: "ab12cd34", At: at.Add(3 * time.Minute)}})
	db.SaveShadow(ctx, "a", st, at.Add(5*time.Minute))
	db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "a", At: at, Kind: "checks", Detail: "http=down tailscale=down pool=unhealthy"})
	db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "a", At: at.Add(3 * time.Minute), Kind: "ask", Detail: "would ask: promote (request ab12cd34, 3 min)"})
	db.Close()
	var out, errb bytes.Buffer
	if code := run([]string{"failover", "status", "--state", sp}, &out, &errb); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	for _, want := range []string{"home down since", "ab12cd34 since", "http=down tailscale=down pool=unhealthy", "at home"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if code := run([]string{"failover", "events", "--state", sp, "-g", "a"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "would ask: promote") {
		t.Errorf("events: %d %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"failover", "status", "--json", "--state", sp}, &out, &errb); code != 0 || !strings.Contains(out.String(), `"group": "a"`) {
		t.Errorf("json: %d %s", code, out.String())
	}
}

func TestFailoverReport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir) // no manifest to find
	sp, lp := filepath.Join(dir, "state.db"), filepath.Join(dir, "rev.log")
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	ev := func(m int, kind, detail string) {
		db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "a", At: t0.Add(time.Duration(m)*time.Minute + 14*time.Second), Kind: kind, Detail: detail})
	}
	ev(0, "checks", "http=up tailscale=up pool=healthy")
	ev(10, "log", "Atlas down by all 3 checks; asking after 3 min")
	ev(13, "log", "asked the owner (promote request 1a2b3c4d); automatic in 30 min without an answer")
	ev(14, "log", "Atlas recovered before promotion (http=up tailscale=up cloudflare=up)")
	db.Close()
	line := func(m int, msg string) string {
		return t0.Add(time.Duration(m)*time.Minute+time.Second).Format(time.RFC3339) + " " + msg + "\n"
	}
	old := t0.Add(-48*time.Hour).Format(time.RFC3339) + " Atlas down by all 3 checks; asking after 3 min\n" // before the shadow began: not compared
	log := old + line(10, "Atlas down by all 3 checks; asking after 3 min") + line(13, "asked the owner (promote request 92e9db12); automatic in 30 min without an answer") +
		line(14, "Atlas recovered before promotion (http=up tailscale=up cloudflare=up)")
	os.WriteFile(lp, []byte(log), 0o644)
	var out, errb bytes.Buffer
	if code := run([]string{"failover", "report", "--state", sp, "--bash-log", lp}, &out, &errb); code != 0 || !strings.Contains(out.String(), "group a: agree") ||
		!strings.Contains(out.String(), "3 decisions matched, 0 only in the bash log, 0 only in the shadow") {
		t.Errorf("agree: %d %s %s", code, out.String(), errb.String())
	}
	os.WriteFile(lp, []byte(log+line(30, "Atlas down by all 3 checks; asking after 3 min")), 0o644)
	out.Reset()
	if code := run([]string{"failover", "report", "--state", sp, "--bash-log", lp}, &out, &errb); code != 1 || !strings.Contains(out.String(), "DISAGREE") ||
		!strings.Contains(out.String(), "bash only") {
		t.Errorf("disagree: %d %s", code, out.String())
	}
}

func TestProbesAskTheOtherHostsAsWitnesses(t *testing.T) {
	y := strings.Replace(shadowManifest, "cloudflare:", "  hestia: {tailnet: 100.64.0.9, role: standalone}\n  prometheus: {tailnet: 100.64.0.3, role: worker}\ncloudflare:", 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	p := probesFor(m, "a", "heracles", t.TempDir())
	if strings.Join(p.Witnesses, ",") != "hestia,prometheus" {
		t.Errorf("every host but the home and the decider: %v", p.Witnesses)
	}
	answer := `{"host": "hestia", "target": "atlas", "reachable": true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/reach" || r.URL.Query().Get("target") != "atlas" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	old := peerBase
	peerBase = func(manifest.Host) string { return srv.URL }
	defer func() { peerBase = old }()
	if yes, err := p.AskWitness(context.Background(), "hestia"); err != nil || !yes {
		t.Errorf("hestia reaches atlas: %v %v", yes, err)
	}
	for _, bad := range []string{`{"host": "iolaus", "target": "atlas", "reachable": true}`, `{"host": "hestia", "target": "heracles", "reachable": true}`, `nope`} {
		answer = bad
		if _, err := p.AskWitness(context.Background(), "hestia"); err == nil {
			t.Errorf("%s: an answer for another host or target, or none, is no opinion", bad)
		}
	}
}

func TestFailoverInstallRoot(t *testing.T) {
	home := t.TempDir()
	w := func(rel, s string) {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(s), 0o644)
	}
	rd := func(rel string) string { b, _ := os.ReadFile(filepath.Join(home, rel)); return string(b) }
	w("docker/t/t.db", "old")
	w("s/t.db", "new")
	spec, _ := json.Marshal(map[string]any{"group": "a", "entries": []map[string]any{{"path": "docker/t/t.db", "staged": "s/t.db", "aside": "o/t.db", "rejected": "r/t.db", "ref": "o/t.db"}}})
	os.WriteFile(filepath.Join(home, "spec.json"), spec, 0o600)
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runFailover(append([]string{"install-root"}, args...), &out, &errb)
		return code, errb.String()
	}
	if code, _ := run("--home", home); code != 2 {
		t.Errorf("no spec: %d", code)
	}
	if code, _ := run("--home", home, "--spec", "x", "--restore", "--clear"); code != 2 {
		t.Errorf("restore and clear: %d", code)
	}
	if code, msg := run("--home", home, "--spec", filepath.Join(home, "none.json")); code != 1 || msg == "" {
		t.Errorf("an unreadable spec: %d %s", code, msg)
	}
	if code, msg := run("--home", home, "--spec", filepath.Join(home, "spec.json")); code != 0 || rd("docker/t/t.db") != "new" || rd("o/t.db") != "old" {
		t.Fatalf("install: %d %s", code, msg)
	}
	if code, msg := run("--home", home, "--spec", filepath.Join(home, "spec.json"), "--restore"); code != 0 || rd("docker/t/t.db") != "old" || rd("r/t.db") != "new" {
		t.Fatalf("restore: %d %s", code, msg)
	}
	if code, msg := run("--home", home, "--spec", filepath.Join(home, "spec.json"), "--clear"); code != 0 || rd("r/t.db") != "" {
		t.Fatalf("clear: %d %s", code, msg)
	}
	if code, msg := run("--home", home, "--spec", filepath.Join(home, "spec.json")); code != 1 || !strings.Contains(msg, "nothing is staged") {
		t.Errorf("nothing staged: %d %s", code, msg)
	}
}

func TestFailoverPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	y := strings.Replace(receiveManifest, "a: {home: atlas, backups: [heracles], receive: {}}",
		"a: {home: atlas, backups: [heracles], receive: {}, check: {url: \"https://git.example.dev/\", pool: f15a7c0dc359306842f7b06d06e9638c}, failback: {verify: [{url: \"https://git.example.dev/\"}]}}", 1)
	y = strings.Replace(y, "atlas: {tailnet: 100.64.0.1, role: worker}", "atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: m2}", 1)
	y += "cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}\n"
	os.WriteFile(path, []byte(y), 0o600)
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := runFailover(append([]string{"plan", "--manifest", path}, args...), &out, &errb)
		return code, out.String(), errb.String()
	}
	code, out, msg := run("a", "promote")
	if code != 0 || !strings.Contains(out, "group a promote, on heracles") || !strings.Contains(out, "pin the atlas pool") || !strings.Contains(out, "<- the point of no return") {
		t.Errorf("promote: %d %s %s", code, out, msg)
	}
	if code, out, _ := run("a", "failback"); code != 0 || !strings.Contains(out, "ask atlas to receive group a's data") {
		t.Errorf("failback: %d %s", code, out)
	}
	if code, out, _ := run("a", "receive"); code != 0 || !strings.Contains(out, "on atlas") || !strings.Contains(out, "install group a's staged data") {
		t.Errorf("receive: %d %s", code, out)
	}
	if code, _, msg := run("--host", "hestia", "a", "promote"); code != 1 || !strings.Contains(msg, "not a backup of group a") {
		t.Errorf("another host: %d %s", code, msg)
	}
	if code, _, msg := run("--host", "heracles", "a", "receive"); code != 1 || !strings.Contains(msg, "not group a's home") {
		t.Errorf("a receive elsewhere: %d %s", code, msg)
	}
	if code, _, _ := run("a", "explode"); code != 2 {
		t.Errorf("an unknown kind: %d", code)
	}
	if code, _, _ := run("a"); code != 2 {
		t.Errorf("no kind: %d", code)
	}
	if code, _, msg := run("z", "promote"); code != 1 || !strings.Contains(msg, "no failover group") {
		t.Errorf("no group: %d %s", code, msg)
	}
}

func TestShadowPlan(t *testing.T) {
	y := strings.Replace(receiveManifest, "a: {home: atlas, backups: [heracles], receive: {}}",
		"a: {home: atlas, backups: [heracles], receive: {}, check: {url: \"https://git.example.dev/\", pool: f15a7c0dc359306842f7b06d06e9638c}, failback: {verify: [{url: \"https://git.example.dev/\"}]}}", 1)
	y = strings.Replace(y, "atlas: {tailnet: 100.64.0.1, role: worker}", "atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: m2}", 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	d, err := shadowPlan(m, "a", "heracles", "/home/r")(failover.KindPromote)
	if err != nil || !strings.HasPrefix(d, "the promote plan, 3 steps: pin the atlas pool; set the promoted marker m; start docker/gitea; the point of no return is step 3") {
		t.Errorf("promote: %q %v", d, err)
	}
	if d, err := shadowPlan(m, "a", "heracles", "/home/r")(failover.KindFailback); err != nil || !strings.Contains(d, "ask atlas to receive group a's data") {
		t.Errorf("failback: %q %v", d, err)
	}
	if _, err := shadowPlan(m, "a", "hestia", "/home/r")(failover.KindPromote); err == nil || !strings.Contains(err.Error(), "not built") {
		t.Errorf("a decider that is not the first backup: %v", err)
	}
	if _, err := shadowPlan(m, "a", "heracles", "/home/r")(failover.Kind("explode")); err == nil {
		t.Error("an unknown kind")
	}
	if _, err := shadowPlan(m, "b", "atlas", "/home/r")(failover.KindPromote); err == nil {
		t.Error("group b has no check: its plan cannot be built")
	}
}

func TestTheShadowChecksRoomAtAPromotion(t *testing.T) {
	y := strings.Replace(receiveManifest, "a: {home: atlas, backups: [heracles], receive: {}}",
		"a: {home: atlas, backups: [heracles], receive: {}, check: {url: \"https://git.example.dev/\", pool: f15a7c0dc359306842f7b06d06e9638c}, failback: {verify: [{url: \"https://git.example.dev/\"}]}}", 1)
	y = strings.Replace(y, "atlas: {tailnet: 100.64.0.1, role: worker}", "atlas: {tailnet: 100.64.0.1, public: 192.0.2.1, role: worker, promoted_marker: m2}", 1)
	y = strings.Replace(y, "heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m}", "heracles: {tailnet: 100.64.0.2, role: witness, promoted_marker: m, ram_mb: 2000}", 1)
	y = strings.Replace(y, "gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a}", "gitea: {compose: docker/gitea, home: atlas, fallbacks: [heracles], failover: a, budget: {ram_mb: 900}}", 1)
	parse := func(y string) *manifest.Manifest {
		m, err := manifest.Parse(strings.NewReader(y))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	d, err := shadowPlan(parse(y), "a", "heracles", "/home/r")(failover.KindPromote)
	if err != nil || !strings.HasPrefix(d, "the promote plan, 4 steps: check this host has room for 1 services; pin the atlas pool") ||
		!strings.HasSuffix(d, "; room: needs 900 MB (the group 900, what keeps running here 0) of 1700 MB after a margin of 300") {
		t.Errorf("room found: %q %v", d, err)
	}
	tight := strings.Replace(y, "ram_mb: 2000", "ram_mb: 1000", 1)
	if _, err := shadowPlan(parse(tight), "a", "heracles", "/home/r")(failover.KindPromote); err == nil || !strings.Contains(err.Error(), "no room: needs 900 MB") {
		t.Errorf("no room: the shadow's promotion fails as a real one would: %v", err)
	}
	if d, err := shadowPlan(parse(tight), "a", "heracles", "/home/r")(failover.KindFailback); err != nil || strings.Contains(d, "room") {
		t.Errorf("a failback needs no room here: %q %v", d, err)
	}
	path := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(path, []byte(tight+"cloudflare: {account: eb787f141a97e19e9c8c8ac51f5a6814}\n"), 0o600)
	var out, errb bytes.Buffer
	if code := runFailover([]string{"plan", "--manifest", path, "a", "promote"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "room on heracles: DOES NOT FIT") {
		t.Errorf("the printed plan says so: %d %s %s", code, out.String(), errb.String())
	}
}

func TestTheShadowLeavesADrillGroupAlone(t *testing.T) {
	y := strings.Replace(shadowManifest, "services:\n", `  d: {home: atlas, backups: [heracles], drill: true, marker: docker/failover/PROMOTED-DRILL, check: {url: "https://drill.example.dev/"}}
services:
  drill: {compose: docker/drill, home: atlas, fallbacks: [heracles], failover: d}
`, 1)
	m, err := manifest.Parse(strings.NewReader(y))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := shadowGroups(m, "heracles"); len(got) != 1 || got[0] != "a" {
		t.Errorf("heracles decides d too, but a drill group is never judged on real checks: %v", got)
	}
}

// The drill group has no bash watcher, so its shadow decisions are "only in the shadow" by design. The gate (a week of this exiting 0) must not fail on it,
// and must fail loudly, not quietly pass, when it cannot tell which group is the drill.
func TestFailoverReportDoesNotCompareDrillGroups(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	sp, lp := filepath.Join(dir, "state.db"), filepath.Join(dir, "rev.log")
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Minute)
	ev := func(group string, m int, kind, detail string) {
		db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: t0.Add(time.Duration(m)*time.Minute + 14*time.Second), Kind: kind, Detail: detail})
	}
	ev("a", 0, "checks", "http=up tailscale=up pool=healthy")
	ev("d", 0, "checks", "http=up tailscale=up pool=healthy")
	ev("d", 10, "log", "Atlas down by all 3 checks; asking after 1 min")
	ev("d", 13, "log", "asked the owner (promote request drill-2082770f); automatic in 30 min without an answer")
	db.Close()
	os.WriteFile(lp, []byte(""), 0o644)
	mp := filepath.Join(dir, "manifest.yaml")
	y := strings.Replace(shadowManifest, "  b: {home: heracles, backups: [atlas]}\n", "  b: {home: heracles, backups: [atlas]}\n  d: {home: atlas, backups: [heracles], drill: true, marker: docker/failover/PROMOTED-DRILL}\n", 1)
	if y == shadowManifest {
		t.Fatal("the test manifest has no group b line to put the drill group after")
	}
	os.WriteFile(mp, []byte(y), 0o644)
	var out, errb bytes.Buffer
	code := run([]string{"failover", "report", "--state", sp, "--bash-log", lp, "--manifest", mp}, &out, &errb)
	if code != 0 || !strings.Contains(out.String(), "group a: agree") || !strings.Contains(out.String(), "group d: a drill group, no bash watcher: not compared (2 shadow decisions)") ||
		strings.Contains(out.String(), "DISAGREE") {
		t.Errorf("with the manifest the drill group is listed, not compared: %d %s %s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	code = run([]string{"failover", "report", "--state", sp, "--bash-log", lp}, &out, &errb)
	if code != 1 || !strings.Contains(out.String(), "group d: DISAGREE") || !strings.Contains(errb.String(), "drill groups cannot be told apart") {
		t.Errorf("without a manifest the report cannot tell, says so, and fails: %d %s %s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	bad := filepath.Join(dir, "broken.yaml")
	os.WriteFile(bad, []byte("not: [a manifest"), 0o644)
	code = run([]string{"failover", "report", "--state", sp, "--bash-log", lp, "--manifest", bad}, &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "warning") {
		t.Errorf("an unreadable manifest is a warning and the drill group is compared (fails): %d %s %s", code, out.String(), errb.String())
	}
}

func TestStatusShowsTheLiveDecidersStateOnceAGroupIsTakenOver(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "state.db")
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Date(2026, 10, 22, 3, 30, 0, 0, time.UTC)
	// the shadow's state, long out of date (it stopped at the takeover), and the live decider's, which is the real one
	old, _ := json.Marshal(failover.State{DownSince: at.Add(-time.Hour)})
	db.SaveShadow(ctx, "b", old, at.Add(-time.Minute))
	live, _ := json.Marshal(failover.State{Promoted: true, UpSince: at.Add(10 * time.Minute)})
	db.SaveShadow(ctx, failover.LiveStateKey("b"), live, at.Add(12*time.Minute))
	db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "b", At: at, Kind: "checks", Detail: "http=up tailscale=up pool=disabled"})
	// a group taken over that has not run yet, and one still decided by its bash watcher
	db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "c", At: at, Kind: "checks", Detail: "http=up tailscale=up pool=healthy"})
	db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "a", At: at, Kind: "checks", Detail: "http=up tailscale=up pool=healthy"})
	cur, _ := json.Marshal(failover.State{})
	db.SaveShadow(ctx, "a", cur, at)
	// a drill group has no bash watcher and no shadow: it records drill events and its state is the drill runner's
	db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "d", At: at, Kind: "drill", Detail: "drill mode: the checks see the home as down"})
	db.SaveShadow(ctx, "d", cur, at)
	db.Close()
	if err := failover.WriteTakeover(failover.TakeoverPath(dir, "b"), failover.Takeover{Since: at, By: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := failover.WriteTakeover(failover.TakeoverPath(dir, "c"), failover.Takeover{Since: at, By: "test"}); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"failover", "status", "--state", sp}, &out, &errb); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	rows := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n")[1:] {
		rows[strings.Fields(l)[0]] = l
	}
	if l := rows["b"]; !strings.Contains(l, "hermes since 03:30") || !strings.Contains(l, "promoted") || !strings.Contains(l, "pool=disabled") || !strings.Contains(l, "2026-10-22 03:42 UTC") || strings.Contains(l, "home down since") {
		t.Errorf("a taken-over group shows the live state (promoted, its last run), not the shadow's: %q", l)
	}
	if l := rows["c"]; !strings.Contains(l, "hermes since 03:30") || !strings.Contains(l, "no run yet") {
		t.Errorf("a group taken over and not run yet is listed, not hidden: %q", l)
	}
	if l := rows["d"]; !strings.Contains(l, "drill group") || strings.Contains(l, "bash") {
		t.Errorf("a drill group is not called a bash-decided one: %q", l)
	}
	if l := rows["a"]; !strings.Contains(l, "bash (shadow") {
		t.Errorf("a group its bash watcher decides says so: %q", l)
	}
	out.Reset()
	if code := run([]string{"failover", "status", "--json", "--state", sp}, &out, &errb); code != 0 || !strings.Contains(out.String(), `"decider": "hermes"`) || !strings.Contains(out.String(), `"decider": "bash"`) {
		t.Errorf("json says who decides: %d %s", code, out.String())
	}
}

func TestStatusNamesTheServicesADegradedPromotionDidNotStart(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "state.db")
	db, err := state.Open(sp)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Date(2026, 10, 22, 4, 6, 0, 0, time.UTC)
	promoted, _ := json.Marshal(failover.State{Promoted: true})
	db.SaveShadow(ctx, failover.LiveStateKey("a"), promoted, at)
	db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: "a", At: at, Kind: "checks", Detail: "http=down tailscale=down pool=unhealthy"})
	if err := db.CreatePlan(ctx, state.Plan{ID: "a-promote-1", Group: "a", Kind: "promote", Steps: []string{"x"}, Created: at}); err != nil {
		t.Fatal(err)
	}
	degraded := `degraded: [{"step":"start docker/kutt","err":"failed to read dockerfile"}]`
	if err := db.UpdatePlan(ctx, "a-promote-1", 1, state.PlanDone, degraded, at); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := failover.WriteTakeover(failover.TakeoverPath(dir, "a"), failover.Takeover{Since: at, By: "test"}); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"failover", "status", "--state", sp}, &out, &errb); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "group a: promoted, but kutt is not started: failed to read dockerfile") {
		t.Errorf("the service and why, under the table:\n%s\nstderr: %s", out.String(), errb.String())
	}
	// repaired (the list is empty again): nothing is said
	db, _ = state.Open(sp)
	db.UpdatePlan(ctx, "a-promote-1", 1, state.PlanDone, "", at)
	db.Close()
	out.Reset()
	run([]string{"failover", "status", "--state", sp}, &out, &errb)
	if strings.Contains(out.String(), "is not started") {
		t.Errorf("a repaired promotion says nothing:\n%s", out.String())
	}
}
