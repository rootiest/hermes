// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const updateUsage = `usage: hermes update services [--sync-standby] [--json] [--manifest FILE] [--host H] [--state FILE] <group>   (on the group's first backup)
       hermes update services --home [--apply] [--service S,...] [--json] [--manifest FILE] [--host H] [--state FILE] <group>   (on the group's home)`

// runUpdate is `hermes update ...`: `services` for a failover group's standby and home, else every service on this host (updateLocal).
func runUpdate(args []string, stdout, stderr io.Writer) int {
	switch {
	case len(args) == 0 || isHelp(args[0]):
		fmt.Fprintln(stderr, updateLocalUsage)
		fmt.Fprintln(stderr, strings.Replace(updateUsage, "usage: ", "       ", 1))
		fmt.Fprintln(stderr, strings.Replace(updateArchivesUsage, "usage: ", "       ", 1))
		fmt.Fprintln(stderr, strings.Replace(updateResolveUsage, "usage: ", "       ", 1))
		return 2
	case args[0] == "services":
		return updateServices(args[1:], stdout, stderr)
	case args[0] == "archives":
		return updateArchives(args[1:], stdout, stderr)
	case args[0] == "resolve":
		return updateResolve(args[1:], stdout, stderr)
	}
	return updateLocal(args, stdout, stderr)
}

// updateServices is `hermes update services <group>`: whether the standby holds the images its home runs, and with --sync-standby, pull the
// home's exactly (docs/rollout/failover.md, "Keeping the standby on the home's images"). It never moves the home and never touches a container.
func updateServices(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("update services", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mp := fs.String("manifest", "", "the manifest (default: this host's)")
	host := fs.String("host", "", "this host's name in the manifest (default: found by its tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	sync := fs.Bool("sync-standby", false, "pull the home's images here (by registry digest) and tag them as the compose files name them")
	asJSON := fs.Bool("json", false, "print the plan as JSON")
	homeSide := fs.Bool("home", false, "on the group's home: whether the registry has newer images for its services; with --apply, update them")
	apply := fs.Bool("apply", false, "with --home: update each service, one at a time, health-checked, rolled back on failure, the standby synced after each")
	only := fs.String("service", "", "with --home: only these services (comma-separated); a service version_lock holds is updated only when named")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 || (*homeSide && *sync) || (*apply && !*homeSide) || (*only != "" && !*homeSide) {
		fmt.Fprintln(stderr, updateUsage)
		return 2
	}
	group := fs.Arg(0)
	m, self, code := loadManifestAndSelf(*mp, *host, stderr)
	if code != 0 {
		return code
	}
	g, ok := m.FailoverGroups[group]
	switch {
	case !ok:
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return 1
	case *homeSide:
		var names []string
		if *only != "" {
			names = strings.Split(*only, ",")
		}
		return updateHome(m, group, self, *statePath, names, *apply, *asJSON, stdout, stderr)
	case !slices.Contains(g.Backups, self):
		fmt.Fprintf(stderr, "hermes: %s is not a backup of group %s: run this on one of %v\n", self, group, g.Backups)
		return 1
	}
	home, _ := os.UserHomeDir()
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	var plan update.Plan
	said := stdout
	if *asJSON {
		said = stderr
	}
	if *sync {
		problems := syncProblems(ctx, m, group, home, db)
		if len(problems) == 0 {
			followMissed(ctx, m, group, self, home, db, true, said, stderr) // the pulls below then fetch the images the files name now
			plan, problems, err = syncStandbyNow(ctx, m, group, self, home, db, nil, nil)
		}
		if len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintf(stderr, "hermes: group %s: not now: %s\n", group, p)
			}
			return 1
		}
	} else {
		followMissed(ctx, m, group, self, home, db, false, said, stderr)
		plan, err = standbySyncer(m, group, self, home).Plan(ctx)
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(plan)
	} else {
		printUpdatePlan(stdout, plan, *sync)
	}
	if plan.Count(update.Failed) > 0 || (*sync && plan.Count(update.Differs) > 0) {
		return 1
	}
	return 0
}

// syncStandbyNow is the sync of a group's standby here, as `--sync-standby` and the home's update (POST /v1/update/sync) ask for: nothing when the
// group is not idle (the problems say why), else the pulls, each recorded as a failover event. updated, when the home's request names it, is the
// image the home has just updated a service to: it is taken as the home's image for its reference whatever the home's catalog still lists
// (hermes #259). move, when the home moved the service's compose tag, is made in this host's compose file first (followMove), so that the pulls
// below fetch the image it names now.
func syncStandbyNow(ctx context.Context, m *manifest.Manifest, group, self, home string, db *state.DB, updated *api.SyncImage, move *api.SyncMove) (update.Plan, []string, error) {
	if problems := syncProblems(ctx, m, group, home, db); len(problems) > 0 {
		return update.Plan{}, problems, nil
	}
	if move != nil {
		if err := makeMove(ctx, m, group, self, home, db, *move, io.Discard); err != nil {
			return update.Plan{}, nil, err
		}
	}
	s := standbySyncer(m, group, self, home)
	if updated != nil {
		s.HomeImages = update.WithUpdated(s.HomeImages, updated.Ref, update.HomeImage{ID: updated.ID, Digests: updated.Digests})
	}
	plan, err := s.Plan(ctx)
	if err != nil {
		return plan, nil, err
	}
	record := func(it update.Item) {
		_ = db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: "update",
			Detail: fmt.Sprintf("%s %s: %s", it.Action, it.Ref, it.Detail)})
	}
	plan, err = s.Apply(ctx, plan, record)
	return plan, nil, err
}

