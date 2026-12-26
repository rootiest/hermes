// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const memosOld, memosNew = "neosmemo/memos:0.31.0", "neosmemo/memos:26.11.0"

var memosItem = update.HomeItem{Service: "memos", Compose: "memos", Ref: memosNew, From: "neosmemo/memos@sha256:087e", Action: update.HomeUpdate}

var memosImage = &api.SyncImage{Service: "memos", Ref: memosNew, ID: "sha256:memos-new", Digests: []string{"neosmemo/memos@sha256:087e"}}

// staleBackup is a backup whose Syncer reads a home catalog that still lists Memos's old container (hermes #259). It answers POST
// /v1/update/sync as a Hermes that takes the updated image does, or, old, as one from before it (an unknown field is 400).
func staleBackup(t *testing.T, old bool, asked *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req api.SyncRequest
		dec := json.NewDecoder(r.Body)
		if old {
			var o struct {
				Group string `json:"group"`
			}
			dec.DisallowUnknownFields()
			if err := dec.Decode(&o); err != nil {
				*asked = append(*asked, "refused")
				http.Error(w, `{"error":"a sync request is {\"group\": ...}"}`, http.StatusBadRequest)
				return
			}
			req.Group = o.Group
		} else if err := dec.Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		*asked = append(*asked, "group "+req.Group)
		local := map[string]string{memosOld: "sha256:memos-old"}
		s := &update.Syncer{Group: req.Group, Home: "atlas", Self: "heracles",
			Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
				return []standby.Use{{Label: "memos", Ref: memosNew}, {Label: "gitea", Ref: "gitea/gitea:28"}}, nil, nil
			},
			Local: func(context.Context) (map[string]string, error) {
				out := map[string]string{"gitea/gitea:28": "sha256:gitea"}
				for k, v := range local {
					out[k] = v
				}
				return out, nil
			},
			HomeImages: func(context.Context) (map[string]update.HomeImage, error) {
				return map[string]update.HomeImage{memosOld: {ID: "sha256:memos-old"}, "gitea/gitea:28": {ID: "sha256:gitea"}}, nil
			},
			Pull: func(context.Context, string) error { return nil },
			Tag:  func(_ context.Context, _, ref string) error { local[ref] = "sha256:memos-new"; return nil },
		}
		if u := req.Updated; u != nil {
			s.HomeImages = update.WithUpdated(s.HomeImages, u.Ref, update.HomeImage{ID: u.ID, Digests: u.Digests})
		}
		p, err := s.Plan(r.Context())
		if err == nil {
			p, err = s.Apply(r.Context(), p, nil)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(p)
	}))
}

func noSign(*http.Request, []byte) error { return nil }

// The race of hermes #259, end to end: the home names the image it has just updated to, so a backup reading a stale catalog pulls it anyway.
func TestAFollowNamesTheUpdatedImage(t *testing.T) {
	var asked []string
	srv := staleBackup(t, false, &asked)
	defer srv.Close()
	ask := func(ctx context.Context, backup string, img *api.SyncImage) (update.Plan, bool, error) {
		return requestSync(ctx, srv.URL, backup, noSign, api.SyncRequest{Group: "a", Updated: img})
	}
	var out, errb bytes.Buffer
	var events []string
	code := followUpdate(context.Background(), []string{"heracles"}, "a", "atlas", memosItem, memosImage, ask, func(s string) { events = append(events, s) }, &out, &errb)
	if code != 0 || !strings.Contains(out.String(), "heracles follows: 1 synced, 1 already matched") || errb.Len() > 0 || len(events) > 0 {
		t.Fatalf("code %d\nout: %s\nerr: %s\nevents: %v", code, out.String(), errb.String(), events)
	}
	if len(asked) != 1 {
		t.Errorf("asked once: %v", asked)
	}
}

