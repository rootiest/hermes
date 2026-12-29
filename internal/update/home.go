// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/imagever"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// What the home's plan says about one service (docs/rollout/failover.md, "Updating the home").
const (
	HomeUpdate   = "update"   // the registry has another image for the tag: --apply recreates the service on it
	HomeCurrent  = "current"  // the home runs what the tag points at
	HomeLocked   = "locked"   // version_lock holds it: updated only when named with --service
	HomeBuilt    = "built"    // built from source here: shipped by its own script, not pulled
	HomeStopped  = "stopped"  // not running here: an update starts nothing
	HomeNoHealth = "nohealth" // no way to tell it is healthy after the update: it needs a healthcheck, or the manifest's health.http or health.tcp
	HomeUnknown  = "unknown"  // the registry or Docker could not be asked
	HomeNoBackup = "nobackup" // a database of its compose project keeps its data where an update cannot archive it: a rollback could not restore it
	HomeBusy     = "busy"     // a CI runner while a CI job runs on the host: updated only when none runs
	HomePaired   = "paired"   // it runs on other hosts at once on shared data: one copy alone is not updated
	HomeOutside  = "outside"  // its moving tag points at a version outside the range now (a major, a pre-release): reported, not applied
	HomeManual   = "manual"   // update: none: it is updated by hand, so an update it could take is reported, not applied
	HomeNoFollow = "nofollow" // a backup's compose file could not follow the move of its tag: the home does not move alone
	HomeRejected = "rejected" // the new version did not work here: held until the registry has another one, or the service is named
	HomePair     = "pair"     // a copy of a live pair that another host updates with every copy together (hermes #310): reported there, not here
)

// Running is what the home runs for one compose service.
type Running struct {
	Container string
	ImageID   string
	Digests   []string // repository@sha256 references of the image
	Version   string   // its org.opencontainers.image.version label
	Healthy   bool     // the container has a Docker healthcheck
	State     string   // running, exited, ...
	// ComposeFiles are the compose files of its project, as its com.docker.compose.project.config_files label lists them.
	ComposeFiles []string
	// Source is its org.opencontainers.image.source label: the repository it is built from, where its release notes are.
	Source string
}

// HomeItem is one service of the home's plan, and everything an update of it needs, so that an interrupted update is rebuilt as it was.
type HomeItem struct {
	Service   string   `json:"service"`
	Compose   string   `json:"compose"`
	Dir       string   `json:"dir"`
	Ref       string   `json:"ref"`
	Container string   `json:"container,omitempty"`
	OldID     string   `json:"old_id,omitempty"`
	Version   string   `json:"version,omitempty"`
	From      string   `json:"from,omitempty"`   // the registry's repository@sha256 for the tag now
	Health    string   `json:"health,omitempty"` // "docker", the URL of the manifest's health.http, or "tcp:" and the host:port of its health.tcp
	Paths     []string `json:"paths,omitempty"`  // the data archived before the update (relative to the home directory)
	// Scoped says Paths start from the manifest's update.archive, not the service's data entries (hermes #349): a rollback restores only those.
	Scoped bool `json:"archive_scoped,omitempty"`
	// NotKept is the read-write data of the service the update keeps no copy of (the NotKept function), said before the update and not held by it.
	NotKept []string `json:"not_kept,omitempty"`
	// With are the other compose services of its project that run, stopped with it while its data is archived and started again after (its
	// database sidecar among them): the archive is a copy of data nothing writes. When the update archives no data, only those that share its
	// network (network_mode: service:<it>), which its recreation would leave in the old container's network.
	With []string `json:"with,omitempty"`
	// Wait are the containers of With that have a Docker healthcheck: each must be healthy again before the update is committed.
	Wait []string `json:"wait,omitempty"`
	// Runner is a CI runner: its update checks again, right before it stops it, that no CI job runs on the host.
	Runner bool `json:"runner,omitempty"`
	// The versions (hermes #277), from the registry's tag list: Range is the manifest's update (patch, minor, none; "" unset), Current the version
	// that runs, Candidate the version the update takes or the moving tag points at now, InRange whether the range allows it. To is the compose
	// file's image after the update when it moves the tag ("" when it keeps it). Newer are the newer versions it does not take, with why; Note
	// says why the versions could not be read.
	Range     string `json:"range,omitempty"`
	Current   string `json:"current,omitempty"`
	Candidate string `json:"candidate,omitempty"`
	InRange   bool   `json:"in_range,omitempty"`
	To        string `json:"to,omitempty"`
	// File is the compose file the update moves to To, and Written the image as that file writes it before the update.
	File    string  `json:"file,omitempty"`
	Written string  `json:"written,omitempty"`
	Newer   []Newer `json:"newer,omitempty"`
	// ReleaseNotes is where to read about the candidate (ReleaseNotes; each Newer has its own).
	ReleaseNotes string `json:"release_notes,omitempty"`
	Note         string `json:"note,omitempty"`
	// Advisories are the security advisories that cover the version that runs, and Unchecked why they, or its releases, could not be judged.
	Advisories []Advisory `json:"advisories,omitempty"`
	Unchecked  string     `json:"unchecked,omitempty"`
	// Pair are the hosts of a live pair's copies that run this image, in the order they are updated (hermes #310): set on the line a pair's plan
	// shows for the pair as a whole, never on one copy's own.
	Pair   []string `json:"pair,omitempty"`
	Action string   `json:"action"`
	Detail string   `json:"detail"`
}

// HomePlan is the home's plan.
type HomePlan struct {
	Group  string     `json:"group"`
	Home   string     `json:"home"`
	Items  []HomeItem `json:"items"`
	Unread []string   `json:"unread,omitempty"`
}

