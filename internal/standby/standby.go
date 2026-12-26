// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package standby checks that a group's backup host can start the group's services before it has to (docs/rollout/failover.md, "The standby readiness check").
// It is strictly read-only: it reads the compose files, Docker's lists, the disk, the replica records and the crontab, and starts nothing.
//
// Found in group A's first drill (2026-10-22): the promotion stalled on a Docker network Heracles did not have (hooks_net), on Kutt, which is built
// from source and had neither build context nor image there, and had to pull Gitea's image while the group was down; and four services ran another
// image than the home's. Each showed as a failed step mid-plan. This is the same list, asked on a quiet day.
package standby

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Status is how a check came out.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn" // it may work, slowly or in another version: a person should look
	Fail Status = "fail" // it cannot work
)

// HomeUnasked is the check of a report whose home could not be asked which images it runs (it was restarting, or down): skew was not judged,
// which is not skew.
const HomeUnasked = "home"

// Result is one check of one service ("" for a check of the whole group or host).
type Result struct {
	Service string `json:"service,omitempty"`
	Check   string `json:"check"` // compose, network, image, build, skew, data, disk, prune
	Status  Status `json:"status"`
	Detail  string `json:"detail"`
}

// Report is what a check found.
type Report struct {
	Group   string    `json:"group"`
	Host    string    `json:"host"`
	At      time.Time `json:"at"`
	Results []Result  `json:"results"`
}

// With returns the results of the given status, in order.
func (r Report) With(s Status) []Result {
	var out []Result
	for _, x := range r.Results {
		if x.Status == s {
			out = append(out, x)
		}
	}
	return out
}

// Ready is whether nothing failed (warnings do not make a standby unready).
func (r Report) Ready() bool { return len(r.With(Fail)) == 0 }

// Problems are the failed checks as one line each, for a refusal: "gitea: network hooks_net (external) does not exist".
func (r Report) Problems() []string { return lines(r.With(Fail)) }

// Warnings are the warnings as one line each.
func (r Report) Warnings() []string { return lines(r.With(Warn)) }

func lines(rs []Result) []string {
	var out []string
	for _, x := range rs {
		where := x.Service
		if where == "" {
			where = "standby"
		}
		out = append(out, fmt.Sprintf("%s: %s: %s", where, x.Check, x.Detail))
	}
	return out
}

