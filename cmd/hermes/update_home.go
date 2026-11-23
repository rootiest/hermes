// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/failback"
	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/registry"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// pendingUpdate is the service an --apply is updating, kept beside the state database from before its plan starts until it ends, so that an
// interrupted update is resumed as it was planned (the plan's steps name the images; planned again, they would name others).
type pendingUpdate struct {
	ID   string          `json:"id"`
	Item update.HomeItem `json:"item"`
}

func pendingPath(group string) string { return filepath.Join(dataDir(), "update-"+group+".json") }

// updateHome is `hermes update services --home <group>` on the group's home: what the registry has for its services now, and with --apply the
// update of each, one at a time (docs/m4.md, "Updating the home").
func updateHome(m *manifest.Manifest, group, self, statePath string, only []string, apply, asJSON bool, stdout, stderr io.Writer) int {
	return updateHomeCtx(context.Background(), m, group, self, statePath, only, apply, asJSON, stdout, stderr)
}

// updateHomeCtx is updateHome under ctx, which may carry the report the run fills (withReport).
func updateHomeCtx(ctx context.Context, m *manifest.Manifest, group, self, statePath string, only []string, apply, asJSON bool, stdout, stderr io.Writer) int {
	g := m.FailoverGroups[group]
	switch {
	case g.Drill:
		fmt.Fprintf(stderr, "hermes: group %s is a drill group: it has no services to update\n", group)
		return 1
	case g.Home != self:
		fmt.Fprintf(stderr, "hermes: %s is not group %s's home: run this on %s\n", self, group, g.Home)
		return 1
	}
	home, _ := os.UserHomeDir()
	db, err := state.Open(statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	u := homeUpdater(m, group, self, home)
	runner := &executor.Runner{DB: db, KillSwitch: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil }}
	record := func(detail string) {
		_ = db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: "update", Detail: detail})
	}
	if apply {
		// an update a crash interrupted is carried on first, as it was planned
		if code := resumeUpdate(ctx, m, group, self, u, runner, record, stdout, stderr); code != 0 {
			return code
		}
		if problems := homeProblems(ctx, group, self, db); len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintf(stderr, "hermes: group %s: not now: %s\n", group, p)
				reportOf(ctx).note(fmt.Sprintf("group %s: not now: %s", group, p))
			}
			return 1
		}
	}
	plan, err := groupPlan(ctx, m, group, self, home, only)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	reportOf(ctx).plan(plan)
	if asJSON && !apply {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(plan)
		return 0
	}
	printHomePlan(stdout, plan)
	if !apply {
		if n := plan.Count(update.HomeUpdate); n > 0 {
			fmt.Fprintf(stdout, "Nothing was changed: `hermes update services --home --apply %s` updates %d, one at a time.\n", group, n)
		} else {
			fmt.Fprintln(stdout, "Nothing was changed.")
		}
		return 0
	}
	if plan.Count(update.HomeUpdate) == 0 {
		fmt.Fprintln(stdout, "Nothing to update.")
		return 0
	}
	win := &updateWindow{path: defaultMaintenancePath(), reason: "updating group " + group + "'s services"}
	defer win.close()
	for _, it := range plan.Items {
		if it.Action != update.HomeUpdate {
			continue
		}
		win.cover(u.Budget(it, len(g.Backups) > 0))
		id := "update-" + group + "-" + it.Service + "-" + time.Now().UTC().Format("20060102T150405")
		if code := runUpdate1(ctx, m, group, self, u, runner, record, pendingUpdate{ID: id, Item: it}, stdout, stderr); code != 0 {
			return code
		}
	}
	fmt.Fprintf(stdout, "group %s: every update is done and %s follow.\n", group, strings.Join(g.Backups, " and "))
	return 0
}

// resumeUpdate carries on an update that was interrupted (its record says running), or forgets one that ended.
func resumeUpdate(ctx context.Context, m *manifest.Manifest, group, self string, u update.Updater, runner *executor.Runner, record func(string), stdout, stderr io.Writer) int {
	b, err := os.ReadFile(pendingPath(group))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	var p pendingUpdate
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s cannot be read (%v): look at it, and remove it once nothing is half-updated\n", pendingPath(group), err)
		return 1
	}
	if rec, err := runner.DB.GetPlan(ctx, p.ID); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	} else if rec == nil {
		_ = os.Remove(pendingPath(group)) // its plan never started: it is planned afresh, after the checks
		return 0
	}
	fmt.Fprintf(stdout, "carrying on the update of %s that was interrupted (plan %s)\n", p.Item.Service, p.ID)
	return runUpdate1(ctx, m, group, self, u, runner, record, p, stdout, stderr)
}

