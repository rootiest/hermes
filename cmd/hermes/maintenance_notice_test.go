// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

// fakeNoticer stands for the pages, or a host relaying to them.
type fakeNoticer struct {
	posted        []statuspage.Message
	withdrawn     []string
	postFails     bool
	withdrawFails bool
}

func (f *fakeNoticer) PostNotice(_ context.Context, m statuspage.Message) statuspage.NoticeResult {
	if f.postFails {
		return statuspage.NoticeResult{Text: "Not posted: the pages are down"}
	}
	f.posted = append(f.posted, m)
	return statuspage.NoticeResult{Text: "Posted " + m.ID + ".", OK: true, Some: true}
}

func (f *fakeNoticer) WithdrawNotice(_ context.Context, id string) statuspage.NoticeResult {
	if f.withdrawFails {
		return statuspage.NoticeResult{Text: "Not withdrawn: the pages are down"}
	}
	f.withdrawn = append(f.withdrawn, id)
	return statuspage.NoticeResult{Text: "Withdrew " + id + ".", OK: true, Some: true}
}

func noticeRig(t *testing.T) (*fakeNoticer, string) {
	_, st := maintRig(t)
	f := &fakeNoticer{}
	maintNoticer = func(noticeFlags) (statuspage.Noticer, string, error) { return f, "atlas", nil }
	t.Cleanup(func() { maintNoticer = statusNoticer })
	return f, st
}

func TestMaintenanceNoticeLivesAsLongAsTheWindow(t *testing.T) {
	f, st := noticeRig(t)
	code, out, errs := hermes(t, []string{"maintenance", "on", "30m", "--notice", "Atlas is   rebooting", "--to", "public", "kernel", "update"})
	if code != 0 || len(f.posted) != 1 {
		t.Fatalf("on: %d %q %q", code, out, errs)
	}
	n := f.posted[0]
	if !strings.HasPrefix(n.ID, "atlas-") || n.Text != "Atlas is rebooting" || n.Severity != "notice" || strings.Join(n.To, ",") != "public" ||
		!n.At.Equal(maintT0) || !n.Until.Equal(maintT0.Add(30*time.Minute)) || n.Wake {
		t.Fatalf("the notice: %+v", n)
	}
	if !strings.Contains(out, "maintenance on until 01:30 UTC (30m0s): kernel update") || !strings.Contains(out, "notice: Posted "+n.ID) {
		t.Errorf("out: %q", out)
	}
	b, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".config", "hermes", "maintenance"))
	if !strings.HasSuffix(string(b), " kernel update\n") {
		t.Errorf("the window file is still one line with the reason: %q", b)
	}
	if code, out, _ := hermes(t, []string{"maintenance", "status", "--state", st}); code != 0 || !strings.Contains(out, "notice: "+n.ID+" for public: Atlas is rebooting") {
		t.Errorf("status: %d %q", code, out)
	}

	// extended: the same words, a new message ending with the window, the old one withdrawn
	maintNow = func() time.Time { return maintT0.Add(20 * time.Minute) }
	if code, out, errs := hermes(t, []string{"maintenance", "on", "1h", "still", "going"}); code != 0 || len(f.posted) != 2 || len(f.withdrawn) != 1 {
		t.Fatalf("extend: %d %q %q", code, out, errs)
	}
	again := f.posted[1]
	if again.ID == n.ID || again.Text != n.Text || !again.Until.Equal(maintT0.Add(80*time.Minute)) || !again.At.Equal(maintT0.Add(20*time.Minute)) || f.withdrawn[0] != n.ID {
		t.Fatalf("extended: %+v, withdrew %v", again, f.withdrawn)
	}

	maintNow = func() time.Time { return maintT0.Add(40 * time.Minute) }
	code, out, errs = hermes(t, []string{"maintenance", "done", "--complete", "Atlas is back", "--for", "2h", "--state", st})
	if code != 0 || !strings.Contains(out, "maintenance off (it was open for 40m0s)") || len(f.withdrawn) != 2 || f.withdrawn[1] != again.ID || len(f.posted) != 3 {
		t.Fatalf("done: %d %q %q %v", code, out, errs, f.withdrawn)
	}
	c := f.posted[2]
	if c.Text != "Atlas is back" || c.Severity != "info" || strings.Join(c.To, ",") != "public" || !c.Until.Equal(maintT0.Add(160*time.Minute)) || !strings.HasPrefix(c.ID, "atlas-") {
		t.Errorf("the completion: %+v", c)
	}
	if n, _ := maintenance.ReadNotice(defaultMaintenancePath()); n != nil {
		t.Errorf("the notice is still recorded: %+v", n)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "done"}); code != 0 || len(f.withdrawn) != 2 {
		t.Errorf("done again withdraws nothing: %d %v", code, f.withdrawn)
	}
}

func TestMaintenanceWithNoNoticeTouchesNoPage(t *testing.T) {
	f, st := noticeRig(t)
	maintNoticer = func(noticeFlags) (statuspage.Noticer, string, error) { return nil, "", errors.New("must not be asked") }
	for _, args := range [][]string{{"maintenance", "on", "30m", "x"}, {"maintenance", "on", "1h"}, {"maintenance", "off", "--state", st}, {"maintenance", "done"}} {
		if code, out, errs := hermes(t, args); code != 0 {
			t.Errorf("%v: %d %q %q", args, code, out, errs)
		}
	}
	if len(f.posted)+len(f.withdrawn) != 0 {
		t.Error(f)
	}
}

