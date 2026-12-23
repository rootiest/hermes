// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
	"git.rootiest.dev/rootiest/hermes/internal/trust/trusttest"
)

const site = "hermes.example.org"

const oldManifest = `version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness}
  b: {tailnet: 100.64.0.2, role: worker}
  c: {tailnet: 100.64.0.3, role: worker}
services: {}
`

const newManifest = oldManifest + "tooling_images: [restic-backup]\n"

var here = runtime.GOOS + "/" + runtime.GOARCH

// The binaries the installs put in place: real ones, of two versions.
var (
	buildOnce sync.Once
	buildDir  string
	buildErr  error
)

func binary(t *testing.T, version string) string {
	t.Helper()
	buildOnce.Do(func() {
		if buildDir, buildErr = os.MkdirTemp("", "hermes-release-test-"); buildErr != nil {
			return
		}
		for _, v := range []string{"old1", "new2"} {
			out, err := exec.Command("go", "build", "-o", filepath.Join(buildDir, v), "-ldflags", "-X main.version="+v, "git.rootiest.dev/rootiest/hermes/cmd/hermes").CombinedOutput()
			if err != nil {
				buildErr = fmt.Errorf("%v %s", err, out)
				return
			}
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return filepath.Join(buildDir, version)
}

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// clock is a time the test moves.
type clock struct {
	mu  sync.Mutex
	add time.Duration
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return time.Now().Add(c.add) }
func (c *clock) forward(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.add += d
}

type sandbox struct {
	name, home string
	host       *Host
	srv        *httptest.Server
}

// fleet is three hosts in sandbox homes, each with a release installed, two of them serving the approval page.
type fleet struct {
	t      *testing.T
	dir    string
	clock  *clock
	signer *trust.ReleaseSigner
	pass   *trusttest.Passkey
	notify func(title, link string) error // fails or delays a notification, when set
	sshKey string
	hosts  []*sandbox
	page   *Page
	told   []string // what the owner was told
	link   chan string
	mu     sync.Mutex
}

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func newFleet(t *testing.T) *fleet {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	f := &fleet{t: t, dir: t.TempDir(), clock: &clock{}, pass: trusttest.New(site), link: make(chan string, 4)}
	var err error
	if f.signer, err = trust.GenerateReleaseKey(filepath.Join(f.dir, "release.key"), "ws"); err != nil {
		t.Fatal(err)
	}
	f.sshKey = filepath.Join(f.dir, "owner")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", f.sshKey).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	sig := f.tokenSign(oldManifest, time.Now().Add(-time.Hour))
	for _, n := range []string{"a", "b", "c"} {
		s := &sandbox{name: n, home: filepath.Join(f.dir, n)}
		cfg, root := filepath.Join(s.home, ".config/hermes"), filepath.Join(s.home, ".local/share/hermes")
		write(t, filepath.Join(cfg, "manifest.yaml"), oldManifest, 0o600)
		write(t, filepath.Join(cfg, "manifest.yaml.sig"), string(sig), 0o644)
		f.pin(s, f.keys())
		os.MkdirAll(filepath.Join(root, "releases/old1"), 0o755)
		if err := os.Link(binary(t, "old1"), filepath.Join(root, "releases/old1/hermes")); err != nil {
			b, _ := os.ReadFile(binary(t, "old1"))
			write(t, filepath.Join(root, "releases/old1/hermes"), string(b), 0o755)
		}
		os.Symlink("releases/old1", filepath.Join(root, "current"))
		bin := filepath.Join(s.home, "bin")
		write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\necho \"$*\" >> \"$HOME/systemctl.log\"\n", 0o755)
		write(t, filepath.Join(bin, "loginctl"), "#!/bin/sh\necho yes\n", 0o755)
		// a daemon that reports what is installed, unless it is a new release and $HOME/sick exists
		write(t, filepath.Join(bin, "curl"), `#!/bin/sh
v=$("$HOME/.local/share/hermes/current/hermes" version | cut -d' ' -f2)
[ -f "$HOME/sick" ] && [ "$v" = new2 ] && exit 7
printf '{"ok": true, "version": "%s", "manifest": "%s"}\n' "$v" "$(sha256sum "$HOME/.config/hermes/manifest.yaml" | cut -c1-12)"
`, 0o755)
		s.host = &Host{Self: n, Version: "old1", Platform: here, Site: site, Root: root, ManifestPath: filepath.Join(cfg, "manifest.yaml"),
			KeysPath: filepath.Join(cfg, "owner.keys"), Now: f.clock.now, Start: s.start}
		f.hosts = append(f.hosts, s)
	}
	f.page = &Page{Site: site, KeysPath: f.hosts[0].host.KeysPath, Now: f.clock.now, Notify: func(_ context.Context, title, body, link string) error {
		if f.notify != nil {
			if err := f.notify(title, link); err != nil {
				return err
			}
		}
		f.mu.Lock()
		f.told = append(f.told, title+": "+body)
		f.mu.Unlock()
		if link != "" {
			f.link <- link
		}
		return nil
	}}
	allow := func(h http.HandlerFunc) http.HandlerFunc { return h }
	for i, s := range f.hosts {
		mux := http.NewServeMux()
		s.host.Routes(mux, allow)
		if i == 0 {
			f.page.Routes(mux, allow)
		}
		s.srv = httptest.NewServer(mux)
		t.Cleanup(s.srv.Close)
	}
	return f
}

// start is SystemdRun without systemd: the same script, detached, in the sandbox.
func (s *sandbox) start(_ context.Context, _, stage string) error {
	cmd := exec.Command("env", "bash", filepath.Join(stage, "run-install.sh"), "run")
	bin := filepath.Join(s.home, "bin")
	cmd.Env = append(os.Environ(), "HOME="+s.home, "HERMES_HAOS=0", "SYSTEMCTL="+bin+"/systemctl", "LOGINCTL="+bin+"/loginctl", "CURL="+bin+"/curl", "HEALTH_WAIT=2")
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func (s *sandbox) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(s.home, name))
	return string(b)
}

func (s *sandbox) current() string {
	l, _ := os.Readlink(filepath.Join(s.home, ".local/share/hermes/current"))
	return strings.TrimPrefix(l, "releases/")
}

// unchanged says a host runs what it ran, was not restarted, and holds nothing that could still be installed.
func (s *sandbox) unchanged(t *testing.T) {
	t.Helper()
	if s.current() != "old1" || s.read(".config/hermes/manifest.yaml") != oldManifest || s.read("systemctl.log") != "" {
		t.Errorf("%s changed: runs %s, systemctl %q", s.name, s.current(), s.read("systemctl.log"))
	}
	if left, _ := filepath.Glob(filepath.Join(s.host.Root, "staging", "approve-*")); len(left) > 0 {
		t.Errorf("%s still holds %v", s.name, left)
	}
}

func (f *fleet) keys() string {
	pub, _ := os.ReadFile(f.sshKey + ".pub")
	return string(pub) + f.pass.Public().Line() + "\n" + f.signer.Public().Line() + "\n"
}

func (f *fleet) pin(s *sandbox, keys string) {
	write(f.t, filepath.Join(s.home, ".config/hermes/owner.keys"), keys, 0o644)
}

// tokenSign signs a manifest-only release as the workstation does with the hardware token.
func (f *fleet) tokenSign(manifest string, at time.Time) []byte {
	f.t.Helper()
	rel := trust.NewRelease("manifest-x", []byte(manifest), nil, at, 0)
	st := rel.Bytes()
	msg := filepath.Join(f.t.TempDir(), "st")
	os.WriteFile(msg, st, 0o600)
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-n", trust.ReleaseNamespace, "-f", f.sshKey, msg).CombinedOutput(); err != nil {
		f.t.Fatalf("%v %s", err, out)
	}
	ssh, _ := os.ReadFile(msg + ".sig")
	rs, err := f.signer.Sign(st)
	if err != nil {
		f.t.Fatal(err)
	}
	sig, err := trust.SignedRelease{Statement: st, Release: rel, ReleaseSig: rs, SSH: ssh}.Encode()
	if err != nil {
		f.t.Fatal(err)
	}
	return sig
}

