// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/release"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/trust/trusttest"
)

func TestSignAReleaseAtTheWorkstation(t *testing.T) {
	r := newSignRig(t)
	os.WriteFile(r.manifest, []byte("version: 1\nhosts:\n  h1: {tailnet: 100.64.0.1, role: witness}\nservices: {}\n"), 0o600)
	rel := filepath.Join(r.home, "release.key")
	if code, out, errb := r.run("release", "keygen", "--release-key", rel, "--comment", "ws"); code != 0 || !strings.Contains(out, "release-mldsa87 SHA256:") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if code, _, errb := r.run("release", "keygen", "--release-key", rel); code != 1 || !strings.Contains(errb, "never replaced") {
		t.Errorf("%d %q", code, errb)
	}
	bin := filepath.Join(r.home, "hermes")
	os.WriteFile(bin, []byte("a binary"), 0o755)
	sign := func(args ...string) (int, string, string) {
		return r.run(append(append([]string{"release", "sign", "--key", r.key, "--release-key", rel}, args...), r.manifest)...)
	}
	if code, _, errb := sign("--binary", platform()+"="+bin); code != 1 || !strings.Contains(errb, "needs --version") {
		t.Errorf("%d %q", code, errb)
	}
	if code, out, errb := sign("--version", "v9", "--binary", platform()+"="+bin); code != 0 || !strings.Contains(out, "signed v9 (digest ") || !strings.Contains(out, "and the release key SHA256:") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	// both keys pinned, and a passkey beside them
	ssh, _ := os.ReadFile(r.key + ".pub")
	relPub, _ := os.ReadFile(rel + ".pub")
	pins := filepath.Join(r.home, ".config/hermes/owner.keys")
	os.WriteFile(pins, []byte(string(ssh)+string(relPub)+trusttest.New("hermes.example.org").Public().Line()+"\n"), 0o644)
	if code, out, _ := r.run("release", "keys"); code != 0 || strings.Count(out, "\n") != 3 || !strings.Contains(out, "passkey for hermes.example.org") {
		t.Errorf("%d %q", code, out)
	}
	if code, _, errb := r.run("manifest", "verify", "--binary", bin, r.manifest); code != 0 {
		t.Errorf("%d %q", code, errb)
	}
	if _, note, err := loadManifestNote(r.manifest); err != nil || !strings.Contains(note, "signed by SHA256:") {
		t.Errorf("the daemon: %q %v", note, err)
	}
	os.WriteFile(bin, []byte("another"), 0o755)
	if code, _, errb := r.run("manifest", "verify", "--binary", bin, r.manifest); code != 1 || !strings.Contains(errb, "not the one the release was signed for") {
		t.Errorf("another binary: %d %q", code, errb)
	}
	// the manifest only: it covers no binary
	if code, out, errb := sign(); code != 0 || !strings.Contains(out, "signed manifest-") {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	if code, _, errb := r.run("manifest", "verify", "--binary", bin, r.manifest); code != 1 || !strings.Contains(errb, "names no binary") {
		t.Errorf("%d %q", code, errb)
	}
	// without the release key a host that pins it takes nothing, in either form
	if code, _, errb := r.run("release", "sign", "--key", r.key, r.manifest); code != 0 {
		t.Fatal(errb)
	}
	if code, _, errb := r.run("manifest", "verify", r.manifest); code != 1 || !strings.Contains(errb, "release key") {
		t.Errorf("%d %q", code, errb)
	}
	r.run("manifest", "sign", "--key", r.key, r.manifest)
	if code, _, errb := r.run("manifest", "verify", r.manifest); code != 1 || !strings.Contains(errb, "release key") {
		t.Errorf("%d %q", code, errb)
	}
}

func TestADeployToApproveIsCheckedHereFirst(t *testing.T) {
	r := newSignRig(t)
	rel := filepath.Join(r.home, "release.key")
	t.Setenv("HERMES_RELEASE_KEY", rel)
	deploy := func(hosts ...string) (int, string, string) {
		return r.run(append([]string{"release", "deploy", "--dry-run", "--manifest", r.manifest}, hosts...)...)
	}
	os.WriteFile(r.manifest, []byte("version: 1\nhosts:\n  h1: {tailnet: 100.64.0.1, role: witness}\nservices: {}\n"), 0o600)
	if code, _, errb := deploy("h1"); code != 1 || !strings.Contains(errb, "no release section") {
		t.Errorf("%d %q", code, errb)
	}
	os.WriteFile(r.manifest, []byte(`version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness}
  h2: {tailnet: 100.64.0.2, role: standalone, platform: haos, heartbeat_port: 8099}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
release: {site: hermes.example.org, hosts: [h1], from: [desk]}
`), 0o600)
	if code, _, errb := deploy("h1"); code != 1 || !strings.Contains(errb, "hermes release keygen") {
		t.Errorf("%d %q", code, errb)
	}
	r.run("release", "keygen")
	if code, out, errb := deploy("h2", "h1"); code != 0 || !strings.Contains(out, "h2: a Home Assistant OS host needs a deploy with the hardware token (make deploy TOKEN=1 HOSTS=h2") || !strings.Contains(out, "to 1 host(s)") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	os.WriteFile(r.manifest, []byte(strings.Replace(readText(t, r.manifest), "from: [desk]", "from: [desk], couriers: [h1]", 1)), 0o600)
	if code, out, errb := deploy("h1", "h2"); code != 0 || !strings.Contains(out, "h2 would get it from h1 once every other host runs it") || !strings.Contains(out, "to 1 host(s)") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	// a release without a binary for that host is not passed on
	if code, out, errb := deploy("--version", "v9", "--binary", "linux/amd64="+r.manifest, "--haos-platform", "linux/arm64", "h1", "h2"); code != 0 || !strings.Contains(out, "h2: a Home Assistant OS host needs") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if code, _, errb := deploy("h2"); code != 1 || !strings.Contains(errb, "no host is left") {
		t.Errorf("%d %q", code, errb)
	}
	if code, _, errb := deploy("zz"); code != 1 || !strings.Contains(errb, "not a host") {
		t.Errorf("%d %q", code, errb)
	}
	if code, out, errb := deploy("h1"); code != 0 || strings.Contains(out, "would ask by") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if code, _, errb := deploy("--notify", "email", "h1"); code != 1 || !strings.Contains(errb, "names no channels to choose from") {
		t.Errorf("%d %q", code, errb)
	}
}

func TestTheChannelsOfADeploy(t *testing.T) {
	r := newSignRig(t)
	t.Setenv("HERMES_RELEASE_KEY", filepath.Join(r.home, "release.key"))
	r.run("release", "keygen")
	os.WriteFile(r.manifest, []byte(`version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
notifiers:
  push: {kind: ntfy, topic: t, endpoints: ["https://ntfy.example.org"], secret: ntfy-token}
notifications:
  routes: {deploy-email: {notifiers: [push]}, deploy-app: {notifiers: [push]}, deploy-ntfy: {notifiers: [push]}}
release:
  site: hermes.example.org
  hosts: [h1]
  from: [desk]
  channels: {email: deploy-email, app: deploy-app, ntfy: deploy-ntfy}
  notify: [email, app]
`), 0o600)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "email, app"},
		{[]string{"--notify", "ntfy"}, "ntfy"},
		{[]string{"--notify", "ntfy,email,ntfy"}, "ntfy, email"},
		{[]string{"--notify", " ntfy  email "}, "ntfy, email"},
		{[]string{"--notify", "all"}, "app, email, ntfy"},
	} {
		code, out, errb := r.run(append(append([]string{"release", "deploy", "--dry-run", "--manifest", r.manifest}, c.args...), "h1")...)
		if code != 0 || !strings.Contains(out, "deploy: would ask by: "+c.want+"\n") {
			t.Errorf("%q: %d %q %q", c.args, code, out, errb)
		}
	}
	// refused before anything is sent, with or without --dry-run
	for list, want := range map[string]string{
		"pigeon":       `names "pigeon", which is not a channel`,
		"email,pigeon": `names "pigeon", which is not a channel`,
		"all,email":    "all goes with no other name",
		"":             "names no channel",
		" , ":          "names no channel",
	} {
		code, out, errb := r.run("release", "deploy", "--manifest", r.manifest, "--notify", list, "h1")
		if code != 1 || out != "" || !strings.Contains(errb, want) || !strings.Contains(errb, "the manifest's channels are: app, email, ntfy (or all)") {
			t.Errorf("%q: %d %q %q", list, code, out, errb)
		}
	}
}

