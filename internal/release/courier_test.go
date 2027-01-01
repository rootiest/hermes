// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
	"git.rootiest.dev/rootiest/hermes/internal/trust/trusttest"
)

const haosOld = `version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness}
  b: {tailnet: 100.64.0.2, role: worker}
  c: {tailnet: 100.64.0.3, role: worker}
  t: {tailnet: 100.64.0.9, role: standalone, platform: haos, heartbeat_port: 8098}
devices:
  desk: {tailnet: 100.64.0.7}
services: {}
release: {site: hermes.example.org, hosts: [a], from: [desk], couriers: [a, b]}
`

const haosNew = haosOld + "tooling_images: [restic-backup]\n"

// haosFleet is the fleet with a Home Assistant OS host, t, whose Supervisor is a stub, and a and b as its couriers.
type haosFleet struct {
	*fleet
	t     *sandbox
	carry map[string]*Courier
	down  map[string]bool // hosts that do not answer
	sent  []string        // what was asked of t over SSH, and by whom
	cut   error           // t cannot be reached
}

func newHAOSFleet(t *testing.T) *haosFleet {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq")
	}
	f := &haosFleet{fleet: newFleet(t), carry: map[string]*Courier{}, down: map[string]bool{}}
	old := f.tokenSign(haosOld, time.Now().Add(-time.Hour))
	install := func(s *sandbox) {
		write(t, filepath.Join(s.home, ".config/hermes/manifest.yaml"), haosOld, 0o600)
		write(t, filepath.Join(s.home, ".config/hermes/manifest.yaml.sig"), string(old), 0o644)
	}
	home := filepath.Join(f.dir, "t")
	f.t = &sandbox{name: "t", home: home}
	root := filepath.Join(home, ".local/share/hermes")
	for _, s := range append(f.hosts, f.t) {
		install(s)
	}
	f.pin(f.t, f.keys())
	b, _ := os.ReadFile(binary(t, "old1"))
	write(t, filepath.Join(root, "releases/old1/hermes"), string(b), 0o755)
	os.Symlink("releases/old1", filepath.Join(root, "current"))
	write(t, filepath.Join(home, "sup"), "old1", 0o644)
	write(t, filepath.Join(home, "addon/config.yaml"), "version: \"old1\"\n", 0o644)
	write(t, filepath.Join(home, "bin/ha"), `#!/bin/sh
echo "$*" >> "$HAOS_HOME/ha.log"
case "$1 $2" in
  "apps info") printf '{"data":{"version":"%s","state":"started"}}\n' "$(cat "$HAOS_HOME/sup")" ;;
  "apps update") sed -n 's/^version: "\(.*\)"$/\1/p' "$HAOS_ADDON_DIR/config.yaml" > "$HAOS_HOME/sup" ;;
esac
`, 0o755)
	write(t, filepath.Join(home, "bin/curl"), `#!/bin/sh
v=$(cat "$HAOS_HOME/sup")
[ -f "$HAOS_HOME/sick" ] && [ "$v" = new2 ] && exit 7
printf '{\n  "ok": true,\n  "version": "%s",\n  "manifest": "%s"\n}\n' "$v" "$(sha256sum "$HAOS_HOME/.config/hermes/manifest.yaml" | cut -c1-12)"
`, 0o755)
	f.t.host = &Host{Self: "t", Version: "old1", Platform: here, Site: site, Root: root, ManifestPath: filepath.Join(home, ".config/hermes/manifest.yaml"),
		KeysPath: filepath.Join(home, ".config/hermes/owner.keys"), Now: f.clock.now, Start: func(_ context.Context, _, stage string) error {
			cmd := exec.Command("bash", filepath.Join(stage, "run-install.sh"), "start")
			cmd.Env = append(os.Environ(), "HERMES_HAOS=1", "HAOS_HOME="+home, "HAOS_ADDON_DIR="+filepath.Join(home, "addon"), "HAOS_BIN_DIR="+filepath.Join(home, "usrbin"), "HA="+home+"/bin/ha", "CURL="+home+"/bin/curl", "HEALTH_WAIT=3")
			return cmd.Run()
		}}
	m, err := manifest.Parse(strings.NewReader(haosNew))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range f.hosts[:2] {
		s.host.CanCarry = func() error { return nil }
		f.carry[s.name] = &Courier{Self: s.name, Manifest: m, Root: s.host.Root, ManifestPath: s.host.ManifestPath, Now: f.clock.now, Poll: 50 * time.Millisecond,
			Health: f.health, Notify: f.page.Notify, Send: func(ctx context.Context, host, command string, in io.Reader) (Reply, error) {
				f.sent = append(f.sent, s.name+" "+command)
				if f.cut != nil {
					return Reply{}, f.cut
				}
				return f.t.host.Receive(ctx, command, in), nil
			}}
	}
	return f
}