// daemonSyncer is the first backup's side of POST /v1/update/sync: the group's home asks it to follow an update.
type daemonSyncer struct {
	m          *manifest.Manifest
	self, home string
}

func (d daemonSyncer) SyncStandby(ctx context.Context, caller string, req api.SyncRequest) (json.RawMessage, error) {
	group, updated := req.Group, req.Updated
	g, ok := d.m.FailoverGroups[group]
	if !ok || g.Drill || g.Home != caller || !slices.Contains(g.Backups, d.self) {
		return nil, api.ErrNotAllowed
	}
	if mv := req.Move; mv != nil && !slices.Contains(d.m.GroupServices(group), mv.Service) {
		return nil, fmt.Errorf("%s is not a service of group %s", mv.Service, group)
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if req.Check {
		// the home asks before it moves its own compose file: a backup that could not follow is found while nothing has changed
		if problems := syncProblems(ctx, d.m, group, d.home, db); len(problems) > 0 {
			return nil, fmt.Errorf("group %s: not now: %s", group, strings.Join(problems, "; "))
		}
		if _, _, err := followMove(d.m, group, d.self, d.home, *req.Move, true, time.Now()); err != nil {
			return nil, err
		}
		return json.Marshal(update.Plan{Group: group, Home: caller, Self: d.self})
	}
	plan, problems, err := syncStandbyNow(ctx, d.m, group, d.self, d.home, db, updated, req.Move)
	switch {
	case len(problems) > 0:
		return nil, fmt.Errorf("group %s: not now: %s", group, strings.Join(problems, "; "))
	case err != nil:
		return nil, err
	}
	if updated != nil {
		log.Printf("update: group %s's standby follows %s's update of %s to %s (%s): %s", group, caller, updated.Service, updated.Ref, update.Short(updated.ID), plan.Summary())
	} else {
		log.Printf("update: group %s's standby follows %s: %s", group, caller, plan.Summary())
	}
	return json.Marshal(plan)
}

// followMove makes (or with check, only tries) the home's move of a compose tag in this backup's compose file for the service (update.FollowMove).
// The file from before is kept in ~/.hermes-update/<group>/, beside the home's update archives.
func followMove(m *manifest.Manifest, group, self, home string, mv api.SyncMove, check bool, now time.Time) (string, bool, error) {
	dir := m.Services[mv.Service].ComposeDir(self)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(home, dir)
	}
	keep := filepath.Join(home, ".hermes-update", group, fmt.Sprintf("follow-%s-%s-%s-compose.yaml", mv.Service, mv.Compose, now.UTC().Format("20060102T150405")))
	file, moved, err := update.FollowMove(dir, mv.Compose, mv.From, mv.To, keep, check)
	if moved {
		// the copies from before of older follows go, as the home's archives do (update.ArchivesKept)
		if removed, perr := update.PruneArchives(filepath.Dir(keep), []string{"follow-" + mv.Service + "-" + mv.Compose}, update.ArchivesKept, nil); perr != nil {
			log.Printf("update: removing older follow copies: %v", perr)
		} else if len(removed) > 0 {
			log.Printf("update: removed %d older follow copies of %s/%s", len(removed), mv.Service, mv.Compose)
		}
	}
	return file, moved, err
}