// Count is how many items have the action.
func (p HomePlan) Count(action string) int {
	n := 0
	for _, it := range p.Items {
		if it.Action == action {
			n++
		}
	}
	return n
}

// HomePlanner makes the home's plan. Every source is injected: the real ones are in cmd/hermes, the tests use fakes.
type HomePlanner struct {
	Group, Self string
	// Uses are the images the home's services run (standby.Checker.Uses with Self the home).
	Uses func(ctx context.Context) ([]standby.Use, []standby.Result, error)
	// Running is the container of a compose service in dir and its image.
	Running func(ctx context.Context, dir, compose string) (Running, error)
	// Remote is the registry's repository@sha256 reference for a tag now, without pulling it.
	Remote func(ctx context.Context, ref string) (string, error)
	// Locked is the version_lock of a service ("" when it has none); HealthHTTP its manifest's health.http; Paths the data an update archives.
	Locked     func(service string) string
	HealthHTTP func(service string) string
	// HealthTCP is the manifest's health.tcp with {host} made this host's tailnet address ("" when it has none; nil: not asked).
	HealthTCP func(service string) string
	Paths     func(service string) []string
	// Archive is the manifest's update.archive of a service (nil, or none: Paths): when it names paths, the update archives those instead of Paths,
	// and a rollback restores only those (hermes #349). A database of its compose project is still archived with them.
	Archive func(service string) []string
	// NoArchive is the manifest's update.no_archive of a service (nil: none): the data an update leaves without a copy on purpose.
	NoArchive func(service string) []string
	// Compose is the compose project in a directory (nil: an update stops and archives its compose service alone, as before #276). With it the
	// update stops the project's other running services too, and archives its databases' data folders (HomeDir is what the paths are relative to).
	Compose func(ctx context.Context, dir string) (standby.Compose, error)
	HomeDir string
	// Jobs are the CI job containers running on this host (nil: not asked). A runner is updated only when there are none.
	Jobs func(ctx context.Context) ([]string, error)
	// Live is the other hosts a service runs on at the same time (nil, or none, for a service that runs here alone); Shares says whether its
	// copies share data (the manifest gives it data or a replica; a database in its compose project counts too). Such a pair is not updated one copy
	// at a time.
	Live   func(service string) []string
	Shares func(service string) bool
	// Tags are the tags of an image's repository, and TagDigest what one of them points at (sha256:...), from the registry without pulling (nil: no
	// versions are looked at, as before hermes #277). Range is a compose service's update range (patch, minor, none; "" unset).
	Tags      func(ctx context.Context, ref string) ([]string, error)
	TagDigest func(ctx context.Context, ref, tag string) (string, error)
	Range     func(service, compose string) string
	// MoveTags lets an update move a compose file's tag to a newer version inside the range. A failover group's home moves its own file, and each
	// backup its own as the home asks it to follow (cmd/hermes: checked with every backup before anything moves, HoldMove when one cannot). ImageAt is the compose file that names a compose service's image, and the image as it writes it.
	MoveTags bool
	ImageAt  func(dir, service string, files []string) (file, image string, err error)
	// Changelog is a service's changelog URL in the manifest ("" when it has none): the first source of release notes.
	Changelog func(service string) string
	// Forge is asked for the releases and security advisories of the project an image comes from (nil: not asked), and Upstream is the repository
	// the manifest names for a compose service ("" when it names none). Now is the clock (nil: time.Now).
	Forge    Forge
	Upstream func(service, compose string) string
	Now      func() time.Time
	// Accepted is the manifest's reason for living with a security advisory of a service ("" when it is not accepted).
	Accepted func(service, id string) string
	// Copies are the hosts that keep a standby copy of a service, each with a compose file of its own (nil: none). Its tag is not moved here.
	Copies func(service string) []string
}

// Plan compares each image the home runs with what its tag points at in the registry now. It pulls nothing and changes nothing. only, when not
// empty, limits it to those services; a locked service is updated only when it is named there.
func (h *HomePlanner) Plan(ctx context.Context, only []string) (HomePlan, error) {
	p := HomePlan{Group: h.Group, Home: h.Self}
	uses, unread, err := h.Uses(ctx)
	if err != nil {
		return p, err
	}
	for _, r := range unread {
		p.Unread = append(p.Unread, r.Service+": "+r.Detail)
	}
	named := map[string]bool{}
	for _, s := range only {
		named[s] = true
	}
	for _, u := range uses {
		if len(only) > 0 && !named[u.Service] {
			continue
		}
		it := HomeItem{Service: u.Service, Compose: u.Compose, Dir: u.Dir, Ref: u.Ref}
		h.judge(ctx, u, named[u.Service], &it)
		p.Items = append(p.Items, it)
	}
	for _, s := range only {
		found := false
		for _, it := range p.Items {
			found = found || it.Service == s
		}
		if !found && h.Group == "" {
			return p, fmt.Errorf("%s has no service %q with an image to update", h.Self, s)
		}
		if !found {
			return p, fmt.Errorf("group %s has no service %q with an image here", h.Group, s)
		}
	}
	return p, nil
}