func (f *fleet) deploy(out *bytes.Buffer) *Deploy {
	d := &Deploy{Version: "new2", Manifest: []byte(newManifest), Binaries: map[string]string{here: binary(f.t, "new2")}, Signer: f.signer, Site: site,
		Client: &http.Client{}, Out: out, Now: f.clock.now, Poll: 20 * time.Millisecond, Settle: 200 * time.Millisecond, InstallWait: 40 * time.Second,
		Commits: func(running []string) []string { return []string{"abc1234 since " + strings.Join(running, " ")} },
		Changes: func(map[string][]byte) string { return "@@ -8 +8 @@\n+tooling_images: [restic-backup]\n" }}
	for _, s := range f.hosts {
		d.Targets = append(d.Targets, Target{s.name, s.srv.URL})
	}
	d.Pages = d.Targets[:1]
	return d
}

// browse asks the page as a browser behind the proxy does.
func (f *fleet) browse(method, path string, body any) *httptest.ResponseRecorder {
	var b bytes.Buffer
	if body != nil {
		json.NewEncoder(&b).Encode(body)
	}
	r := httptest.NewRequest(method, "https://"+site+path, &b)
	if method == http.MethodPost {
		r.Header.Set("Origin", "https://"+site)
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	f.page.Handler().ServeHTTP(w, r)
	return w
}

var statementRE = regexp.MustCompile(`(?s)<pre id="statement">(.*?)</pre>`)

// owner opens the link that was sent, and approves or rejects what the page shows.
func (f *fleet) owner(approve bool) (body string) {
	select {
	case link := <-f.link:
		path := strings.TrimPrefix(link, "https://"+site)
		body = f.browse(http.MethodGet, path, nil).Body.String()
		if !approve {
			f.browse(http.MethodPost, path+"/reject", map[string]string{})
			return body
		}
		m := statementRE.FindStringSubmatch(body)
		if m == nil {
			f.t.Errorf("no statement on the page: %s", body)
			return body
		}
		if w := f.browse(http.MethodPost, path+"/approve", f.pass.Approve(trust.Challenge([]byte(html.UnescapeString(m[1]))))); w.Code != http.StatusOK {
			f.t.Errorf("approving: %d %s", w.Code, w.Body)
		}
	case <-time.After(30 * time.Second):
		f.t.Error("the owner was not asked")
	}
	return body
}

func TestAReleaseIsApprovedAndInstalledEverywhere(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	var out bytes.Buffer
	seen := make(chan string, 1)
	go func() { seen <- f.owner(true) }()
	d := f.deploy(&out)
	if err := d.Run(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, s := range f.hosts {
		if s.current() != "new2" || s.read(".config/hermes/manifest.yaml") != newManifest {
			t.Errorf("%s runs %s\n%s", s.name, s.current(), out.String())
		}
		keys, _ := trust.LoadOwnerKeys(s.host.KeysPath)
		// the daemon goes on verifying it at every start, long after the approval's ten minutes
		res, err := trust.VerifyManifest([]byte(newManifest), []byte(s.read(".config/hermes/manifest.yaml.sig")), keys, time.Now().Add(90*24*time.Hour))
		if err != nil || res.Release == nil || res.Release.Version != "new2" {
			t.Errorf("%s: %v", s.name, err)
		}
		if !strings.Contains(s.read(".config/systemd/user/hermes.service"), "ExecStart=") {
			t.Errorf("%s has no unit from the binary", s.name)
		}
	}
	page := <-seen
	for _, want := range []string{"Deploy new2?", "abc1234 since old1 old1 old1", "tooling_images", "a (canary), b, c", trust.ShortDigest(d.stmt)} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not show %q", want)
		}
	}
	if !strings.Contains(out.String(), trust.ShortDigest(d.stmt)) || strings.Index(out.String(), "== a (canary)") > strings.Index(out.String(), "== b") {
		t.Errorf("%s", out.String())
	}
	if last := f.told[len(f.told)-1]; !strings.Contains(last, "Deploy new2 is done: Installed on a, b, c.") {
		t.Errorf("told %q", f.told)
	}
}