// health is what each host's daemon would say.
func (f *haosFleet) health(_ context.Context, url string) (Running, error) {
	for i, addr := range []string{"100.64.0.1:8421", "100.64.0.2:8421", "100.64.0.3:8421", "100.64.0.9:8098"} {
		if !strings.Contains(url, addr) {
			continue
		}
		s := append(f.hosts, f.t)[i]
		if f.down[s.name] {
			return Running{}, errors.New("down")
		}
		v := s.current()
		if s == f.t {
			v = strings.TrimSpace(s.read("sup"))
		}
		return Running{OK: true, Version: v, Manifest: trustSum12(s.read(".config/hermes/manifest.yaml"))}, nil
	}
	return Running{}, errors.New("no such host: " + url)
}

func trustSum12(s string) string {
	return targetOf([]kept{{parcel: Parcel{Manifest: []byte(s)}}}).manifest
}

// roll deploys the new release with a passkey to a, b and c, for t to follow.
func (f *haosFleet) roll(t *testing.T, manifestOnly bool, change func(*Deploy)) string {
	t.Helper()
	var out bytes.Buffer
	d := f.deploy(&out)
	d.Manifest, d.Couriers, d.Carry, d.Whole = []byte(haosNew), []string{"a", "b"}, Carry{Hosts: []string{"t"}, Platform: here}, true
	if manifestOnly {
		d.Version, d.Binaries, d.Carry.Platform = "manifest-x", nil, ""
	}
	if change != nil {
		change(d)
	}
	go f.owner(true)
	if err := d.Run(t.Context()); err != nil && change == nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	return out.String()
}

func (f *haosFleet) keptBy(name string) int {
	dirs, _ := filepath.Glob(filepath.Join(f.carry[name].Root, "carry", "[0-9]*"))
	return len(dirs)
}

func TestACourierPassesAReleaseOnOnceEveryHostRunsIt(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	out := f.roll(t, false, nil)
	if !strings.Contains(out, "t gets it from a or b once every other host runs it") {
		t.Errorf("%s", out)
	}
	if len(f.told) != 1 || !strings.Contains(f.told[0], "Approve") {
		t.Errorf("told before t had it: %q", f.told)
	}
	// one host is not there yet: nothing goes to t
	f.down["c"] = true
	f.carry["a"].Tick(t.Context())
	if len(f.sent) != 0 || f.t.current() != "old1" {
		t.Fatalf("passed on before every host had it: %q", f.sent)
	}
	delete(f.down, "c")
	f.carry["b"].Tick(t.Context()) // the second courier leaves it to the first
	if len(f.sent) != 0 {
		t.Fatalf("%q", f.sent)
	}
	f.clock.forward(3 * time.Hour) // long after the approval's ten minutes
	f.carry["a"].Tick(t.Context())
	if f.t.current() != "new2" || strings.TrimSpace(f.t.read("sup")) != "new2" || f.t.read(".config/hermes/manifest.yaml") != haosNew {
		t.Fatalf("t runs %s, asked %q, told %q", f.t.current(), f.sent, f.told)
	}
	if last := f.lastTold(); !strings.Contains(last, "Deploy new2 is done: Installed on a, b, c, t.") {
		t.Errorf("told %q", last)
	}
	n, told := len(f.sent), len(f.told)
	f.carry["a"].Tick(t.Context())
	f.carry["b"].Tick(t.Context())
	if f.keptBy("a")+f.keptBy("b") != 0 || len(f.sent) != n || len(f.told) != told {
		t.Errorf("still kept: %d %d; asked %q; told %q", f.keptBy("a"), f.keptBy("b"), f.sent, f.told)
	}
}