func (h *HomePlanner) judge(ctx context.Context, u standby.Use, named bool, it *HomeItem) {
	if u.Built {
		it.Action, it.Detail = HomeBuilt, "built from source here: ship it with its own script (rootiest-hub deploy/ship.sh, ship-kutt-image.sh)"
		run, _ := h.Running(ctx, u.Dir, u.Compose) // only its version label is wanted, and only when the tag names none
		h.askUpstream(ctx, u, run, nil, it)
		return
	}
	run, err := h.Running(ctx, u.Dir, u.Compose)
	if err != nil {
		it.Action, it.Detail = HomeUnknown, "its container: "+oneLine(err)
		return
	}
	it.Container, it.OldID, it.Version = run.Container, run.ImageID, run.Version
	if run.State != "running" {
		it.Action, it.Detail = HomeStopped, fmt.Sprintf("%s is %s here: an update starts nothing", run.Container, orNone(run.State))
		return
	}
	if h.Range != nil {
		it.Range = h.Range(u.Service, u.Compose)
	}
	lock := h.Locked(u.Service)
	vi := h.versions(ctx, u.Ref, run)
	it.Current = vi.shown()
	blocked := h.judgeImage(ctx, u, run, named, lock, vi, it)
	h.report(vi, it, lock, it.Range, blocked)
	if vi != nil {
		cl := ""
		if h.Changelog != nil {
			cl = h.Changelog(u.Service)
		}
		for i := range it.Newer {
			it.Newer[i].Notes = ReleaseNotes(cl, run.Source, u.Ref, it.Newer[i].Version)
		}
		if it.Candidate != "" {
			it.ReleaseNotes = ReleaseNotes(cl, run.Source, u.Ref, it.Candidate)
		}
	}
	h.askUpstream(ctx, u, run, vi, it)
	h.sayNotKept(ctx, u, it)
}

// sayNotKept sets the item's NotKept, whatever its action, so that it is known before an update comes. It holds nothing: a service whose data has no
// copy was updated before Hermes said so, and stopping every such service at once would leave them without their fixes. A service updated by hand, or
// built here, is left out. A compose project that cannot be read here is what holds the update itself (project).
func (h *HomePlanner) sayNotKept(ctx context.Context, u standby.Use, it *HomeItem) {
	if h.Compose == nil || it.Range == imagever.None || it.Action == HomeBuilt {
		return
	}
	cfg, err := h.Compose(ctx, u.Dir)
	if err != nil {
		return
	}
	kept, _ := h.archived(u.Service)
	var meant []string
	if h.NoArchive != nil {
		meant = h.NoArchive(u.Service)
	}
	it.NotKept = NotKept(cfg, u.Compose, u.Ref, h.HomeDir, append(slices.Clone(kept), it.Paths...), meant)
}

// archived is the service's own data an update archives, and whether the manifest's update.archive names it (scoped) in place of its data entries.
func (h *HomePlanner) archived(service string) (paths []string, scoped bool) {
	if h.Archive != nil {
		for _, p := range h.Archive(service) {
			paths, scoped = addPath(paths, filepath.Clean(p)), true
		}
	}
	if scoped {
		return paths, true
	}
	return h.Paths(service), false
}

// judgeImage sets the item's action. It returns why a newer version inside the range is not taken ("" when it is, or there is none).
func (h *HomePlanner) judgeImage(ctx context.Context, u standby.Use, run Running, named bool, lock string, vi *versionInfo, it *HomeItem) (blocked string) {
	pinned := imageref.Digest(u.Ref) // a compose file that pins a digest (name:tag@sha256:...) starts that image, whatever the tag points at
	switch {
	case strings.Contains(lock, "@"):
		// a lock on a digest is the target itself: the home converges on it, whatever the tag points at
		it.From = imageref.Name(lock) + "@" + imageref.Digest(lock)
		if imageref.Name(lock) != imageref.Name(u.Ref) || (pinned != "" && pinned != imageref.Digest(lock)) {
			it.Action, it.Detail = HomeLocked, fmt.Sprintf("the compose file names %s but version_lock pins %s: change one of them (not updated)", u.Ref, lock)
			return ""
		}
		if sameDigest(it.From, run.Digests) {
			it.Action, it.Detail = HomeCurrent, "at its version_lock"
			return ""
		}
		h.take(ctx, u, run, it, "version_lock pins "+lock+": the home converges on it")
		return ""
	case lock != "" && standby.Normalize(lock) != standby.Normalize(withoutDigest(u.Ref)):
		it.Action, it.Detail = HomeLocked, fmt.Sprintf("the compose file names %s but version_lock pins %s: change one of them (not updated)", u.Ref, lock)
		return ""
	}
	// a pinned version with a newer one inside the range: the update moves the compose file's tag (hermes #277)
	if vi != nil && vi.err == nil && !vi.moving && vi.curOK && lock == "" {
		if best, ok := imagever.Best(vi.cur, vi.newer, effectiveRange(it.Range, false)); ok {
			it.Candidate, it.InRange = best.Tag, true
			switch {
			case !h.MoveTags:
				blocked = "this plan does not move compose files"
			default:
				if why := h.move(ctx, u, run, best.Tag, it); why != "" {
					blocked = why // the image stays within its tag
					break
				}
				if it.Action != HomeUpdate {
					blocked = it.Detail
				}
				return blocked
			}
		}
	}
	// a moving tag pinned to a digest (latest@sha256:..., valkey:9@sha256:...) with a range: the pin moves to what the tag points at now, when the
	// guard allows its version (an image pinned by digest alone names no tag to follow)
	if _, named, _ := imageref.Split(u.Ref); named != "" && vi != nil && vi.err == nil && vi.moving && pinned != "" && lock == "" && h.MoveTags && effectiveRange(it.Range, false) != "" {
		d, err := h.TagDigest(ctx, u.Ref, vi.tag)
		switch {
		case err != nil:
			it.Note = "the registry, for " + vi.tag + ": " + oneLine(err)
		case d != pinned:
			if !h.guard(ctx, u.Ref, vi, d, it.Range, it) {
				return ""
			}
			if why := h.move(ctx, u, run, vi.tag, it); why != "" {
				blocked = why // the pin stays: the image that runs is judged against it, below
				break
			}
			if it.Action != HomeUpdate {
				return it.Detail
			}
			return ""
		}
	}
	var from string
	if pinned != "" {
		// the registry is not asked: what the tag points at now is not what compose starts
		from = imageref.Name(u.Ref) + "@" + pinned
	} else {
		var err error
		from, err = h.Remote(ctx, u.Ref)
		switch {
		case errors.Is(err, ErrCannotAsk):
			it.Action, it.Detail = HomeUnknown, oneLine(err)
			return blocked
		case err != nil && !strings.Contains(imageref.Repo(u.Ref), "/"):
			// a bare name is an official Docker Hub image or one loaded here (rootiest-hub:latest, shipped by ship.sh, names no build): the
			// registry not having it says which
			it.Action, it.Detail = HomeBuilt, "no registry has it (built or loaded here): ship it with its own script (rootiest-hub deploy/ship.sh)"
			return blocked
		case err != nil:
			it.Action, it.Detail = HomeUnknown, "the registry: "+oneLine(err)
			return blocked
		}
	}
	it.From = from
	if sameDigest(from, run.Digests) {
		if pinned != "" {
			it.Action, it.Detail = HomeCurrent, "the compose file pins the image that runs"
		} else {
			it.Action, it.Detail = HomeCurrent, "the tag points at the image that runs"
		}
		return blocked
	}
	if lock != "" && !named {
		it.Action, it.Detail = HomeLocked, fmt.Sprintf("held by version_lock %s: name it with --service %s to update it within the tag", lock, u.Service)
		return blocked
	}
	if pinned != "" {
		h.take(ctx, u, run, it, "the compose file pins "+u.Ref+", not the image that runs")
		return blocked
	}
	if vi != nil && (vi.moving || vi.err != nil) && !h.guard(ctx, u.Ref, vi, from, it.Range, it) {
		return blocked
	}
	h.take(ctx, u, run, it, "the registry has a newer image for "+u.Ref)
	return blocked
}