func TestAManifestAloneIsApproved(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	var out bytes.Buffer
	go f.owner(true)
	d := f.deploy(&out)
	d.Version, d.Binaries = "manifest-abc", nil
	if err := d.Run(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, s := range f.hosts {
		if s.current() != "old1" || s.read(".config/hermes/manifest.yaml") != newManifest {
			t.Errorf("%s: %s", s.name, s.current())
		}
	}
	// one this Hermes cannot read is refused before anybody is asked
	d = f.deploy(&out)
	d.Version, d.Binaries, d.Manifest = "manifest-abd", nil, []byte(newManifest+"from_the_future: 1\n")
	if err := d.Run(t.Context()); !errors.Is(err, ErrNothingChanged) || len(f.link) > 0 {
		t.Errorf("%v", err)
	}
}

func TestARequestRejectedOrExpiredChangesNothing(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(f *fleet){
		"rejected": func(f *fleet) { f.owner(false) },
		"expired":  func(f *fleet) { <-f.link; f.clock.forward(trust.ApprovalLifetime) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFleet(t)
			var out bytes.Buffer
			go end(f)
			if err := f.deploy(&out).Run(t.Context()); !errors.Is(err, ErrNothingChanged) {
				t.Fatalf("%v\n%s", err, out.String())
			}
			for _, s := range f.hosts {
				s.unchanged(t)
			}
		})
	}
}

func TestAnInterruptedDeployChangesNothing(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	var link string
	go func() { link = <-f.link; cancel() }()
	if err := f.deploy(&out).Run(ctx); !errors.Is(err, ErrNothingChanged) {
		t.Fatalf("%v", err)
	}
	for _, s := range f.hosts {
		s.unchanged(t)
	}
	if w := f.browse(http.MethodGet, strings.TrimPrefix(link, "https://"+site), nil); w.Code != http.StatusNotFound {
		t.Errorf("the page still offers it: %d", w.Code)
	}
}

func TestAFailingCanaryIsRolledBackAndEndsTheDeploy(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	write(t, filepath.Join(f.hosts[0].home, "sick"), "", 0o644)
	var out bytes.Buffer
	go f.owner(true)
	if err := f.deploy(&out).Run(t.Context()); err == nil || !strings.Contains(err.Error(), "canary") {
		t.Fatalf("%v", err)
	}
	a := f.hosts[0]
	if a.current() != "old1" || a.read(".config/hermes/manifest.yaml") != oldManifest || !strings.Contains(out.String(), "rolling back") {
		t.Errorf("the canary: %s\n%s", a.current(), out.String())
	}
	f.hosts[1].unchanged(t)
	f.hosts[2].unchanged(t)
}

func TestAFailingHostDoesNotStopTheRest(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	write(t, filepath.Join(f.hosts[1].home, "sick"), "", 0o644)
	var out bytes.Buffer
	go f.owner(true)
	if err := f.deploy(&out).Run(t.Context()); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if f.hosts[0].current() != "new2" || f.hosts[1].current() != "old1" || f.hosts[2].current() != "new2" || !strings.Contains(out.String(), "NOT installed on: b") {
		t.Errorf("%s", out.String())
	}
}

