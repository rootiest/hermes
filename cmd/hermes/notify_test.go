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
	"sync"
	"syscall"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

type notifyRig struct {
	t        *testing.T
	home     string
	manifest string
	state    string
	mu       sync.Mutex
	got      []http.Header
	bodies   []string
	status   int
}

// newNotifyRig makes a home with a manifest (host h1 with notify.secrets in the home), a 0600 secrets file and an ntfy server the notifier points at.
func newNotifyRig(t *testing.T) *notifyRig {
	t.Helper()
	r := &notifyRig{t: t, home: t.TempDir(), status: 200}
	t.Setenv("HOME", r.home)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b := new(bytes.Buffer)
		b.ReadFrom(req.Body)
		r.mu.Lock()
		r.got, r.bodies = append(r.got, req.Header.Clone()), append(r.bodies, b.String())
		code := r.status
		r.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	r.manifest = filepath.Join(r.home, "manifest.yaml")
	os.WriteFile(r.manifest, []byte(`version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness, notify: {secrets: .config/hermes/notify-secrets.yaml}}
  h2: {tailnet: 100.64.0.2, role: worker}
notifiers:
  ntfy: {kind: ntfy, topic: rootiest-alerts, endpoints: ["`+srv.URL+`"], secret: ntfy-token}
notifications: {relay: false}   # h2 is not a real host here: asking it would only wait for a timeout
services: {}
`), 0o600)
	os.MkdirAll(filepath.Join(r.home, ".config/hermes"), 0o700)
	os.WriteFile(filepath.Join(r.home, ".config/hermes/notify-secrets.yaml"), []byte("notifiers:\n  ntfy-token: tk_the_token_value\n"), 0o600)
	r.state = filepath.Join(r.home, "state.db")
	return r
}

func (r *notifyRig) run(stdin string, args ...string) (int, string, string) {
	r.t.Helper()
	notifyStdin = strings.NewReader(stdin)
	r.t.Cleanup(func() { notifyStdin = os.Stdin })
	var out, errb bytes.Buffer
	full := append([]string{"notify"}, args...)
	sub := ""
	if len(args) > 0 && (args[0] == "check" || args[0] == "log") {
		sub = args[0]
	}
	if sub != "check" {
		full = append(full, "--state", r.state)
	}
	if sub != "log" {
		full = append(full, "--manifest", r.manifest, "--host", "h1")
	}
	code := run(full, &out, &errb)
	return code, out.String(), errb.String()
}

func TestNotifySendDeliversThroughTheManifestsNtfy(t *testing.T) {
	r := newNotifyRig(t)
	code, out, errb := r.run("", "--severity", "warn", "--title", "snapshot failed", "--tags", "warning, disk", "--key", "snap", "heracles snapshot-rev failed")
	if code != 0 || !strings.Contains(out, "delivered") || errb != "" {
		t.Fatalf("code %d out %q err %q", code, out, errb)
	}
	h := r.got[0]
	if h.Get("Authorization") != "Bearer tk_the_token_value" || h.Get("Title") != "snapshot failed" || h.Get("Priority") != "4" || h.Get("Tags") != "warning,disk" || r.bodies[0] != "heracles snapshot-rev failed" {
		t.Errorf("request %v body %q", h, r.bodies[0])
	}
	// the same key and severity again is a duplicate: no request, exit 0
	code, out, _ = r.run("", "--severity", "warn", "--key", "snap", "again")
	if code != 0 || !strings.Contains(out, "suppressed") || len(r.got) != 1 {
		t.Errorf("duplicate: code %d out %q requests %d", code, out, len(r.got))
	}
	// --no-dedupe sends it
	if code, _, _ = r.run("", "--severity", "warn", "--key", "snap", "--no-dedupe", "again"); code != 0 || len(r.got) != 2 {
		t.Errorf("--no-dedupe: %d, %d requests", code, len(r.got))
	}
	// --json prints the receipt
	code, out, _ = r.run("", "--json", "--severity", "notice", "hello")
	var rc map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &rc) != nil || rc["status"] != "delivered" || rc["route"] != "default" {
		t.Errorf("json: %d %q", code, out)
	}
}

func TestNotifyReadsThePipedBodyAndRefusesNothing(t *testing.T) {
	r := newNotifyRig(t)
	if code, out, _ := r.run("body from a pipe\nsecond line\n"); code != 0 || !strings.Contains(out, "delivered") || r.bodies[0] != "body from a pipe\nsecond line" {
		t.Errorf("stdin: %d %q %q", code, out, r.bodies)
	}
	// a title alone is a message; nothing at all prints the usage and exits 2
	if code, _, _ := r.run("", "--title", "just a title"); code != 0 {
		t.Errorf("title only: %d", code)
	}
	if code, _, errb := r.run(""); code != 2 || !strings.Contains(errb, "usage:") {
		t.Errorf("nothing to send: %d %q", code, errb)
	}
}