// What the approval page tells the owner, as a message of the notification function.
func TestWhatThePageSends(t *testing.T) {
	var got notify.Message
	status := state.NotifyDelivered
	send := releaseNote(func(_ context.Context, m notify.Message) (notify.Receipt, error) {
		got = m
		return notify.Receipt{Status: status, Error: "why"}, nil
	}, "h1/release")
	until := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	link := "https://hermes.example.org/r/x"
	ask := release.Note{ID: "deploy-ask-1-email", Route: "deploy-email", Title: "Approve?", Body: "b\n" + link, Link: link, Until: until}
	end := release.Note{ID: "deploy-end-1-email", Route: "deploy-email", Title: "Done", Body: "b"}
	for name, c := range map[string]struct {
		note release.Note
		want notify.Message
	}{
		"a request": {ask, notify.Message{Source: "h1/release", Severity: "warn", Route: "deploy-email", ID: ask.ID, Title: "Approve?", Body: ask.Body,
			Link: link, LinkLabel: "Open the approval page", Until: until, NoDedupe: true, NoQueue: true}},
		"a result":             {end, notify.Message{Source: "h1/release", Severity: "notice", Route: "deploy-email", ID: end.ID, Title: "Done", Body: "b", NoDedupe: true, NoHold: true}},
		"a result by severity": {release.Note{Title: "Done", Body: "b"}, notify.Message{Source: "h1/release", Severity: "notice", Title: "Done", Body: "b", NoDedupe: true}},
	} {
		if err := send(t.Context(), c.note); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v\n%+v\nwant\n%+v", name, err, got, c.want)
		}
	}
	bySeverity := release.Note{Title: "Done", Body: "b"}
	for _, c := range []struct {
		status string
		note   release.Note
		taken  bool
	}{
		{state.NotifyFailed, ask, false}, {state.NotifyFailed, end, false}, {state.NotifyRateLimited, end, false},
		{state.NotifyQueued, end, true}, {state.NotifyQueued, ask, false}, // a result that waits is still worth reading later
		{state.NotifyHeld, bySeverity, true}, {state.NotifyHeld, end, false},
	} {
		status = c.status
		if err := send(t.Context(), c.note); (err == nil) != c.taken || (err != nil && err.Error() != c.status+": why") {
			t.Errorf("%s of %q: %v", c.status, c.note.Title, err)
		}
	}
	// what became of it could not be written down: one that went out was taken all the same, or the other page host would send it a second time, and one that
	// was to wait is not kept
	noLog := errors.New("the database is locked")
	for status, taken := range map[string]bool{state.NotifyDelivered: true, state.NotifyQueued: false} {
		send := releaseNote(func(context.Context, notify.Message) (notify.Receipt, error) {
			return notify.Receipt{Status: status}, noLog
		}, "h1/release")
		if err := send(t.Context(), end); (err == nil) != taken {
			t.Errorf("%s, without a log: %v", status, err)
		}
	}
}