// take makes the item an update when it may be one: never for a service the manifest says is updated by hand (update: none).
func (h *HomePlanner) take(ctx context.Context, u standby.Use, run Running, it *HomeItem, why string) {
	if it.Range == imagever.None {
		it.Action, it.Detail = HomeManual, "update: none, it is updated by hand: "+why+" (not applied)"
		return
	}
	h.ready(ctx, u, run, it, why)
}

// move makes the item the move of the compose file's image to tag (and its digest pin, when it pins one, to what tag points at now: a moving
// tag's pin moves on the same tag). The checks of
// any update run for it: a pinned service that could not move skipped them before hermes #277. It returns why the compose file cannot be moved
// ("" when it can: the item's action is then set).
func (h *HomePlanner) move(ctx context.Context, u standby.Use, run Running, tag string, it *HomeItem) string {
	if h.ImageAt == nil {
		return "the compose file cannot be read here"
	}
	if h.Copies != nil {
		if c := h.Copies(u.Service); len(c) > 0 {
			return "its standby copies on " + strings.Join(c, " and ") + " have compose files of their own: move every copy's tag by hand"
		}
	}
	file, written, err := h.ImageAt(u.Dir, u.Compose, run.ComposeFiles)
	if err != nil {
		return oneLine(err)
	}
	d, err := h.TagDigest(ctx, u.Ref, tag)
	if err != nil {
		it.Action, it.Detail = HomeUnknown, "the registry, for "+tag+": "+oneLine(err)
		return ""
	}
	it.From = imageref.Repo(u.Ref) + "@" + d
	it.File, it.Written, it.To = file, written, MovedImage(written, tag, d) // the pin moves with the tag when the file pins one
	if it.Candidate == "" {
		it.Candidate = tag
	}
	h.take(ctx, u, run, it, fmt.Sprintf("update: %s takes %s (it runs %s): %s is moved to %s", it.Range, it.Candidate, orDash(it.Current), filepath.Base(file), it.To))
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (h *HomePlanner) healthTCP(service string) string {
	if h.HealthTCP == nil {
		return ""
	}
	return h.HealthTCP(service)
}

// ready makes an item an update when the new version can be told to be healthy, and says why not otherwise.
func (h *HomePlanner) ready(ctx context.Context, u standby.Use, run Running, it *HomeItem, why string) {
	switch url := h.HealthHTTP(u.Service); {
	case run.Healthy:
		it.Health = "docker"
	case strings.Contains(url, "{host}"):
		it.Action, it.Detail = HomeNoHealth, "its health.http names {host}: an update probes a public URL at the home's public address, through Caddy (give it one)"
		return
	case url != "":
		it.Health = url
	case h.healthTCP(u.Service) != "":
		it.Health = "tcp:" + h.healthTCP(u.Service)
	default:
		it.Action, it.Detail = HomeNoHealth, "it has no Docker healthcheck and the manifest gives it no health.http or health.tcp: there is no way to tell the new version works"
		return
	}
	it.Paths, it.Scoped = h.archived(u.Service)
	hasDB := IsDatabase(u.Ref)
	if h.Compose != nil {
		ok, db := h.project(ctx, u, it)
		if !ok {
			return
		}
		hasDB = hasDB || db
	}
	if h.Live != nil {
		if others := h.Live(u.Service); len(others) > 0 && (hasDB || (h.Shares != nil && h.Shares(u.Service))) {
			// hermes #276: updating the copies together needs the hosts to coordinate, which nothing does yet; one copy alone would run two
			// versions on one data set (a CouchDB replicating to an older one, an ntfy replica fed by a newer schema)
			it.Action, it.Detail = HomePaired, fmt.Sprintf("it runs on %s at the same time, on shared data: one copy is not updated alone (not updated)", strings.Join(others, " and "))
			return
		}
	}
	if IsRunner(u.Ref) {
		it.Runner = true
		if h.Jobs != nil {
			jobs, err := h.Jobs(ctx)
			switch {
			case err != nil:
				it.Action, it.Detail = HomeUnknown, "the CI jobs running here: "+oneLine(err)
				return
			case len(jobs) > 0:
				it.Action, it.Detail = HomeBusy, fmt.Sprintf("%d CI jobs run here (%s): a runner is updated only when none runs; try again later", len(jobs), strings.Join(jobs, ", "))
				return
			}
		}
	}
	it.Action, it.Detail = HomeUpdate, why
}

// IsRunner says whether an image is a Gitea Actions runner (gitea/runner, gitea/act_runner).
func IsRunner(ref string) bool {
	repo := imageref.Repo(ref)
	return strings.HasSuffix(repo, "gitea/runner") || strings.HasSuffix(repo, "/act_runner") || repo == "act_runner"
}

// project adds what the rest of the service's compose project means for its update (hermes #276): each database in it (a sidecar, or the
// service itself) has its data folder archived with the service's data, and when the update archives anything every other compose service of the
// project that runs is stopped with it, so that the archive is a copy of data nothing writes (a Postgres sidecar left running would be archived
// live, and its copy could not be restored). When it archives nothing, only the compose services that share the updated one's network
// (sharesNetwork) are stopped and started with it. A database whose data an update cannot archive (a Docker volume, a folder outside the home directory)
// makes the item NOBACKUP; ok is false then, or when the project cannot be read. hasDB says whether the project has a database.
func (h *HomePlanner) project(ctx context.Context, u standby.Use, it *HomeItem) (ok, hasDB bool) {
	cfg, err := h.Compose(ctx, u.Dir)
	if err != nil {
		it.Action, it.Detail = HomeUnknown, "its compose project: "+oneLine(err)
		return false, false
	}
	names := make([]string, 0, len(cfg.Services))
	for n := range cfg.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	var with, wait, netWith, netWait []string
	for _, n := range names {
		s := cfg.Services[n]
		if IsDatabase(s.Image) {
			hasDB = true
			dirs, why := DatabaseData(s, h.HomeDir)
			if why != "" {
				it.Action, it.Detail = HomeNoBackup, fmt.Sprintf("its database %s keeps its data %s: an update cannot archive it, so a rollback could not restore it (not updated)", n, why)
				return false, hasDB
			}
			for _, d := range dirs {
				it.Paths = addPath(it.Paths, d)
			}
		}
		if n == u.Compose {
			continue
		}
		run, err := h.Running(ctx, u.Dir, n)
		if err != nil {
			it.Action, it.Detail = HomeUnknown, n+"'s container: "+oneLine(err)
			return false, hasDB
		}
		if run.State == "running" {
			with = append(with, n)
			if run.Healthy {
				wait = append(wait, run.Container)
			}
			if sharesNetwork(cfg, n, u.Compose) {
				netWith = append(netWith, n)
				if run.Healthy {
					netWait = append(netWait, run.Container)
				}
			}
		}
	}
	it.With, it.Wait = netWith, netWait
	if len(it.Paths) > 0 {
		it.With, it.Wait = with, wait
	}
	return true, hasDB
}

// sharesNetwork says whether compose service n runs in of's network (network_mode: service:<of>), directly or through another that does.
// Docker ties such a container to the container that owned the network when it was made: when of alone is recreated, n stays in the old one's
// network, where nothing reaches it, until it is recreated too. Named in the same `docker compose up -d`, it is.
func sharesNetwork(cfg standby.Compose, n, of string) bool {
	for range cfg.Services { // a chain is never longer than the project: a loop ends
		owner, ok := strings.CutPrefix(cfg.Services[n].NetworkMode, "service:")
		if !ok {
			return false
		}
		if owner == of {
			return true
		}
		n = owner
	}
	return false
}

// IsDatabase says whether an image is a database server whose data folder must be archived with the service it serves: Postgres (and its
// variants, pgvector, Immich's), MongoDB, MariaDB, MySQL, CouchDB. A cache (Redis, Valkey) is not one.
func IsDatabase(ref string) bool {
	repo := imageref.Repo(ref)
	base := repo[strings.LastIndex(repo, "/")+1:]
	switch {
	case strings.Contains(base, "postgres"), strings.Contains(base, "pgvector"):
		return true
	}
	switch base {
	case "mongo", "mariadb", "mysql", "couchdb":
		return true
	}
	return false
}

// dataTargets are where the database images keep their data inside the container.
var dataTargets = []string{"/var/lib/postgresql/data", "/var/lib/postgresql", "/data/db", "/var/lib/mysql", "/opt/couchdb/data"}

// DatabaseData is a database compose service's data folders, relative to home: the bind mounts of its data folder (dataTargets), else every bind
// mount it has under home. why says where the data is when an update cannot archive it ("" when it can).
func DatabaseData(s standby.ComposeService, home string) (dirs []string, why string) {
	rel := func(src string) (string, bool) {
		r, err := filepath.Rel(home, filepath.Clean(src))
		return r, err == nil && r != "." && !strings.HasPrefix(r, "../") && r != ".." && !filepath.IsAbs(r)
	}
	for _, v := range s.Volumes {
		if !slices.Contains(dataTargets, path.Clean(v.Target)) {
			continue
		}
		switch r, ok := rel(v.Source); {
		case v.Type == "volume" && v.Source == "":
			return nil, "in an anonymous volume at " + v.Target
		case v.Type == "volume":
			return nil, "in the Docker volume " + v.Source
		case v.Type != "bind":
			return nil, "in a " + v.Type + " mount at " + v.Target
		case !ok:
			return nil, "in " + v.Source + ", outside the home directory"
		default:
			dirs = append(dirs, r)
		}
	}
	if len(dirs) > 0 {
		return dirs, ""
	}
	for _, v := range s.Volumes {
		if r, ok := rel(v.Source); v.Type == "bind" && ok {
			dirs = append(dirs, r)
		}
	}
	if len(dirs) == 0 {
		return nil, "in no folder the compose file mounts from the home directory (inside the container?)"
	}
	return dirs, ""
}

// addPath adds p to paths unless one of them holds it already; the paths p holds are dropped (p's archive has them).
func addPath(paths []string, p string) []string {
	var out []string
	for _, q := range paths {
		switch {
		case q == p || strings.HasPrefix(p, q+"/"):
			return paths
		case strings.HasPrefix(q, p+"/"):
			continue
		}
		out = append(out, q)
	}
	return append(out, p)
}

// sameDigest says whether the registry's repository@sha256 is one the image was pulled as (the sha256 part, the repository as Docker lists it).
func sameDigest(from string, digests []string) bool {
	want := imageref.Digest(from)
	if want == "" {
		return false
	}
	for _, d := range digests {
		if imageref.Digest(d) == want && imageref.Name(d) == imageref.Name(from) {
			return true
		}
	}
	return false
}

// withoutDigest is a reference without its @sha256:..., as a tag lock names it.
func withoutDigest(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		return ref[:i]
	}
	return ref
}

