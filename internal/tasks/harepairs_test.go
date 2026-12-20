// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/hass/hasstest"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

var maIgnore = []string{"hassio/unsupported_system_os", "hassio/unsupported_system_software"}

// maIssues is MA's Repairs list after a restart: the two notices back, one already ignored, and issues that are not the task's business.
func maIssues() []hasstest.Issue {
	return []hasstest.Issue{
		{Domain: "hassio", IssueID: "unsupported_system_os", Active: true, Severity: "warning"},
		{Domain: "hassio", IssueID: "unsupported_system_software", Active: true, Ignored: true},
		{Domain: "hassio", IssueID: "unsupported_system_job_conditions", Active: true}, // not in the ignore list
		{Domain: "homeassistant", IssueID: "deprecated_yaml", Active: true},            // another domain
		{Domain: "hassio", IssueID: "unsupported_system_software_x", Active: false},    // inactive and unlisted
	}
}

func haRig(t *testing.T, srv *hasstest.Server, mode string) (*rig, *HARepairs) {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".config/hermes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, manifest.DefaultHARepairsTokenFile), []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	task := HARepairsFrom(manifest.HARepairsConfig{URL: srv.URL + "/", Ignore: maIgnore}, home)
	return newRig(t, Entry{task, cfg(mode)}), task
}

func TestHARepairsDryRunOnlyReports(t *testing.T) {
	srv := hasstest.New("tok", maIssues()...)
	defer srv.Close()
	g, _ := haRig(t, srv, manifest.ModeDryRun)
	run, err := g.r.Run(bg, "ha-repairs", RunOptions{})
	if err != nil || run.Status != state.StatusOK || run.Objects != 1 || run.Items[0].ID != "hassio/unsupported_system_os" {
		t.Fatalf("%+v %v", run, err)
	}
	for _, c := range srv.Commands() {
		if strings.HasPrefix(c, "repairs/ignore_issue") {
			t.Fatalf("a dry-run sent %s", c)
		}
	}
}

func TestHARepairsIgnoresOnlyWhatIsListed(t *testing.T) {
	srv := hasstest.New("tok", maIssues()...)
	defer srv.Close()
	g, _ := haRig(t, srv, manifest.ModeOn)
	run, err := g.r.Run(bg, "ha-repairs", RunOptions{})
	if err != nil || run.Status != state.StatusOK || run.Objects != 1 || run.Items[0].Outcome != state.ItemDone {
		t.Fatalf("%+v %v", run, err)
	}
	var ignores []string
	for _, c := range srv.Commands() {
		if strings.HasPrefix(c, "repairs/ignore_issue") {
			ignores = append(ignores, c)
		}
	}
	if len(ignores) != 1 || ignores[0] != "repairs/ignore_issue hassio/unsupported_system_os" {
		t.Fatalf("ignored %v", ignores)
	}
	for _, is := range srv.Issues() {
		want := is.IssueID == "unsupported_system_os" || is.IssueID == "unsupported_system_software"
		if is.Ignored != want {
			t.Errorf("%s/%s ignored = %v", is.Domain, is.IssueID, is.Ignored)
		}
	}
	// The next run finds nothing to do.
	run, err = g.r.Run(bg, "ha-repairs", RunOptions{})
	if err != nil || run.Status != state.StatusOK || run.Objects != 0 {
		t.Fatalf("second run: %+v %v", run, err)
	}
}

func TestHARepairsUnreachableIsANote(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	srv := hasstest.New("tok")
	defer srv.Close()
	g, task := haRig(t, srv, manifest.ModeOn)
	task.URL = "http://" + addr
	run, err := g.r.Run(bg, "ha-repairs", RunOptions{})
	if err != nil || run.Status != state.StatusOK || !strings.Contains(run.Summary, "did not answer") {
		t.Fatalf("%+v %v", run, err)
	}
	if p := g.r.Problems(bg); len(p) != 0 {
		t.Errorf("problems: %v", p)
	}

	// Still starting: the Repairs commands are not loaded yet.
	task.URL = srv.URL
	srv.UnknownRepairs = true
	if run, err = g.r.Run(bg, "ha-repairs", RunOptions{}); err != nil || run.Status != state.StatusOK || !strings.Contains(run.Summary, "did not answer") {
		t.Fatalf("starting: %+v %v", run, err)
	}
}

func TestHARepairsRefusalsFail(t *testing.T) {
	srv := hasstest.New("other-token", maIssues()...)
	defer srv.Close()
	g, _ := haRig(t, srv, manifest.ModeOn)
	run, err := g.r.Run(bg, "ha-repairs", RunOptions{})
	if err != nil || run.Status != state.StatusFailed || !strings.Contains(run.Error, "refused the access token") {
		t.Fatalf("refused token: %+v %v", run, err)
	}
	if p := g.r.Problems(bg); len(p) != 1 || !strings.Contains(p[0], "task ha-repairs failed") {
		t.Errorf("problems: %v", p)
	}

	srv2 := hasstest.New("tok", maIssues()...)
	defer srv2.Close()
	srv2.RefuseIgnore["hassio/unsupported_system_os"] = true
	g2, _ := haRig(t, srv2, manifest.ModeOn)
	run, err = g2.r.Run(bg, "ha-repairs", RunOptions{})
	if err != nil || run.Status != state.StatusFailed || run.Items[0].Outcome != state.ItemFailed {
		t.Fatalf("refused ignore: %+v %v", run, err)
	}
	if p := g2.r.Problems(bg); len(p) != 1 {
		t.Errorf("problems: %v", p)
	}
}

func TestHARepairsTokenFileMustBePrivate(t *testing.T) {
	srv := hasstest.New("tok", maIssues()...)
	defer srv.Close()
	g, task := haRig(t, srv, manifest.ModeDryRun)
	if err := os.Chmod(task.TokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	run, err := g.r.Run(bg, "ha-repairs", RunOptions{})
	if err != nil || run.Status != state.StatusFailed || !strings.Contains(run.Error, "0644") {
		t.Fatalf("%+v %v", run, err)
	}
	if len(srv.Commands()) != 0 {
		t.Error("asked Home Assistant with an open token file")
	}
}

func TestForHostBuildsHARepairs(t *testing.T) {
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"ma": {Maintenance: &manifest.Maintenance{HARepairs: &manifest.HARepairsConfig{
		TaskConfig: manifest.TaskConfig{Schedule: "every 5m"}, Ignore: maIgnore}}}}}
	entries, err := ForHost(m, "ma", Deps{Home: "/home/x"})
	if err != nil || len(entries) != 1 || entries[0].Cfg.Mode != manifest.ModeDryRun {
		t.Fatalf("%v %v", entries, err)
	}
	task := entries[0].Task.(*HARepairs)
	if task.Name() != "ha-repairs" || task.URL != manifest.DefaultHARepairsURL || task.TokenFile != "/home/x/.config/hermes/ha-token" {
		t.Errorf("%+v", task)
	}
}