func TestTheNextCourierStepsIn(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, true, nil)
	f.carry["b"].Tick(t.Context()) // sees that every host has it
	f.down["a"] = true             // and a goes away afterwards
	f.clock.forward(courierStep - time.Minute)
	f.carry["b"].Tick(t.Context())
	if len(f.sent) != 0 {
		t.Fatalf("too early: %q", f.sent)
	}
	f.clock.forward(2 * time.Minute)
	f.carry["b"].Tick(t.Context())
	if f.t.read(".config/hermes/manifest.yaml") != haosNew || f.t.current() != "old1" || !strings.Contains(f.lastTold(), "is done: Installed on a, b, c, t.") {
		t.Errorf("t runs %s; told %q", f.t.current(), f.told)
	}
	delete(f.down, "a") // back, it finds that t has the release, and says nothing more
	told := len(f.told)
	f.carry["a"].Tick(t.Context())
	f.clock.forward(courierStep)
	f.carry["a"].Tick(t.Context())
	f.clock.forward(courierStep)
	f.carry["a"].Tick(t.Context())
	if len(f.told) > told+1 || f.keptBy("a") != 0 {
		t.Errorf("kept %d, told %q", f.keptBy("a"), f.told[told:])
	}
}

func TestTheNextCourierStepsInForOneThatCannotReachIt(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, true, nil)
	f.cut = errors.New("no route")
	f.carry["a"].Tick(t.Context())
	f.carry["b"].Tick(t.Context())
	f.clock.forward(courierStep + time.Minute)
	f.cut = nil // for b
	f.carry["b"].Tick(t.Context())
	f.carry["a"].Tick(t.Context())
	if len(f.told) != 2 || !strings.Contains(f.told[1], "is done") || f.keptBy("a")+f.keptBy("b") != 0 {
		t.Errorf("told %q", f.told)
	}
}

func TestAHostThatHasItAlreadyEndsTheDeployToo(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, true, nil)
	write(t, filepath.Join(f.t.home, ".config/hermes/manifest.yaml"), haosNew, 0o600)
	f.down["c"] = true
	f.carry["a"].Tick(t.Context())
	if len(f.told) != 1 {
		t.Fatalf("told before every host had it: %q", f.told)
	}
	delete(f.down, "c")
	f.carry["b"].Tick(t.Context())
	f.carry["a"].Tick(t.Context())
	if len(f.told) != 2 || !strings.Contains(f.told[1], "is done") || len(f.sent) != 0 {
		t.Errorf("told %q, asked %q", f.told, f.sent)
	}
}

func TestTheResultIsToldAgainWhenNobodyTookIt(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, true, nil)
	f.notify = func(string, string) error { return errors.New("no notifier") }
	f.carry["a"].Tick(t.Context())
	f.notify = nil
	f.carry["a"].Tick(t.Context())
	f.carry["a"].Tick(t.Context())
	if len(f.told) != 2 || !strings.Contains(f.told[1], "is done") || f.keptBy("a") != 0 {
		t.Errorf("told %q", f.told)
	}
}

func TestADeployThatFailsIsToldOnce(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	write(t, filepath.Join(f.hosts[2].home, "sick"), "", 0o644) // c rolls back
	f.roll(t, false, func(*Deploy) {})
	if len(f.told) != 2 || !strings.Contains(f.told[1], "did not finish: Installed on a, b.") {
		t.Fatalf("told %q", f.told)
	}
	f.clock.forward(2 * courierLate)
	f.carry["a"].Tick(t.Context())
	f.carry["b"].Tick(t.Context())
	if len(f.told) != 2 || len(f.sent) != 0 {
		t.Errorf("told %q, asked %q", f.told, f.sent)
	}
}

func TestADeployToSomeHostsIsToldByTheWorkstation(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, true, func(d *Deploy) { d.Whole = false })
	if len(f.told) != 2 || !strings.Contains(f.told[1], "is done") {
		t.Errorf("told %q", f.told)
	}
}

func TestTheResultFollowsTheChannelsOfTheRequest(t *testing.T) {
	c := &Courier{Manifest: &manifest.Manifest{Release: &manifest.Release{Channels: map[string]string{"app": "r-app", "email": "r-email"}, Notify: []string{"app"}}}}
	var routes []string
	c.Notify = func(_ context.Context, n Note) error { routes = append(routes, n.Route); return nil }
	for _, via := range [][]string{nil, {"email"}, {"gone"}} {
		c.done(t.Context(), kept{carry: Carry{Notify: via}})
	}
	if got := strings.Join(routes, " "); got != "r-app r-email r-app" {
		t.Error(got)
	}
}