func orNone(s string) string {
	if s == "" {
		return "not created"
	}
	return s
}

// Updater makes the plan that updates one service on the home.
type Updater struct {
	Group   string
	HomeDir string
	Steps   *executor.Steps
	// Pull fetches an image by its repository@sha256; Tag names an image (by ID or reference) as ref.
	Pull func(ctx context.Context, from string) error
	Tag  func(ctx context.Context, image, ref string) error
	// Pages is the Caddy maintenance folder (absolute; "" for none): a file named after the service puts its maintenance page up.
	Pages string
	// Public is the home's public address: a health.http URL is fetched there, through Caddy (as a failback's verify is).
	Public      string
	HealthTries int
	HealthEvery time.Duration
	// Jobs are the CI job containers running on this host: a runner's update stops before the runner when one has started since the plan.
	Jobs func(ctx context.Context) ([]string, error)
	// Running is the container of a compose service in dir and its image, for BackAsBefore (nil: the health alone is judged).
	Running func(ctx context.Context, dir, compose string) (Running, error)
}

// ComposeBackup is where an update that moves a compose file's tag keeps the file from before (beside its data archive).
func (u Updater) ComposeBackup(planID, file string) string {
	return strings.TrimSuffix(u.Archive(planID), ".tgz") + "-" + filepath.Base(file)
}