func TestHostsThatDoNotAnswer(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.hosts[2].srv.Close()
	var out bytes.Buffer
	seen := make(chan string, 1)
	go func() { seen <- f.owner(true) }()
	if err := f.deploy(&out).Run(t.Context()); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if f.hosts[0].current() != "new2" || f.hosts[1].current() != "new2" || !strings.Contains(<-seen, "c: it does not answer") {
		t.Errorf("%s", out.String())
	}
	// a canary that does not answer ends it before anybody is asked
	g := newFleet(t)
	d := g.deploy(&out)
	d.Pages = d.Targets[1:2]
	g.hosts[0].srv.Close()
	if err := d.Run(t.Context()); !errors.Is(err, ErrNothingChanged) || len(g.link) > 0 {
		t.Errorf("%v", err)
	}
	g.hosts[1].unchanged(t)
}

func TestAHostThatRefusesEndsTheDeployBeforeTheOwnerIsAsked(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		spoil func(f *fleet, s *sandbox)
		want  string
	}{
		"no passkey pinned": {func(f *fleet, s *sandbox) {
			pub, _ := os.ReadFile(f.sshKey + ".pub")
			f.pin(s, string(pub)+f.signer.Public().Line()+"\n")
		}, "no passkey for " + site},
		"no release key pinned": {func(f *fleet, s *sandbox) {
			pub, _ := os.ReadFile(f.sshKey + ".pub")
			f.pin(s, string(pub))
		}, trust.ErrNoReleaseSig.Error()},
		"a Hermes without this": {func(f *fleet, s *sandbox) { s.srv.Config.Handler = http.NewServeMux() }, "does not take releases this way"},
		"another architecture":  {func(f *fleet, s *sandbox) { s.host.Platform = "plan9/mips" }, "no binary for plan9/mips"},
		"a newer manifest already": {func(f *fleet, s *sandbox) {
			write(f.t, s.host.ManifestPath+".sig", string(f.tokenSign(oldManifest, time.Now().Add(time.Minute))), 0o644)
		}, "not newer than the one in use"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFleet(t)
			c.spoil(f, f.hosts[2])
			var out bytes.Buffer
			if err := f.deploy(&out).Run(t.Context()); !errors.Is(err, ErrNothingChanged) || !strings.Contains(out.String(), "c refuses the release: ") || !strings.Contains(out.String(), c.want) {
				t.Fatalf("%v\n%s", err, out.String())
			}
			if len(f.link) > 0 {
				t.Error("the owner was asked")
			}
			f.hosts[0].unchanged(t)
		})
	}
}

// offer is one release staged on one host by hand.
type offer struct {
	stmt, sig []byte
	rel       trust.Release
}

func (f *fleet) offer(at time.Time) offer {
	f.t.Helper()
	sum, err := trust.FileSHA512(binary(f.t, "new2"))
	if err != nil {
		f.t.Fatal(err)
	}
	rel := trust.NewRelease("new2", []byte(newManifest), map[string]string{here: sum}, at, trust.ApprovalLifetime)
	rel.Hosts = []string{"a", "b"}
	o := offer{stmt: rel.Bytes(), rel: rel}
	if o.sig, err = f.signer.Sign(o.stmt); err != nil {
		f.t.Fatal(err)
	}
	return o
}