func TestAHostThatStaysAwayIsReportedOnce(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, true, nil)
	f.cut = errors.New("over SSH: no route")
	told := len(f.told)
	f.carry["a"].Tick(t.Context())
	if len(f.told) != told {
		t.Errorf("told at once: %q", f.told)
	}
	f.clock.forward(courierLate)
	for range 2 {
		f.carry["a"].Tick(t.Context())
		f.carry["b"].Tick(t.Context())
	}
	if len(f.told) != told+1 || !strings.Contains(f.lastTold(), "manifest-x did not finish: t does not have it yet") || !strings.Contains(f.lastTold(), "no route") {
		t.Errorf("told %q", f.told[told:])
	}
	f.cut = nil // back again
	f.carry["a"].Tick(t.Context())
	if f.t.read(".config/hermes/manifest.yaml") != haosNew {
		t.Error("it did not get the release when it was back")
	}
}

func TestAFailedInstallThereIsNotTriedAgain(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, false, nil)
	write(t, filepath.Join(f.t.home, "sick"), "", 0o644)
	f.carry["a"].Tick(t.Context())
	if f.t.read(".config/hermes/manifest.yaml") != haosOld || !strings.Contains(f.lastTold(), "new2 did not finish: t did not take it: its install failed") || f.keptBy("a") != 0 {
		t.Errorf("kept %d, told %q", f.keptBy("a"), f.told)
	}
	n, told := len(f.sent), len(f.told)
	f.clock.forward(courierStep + time.Minute)
	f.carry["a"].Tick(t.Context())
	f.carry["b"].Tick(t.Context())
	for _, s := range f.sent[n:] {
		if strings.HasSuffix(s, "install") {
			t.Errorf("tried again: %q", f.sent[n:])
		}
	}
	if len(f.told) != told {
		t.Errorf("told twice: %q", f.told[told:])
	}
}

func TestAManifestAfterAReleaseKeepsBoth(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, false, nil)
	f.clock.forward(time.Minute)
	last := haosNew + "# later\n"
	f.roll(t, true, func(d *Deploy) { d.Manifest = []byte(last) })
	if f.keptBy("a") != 2 {
		t.Fatalf("a keeps %d", f.keptBy("a"))
	}
	f.carry["a"].Tick(t.Context())
	if f.t.current() != "new2" || f.t.read(".config/hermes/manifest.yaml") != last {
		t.Errorf("t runs %s; told %q", f.t.current(), f.told)
	}
}

func TestAManifestDoesNotWaitForAReleaseThatFailed(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	write(t, filepath.Join(f.hosts[0].home, "sick"), "", 0o644)
	f.roll(t, false, func(*Deploy) {}) // ends at the canary a, which has started it; it is taken back from b
	f.clock.forward(2 * courierLate)
	f.carry["a"].Tick(t.Context())
	f.clock.forward(-2 * courierLate) // the installer goes by the real clock
	if f.keptBy("a") != 1 || f.keptBy("b") != 0 || len(f.sent) != 0 || len(f.told) != 2 {
		t.Fatalf("a keeps %d, b keeps %d, asked %q, told %q", f.keptBy("a"), f.keptBy("b"), f.sent, f.told)
	}
	f.clock.forward(time.Minute)
	last := haosNew + "# later\n"
	f.roll(t, true, func(d *Deploy) { d.Manifest = []byte(last) })
	f.carry["a"].Tick(t.Context())
	if f.t.current() != "old1" || f.t.read(".config/hermes/manifest.yaml") != last || f.keptBy("a") != 0 {
		t.Errorf("t runs %s, a keeps %d; told %q", f.t.current(), f.keptBy("a"), f.told)
	}
}

func TestAHardwareTokenDeployEndsTheErrand(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.roll(t, true, nil)
	write(t, f.hosts[0].host.ManifestPath+".sig", string(f.tokenSign(haosNew, time.Now().Add(time.Minute))), 0o644)
	f.carry["a"].Tick(t.Context())
	if len(f.sent) != 0 || f.keptBy("a") != 0 {
		t.Errorf("asked %q, kept %d", f.sent, f.keptBy("a"))
	}
}

func TestWithoutACourierTheHostIsSkipped(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	f.hosts[0].host.CanCarry = func() error { return errors.New("it has no courier key yet") }
	f.hosts[1].host.CanCarry = nil
	out := f.roll(t, true, nil)
	if !strings.Contains(out, "t: no courier passes the release on (a: it has no courier key yet; b: the manifest it runs does not name it") || strings.Contains(out, "gets it from") {
		t.Errorf("%s", out)
	}
	if f.keptBy("a")+f.keptBy("b") != 0 {
		t.Error("something is kept all the same")
	}
}

