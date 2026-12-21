// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// Probes are the decider's three checks of a home, as the bash watchers make them (watch-fwd.sh, watch-rev.sh).
type Probes struct {
	// URL is fetched over HTTPS from the home's Public address (curl --resolve): any HTTP answer, a 5xx too, means the home is alive.
	URL    string
	Public string
	// Tailnet is pinged with `tailscale ping -c 2 --timeout 5s`.
	Tailnet string
	// Pool is the home's Cloudflare load balancer pool, read with Token.
	Account, Pool string
	Token         func() (string, error)

	HTTPTimeout time.Duration // default 10s, as curl -m 10
	Ping        func(ctx context.Context, addr string) error
	// Witnesses are asked, when this host's own ping fails, whether they reach the home (the second opinion, docs/rollout/failover.md M4d); one that does makes
	// the tailscale check up. A witness that does not answer gives no opinion.
	Witnesses  []string
	AskWitness func(ctx context.Context, witness string) (bool, error)
	// AskEdge asks a witness whether anything answers it for the group's check at the home's public address (GET /v1/edge?group=, docs/flip.md
	// step 4): the outside view that takes the pool's place. Every witness is asked each run; nil: not checked.
	AskEdge func(ctx context.Context, witness string) (bool, string, error)
	// Held says whether a person holds the group (its hold file on the decider); nil: never.
	Held    func() bool
	Client  *http.Client // for the Cloudflare API
	APIBase string       // default https://api.cloudflare.com/client/v4

	insecure bool // tests: accept the test server's certificate
}

// Observe makes the three checks at once.
func (p *Probes) Observe(ctx context.Context) Obs {
	var o Obs
	if p.Held != nil {
		o.Held = p.Held()
	}
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); o.HTTP = p.http(ctx) }()
	go func() {
		defer wg.Done()
		if o.Tailscale = p.ping(ctx); o.Tailscale == Down && len(p.Witnesses) > 0 && p.AskWitness != nil {
			o.Tailscale, o.Opinion = p.secondOpinion(ctx)
		}
	}()
	if p.Pool != "" {
		go func() { defer wg.Done(); o.Pool = p.pool(ctx) }()
	} else {
		wg.Done()
	}
	if p.AskEdge != nil && len(p.Witnesses) > 0 {
		wg.Add(1)
		go func() { defer wg.Done(); o.Edge, o.EdgeViews = p.edge(ctx); o.HasEdge = true }()
	}
	wg.Wait()
	if p.Pool == "" {
		// no pool (docs/flip.md, step 4): the witnesses' view is the third check, read as the pool's health was
		o.Pool, o.NoPool = PoolUnknown, true
		switch {
		case o.HasEdge && o.Edge == Up:
			o.Pool = PoolHealthy
		case o.HasEdge && o.Edge == Down:
			o.Pool = PoolUnhealthy
		}
	}
	return o
}

// edge asks every witness at once (12 s: its own fetch has 10) for its view of the home: up when one gets an answer, down when every one that
// answered got none, unknown when none answered.
func (p *Probes) edge(ctx context.Context) (Check, string) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	views := make([]string, len(p.Witnesses))
	answers := make([]Check, len(p.Witnesses))
	var wg sync.WaitGroup
	for i, w := range p.Witnesses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, status, err := p.AskEdge(ctx, w)
			switch {
			case err != nil:
				views[i], answers[i] = w+": no opinion", Unknown
			case ok:
				views[i], answers[i] = w+": "+status, Up
			default:
				views[i], answers[i] = w+": "+status, Down
			}
		}()
	}
	wg.Wait()
	c := Unknown
	for _, a := range answers {
		if a == Up {
			c = Up
			break
		}
		if a == Down {
			c = Down
		}
	}
	return c, strings.Join(views, "; ")
}

func (p *Probes) http(ctx context.Context) Check { return p.httpOn(ctx, "443") }

func (p *Probes) httpOn(ctx context.Context, port string) Check {
	u, err := url.Parse(p.URL)
	if err != nil {
		return Down
	}
	timeout := p.HTTPTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialer := &net.Dialer{Timeout: timeout}
	tr := &http.Transport{
		// curl --resolve <host>:443:<public>: the name stays (TLS, Host), the address is the home's
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, net.JoinHostPort(p.Public, port))
		},
		TLSClientConfig:   &tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: p.insecure},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return Down
	}
	resp, err := c.Do(req)
	if err != nil {
		return Down // no answer at all (curl's 000), a TLS failure included
	}
	resp.Body.Close()
	return Up
}