// LocalDir is the archive folder of the updates of services outside the failover groups (an Updater with no Group: hermes #276).
const LocalDir = "services"

// Archive is where an update of a service keeps its data from before (under the home directory, beside the receive's archives).
func (u Updater) Archive(planID string) string {
	dir := u.Group
	if dir == "" {
		dir = LocalDir
	}
	return filepath.Join(u.HomeDir, ".hermes-update", dir, planID+".tgz")
}

// PlanGroup is the key a service's update plan is recorded under: its failover group, or for a service outside the groups "service:<id>", so
// that one update of it runs at a time and its last plan's end is its own.
func (u Updater) PlanGroup(service string) string {
	if u.Group != "" {
		return u.Group
	}
	return LocalGroup(service)
}

// LocalGroup is the plan and event key of a service outside the failover groups.
func LocalGroup(service string) string { return LocalPrefix + service }

// LocalPrefix starts the plan and event key of every service outside the failover groups: `hermes failover status` lists no group for it.
const LocalPrefix = "service:"

// PlanFor is the plan of one service's update. Its undo is the rollback: a failure before the new version is healthy stops it, points the tag at
// the old image again, restores the data archived before it (the new version may have migrated it), starts the old version and takes the
// maintenance page down. Once the new version is healthy (the commit) nothing is undone.
func (u Updater) PlanFor(id string, it HomeItem) executor.Plan {
	return u.PlanForAll(id, []HomeItem{it})
}

// Batches puts the updates of one service's compose project together (hermes #284): each is updated by one plan (PlanForAll), which stops the
// project, archives its data and judges its health once, however many of its images move. The other items are left out; the order is the
// plan's.
func Batches(items []HomeItem) [][]HomeItem {
	var out [][]HomeItem
	at := map[string]int{}
	for _, it := range items {
		if it.Action != HomeUpdate {
			continue
		}
		k := it.Service + "\x00" + it.Dir
		if i, ok := at[k]; ok {
			out[i] = append(out[i], it)
			continue
		}
		at[k] = len(out)
		out = append(out, []HomeItem{it})
	}
	return out
}