// runUpdate1 updates one service and, when it is healthy, has the standby follow it. A non-zero code stops the run.
func runUpdate1(ctx context.Context, m *manifest.Manifest, group, self string, u update.Updater, runner *executor.Runner, record func(string), p pendingUpdate, stdout, stderr io.Writer) int {
	it := p.Item
	if !applyOne(ctx, u, runner, record, pendingPath(group), p, stdout, stderr) {
		return 1
	}
	img, err := updatedImage(ctx, it)
	if err != nil {
		// the backups then follow the home's catalog alone, which may still list the old image: the check of each answer below says so
		fmt.Fprintf(stderr, "hermes: %s: the image it runs now could not be read (%v): the backups follow what %s's catalog lists\n", it.Service, err, self)
	}
	ask := func(ctx context.Context, backup string, img *api.SyncImage) (update.Plan, bool, error) {
		return askBackupToSync(ctx, m, self, backup, group, img, moveOf(it))
	}
	code := followUpdate(ctx, m.FailoverGroups[group].Backups, group, self, it, img, ask, record, stdout, stderr)
	if code != 0 {
		reportOf(ctx).notFollowed(it.Service, "updated on "+self+", but a backup did not follow: `hermes update services --sync-standby "+group+"` there")
	}
	return code
}

// applyOne runs the update of one service as it was planned (p, kept in pending until its plan ends, so that a crash carries it on) and says how
// it ended: true when the new version is healthy (the commit), false after a rollback, a failure or a refusal, each said on stderr.
func applyOne(ctx context.Context, u update.Updater, runner *executor.Runner, record func(string), pending string, p pendingUpdate, stdout, stderr io.Writer) bool {
	it := p.Item
	b, _ := json.Marshal(p)
	if err := os.MkdirAll(filepath.Dir(pending), 0o700); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return false
	}
	if err := os.WriteFile(pending, b, 0o600); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return false
	}
	if it.To != "" {
		fmt.Fprintf(stdout, "updating %s: %s -> %s (%s moves to %s)\n", itemLabel(it), orDash(it.Current), it.Candidate, it.File, it.To)
	} else {
		fmt.Fprintf(stdout, "updating %s: %s -> %s\n", itemLabel(it), update.Short(it.OldID), it.From)
	}
	res, err := runner.Run(ctx, u.PlanFor(p.ID, it))
	if err != nil {
		if rec, _ := runner.DB.GetPlan(ctx, p.ID); rec == nil {
			_ = os.Remove(pending) // refused before it started (the kill switch, a receive running): nothing to carry on
			reportOf(ctx).outcome(u.Group, it, updRefused, err.Error())
		} else {
			reportOf(ctx).outcome(u.Group, it, updFailed, err.Error())
		}
		fmt.Fprintf(stderr, "hermes: %s: %v\n", itemLabel(it), err)
		return false
	}
	_ = os.Remove(pending)
	switch res.Status {
	case state.PlanDone:
		if it.To != "" {
			record(fmt.Sprintf("updated %s from %s to %s: %s now names %s (was %s; the file and data from before: %s, %s)", itemLabel(it), orDash(it.Current),
				it.Candidate, it.File, it.To, update.Short(it.OldID), u.ComposeBackup(p.ID, it.File), u.Archive(p.ID)))
		} else {
			record(fmt.Sprintf("updated %s to %s (was %s; its data from before: %s)", itemLabel(it), it.From, update.Short(it.OldID), u.Archive(p.ID)))
		}
		fmt.Fprintf(stdout, "%s is healthy on %s\n", itemLabel(it), it.From)
		reportOf(ctx).outcome(u.Group, it, updApplied, "")
		return true
	case state.PlanUndone:
		record(fmt.Sprintf("the update of %s to %s was rolled back: %v", itemLabel(it), it.From, res.Err))
		reportOf(ctx).outcome(u.Group, it, updRolledBack, fmt.Sprint(res.Err))
		fmt.Fprintf(stderr, "hermes: the update of %s was rolled back (%v): it runs %s again on its data from before the update; what the new version wrote is in %s.hermes-undone-*\n",
			itemLabel(it), res.Err, update.Short(it.OldID), strings.Join(it.Paths, ", "))
		if it.To != "" {
			fmt.Fprintf(stderr, "hermes: %s names %s again\n", it.File, it.Written)
		}
	default:
		record(fmt.Sprintf("the update of %s to %s failed and needs a person: %v", itemLabel(it), it.From, res.Err))
		reportOf(ctx).outcome(u.Group, it, updFailed, fmt.Sprintf("failed and not undone (plan %s): %v", p.ID, res.Err))
		fmt.Fprintf(stderr, "hermes: the update of %s failed and was not undone (%v): look at %s (plan %s)\n", itemLabel(it), res.Err, it.Service, p.ID)
	}
	return false
}

