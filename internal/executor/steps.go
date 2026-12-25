// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package executor

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/edgedns"
)

// The steps a plan is made of (docs/rollout/failover.md, M4d, E2), each the Go form of a line of the bash scripts (rootiest-hub deploy/failover, deploy/standby).
// Every one is safe to run twice, and the ones that change something can be undone.

// Compose runs docker compose in a service's directory.
type Compose interface {
	Up(ctx context.Context, dir string, services ...string) error
	Stop(ctx context.Context, dir string, services ...string) error
}

// Pools switches a Cloudflare load balancer pool on and off (off is the "pin": traffic cannot go back to that host).
type Pools interface {
	SetEnabled(ctx context.Context, pool string, enabled bool) error
}

// DNS reads and points a target name's A record (docs/flip.md): Address is where it points now ("" with no record).
type DNS interface {
	Address(ctx context.Context, name string) (string, error)
	Point(ctx context.Context, name, addr string) error
}

// Steps makes steps for one host.
type Steps struct {
	Home    string // the promoted marker and the compose directories are relative to it
	Compose Compose
	Pools   Pools
	DNS     DNS
	// Health is a container's health status (healthy, starting, unhealthy, or "" with none).
	Health func(ctx context.Context, container string) (string, error)
	// HTTP fetches a URL at a fixed address (curl --resolve) and returns the status; 0 with an error when nothing answered.
	HTTP func(ctx context.Context, rawURL, addr string) (int, error)
	// TCP connects to host:port and closes the connection; an error when nothing accepted it.
	TCP   func(ctx context.Context, addr string) error
	Sleep func(ctx context.Context, d time.Duration) error
	Root  Root // the helper container, for data only root can read or write
	// Room says whether this host can run these services as well as what it runs (design.md 7.3); nil: no check is configured, and a promotion
	// has no room step (what counts as room, budgets or measured use, is not decided).
	Room func(ctx context.Context, services []string) error
	// Now is the clock a promoted marker records (default: the system's).
	Now func() time.Time
}

func (s *Steps) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Wait is a step that only waits, for why; nothing to undo.
func (s *Steps) Wait(d time.Duration, why string) Step {
	return Step{Name: fmt.Sprintf("wait %s %s", d, why), Do: func(ctx context.Context) error { return s.sleep(ctx, d) }}
}

// CheckRoom is a promotion's first step when a room check is configured: before anything is pinned or started, the backup must have room for
// the group's services. Nothing to undo.
func (s *Steps) CheckRoom(services []string) Step {
	return Step{Name: fmt.Sprintf("check this host has room for %d services", len(services)),
		Do: func(ctx context.Context) error { return s.Room(ctx, services) }}
}

func (s *Steps) path(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.Home, p)
}

func (s *Steps) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// ErrNoPools is what a pin or an unpin says when this host was given no way to reach Cloudflare: a plan that needs one fails (and undoes what it did)
// rather than dereferencing nothing in the daemon.
var ErrNoPools = errors.New("this host has no Cloudflare access for pools (the manifest's cloudflare block and the decider's token)")

// setEnabled switches a pool, or fails with ErrNoPools.
func (s *Steps) setEnabled(ctx context.Context, pool string, enabled bool) error {
	if s.Pools == nil {
		return ErrNoPools
	}
	return s.Pools.SetEnabled(ctx, pool, enabled)
}

// Pin disables the pool (promote-rev.sh, watch-fwd.sh's do_promote: first, so a recovering home cannot take traffic back); undone by enabling it.
func (s *Steps) Pin(pool, name string) Step {
	return Step{Name: "pin the " + name + " pool",
		Do:   func(ctx context.Context) error { return s.setEnabled(ctx, pool, false) },
		Undo: func(ctx context.Context) error { return s.setEnabled(ctx, pool, true) }}
}

// thrice tries what asks Cloudflare three times, five seconds apart, as failback-*.sh did for a pool.
func (s *Steps) thrice(ctx context.Context, do func() error) error {
	for i := 0; ; i++ {
		err := do()
		if err == nil || i == 2 || ctx.Err() != nil {
			return err
		}
		if serr := s.sleep(ctx, 5*time.Second); serr != nil {
			return serr
		}
	}
}

// Unpin enables the pool again, in three tries; undone by disabling it.
func (s *Steps) Unpin(pool, name string) Step {
	return Step{Name: "unpin the " + name + " pool",
		Do: func(ctx context.Context) error {
			if s.Pools == nil {
				return ErrNoPools // not three tries with a pause between
			}
			return s.thrice(ctx, func() error { return s.setEnabled(ctx, pool, true) })
		},
		Undo: func(ctx context.Context) error { return s.setEnabled(ctx, pool, false) }}
}