func (f *fleet) stage(h *Host, o offer) error {
	f.t.Helper()
	rep, err := h.Stage(StageRequest{Statement: o.stmt, ReleaseSig: o.sig, Manifest: []byte(newManifest)})
	if err != nil || !rep.NeedBinary {
		return err
	}
	b, err := os.Open(binary(f.t, "new2"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer b.Close()
	return h.TakeBinary(o.rel.ID, b)
}

func refused(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want %q", what, err, want)
	}
}

func TestAHostChecksAnApprovalItself(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	h := f.hosts[0].host
	o := f.offer(f.clock.now())
	if err := f.stage(h, o); err != nil {
		t.Fatal(err)
	}
	ch := trust.Challenge(o.stmt)
	_, err := h.Install(t.Context(), o.rel.ID)
	refused(t, "an install nobody approved", err, "not approved")

	bad := func(what string, change func(p *trusttest.Passkey), want error) {
		p := *f.pass
		change(&p)
		_, err := h.Approve(o.rel.ID, p.Approve(ch))
		refused(t, what, err, want.Error())
	}
	bad("another origin", func(p *trusttest.Passkey) { p.Origin = "https://evil.example.org" }, trust.ErrWrongOrigin)
	bad("another relying party", func(p *trusttest.Passkey) { p.RPID = "example.org" }, trust.ErrWrongSite)
	bad("no user verified", func(p *trusttest.Passkey) { p.Flags = 0x01 }, trust.ErrNotVerified)
	bad("a stranger's passkey", func(p *trusttest.Passkey) { p.Key = trusttest.New(site).Key }, trust.ErrUnknownPasskey)
	_, err = h.Approve(o.rel.ID, f.pass.Approve(trust.Challenge(f.offer(f.clock.now()).stmt)))
	refused(t, "another release's challenge", err, trust.ErrWrongChallenge.Error())
	_, err = h.Approve(strings.Repeat("0", 32), f.pass.Approve(ch))
	refused(t, "a release never staged", err, "no such release")
	_, err = h.Approve("../../etc", f.pass.Approve(ch))
	refused(t, "a path", err, "no such release")

	// the staged files are looked at again: a binary that is not the signed one is not approved
	bin := filepath.Join(h.stages(), stagePrefix+o.rel.ID, fileBinary)
	os.Rename(bin, bin+".aside")
	write(t, bin, "#!/bin/sh\n", 0o755)
	_, err = h.Approve(o.rel.ID, f.pass.Approve(ch))
	refused(t, "another binary", err, "not the one the release was signed for")
	os.Rename(bin+".aside", bin)

	good := f.pass.Approve(ch)
	f.clock.forward(trust.ApprovalLifetime)
	_, err = h.Approve(o.rel.ID, good)
	refused(t, "an expired one", err, trust.ErrExpired.Error())
	f.clock.forward(-trust.ApprovalLifetime)
	if st, err := h.Approve(o.rel.ID, good); err != nil || st.State != StateApproved {
		t.Fatalf("%+v %v", st, err)
	}
	if st, err := h.Approve(o.rel.ID, good); err != nil || st.State != StateApproved {
		t.Errorf("the same approval sent twice, its answer lost: %+v %v", st, err)
	}
}

func TestAnApprovalIsUsedOnce(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	h := f.hosts[0].host
	starts := 0
	h.Start = func(context.Context, string, string) error { starts++; return nil }
	older := f.offer(f.clock.now().Add(-time.Minute))
	o := f.offer(f.clock.now())
	good := f.pass.Approve(trust.Challenge(o.stmt))
	if err := f.stage(h, o); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Approve(o.rel.ID, good); err != nil {
		t.Fatal(err)
	}
	// withdrawn, and everything played back
	if err := h.Withdraw(o.rel.ID); err != nil {
		t.Fatal(err)
	}
	refused(t, "replayed", f.stage(h, o), "used once")
	refused(t, "an older one kept back", f.stage(h, older), "used once")

	f.clock.forward(2 * time.Second)
	n := f.offer(f.clock.now())
	if err := f.stage(h, n); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Approve(n.rel.ID, f.pass.Approve(trust.Challenge(n.stmt))); err != nil {
		t.Fatal(err)
	}
	f.clock.forward(InstallWindow)
	_, err := h.Install(t.Context(), n.rel.ID)
	refused(t, "installed too late", err, "ask again")
	f.clock.forward(-InstallWindow)
	for range 2 {
		if _, err := h.Install(t.Context(), n.rel.ID); err != nil {
			t.Fatal(err)
		}
	}
	if starts != 1 {
		t.Errorf("started %d times", starts)
	}
	refused(t, "withdrawn once started", h.Withdraw(n.rel.ID), "was started")
	f.clock.forward(2 * startGrace)
	if st, err := h.Install(t.Context(), n.rel.ID); err != nil || st.State != StateDied || starts != 1 {
		t.Errorf("an install that died is not started again: %+v %v, %d starts", st, err, starts)
	}
}

func TestWhatChangedBetweenApprovalAndInstall(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(f *fleet, s *sandbox)
		want   string
	}{
		"the passkey was unpinned": {func(f *fleet, s *sandbox) {
			pub, _ := os.ReadFile(f.sshKey + ".pub")
			f.pin(s, string(pub)+f.signer.Public().Line()+"\n")
		}, trust.ErrUnknownPasskey.Error()},
		"deployed with the token meanwhile": {func(f *fleet, s *sandbox) {
			write(f.t, s.host.ManifestPath+".sig", string(f.tokenSign(oldManifest, f.clock.now().Add(time.Minute))), 0o644)
		}, "not newer than the one in use"},
	} {
		f := newFleet(t)
		s := f.hosts[0]
		o := f.offer(f.clock.now())
		if err := f.stage(s.host, o); err != nil {
			t.Fatal(err)
		}
		if _, err := s.host.Approve(o.rel.ID, f.pass.Approve(trust.Challenge(o.stmt))); err != nil {
			t.Fatal(err)
		}
		c.change(f, s)
		_, err := s.host.Install(t.Context(), o.rel.ID)
		refused(t, name, err, c.want)
	}
}

