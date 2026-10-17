// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type sent struct{ title, body string }

func digestRig(t *testing.T, mode string, findings []DigestFinding, unreachable []string, sendErr error) (*rig, *[]sent) {
	t.Helper()
	var out []sent
	task := &IconDigest{
		Fleet: func(context.Context) ([]DigestFinding, []string, error) { return findings, unreachable, nil },
		Send: func(_ context.Context, title, body string) error {
			if sendErr != nil {
				return sendErr
			}
			out = append(out, sent{title, body})
			return nil
		},
	}
	return newRig(t, Entry{task, cfg(mode)}), &out
}

var someFindings = []DigestFinding{
	{"atlas", "vaultwarden", "icon-stale", "color/rootiest-vault.svg in vaultwarden: docker/x on atlas differs from upstream; it changed in 4f1c2d8 on 2026-10-14"},
	{"atlas", "memos", "icon-unreadable", "cannot read https://notes/x of memos: 404"},
	{"heracles", "hub", "icon-missing-upstream", "color/icon-ok.svg (used by hub) is not in rootiest-icons any more"},
	{"atlas", "gists", "icon-untracked", "gists has the logo rootiest-gists but lists no icon_targets"},
	{"atlas", "files", "icon-unrecorded", "color/rootiest-files.svg of files is a record target with no record"},
}

func TestTheDigestPlansOnlyTheFindingsWorthAPushWorstFirst(t *testing.T) {
	g, _ := digestRig(t, manifest.ModeDryRun, someFindings, []string{"prometheus"}, nil)
	run, err := g.r.Run(bg, "icon-digest", RunOptions{})
	if err != nil || run.Status != state.StatusOK {
		t.Fatalf("%+v %v", run, err)
	}
	if run.Objects != 3 || !strings.Contains(run.Summary, "3 finding(s) on 2 host(s)") || !strings.Contains(run.Summary, "could not ask prometheus") {
		t.Errorf("summary: %q (%d objects): info findings are not in the digest", run.Summary, run.Objects)
	}
	if len(run.Items) != 3 || run.Items[0].ID != "heracles/hub/icon-missing-upstream" || run.Items[1].ID != "atlas/vaultwarden/icon-stale" || run.Items[2].ID != "atlas/memos/icon-unreadable" {
		t.Errorf("order (missing, stale, unreadable): %+v", run.Items)
	}
}