// PlanForAll is the plan of the update of one or more images of one service's compose project (Batches), as PlanFor is for one: each old image is
// kept and each new one pulled, then the project is stopped once, its data archived once, every image moved, the project started once, and each
// image's health judged before the commit. A failure before the commit rolls every image back together, onto the data from before: the images
// of one project are released together (Immich's server and machine learning), and the second image's update could not roll back alone onto
// data the first one's version may have migrated.
func (u Updater) PlanForAll(id string, items []HomeItem) executor.Plan {
	return u.planForAll(id, items, false)
}

// WithdrawPlan is the same plan for executor.Runner.Withdraw, for a home whose group another host serves by now: its undo names the images from before
// in the compose files and tags again, puts the data from before back when the update had archived it (the new version may have run on it, or a
// rollback may have been cut off in the restore) and takes the maintenance page down, but starts nothing. A failback then replaces the data; a promotion that is
// itself undone has the home's services started on it as it is.
//
// rec is the plan's record: an update that was cut off before its data was archived has nothing to put back.
func (u Updater) WithdrawPlan(rec state.Plan, items []HomeItem) executor.Plan {
	p := u.planForAll(rec.ID, items, true)
	if rec.Status == state.PlanRunning && executor.DecodeUndoing(rec.Error) == nil && rec.Done < len(p.Steps) && strings.HasPrefix(p.Steps[rec.Done].Name, "back up ") {
		p.Steps[rec.Done].Undo = nil // the new version had not started, and the archive may not be there
	}
	return p
}

func (u Updater) planForAll(id string, items []HomeItem, withdraw bool) executor.Plan {
	s := u.Steps
	first := items[0]
	archive := u.Archive(id)
	stamp := strings.TrimPrefix(id, "update-")
	var steps []executor.Step
	var project, paths []string
	runner := false
	for _, it := range items {
		prev := imageref.Repo(it.Ref) + ":hermes-prev"
		steps = append(steps,
			executor.Step{Name: "keep " + it.Service + "'s image " + Short(it.OldID) + " as " + prev, Do: func(ctx context.Context) error { return u.Tag(ctx, it.OldID, prev) }},
			executor.Step{Name: "pull " + it.From, Do: func(ctx context.Context) error { return u.Pull(ctx, it.From) }})
		project = addAll(project, append([]string{it.Compose}, it.With...))
		paths = addAll(paths, it.Paths)
		runner = runner || it.Runner
	}
	if u.Pages != "" {
		page := filepath.Join(u.Pages, first.Service)
		steps = append(steps, executor.Step{Name: "put up " + first.Service + "'s maintenance page",
			Do:   func(context.Context) error { return writePage(page, "Updating "+first.Service+"… back in a minute") },
			Undo: func(context.Context) error { return removePage(page) }})
	}
	if runner && u.Jobs != nil {
		// the plan found no job; one may have started since (a runner stopped under it fails the job)
		steps = append(steps, executor.Step{Name: "check that no CI job runs here", Do: func(ctx context.Context) error {
			jobs, err := u.Jobs(ctx)
			switch {
			case err != nil:
				return fmt.Errorf("the CI jobs running here: %w", err)
			case len(jobs) > 0:
				return fmt.Errorf("%d CI jobs run here (%s): the runner is updated only when none runs", len(jobs), strings.Join(jobs, ", "))
			}
			return nil
		}})
	}
	stop := s.Stop(first.Dir, project...) // its undo starts the old version, on the restored data
	stop.UndoFailed = true                // a stop that failed halfway leaves part of the project down
	if withdraw {
		stop.Undo = nil
	}
	// a plan carried on after a reboot finds what it stopped running again, maybe on data it is about to archive or move: it is stopped again, and
	// with it the start and the health waits already passed are made again, so that the commit judges what runs then
	stop.Redo = true
	steps = append(steps, stop)
	if len(paths) > 0 {
		backup, restore := s.BackupData(paths, archive), s.RestoreData(paths, archive, stamp)
		backup.Undo = func(ctx context.Context) error {
			// a start that failed halfway leaves containers running (the database, not the app), and one that runs keeps its data folder when
			// the restore moves it aside: nothing is restored until the whole project is stopped
			if err := stop.Do(ctx); err != nil {
				return fmt.Errorf("stopping the project before its data is restored: %w", err)
			}
			return restore.Do(ctx)
		}
		steps = append(steps, backup)
	}
	for _, it := range items {
		switch as := tagAs(it.Ref); {
		case it.To != "":
			// the move to a newer tag (hermes #277): the compose file is kept as it was and moved to the new image, and the rollback puts it
			// back, so compose starts the old version again even where the file pins a digest (the limit of #258). Two images of one file share
			// its copy: the first move keeps it, and each rollback puts back the file from before both.
			backup := u.ComposeBackup(id, it.File)
			steps = append(steps, executor.Step{Name: "move " + it.File + " from " + it.Written + " to " + it.To,
				Do:   func(context.Context) error { return MoveCompose(it.File, backup, it.Compose, it.Written, it.To) },
				Undo: func(context.Context) error { return RestoreCompose(it.File, backup) }})
			if as := tagAs(it.To); as != "" {
				// the new tag names the new image; the old tag still names the old one, so there is nothing to point back
				steps = append(steps, executor.Step{Name: "point " + as + " at " + it.From, Do: func(ctx context.Context) error { return u.Tag(ctx, it.From, as) }})
			}
		case as != "":
			// for a compose file that pins a digest this is its repository:tag: compose starts the pinned image whatever the tag names, so there
			// a rollback restores the data but not the old version (the compose file must name it again)
			steps = append(steps, executor.Step{Name: "point " + as + " at " + it.From,
				Do:   func(ctx context.Context) error { return u.Tag(ctx, it.From, as) },
				Undo: func(ctx context.Context) error { return u.Tag(ctx, it.OldID, as) }})
		}
	}
	start := s.Start(first.Dir, project...)
	start.Redo = true
	if withdraw {
		start.Undo = nil // what runs is stopped before the data is restored; with no data to restore it is the fence's
	}
	steps = append(steps, start)
	if u.Pages != "" {
		// down before the health wait: a health.http goes through Caddy, which would answer with the page
		page := filepath.Join(u.Pages, first.Service)
		steps = append(steps, executor.Step{Name: "take down " + first.Service + "'s maintenance page", Do: func(context.Context) error { return removePage(page) }})
	}
	for _, w := range u.healthWaits(items) {
		w.Redo = true
		steps = append(steps, w)
	}
	steps[len(steps)-1].Commit = true
	return executor.Plan{ID: id, Named: true, Group: u.PlanGroup(first.Service), Kind: "update", Steps: steps}
}