// itemLabel names an item as the plan prints it: the service, or service/compose service when they differ.
func itemLabel(it update.HomeItem) string {
	if it.Compose == "" || it.Compose == it.Service {
		return it.Service
	}
	return it.Service + "/" + it.Compose
}

// updatedImage is the image a service runs right after its update (its container, as Docker has it now), for the backups' follow request.
var updatedImage = func(ctx context.Context, it update.HomeItem) (*api.SyncImage, error) {
	r, err := runningOf(ctx, dockeract.New(dockeract.DefaultSocket), it.Dir, it.Compose)
	if err != nil {
		return nil, err
	}
	if r.ImageID == "" {
		return nil, fmt.Errorf("%s has no container", it.Compose)
	}
	digests := r.Digests
	if it.From != "" && !slices.Contains(digests, it.From) {
		digests = append(slices.Clone(digests), it.From) // the digest the update pulled: the backup pulls it, then checks the ID
	}
	return &api.SyncImage{Service: it.Service, Ref: followedRef(it), ID: r.ImageID, Digests: digests}, nil
}

// followedRef is the image reference a backup must hold after following it: the compose file's, or the one a move wrote there.
func followedRef(it update.HomeItem) string {
	if it.To != "" {
		return standby.Normalize(it.To)
	}
	return it.Ref
}

// moveOf is the move of the item's compose tag a backup makes in its own compose file (nil when the update moves none).
func moveOf(it update.HomeItem) *api.SyncMove {
	if it.To == "" {
		return nil
	}
	return &api.SyncMove{Service: it.Service, Compose: it.Compose, From: it.Written, To: it.To}
}

// groupPlan is the plan of a group's home with each move of a compose tag checked with the group's backups (checkMoves).
func groupPlan(ctx context.Context, m *manifest.Manifest, group, self, home string, only []string) (update.HomePlan, error) {
	plan, err := homePlanner(m, group, self, home).Plan(ctx, only)
	if err != nil {
		return plan, err
	}
	checkMoves(ctx, &plan, m.FailoverGroups[group].Backups, func(ctx context.Context, backup string, mv *api.SyncMove) error {
		return askBackupToCheck(ctx, m, self, backup, group, mv)
	})
	return plan, nil
}

// checkMoves asks every backup whether its compose file can follow each move of a compose tag the plan makes, before anything moves: a move that
// one backup cannot follow is held (NOFOLLOW, update.HomeItem.HoldMove). Moving the home's file alone would leave that backup to promote the old
// version on data the new one may have migrated.
func checkMoves(ctx context.Context, plan *update.HomePlan, backups []string, check func(ctx context.Context, backup string, mv *api.SyncMove) error) {
	for i := range plan.Items {
		it := &plan.Items[i]
		mv := moveOf(*it)
		if it.Action != update.HomeUpdate || mv == nil {
			continue
		}
		var why []string
		for _, b := range backups {
			if err := check(ctx, b, mv); err != nil {
				why = append(why, fmt.Sprintf("%s cannot follow the move: %s", b, strings.Join(strings.Fields(err.Error()), " ")))
			}
		}
		if len(why) > 0 {
			it.HoldMove(strings.Join(why, "; "))
		}
	}
}