// secondOpinion asks every witness at once (10 s each) whether it reaches the home.
func (p *Probes) secondOpinion(ctx context.Context) (Check, string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	type answer struct {
		w   string
		yes bool
		err error
	}
	ch := make(chan answer, len(p.Witnesses))
	for _, w := range p.Witnesses {
		go func() { yes, err := p.AskWitness(ctx, w); ch <- answer{w, yes, err} }()
	}
	var reach, not, silent []string
	for range p.Witnesses {
		a := <-ch
		switch {
		case a.err != nil:
			silent = append(silent, a.w)
		case a.yes:
			reach = append(reach, a.w)
		default:
			not = append(not, a.w)
		}
	}
	sort.Strings(reach)
	sort.Strings(not)
	sort.Strings(silent)
	verb := func(names []string, one, many string) string {
		if len(names) == 1 {
			return names[0] + one
		}
		return strings.Join(names, ",") + many
	}
	if len(reach) > 0 {
		return Up, verb(reach, " reaches it", " reach it")
	}
	var parts []string
	if len(not) > 0 {
		parts = append(parts, verb(not, " does not reach it", " do not reach it"))
	}
	if len(silent) > 0 {
		parts = append(parts, strings.Join(silent, ",")+" did not answer")
	}
	return Down, strings.Join(parts, "; ")
}

func (p *Probes) ping(ctx context.Context) Check {
	ping := p.Ping
	if ping == nil {
		ping = TailscalePing
	}
	if ping(ctx, p.Tailnet) != nil {
		return Down
	}
	return Up
}

// TailscalePing is `tailscale ping -c 2 --timeout 5s <addr>`.
func TailscalePing(ctx context.Context, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "tailscale", "ping", "-c", "2", "--timeout", "5s", addr).Run()
}

// ReadPool is the pool as Cloudflare says it is now (PoolDisabled: pinned), for a home's self-fence (internal/selffence).
func (p *Probes) ReadPool(ctx context.Context) Pool { return p.pool(ctx) }

// pool reads the pool as watch-*.sh did: "true false" (enabled, unhealthy) is down, a disabled pool means a human is in charge, anything that
// cannot be read is unknown, and everything else is healthy.
func (p *Probes) pool(ctx context.Context) Pool {
	tok, err := p.Token()
	if err != nil || tok == "" {
		return PoolUnknown
	}
	base := p.APIBase
	if base == "" {
		base = "https://api.cloudflare.com/client/v4"
	}
	c := p.Client
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/accounts/%s/load_balancers/pools/%s", base, p.Account, p.Pool), nil)
	if err != nil {
		return PoolUnknown
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.Do(req)
	if err != nil {
		return PoolUnknown
	}
	defer resp.Body.Close()
	var v struct {
		Success bool `json:"success"`
		Result  struct {
			Enabled *bool `json:"enabled"`
			Healthy *bool `json:"healthy"`
		} `json:"result"`
	}
	if json.NewDecoder(resp.Body).Decode(&v) != nil || !v.Success || v.Result.Enabled == nil {
		return PoolUnknown
	}
	switch {
	case !*v.Result.Enabled:
		return PoolDisabled
	case v.Result.Healthy != nil && !*v.Result.Healthy:
		return PoolUnhealthy
	}
	return PoolHealthy
}

func (p Pool) String() string {
	return [...]string{"healthy", "unhealthy", "unknown", "disabled"}[p]
}

// String is the checks in the bash watchers' words.
func (o Obs) String() string {
	parts := []string{"http=" + o.HTTP.String(), "tailscale=" + o.Tailscale.String()}
	if !o.NoPool {
		parts = append(parts, "pool="+o.Pool.String())
	}
	s := strings.Join(parts, " ")
	if o.HasEdge {
		s += " edge=" + o.Edge.String()
		if o.Edge != Up {
			s += " (" + o.EdgeViews + ")"
		}
	}
	if o.Held {
		s += " held"
	}
	if o.Opinion != "" {
		s += " (second opinion: " + o.Opinion + ")"
	}
	return s
}