// Summary is the failures and warnings in a few lines, for a notice; "" when there is nothing to say.
func (r Report) Summary() string {
	var b strings.Builder
	for _, l := range r.Problems() {
		b.WriteString("FAIL " + l + "\n")
	}
	for _, l := range r.Warnings() {
		b.WriteString("warn " + l + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Compose is what `docker compose config --format json` says about a compose directory, reduced to what a promotion needs.
type Compose struct {
	Project  string
	Services map[string]ComposeService
	Networks map[string]ComposeNetwork
	// Hashes are its compose services' keys, hashed (Hashes): what is compared with the home's.
	Hashes map[string]string
}

// ComposeService is one service of it.
type ComposeService struct {
	Image    string
	Build    *ComposeBuild
	Networks []string        // the keys of the networks it joins
	Volumes  []ComposeVolume // what it mounts, as compose resolved it
	// NetworkMode is its network_mode: "service:<name>" runs it in another compose service's network ("" when it has none).
	NetworkMode string
}

// ComposeVolume is one mount of a compose service: Type "bind" (Source an absolute host path), "volume" (Source a volume's name, "" for an
// anonymous one) or another compose type; Target is the path inside the container, ReadOnly that the container cannot write to it.
type ComposeVolume struct {
	Type, Source, Target string
	ReadOnly             bool
}

// ComposeBuild is a service's build: the context directory (absolute) and the Dockerfile in it.
type ComposeBuild struct{ Context, Dockerfile string }

// ComposeNetwork is a network the project declares.
type ComposeNetwork struct {
	Name     string
	External bool
}

// Checker holds everything a check reads. Every source is injected: the real ones are in cmd/hermes, the tests use fakes.
type Checker struct {
	M     *manifest.Manifest
	Group string
	Self  string // the backup host this runs on
	Home  string // its home directory: the manifest's compose directories are relative to it

	Docker interface {
		Images(context.Context) ([]dockeract.Image, error)
		Networks(context.Context) ([]dockeract.Network, error)
		RootDir(context.Context) (string, error)
	}
	// Compose reads a compose directory (an error: its files, an env_file or a variable is not right).
	Compose func(ctx context.Context, dir string) (Compose, error)
	// Stat is os.Stat unless a test sets it.
	Stat func(string) (fs.FileInfo, error)
	// FreeBytes is the free space on the filesystem that holds path.
	FreeBytes func(path string) (uint64, error)
	// Refreshed is when one part of a service's standby copy Hermes installs (a database name, or "<tree>/") was last refreshed (a run that
	// installed it or found it current), and how often it should be; ok false when there is no record.
	Refreshed func(ctx context.Context, service, part string) (at time.Time, every time.Duration, ok bool, err error)
	// HomeImages is the image ID the home runs for each image reference of the group's services (empty when it cannot be asked: the skew is then
	// not judged). Optional.
	HomeImages func(ctx context.Context) (map[string]string, error)
	// HomeCompose is the hashed keys of a service's compose on its home (Hashes), to report a standby's compose drifting from the home's; nil maps
	// mean the home has none to give. Optional.
	HomeCompose func(ctx context.Context, service string) (map[string]string, error)
	// Crontab is this user's crontab, to look for a prune that would remove the standby images. Optional.
	Crontab func() (string, error)
	// CrontabBlind says the crontab cannot be read from where this runs, and that this is not a finding: the daemon runs with NoNewPrivileges, so the
	// setgid crontab command is refused, which says nothing about the host. The prune task is still judged and the result says the crontab was not.
	// A check run from a shell leaves it false: there an unreadable crontab is a warning.
	CrontabBlind bool
	Now          func() time.Time
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Checker) stat(p string) (fs.FileInfo, error) {
	if c.Stat != nil {
		return c.Stat(p)
	}
	return os.Stat(p)
}

func (c *Checker) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.Home, p)
}

// DefaultDiskLow is the free space under which the standby is not ready when the host sets no disk-guard.
const DefaultDiskLow = 5 << 30

// Run makes every check and returns the report. An error is a problem with the check itself (the group is unknown), not a finding.
func (c *Checker) Run(ctx context.Context) (Report, error) {
	g, ok := c.M.FailoverGroups[c.Group]
	if !ok {
		return Report{}, fmt.Errorf("no failover group %q", c.Group)
	}
	if !slices.Contains(g.Backups, c.Self) {
		return Report{}, fmt.Errorf("%s is not a backup of group %s (%v): a promotion runs on one of them", c.Self, c.Group, g.Backups)
	}
	rep := Report{Group: c.Group, Host: c.Self, At: c.now()}
	add := func(service, check string, st Status, f string, a ...any) {
		rep.Results = append(rep.Results, Result{Service: service, Check: check, Status: st, Detail: fmt.Sprintf(f, a...)})
	}

	images, err := c.Docker.Images(ctx)
	if err != nil {
		return rep, fmt.Errorf("listing images: %w", err)
	}
	nets, err := c.Docker.Networks(ctx)
	if err != nil {
		return rep, fmt.Errorf("listing networks: %w", err)
	}
	local := map[string]string{} // image reference (repo:tag, or repo@sha256:...) -> ID
	for _, im := range images {
		for _, t := range im.Tags {
			local[t] = im.ID
		}
		for _, d := range im.Digests {
			local[d] = im.ID
		}
	}
	have := map[string]bool{}
	for _, n := range nets {
		have[n.Name] = true
	}
	var home map[string]string
	if c.HomeImages != nil {
		if h, err := c.HomeImages(ctx); err == nil {
			home = h
		} else {
			add("", HomeUnasked, Warn, "the home could not be asked which images it runs (%v): version skew is not judged", err)
		}
	}

	used := map[string]string{}  // every image reference a standby service uses -> a service that does, for the prune check
	seenNet := map[string]bool{} // by compose project
	visited := map[string]Compose{}
	var order []string
	names := map[string][]string{} // the compose services a promotion starts, by manifest service
	c.walk(ctx, add, func(id, label string, cfg Compose, n string, s ComposeService) {
		if _, ok := visited[id]; !ok {
			order = append(order, id)
		}
		visited[id] = cfg
		names[id] = append(names[id], n)
		for _, key := range s.Networks {
			def, ok := cfg.Networks[key]
			name := key
			if ok && def.Name != "" {
				name = def.Name
			}
			if !ok || !def.External || seenNet[id+"\x00"+name] {
				continue // compose creates the others itself
			}
			seenNet[id+"\x00"+name] = true
			if have[name] {
				add(label, "network", OK, "external network %s exists", name)
			} else {
				add(label, "network", Fail, "external network %s does not exist on %s: compose up would stop with 'declared as external, but could not be found'", name, c.Self)
			}
		}
		c.checkImage(label, cfg, n, s, local, home, used, add)
	})
	c.checkTags(used, home, add)
	for _, id := range order {
		c.checkDrift(ctx, id, visited[id], names[id], add)
	}
	c.checkData(ctx, add)
	c.checkDisk(ctx, add)
	c.checkPrune(used, add)
	return rep, nil
}

// walk visits each compose service a promotion would start on this standby, in order, with its manifest service id and its label ("id" or
// "id/compose service"). What keeps a service from being read is added as a failed compose check.
func (c *Checker) walk(ctx context.Context, add func(string, string, Status, string, ...any), visit func(id, label string, cfg Compose, name string, s ComposeService)) {
	for _, id := range c.M.GroupServices(c.Group) {
		svc := c.M.Services[id]
		dir := c.abs(svc.ComposeDir(c.Self))
		var only []string // the compose services a promotion starts: a live service's standby containers, else all of them
		if svc.Home == "" {
			only = svc.StandbyContainers[c.Self]
		}
		if st, err := c.stat(dir); err != nil || !st.IsDir() {
			add(id, "compose", Fail, "the compose directory %s is not on %s", dir, c.Self)
			continue
		}
		cfg, err := c.Compose(ctx, dir)
		if err != nil {
			add(id, "compose", Fail, "docker compose cannot read %s: %v", dir, oneLine(err))
			continue
		}
		add(id, "compose", OK, "%s reads", dir)
		names := make([]string, 0, len(cfg.Services))
		for n := range cfg.Services {
			names = append(names, n)
		}
		sort.Strings(names)
		if len(only) > 0 {
			var keep []string
			for _, want := range only {
				if _, ok := cfg.Services[want]; ok {
					keep = append(keep, want)
				} else {
					add(id, "compose", Fail, "the compose project has no service %q, which a promotion starts", want)
				}
			}
			names = keep
		}
		for _, n := range names {
			label := id
			if n != id {
				label = id + "/" + n
			}
			visit(id, label, cfg, n, cfg.Services[n])
		}
	}
}

// Use is one image a promotion would start on this standby.
type Use struct {
	Label   string // the manifest's service, or service/compose service
	Service string // the manifest's service
	Compose string // the compose service
	Dir     string // its compose directory (absolute)
	Ref     string // as Docker lists it (Normalize)
	Built   bool   // compose builds it from source: no registry has it
}

// Uses are the images a promotion would start here (with Self the home instead: the images the home's services run), one per reference (the first
// service that uses it names it), and the services whose compose project cannot be read (as failed results), so that a caller acting on the images
// knows what it did not see.
func (c *Checker) Uses(ctx context.Context) ([]Use, []Result, error) {
	if _, ok := c.M.FailoverGroups[c.Group]; !ok {
		return nil, nil, fmt.Errorf("no failover group %q", c.Group)
	}
	var unread []Result
	add := func(service, check string, st Status, f string, a ...any) {
		if st == Fail {
			unread = append(unread, Result{Service: service, Check: check, Status: st, Detail: fmt.Sprintf(f, a...)})
		}
	}
	var out []Use
	seen := map[string]bool{}
	c.walk(ctx, add, func(id, label string, cfg Compose, n string, s ComposeService) {
		ref := imageRef(cfg, n, s)
		if ref == "" || seen[ref] {
			return
		}
		seen[ref] = true
		out = append(out, Use{Label: label, Service: id, Compose: n, Dir: c.abs(c.M.Services[id].ComposeDir(c.Self)), Ref: ref, Built: s.Build != nil})
	})
	return out, unread, nil
}

// imageRef is the image a compose service runs, as Docker lists it ("" when it names none).
func imageRef(cfg Compose, name string, s ComposeService) string {
	ref := s.Image
	if ref == "" && s.Build != nil {
		ref = cfg.Project + "-" + name // compose's tag for an image it builds and nobody named
	}
	return Normalize(ref)
}

// checkImage is the image of one compose service: present, or buildable, or neither; and the same as the home's.
func (c *Checker) checkImage(label string, cfg Compose, name string, s ComposeService, local, home map[string]string, used map[string]string, add func(string, string, Status, string, ...any)) {
	ref := imageRef(cfg, name, s)
	if ref == "" {
		add(label, "image", Warn, "the service names no image and no build: nothing to check")
		return
	}
	used[ref] = label
	id, present := local[ref]
	if !present {
		id, present = local[digestRef(ref)] // repo:tag@sha256:... is pulled, and listed, by its digest alone
	}
	switch {
	case s.Build != nil:
		ctxDir, dockerfile := s.Build.Context, s.Build.Dockerfile
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		buildable := false
		if ctxDir != "" {
			if st, err := c.stat(filepath.Join(ctxDir, dockerfile)); err == nil && !st.IsDir() {
				buildable = true
			}
		}
		switch {
		case present:
			add(label, "build", OK, "the built image %s is on %s", ref, c.Self)
		case buildable:
			add(label, "build", Warn, "the built image %s is not on %s: a promotion would build it (slow, memory-hungry, and a different image from the home's)", ref, c.Self)
		default:
			add(label, "build", Fail, "the image %s is built from source and is neither on %s nor buildable there (no %s in %s)", ref, c.Self, dockerfile, ctxDir)
		}
	case present:
		add(label, "image", OK, "%s is on %s", ref, c.Self)
	default:
		add(label, "image", Warn, "%s is not on %s: a promotion would pull it while the group is down (slow, and the registry must be reachable)", ref, c.Self)
	}
	if homeID, ok := home[ref]; ok && present && homeID != "" && id != homeID {
		add(label, "skew", Warn, "%s is another image here (%s) than on the home (%s): a promotion would run another build, and a newer version may migrate the data forward so the home cannot read it back (`hermes update services --sync-standby %s` pulls the home's; an image each host built itself always differs: ship one image to both)", ref, short(id), short(homeID), c.Group)
	}
}

// checkTags is the skew checkImage cannot see: the home runs a service's image under another tag than the compose file here names (a move of the
// tag this host did not follow), so there is no image of one reference to compare.
func (c *Checker) checkTags(used, home map[string]string, add func(string, string, Status, string, ...any)) {
	named := map[string]bool{}
	for ref := range used {
		named[ref] = true
	}
	for _, ref := range slices.Sorted(maps.Keys(used)) {
		if _, ok := home[ref]; ok {
			continue
		}
		if other := OtherTags(ref, slices.Collect(maps.Keys(home)), named); len(other) > 0 {
			add(used[ref], "skew", Warn, "the compose file here names %s, but the home runs %s: a promotion would start another version on the home's data (`hermes update services --sync-standby %s` makes a move of the tag that this host missed; a tag changed by hand is changed here by hand too)",
				ref, strings.Join(other, " or "), c.Group)
		}
	}
}

// OtherTags are the references of ref's repository the home runs that nothing here names (named), sorted: what the home runs instead of ref, when it
// does not run ref itself.
func OtherTags(ref string, home []string, named map[string]bool) []string {
	var out []string
	for _, h := range home {
		if h != ref && !named[h] && imageref.Name(h) == imageref.Name(ref) {
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out
}

// checkData is each part of the standby copy of each service that keeps data: installed on this host by Hermes, and refreshed lately.
func (c *Checker) checkData(ctx context.Context, add func(string, string, Status, string, ...any)) {
	for _, id := range c.M.GroupServices(c.Group) {
		if why := c.M.CopyMissing(id, c.Self); why != "" {
			add(id, "data", Fail, "Hermes installs no copy of its data on %s: %s. A promotion would start it on whatever is there", c.Self, why)
			continue
		}
		svc := c.M.Services[id]
		if c.Refreshed == nil || svc.Replica == nil || !svc.Replica.Install {
			continue
		}
		for _, part := range svc.ReplicaSubjects() {
			at, every, ok, err := c.Refreshed(ctx, id, part)
			switch {
			case err != nil:
				add(id, "data", Warn, "%s: the replica records could not be read: %v", part, err)
			case !ok:
				add(id, "data", Fail, "%s: no record that Hermes has ever refreshed the standby copy", part)
			default:
				limit := max(20*time.Minute, 3*every+5*time.Minute) // the replica-standby-stale rule (docs/rollout/replication.md)
				if age := c.now().Sub(at); age > limit {
					add(id, "data", Fail, "%s: the standby copy was last refreshed %s ago (more than %s)", part, age.Round(time.Minute), limit)
				} else {
					add(id, "data", OK, "%s: refreshed %s ago", part, age.Round(time.Second))
				}
			}
		}
	}
}

// checkDisk is free space under Docker's data directory: a promotion pulls and writes there, and the disk guard stops the runners below its mark.
func (c *Checker) checkDisk(ctx context.Context, add func(string, string, Status, string, ...any)) {
	if c.FreeBytes == nil {
		return
	}
	root, err := c.Docker.RootDir(ctx)
	if err != nil {
		add("", "disk", Warn, "Docker's data directory is not known: %v", err)
		return
	}
	low := int64(DefaultDiskLow)
	if t := c.M.Hosts[c.Self].Maintenance; t != nil && t.DiskGuard != nil && t.DiskGuard.Low != "" {
		if n, err := manifest.ParseSize(t.DiskGuard.Low); err == nil {
			low = n
		}
	}
	free, err := c.FreeBytes(root)
	if err != nil {
		add("", "disk", Warn, "free space on %s cannot be read: %v", root, err)
		return
	}
	if int64(free) < low {
		add("", "disk", Fail, "%s has %s free, under the %s a promotion needs (the disk guard's mark)", root, human(int64(free)), human(low))
		return
	}
	add("", "disk", OK, "%s has %s free", root, human(int64(free)))
}

// checkPrune is whatever would remove the standby's images: Hermes's own prune task on this host, and a prune in its crontab.
func (c *Checker) checkPrune(used map[string]string, add func(string, string, Status, string, ...any)) {
	refs := make([]string, 0, len(used))
	for r := range used {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	danger := false
	if t := c.M.Hosts[c.Self].Maintenance; t != nil && t.Prune != nil && t.Prune.Mode != manifest.ModeOff {
		for _, ref := range refs {
			repo := imageref.Repo(ref) // name:tag@sha256:... too
			for _, pat := range t.Prune.CIImageTags {
				if ok, _ := path.Match(pat, repo); ok {
					add(used[ref], "prune", Fail, "%s matches the prune task's ci_image_tags %q: it would be removed when no container uses it", ref, pat)
					danger = true
				}
			}
		}
	}
	unread := false
	if c.Crontab != nil {
		ct, err := c.Crontab()
		if err != nil {
			if !c.CrontabBlind {
				add("", "prune", Warn, "the crontab cannot be read: %v", err)
			}
			unread = true
		}
		for _, l := range strings.Split(ct, "\n") {
			t := strings.TrimSpace(l)
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if strings.Contains(t, "prune") && (strings.Contains(t, " -a") || strings.Contains(t, "--all")) && strings.Contains(t, "docker") {
				add("", "prune", Fail, "a cron line removes every unused image, the standby's included (their containers are stopped by design): %s", t)
				danger = true
			}
		}
	}
	switch {
	case danger:
	case unread && c.CrontabBlind:
		add("", "prune", OK, "nothing in the prune task would remove the standby images (the crontab is not readable from the daemon: `hermes failover check-standby` in a shell reads it)")
	case !unread:
		add("", "prune", OK, "nothing in the prune task or the crontab would remove the standby images")
	}
}

// Normalize is an image reference as Docker lists it: a missing tag is :latest and a docker.io/ or library/ prefix is dropped.
func Normalize(ref string) string {
	if ref == "" || strings.Contains(ref, "@") {
		return ref
	}
	if i := strings.LastIndex(ref, ":"); i < 0 || i < strings.LastIndex(ref, "/") {
		ref += ":latest"
	}
	ref = strings.TrimPrefix(ref, "docker.io/")
	return strings.TrimPrefix(ref, "library/")
}

func short(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func human(n int64) string {
	const gib = 1 << 30
	return fmt.Sprintf("%.1f GiB", float64(n)/gib)
}

func oneLine(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 220 {
		s = s[:220] + "..."
	}
	return s
}

// checkDrift compares a service's compose here with its home's, key by key (Hashes), for the compose services a promotion starts here: a key only
// on one side, or different, is a warning, unless the manifest's compose_differs lists it (a difference the backup needs, docs/rollout/second-backup.md "Compose
// drift"). A home that cannot be asked is a warning too: the drift is then not judged.
func (c *Checker) checkDrift(ctx context.Context, id string, cfg Compose, names []string, add func(string, string, Status, string, ...any)) {
	svc := c.M.Services[id]
	if c.HomeCompose == nil || svc.Home == "" || svc.Home == c.Self {
		return
	}
	home, err := c.HomeCompose(ctx, id)
	switch {
	case err != nil:
		add(id, "drift", Warn, "%s could not be asked for its compose (%v): drift is not judged", svc.Home, oneLine(err))
		return
	case home == nil:
		return
	}
	in := func(k string) bool {
		for _, n := range names {
			if strings.HasPrefix(k, n+".") {
				return true
			}
		}
		return false
	}
	allowed := map[string]bool{}
	for _, k := range svc.ComposeDiffers {
		allowed[k] = true
	}
	var differ, allowedSeen []string
	seen := map[string]bool{}
	for _, side := range []map[string]string{cfg.Hashes, home} {
		for k := range side {
			if seen[k] || !in(k) {
				continue
			}
			seen[k] = true
			mine, here := cfg.Hashes[k]
			theirs, there := home[k]
			var what string
			switch {
			case !there:
				what = k + " (only here)"
			case !here:
				what = k + " (only on " + svc.Home + ")"
			case mine != theirs:
				what = k + " (differs)"
			default:
				continue
			}
			if allowed[k] {
				allowedSeen = append(allowedSeen, k)
			} else {
				differ = append(differ, what)
			}
		}
	}
	sort.Strings(differ)
	sort.Strings(allowedSeen)
	also := ""
	if len(allowedSeen) > 0 {
		also = fmt.Sprintf(" (allowed to differ by compose_differs: %s)", strings.Join(allowedSeen, ", "))
	}
	if len(differ) > 0 {
		add(id, "drift", Warn, "the compose differs from %s's: %s%s; line it up with the home's, or list a needed difference in compose_differs", svc.Home, strings.Join(differ, ", "), also)
		return
	}
	add(id, "drift", OK, "the compose matches %s's%s", svc.Home, also)
}

// digestRef turns repo:tag@sha256:... into repo@sha256:..., the form Docker lists an image's digests in. Any other reference is returned as it is.
func digestRef(ref string) string {
	repo, _, digest := imageref.Split(ref)
	if digest == "" {
		return ref
	}
	return repo + "@" + digest
}