// followUpdate asks every backup of the group to follow the update of it (img is the image it runs now; nil when it could not be read), and
// judges each answer: the backup must hold the new image afterwards. An image of it that the backup left UNKNOWN (it took the home to run no
// container of it: the home's catalog still listed the old one, hermes #259), SHIP, or did not plan at all is a failure, as a failed pull is.
// Each backup is asked even when one before it did not follow (docs/m4g.md): a later backup left behind would promote an old image. Non-zero when
// one did not follow.
func followUpdate(ctx context.Context, backups []string, group, self string, it update.HomeItem, img *api.SyncImage,
	ask func(ctx context.Context, backup string, img *api.SyncImage) (update.Plan, bool, error), record func(string), stdout, stderr io.Writer) int {
	code := 0
	for _, backup := range backups {
		fmt.Fprintf(stdout, "asking %s to follow...\n", backup)
		sp, older, err := ask(ctx, backup, img)
		if err != nil {
			record(fmt.Sprintf("%s did not follow the update of %s: %v", backup, it.Service, err))
			fmt.Fprintf(stderr, "hermes: %s is updated here, but %s did not follow (%v): run `hermes update services --sync-standby %s` there before anything else\n", it.Service, backup, err, group)
			code = 1
			continue
		}
		if older && img != nil {
			fmt.Fprintf(stdout, "%s runs a Hermes that takes no image in the request: it follows %s's catalog\n", backup, self)
		}
		if sp.Count(update.Failed) > 0 {
			record(fmt.Sprintf("%s did not follow the update of %s: %s", backup, it.Service, sp.Summary()))
			fmt.Fprintf(stderr, "hermes: %s is updated here, but %s could not pull every image (%s):\n", it.Service, backup, sp.Summary())
			printUpdatePlan(stderr, sp, true)
			fmt.Fprintf(stderr, "run `hermes update services --sync-standby %s` there before anything else\n", group)
			code = 1
			continue
		}
		if why := sp.NotFollowed(followedRef(it)); why != "" {
			record(fmt.Sprintf("%s did not follow the update of %s: %s", backup, it.Service, why))
			fmt.Fprintf(stderr, "hermes: %s is updated here, but %s does not hold its new image (%s; %s):\n", it.Service, backup, why, sp.Summary())
			printUpdatePlan(stderr, sp, true)
			fmt.Fprintf(stderr, "run `hermes update services --sync-standby %s` there before anything else\n", group)
			code = 1
			continue
		}
		fmt.Fprintf(stdout, "%s follows: %s\n", backup, sp.Summary())
	}
	return code
}

// askBackupToSync is the signed POST /v1/update/sync to a backup of the group; it answers once its pulls are done. img, when not nil, is the image
// the home has just updated a service to; older is true when the backup's Hermes refused it (an unknown field) and was asked again without it.
func askBackupToSync(ctx context.Context, m *manifest.Manifest, self, backup, group string, img *api.SyncImage, mv *api.SyncMove) (sp update.Plan, older bool, err error) {
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		return sp, false, errors.New("this host has no host key to ask with")
	}
	sign := func(req *http.Request, body []byte) error { return hostSigner(k, self)(req, body, backup) }
	return requestSync(ctx, peerBase(m.Hosts[backup])+"/v1/update/sync", backup, sign, api.SyncRequest{Group: group, Updated: img, Move: mv})
}

// askBackupToCheck asks a backup whether its compose file can follow the move (the signed sync request with check set): nil when it can. It
// changes nothing there.
func askBackupToCheck(ctx context.Context, m *manifest.Manifest, self, backup, group string, mv *api.SyncMove) error {
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		return errors.New("this host has no host key to ask with")
	}
	sign := func(req *http.Request, body []byte) error { return hostSigner(k, self)(req, body, backup) }
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return requestCheck(ctx, peerBase(m.Hosts[backup])+"/v1/update/sync", backup, sign, group, mv)
}

// requestCheck posts the check of a move. A backup that answers 400 runs a Hermes from before moves were followed: it cannot follow one.
func requestCheck(ctx context.Context, url, backup string, sign func(*http.Request, []byte) error, group string, mv *api.SyncMove) error {
	_, status, err := postSync(ctx, url, backup, sign, api.SyncRequest{Group: group, Move: mv, Check: true})
	if status == http.StatusBadRequest {
		return fmt.Errorf("its Hermes does not follow a move of a compose tag (deploy it first): %v", err)
	}
	return err
}