// ErrNoDNS is what pointing a target says when this host was given no way to reach Cloudflare's DNS (the manifest's dns section and the host's
// DNS token).
var ErrNoDNS = errors.New("this host has no Cloudflare DNS access (the manifest's dns section and this host's DNS token)")

// PointTarget points a group's target name at a host (docs/flip.md, step 4) and reads it back, in three tries; undone by pointing it at back (the home, for a
// promotion): an address the plan knows, not one remembered, so an undo after a restart puts the same thing back. A target that by then points at
// neither is another host's, and the undo leaves it.
func (s *Steps) PointTarget(target, addr, host, back string) Step {
	once := func(ctx context.Context, addr string, was *string) error {
		at, err := s.DNS.Address(ctx, target)
		if err != nil {
			return err
		}
		now := at
		if *was == "" {
			*was = at // what the first of the tries found is what is put back
		}
		if now == addr {
			return nil
		}
		if err := s.DNS.Point(ctx, target, addr); err != nil {
			return err
		}
		got, err := s.DNS.Address(ctx, target)
		if err == nil && got == addr {
			return nil
		}
		// a failed step's own Undo is never run: put back what was there, so the plan's undo of the steps before is the whole of it
		if now = *was; now != "" {
			if rerr := s.DNS.Point(ctx, target, now); rerr != nil {
				return fmt.Errorf("%s: the change could not be read back (%v), and pointing it back at %s failed: %w", target, err, now, rerr)
			}
		}
		if err != nil {
			return fmt.Errorf("reading %s back: %w (pointed back at %s)", target, err, now)
		}
		return fmt.Errorf("%s points at %q after the change, not %s (pointed back at %s)", target, got, addr, now)
	}
	point := func(ctx context.Context, addr string) error {
		if s.DNS == nil {
			return ErrNoDNS
		}
		if addr == "" {
			return fmt.Errorf("no address to point %s at (the host has no public address in the manifest)", target)
		}
		was := ""
		return s.thrice(ctx, func() error { return once(ctx, addr, &was) })
	}
	st := Step{Name: "point " + target + " at " + host, Do: func(ctx context.Context) error { return point(ctx, addr) }}
	if back != "" {
		st.Undo = func(ctx context.Context) error {
			if s.DNS == nil {
				return ErrNoDNS
			}
			elsewhere := false
			if err := s.thrice(ctx, func() error {
				now, err := s.DNS.Address(ctx, target)
				elsewhere = now != addr && now != ""
				return err
			}); err != nil || elsewhere {
				return err
			}
			return point(ctx, back)
		}
	}
	return st
}

// SetMarker creates the promoted marker (the boot guards, the pulls and the heartbeats read it); undone by removing it. A resumed plan sets it
// again before it goes on: no copy is started here without it.
func (s *Steps) SetMarker(marker string) Step {
	p := s.path(marker)
	return Step{Name: "set the promoted marker " + marker, Redo: true,
		Do: func(context.Context) error { return s.mark(p) },
		Undo: func(context.Context) error {
			if b, err := os.ReadFile(p); err == nil && MarkerSuperseded(b) != "" {
				return fmt.Errorf("%s was superseded by %s's promotion: it keeps the replica off the writes only this host has, until a person removes it", marker, MarkerSuperseded(b))
			}
			return removeIfThere(p)
		}}
}

// ClearMarker removes the promoted marker; undone by creating it.
func (s *Steps) ClearMarker(marker string) Step {
	p := s.path(marker)
	return Step{Name: "clear the promoted marker " + marker,
		Do:   func(context.Context) error { return removeIfThere(p) },
		Undo: func(context.Context) error { return s.mark(p) }}
}

// mark creates the promoted marker with the time the promotion began, so that of two backups' markers the newer can be told (docs/rollout/second-backup.md, D3). A
// marker already there keeps its time: a resumed promotion is the same promotion.
func (s *Steps) mark(p string) error {
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(s.now().Format(time.RFC3339)+"\n"), 0o644)
}

// MarkerTime is when the promotion of a marker's content began (its first line); zero when it says nothing readable (a marker from before it had
// a time).
func MarkerTime(content []byte) time.Time {
	first, _, _ := strings.Cut(string(content), "\n")
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(first))
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// supersededPrefix starts the line a backup's fence adds to its own marker when another backup's promotion is newer (docs/rollout/second-backup.md, D3).
const supersededPrefix = "superseded by "