// A backup whose Hermes predates the field refuses it; the home asks again with the group alone. That backup still reads the stale catalog: its
// UNKNOWN for the updated image is counted, printed, and fails the run with the --sync-standby hint instead of "every update is done".
func TestAnOlderBackupIsAskedAgainAndAnUnknownFailsTheRun(t *testing.T) {
	var asked []string
	srv := staleBackup(t, true, &asked)
	defer srv.Close()
	ask := func(ctx context.Context, backup string, img *api.SyncImage) (update.Plan, bool, error) {
		return requestSync(ctx, srv.URL, backup, noSign, api.SyncRequest{Group: "a", Updated: img})
	}
	var out, errb bytes.Buffer
	var events []string
	code := followUpdate(context.Background(), []string{"heracles"}, "a", "atlas", memosItem, memosImage, ask, func(s string) { events = append(events, s) }, &out, &errb)
	if code != 1 {
		t.Fatalf("an unknown for the updated image is a failure: %d\n%s\n%s", code, out.String(), errb.String())
	}
	if len(asked) != 2 || asked[0] != "refused" || asked[1] != "group a" {
		t.Errorf("asked again without the image: %v", asked)
	}
	for _, want := range []string{"does not hold its new image", "DIFFERS " + memosNew, "1 on another tag than atlas", "hermes update services --sync-standby a"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errb.String())
		}
	}
	if !strings.Contains(out.String(), "takes no image in the request") || strings.Contains(out.String(), "heracles follows:") {
		t.Errorf("stdout: %s", out.String())
	}
	if len(events) != 1 || !strings.Contains(events[0], "heracles did not follow the update of memos") {
		t.Errorf("events: %v", events)
	}
}

// Every backup is asked even when one before it did not follow, and an unknown for another image than the updated one does not fail the run (the
// home may run no container of a stopped service), but it is counted.
func TestEveryBackupIsJudgedOnTheUpdatedImage(t *testing.T) {
	plans := map[string]update.Plan{
		"heracles": {Self: "heracles", Items: []update.Item{{Ref: memosNew, Action: update.Unknown, Detail: "atlas runs no container of it: nothing to match"},
			{Ref: "gitea/gitea:28", Action: update.Match}}},
		"prometheus": {Self: "prometheus", Items: []update.Item{{Ref: memosNew, Action: update.Synced},
			{Ref: "thomiceli/opengist:latest", Action: update.Unknown}}},
	}
	var asked []string
	ask := func(_ context.Context, backup string, img *api.SyncImage) (update.Plan, bool, error) {
		asked = append(asked, backup)
		return plans[backup], false, nil
	}
	var out, errb bytes.Buffer
	code := followUpdate(context.Background(), []string{"heracles", "prometheus"}, "a", "atlas", memosItem, memosImage, ask, func(string) {}, &out, &errb)
	if code != 1 || len(asked) != 2 {
		t.Fatalf("code %d, asked %v", code, asked)
	}
	if !strings.Contains(out.String(), "prometheus follows: 1 synced, 0 already matched, 1 unknown") {
		t.Errorf("stdout: %s", out.String())
	}
	if !strings.Contains(errb.String(), "heracles does not hold its new image") || strings.Contains(errb.String(), "prometheus does not") {
		t.Errorf("stderr: %s", errb.String())
	}
}