// requestSync posts the sync request, and when the backup answers 400 to one that names the updated image (a Hermes from before the field, which
// refuses an unknown field) asks again with the group alone: that backup follows the home's catalog, as before.
func requestSync(ctx context.Context, url, backup string, sign func(*http.Request, []byte) error, req api.SyncRequest) (update.Plan, bool, error) {
	sp, status, err := postSync(ctx, url, backup, sign, req)
	if status == http.StatusBadRequest && req.Updated != nil {
		req.Updated, req.Move = nil, nil
		sp, _, err = postSync(ctx, url, backup, sign, req)
		return sp, true, err
	}
	return sp, false, err
}

func postSync(ctx context.Context, url, backup string, sign func(*http.Request, []byte) error, sr api.SyncRequest) (update.Plan, int, error) {
	var sp update.Plan
	body, _ := json.Marshal(sr)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return sp, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := sign(req, body); err != nil {
		return sp, 0, err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Minute}).Do(req)
	if err != nil {
		return sp, 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return sp, resp.StatusCode, fmt.Errorf("%s answered %s: %s", backup, resp.Status, strings.TrimSpace(string(b)))
	}
	return sp, resp.StatusCode, json.Unmarshal(b, &sp)
}

// homeProblems are the reasons the home must not update now: the kill switch, a group that is promoted (the backup serves: the home's copies are
// stopped), a plan of the group running here (a receive), or one that failed and needs a person.
func homeProblems(ctx context.Context, group, self string, db *state.DB) []string {
	var p []string
	if _, err := os.Stat(defaultKillSwitch()); err == nil {
		p = append(p, "the kill switch is set")
	}
	if places, err := db.Placements(ctx); err != nil {
		p = append(p, err.Error())
	} else if pl, ok := places[group]; ok && pl.Owner != "" && pl.Owner != self {
		p = append(p, "the group is promoted ("+pl.Owner+" serves it): fail it back first")
	}
	if run, err := db.RunningPlan(ctx, group); err != nil {
		p = append(p, err.Error())
	} else if run != nil {
		p = append(p, "plan "+run.ID+" ("+run.Kind+") is running here")
	}
	if plans, err := db.Plans(ctx, group, 1); err == nil && len(plans) > 0 && plans[0].Status == state.PlanFailed {
		p = append(p, "plan "+plans[0].ID+" ("+plans[0].Kind+") failed and needs a person")
	}
	return p
}

// homePlanner is the home's plan over the real compose, Docker and registry.
func homePlanner(m *manifest.Manifest, group, self, home string) *update.HomePlanner {
	c := &standby.Checker{M: m, Group: group, Self: self, Home: home, Compose: standby.ComposeCLI}
	d := dockeract.New(dockeract.DefaultSocket)
	h := &update.HomePlanner{Group: group, Self: self, Uses: c.Uses,
		Running: func(ctx context.Context, dir, compose string) (update.Running, error) {
			return runningOf(ctx, d, dir, compose)
		},
		Remote: remoteDigest,
		Locked: func(s string) string {
			if l := m.Services[s].VersionLock; l != nil {
				return l.Image
			}
			return ""
		},
		HealthHTTP: func(s string) string { return m.Services[s].Health.HTTP },
		Paths:      func(s string) []string { return failback.ServiceArchivePaths(m, group, s) },
		Compose:    standby.ComposeCLI, HomeDir: home,
	}
	withVersions(h, m)
	// the home moves its own compose file; each backup moves its own as the follow asks (checkMoves first). A copy outside the group has nobody
	// to move it.
	h.MoveTags, h.ImageAt = true, update.ImageAt
	backups := m.FailoverGroups[group].Backups
	h.Copies = func(s string) []string {
		var out []string
		for _, f := range m.Services[s].Fallbacks {
			if !slices.Contains(backups, f) {
				out = append(out, f)
			}
		}
		return out
	}
	return h
}