// MarkerSuperseded is the backup whose newer promotion superseded this marker's ("" when none did): such a marker is no owner's, though its file
// stays (the replica keeps away from the writes only this backup has) until a person removes it.
func MarkerSuperseded(content []byte) string {
	for _, l := range strings.Split(string(content), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(l), supersededPrefix); ok {
			by, _, _ := strings.Cut(rest, " ")
			return by
		}
	}
	return ""
}

// Supersede marks the marker at path superseded by host's promotion, at now, keeping what it says (an absent marker is left absent).
func Supersede(path, host string, now time.Time) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if MarkerSuperseded(b) != "" {
		return nil
	}
	content := strings.TrimRight(string(b), "\n")
	if content != "" {
		content += "\n"
	}
	return os.WriteFile(path, []byte(content+supersededPrefix+host+" at "+now.UTC().Format(time.RFC3339)+"\n"), 0o644)
}

func removeIfThere(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func label(dir string, services []string) string {
	if len(services) == 0 {
		return dir
	}
	return dir + " (" + strings.Join(services, ", ") + ")"
}

// Start is `docker compose up -d [services]` in dir; undone by stopping them.
func (s *Steps) Start(dir string, services ...string) Step {
	d := s.path(dir)
	return Step{Name: "start " + label(dir, services),
		Do:   func(ctx context.Context) error { return s.Compose.Up(ctx, d, services...) },
		Undo: func(ctx context.Context) error { return s.Compose.Stop(ctx, d, services...) }}
}

// Stop is `docker compose stop [services]` in dir (the CI runner, the copies a failback moves); undone by starting them.
func (s *Steps) Stop(dir string, services ...string) Step {
	d := s.path(dir)
	return Step{Name: "stop " + label(dir, services),
		Do:   func(ctx context.Context) error { return s.Compose.Stop(ctx, d, services...) },
		Undo: func(ctx context.Context) error { return s.Compose.Up(ctx, d, services...) }}
}

// WaitHealthy waits for a container's health check to say healthy (failback-recv-*.sh: pocket-id before the rest, hub-support): tries times,
// every apart.
func (s *Steps) WaitHealthy(container string, tries int, every time.Duration) Step {
	return Step{Name: "wait for " + container + " to be healthy", Do: func(ctx context.Context) error {
		last := ""
		for i := 0; i < tries; i++ {
			st, err := s.Health(ctx, container)
			if err == nil && st == "healthy" {
				return nil
			}
			last = st
			if err != nil {
				last = err.Error()
			}
			if i < tries-1 {
				if err := s.sleep(ctx, every); err != nil {
					return err
				}
			}
		}
		return fmt.Errorf("%s is not healthy after %d tries (%s)", container, tries, last)
	}}
}

// WaitHTTP waits for rawURL, fetched at addr, to answer with a status ok accepts (failback-fwd.sh: git, auth and vault on Atlas answer below 500;
// failback-rev.sh: the desk's /healthz answers 200): tries times, every apart.
func (s *Steps) WaitHTTP(rawURL, addr string, ok func(int) bool, tries int, every time.Duration) Step {
	return Step{Name: "wait for " + rawURL + " to answer at " + addr, Do: func(ctx context.Context) error {
		code := 0
		var err error
		for i := 0; i < tries; i++ {
			if code, err = s.HTTP(ctx, rawURL, addr); err == nil && ok(code) {
				return nil
			}
			if i < tries-1 {
				if serr := s.sleep(ctx, every); serr != nil {
					return serr
				}
			}
		}
		return fmt.Errorf("%s at %s answered %d after %d tries (%v)", rawURL, addr, code, tries, err)
	}}
}

// WaitTCP waits for addr (host:port) to accept a connection: tries times, every apart. For a service whose only sign of life is a port it listens
// on (the Portainer agent: no shell, no HTTP client, and an API that answers only the Portainer server).
func (s *Steps) WaitTCP(addr string, tries int, every time.Duration) Step {
	return Step{Name: "wait for " + addr + " to accept a connection", Do: func(ctx context.Context) error {
		var err error
		for i := 0; i < tries; i++ {
			if err = s.TCP(ctx, addr); err == nil {
				return nil
			}
			if i < tries-1 {
				if serr := s.sleep(ctx, every); serr != nil {
					return serr
				}
			}
		}
		return fmt.Errorf("%s accepted no connection after %d tries (%v)", addr, tries, err)
	}}
}

// DialTCP connects to addr and closes the connection at once (5 seconds at most).
func DialTCP(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// Below500 accepts any answer under 500 (a redirect to a login page is alive).
func Below500(code int) bool { return code > 0 && code < 500 }

// Is200 accepts 200 only.
func Is200(code int) bool { return code == http.StatusOK }

// DockerCompose runs the docker compose CLI, as the scripts do.
type DockerCompose struct{}

func (DockerCompose) run(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"compose"}, args...)...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose %s in %s: %w: %s", strings.Join(args, " "), dir, err, strings.TrimSpace(lastLines(out.String(), 5)))
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Up is docker compose up -d.
func (c DockerCompose) Up(ctx context.Context, dir string, services ...string) error {
	return c.run(ctx, dir, append([]string{"up", "-d"}, services...)...)
}

// Stop is docker compose stop.
func (c DockerCompose) Stop(ctx context.Context, dir string, services ...string) error {
	return c.run(ctx, dir, append([]string{"stop"}, services...)...)
}

// DockerHealth is `docker inspect -f '{{.State.Health.Status}}' <container>`.
func DockerHealth(ctx context.Context, container string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{if .State.Health}}{{.State.Health.Status}}{{end}}", container).Output()
	return strings.TrimSpace(string(out)), err
}

