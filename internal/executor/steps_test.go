// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeCompose struct{ calls []string }

func (f *fakeCompose) Up(_ context.Context, dir string, s ...string) error {
	f.calls = append(f.calls, "up "+filepath.Base(dir)+" "+strings.Join(s, ","))
	return nil
}
func (f *fakeCompose) Stop(_ context.Context, dir string, s ...string) error {
	f.calls = append(f.calls, "stop "+filepath.Base(dir)+" "+strings.Join(s, ","))
	return nil
}

type fakePools struct {
	calls []string
	fail  int // fail this many calls first
}

func (f *fakePools) SetEnabled(_ context.Context, pool string, on bool) error {
	f.calls = append(f.calls, pool+map[bool]string{true: " on", false: " off"}[on])
	if f.fail > 0 {
		f.fail--
		return errors.New("cloudflare 500")
	}
	return nil
}

func steps(t *testing.T) (*Steps, *fakeCompose, *fakePools, *[]time.Duration) {
	var slept []time.Duration
	c, p := &fakeCompose{}, &fakePools{}
	return &Steps{Home: t.TempDir(), Compose: c, Pools: p,
		Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}, c, p, &slept
}

func TestPinUnpinAndTheirUndo(t *testing.T) {
	s, _, p, slept := steps(t)
	ctx := context.Background()
	pin, unpin := s.Pin("f15a", "atlas"), s.Unpin("f15a", "atlas")
	if pin.Name != "pin the atlas pool" || unpin.Name != "unpin the atlas pool" {
		t.Errorf("names: %q %q", pin.Name, unpin.Name)
	}
	pin.Do(ctx)
	pin.Undo(ctx)
	unpin.Undo(ctx)
	if strings.Join(p.calls, ",") != "f15a off,f15a on,f15a off" {
		t.Errorf("%v", p.calls)
	}
	// unpin is tried three times, five seconds apart
	p.calls, p.fail = nil, 2
	if err := unpin.Do(ctx); err != nil || len(p.calls) != 3 || len(*slept) != 2 || (*slept)[0] != 5*time.Second {
		t.Errorf("retried: %v %v %v", err, p.calls, *slept)
	}
	p.calls, p.fail, *slept = nil, 5, nil
	if err := unpin.Do(ctx); err == nil || len(p.calls) != 3 || len(*slept) != 2 {
		t.Errorf("gives up after three, with no wait after the last: %v %v %v", err, p.calls, *slept)
	}
}