// withVersions has the planner read versions from the registry's tag lists (hermes #277), with one client for the plan so that each repository is
// asked once, and the manifest's update range of each service.
func withVersions(h *update.HomePlanner, m *manifest.Manifest) {
	c := registry.New()
	h.Tags = c.Tags
	h.TagDigest = c.Digest
	h.Remote = remoteOr(h.Remote, c.Digest)
	h.Range = func(s string) string { return m.Services[s].Update }
	h.Changelog = func(s string) string { return m.Services[s].Changelog }
}

// updateWindow is the maintenance window an update run keeps open on this host (hermes #276): before each service it is opened, or extended, for
// that service's budget (update.Updater.Budget), so that a long run never outlives it and a run that dies leaves one that ends within a service's
// budget. A window someone else opened is left as it is. close ends the run's own window.
type updateWindow struct {
	path, reason string
	owned        bool
	now          func() time.Time
}

func (w *updateWindow) cover(d time.Duration) {
	now := time.Now()
	if w.now != nil {
		now = w.now()
	}
	st, _ := maintenance.Read(w.path, now)
	switch {
	case st.Active && (!w.owned || st.Reason != w.reason):
		return // the owner's own window (or one opened since): theirs to end
	case st.Active && st.Remaining(now) >= d:
		return
	}
	d = min(max(d, maintenance.Min), maintenance.Max)
	if _, err := maintenance.Open(w.path, now, d, w.reason); err == nil {
		w.owned = true
	}
}

func (w *updateWindow) close() {
	if !w.owned {
		return
	}
	if st, _ := maintenance.Read(w.path, time.Now()); st.Reason == w.reason {
		_ = maintenance.Close(w.path)
	}
}

// homeUpdater makes the plans over the real Docker, compose, helper container and Caddy maintenance folder.
func homeUpdater(m *manifest.Manifest, group, self, home string) update.Updater {
	h := m.Hosts[self]
	u := update.Updater{Group: group, HomeDir: home, Public: h.Public,
		Steps: &executor.Steps{Home: home, Compose: executor.DockerCompose{}, Health: executor.DockerHealth, Root: executor.DockerRoot{}, HTTP: executor.HTTPAt},
		Pull: func(ctx context.Context, from string) error {
			return dockerCLI(ctx, 15*time.Minute, "pull", "-q", from)
		},
		Tag: func(ctx context.Context, image, ref string) error {
			return dockerCLI(ctx, 30*time.Second, "tag", image, ref)
		},
	}
	if h.MaintenancePages != "" {
		u.Pages = absUnder(home, h.MaintenancePages)
	}
	return u
}

// runningOf is the container of a compose service and its image: `docker compose ps -a -q`, then the container and the image.
func runningOf(ctx context.Context, d *dockeract.Client, dir, compose string) (update.Running, error) {
	var r update.Running
	cmd := exec.CommandContext(ctx, "docker", "compose", "ps", "-a", "-q", compose)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return r, fmt.Errorf("docker compose ps in %s: %w", dir, err)
	}
	id := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if id == "" {
		return r, nil // not created
	}
	out, err = exec.CommandContext(ctx, "docker", "inspect", "-f",
		`{{.Name}}|{{.Image}}|{{.State.Status}}|{{if .State.Health}}yes{{end}}|{{index .Config.Labels "com.docker.compose.project.config_files"}}`, id).Output()
	if err != nil {
		return r, fmt.Errorf("docker inspect %s: %w", id, err)
	}
	f := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(f) != 5 {
		return r, fmt.Errorf("docker inspect %s: %q", id, out)
	}
	r.Container, r.ImageID, r.State, r.Healthy = strings.TrimPrefix(f[0], "/"), f[1], f[2], f[3] == "yes"
	for _, cf := range strings.Split(f[4], ",") {
		if cf = strings.TrimSpace(cf); cf != "" {
			r.ComposeFiles = append(r.ComposeFiles, cf)
		}
	}
	ims, err := d.Images(ctx)
	if err != nil {
		return r, err
	}
	for _, im := range ims {
		if im.ID == r.ImageID {
			r.Digests = im.Digests
		}
	}
	if v, err := exec.CommandContext(ctx, "docker", "image", "inspect", "-f",
		`{{index .Config.Labels "org.opencontainers.image.version"}}|{{index .Config.Labels "org.opencontainers.image.source"}}`, r.ImageID).Output(); err == nil {
		r.Version, r.Source, _ = strings.Cut(strings.TrimSpace(string(v)), "|")
	}
	return r, nil
}