func TestStagingTakesOnlyWhatTheWorkstationSigned(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	h := f.hosts[0].host
	o := f.offer(f.clock.now())
	stage := func(stmt, sig []byte, man string) error {
		_, err := h.Stage(StageRequest{Statement: stmt, ReleaseSig: sig, Manifest: []byte(man)})
		return err
	}
	refused(t, "unsigned", stage(o.stmt, nil, newManifest), trust.ErrNoReleaseSig.Error())
	refused(t, "another statement's signature", stage(f.offer(f.clock.now()).stmt, o.sig, newManifest), trust.ErrNoReleaseSig.Error())
	elsewhere := o.rel
	elsewhere.Hosts = []string{"b", "c"}
	esig, _ := f.signer.Sign(elsewhere.Bytes())
	refused(t, "signed for other hosts", stage(elsewhere.Bytes(), esig, newManifest), "is signed for b, c, not for a")
	elsewhere.Hosts = nil
	esig, _ = f.signer.Sign(elsewhere.Bytes())
	refused(t, "signed for no host", stage(elsewhere.Bytes(), esig, newManifest), "must name its hosts")
	refused(t, "another manifest", stage(o.stmt, o.sig, oldManifest), "not the one the release was signed for")
	old := f.offer(f.clock.now().Add(-time.Hour))
	refused(t, "expired", stage(old.stmt, old.sig, newManifest), trust.ErrExpired.Error())
	if err := stage(o.stmt, o.sig, newManifest); err != nil {
		t.Fatal(err)
	}
	refused(t, "another binary", h.TakeBinary(o.rel.ID, strings.NewReader("#!/bin/sh\n")), "not the one the release was signed for")
	_, err := h.Approve(o.rel.ID, f.pass.Approve(trust.Challenge(o.stmt)))
	refused(t, "approved without its binary", err, "no such file")
	if err := f.stage(h, o); err != nil {
		t.Fatal(err)
	}
	// asked again: the binary is there already, and the release before it is gone
	n := f.offer(f.clock.now())
	rep, err := h.Stage(StageRequest{Statement: n.stmt, ReleaseSig: n.sig, Manifest: []byte(newManifest)})
	if err != nil || rep.NeedBinary {
		t.Errorf("%+v %v", rep, err)
	}
	if _, err := h.Status(o.rel.ID); err == nil {
		t.Error("the release it replaces is still staged")
	}
	f.hosts[0].read("")
	if f.hosts[0].current() != "old1" {
		t.Error("staging changed what runs")
	}
}

func TestThePage(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	o := f.offer(f.clock.now())
	req := Request{Page: strings.Repeat("ab", 16), Statement: o.stmt, ReleaseSig: o.sig,
		Commits: []string{"abc <script>alert(1)</script>", "def \u202egnp.exe"}, Changes: "-old\n+new\n", Source: []string{"hermes: x"}}
	if _, err := f.page.Ask(t.Context(), Request{Page: req.Page, Statement: o.stmt}); err == nil {
		t.Error("a request the workstation did not sign")
	}
	if _, err := f.page.Ask(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	path := "/r/" + req.Page
	w := f.browse(http.MethodGet, path, nil)
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(body, "<script>alert") || strings.Contains(body, "\u202e") || !strings.Contains(body, `<span class="del">-old</span>`) {
		t.Errorf("%d %s", w.Code, body)
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe") {
		t.Errorf("csp %q", csp)
	}
	if m := statementRE.FindStringSubmatch(body); m == nil || html.UnescapeString(m[1]) != string(o.stmt) {
		t.Error("the page's statement is not the signed one, byte for byte")
	}
	for name, change := range map[string]func(r *http.Request){
		"another host name":  func(r *http.Request) { r.Host = "100.64.0.1:8422" },
		"another origin":     func(r *http.Request) { r.Header.Set("Origin", "https://evil.example.org") },
		"no origin":          func(r *http.Request) { r.Header.Del("Origin") },
		"a form's own type":  func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		"an unknown request": func(r *http.Request) { r.URL.Path = "/r/" + strings.Repeat("cd", 16) + "/reject" },
	} {
		r := httptest.NewRequest(http.MethodPost, "https://"+site+path+"/reject", strings.NewReader("{}"))
		r.Header.Set("Origin", "https://"+site)
		r.Header.Set("Content-Type", "application/json")
		change(r)
		w := httptest.NewRecorder()
		f.page.Handler().ServeHTTP(w, r)
		if w.Code == http.StatusOK {
			t.Errorf("%s: accepted", name)
		}
	}
	wrong := *f.pass
	wrong.Flags = 0x01
	if w := f.browse(http.MethodPost, path+"/approve", wrong.Approve(trust.Challenge(o.stmt))); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "PIN") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if st, _ := f.page.Status(req.Page); st.State != RequestWaiting {
		t.Errorf("a refused approval leaves it waiting: %+v", st)
	}
	f.clock.forward(trust.ApprovalLifetime - deliveryMargin)
	if w := f.browse(http.MethodPost, path+"/approve", f.pass.Approve(trust.Challenge(o.stmt))); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "too late") {
		t.Errorf("approved with no time left to reach the hosts: %d %s", w.Code, w.Body)
	}
	if w := f.browse(http.MethodPost, path+"/reject", map[string]string{}); w.Code != http.StatusOK {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := f.browse(http.MethodPost, path+"/approve", f.pass.Approve(trust.Challenge(o.stmt))); w.Code != http.StatusConflict {
		t.Errorf("approved after it was rejected: %d", w.Code)
	}
	if w := f.browse(http.MethodGet, "/v1/release/request/"+req.Page, nil); w.Code != http.StatusNotFound {
		t.Errorf("the API is not on the page's port: %d", w.Code)
	}
}