func TestMarkers(t *testing.T) {
	s, _, _, _ := steps(t)
	ctx := context.Background()
	m := "docker/standby/PROMOTED"
	there := func() bool { _, err := os.Stat(filepath.Join(s.Home, m)); return err == nil }
	set, clear := s.SetMarker(m), s.ClearMarker(m)
	for i := 0; i < 2; i++ { // twice: safe to run again
		if err := set.Do(ctx); err != nil || !there() {
			t.Fatalf("set: %v", err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := clear.Do(ctx); err != nil || there() {
			t.Fatalf("clear: %v", err)
		}
	}
	clear.Undo(ctx)
	if !there() {
		t.Error("clear undone")
	}
	// the marker says when the promotion began (docs/rollout/second-backup.md), and setting it again keeps that time: a resumed promotion is the same one
	at := time.Date(2026, 10, 26, 1, 2, 3, 0, time.UTC)
	set.Undo(ctx)
	s.Now = func() time.Time { return at }
	set.Do(ctx)
	s.Now = func() time.Time { return at.Add(time.Hour) }
	set.Do(ctx)
	if b, err := os.ReadFile(filepath.Join(s.Home, m)); err != nil || !MarkerTime(b).Equal(at) {
		t.Errorf("the marker's time: %q %v", b, err)
	}
	if !MarkerTime(nil).IsZero() || !MarkerTime([]byte("junk")).IsZero() {
		t.Error("a marker with no time (from before) has none")
	}
	set.Undo(ctx)
	if there() {
		t.Error("set undone")
	}
	set.Do(ctx)
	if err := Supersede(filepath.Join(s.Home, m), "atlas", at); err != nil {
		t.Fatal(err)
	}
	if err := set.Undo(ctx); err == nil || !there() {
		t.Errorf("a superseded marker is a person's to remove: %v", err)
	}
}

func TestComposeSteps(t *testing.T) {
	s, c, _, _ := steps(t)
	ctx := context.Background()
	start, stop := s.Start("docker/hub", "hub-support"), s.Stop("docker/act-runner")
	if start.Name != "start docker/hub (hub-support)" || stop.Name != "stop docker/act-runner" {
		t.Errorf("names: %q %q", start.Name, stop.Name)
	}
	start.Do(ctx)
	start.Undo(ctx)
	stop.Do(ctx)
	stop.Undo(ctx)
	if strings.Join(c.calls, ";") != "up hub hub-support;stop hub hub-support;stop act-runner ;up act-runner " {
		t.Errorf("%q", c.calls)
	}
}

func TestWaits(t *testing.T) {
	s, _, _, slept := steps(t)
	ctx := context.Background()
	states := []string{"starting", "starting", "healthy"}
	s.Health = func(context.Context, string) (string, error) { st := states[0]; states = states[1:]; return st, nil }
	if err := s.WaitHealthy("pocket-id", 20, 3*time.Second).Do(ctx); err != nil || len(*slept) != 2 {
		t.Errorf("healthy on the third: %v %v", err, *slept)
	}
	s.Health = func(context.Context, string) (string, error) { return "unhealthy", nil }
	if err := s.WaitHealthy("pocket-id", 3, time.Second).Do(ctx); err == nil || !strings.Contains(err.Error(), "not healthy after 3 tries (unhealthy)") {
		t.Errorf("never: %v", err)
	}
	codes := []int{0, 502, 302}
	s.HTTP = func(context.Context, string, string) (int, error) {
		c := codes[0]
		codes = codes[1:]
		if c == 0 {
			return 0, errors.New("refused")
		}
		return c, nil
	}
	if err := s.WaitHTTP("https://git.rootiest.dev/", "107.172.6.123", Below500, 12, 5*time.Second).Do(ctx); err != nil {
		t.Errorf("a 302 is alive: %v", err)
	}
	s.HTTP = func(context.Context, string, string) (int, error) { return 503, nil }
	if err := s.WaitHTTP("https://support.rootiest.dev/healthz", "192.0.2.2", Is200, 2, time.Second).Do(ctx); err == nil || !strings.Contains(err.Error(), "answered 503 after 2 tries") {
		t.Errorf("a 503 is not: %v", err)
	}
	for c, want := range map[int]bool{0: false, 200: true, 302: true, 499: true, 500: false} {
		if Below500(c) != want {
			t.Errorf("Below500(%d)", c)
		}
	}
}

func TestCloudflarePools(t *testing.T) {
	var method, path, auth, body string
	answer := `{"success": true, "result": {"enabled": false}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method, path, auth, body = r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b)
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := CloudflarePools{Account: "acct", APIBase: srv.URL, Token: func() (string, error) { return "tok", nil }}
	if err := c.SetEnabled(context.Background(), "f15a", false); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPatch || path != "/accounts/acct/load_balancers/pools/f15a" || auth != "Bearer tok" || body != `{"enabled":false}` {
		t.Errorf("%s %s %s %s", method, path, auth, body)
	}
	for ans, want := range map[string]string{
		`{"success": false, "errors": [{"message": "Authentication error"}]}`: "cloudflare refused",
		`{"success": true, "result": {"enabled": true}}`:                      "enabled=true, not false",
		`nope`: "no readable body",
	} {
		answer = ans
		if err := c.SetEnabled(context.Background(), "f15a", false); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", ans, err)
		}
	}
	c.Token = func() (string, error) { return "", errors.New("no file") }
	if err := c.SetEnabled(context.Background(), "f15a", false); err == nil {
		t.Error("no token")
	}
}

func TestHTTPAtKeepsTheName(t *testing.T) {
	var host string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		if r.URL.Path == "/next" {
			return // 200
		}
		http.Redirect(w, r, "/next", http.StatusFound)
	}))
	defer srv.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "https://"), ":")
	// the test server's certificate is not for example.com: no answer, as curl without -k
	if code, err := httpAt(context.Background(), "https://example.com/", "127.0.0.1", port, false); err == nil || code != 0 {
		t.Errorf("a bad certificate: %d %v", code, err)
	}
	if code, err := httpAt(context.Background(), "https://example.com/", "127.0.0.1", port, true); err != nil || code != http.StatusFound || host != "example.com" {
		t.Errorf("a redirect is an answer, not followed, the name kept: %d %v %q", code, err, host)
	}
}

func TestAPinWithNoCloudflareAccessFailsInsteadOfPanicking(t *testing.T) {
	s := &Steps{Home: "/h"}
	for _, st := range []Step{s.Pin("c5b9", "heracles"), s.Unpin("c5b9", "heracles")} {
		start := time.Now()
		if err := st.Do(context.Background()); !errors.Is(err, ErrNoPools) {
			t.Errorf("%s: %v", st.Name, err)
		}
		if st.Undo != nil {
			if err := st.Undo(context.Background()); !errors.Is(err, ErrNoPools) {
				t.Errorf("undo of %s: %v", st.Name, err)
			}
		}
		if time.Since(start) > time.Second {
			t.Errorf("%s waited: an unpin with nothing to unpin with does not try three times", st.Name)
		}
	}
}

// fakeDNS holds A records; wrong makes the next read-back say something else.
type fakeDNS struct {
	addr   map[string]string
	points []string
	wrong  bool
}

func (f *fakeDNS) Address(_ context.Context, name string) (string, error) {
	if f.wrong && len(f.points) > 0 {
		return "198.51.100.9", nil
	}
	return f.addr[name], nil
}

func (f *fakeDNS) Point(_ context.Context, name, addr string) error {
	f.points = append(f.points, name+" "+addr)
	f.addr[name] = addr
	return nil
}

// docs/flip.md, step 4: pointing a group's target is read back, does nothing when it is already right, is undone by pointing it at the address
// the plan gives (not one remembered), and fails rather than panics with no DNS access.
func TestPointTargetReadsBackAndUndoesToTheHome(t *testing.T) {
	ctx := context.Background()
	d := &fakeDNS{addr: map[string]string{"edge1.example.dev": "192.0.2.1"}}
	s := &Steps{DNS: d}
	st := s.PointTarget("edge1.example.dev", "192.0.2.2", "heracles", "192.0.2.1")
	if st.Name != "point edge1.example.dev at heracles" {
		t.Errorf("name %q", st.Name)
	}
	if err := st.Do(ctx); err != nil || d.addr["edge1.example.dev"] != "192.0.2.2" {
		t.Fatalf("do: %v %v", err, d.addr)
	}
	if err := st.Do(ctx); err != nil || len(d.points) != 1 {
		t.Errorf("again: nothing to do: %v %v", err, d.points)
	}
	if err := st.Undo(ctx); err != nil || d.addr["edge1.example.dev"] != "192.0.2.1" {
		t.Errorf("undo: %v %v", err, d.addr)
	}
	if s.PointTarget("x", "192.0.2.2", "heracles", "").Undo != nil {
		t.Error("with nothing to go back to there is no undo")
	}
	w := &fakeDNS{addr: map[string]string{"edge1.example.dev": "192.0.2.1"}, wrong: true}
	noWait := func(context.Context, time.Duration) error { return nil }
	if err := (&Steps{DNS: w, Sleep: noWait}).PointTarget("edge1.example.dev", "192.0.2.2", "heracles", "").Do(ctx); err == nil || !strings.Contains(err.Error(), "after the change") ||
		strings.Join(w.points, ",") != strings.TrimSuffix(strings.Repeat("edge1.example.dev 192.0.2.2,edge1.example.dev 192.0.2.1,", 3), ",") {
		t.Errorf("a read-back that disagrees fails, and the step puts back what was there (its own Undo is never run): %v %v", err, w.points)
	}
	if err := s.PointTarget("edge1.example.dev", "", "heracles", "").Do(ctx); err == nil || !strings.Contains(err.Error(), "no address") {
		t.Errorf("an empty address is refused: %v", err)
	}
	if err := (&Steps{}).PointTarget("edge1.example.dev", "192.0.2.2", "heracles", "").Do(ctx); !errors.Is(err, ErrNoDNS) {
		t.Errorf("no DNS: %v", err)
	}
}

// flakyDNS fails its first calls.
type flakyDNS struct {
	*fakeDNS
	fail int
}

func (f *flakyDNS) Address(ctx context.Context, name string) (string, error) {
	if f.fail > 0 {
		f.fail--
		return "", errors.New("Cloudflare answered 502")
	}
	return f.fakeDNS.Address(ctx, name)
}

// Pointing a target, and undoing it, tries three times five seconds apart, as the pools' unpin; an undo leaves a target that is another host's.
func TestPointTargetTriesThreeTimes(t *testing.T) {
	ctx := context.Background()
	const name, home, here, other = "edge1.example.dev", "192.0.2.1", "192.0.2.2", "192.0.2.9"
	var slept []time.Duration
	d := &flakyDNS{fakeDNS: &fakeDNS{addr: map[string]string{name: home}}}
	s := &Steps{DNS: d, Sleep: func(_ context.Context, w time.Duration) error { slept = append(slept, w); return nil }}
	st := s.PointTarget(name, here, "heracles", home)
	d.fail = 2
	if err := st.Do(ctx); err != nil || d.addr[name] != here || len(slept) != 2 || slept[0] != 5*time.Second {
		t.Errorf("the third try: %v %v %v", err, d.addr, slept)
	}
	d.fail = 2
	if err := st.Undo(ctx); err != nil || d.addr[name] != home {
		t.Errorf("undone at the third: %v %v", err, d.addr)
	}
	d.fail, slept = 3, nil
	if err := st.Do(ctx); err == nil || len(slept) != 2 || d.addr[name] != home {
		t.Errorf("gives up after three: %v %v %v", err, slept, d.addr)
	}
	d.addr[name] = other
	if err := st.Undo(ctx); err != nil || d.addr[name] != other {
		t.Errorf("another host has it: %v %v", err, d.addr)
	}
}

// D3 (docs/rollout/second-backup.md): a marker superseded by another backup's newer promotion keeps its time and says by whom; done twice, it says it once.
func TestASupersededMarker(t *testing.T) {
	p := filepath.Join(t.TempDir(), "PROMOTED-C")
	at := time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)
	if err := Supersede(p, "atlas", at); err == nil {
		t.Error("an absent marker is not created")
	}
	os.WriteFile(p, []byte(at.Format(time.RFC3339)+"\n"), 0o644)
	for i := 0; i < 2; i++ {
		if err := Supersede(p, "atlas", at.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	if string(b) != "2026-10-26T01:00:00Z\nsuperseded by atlas at 2026-10-26T02:00:00Z\n" || MarkerSuperseded(b) != "atlas" || !MarkerTime(b).Equal(at) {
		t.Errorf("%q", b)
	}
	os.WriteFile(p, nil, 0o644) // a marker from before markers had a time
	Supersede(p, "atlas", at)
	if b, _ = os.ReadFile(p); MarkerSuperseded(b) != "atlas" || !MarkerTime(b).IsZero() {
		t.Errorf("an empty marker: %q", b)
	}
	if MarkerSuperseded([]byte("2026-10-26T01:00:00Z\n")) != "" {
		t.Error("a marker of its own is superseded by no one")
	}
}