// remoteDigest asks the registry what a tag points at now, without pulling (`docker buildx imagetools inspect`): repository@sha256:...
func remoteDigest(ctx context.Context, ref string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "buildx", "imagetools", "inspect", ref, "--format", "{{json .Manifest}}")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if strings.Contains(msg, "unknown flag") || strings.Contains(msg, "unknown command") || strings.Contains(msg, "is not a docker command") {
			// an old Docker (Iolaus's): its error must not read as "no registry has it", which says the image was built here
			return "", fmt.Errorf("%w: %s", update.ErrCannotAsk, firstLine(msg))
		}
		return "", fmt.Errorf("%v: %s", err, msg)
	}
	var man struct {
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(out.Bytes(), &man); err != nil || !strings.HasPrefix(man.Digest, "sha256:") {
		return "", fmt.Errorf("imagetools inspect %s: no digest in %q", ref, strings.TrimSpace(out.String()))
	}
	return imageref.Repo(ref) + "@" + man.Digest, nil
}

// remoteOr is ask, or, on a host whose Docker cannot ask (update.ErrCannotAsk: Iolaus's has no `imagetools inspect --format`), the registry's
// HTTP API through digest: what the tag points at, the same index digest Docker pulls by. A registry that has no such image says so
// (registry.ErrNotFound, which reads a bare name as built here); any other failure keeps the service UNKNOWN, never BUILT.
func remoteOr(ask func(context.Context, string) (string, error), digest func(ctx context.Context, ref, tag string) (string, error)) func(context.Context, string) (string, error) {
	return func(ctx context.Context, ref string) (string, error) {
		from, err := ask(ctx, ref)
		if !errors.Is(err, update.ErrCannotAsk) {
			return from, err
		}
		_, tag, _ := imageref.Split(ref)
		if tag == "" {
			tag = "latest"
		}
		d, rerr := digest(ctx, ref, tag)
		switch {
		case errors.Is(rerr, registry.ErrNotFound):
			return "", rerr
		case rerr != nil:
			return "", fmt.Errorf("%w; the registry's API: %v", err, rerr)
		}
		return imageref.Repo(ref) + "@" + d, nil
	}
}

func printHomePlan(w io.Writer, p update.HomePlan) {
	if p.Group == "" {
		fmt.Fprintf(w, "%s: its services outside the failover groups against the registry\n", p.Home)
	} else {
		fmt.Fprintf(w, "group %s: the home %s against the registry\n", p.Group, p.Home)
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tIMAGE\tVERSION\tUPDATE\tACTION\tDETAIL")
	for _, it := range p.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", itemLabel(it), shortRef(it.Ref), versionShown(it), orDash(it.Range), strings.ToUpper(it.Action), it.Detail)
	}
	tw.Flush()
	for _, u := range p.Unread {
		fmt.Fprintf(w, "not read: %s\n", u)
	}
	var newer, notes []string
	for _, it := range p.Items {
		for _, n := range it.Newer {
			newer = append(newer, fmt.Sprintf("  %s\t%s\t%s\t%s\t%s", itemLabel(it), n.Version, n.Level, n.Why, n.Notes))
		}
		if it.Note != "" {
			notes = append(notes, fmt.Sprintf("  %s: %s", itemLabel(it), it.Note))
		}
	}
	if len(newer) > 0 {
		fmt.Fprintf(w, "\nnewer versions not taken:\n")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, l := range newer {
			fmt.Fprintln(tw, l)
		}
		tw.Flush()
	}
	var takes []string
	for _, it := range p.Items {
		if it.Action == update.HomeUpdate && it.Candidate != "" && it.ReleaseNotes != "" {
			takes = append(takes, fmt.Sprintf("  %s\t%s\t%s", itemLabel(it), it.Candidate, it.ReleaseNotes))
		}
	}
	if len(takes) > 0 {
		fmt.Fprintf(w, "\nrelease notes of the versions to take:\n")
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, l := range takes {
			fmt.Fprintln(tw, l)
		}
		tw.Flush()
	}
	if len(notes) > 0 {
		fmt.Fprintf(w, "\nversions not read:\n%s\n", strings.Join(notes, "\n"))
	}
	parts := []string{fmt.Sprintf("%d to update", p.Count(update.HomeUpdate)), fmt.Sprintf("%d current", p.Count(update.HomeCurrent))}
	for _, c := range []struct{ action, what string }{{update.HomeLocked, "held"}, {update.HomeBuilt, "built here"}, {update.HomeStopped, "stopped"},
		{update.HomeNoHealth, "without a health check"}, {update.HomeNoBackup, "without a backup"}, {update.HomeBusy, "busy runners"},
		{update.HomePaired, "paired"}, {update.HomeOutside, "outside their range"}, {update.HomeManual, "updated by hand"},
		{update.HomeNoFollow, "held by a backup"}, {update.HomeUnknown, "unknown"}} {
		if n := p.Count(c.action); n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, c.what))
		}
	}
	fmt.Fprintf(w, "\n%d services: %s.\n", len(p.Items), strings.Join(parts, ", "))
}