func TestAMessageNoNotifierTookIsQueuedExitsZeroAndNeverShowsTheToken(t *testing.T) {
	r := newNotifyRig(t)
	r.status = 500
	code, out, errb := r.run("", "--severity", "critical", "down")
	if code != 0 || !strings.Contains(out, "queued") || strings.Contains(out+errb, "tk_the_token_value") {
		t.Errorf("accepted for retry: code %d out %q err %q", code, out, errb)
	}
	if code, out, _ := r.run("", "log"); code != 0 || !strings.Contains(out, "queued (0 retries, until ") {
		t.Errorf("the log says it is waiting: %d %q", code, out)
	}
	if code, _, errb := r.run("", "--severity", "urgent", "x"); code != 1 || !strings.Contains(errb, "info, notice, warn, critical") {
		t.Errorf("a severity that is not on the ladder: %d %q", code, errb)
	}
	if code, _, errb := r.run("", "--route", "nope", "x"); code != 1 || !strings.Contains(errb, "unknown route") {
		t.Errorf("unknown route: %d %q", code, errb)
	}
}

func TestNotifyCheckSaysWhatItDidNotTest(t *testing.T) {
	r := newNotifyRig(t)
	code, out, _ := r.run("", "check")
	if code != 0 || !strings.Contains(out, "configured") || strings.Contains(out, " ok ") || !strings.Contains(out, "nothing was sent") || len(r.got) != 0 {
		t.Errorf("without --send: %d %q (%d requests)", code, out, len(r.got))
	}
	code, out, _ = r.run("", "check", "--send")
	if code != 0 || !strings.Contains(out, "ok") || len(r.got) != 1 || r.got[0].Get("Priority") != "2" {
		t.Errorf("--send: %d %q, a quiet info message: %v", code, out, r.got)
	}
	r.status = 503
	if code, out, _ = r.run("", "check", "--send"); code != 1 || !strings.Contains(out, "fail") {
		t.Errorf("a failing endpoint: %d %q", code, out)
	}
	// a secret this host lacks fails the check without contacting anything
	os.WriteFile(filepath.Join(r.home, ".config/hermes/notify-secrets.yaml"), []byte("notifiers:\n  other: tk_another_value\n"), 0o600)
	n := len(r.got)
	if code, out, _ = r.run("", "check"); code != 1 || !strings.Contains(out, `no secret "ntfy-token"`) || len(r.got) != n {
		t.Errorf("missing secret: %d %q", code, out)
	}
}

func TestNotifyLogListsWhatWasSent(t *testing.T) {
	r := newNotifyRig(t)
	r.run("", "--severity", "warn", "--key", "k", "--title", "first", "x")
	r.run("", "--severity", "warn", "--key", "k", "dup")
	r.status = 500
	r.run("", "--severity", "critical", "--title", "bad", "y")
	code, out, _ := r.run("", "log")
	for _, want := range []string{"first", "delivered (+1 suppressed)", "suppressed", "queued", "critical", "h1"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if code != 0 {
		t.Errorf("code %d", code)
	}
	var js []map[string]any
	code, out, _ = r.run("", "log", "--json", "-n", "2")
	if code != 0 || json.Unmarshal([]byte(out), &js) != nil || len(js) != 2 {
		t.Errorf("json: %d %q", code, out)
	}
}

func TestNotifySecretsFileProblemsAreReportedWithoutTheSecret(t *testing.T) {
	r := newNotifyRig(t)
	p := filepath.Join(r.home, ".config/hermes/notify-secrets.yaml")
	os.Chmod(p, 0o644)
	if code, _, errb := r.run("", "x"); code != 1 || !strings.Contains(errb, "0600") || strings.Contains(errb, "tk_the_token_value") {
		t.Errorf("a readable secrets file: %d %q", code, errb)
	}
	os.Remove(p)
	if code, _, errb := r.run("", "x"); code != 1 || !strings.Contains(errb, "no such file") {
		t.Errorf("the manifest names a file that is not there: %d %q", code, errb)
	}
	// --secrets overrides, and must exist
	other := filepath.Join(r.home, "elsewhere.yaml")
	os.WriteFile(other, []byte("notifiers:\n  ntfy-token: tk_the_token_value\n"), 0o600)
	if code, out, _ := r.run("", "--secrets", other, "x"); code != 0 || !strings.Contains(out, "delivered") {
		t.Errorf("--secrets: %d %q", code, out)
	}
}

func TestNotifyHelpAndUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"notify", "help"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "info (quiet), notice, warn, critical") {
		t.Errorf("%d %q", code, out.String())
	}
}