func TestMakingAPasskeyOnThePage(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	if w := f.browse(http.MethodGet, "/passkey", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), site) {
		t.Errorf("%d", w.Code)
	}
	p := trusttest.New(site)
	w := f.browse(http.MethodPost, "/passkey/line", map[string]any{"authenticator_data": p.Attested(-50), "comment": "my phone\n"})
	var got struct{ Line, Fingerprint string }
	json.Unmarshal(w.Body.Bytes(), &got)
	k, err := trust.ParsePasskey(got.Line)
	if err != nil || k.Fingerprint() != p.Public().Fingerprint() || k.Comment != "my-phone" || got.Fingerprint != k.Fingerprint() {
		t.Errorf("%d %+v %v", w.Code, got, err)
	}
	if w := f.browse(http.MethodPost, "/passkey/line", map[string]any{"authenticator_data": p.Attested(-7)}); w.Code != http.StatusBadRequest {
		t.Errorf("an ES256 passkey: %d", w.Code)
	}
}

// A page that moves to another name keeps the old name's passkey pinned while the release it approved is in use. It approves nothing new.
func TestAPasskeyOfAnotherSiteApprovesNothing(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	old := trusttest.New("old.example.net")
	f.pin(f.hosts[0], f.keys()+old.Public().Line()+"\n")
	h := f.hosts[0].host
	o := f.offer(f.clock.now())
	if err := f.stage(h, o); err != nil {
		t.Fatal(err)
	}
	_, err := h.Approve(o.rel.ID, old.Approve(trust.Challenge(o.stmt)))
	refused(t, "approved on the old name", err, trust.ErrUnknownPasskey.Error())
}

func TestAnInstallThatMayHaveStartedCountsAsStarted(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	s := f.hosts[0]
	s.host.Start = func(ctx context.Context, id, stage string) error {
		if err := s.start(ctx, id, stage); err != nil {
			return err
		}
		return fmt.Errorf("%w: no answer", errMayRun)
	}
	var out bytes.Buffer
	go f.owner(true)
	if err := f.deploy(&out).Run(t.Context()); err != nil || s.current() != "new2" {
		t.Errorf("%v, runs %s\n%s", err, s.current(), out.String())
	}
	// one that certainly did not start leaves the host as it was, and can be withdrawn
	g := newFleet(t)
	g.hosts[0].host.Start = func(context.Context, string, string) error { return errors.New("no user manager") }
	go g.owner(true)
	if err := g.deploy(&out).Run(t.Context()); err == nil || !strings.Contains(out.String(), "nothing was changed: no user manager") {
		t.Errorf("%v\n%s", err, out.String())
	}
	g.hosts[0].unchanged(t)
}

func TestSystemdRunSaysWhenItDoesNotKnow(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	write(t, filepath.Join(bin, "systemd-run"), "#!/bin/sh\nexec sleep 5\n", 0o755)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := SystemdRun(ctx, "x", bin); !errors.Is(err, errMayRun) {
		t.Errorf("cut off: %v", err)
	}
	write(t, filepath.Join(bin, "systemd-run"), "#!/bin/sh\necho no bus >&2\nexit 1\n", 0o755)
	if err := SystemdRun(t.Context(), "x", bin); err == nil || errors.Is(err, errMayRun) || !strings.Contains(err.Error(), "no bus") {
		t.Errorf("refused: %v", err)
	}
}

func TestAnInstallThatEndsWhileItIsLookedAt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := &Host{}
	write(t, filepath.Join(dir, fileApproved), time.Now().UTC().Format(time.RFC3339), 0o600)
	write(t, filepath.Join(dir, fileStarted), time.Now().UTC().Format(time.RFC3339), 0o600)
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "install.pid"), fmt.Sprint(cmd.Process.Pid), 0o600)
	if st := h.statusOf(dir); st.State != StateDied {
		t.Errorf("gone without a status: %+v", st)
	}
	write(t, filepath.Join(dir, "install.rc"), "0\n", 0o600)
	if st := h.statusOf(dir); st.State != StateDone || st.RC != 0 {
		t.Errorf("gone with one: %+v", st)
	}
}

func (f *fleet) lastTold() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.told) == 0 {
		return ""
	}
	return f.told[len(f.told)-1]
}

