// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// shadowGroups are the groups this host decides and can check (docs/rollout/failover.md, M4c), by name.
func shadowGroups(m *manifest.Manifest, self string) []string {
	var out []string
	for name, g := range m.FailoverGroups {
		// a drill group is the drill runner's, never judged on real checks; a group with a pool needs the cloudflare block (one without, the witnesses)
		if g.Check != nil && !g.Drill && (m.Cloudflare != nil || g.Check.Pool == "") && m.Decider(name) == self {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// tokenFile reads the host's Cloudflare token afresh each time, so that a new one is used without a restart.
func tokenFile(m *manifest.Manifest, home string) func() (string, error) {
	p := ""
	if m.Cloudflare != nil {
		p = m.Cloudflare.Token
	}
	if p == "" {
		p = manifest.DefaultCloudflareToken
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(home, p)
	}
	return func() (string, error) {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
}

// peerBase is another host's API (a variable for the tests).
var peerBase = func(h manifest.Host) string {
	return "http://" + net.JoinHostPort(h.Tailnet, strconv.Itoa(api.DefaultPort))
}

// askReach asks witness w whether it reaches target over the tailnet (GET /v1/reach, the second opinion).
func askReach(ctx context.Context, client *http.Client, m *manifest.Manifest, w, target string) (bool, error) {
	u := peerBase(m.Hosts[w]) + "/v1/reach?target=" + url.QueryEscape(target)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("answered %s", resp.Status)
	}
	var v struct {
		Host, Target string
		Reachable    bool
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return false, err
	}
	if v.Host != w || v.Target != target {
		return false, fmt.Errorf("answered for %s about %s", v.Host, v.Target)
	}
	return v.Reachable, nil
}

// probesFor are a group's three checks as its decider (self) makes them, with the other hosts as witnesses for the second opinion.
func probesFor(m *manifest.Manifest, name, self, home string) *failover.Probes {
	g := m.FailoverGroups[name]
	p := &failover.Probes{URL: g.Check.URL, Public: m.Hosts[g.Home].Public, Tailnet: m.Hosts[g.Home].Tailnet, Pool: g.Check.Pool, Token: tokenFile(m, home)}
	if m.Cloudflare != nil {
		p.Account = m.Cloudflare.Account
	}
	for h := range m.Hosts {
		if h != g.Home && h != self && m.Hosts[h].ServesAPI() {
			p.Witnesses = append(p.Witnesses, h)
		}
	}
	sort.Strings(p.Witnesses)
	client := &http.Client{Timeout: 10 * time.Second}
	p.AskWitness = func(ctx context.Context, w string) (bool, error) { return askReach(ctx, client, m, w, g.Home) }
	p.AskEdge = func(ctx context.Context, w string) (bool, string, error) {
		u := peerBase(m.Hosts[w]) + "/v1/edge?group=" + url.QueryEscape(name)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return false, "", err
		}
		resp, err := client.Do(req)
		if err != nil {
			return false, "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false, "", fmt.Errorf("answered %s", resp.Status)
		}
		var v struct {
			Host, Group, Edge string
			Serves            bool
			Status            string
		}
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
			return false, "", err
		}
		if v.Host != w || v.Group != name || v.Edge != g.Home {
			return false, "", fmt.Errorf("answered for %s about group %s at %s", v.Host, v.Group, v.Edge)
		}
		return v.Serves, v.Status, nil
	}
	p.Held = func() bool { _, held := readHold(name); return held }
	return p
}

// policyConfig names the group for the policy's messages, as host self runs its plans: the hosts' nicknames (the backup is self when it is one of
// the group's, else the first), and what moves.
func policyConfig(m *manifest.Manifest, name, self string) failover.Config {
	g := m.FailoverGroups[name]
	backup := g.Backups[0]
	if slices.Contains(g.Backups, self) {
		backup = self
	}
	nick := func(h string) string {
		if n := m.Hosts[h].Nickname; n != "" {
			return n
		}
		return h
	}
	return failover.Config{Group: name, Home: nick(g.Home), Backup: nick(backup), What: strings.Join(m.GroupServices(name), ", ")}
}

// startShadow runs the shadow decider of every group this host decides. It only records; nothing it does reaches another host or Cloudflare
// beyond the three reads of the checks.
func startShadow(ctx context.Context, m *manifest.Manifest, self, home string) func() {
	groups := shadowGroups(m, self)
	if len(groups) == 0 {
		return func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		log.Printf("shadow: %v; the shadow decider is off", err)
		return func() {}
	}
	token := tokenFile(m, home)
	if _, err := token(); err != nil && m.Cloudflare != nil {
		log.Printf("shadow: no Cloudflare token (%v): the pool check will read as unknown", err)
	}
	for _, name := range groups {
		g := m.FailoverGroups[name]
		p := probesFor(m, name, self, home)
		taken := failover.TakeoverPath(dataDir(), name)
		s := &failover.Shadow{Group: name, Config: policyConfig(m, name, self), Observe: p.Observe, DB: db, Logf: log.Printf, Plan: shadowPlan(m, name, self, home),
			Paused: func() bool { _, on, _ := failover.ReadTakeover(taken); return on }} // taken over: the live decider judges it
		if b := g.Backups[0]; b == self {
			marker := m.GroupMarker(name)
			if !filepath.IsAbs(marker) {
				marker = filepath.Join(home, marker)
			}
			s.Marker = func() bool { _, err := os.Stat(marker); return err == nil }
		}
		third := "pool " + g.Check.Pool + ", the witnesses' view recorded beside it"
		if g.Check.Pool == "" {
			third = "no pool: the witnesses' view of it is the third check"
		}
		log.Printf("shadow: deciding group %s in dry-run (checks %s at %s, tailnet %s with %v as witnesses, %s); nothing is sent or done",
			name, g.Check.URL, m.Hosts[g.Home].Public, m.Hosts[g.Home].Tailnet, p.Witnesses, third)
		// the plans are built now as well as when the policy decides: a manifest they cannot be built from shows at the deploy, not in an outage
		for _, k := range []failover.Kind{failover.KindPromote, failover.KindFailback} {
			if d, err := s.Plan(k); err != nil {
				log.Printf("shadow: group %s: its %s plan cannot be built: %v", name, k, err)
			} else {
				log.Printf("shadow: group %s: %s", name, d)
			}
		}
		go s.Run(ctx)
	}
	return func() { db.Close() }
}

const failoverUsage = `Usage: hermes failover check [--second-opinion] <group>   the three checks of a group's home now (read-only; --second-opinion asks the witnesses)
       hermes failover status [--json]        each group this host decides: the live decider's state, or the shadow's while not taken over
       hermes failover events [-g group] [-n N] [--since 24h]   what the decider saw and decided, oldest first
       hermes failover report [-g group] [--since 168h] [--bash-log file]   its decisions against the bash watcher's rev.log (exit 1 if they disagree)
       hermes failover check-standby [--json] <group>   whether this backup can start the group's services: compose files, external networks, images and
                                       build contexts, version skew against the home, standby data, disk, prune (read-only; exit 1 on a failure)
       hermes failover archives [--verify] [--json] [group ...]   the archives failbacks to this host left in ~/.hermes-failback (its data from
                                       before each), newest first; --verify reads each one through (read-only)
       hermes failover takeover [--check] <group>   Hermes decides the group from now on (docs/rollout/failover.md, M4e): the takeover file on, once the live
                                       decider runs, the home is healthy, the plans build and the standby is ready. --check only says whether it can be done now.
       hermes failover takeover --undo [--check] <group>   Hermes stops deciding the group on this host (before a planned move of it here, or where
                                       the manifest no longer has this host decide it): refused while the group is promoted, down or drilled,
                                       or a request or plan of it is open
       hermes failover drill [--for 60m] start|home|end <group>   drill mode, on the group's decider: its home seen as down, then healthy again;
                                       the real requests and plans follow (docs/rollout/failover.md, M4d E4e). A real group must be taken over first, and "start"
                                       has its home stop its services. It ends on its own after an hour.
       hermes failover fence <group>          what the home's fence sees and would do now: the backup's marker, how fresh, the copies running here, and
                                       what the backup, asked now, says before anything would be stopped
                                       (read-only; the daemon's fence is failover_groups.<g>.fence: off, dry-run (default) or on)
       hermes failover self-fence <group>     what the home's self-fence sees now: the internet, its decider (and what it says of the group),
                                       the pool when fenced, and what it would decide (read-only)
       hermes failover move [--plan] <group>  a planned move of the group to this host, its first backup (docs/rollout/gitea-move.md): the home stops the
                                       group's services, their last copy is installed here, they start here, the group's DNS target is pointed here
       hermes failover plans [--json] [-n N] [group]   the promotions, failbacks and other plans this host recorded, and how each ended (read-only)
       hermes failover resolve [--undo] <plan>   ends a promotion, failback or move that Hermes cannot finish itself, on the backup it ran on: it is
                                       recorded as done or undone by what this host holds (the marker, the copies, the DNS target), and
                                       refused while those disagree. --undo undoes a promotion, also when its copies here may hold writes
       hermes failover hold <group> <why...>  a person is in charge of the group (on any of its deciders, which tells the others): nothing is
                                       promoted or failed back until hermes failover release <group>; the hold file takes the disabled
                                       pool's place (docs/flip.md, step 4; docs/rollout/second-backup.md, "A hold on every decider")
       hermes failover release <group>        end a hold on the group (on any of its deciders, which tells the others)

Taken-over groups are decided and moved by Hermes (docs/rollout/failover.md); groups not taken over run the shadow decider in dry-run only.
`

func runFailover(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, failoverUsage)
		return 2
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("failover "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", defaultStatePath(), "state database")
	var group *string
	var n *int
	var since *time.Duration
	var asJSON *bool
	switch sub {
	case "check":
		return failoverCheck(args, stdout, stderr)
	case "report":
		return failoverReport(args, stdout, stderr)
	case "install-root":
		return failoverInstallRoot(args, stderr)
	case "plan":
		return failoverPlan(args, stdout, stderr)
	case "ask":
		return failoverAsk(args, stdout, stderr)
	case "archives":
		return failoverArchives(args, stdout, stderr)
	case "check-standby":
		return failoverCheckStandby(args, stdout, stderr)
	case "takeover":
		return failoverTakeover(args, stdout, stderr)
	case "drill":
		return failoverDrill(args, stdout, stderr)
	case "fence":
		return failoverFence(args, stdout, stderr)
	case "self-fence":
		return failoverSelfFence(args, stdout, stderr)
	case "move":
		return failoverMove(args, stdout, stderr)
	case "plans":
		return failoverPlans(args, stdout, stderr)
	case "resolve":
		return failoverResolve(args, stdout, stderr)
	case "hold":
		return failoverHold(args, stdout, stderr)
	case "release":
		return failoverRelease(args, stdout, stderr)
	case "status":
		asJSON = fs.Bool("json", false, "print the states as JSON")
	case "events":
		group = fs.String("g", "", "only this group")
		n = fs.Int("n", 50, "at most this many (the newest)")
		since = fs.Duration("since", 7*24*time.Hour, "how far back")
	case "help", "-h", "--help":
		fmt.Fprint(stdout, failoverUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "hermes failover: unknown subcommand %q\n\n%s", sub, failoverUsage)
		return 2
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if _, err := os.Stat(*statePath); err != nil {
		fmt.Fprintf(stderr, "hermes: no state database at %s\n", *statePath)
		return 1
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	if sub == "events" {
		evs, err := db.FailoverEvents(ctx, *group, time.Now().Add(-*since), *n)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TIME\tGROUP\tKIND\tDETAIL")
		for _, e := range evs {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.At.Format("2006-01-02 15:04 UTC"), e.Group, e.Kind, e.Detail)
		}
		tw.Flush()
		return 0
	}
	return failoverStatus(ctx, db, filepath.Dir(*statePath), *asJSON, stdout, stderr)
}

// shadowStatus is one group's line of `hermes failover status`.
type shadowStatus struct {
	Group   string          `json:"group"`
	Decider string          `json:"decider"`         // "bash": the bash watcher decides and this is the shadow's state as if it had acted; "hermes": taken over; "drill": a drill group
	Since   *time.Time      `json:"since,omitempty"` // when Hermes took the group over
	Updated time.Time       `json:"updated"`
	State   json.RawMessage `json:"state,omitempty"`
}

// failoverStatus lists each group this host judges: the shadow's state of a group its bash watcher decides, the live decider's of one that has been
// taken over (the takeover file in dataDir), which is the group's real state.
func failoverStatus(ctx context.Context, db *state.DB, dataDir string, asJSON bool, stdout, stderr io.Writer) int {
	evs, err := db.FailoverEvents(ctx, "", time.Time{}, 0)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	seen := map[string]bool{}
	lastChecks := map[string]string{}
	drilled := map[string]bool{} // groups that have recorded drill events: a drill group, or a taken-over group that was drilled
	for _, e := range evs {
		if strings.HasPrefix(e.Group, "dns:") || strings.HasPrefix(e.Group, update.LocalPrefix) {
			continue // a live target's (hermes dns live), or the update of a service outside the groups (hermes update), not a group's
		}
		seen[e.Group] = true
		if e.Kind == "checks" {
			lastChecks[e.Group] = e.Detail
		}
		if e.Kind == "drill" {
			drilled[e.Group] = true
		}
	}
	var groups []string
	for g := range seen {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	var out []shadowStatus
	for _, g := range groups {
		key, row := g, shadowStatus{Group: g, Decider: "bash"}
		if drilled[g] {
			row.Decider = "drill" // not taken over (below), and it has drilled: a drill group, whose state is its drill runner's, not a shadow's
		}
		tk, taken, err := failover.ReadTakeover(failover.TakeoverPath(dataDir, g))
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		if taken {
			key, row.Decider, row.Since = failover.LiveStateKey(g), "hermes", &tk.Since
		}
		raw, updated, err := db.LoadShadow(ctx, key)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		if raw != nil || taken { // a group just taken over has no state until its first run
			row.Updated, row.State = updated, raw
			out = append(out, row)
		}
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return 0
	}
	if len(out) == 0 {
		fmt.Fprintln(stderr, "hermes: this host runs no shadow decider (it decides no group with a check)")
		return 1
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "GROUP\tDECIDER\tSTATE\tSINCE\tOPEN REQUEST\tCHECKS\tLAST RUN")
	for _, s := range out {
		var st failover.State
		if s.State != nil {
			if err := json.Unmarshal(s.State, &st); err != nil {
				fmt.Fprintf(stderr, "hermes: group %s: %v\n", s.Group, err)
				return 1
			}
		}
		decider, lastRun := "bash (shadow: would be)", s.Updated.Format("2006-01-02 15:04 UTC")
		if s.Decider == "drill" {
			decider = "drill group (drill mode only)"
		}
		if s.Decider == "hermes" {
			decider = "hermes since " + s.Since.UTC().Format("15:04")
			if s.State == nil {
				lastRun = "no run yet"
			}
		}
		where, since, req := "at home", "-", "-"
		if st.Promoted {
			where = "promoted"
			if !st.UpSince.IsZero() {
				since = "home healthy since " + st.UpSince.Format("15:04")
			}
		} else if !st.DownSince.IsZero() {
			since = "home down since " + st.DownSince.Format("15:04")
		}
		for _, r := range []*failover.Request{st.Promote, st.Failback} {
			if r != nil {
				req = fmt.Sprintf("%s since %s", r.ID, r.At.Format("15:04"))
				if r.Rejected {
					req += " (held)"
				}
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Group, decider, where, since, req, lastChecks[s.Group], lastRun)
	}
	tw.Flush()
	// a promotion that is done but could not start some services (docs/rollout/failover.md, "A degraded promotion"): said under the table, since it is the thing
	// a person has to act on
	for _, s := range out {
		var st failover.State
		if s.State == nil || json.Unmarshal(s.State, &st) != nil || !st.Promoted {
			continue
		}
		plans, err := db.Plans(ctx, s.Group, 20)
		if err != nil {
			continue
		}
		for _, p := range plans {
			if p.Kind != failback.KindPromote {
				continue
			}
			if p.Status == state.PlanDone {
				for _, f := range executor.DecodeDegraded(p.Error) {
					fmt.Fprintf(stdout, "group %s: promoted, but %s is not started: %s\n", s.Group, failover.ServiceName(f.Step), f.Err)
				}
			}
			break // the latest promotion only
		}
	}
	return 0
}

// failoverCheck is `hermes failover check <group>`: the three checks once, as `watch-*.sh --check` prints them.
func failoverCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	manifestPath := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	force := fs.Bool("second-opinion", false, "treat this host's own ping as failed, to ask the witnesses (read-only)")
	rest, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	if len(rest) != 1 {
		fmt.Fprint(stderr, failoverUsage)
		return 2
	}
	mp := *manifestPath
	if mp == "" {
		if mp = defaultManifestPath(); mp == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 1
		}
	}
	m, err := loadManifest(mp)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	g, ok := m.FailoverGroups[rest[0]]
	if !ok || g.Check == nil {
		fmt.Fprintf(stderr, "hermes: group %q has no check in the manifest\n", rest[0])
		return 1
	}
	home, _ := os.UserHomeDir()
	self := catalog.Self(m)
	p := probesFor(m, rest[0], self, home)
	if *force {
		p.Ping = func(context.Context, string) error { return errors.New("forced to fail (--second-opinion)") }
	}
	fmt.Fprintf(stdout, "group %s, home %s: %s\n", rest[0], g.Home, p.Observe(context.Background()))
	return 0
}

// failoverReport is `hermes failover report`: the shadow's decisions against the bash watcher's, from the shadow's first event (or --since, if
// later) on. The gate of M4c is a week of this exiting 0. A drill group (manifest `drill: true`) has no bash watcher to agree with and is listed, not
// compared; without a manifest it cannot be told apart, so it is compared like the rest (and the report says so).
func failoverReport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", defaultStatePath(), "state database")
	group := fs.String("g", "", "only this group")
	since := fs.Duration("since", 7*24*time.Hour, "how far back")
	home, _ := os.UserHomeDir()
	bashLog := fs.String("bash-log", filepath.Join(home, "docker/failover/rev.log"), "the bash watcher's log")
	tolerance := fs.Duration("tolerance", 2*time.Minute, "how far apart the same decision may be (the cron minute against Hermes's)")
	manifestPath := fs.String("manifest", "", "the manifest, to tell drill groups (no bash watcher, not compared) from the rest (default: the host's installed one)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	drills := map[string]bool{}
	if mp := firstNonEmpty(*manifestPath, defaultManifestPath()); mp == "" {
		fmt.Fprintf(stderr, "hermes: warning: no manifest found (looked in %v), so drill groups cannot be told apart and are compared like the others\n", manifestSearch())
	} else if m, err := loadManifest(mp); err != nil {
		fmt.Fprintf(stderr, "hermes: warning: %v, so drill groups cannot be told apart and are compared like the others\n", err)
	} else {
		for name, g := range m.FailoverGroups {
			drills[name] = g.Drill
		}
	}
	if _, err := os.Stat(*statePath); err != nil {
		fmt.Fprintf(stderr, "hermes: no state database at %s\n", *statePath)
		return 1
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	from := time.Now().Add(-*since)
	evs, err := db.FailoverEvents(ctx, *group, time.Time{}, 0)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	first := map[string]time.Time{}
	shadow := map[string][]failover.Entry{}
	for _, e := range evs {
		if _, ok := first[e.Group]; !ok {
			first[e.Group] = e.At
		}
		if e.Kind != "log" || e.At.Before(from) {
			continue
		}
		if d, ok := failover.Classify(e.Detail); ok {
			shadow[e.Group] = append(shadow[e.Group], failover.Entry{At: e.At, Decision: d, Text: e.Detail})
		}
	}
	if len(first) == 0 {
		fmt.Fprintln(stderr, "hermes: no shadow events on this host (it shadows no group, or has not run yet)")
		return 1
	}
	f, err := os.Open(*bashLog)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: the bash watcher's log: %v\n", err)
		return 1
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	var groups []string
	for g := range first {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	code := 0
	for _, g := range groups {
		if drills[g] {
			fmt.Fprintf(stdout, "group %s: a drill group, no bash watcher: not compared (%d shadow decisions)\n", g, len(shadow[g]))
			continue
		}
		start := first[g]
		if from.After(start) {
			start = from
		}
		bash := failover.ParseBashLog(strings.NewReader(string(raw)), start)
		c := failover.Compare(bash, shadow[g], *tolerance, failover.DefaultApprove)
		verdict := "agree"
		if !c.Agree() {
			verdict, code = "DISAGREE", 1
		}
		days := time.Since(start).Hours() / 24
		fmt.Fprintf(stdout, "group %s: %s, from %s (%.1f days): %d decisions matched, %d only in the bash log, %d only in the shadow\n", g, verdict,
			start.Format("2006-01-02 15:04 UTC"), days, len(c.Matched), len(c.OnlyBash), len(c.OnlyShadow))
		for _, p := range c.Matched {
			if p.Expected != "" {
				fmt.Fprintf(stdout, "  expected  %s %s: %s\n", p.Shadow.At.Format("01-02 15:04"), p.Shadow.Decision, p.Expected)
			}
		}
		for _, e := range c.OnlyBash {
			fmt.Fprintf(stdout, "  bash only %s %s\n", e.At.Format("01-02 15:04"), e.Text)
		}
		for _, e := range c.OnlyShadow {
			fmt.Fprintf(stdout, "  shadow only %s %s\n", e.At.Format("01-02 15:04"), e.Text)
		}
	}
	return code
}

// firstNonEmpty returns the first argument that is not empty.
func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// newLender is the lending window of a host that is a backup of some group (docs/rollout/failover.md, M4d E3), nil on any other. What a crashed run left is
// removed first: a window never survives a restart, the plan that opened it opens it again.
func newLender(m *manifest.Manifest, self string) *replicate.Lender {
	for _, g := range m.FailoverGroups {
		if slices.Contains(g.Backups, self) {
			out := filepath.Join(dataDir(), "lend")
			os.RemoveAll(out)
			return &replicate.Lender{Out: out, Logf: log.Printf}
		}
	}
	return nil
}

// failoverInstallRoot carries out a failback's install spec (docs/rollout/failover.md, M4d, E3c). It is what the receive plan runs as root in the helper
// container, not a command for a person: the plan writes the spec, mounts the home directory and this binary, and runs it.
func failoverInstallRoot(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover install-root", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", "", "the home directory, as mounted")
	specPath := fs.String("spec", "", "the install spec")
	restore := fs.Bool("restore", false, "undo the install")
	clear := fs.Bool("clear", false, "remove what an earlier failback set aside")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *home == "" || *specPath == "" || (*restore && *clear) {
		fmt.Fprintln(stderr, "hermes failover install-root: --home and --spec, and at most one of --restore and --clear")
		return 2
	}
	spec, err := failback.ReadInstallSpec(*specPath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	in := &failback.Installer{Home: *home}
	switch {
	case *restore:
		err = in.Restore(spec)
	case *clear:
		err = in.Clear(spec)
	default:
		err = in.Install(spec)
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	return 0
}

// failoverPlan prints a group's plan as this host would run it (docs/rollout/failover.md, M4d, E4): its steps in order, the point of no return marked. It
// builds the plan and runs nothing.
func failoverPlan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	manifestPath := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "build the plan as this host would (default: this host); a receive is built as the group's home")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(stderr, "usage: hermes failover plan [--manifest FILE] [--host NAME] <group> promote|failback|receive")
		return 2
	}
	group, kind := fs.Arg(0), fs.Arg(1)
	path := *manifestPath
	if path == "" {
		path = defaultManifestPath()
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	g, ok := m.FailoverGroups[group]
	if !ok {
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return 1
	}
	self := *host
	if self == "" {
		switch kind {
		case failback.KindReceive:
			self = g.Home
		default:
			if len(g.Backups) > 0 {
				self = g.Backups[0]
			}
		}
	}
	home := "/home/" + "<user>"
	if h, err := os.UserHomeDir(); err == nil {
		home = h
	}
	steps := roomSteps(m, group, self, home)
	var p executor.Plan
	switch kind {
	case failback.KindPromote:
		p, err = failback.PromotePlan(failback.Backup{M: m, Group: group, Self: self, HomeDir: home, Steps: steps})
	case failback.KindFailback:
		p, err = failback.FailbackPlan(failback.Backup{M: m, Group: group, Self: self, HomeDir: home, Steps: steps})
	case failback.KindReceive:
		if g.Home != self {
			err = fmt.Errorf("%s is not group %s's home", self, group)
			break
		}
		p, err = failback.ReceivePlan(failback.Receive{M: m, Group: group, HomeDir: home, Steps: steps, Stager: &replicate.Stager{}}, group+"-receive-<the backup's plan>")
	default:
		fmt.Fprintf(stderr, "hermes failover plan: %q is not promote, failback or receive\n", kind)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "group %s %s, on %s (%d steps):\n", group, kind, self, len(p.Steps))
	for i, st := range p.Steps {
		mark := ""
		if st.Commit {
			mark = "   <- the point of no return"
		}
		if st.Optional {
			mark += "   (if it fails the rest still run: the promotion ends degraded)"
		}
		undo := " "
		if st.Undo != nil {
			undo = "↺"
		}
		fmt.Fprintf(stdout, "%3d %s %s%s\n", i+1, undo, st.Name, mark)
	}
	fmt.Fprintln(stdout, "↺: undone, newest first, when a later step fails before the point of no return")
	for _, st := range p.Steps {
		if st.Optional {
			fmt.Fprintln(stdout, "After the point of no return a step that fails is recorded and the plan goes on; it ends done, promoted, with the services that did not start named and tried again (docs/rollout/failover.md, \"A degraded promotion\").")
			break
		}
	}
	if kind == failback.KindPromote && steps.Room != nil {
		if r, err := failback.RoomOn(m, group, self); err == nil {
			verdict := "fits"
			if !r.Fits() {
				verdict = "DOES NOT FIT: the promotion would be refused"
			}
			fmt.Fprintf(stdout, "room on %s: %s (%s)\n", self, verdict, r)
		}
	}
	return 0
}

// shadowPlan builds the plan the decider would run for a group's promotion or failback, from the manifest it runs, and describes it for the
// shadow's record. The plans run on the decider, which must be one of the group's backups: a decider that is not would have to ask one, which is
// not built.
func shadowPlan(m *manifest.Manifest, group, self, home string) func(failover.Kind) (string, error) {
	return func(kind failover.Kind) (string, error) {
		g := m.FailoverGroups[group]
		if !slices.Contains(g.Backups, self) {
			return "", fmt.Errorf("the plans run on a backup of the group, and %s is not one: asking another host to run them is not built", self)
		}
		b := failback.Backup{M: m, Group: group, Self: self, HomeDir: home, Steps: roomSteps(m, group, self, home)}
		var p executor.Plan
		var err error
		switch kind {
		case failover.KindPromote:
			// the room check only reads: the shadow runs it at its decision, as the plan would
			if b.Steps.Room != nil {
				r, rerr := failback.RoomOn(m, group, self)
				if rerr != nil {
					return "", rerr
				}
				if !r.Fits() {
					return "", fmt.Errorf("no room: %s", r)
				}
				p, err = failback.PromotePlan(b)
				if err != nil {
					return "", err
				}
				return failback.Describe(p) + "; room: " + r.String(), nil
			}
			p, err = failback.PromotePlan(b)
		case failover.KindFailback:
			p, err = failback.FailbackPlan(b)
		default:
			return "", fmt.Errorf("no plan for %q", kind)
		}
		if err != nil {
			return "", err
		}
		return failback.Describe(p), nil
	}
}

// roomSteps are the steps of a promotion on host self, with its room check (docs/rollout/failover.md, E4c: budgets against memory less a margin) when the
// manifest gives the host's memory.
func roomSteps(m *manifest.Manifest, group, self, home string) *executor.Steps {
	st := &executor.Steps{Home: home}
	if m.Hosts[self].RAMMB > 0 {
		st.Room = failback.RoomCheck(m, group, self)
	}
	return st
}