func TestMaintenanceNoticeFailures(t *testing.T) {
	f, st := noticeRig(t)
	f.postFails = true
	code, _, errs := hermes(t, []string{"maintenance", "on", "30m", "--notice", "x", "--to", "public"})
	if code != 1 || !strings.Contains(errs, "the window is on, but the notice was not posted") {
		t.Fatalf("%d %q", code, errs)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 0 {
		t.Fatal("a notice that failed must not stop the window")
	}
	if n, _ := maintenance.ReadNotice(defaultMaintenancePath()); n != nil {
		t.Errorf("a notice not posted is recorded: %+v", n)
	}

	f.postFails = false
	hermes(t, []string{"maintenance", "on", "30m", "--notice", "x", "--to", "public"})
	f.withdrawFails = true
	if code, _, _ := hermes(t, []string{"maintenance", "done", "--state", st}); code != 1 {
		t.Errorf("a notice that could not be withdrawn: %d", code)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Error("the window closes whatever the page does")
	}
	if n, _ := maintenance.ReadNotice(defaultMaintenancePath()); n == nil {
		t.Fatal("a notice still up is forgotten, so done cannot try again")
	}
	f.withdrawFails = false
	if code, _, _ := hermes(t, []string{"maintenance", "done", "--state", st}); code != 0 || len(f.withdrawn) != 1 {
		t.Errorf("done again: %d %v", code, f.withdrawn)
	}

	maintNoticer = func(noticeFlags) (statuspage.Noticer, string, error) {
		return nil, "", errors.New("no token and no key")
	}
	code, _, errs = hermes(t, []string{"maintenance", "on", "30m", "--notice", "x", "--to", "public"})
	if code != 1 || !strings.Contains(errs, "no token and no key") {
		t.Errorf("no way to post: %d %q", code, errs)
	}
}

func TestMaintenanceNoticeRefusals(t *testing.T) {
	f, _ := noticeRig(t)
	for name, args := range map[string][]string{
		"notice with no audience":       {"maintenance", "on", "30m", "--notice", "x"},
		"audience with no notice":       {"maintenance", "on", "30m", "--to", "public"},
		"notice for none":               {"maintenance", "on", "30m", "--notice", "x", "--to", "none"},
		"empty notice":                  {"maintenance", "on", "30m", "--notice", " ", "--to", "public"},
		"bad severity":                  {"maintenance", "on", "30m", "--notice", "x", "--to", "public", "--severity", "loud"},
		"complete on on":                {"maintenance", "on", "30m", "--complete", "x"},
		"notice on done":                {"maintenance", "done", "--notice", "x", "--to", "public"},
		"for with no complete":          {"maintenance", "done", "--for", "1h"},
		"for over a week":               {"maintenance", "done", "--complete", "x", "--to", "public", "--for", "200h"},
		"complete with nowhere to post": {"maintenance", "done", "--complete", "back"},
		"arguments to done":             {"maintenance", "done", "now"},
		"severity on status":            {"maintenance", "status", "--severity", "warn"},
	} {
		if code, _, _ := hermes(t, args); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 1 {
		t.Error("a refused on opened a window")
	}
	hermes(t, []string{"maintenance", "on", "30m", "work"})
	if code, _, _ := hermes(t, []string{"maintenance", "done", "--complete", "back"}); code != 2 {
		t.Errorf("a completion with nowhere to post: %d", code)
	}
	if code, _, _ := hermes(t, []string{"maintenance", "active"}); code != 0 {
		t.Error("a refused done closed the window")
	}
	hermes(t, []string{"maintenance", "off"})
	if len(f.posted)+len(f.withdrawn) != 0 {
		t.Errorf("a refusal reached the pages: %+v %v", f.posted, f.withdrawn)
	}
	if code, _, errs := hermes(t, []string{"maintenance", "done", "--complete", "Back", "--to", "vip,family"}); code != 0 || len(f.posted) != 1 || strings.Join(f.posted[0].To, ",") != "vip,family" {
		t.Errorf("a completion with its own audience and no window: %d %q %+v", code, errs, f.posted)
	}
}

// A machine with the token writes on the pages itself; a host without it asks a host running the page, signing with its key; one with neither cannot.
func TestStatusNoticerUsesTheTokenElseTheHostKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	mf, withToken, without := filepath.Join(dir, "manifest.yaml"), filepath.Join(dir, "with.yaml"), filepath.Join(dir, "without.yaml")
	os.WriteFile(mf, []byte(statusManifest), 0o600)
	os.WriteFile(withToken, []byte("notifiers:\n  status-messages: a-long-enough-token\n"), 0o600)
	os.WriteFile(without, []byte("notifiers: {}\n"), 0o600)
	self := "b"
	old := noticeSelf
	noticeSelf = func(*manifest.Manifest) string { return self }
	t.Cleanup(func() { noticeSelf = old })
	flags := func(secrets string) noticeFlags {
		return noticeFlags{manifest: &mf, secrets: &secrets}
	}

	n, name, err := statusNoticer(flags(withToken))
	if _, ok := n.(*statuspage.Client); !ok || err != nil || name != "b" {
		t.Fatalf("with the token: %T %q %v", n, name, err)
	}
	if _, _, err := statusNoticer(flags(without)); err == nil || !strings.Contains(err.Error(), "neither the status page token nor a host key") {
		t.Fatalf("no token, no key: %v", err)
	}
	if _, err := hostkey.Generate(defaultHostKey()); err != nil {
		t.Fatal(err)
	}
	n, name, err = statusNoticer(flags(without))
	r, ok := n.(*statuspage.Relay)
	if !ok || err != nil || name != "b" || len(r.Hosts) != 2 || r.Hosts[0].Host != "a" || r.Sign == nil {
		t.Fatalf("no token, a key: %T %+v %q %v", n, r, name, err)
	}
	self = ""
	if _, _, err := statusNoticer(flags(without)); err == nil || !strings.Contains(err.Error(), "not a host of the manifest") {
		t.Errorf("a device with no token: %v", err)
	}
}
