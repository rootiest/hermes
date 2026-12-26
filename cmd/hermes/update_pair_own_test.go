// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/imagever"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const ownPair = "pair-ntfy-20261127T030405"

// askAtlas asks Atlas's copy for one phase, as Heracles, with these items.
func askAtlas(w *pairWorld, phase string, items []update.HomeItem) (pairApplied, error) {
	b, err := w.copies["atlas"].agent.Pair(context.Background(), "heracles", api.PairRequest{Service: "ntfy", Phase: phase, Pair: ownPair,
		Items: itemsJSON(items), Hosts: []string{"atlas", "heracles"}, Budget: 3600, Hold: true})
	var ap pairApplied
	if err == nil {
		err = json.Unmarshal(b, &ap)
	}
	return ap, err
}

// foreignItems are Atlas's planned items, each with one thing that is not in Atlas's own plan.
func foreignItems(t *testing.T, w *pairWorld) map[string][]update.HomeItem {
	t.Helper()
	dir := filepath.Join(w.copies["atlas"].home, "docker/other")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  ntfy:\n    image: other/app:1\n"), 0o644)
	out := map[string][]update.HomeItem{}
	for name, change := range map[string]func(it *update.HomeItem){
		"folder": func(it *update.HomeItem) { it.Dir = dir },
		"file": func(it *update.HomeItem) {
			it.File, it.Written, it.To = filepath.Join(dir, "compose.yaml"), "other/app:1", "other/app:2"
		},
		"compose service": func(it *update.HomeItem) { it.Compose = "other" },
		"service":         func(it *update.HomeItem) { it.Service = "wakapi" },
		"repository":      func(it *update.HomeItem) { it.From = "other/app@" + strings.SplitN(ntfyNew, "@", 2)[1] },
		"digest":          func(it *update.HomeItem) { it.From = "binwiederhier/ntfy@sha256:" + strings.Repeat("a", 64) },
		"reference":       func(it *update.HomeItem) { it.Ref = "other/app:1" },
		"old image":       func(it *update.HomeItem) { it.OldID = "sha256:other" },
		"paths":           func(it *update.HomeItem) { it.Paths = []string{"docker/other"} },
	} {
		items := slices.Clone(w.run.plan(context.Background(), "ntfy").Updates("atlas"))
		if len(items) != 1 {
			t.Fatalf("%+v", items)
		}
		change(&items[0])
		out[name] = items
	}
	return out
}

// A copy follows its own plan: a prepare whose items are not the ones it plans itself is refused, with nothing claimed, pulled or archived.
func TestACopyPreparesOnlyWhatItPlansItself(t *testing.T) {
	w := newPairWorld(t, "heracles")
	atlas := w.copies["atlas"]
	own := w.run.plan(context.Background(), "ntfy").Updates("atlas")
	asks := foreignItems(t, w)
	asks["an update too many"] = append(slices.Clone(own), update.HomeItem{Service: "ntfy", Compose: "other", Action: update.HomeUpdate, From: ntfyNew})
	asks["an update twice"] = append(slices.Clone(own), own...)
	asks["an update too few"] = []update.HomeItem{}
	for name, items := range asks {
		if _, err := askAtlas(w, api.PairPrepare, items); err == nil {
			t.Errorf("%s: prepared", name)
		}
		if _, ok := atlas.agent.claim("ntfy"); ok || len(w.log) != 0 {
			t.Fatalf("%s: nothing is claimed or done: %v", name, w.log)
		}
	}
	if _, err := askAtlas(w, api.PairPrepare, own); err != nil {
		t.Errorf("its own plan: %v", err)
	}
}

// The copy's own update policy decides: what it holds by hand is not prepared, whatever the pair asks.
func TestACopyKeepsToItsOwnUpdatePolicy(t *testing.T) {
	w := newPairWorld(t, "heracles")
	own := w.run.plan(context.Background(), "ntfy").Updates("atlas")
	planner := w.copies["atlas"].agent.planner
	w.copies["atlas"].agent.planner = func(service string) *update.HomePlanner {
		h := planner(service)
		h.Range = func(string, string) string { return imagever.None }
		return h
	}
	if _, err := askAtlas(w, api.PairPrepare, own); err == nil || !strings.Contains(err.Error(), "MANUAL") {
		t.Errorf("%v", err)
	}
	if len(w.log) != 0 {
		t.Errorf("%v", w.log)
	}
}