// HTTPAt fetches rawURL with the connection made to addr:443, the name kept for TLS and Host (curl --resolve); redirects are not followed.
func HTTPAt(ctx context.Context, rawURL, addr string) (int, error) {
	return httpAt(ctx, rawURL, addr, "443", false)
}

func httpAt(ctx context.Context, rawURL, addr, port string, insecure bool) (int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, err
	}
	d := &net.Dialer{Timeout: 8 * time.Second}
	tr := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, net.JoinHostPort(addr, port))
	}, TLSClientConfig: &tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: insecure}, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// CloudflarePools switches pools through the Cloudflare API with the decider's token (it needs Load Balancing: Monitors and Pools: Edit).
type CloudflarePools struct {
	Account string
	Token   func() (string, error)
	Client  *http.Client
	APIBase string // default https://api.cloudflare.com/client/v4
}

// SetEnabled is PATCH .../pools/<pool> {"enabled": ...}, as lib-rev.sh's pin_pool and unpin_pool.
func (c CloudflarePools) SetEnabled(ctx context.Context, pool string, enabled bool) error {
	tok, err := c.Token()
	if err != nil {
		return fmt.Errorf("cloudflare token: %w", err)
	}
	base := c.APIBase
	if base == "" {
		base = "https://api.cloudflare.com/client/v4"
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	body, _ := json.Marshal(map[string]bool{"enabled": enabled})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fmt.Sprintf("%s/accounts/%s/load_balancers/pools/%s", base, c.Account, pool), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var v struct {
		Success bool `json:"success"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Result struct {
			Enabled *bool `json:"enabled"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return fmt.Errorf("cloudflare answered %s with no readable body", resp.Status)
	}
	if !v.Success {
		var msgs []string
		for _, e := range v.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("cloudflare refused (%s): %s", resp.Status, strings.Join(msgs, "; "))
	}
	if v.Result.Enabled != nil && *v.Result.Enabled != enabled {
		return fmt.Errorf("cloudflare says the pool is enabled=%v, not %v", *v.Result.Enabled, enabled)
	}
	return nil
}

// CloudflareDNS is DNS through Cloudflare's API with the host's DNS token (read afresh each time), the targets' TTL and their records not proxied.
type CloudflareDNS struct {
	Token func() (string, error)
	TTL   int
	Base  string // default the real API (tests)
}

func (c CloudflareDNS) client() (*edgedns.Client, error) {
	tok, err := c.Token()
	if err != nil {
		return nil, fmt.Errorf("the DNS token: %w", err)
	}
	return &edgedns.Client{Token: tok, Base: c.Base}, nil
}

// Address is the address the target's A record holds ("" with none).
func (c CloudflareDNS) Address(ctx context.Context, name string) (string, error) {
	cl, err := c.client()
	if err != nil {
		return "", err
	}
	_, rec, found, err := cl.ARecord(ctx, name)
	if err != nil || !found {
		return "", err
	}
	return rec.Content, nil
}

// Point sets the target's A record to addr (making it when there is none).
func (c CloudflareDNS) Point(ctx context.Context, name, addr string) error {
	cl, err := c.client()
	if err != nil {
		return err
	}
	zone, rec, found, err := cl.ARecord(ctx, name)
	if err != nil {
		return err
	}
	id := ""
	if found {
		id = rec.ID
	}
	return cl.PointA(ctx, zone, id, name, addr, c.TTL)
}
