// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const markYAML = `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: worker, edge: true}
  w: {tailnet: 100.64.0.9, role: witness}
services:
  files:
    compose: docker/files
    home: a
    logo: rootiest-files
    icon_targets:
      - {source: color/rootiest-files.svg, record: true}
      - {source: color/rootiest-files.svg, verify: {file: x/files.svg}}
  pocket:
    compose: docker/pocket
    home: a
    logo: rootiest-id
    icon_targets:
      - {source: color/rootiest-id-day.svg, record: true}
      - {source: color/rootiest-id-night.svg, record: true}
  gists:
    compose: docker/gists
    home: a
    logo: rootiest-gists
    icon_targets:
      - {source: color/rootiest-gists.svg, verify: {file: x/gists.svg}}
  remote:
    compose: docker/remote
    home: w
    logo: rootiest-remote
    icon_targets:
      - {source: color/rootiest-remote.svg, record: true}
`

type gitCall struct {
	dir  string
	args []string
}

func newMarker(t *testing.T) (*Marker, *fakeUpstream, *state.DB, *[]gitCall, *time.Time) {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(markYAML))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f, fetch := newFake(t)
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	var calls []gitCall
	mk := &Marker{M: m, Self: "a", State: db, Fetch: fetch, Now: func() time.Time { return now }}
	mk.Git = func(_ context.Context, dir string, args ...string) ([]byte, error) {
		calls = append(calls, gitCall{dir, args})
		if args[0] == "show" && args[1] == "abc1234:icons/color/rootiest-files.svg" {
			return []byte("from the checkout"), nil
		}
		return nil, errors.New("git show: fatal: bad object")
	}
	return mk, f, db, &calls, &now
}

func TestMarkRecordsTheUpstreamFileAsOfACommit(t *testing.T) {
	mk, up, db, _, now := newMarker(t)
	up.rawAt["c1c1c1c1:color/rootiest-files.svg"] = "the files icon at c1"
	r, err := mk.Mark(bg, "files", "", "c1c1c1c1", "", "set in the UI")
	if err != nil {
		t.Fatal(err)
	}
	want := state.IconRecord{Service: "files", Source: "color/rootiest-files.svg", SHA256: Sum([]byte("the files icon at c1")), SourceCommit: "c1c1c1c1", DeployedAt: *now, Note: "set in the UI"}
	if r != want {
		t.Errorf("record:\n got %+v\nwant %+v", r, want)
	}
	if got, _ := db.IconRecord(bg, "files", "color/rootiest-files.svg"); got == nil || *got != want {
		t.Errorf("stored: %+v", got)
	}
	// Marking again replaces it.
	up.rawAt["c2c2c2c2:color/rootiest-files.svg"] = "newer"
	*now = now.Add(time.Hour)
	if _, err := mk.Mark(bg, "files", "color/rootiest-files.svg", "c2c2c2c2", "", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.IconRecord(bg, "files", "color/rootiest-files.svg"); got.SourceCommit != "c2c2c2c2" || got.SHA256 != Sum([]byte("newer")) || got.Note != "" || !got.DeployedAt.Equal(*now) {
		t.Errorf("replaced: %+v", got)
	}
}

func TestMarkWithoutACommitUsesTheNewestOne(t *testing.T) {
	mk, up, _, _, _ := newMarker(t)
	up.commits["color/rootiest-files.svg"] = []apiCommit{commit("beefbeef0001", "newest", time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)), commit("old00000002", "old", time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))}
	up.rawAt["beefbeef0001:color/rootiest-files.svg"] = "newest bytes"
	r, err := mk.Mark(bg, "files", "", "", "", "")
	if err != nil || r.SourceCommit != "beefbeef0001" || r.SHA256 != Sum([]byte("newest bytes")) {
		t.Errorf("newest: %+v %v", r, err)
	}
	if _, err := mk.Mark(bg, "pocket", "color/rootiest-id-day.svg", "", "", ""); err == nil || !strings.Contains(err.Error(), "--commit") {
		t.Errorf("no commit touches it: %v", err)
	}
}

func TestMarkFromACheckoutDoesNotTouchTheNetwork(t *testing.T) {
	mk, up, _, calls, _ := newMarker(t)
	up.pagesDown, up.apiDown = true, true
	r, err := mk.Mark(bg, "files", "", "abc1234", "/home/u/projects/rootiest-icons", "")
	if err != nil || r.SHA256 != Sum([]byte("from the checkout")) {
		t.Fatalf("mark: %+v %v", r, err)
	}
	if len(*calls) != 1 || (*calls)[0].dir != "/home/u/projects/rootiest-icons" || strings.Join((*calls)[0].args, " ") != "show abc1234:icons/color/rootiest-files.svg" {
		t.Errorf("git calls: %+v", *calls)
	}
	if up.commitCalls != 0 || len(up.pagesPaths) != 0 || up.lastRef != "" {
		t.Error("a checkout makes the network unnecessary")
	}
	if _, err := mk.Mark(bg, "files", "", "abc9999", "/home/u/icons", ""); err == nil || !strings.Contains(err.Error(), "bad object") {
		t.Errorf("a commit the checkout does not have: %v", err)
	}
}

func TestMarkRefusesWhatIsNotARecordTargetOfThisHost(t *testing.T) {
	mk, _, db, calls, _ := newMarker(t)
	for name, c := range map[string]struct{ service, source, commit, want string }{
		"no such service":           {"nope", "", "abc1234", "no service"},
		"verified target only":      {"gists", "", "abc1234", "no record: true"},
		"another host's":            {"remote", "", "abc1234", "no record: true"},
		"several, none named":       {"pocket", "", "abc1234", "color/rootiest-id-day.svg, color/rootiest-id-night.svg"},
		"a target it does not have": {"pocket", "color/other.svg", "abc1234", "no record target"},
		"a verified source":         {"files", "x/files.svg", "abc1234", "no record target"},
		"a commit that is a flag":   {"files", "", "--output=/tmp/x", "hex commit id"},
		"too short":                 {"files", "", "abc12", "hex commit id"},
		"not hex":                   {"files", "", "main", "hex commit id"},
	} {
		_, err := mk.Mark(bg, c.service, c.source, c.commit, "/co", "")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v (want %q)", name, err, c.want)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("nothing reaches git when the request is refused: %+v", *calls)
	}
	if all, _ := db.IconRecords(bg); len(all) != 0 {
		t.Errorf("nothing was recorded: %+v", all)
	}
	// With one record target the source can be left out.
	if got := mk.RecordTargets("files"); len(got) != 1 {
		t.Errorf("one record target (the verified duplicate is not one): %+v", got)
	}
}

func TestBaselineRecordsTheFileAsItWasAtThatMoment(t *testing.T) {
	mk, up, db, _, _ := newMarker(t)
	day := func(d int) time.Time { return time.Date(2026, 10, d, 12, 0, 0, 0, time.UTC) }
	// files: edited on the 10th and on the 18th (after the baseline). pocket day: edited on the 12th. pocket night: created on the 17th.
	up.commits["color/rootiest-files.svg"] = []apiCommit{commit("f18f18f18", "later edit", day(18)), commit("f10f10f10", "first", day(10))}
	up.commits["color/rootiest-id-day.svg"] = []apiCommit{commit("d12d12d12", "day", day(12))}
	up.commits["color/rootiest-id-night.svg"] = []apiCommit{commit("n17n17n17", "night", day(17))}
	up.rawAt["f10f10f10:color/rootiest-files.svg"] = "files then"
	up.rawAt["f18f18f18:color/rootiest-files.svg"] = "files now"
	up.rawAt["d12d12d12:color/rootiest-id-day.svg"] = "day"
	asOf := time.Date(2026, 10, 16, 23, 59, 59, 0, time.UTC)

	res := mk.Baseline(bg, asOf, false, "baseline 2026-10-16")
	by := map[string]BaselineResult{}
	for _, r := range res {
		by[r.Service+"|"+r.Source] = r
	}
	if len(res) != 3 {
		t.Fatalf("this host's three record targets (not remote's): %+v", res)
	}
	if r := by["files|color/rootiest-files.svg"]; r.Err != nil || r.Record == nil || r.Record.SourceCommit != "f10f10f10" || r.Record.SHA256 != Sum([]byte("files then")) || !r.Record.DeployedAt.Equal(asOf) || r.Record.Note != "baseline 2026-10-16" {
		t.Errorf("files: the commit before the baseline, not the newest: %+v %+v", r, r.Record)
	}
	if r := by["pocket|color/rootiest-id-day.svg"]; r.Err != nil || r.Record.SourceCommit != "d12d12d12" {
		t.Errorf("day: %+v", r)
	}
	if r := by["pocket|color/rootiest-id-night.svg"]; r.Err == nil || !strings.Contains(r.Err.Error(), "did not exist at 2026-10-16T23:59:59Z") {
		t.Errorf("a file created after the baseline has nothing to baseline: %+v", r)
	}
	if got, _ := db.IconRecord(bg, "pocket", "color/rootiest-id-night.svg"); got != nil {
		t.Errorf("no record for it: %+v", got)
	}

	// The baseline makes the record targets current now, and the 18th's edit makes files stale.
	up.mu.Lock()
	up.files["color/rootiest-files.svg"] = "files now"
	up.files["color/rootiest-id-day.svg"] = "day"
	up.mu.Unlock()
	tr := &Tracker{State: db, Fetcher: mk.Fetch, Sources: func() []string { return SourcesFor(mk.M, "a") }, Now: mk.Now}
	tr.Refresh(bg)
	rep, err := (&Evaluator{M: mk.M, Self: "a", State: db}).Evaluate(bg)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, ts := range rep.Targets {
		if ts.Way == "record" {
			states[ts.Source] = ts.State
		}
	}
	if states["color/rootiest-files.svg"] != StateStale || states["color/rootiest-id-day.svg"] != StateCurrent {
		t.Errorf("an icon edited after the baseline reads stale, an unchanged one current: %v", states)
	}

	// A second baseline leaves what exists alone, and --force replaces it.
	again := mk.Baseline(bg, asOf, false, "")
	skipped := 0
	for _, r := range again {
		if r.Skipped != "" {
			skipped++
		}
	}
	if skipped != 2 {
		t.Errorf("two have records already: %+v", again)
	}
	mk.Baseline(bg, time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC), true, "forced")
	if got, _ := db.IconRecord(bg, "files", "color/rootiest-files.svg"); got.SourceCommit != "f18f18f18" || got.Note != "forced" {
		t.Errorf("forced: %+v", got)
	}
}

func TestBaselineReportsAFetchFailurePerTarget(t *testing.T) {
	mk, up, db, _, _ := newMarker(t)
	up.apiDown = true
	res := mk.Baseline(bg, time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC), false, "")
	if len(res) != 3 {
		t.Fatalf("%+v", res)
	}
	for _, r := range res {
		if r.Err == nil || r.Record != nil {
			t.Errorf("a failure is per target and records nothing: %+v", r)
		}
	}
	if all, _ := db.IconRecords(bg); len(all) != 0 {
		t.Errorf("nothing recorded: %+v", all)
	}
}

func TestMarkRefusesAnOversizedFileFromACheckout(t *testing.T) {
	mk, _, _, _, _ := newMarker(t)
	mk.Git = func(context.Context, string, ...string) ([]byte, error) { return make([]byte, MaxFileBytes+1), nil }
	if _, err := mk.Mark(bg, "files", "", "abc1234", "/co", ""); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversized: %v", err)
	}
}