// What a copy updates and takes back is the plan it made when it was prepared, kept in its claim: an apply that asks for anything else is refused,
// and a rollback needs nothing from the request.
func TestACopyAppliesAndTakesBackThePlanItKept(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	atlas := w.copies["atlas"]
	own := w.run.plan(ctx, "ntfy").Updates("atlas")
	other := foreignItems(t, w)
	if _, err := askAtlas(w, api.PairPrepare, own); err != nil {
		t.Fatal(err)
	}
	prepared := len(w.log)
	for name, items := range other {
		if ap, err := askAtlas(w, api.PairApply, items); err != nil || ap.Status != pairRefused {
			t.Errorf("%s: %+v %v", name, ap, err)
		}
		if len(w.log) != prepared {
			t.Fatalf("%s: nothing is done: %v", name, w.log)
		}
	}
	// the claim is the pair's until it is released: a second prepare does not replace the plan in it
	if _, err := askAtlas(w, api.PairPrepare, own); err == nil {
		t.Error("prepared twice")
	}
	if ap, err := askAtlas(w, api.PairApply, own); err != nil || ap.Status != state.PlanDone || atlas.running != "new" {
		t.Fatalf("%+v %v", ap, err)
	}
	if ap, err := askAtlas(w, api.PairRollback, other["folder"]); err != nil || ap.Status != state.PlanDone || atlas.running != "old" {
		t.Errorf("%+v %v", ap, err)
	}
	b, _ := os.ReadFile(filepath.Join(atlas.home, "docker/other/compose.yaml"))
	if !strings.Contains(string(b), "other/app:1") {
		t.Errorf("another folder's file is left alone: %s", b)
	}
	for _, id := range []string{update.PairUpdateID("ntfy", "20261127T030405"), update.PairRollbackID("ntfy", "20261127T030405")} {
		rec, _ := atlas.db.GetPlan(ctx, id)
		if rec == nil || strings.Contains(strings.Join(rec.Steps, "\n"), "other") {
			t.Errorf("%s: %+v", id, rec)
		}
	}
}

// A claim an earlier Hermes wrote holds no plan: the copy refuses to be updated, before anything stops, and the pair's other copies are taken back.
func TestAClaimWithoutAPlanUpdatesNothing(t *testing.T) {
	w := newPairWorld(t, "heracles")
	own := w.run.plan(context.Background(), "ntfy").Updates("atlas")
	if err := w.copies["atlas"].agent.writeClaim("ntfy", pairClaim{Pair: ownPair, By: "heracles", Until: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if ap, err := askAtlas(w, api.PairApply, own); err != nil || ap.Status != pairRefused {
		t.Errorf("%+v %v", ap, err)
	}
	if _, err := askAtlas(w, api.PairRollback, own); err == nil {
		t.Error("nothing to take back from")
	}
	if len(w.log) != 0 {
		t.Errorf("%v", w.log)
	}
}

// A tag that moves between the pair's plan and a copy's own stops the update before anything stops: the copies would end on two images.
func TestAPairStopsWhenACopyPlansAnotherImageByThen(t *testing.T) {
	w := newPairWorld(t, "heracles")
	ctx := context.Background()
	p := w.run.plan(ctx, "ntfy")
	planner := w.copies["heracles"].agent.planner
	w.copies["heracles"].agent.planner = func(service string) *update.HomePlanner {
		h := planner(service)
		h.Remote = func(context.Context, string) (string, error) {
			return "binwiederhier/ntfy@sha256:" + strings.Repeat("b", 64), nil
		}
		return h
	}
	var out, errb bytes.Buffer
	if result, detail := w.run.apply(ctx, p, &out, &errb); result != updRefused || !strings.Contains(detail, "heracles could not be prepared") {
		t.Errorf("%s %s", result, detail)
	}
	if slices.ContainsFunc(w.log, func(s string) bool { return strings.HasSuffix(s, ": stop") }) {
		t.Errorf("%v", w.log)
	}
	if _, held := w.copies["atlas"].agent.claim("ntfy"); held {
		t.Error("Atlas is released")
	}
}