func TestHostNotifiesAndStartNotify(t *testing.T) {
	r := newNotifyRig(t)
	m, err := manifest.Load(r.manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !hostNotifies(m, "h1") || !hostNotifies(m, "h2") {
		t.Error("declared notifiers are every host's")
	}
	bare := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1"}, "w": {Tailnet: "100.64.0.9", Notify: &manifest.Notify{NtfyEnv: "docker/ntfy.env"}}}}
	if hostNotifies(bare, "h1") || !hostNotifies(bare, "w") {
		t.Error("with no notifiers only the host with the M2 ntfy_env notifies")
	}
	if e, p, closeFn := startNotify(t.Context(), bare, "h1", r.home); e != nil || p != nil {
		t.Error("a host with nothing to notify with gets no engine")
		closeFn()
	}
	e, problems, closeFn := startNotify(t.Context(), m, "h1", r.home)
	if e == nil || problems == nil {
		t.Fatal("an engine for a host with notifiers")
	}
	rc, err := e.Send(t.Context(), notify.Message{Body: "x"})
	if err != nil || rc.Status != "delivered" || len(r.got) != 1 {
		t.Errorf("%+v %v", rc, err)
	}
	if got := problems(t.Context()); len(got) != 0 {
		t.Errorf("%v", got)
	}
	closeFn()
	// secrets this host cannot read: logged, no engine, /problems reports it at once, the daemon carries on
	os.Chmod(filepath.Join(r.home, ".config/hermes/notify-secrets.yaml"), 0o644)
	if e, p, closeFn := startNotify(t.Context(), m, "h1", r.home); e != nil {
		t.Error("a secrets file others can read must switch notifications off, not be used")
		closeFn()
	} else if p == nil {
		t.Error("unreadable secrets must be reported in /problems: got nil problems func")
	} else if got := p(t.Context()); len(got) != 1 || !strings.HasPrefix(got[0], "notifications daemon off: ") {
		t.Errorf("unreadable secrets must be reported in /problems: %v", got)
	}
}

func TestJoinProblemsSkipsNilSources(t *testing.T) {
	one := func(context.Context) []string { return []string{"a"} }
	two := func(context.Context) []string { return []string{"b", "c"} }
	if got := joinProblems(one, nil, two)(t.Context()); len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Errorf("%v", got)
	}
	if len(joinProblems(nil, nil)(t.Context())) != 0 {
		t.Error("nothing in, nothing out")
	}
}

func TestReloadNotifyReadsTheSecretsAndKeyAgain(t *testing.T) {
	r := newNotifyRig(t)
	m, err := manifest.Load(r.manifest)
	if err != nil {
		t.Fatal(err)
	}
	e, _, closeFn := startNotify(t.Context(), m, "h1", r.home)
	if e == nil {
		t.Fatal("no engine")
	}
	defer closeFn()
	auth := func() string {
		t.Helper()
		if rc, err := e.Send(t.Context(), notify.Message{Body: "x"}); err != nil || rc.Status != "delivered" {
			t.Fatalf("%+v %v", rc, err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.got[len(r.got)-1].Get("Authorization")
	}
	secrets := filepath.Join(r.home, ".config/hermes/notify-secrets.yaml")
	os.WriteFile(secrets, []byte("notifiers:\n  ntfy-token: tk_rotated_value\n"), 0o600)
	if got := auth(); got != "Bearer tk_the_token_value" {
		t.Errorf("not before a reload: %q", got)
	}
	if _, err := hostkey.Generate(filepath.Join(r.home, ".config/hermes/host.key")); err != nil {
		t.Fatal(err)
	}
	what, err := reloadNotify(e, m, "h1", r.home)
	if err != nil || !strings.Contains(what, "1 notifier secret(s), host key ") || strings.Contains(what, "tk_") {
		t.Fatalf("%q %v", what, err)
	}
	if got := auth(); got != "Bearer tk_rotated_value" || e.Key == nil {
		t.Errorf("after a reload: %q %v", got, e.Key)
	}
	// a file it must not use: an error, and the engine keeps what it had
	os.Chmod(secrets, 0o644)
	if _, err := reloadNotify(e, m, "h1", r.home); err == nil {
		t.Error("a secrets file others can read")
	}
	if got := auth(); got != "Bearer tk_rotated_value" {
		t.Errorf("kept: %q", got)
	}
}

func TestWatchReloadReloadsOnEachSignalUntilTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	hup := make(chan os.Signal)
	calls := make(chan struct{}, 4)
	done := make(chan struct{})
	go func() {
		watchReload(ctx, hup, func() (string, error) { calls <- struct{}{}; return "ok", nil })
		close(done)
	}()
	hup <- syscall.SIGHUP
	hup <- syscall.SIGHUP
	<-calls
	<-calls
	cancel()
	<-done
	// with no engine a signal is logged, not a crash
	ctx2, cancel2 := context.WithCancel(t.Context())
	done2 := make(chan struct{})
	go func() { watchReload(ctx2, hup, nil); close(done2) }()
	hup <- syscall.SIGHUP
	cancel2()
	<-done2
}