func TestWhatThePageSaysAboutARelease(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.org", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	revs := map[string]string{}
	for _, c := range []string{"one", "two", "three"} {
		git("commit", "-q", "--allow-empty", "-m", c)
		revs[c] = git("rev-parse", "--short", "HEAD")
	}
	got := strings.Join(commitsSince(repo, []string{revs["two"], revs["one"] + "-dirty", "gone99"}), "\n")
	if !strings.Contains(got, " two") || !strings.Contains(got, " three") || strings.Contains(got, " one") || !strings.Contains(got, "gone99, which is not in this repository") {
		t.Errorf("%s", got)
	}
	git("checkout", "-q", revs["one"])
	if got := strings.Join(commitsSince(repo, []string{revs["three"]}), "\n"); !strings.Contains(got, "GOES BACK") {
		t.Errorf("%s", got)
	}
	diff := manifestChanges([]byte("a\nnew\n"))(map[string][]byte{"h1": []byte("a\nold\n"), "h2": []byte("a\nold\n"), "h3": []byte("a\nnew\n")})
	if !strings.HasPrefix(diff, "# on h1, h2\n@@") || !strings.Contains(diff, "-old\n+new") || strings.Contains(diff, "h3") {
		t.Errorf("%s", diff)
	}
	if long := manifestChanges(bytes.Repeat([]byte("x\n"), maxChanges))(map[string][]byte{"h1": nil}); !strings.Contains(long, "CUT HERE") {
		t.Error("a long diff says it was cut")
	}
}