// A move of a compose tag is checked with every backup before anything moves: one that cannot follow holds it (NOFOLLOW), and an update that
// moves nothing is not asked about.
func TestAMoveABackupCannotFollowIsHeld(t *testing.T) {
	moving := update.HomeItem{Service: "memos", Compose: "memos", Ref: memosOld, Action: update.HomeUpdate, Current: "26.11.0", Candidate: "26.11.2",
		File: "/srv/memos/compose.yaml", Written: "neosmemo/memos:26.11.0@sha256:aa", To: "neosmemo/memos:26.11.2@sha256:bb"}
	plan := update.HomePlan{Group: "a", Home: "atlas", Items: []update.HomeItem{moving, memosItem}}
	var asked []string
	checkMoves(context.Background(), &plan, []string{"heracles", "prometheus"}, func(_ context.Context, b string, mv *api.SyncMove) error {
		asked = append(asked, b+" "+mv.From+" -> "+mv.To)
		if b == "prometheus" {
			return errors.New("/srv/memos/compose.yaml names neosmemo/memos:26.10.0 for memos,\nnot as the home's: move it by hand")
		}
		return nil
	})
	if len(asked) != 2 || asked[0] != "heracles neosmemo/memos:26.11.0@sha256:aa -> neosmemo/memos:26.11.2@sha256:bb" {
		t.Fatalf("asked: %v", asked)
	}
	held := plan.Items[0]
	if held.Action != update.HomeNoFollow || held.To != "" || !strings.Contains(held.Detail, "prometheus cannot follow the move: /srv/memos/compose.yaml names neosmemo/memos:26.10.0 for memos, not") ||
		strings.Contains(held.Detail, "heracles") {
		t.Errorf("held: %+v", held)
	}
	if len(held.Newer) != 1 || held.Newer[0].Version != "26.11.2" || held.Newer[0].Level != "patch" {
		t.Errorf("the held candidate is reported: %+v", held.Newer)
	}
	if plan.Items[1].Action != update.HomeUpdate {
		t.Errorf("an update within its tag: %+v", plan.Items[1])
	}
	plan = update.HomePlan{Items: []update.HomeItem{moving}}
	checkMoves(context.Background(), &plan, []string{"heracles"}, func(context.Context, string, *api.SyncMove) error { return nil })
	if plan.Items[0].Action != update.HomeUpdate || plan.Items[0].To == "" {
		t.Errorf("every backup can follow: %+v", plan.Items[0])
	}
}

// After a move, the follow names the new image and judges the backup by it: the request carries the move, and a backup that still holds only the
// old reference did not follow.
func TestTheFollowOfAMoveNamesTheNewImage(t *testing.T) {
	moved := update.HomeItem{Service: "memos", Compose: "memos", Ref: "neosmemo/memos:26.11.0@sha256:aa", Written: "neosmemo/memos:26.11.0@sha256:aa",
		To: "neosmemo/memos:26.11.2@sha256:bb", From: "neosmemo/memos@sha256:bb", Action: update.HomeUpdate}
	if mv := moveOf(moved); mv == nil || mv.From != moved.Written || mv.To != moved.To || mv.Compose != "memos" {
		t.Fatalf("move: %+v", mv)
	}
	if moveOf(memosItem) != nil || followedRef(memosItem) != memosNew {
		t.Error("an update within its tag moves nothing")
	}
	if followedRef(moved) != moved.To {
		t.Errorf("followed ref: %s", followedRef(moved))
	}
	holds := func(ref string) func(context.Context, string, *api.SyncImage) (update.Plan, bool, error) {
		return func(context.Context, string, *api.SyncImage) (update.Plan, bool, error) {
			return update.Plan{Self: "heracles", Items: []update.Item{{Ref: ref, Action: update.Synced}}}, false, nil
		}
	}
	var out, errb bytes.Buffer
	if code := followUpdate(context.Background(), []string{"heracles"}, "a", "atlas", moved, nil, holds(moved.To), func(string) {}, &out, &errb); code != 0 {
		t.Errorf("a backup that holds the new image follows: %s", errb.String())
	}
	errb.Reset()
	if code := followUpdate(context.Background(), []string{"heracles"}, "a", "atlas", moved, nil, holds(moved.Written), func(string) {}, &out, &errb); code == 0 {
		t.Error("a backup that holds only the old image did not follow")
	}
}

// A backup whose Hermes predates following moves refuses the check (400, an unknown field): it cannot follow one.
func TestABackupFromBeforeMovesCannotFollowOne(t *testing.T) {
	var asked []string
	srv := staleBackup(t, true, &asked)
	defer srv.Close()
	noSign := func(*http.Request, []byte) error { return nil }
	mv := &api.SyncMove{Service: "memos", Compose: "memos", From: "neosmemo/memos:26.11.0", To: "neosmemo/memos:26.11.2"}
	if err := requestCheck(context.Background(), srv.URL, "heracles", noSign, "a", mv); err == nil || !strings.Contains(err.Error(), "deploy it first") {
		t.Errorf("old backup: %v", err)
	}
	asked = nil
	srv2 := staleBackup(t, false, &asked)
	defer srv2.Close()
	if err := requestCheck(context.Background(), srv2.URL, "heracles", noSign, "a", mv); err != nil {
		t.Errorf("a backup that answers: %v", err)
	}
}