// NewVersionFailed says whether an update that was rolled back at step (its plan's step that failed) was the new version's fault: it did not start,
// or did not get healthy. A pull, a stop or an archive that failed says nothing about the version.
func NewVersionFailed(step string) bool {
	return strings.HasPrefix(step, "start ") || strings.HasPrefix(step, "wait for ")
}

// healthWaits are the waits for the health of every image of one project, and of the containers started with them, each once.
func (u Updater) healthWaits(items []HomeItem) []executor.Step {
	tries, every := u.tries()
	var steps []executor.Step
	var waits []string
	for _, it := range items {
		if it.Health == "docker" {
			if slices.Contains(waits, it.Container) {
				continue
			}
			waits = append(waits, it.Container)
		}
		steps = append(steps, u.waitHealthy(it))
	}
	for _, it := range items {
		for _, c := range it.Wait {
			if !slices.Contains(waits, c) {
				waits = append(waits, c)
				steps = append(steps, u.Steps.WaitHealthy(c, tries, every))
			}
		}
	}
	return steps
}

// BackAsBefore checks what an update that was rolled back left running: every container judged as the update judges the new version, then
// each compose service of the project running, the updated ones on the image from before. The error says what is not.
func (u Updater) BackAsBefore(ctx context.Context, items []HomeItem) error {
	for _, w := range u.healthWaits(items) {
		if err := w.Do(ctx); err != nil {
			return err
		}
	}
	if u.Running == nil {
		return nil
	}
	old := map[string]string{} // compose service -> the image it ran before ("" for one the update does not change)
	var project []string
	for _, it := range items {
		project = addAll(project, append([]string{it.Compose}, it.With...))
		old[it.Compose] = it.OldID
	}
	for _, c := range project {
		r, err := u.Running(ctx, items[0].Dir, c)
		switch {
		case err != nil:
			return fmt.Errorf("%s's container: %w", c, err)
		case r.State != "running":
			return fmt.Errorf("%s is %s", c, orNone(r.State))
		case old[c] != "" && r.ImageID != old[c]:
			return fmt.Errorf("%s runs %s, not %s", c, Short(r.ImageID), Short(old[c]))
		}
	}
	return nil
}

// MovedAside are the data folders a rollback of the plan moved aside, to <path>.hermes-undone-<stamp>: none when it restored nothing (the
// update failed before it had archived anything).
func (u Updater) MovedAside(planID string, items []HomeItem) []string {
	var out []string
	for _, it := range items {
		for _, p := range it.Paths {
			d := p + ".hermes-undone-" + strings.TrimPrefix(planID, "update-")
			if _, err := os.Lstat(filepath.Join(u.HomeDir, d)); err == nil {
				out = addAll(out, []string{d})
			}
		}
	}
	return out
}

// addAll adds each of more to list that is not in it yet, in order.
func addAll(list, more []string) []string {
	for _, m := range more {
		if !slices.Contains(list, m) {
			list = append(list, m)
		}
	}
	return list
}

func (u Updater) waitHealthy(it HomeItem) executor.Step {
	tries, every := u.tries()
	if it.Health == "docker" {
		return u.Steps.WaitHealthy(it.Container, tries, every)
	}
	if addr, ok := strings.CutPrefix(it.Health, "tcp:"); ok {
		return u.Steps.WaitTCP(addr, tries, every)
	}
	return u.Steps.WaitHTTP(it.Health, u.Public, executor.Is200, tries, every)
}

// tries is how many times, how far apart, a health check is asked before the new version counts as not healthy (5 minutes by default).
func (u Updater) tries() (int, time.Duration) {
	if u.HealthTries == 0 {
		return 60, 5 * time.Second
	}
	return u.HealthTries, u.HealthEvery
}

// Budget is how long the update of it may take, for the maintenance window that covers it (hermes #276; the window was a fixed 30 minutes for a
// whole run): the pull (its 15 minute limit), the archive and a rollback's restore, and every health wait, asked again after a
// rollback (BackAsBefore). follow adds the standby's pull of the
// new image, which the home waits for.
func (u Updater) Budget(it HomeItem, follow bool) time.Duration {
	return u.BudgetAll([]HomeItem{it}, follow)
}

// BudgetAll is Budget for the images of one project updated together (PlanForAll): a pull and the health waits for each, one archive.
func (u Updater) BudgetAll(items []HomeItem, follow bool) time.Duration {
	tries, every := u.tries()
	d := 10 * time.Minute
	for _, it := range items {
		d += 15*time.Minute + 2*time.Duration(1+len(it.Wait))*time.Duration(tries)*every
		if follow {
			d += 15 * time.Minute
		}
	}
	return d.Round(time.Minute)
}

func writePage(p, text string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(text+"\n"), 0o644)
}

func removePage(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