// backupOfAny says whether self is a backup of a real group (it then answers POST /v1/update/sync).
func backupOfAny(m *manifest.Manifest, self string) bool {
	for _, g := range m.FailoverGroups {
		if !g.Drill && slices.Contains(g.Backups, self) {
			return true
		}
	}
	return false
}

// syncProblems are the reasons a sync must not run now: the kill switch, a drill, or a group that is not idle (promoted, a request open, a plan
// running or failed, the marker set). A promoted standby is serving: its images are the group's live ones.
func syncProblems(ctx context.Context, m *manifest.Manifest, group, home string, db *state.DB) []string {
	var p []string
	if _, err := os.Stat(defaultKillSwitch()); err == nil {
		p = append(p, "the kill switch is set")
	}
	if d, on, err := failover.ReadDrill(failover.DrillPath(dataDir(), group)); err != nil {
		p = append(p, err.Error())
	} else if on && time.Now().Before(d.Until) {
		p = append(p, "drill mode is on: `hermes failover drill end "+group+"` first")
	}
	h := &failover.Handover{Group: group, DB: db, Marker: absUnder(home, m.GroupMarker(group))}
	return append(p, h.OpenProblems(ctx)...)
}

// standbySyncer is the sync of a group on its first backup, over the real Docker, compose and home.
func standbySyncer(m *manifest.Manifest, group, self, home string) *update.Syncer {
	g := m.FailoverGroups[group]
	d := dockeract.New(dockeract.DefaultSocket)
	c := &standby.Checker{M: m, Group: group, Self: self, Home: home, Compose: standby.ComposeCLI}
	return &update.Syncer{Group: group, Home: g.Home, Self: self, Uses: c.Uses, HomeImages: homeImageSet(m, g.Home, group),
		Local: func(ctx context.Context) (map[string]string, error) {
			ims, err := d.Images(ctx)
			if err != nil {
				return nil, err
			}
			out := map[string]string{}
			for _, im := range ims {
				for _, t := range im.Tags {
					out[t] = im.ID
					for _, d := range im.Digests { // a compose file's repo:tag@sha256:... names this image too
						if repo, _ := tasks.SplitRef(t); strings.HasPrefix(d, repo+"@") {
							out[t+d[len(repo):]] = im.ID
						}
					}
				}
				for _, d := range im.Digests {
					out[d] = im.ID
				}
			}
			return out, nil
		},
		Pull: func(ctx context.Context, from string) error {
			return dockerCLI(ctx, 15*time.Minute, "pull", "-q", from)
		},
		Tag: func(ctx context.Context, from, ref string) error {
			return dockerCLI(ctx, 30*time.Second, "tag", from, ref)
		},
	}
}

// dockerCLI runs the docker command (it has the registry logins), bounded.
func dockerCLI(ctx context.Context, limit time.Duration, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil
}

func printUpdatePlan(w io.Writer, p update.Plan, synced bool) {
	fmt.Fprintf(w, "group %s: the standby %s against the home %s\n", p.Group, p.Self, p.Home)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "SERVICE\tIMAGE\t%s\t%s\tACTION\tDETAIL\n", strings.ToUpper(p.Home), strings.ToUpper(p.Self))
	for _, it := range p.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", it.Service, it.Ref, update.Short(it.HomeID), update.Short(it.LocalID), strings.ToUpper(it.Action), it.Detail)
	}
	tw.Flush()
	for _, u := range p.Unread {
		fmt.Fprintf(w, "not read: %s\n", u)
	}
	fmt.Fprintf(w, "\n%d images: %d match", len(p.Items), p.Count(update.Match))
	if synced {
		fmt.Fprintf(w, ", %d synced, %d failed", p.Count(update.Synced), p.Count(update.Failed))
	} else {
		fmt.Fprintf(w, ", %d to pull", p.Count(update.Pull))
	}
	fmt.Fprintf(w, ", %d to ship, %d not run by %s", p.Count(update.Ship), p.Count(update.Unknown), p.Home)
	if n := p.Count(update.Differs); n > 0 {
		fmt.Fprintf(w, ", %d on another tag there (change the tag here by hand)", n)
	}
	fmt.Fprint(w, ".")
	switch {
	case synced:
		fmt.Fprintln(w, " No container was touched: the next promotion starts the new images.")
	case p.Count(update.Pull) > 0:
		fmt.Fprintf(w, " Nothing was changed: `hermes update services --sync-standby %s` pulls them.\n", p.Group)
	default:
		fmt.Fprintln(w, " Nothing was changed.")
	}
}