func TestADryRunSendsNothingAndOnSendsOnce(t *testing.T) {
	g, out := digestRig(t, manifest.ModeDryRun, someFindings, nil, nil)
	if _, err := g.r.Run(bg, "icon-digest", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(*out) != 0 {
		t.Fatalf("a dry-run sends nothing: %+v", *out)
	}
	g, out = digestRig(t, manifest.ModeOn, someFindings, []string{"prometheus"}, nil)
	run, err := g.r.Run(bg, "icon-digest", RunOptions{})
	if err != nil || !run.Applied {
		t.Fatalf("%+v %v", run, err)
	}
	if len(*out) != 1 || (*out)[0].title != "Icons need attention: 3" {
		t.Fatalf("one message: %+v", *out)
	}
	body := (*out)[0].body
	for _, want := range []string{"atlas\n- color/rootiest-vault.svg in vaultwarden", "heracles\n- color/icon-ok.svg", "prometheus: their findings may be missing"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "untracked") || strings.Contains(body, "no record") {
		t.Errorf("info findings stay out of the push:\n%s", body)
	}
	for _, it := range run.Items {
		if it.Outcome != state.ItemDone {
			t.Errorf("item: %+v", it)
		}
	}
}

func TestNoFindingsNoMessageEvenWhenOn(t *testing.T) {
	g, out := digestRig(t, manifest.ModeOn, []DigestFinding{{"atlas", "gists", "icon-untracked", "x"}}, []string{"prometheus"}, nil)
	run, err := g.r.Run(bg, "icon-digest", RunOptions{})
	if err != nil || run.Objects != 0 || !strings.Contains(run.Summary, "every icon is current") {
		t.Fatalf("%+v %v", run, err)
	}
	if len(*out) != 0 {
		t.Errorf("a digest of good news is not sent (and an unreachable host alone is not worth one): %+v", *out)
	}
}

func TestAFailedSendFailsTheRunAndLeavesTheItemsPlanned(t *testing.T) {
	g, _ := digestRig(t, manifest.ModeOn, someFindings, nil, errors.New("ntfy: 401 Unauthorized"))
	run, err := g.r.Run(bg, "icon-digest", RunOptions{})
	if err == nil && run.Status == state.StatusOK {
		t.Fatalf("a digest that could not be sent is not ok: %+v", run)
	}
	if run.Status != state.StatusFailed || !strings.Contains(run.Error, "401") {
		t.Errorf("%+v", run)
	}
	for _, it := range run.Items {
		if it.Outcome != state.ItemPlanned {
			t.Errorf("nothing was sent, so the items stay planned: %+v", it)
		}
	}
	if lines := g.r.Problems(bg); len(lines) != 1 || !strings.Contains(lines[0], "task icon-digest failed") {
		t.Errorf("a failed digest shows in /problems: %v", lines)
	}
}

func TestALongDigestIsCutBeforeNtfysLimit(t *testing.T) {
	var many []DigestFinding
	for i := 0; i < 200; i++ {
		many = append(many, DigestFinding{"atlas", "svc" + strings.Repeat("x", i%7), "icon-stale", strings.Repeat("a long finding message ", 4) + strings.Repeat("z", i%5)})
	}
	g, out := digestRig(t, manifest.ModeOn, many, nil, nil)
	g.r.Entries[0].Cfg.MaxObjects = 1000
	if _, err := g.r.Run(bg, "icon-digest", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(*out) != 1 {
		t.Fatalf("%d messages", len(*out))
	}
	body := (*out)[0].body
	if len(body) > 3500+200 || !strings.Contains(body, "... and ") || !strings.Contains(body, " more (hermes icons status") {
		t.Errorf("cut: %d bytes\n...%s", len(body), body[max(0, len(body)-200):])
	}
}

func TestForHostBuildsTheDigestOnlyWithWhatItNeeds(t *testing.T) {
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"w": {Maintenance: &manifest.Maintenance{IconDigest: &manifest.TaskConfig{Mode: "dry-run", Schedule: "mon 08:00"}}}}}
	if _, err := ForHost(m, "w", Deps{}); err == nil {
		t.Error("without a fleet and a sender the digest cannot be built")
	}
	entries, err := ForHost(m, "w", Deps{
		IconFleet: func(context.Context) ([]DigestFinding, []string, error) { return nil, nil, nil },
		Notify:    func(context.Context, string, string) error { return nil },
	})
	if err != nil || len(entries) != 1 || entries[0].Task.Name() != "icon-digest" || entries[0].Cfg.Mode != "dry-run" {
		t.Errorf("%v %v", entries, err)
	}
}

func TestApplyWithNothingToSayDoesNotSend(t *testing.T) {
	calls := 0
	d := &IconDigest{Send: func(context.Context, string, string) error { calls++; return nil }}
	if out, err := d.Apply(bg, Plan{}); err != nil || out != nil || calls != 0 {
		t.Errorf("an empty plan sends nothing: %v %v %d", out, err, calls)
	}
}

func TestManyHostsAreCutBeforeNtfysLimitToo(t *testing.T) {
	var many []DigestFinding
	for i := 0; i < 300; i++ {
		many = append(many, DigestFinding{"host-" + strings.Repeat("h", 20) + sprintf("%03d", i), "svc", "icon-stale", strings.Repeat("m", 40)})
	}
	g, out := digestRig(t, manifest.ModeOn, many, nil, nil)
	g.r.Entries[0].Cfg.MaxObjects = 1000
	if _, err := g.r.Run(bg, "icon-digest", RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if body := (*out)[0].body; len(body) > 3500+200 || !strings.Contains(body, "... and ") {
		t.Errorf("%d bytes", len(body))
	}
}