func TestARejectedReleaseIsNotKept(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	var out bytes.Buffer
	d := f.deploy(&out)
	d.Manifest, d.Couriers, d.Carry = []byte(haosNew), []string{"a"}, Carry{Hosts: []string{"t"}, Platform: here}
	go f.owner(false)
	if err := d.Run(t.Context()); !errors.Is(err, ErrNothingChanged) || f.keptBy("a") != 0 {
		t.Errorf("%v, kept %d", err, f.keptBy("a"))
	}
}

// What a courier brings is checked where it arrives: the courier may be anybody's by now.
func TestReceiveTrustsNoCourier(t *testing.T) {
	t.Parallel()
	f := newHAOSFleet(t)
	sum, _ := trust.FileSHA512(binary(t, "new2"))
	bin, _ := os.ReadFile(binary(t, "new2"))
	type parcel struct {
		hosts []string
		made  time.Time
		pass  *trusttest.Passkey
		token bool
		man   string
		bin   []byte
		cut   bool
		unrel bool // without the release key's signature
	}
	try := func(change func(*parcel)) Reply {
		t.Helper()
		p := parcel{hosts: []string{"a", "t"}, made: time.Now().Add(-time.Minute), pass: f.pass, man: haosNew, bin: bin}
		change(&p)
		rel := trust.NewRelease("new2", []byte(haosNew), map[string]string{here: sum}, p.made, trust.ApprovalLifetime)
		rel.Hosts = p.hosts
		s := trust.SignedRelease{Statement: rel.Bytes(), Release: rel}
		if !p.unrel {
			s.ReleaseSig, _ = f.signer.Sign(s.Statement)
		}
		a := p.pass.Approve(trust.Challenge(s.Statement))
		s.Approval = &a
		sig, err := s.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if p.token {
			sig = f.tokenSign(haosNew, p.made)
		}
		line, _ := json.Marshal(Parcel{Signed: sig, Manifest: []byte(p.man)})
		body := append(append(line, '\n'), p.bin...)
		if p.cut {
			body = body[:len(line)/2]
		}
		return f.t.host.Receive(t.Context(), "install", bytes.NewReader(body))
	}
	for what, c := range map[string]struct {
		change func(*parcel)
		want   string
	}{
		"another host's":          {func(p *parcel) { p.hosts = []string{"a"} }, "not for t"},
		"another passkey's":       {func(p *parcel) { p.pass = trusttest.New(site) }, "passkey this host pins"},
		"without the release key": {func(p *parcel) { p.unrel = true }, "release key"},
		"the token's":             {func(p *parcel) { p.token = true }, "not approved with a passkey"},
		"another manifest":        {func(p *parcel) { p.man += "# more\n" }, "another manifest"},
		"another binary":          {func(p *parcel) { p.bin = append([]byte("x"), bin...) }, "not the one the release was signed for"},
		"a cut binary":            {func(p *parcel) { p.bin = bin[:1000] }, "not the one the release was signed for"},
		"a cut parcel":            {func(p *parcel) { p.cut = true }, "did not arrive whole"},
		"older than what runs":    {func(p *parcel) { p.made = time.Now().Add(-2 * time.Hour) }, "not newer than the one in use"},
		"from the future":         {func(p *parcel) { p.made = time.Now().Add(48 * time.Hour) }, "in the future"},
	} {
		if rep := try(c.change); !strings.Contains(rep.Error, c.want) || rep.Code < 400 || rep.Code >= 500 || rep.State != StateNone {
			t.Errorf("%s: %+v, want %q", what, rep, c.want)
		}
	}
	for _, cmd := range []string{"", "status", "status ../../x", "install now", "sh", "status " + strings.Repeat("a", 32) + "; id"} {
		if rep := f.t.host.Receive(t.Context(), cmd, strings.NewReader("")); rep.Code != 400 {
			t.Errorf("%q: %+v", cmd, rep)
		}
	}
	if f.t.read("ha.log") != "" || f.t.current() != "old1" {
		t.Errorf("something was installed: %s", f.t.read("ha.log"))
	}
	if left, _ := filepath.Glob(filepath.Join(f.t.host.Root, "staging", "approve-*")); len(left) != 0 || exists(f.t.host.floorPath()) {
		t.Errorf("a refusal left %v, or used an approval up", left)
	}
	if rep := try(func(*parcel) {}); rep.Error != "" || rep.State != StateRunning && rep.State != StateDone {
		t.Errorf("the owner's own: %+v", rep)
	}
	for range 200 { // the sandbox goes with the test, so its install has to end first
		if f.t.current() == "new2" && exists(filepath.Join(f.t.home, "ha.log")) && f.t.read("sup") != "old1" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(time.Second)
}