// The daemon of a page's host serves the page on its own port and the release endpoints on the API, for the named devices only.
func TestTheDaemonServesTheApprovalPage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	free.Close()
	mf := filepath.Join(t.TempDir(), "m.yaml")
	os.WriteFile(mf, fmt.Appendf(nil, `version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: witness}
access: {tag: tag:hermes, owner: me@example.com}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
release: {site: hermes.example.org, hosts: [alpha], port: %d, from: [desk]}
`, port), 0o600)
	tsSock := fakeTailscaleSocket(t, `{"Node":{"Name":"alpha.tailnet.ts.net.","ComputedName":"alpha","Tags":["tag:hermes"],"Addresses":["100.64.0.1/32"]},"UserProfile":{"LoginName":"tagged-devices"}}`)
	oldPageHost := releaseListenHost
	releaseListenHost = "127.0.0.1"
	defer func() { releaseListenHost = oldPageHost }()
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() {
		done <- runDaemon(ctx, runOptions{manifest: mf, host: "alpha", docker: filepath.Join(t.TempDir(), "none.sock"), listen: "127.0.0.1:0", tsSocket: tsSock, interval: time.Hour}, ready)
	}()
	defer func() { cancel(); <-done }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	resp, err := http.Post("http://"+addr+"/v1/release/stage", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a release from a host's address: %d", resp.StatusCode)
	}
	ask := func(host string) (int, error) {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/passkey", port), nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}
	code, err := ask("hermes.example.org")
	for i := 0; err != nil && i < 50; i++ {
		time.Sleep(20 * time.Millisecond)
		code, err = ask("hermes.example.org")
	}
	if err != nil || code != http.StatusOK {
		t.Errorf("the page: %d %v", code, err)
	}
	if code, _ := ask("127.0.0.1"); code == http.StatusOK {
		t.Error("the page answers under another name")
	}
}

func TestAPlatformIsNamedOnce(t *testing.T) {
	if _, err := binaries([]string{"linux/amd64=a", "linux/arm64=b"}); err != nil {
		t.Error(err)
	}
	if _, err := binaries([]string{"linux/amd64=a", "linux/amd64=b"}); err == nil {
		t.Error("the second binary would replace the first")
	}
}

// The page may be asked for the same message twice, when its answer was lost: the function sends it once, and says it has it.
func TestARequestAskedForTwiceIsSentOnce(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(`version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness}
services: {}
notifiers:
  push: {kind: ntfy, topic: t, endpoints: ["http://sink"]}
notifications:
  routes: {deploy-ntfy: {notifiers: [push]}}
`))
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e, err := notify.New(notify.Config{Manifest: m, Self: "h1", Store: db})
	if err != nil {
		t.Fatal(err)
	}
	sink := notify.NewSink()
	e.Adapters["push"] = sink.Adapter("push")
	send := releaseNote(e.Send, "h1/release")
	link := "https://hermes.example.org/r/x"
	for range 2 {
		if err := send(t.Context(), release.Note{ID: "deploy-ask-1-ntfy", Route: "deploy-ntfy", Title: "Approve?", Body: link, Link: link, Until: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	if d := sink.Deliveries(); len(d) != 1 || d[0].Message.Link != link {
		t.Errorf("%+v", d)
	}
}

// The daemon gives the page the manifest's channels, and a way to send and to take back.
func TestThePageGetsTheManifestsChannels(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(`version: 1
hosts:
  h1: {tailnet: 100.64.0.1, role: witness}
  h2: {tailnet: 100.64.0.2, role: worker}
devices:
  desk: {tailnet: 100.64.0.9}
services: {}
notifiers:
  push: {kind: ntfy, topic: t, endpoints: ["http://sink"]}
notifications:
  routes: {deploy-email: {notifiers: [push]}, deploy-ntfy: {notifiers: [push]}}
release: {site: hermes.example.org, hosts: [h1], from: [desk], channels: {email: deploy-email, ntfy: deploy-ntfy}, notify: [email]}
`))
	if err != nil {
		t.Fatal(err)
	}
	e, err := notify.New(notify.Config{Manifest: m, Self: "h1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // nothing listens
	var srv api.Server
	end, err := startRelease(ctx, m, "h1", "", &srv, e)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	var page *release.Page
	for _, r := range srv.Release {
		if p, ok := r.(*release.Page); ok {
			page = p
		}
	}
	if page == nil || !reflect.DeepEqual(page.Channels, m.Release.Channels) || !reflect.DeepEqual(page.Usual, []string{"email"}) || page.Notify == nil || page.Withdraw == nil {
		t.Errorf("%+v", page)
	}
}