// versionShown is an item's version as the plan prints it: the version that runs (from the tag list, else "-"), and the version it would take or
// its moving tag points at: "12.1.0 -> 12.1.2".
func versionShown(it update.HomeItem) string {
	v := orDash(it.Current)
	if it.Candidate != "" && it.Candidate != it.Current {
		v += " -> " + it.Candidate
	}
	return v
}

// shortRef is an image reference without its digest pin, which the plan's JSON keeps.
func shortRef(ref string) string {
	repo, tag, _ := imageref.Split(ref)
	if tag == "" {
		return repo
	}
	return repo + ":" + tag
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// updateWatch is the standing report-only run of the home's plan (docs/m4.md, "Updating the home"): each real group's home asks the registry once a
// day, and a service it could update is an info finding (update-available) until it is updated. It pulls and changes nothing, and tells no one
// more than the finding: when to update is the owner's decision.
type updateWatch struct {
	mu     sync.Mutex
	latest map[string]update.HomePlan // by group
	groups []string
	plan   func(ctx context.Context, group string) (update.HomePlan, error)
	every  time.Duration
	first  time.Duration
	logf   func(string, ...any)
}

// updateWatchEvery is how often the homes ask the registry.
const updateWatchEvery = 24 * time.Hour

func (w *updateWatch) drift() []catalog.Drift {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []catalog.Drift
	for _, g := range w.groups {
		for _, it := range w.latest[g].Items {
			if it.Action == update.HomeUpdate {
				out = append(out, catalog.Drift{Severity: catalog.Info, Code: "update-available", Service: it.Service,
					Message: fmt.Sprintf("group %s: %s (`hermes update services --home %s` shows the plan)", g, it.Detail, g)})
			}
		}
	}
	return out
}

// Run asks after w.first and then every w.every until ctx ends.
func (w *updateWatch) Run(ctx context.Context) {
	timer := time.NewTimer(w.first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		for _, g := range w.groups {
			p, err := w.plan(ctx, g)
			if err != nil {
				if w.logf != nil {
					w.logf("update: group %s: the registry could not be asked: %v", g, err)
				}
				continue
			}
			w.mu.Lock()
			w.latest[g] = p
			w.mu.Unlock()
			if n := p.Count(update.HomeUpdate); n > 0 && w.logf != nil {
				w.logf("update: group %s: %d services have a newer image (hermes update services --home %s)", g, n, g)
			}
		}
		timer.Reset(w.every)
	}
}

// startUpdateWatch runs the daily report for each real group this host is the home of; the drift it returns is nil on any other host.
func startUpdateWatch(ctx context.Context, m *manifest.Manifest, self, home string) func() []catalog.Drift {
	var groups []string
	for name, g := range m.FailoverGroups {
		if !g.Drill && g.Home == self {
			groups = append(groups, name)
		}
	}
	if len(groups) == 0 {
		return nil
	}
	sort.Strings(groups)
	w := &updateWatch{latest: map[string]update.HomePlan{}, groups: groups, every: updateWatchEvery, first: 10 * time.Minute, logf: log.Printf,
		plan: func(ctx context.Context, g string) (update.HomePlan, error) {
			return homePlanner(m, g, self, home).Plan(ctx, nil)
		}}
	go w.Run(ctx)
	log.Printf("update: asking the registry for newer images of groups %v every %s (report only)", groups, updateWatchEvery)
	return w.drift
}