func TestTheOwnerIsToldWhenAHostRefusesTheApproval(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	pub, _ := os.ReadFile(f.sshKey + ".pub")
	f.pin(f.hosts[1], string(pub)+trusttest.New(site).Public().Line()+"\n"+f.signer.Public().Line()+"\n")
	var out bytes.Buffer
	go f.owner(true)
	d := f.deploy(&out)
	d.Settle = 30 * time.Second // every host answers, however busy this machine is
	if err := d.Run(t.Context()); !errors.Is(err, ErrNothingChanged) {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if last := f.lastTold(); !strings.Contains(last, "b refuses the approval") || !strings.Contains(last, "Nothing was changed on any host") {
		t.Errorf("told %q", last)
	}
	for _, s := range f.hosts {
		s.unchanged(t)
	}
}

func TestAnInterruptionWhileTheCanaryStarts(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	s := f.hosts[0]
	ctx, cancel := context.WithCancel(t.Context())
	s.host.Start = func(c context.Context, id, stage string) error {
		cancel()
		time.Sleep(100 * time.Millisecond) // its answer is cut off
		return s.start(c, id, stage)
	}
	var out bytes.Buffer
	go f.owner(true)
	if err := f.deploy(&out).Run(ctx); err == nil {
		t.Fatal("no error")
	}
	if last := f.lastTold(); !strings.Contains(last, "its install was started and goes on there") {
		t.Errorf("told %q\n%s", last, out.String())
	}
	stage, _ := filepath.Glob(filepath.Join(s.host.stages(), stagePrefix+"*"))
	for i := 0; len(stage) == 1 && s.host.statusOf(stage[0]).State != StateDone && i < 400; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if s.current() != "new2" {
		t.Errorf("the canary runs %s", s.current())
	}
	f.hosts[1].unchanged(t)
}

func TestAResultThatCannotBeSentIsTriedOnce(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	tries := 0
	f.notify = func(_, link string) error {
		if link == "" {
			tries++
			return errors.New("no notifier")
		}
		return nil
	}
	var out bytes.Buffer
	go f.owner(true)
	if err := f.deploy(&out).Run(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if tries != 1 || !strings.Contains(out.String(), "the result could not be sent") {
		t.Errorf("%d tries\n%s", tries, out.String())
	}
}

// A page host whose answer is lost has the request all the same: an approval there counts, and nothing is left on the page when the deploy ends.
func TestAPageWhoseAnswerIsLost(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	d := f.deploy(&bytes.Buffer{})
	lost := http.NewServeMux()
	f.page.Routes(lost, func(h http.HandlerFunc) http.HandlerFunc { return h })
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/release/request" {
			n++
			lost.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		lost.ServeHTTP(w, r)
	}))
	defer srv.Close()
	d.Pages = []Target{{"a", srv.URL}}
	if err := d.Run(t.Context()); !errors.Is(err, ErrNothingChanged) || n == 0 {
		t.Fatalf("%v", err)
	}
	link := <-f.link
	if w := f.browse(http.MethodGet, strings.TrimPrefix(link, "https://"+site), nil); w.Code != http.StatusNotFound {
		t.Errorf("the page still offers it: %d", w.Code)
	}
}

// hang is a page host that takes connections and never answers, as one that is off does.
func hang(t *testing.T) Target {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") // nothing accepts: a connection waits in the backlog
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return Target{"off", "http://" + ln.Addr().String()}
}

func TestAPageHostThatHangsHoldsNothingUp(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	d := f.deploy(&bytes.Buffer{})
	d.askFor, d.tellFor = time.Second, 2*time.Second
	if err := d.sign(d.Targets); err != nil {
		t.Fatal(err)
	}
	live, off := d.Pages[0], hang(t)
	d.Pages = []Target{off, live}
	at := make(chan time.Time, 1)
	go func() { f.owner(true); at <- time.Now() }()
	if _, err := d.ask(t.Context(), d.Targets, map[string]StageReply{}, nil); err != nil {
		t.Fatal(err)
	}
	seen := time.Now()
	if late := seen.Sub(<-at); late > 2*d.askFor {
		t.Errorf("the approval was seen %s later", late)
	}
	d.tidying.Wait()

	// the result reaches the owner through the page that works
	d.tell(true, "Installed on a.")
	if last := f.lastTold(); !strings.Contains(last, "Installed on a.") {
		t.Errorf("told %q", last)
	}

	// an interruption takes the request off the page that works
	d = f.deploy(&bytes.Buffer{})
	d.askFor, d.tellFor = time.Second, 2*time.Second
	d.Pages = []Target{off, live}
	ctx, cancel := context.WithCancel(t.Context())
	var link string
	go func() { link = <-f.link; time.Sleep(200 * time.Millisecond); cancel() }()
	if err := d.Run(ctx); !errors.Is(err, ErrNothingChanged) {
		t.Fatalf("%v", err)
	}
	if w := f.browse(http.MethodGet, strings.TrimPrefix(link, "https://"+site), nil); w.Code != http.StatusNotFound {
		t.Errorf("the page still offers it: %d", w.Code)
	}
}

func TestAnInstallNotSeenToEndIsNotCalledFailed(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	for i, s := range f.hosts {
		s.host.Start = func(_ context.Context, _, stage string) error {
			if i == 1 {
				return nil // it takes its time
			}
			return os.WriteFile(filepath.Join(stage, "install.rc"), []byte("0\n"), 0o600)
		}
	}
	var out bytes.Buffer
	go f.owner(true)
	d := f.deploy(&out)
	d.InstallWait = 300 * time.Millisecond
	if err := d.Run(t.Context()); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if last := f.lastTold(); !strings.Contains(last, "Installed on a, c. Still installing on b.") || strings.Contains(out.String(), "NOT installed") {
		t.Errorf("told %q\n%s", last, out.String())
	}
}
