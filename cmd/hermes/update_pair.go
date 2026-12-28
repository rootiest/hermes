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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/imageref"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// A live pair's update (hermes #310; docs/rollout/failover.md, "Updating a live pair"). The host that runs `hermes update <service>` (or the pair's lead, the
// replica's source, in the scheduled run) coordinates it; every copy, its own included, does its part as a pairAgent, asked over the signed
// POST /v1/update/pair, the channel a group's home already uses to have its backups follow an update (POST /v1/update/sync). Each host runs the
// steps on its own Docker with its own state database, kill switch, pending file and maintenance window, as for any update of it.

// pairPrepared is a copy's answer to prepare: the files it keeps from before, and the image each update pulled, as Docker has it now.
type pairPrepared struct {
	Archive []string    `json:"archive,omitempty"`
	Notes   []string    `json:"notes,omitempty"`
	Images  []pairImage `json:"images,omitempty"`
}

// pairImage is one image a copy pulled: its line in the plan, the registry digest it was pulled by, and the image ID and repository digests
// Docker gives it after the pull.
type pairImage struct {
	Label   string   `json:"label"`
	From    string   `json:"from"`
	ID      string   `json:"id"`
	Digests []string `json:"digests,omitempty"`
}

// pairApplied is a copy's answer to apply and rollback: its plan and how it ended (state.PlanDone, PlanUndone, PlanFailed, or "refused" when it
// never started), with what it printed.
type pairApplied struct {
	Plan   string `json:"plan"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	Output string `json:"output,omitempty"`
	// NotBack: its update was rolled back (PlanUndone), but the copy is not back as it was (Error says what is not) and needs a person.
	NotBack bool `json:"not_back,omitempty"`
	// Rejected: it was rolled back because the new version did not start or did not get healthy, not because of the host.
	Rejected bool `json:"rejected,omitempty"`
}

const pairRefused = "refused"

// pairLockWait lets a copy's host finish the update it is in the middle of (its own scheduled run, which may overlap the lead's) before it does
// its part; the coordinator's request waits an hour.
const pairLockWait = 10 * time.Minute

// pairClaim is what a copy keeps while a pair update holds its service (~/.local/share/hermes/update-pair-<service>.json): another pair update
// is refused until it is released or its time is up, so that a coordinator that died leaves nothing held for ever.
type pairClaim struct {
	Pair   string    `json:"pair"`
	By     string    `json:"by"`
	Hosts  []string  `json:"hosts"`
	Until  time.Time `json:"until"`
	Window string    `json:"window,omitempty"` // the reason of the maintenance window it opened ("" when one was open already)
	Hold   bool      `json:"hold,omitempty"`
	// Items is the copy's own plan of the service, made when it was prepared: what it updates and takes back is this, never a request's items.
	Items []update.HomeItem `json:"items,omitempty"`
}

// pairAgent is one host's part of a pair update. Every source is injected: the real ones are realPairAgent's, the tests use fakes.
type pairAgent struct {
	m         *manifest.Manifest
	self      string
	home      string
	data      string // Hermes's data folder: the claim, the pending update and the replica folder (its holds) are in it
	maintPath string
	killed    func() bool
	// openDB is the state database for one request, and how to let it go.
	openDB   func() (*state.DB, func(), error)
	planner  func(service string) *update.HomePlanner
	updater  update.Updater
	snapshot func(ctx context.Context, src, dst string) error
	inspect  func(ctx context.Context, from string) (id string, digests []string, err error)
	now      func() time.Time
	// lockWait is how long a phase that changes the copy waits for an update that runs on this host already.
	lockWait time.Duration
	// gate has a stopping Hermes wait for the phase in progress.
	gate phaseGate
}

// realPairAgent is the agent over the real Docker, compose, registry and state database. db, when not nil, is the one to use (the command
// line's); nil, each request opens the host's own (the daemon's API).
func realPairAgent(m *manifest.Manifest, self, home string, db *state.DB) *pairAgent {
	return &pairAgent{m: m, self: self, home: home, data: dataDir(), maintPath: defaultMaintenancePath(),
		killed: func() bool { _, err := os.Stat(defaultKillSwitch()); return err == nil },
		openDB: func() (*state.DB, func(), error) {
			if db != nil {
				return db, func() {}, nil
			}
			d, err := state.Open(defaultStatePath())
			if err != nil {
				return nil, nil, err
			}
			return d, func() { d.Close() }, nil
		},
		planner: func(service string) *update.HomePlanner { return pairPlanner(m, self, home, service) },
		updater: localUpdater(m, self, home),
		snapshot: func(ctx context.Context, src, dst string) error {
			_, err := replicate.SnapshotSQLite(ctx, src, dst, time.Minute)
			return err
		},
		inspect:  inspectImage,
		now:      time.Now,
		lockWait: pairLockWait}
}

// pairPlanner is a copy's plan of a paired service: the planner of the services outside the groups without the pair check (the pair's own judge
// takes its place, update.JudgePair).
func pairPlanner(m *manifest.Manifest, self, home, service string) *update.HomePlanner {
	h := localPlanner(m, self, home, []string{service})
	h.Live, h.Shares = nil, nil
	return h
}

// inspectImage is the image ID and repository digests of an image Docker has, by a reference to it.
func inspectImage(ctx context.Context, ref string) (string, []string, error) {
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "-f", `{{.Id}}|{{join .RepoDigests ","}}`, ref).Output()
	if err != nil {
		return "", nil, fmt.Errorf("docker image inspect %s: %w", ref, err)
	}
	id, ds, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	var digests []string
	for _, d := range strings.Split(ds, ",") {
		if d = strings.TrimSpace(d); d != "" {
			digests = append(digests, d)
		}
	}
	return id, digests, nil
}

// pairHost says whether self runs a copy of a pair that can be updated together (it then answers POST /v1/update/pair).
func pairHost(m *manifest.Manifest, self string) bool {
	for id := range m.Services {
		if pairService(m, self, id) {
			return true
		}
	}
	return false
}

// pairService says whether a service is a pair self runs a copy of and that can be updated together: outside the failover groups, live here and
// on another host, with a one-way replica (update.PairOrder).
func pairService(m *manifest.Manifest, self, id string) bool {
	s, ok := m.Services[id]
	if !ok || m.Membership(id).Group != "" || !slices.Contains(s.Live, self) {
		return false
	}
	_, _, why := update.PairOrder(m, id)
	return why == ""
}

// Pair does one phase of a pair update for the copy here.
func (a *pairAgent) Pair(ctx context.Context, caller string, req api.PairRequest) (json.RawMessage, error) {
	if !pairService(a.m, a.self, req.Service) || !slices.Contains(a.m.Services[req.Service].Live, caller) {
		return nil, api.ErrNotAllowed
	}
	var out any
	var err error
	if req.Phase == api.PairPrepare || req.Phase == api.PairApply || req.Phase == api.PairRollback {
		held, release, err := a.begin(ctx, req.Phase == api.PairRollback)
		if err != nil {
			if req.Phase == api.PairPrepare {
				return nil, fmt.Errorf("not now: %w", err)
			}
			return json.Marshal(pairApplied{Status: pairRefused, Error: "not now: " + err.Error()})
		}
		defer release()
		ctx = held
	}
	switch req.Phase {
	case api.PairPlan:
		out, err = a.planner(req.Service).Plan(ctx, []string{req.Service})
	case api.PairPrepare:
		out, err = a.prepare(ctx, caller, req)
	case api.PairApply:
		out, err = a.apply(ctx, req)
	case api.PairRollback:
		out, err = a.rollback(ctx, req)
	case api.PairRelease:
		out, err = a.release(req)
	default:
		return nil, fmt.Errorf("no phase %q", req.Phase)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

var errStopping = errors.New("hermes is stopping here")

// begin readies a phase that changes the copy: it takes this host's update lock, waiting for an update that runs here already, and has a stopping
// Hermes wait for the phase. While Hermes stops none begins but a rollback (back), without which a copy would stay on a version the pair gave up.
func (a *pairAgent) begin(ctx context.Context, back bool) (context.Context, func(), error) {
	if !a.gate.enter(back) {
		return ctx, nil, errStopping
	}
	deadline := time.Now().Add(a.lockWait)
	for {
		held, release, err := holdUpdates(ctx, filepath.Join(a.data, updateLockName), min(a.lockWait, time.Second))
		if err == nil {
			return held, func() { release(); a.gate.leave() }, nil
		}
		if !back && a.gate.isStopping() {
			err = errStopping
		}
		if !errors.Is(err, errUpdateBusy) || !time.Now().Before(deadline) {
			a.gate.leave()
			return ctx, nil, err
		}
	}
}

func (a *pairAgent) claimPath(service string) string {
	return filepath.Join(a.data, "update-pair-"+service+".json")
}

func (a *pairAgent) replicas() string { return filepath.Join(a.data, "replicas") }

// claim is the service's claim here, when there is one that has not ended.
func (a *pairAgent) claim(service string) (pairClaim, bool) {
	var c pairClaim
	b, err := os.ReadFile(a.claimPath(service))
	if err != nil || json.Unmarshal(b, &c) != nil || !a.now().Before(c.Until) {
		return pairClaim{}, false
	}
	return c, true
}

// claimed is the claim of the pair update req belongs to, or why there is none.
func (a *pairAgent) claimed(req api.PairRequest) (pairClaim, error) {
	c, ok := a.claim(req.Service)
	if !ok || c.Pair != req.Pair {
		return c, fmt.Errorf("%s holds no claim of %s for %s (it was not prepared here, or its time is up)", a.self, req.Service, req.Pair)
	}
	return c, nil
}

// asked are the updates of the copy the request names. They are only compared with the copy's own plan (fitsPlan).
func asked(req api.PairRequest) ([]update.HomeItem, error) {
	var items []update.HomeItem
	if err := json.Unmarshal(req.Items, &items); err != nil {
		return nil, fmt.Errorf("the items: %w", err)
	}
	return updatesOf(items), nil
}

// fitsPlan says why the updates a request names are not the ones the copy planned itself ("" when they are): the same images of the same compose
// services, each from the same image to the same one, in the same place. The other copies were compared on these, so a copy whose own plan differs
// by now (a tag that moved, a changed manifest or compose file) must not go on.
func fitsPlan(own, updates []update.HomeItem) string {
	planned := map[string]update.HomeItem{}
	for _, it := range own {
		planned[it.Compose] = it
	}
	seen := map[string]bool{}
	for _, it := range updates {
		p, ok := planned[it.Compose]
		switch {
		case !ok || it.Service != p.Service:
			return fmt.Sprintf("%s has no %q of %q to update", own[0].Service, it.Compose, it.Service)
		case seen[it.Compose]:
			return itemLabel(p) + " is named twice"
		case p.Action != update.HomeUpdate:
			return fmt.Sprintf("%s is %s here: %s", itemLabel(p), strings.ToUpper(p.Action), p.Detail)
		case it.From != p.From || it.To != p.To:
			return fmt.Sprintf("%s would take %s here, not %q", itemLabel(p), strings.TrimSpace(p.From+" "+p.To), strings.TrimSpace(it.From+" "+it.To))
		case it.Ref != p.Ref || it.OldID != p.OldID || it.Dir != p.Dir || it.File != p.File || it.Written != p.Written || !slices.Equal(it.Paths, p.Paths):
			return itemLabel(p) + "'s image, folder, compose file or archived data is another here"
		}
		seen[it.Compose] = true
	}
	for _, p := range updatesOf(own) {
		if !seen[p.Compose] {
			return itemLabel(p) + " has an update here that was not asked for"
		}
	}
	return ""
}

// ownPlan is the copy's plan of the service, made here and now, when the updates the request names are its own.
func (a *pairAgent) ownPlan(ctx context.Context, req api.PairRequest) ([]update.HomeItem, error) {
	updates, err := asked(req)
	if err != nil {
		return nil, err
	}
	p, err := a.planner(req.Service).Plan(ctx, []string{req.Service})
	if err != nil {
		return nil, fmt.Errorf("planning %s here: %w", req.Service, err)
	}
	if len(p.Items) == 0 {
		return nil, fmt.Errorf("%s could not be planned here: %s", req.Service, orDash(strings.Join(p.Unread, "; ")))
	}
	if why := fitsPlan(p.Items, updates); why != "" {
		return nil, fmt.Errorf("%s's own plan is another: %s", a.self, why)
	}
	return leanItems(p.Items), nil
}

func updatesOf(items []update.HomeItem) []update.HomeItem {
	var out []update.HomeItem
	for _, it := range items {
		if it.Action == update.HomeUpdate {
			out = append(out, it)
		}
	}
	return out
}

func (a *pairAgent) record(ctx context.Context, db *state.DB, service, detail string) {
	_ = db.RecordFailoverEvent(context.WithoutCancel(ctx), state.FailoverEvent{Group: update.LocalGroup(service), At: a.now().UTC(), Kind: "update", Detail: detail})
}

// prepare readies the copy for the pair's update before any copy changes: the service is claimed for the pair, the host's maintenance window
// opened for the pair's whole budget (one window over every host), a receiver's replica installs held, the data archived, and every new image
// pulled and read. Nothing is stopped. A failure puts back what it set up. The copy follows its own plan: it makes it here, refuses a request that
// names other updates, and keeps it in the claim for the apply and the rollback.
func (a *pairAgent) prepare(ctx context.Context, caller string, req api.PairRequest) (pairPrepared, error) {
	var out pairPrepared
	stamp := update.PairStamp(req.Service, req.Pair)
	if a.killed() {
		return out, errors.New("the kill switch is set")
	}
	db, done, err := a.openDB()
	if err != nil {
		return out, err
	}
	defer done()
	if problems := localProblems(ctx, db, req.Service); len(problems) > 0 {
		return out, fmt.Errorf("not now: %s", strings.Join(problems, "; "))
	}
	if c, ok := a.claim(req.Service); ok { // this pair's too: its plan is not made again while it may be applied
		return out, fmt.Errorf("not now: the pair update %s (from %s) holds %s here until %s", c.Pair, c.By, req.Service, c.Until.UTC().Format(time.RFC3339))
	}
	items, err := a.ownPlan(ctx, req)
	if err != nil {
		a.record(ctx, db, req.Service, fmt.Sprintf("the pair update %s from %s was not prepared here: %v", req.Pair, caller, err))
		return out, err
	}
	now := a.now()
	budget := time.Duration(req.Budget) * time.Second
	reason := fmt.Sprintf("updating %s on %s together", req.Service, strings.Join(req.Hosts, " and "))
	c := pairClaim{Pair: req.Pair, By: caller, Hosts: req.Hosts, Until: now.Add(budget), Items: items}
	if st, _ := maintenance.Read(a.maintPath, now); !st.Active {
		if _, err := maintenance.Open(a.maintPath, now, min(max(budget, maintenance.Min), maintenance.Max), reason); err != nil {
			return out, fmt.Errorf("the maintenance window: %w", err)
		}
		c.Window = reason
	}
	c.Hold = req.Hold
	if err := a.writeClaim(req.Service, c); err != nil {
		a.undo(req.Service, c)
		return out, err
	}
	fail := func(err error) (pairPrepared, error) {
		a.undo(req.Service, c)
		a.record(ctx, db, req.Service, fmt.Sprintf("the pair update %s from %s was not prepared here: %v", req.Pair, caller, err))
		return pairPrepared{}, err
	}
	if req.Hold {
		// the receiver gets nothing from the source until every copy is done: an install now would stop and start this copy under its update
		if err := replicate.SetHold(a.replicas(), req.Service, reason+" ("+req.Pair+")", c.Until); err != nil {
			return fail(fmt.Errorf("holding the replica's installs: %w", err))
		}
		if err := replicate.WaitInstalls(ctx, a.replicas(), req.Service, 10*time.Minute); err != nil {
			return fail(fmt.Errorf("waiting for the replica's install that runs here: %w", err))
		}
	}
	files, notes, err := a.archiveBefore(ctx, req.Service, stamp, items)
	if err != nil {
		return fail(fmt.Errorf("archiving the data before the update: %w", err))
	}
	out.Archive, out.Notes = files, notes
	for _, it := range updatesOf(items) {
		prev := imageref.Repo(it.Ref) + ":hermes-prev"
		if err := a.updater.Tag(ctx, it.OldID, prev); err != nil {
			return fail(fmt.Errorf("keeping %s's image %s as %s: %w", itemLabel(it), update.Short(it.OldID), prev, err))
		}
		if err := a.updater.Pull(ctx, it.From); err != nil {
			return fail(fmt.Errorf("pulling %s: %w", it.From, err))
		}
		id, digests, err := a.inspect(ctx, it.From)
		if err != nil {
			return fail(err)
		}
		out.Images = append(out.Images, pairImage{Label: itemLabel(it), From: it.From, ID: id, Digests: digests})
	}
	a.record(ctx, db, req.Service, fmt.Sprintf("prepared for the pair update %s from %s: %d images pulled, the data from before in %s",
		req.Pair, caller, len(out.Images), strings.Join(files, ", ")))
	return out, nil
}

func (a *pairAgent) writeClaim(service string, c pairClaim) error {
	b, _ := json.Marshal(c)
	if err := os.MkdirAll(a.data, 0o700); err != nil {
		return err
	}
	tmp := a.claimPath(service) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.claimPath(service))
}

// undo ends what a claim set up: the replica's hold, the window it opened, and the claim.
func (a *pairAgent) undo(service string, c pairClaim) {
	if c.Hold {
		_ = replicate.ClearHold(a.replicas(), service)
	}
	if c.Window != "" {
		if st, _ := maintenance.Read(a.maintPath, a.now()); st.Active && st.Reason == c.Window {
			_ = maintenance.Close(a.maintPath)
		}
	}
	_ = os.Remove(a.claimPath(service))
}

// archiveBefore keeps the service's data and compose files here before any copy of the pair changes (the first step of the update by hand):
// a consistent snapshot of each SQLite database (as `hermes replicate snapshot` takes it, while the service runs), a tar of the other data
// (and of a database the snapshot could not read, through the helper container), and a copy of each compose file. The files are named as the
// copy's update names its own (update-<service>-<time>-before-...), so they are listed and pruned with it. They are the way back for a person;
// the update's own archive, taken while the copy is stopped, is the one its rollback restores.
func (a *pairAgent) archiveBefore(ctx context.Context, service, stamp string, items []update.HomeItem) (files, notes []string, err error) {
	dir := filepath.Join(a.home, ".hermes-update", update.LocalDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	prefix := filepath.Join(dir, update.PairUpdateID(service, stamp)+"-before-")
	var rest []string
	for _, d := range a.m.Services[service].Data {
		if d.Path == "" || d.Volume != "" {
			continue
		}
		p := filepath.Clean(d.Path)
		if d.Kind != manifest.KindSQLite {
			rest = append(rest, p)
			continue
		}
		dst := prefix + filepath.Base(p)
		if err := a.snapshot(ctx, filepath.Join(a.home, p), dst); err != nil {
			notes = append(notes, fmt.Sprintf("%s could not be snapshotted (%s): archived with tar", p, strings.Join(strings.Fields(err.Error()), " ")))
			rest = append(rest, p)
			continue
		}
		_ = os.Chmod(dst, 0o600)
		files = append(files, dst)
	}
	if len(rest) > 0 {
		archive := prefix + "data.tgz"
		if err := a.updater.Steps.BackupData(rest, archive).Do(ctx); err != nil {
			return files, notes, err
		}
		files = append(files, archive)
	}
	var composeFiles []string
	for _, it := range items {
		if it.File != "" && !slices.Contains(composeFiles, it.File) {
			composeFiles = append(composeFiles, it.File)
		}
	}
	if len(items) > 0 {
		for _, n := range []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"} {
			if f := filepath.Join(items[0].Dir, n); !slices.Contains(composeFiles, f) {
				if _, err := os.Stat(f); err == nil {
					composeFiles = append(composeFiles, f)
				}
			}
		}
	}
	for _, f := range composeFiles {
		b, err := os.ReadFile(f)
		if err != nil {
			return files, notes, err
		}
		dst := prefix + filepath.Base(f)
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			return files, notes, err
		}
		files = append(files, dst)
	}
	return files, notes, nil
}

// apply updates the copy as it planned when it was prepared (the claim's items): the update of any service outside the groups (update-<service>-<time>, the pair's time), with its archive,
// health judgement and rollback. Its pending file is the one `hermes update` carries on after a crash, as for any update of it.
func (a *pairAgent) apply(ctx context.Context, req api.PairRequest) (pairApplied, error) {
	updates, err := asked(req)
	if err != nil {
		return pairApplied{}, err
	}
	c, err := a.claimed(req)
	if err != nil {
		return pairApplied{}, err
	}
	// refused, not an error: nothing was stopped here, which the coordinator must know to take the other copies back
	if len(c.Items) == 0 {
		return pairApplied{Status: pairRefused, Error: "the claim here holds no plan (another version of Hermes prepared it)"}, nil
	}
	if why := fitsPlan(c.Items, updates); why != "" {
		return pairApplied{Status: pairRefused, Error: "it is not what was prepared here: " + why}, nil
	}
	items := updatesOf(c.Items)
	if len(items) == 0 {
		return pairApplied{}, errors.New("nothing to update here")
	}
	db, done, err := a.openDB()
	if err != nil {
		return pairApplied{}, err
	}
	defer done()
	id := update.PairUpdateID(req.Service, update.PairStamp(req.Service, req.Pair))
	if problems := localProblems(ctx, db, req.Service); len(problems) > 0 {
		return pairApplied{Plan: id, Status: pairRefused, Error: strings.Join(problems, "; ")}, nil
	}
	runner := &executor.Runner{DB: db, KillSwitch: a.killed}
	record := func(detail string) { a.record(ctx, db, req.Service, detail+" (pair update "+req.Pair+")") }
	var out bytes.Buffer
	// the coordinator reports the pair as one; this copy's own outcome is not reported again
	rep := &updateReport{}
	applyOne(withReport(ctx, rep), a.updater, runner, record, filepath.Join(a.data, localPendingPrefix+req.Service+".json"), pendingOf(id, items), &out, &out)
	ans := pairApplied{Plan: id, Output: out.String()}
	rec, err := db.GetPlan(ctx, id)
	switch {
	case err != nil:
		return ans, err
	case rec == nil:
		ans.Status, ans.Error = pairRefused, strings.TrimSpace(out.String())
	default:
		ans.Status, ans.Error = rec.Status, rec.Error
		if rej := rejectionOf(ctx, db, req.Service); rec.Status == state.PlanUndone && rej != nil && rej.Plan == id {
			ans.Rejected = true
		}
		if n := len(rep.Outcomes); rec.Status == state.PlanUndone && n > 0 && rep.Outcomes[n-1].Result == updFailed {
			ans.NotBack, ans.Error = true, rep.Outcomes[n-1].Detail
		}
	}
	return ans, nil
}

// rollback takes the copy back from its update of the pair, which committed, because a copy after it failed. What it takes back is the plan in the
// claim: a plan made now would find the new version, and the request's items are not looked at.
func (a *pairAgent) rollback(ctx context.Context, req api.PairRequest) (pairApplied, error) {
	c, err := a.claimed(req)
	if err != nil {
		return pairApplied{}, err
	}
	items := updatesOf(c.Items)
	if len(items) == 0 {
		return pairApplied{}, errors.New("the claim here holds no update to take back")
	}
	db, done, err := a.openDB()
	if err != nil {
		return pairApplied{}, err
	}
	defer done()
	stamp := update.PairStamp(req.Service, req.Pair)
	upd, id := update.PairUpdateID(req.Service, stamp), update.PairRollbackID(req.Service, stamp)
	if rec, err := db.GetPlan(ctx, upd); err != nil {
		return pairApplied{}, err
	} else if rec == nil || rec.Status != state.PlanDone {
		return pairApplied{}, fmt.Errorf("the update %s did not commit here: there is nothing to take back", upd)
	}
	p := pendingOf(id, items)
	p.Of = upd
	record := func(detail string) { a.record(ctx, db, req.Service, detail+" (pair update "+req.Pair+")") }
	res, err := takeBack(ctx, a.updater, &executor.Runner{DB: db, KillSwitch: a.killed}, record, filepath.Join(a.data, rollbackPendingPrefix+req.Service+".json"), p)
	if err != nil {
		return pairApplied{Plan: id, Status: pairRefused, Error: err.Error()}, nil
	}
	ans := pairApplied{Plan: id, Status: res.Status}
	if res.Err != nil {
		ans.Error = res.Err.Error()
	}
	return ans, nil
}

// release ends the pair's claim here, with the replica's hold and the window it opened. With keep it leaves them to end by themselves.
func (a *pairAgent) release(req api.PairRequest) (map[string]bool, error) {
	c, ok := a.claim(req.Service)
	if !ok || c.Pair != req.Pair {
		return map[string]bool{"released": false}, nil
	}
	if req.Keep {
		return map[string]bool{"released": false, "kept": true}, nil
	}
	a.undo(req.Service, c)
	return map[string]bool{"released": true}, nil
}

// pairRun coordinates a pair update from this host: it asks each copy (its own too) for each phase, in order.
type pairRun struct {
	m    *manifest.Manifest
	self string
	ask  func(ctx context.Context, host string, req api.PairRequest) (json.RawMessage, error)
	// budget is how long the pair's update may take (update.Updater.BudgetPair).
	budget func(update.PairPlan) time.Duration
	record func(service, detail string)
	now    func() time.Time
	// reject remembers the images of a pair's update that a copy's new version failed (rejection).
	reject func(service string, r rejection)
}

// realPairRun is the coordinator over the real hosts: this host's copy through agent, the others through the signed POST /v1/update/pair.
func realPairRun(m *manifest.Manifest, self string, agent *pairAgent, db *state.DB) *pairRun {
	return &pairRun{m: m, self: self, now: time.Now, budget: agent.updater.BudgetPair,
		ask: func(ctx context.Context, host string, req api.PairRequest) (json.RawMessage, error) {
			if host == self {
				return agent.Pair(ctx, self, req)
			}
			return askPair(ctx, m, self, host, req)
		},
		record: func(service, detail string) {
			_ = db.RecordFailoverEvent(context.Background(), state.FailoverEvent{Group: update.LocalGroup(service), At: time.Now().UTC(), Kind: "update", Detail: detail})
		},
		reject: func(service string, r rejection) { saveRejection(context.Background(), db, service, r) }}
}

// askPair is the signed POST /v1/update/pair to another copy's host; it answers when the phase is done.
func askPair(ctx context.Context, m *manifest.Manifest, self, host string, req api.PairRequest) (json.RawMessage, error) {
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		return nil, errors.New("this host has no host key to ask with")
	}
	sign := func(r *http.Request, body []byte) error { return hostSigner(k, self)(r, body, host) }
	return requestPair(ctx, peerBase(m.Hosts[host])+"/v1/update/pair", host, sign, req)
}

// requestPair posts one phase. A host that has no such endpoint (404, 405) runs a Hermes from before pair updates: it is said so.
func requestPair(ctx context.Context, url, host string, sign func(*http.Request, []byte) error, pr api.PairRequest) (json.RawMessage, error) {
	body, _ := json.Marshal(pr)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := sign(req, body); err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: time.Hour}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		return b, nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil, fmt.Errorf("%s runs a Hermes that does not take part in a pair update (deploy it first)", host)
	}
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return nil, fmt.Errorf("%s answered %s: %s", host, resp.Status, e.Error)
	}
	return nil, fmt.Errorf("%s answered %s: %s", host, resp.Status, strings.TrimSpace(string(b)))
}

// plan is the pair's plan: every copy asked for its own, in the pair's order, and judged together. A pair with no safe order is refused here,
// without asking anyone.
func (r *pairRun) plan(ctx context.Context, service string) update.PairPlan {
	order, lead, why := update.PairOrder(r.m, service)
	p := update.PairPlan{Service: service, Lead: lead, Order: order}
	if why != "" {
		p.Action, p.Detail = update.HomePaired, why
		return p
	}
	for _, h := range order {
		c := update.PairCopy{Host: h, Role: update.Role(h, lead)}
		b, err := r.ask(ctx, h, api.PairRequest{Service: service, Phase: api.PairPlan})
		if err == nil {
			err = json.Unmarshal(b, &c.Plan)
		}
		if err != nil {
			c.Err = strings.Join(strings.Fields(err.Error()), " ")
		}
		p.Copies = append(p.Copies, c)
	}
	update.JudgePair(&p)
	return p
}

// apply runs the pair's update as planned (its Action must be UPDATE) and says how it ended (updApplied, updRolledBack, updFailed, updRefused)
// and why. In order:
//
//  1. prepare every copy, receivers first: claim, window, the receivers' replica held, data archived, images pulled. Nothing is stopped; a
//     failure releases every copy prepared so far.
//  2. compare what was pulled: every copy must hold the image it planned, and the copies that share an image the same registry digest.
//  3. update each copy that changes, receivers first, the source last, each with its own archive, health check and rollback.
//  4. on a copy that does not commit: when it rolled itself back (or never started), take back every copy already updated, newest first, with
//     its data; when it is not back as it was after its rollback, the pair's update has failed all the same. When its end is not known (the host stopped answering, its rollback failed) the copies before it are left on the new version:
//     a receiver that runs a newer version than its source is safe (it migrates what the source feeds it), the reverse is not, and a person
//     must look at the copy first.
//  5. release every copy (the claims, holds and windows), except after a failure that needs a person: they then end by themselves at the
//     budget's end.
func (r *pairRun) apply(ctx context.Context, p update.PairPlan, stdout, stderr io.Writer) (string, string) {
	id := update.PairID(p.Service, r.now())
	budget := r.budget(p)
	fmt.Fprintf(stdout, "updating %s's pair (%s): %s, within %s\n", p.Service, id, strings.Join(p.Order, ", then "), budget)
	var prepared []string
	release := func(keep bool) {
		for i := len(prepared) - 1; i >= 0; i-- {
			if _, err := r.ask(ctx, prepared[i], api.PairRequest{Service: p.Service, Phase: api.PairRelease, Pair: id, Keep: keep}); err != nil {
				fmt.Fprintf(stderr, "hermes: %s: releasing %s's copy: %v (its claim, hold and window end by themselves)\n", p.Service, prepared[i], err)
			}
		}
	}
	end := func(result, detail string) (string, string) {
		r.record(p.Service, fmt.Sprintf("the pair update %s of %s (%s): %s: %s", id, p.Service, strings.Join(p.Order, ", then "), result, detail))
		return result, detail
	}
	pulled := map[string][]pairImage{}
	for _, c := range p.Copies {
		b, err := r.ask(ctx, c.Host, api.PairRequest{Service: p.Service, Phase: api.PairPrepare, Pair: id, Hosts: p.Order, Items: itemsJSON(c.Plan.Items),
			Budget: int64(budget / time.Second), Hold: c.Role == update.PairReceiver})
		var pp pairPrepared
		if err == nil {
			err = json.Unmarshal(b, &pp)
		}
		if err != nil {
			release(false)
			fmt.Fprintf(stderr, "hermes: %s: %s could not be prepared (%v): nothing was stopped on any host\n", p.Service, c.Host, err)
			return end(updRefused, fmt.Sprintf("%s could not be prepared: %v", c.Host, err))
		}
		prepared = append(prepared, c.Host)
		pulled[c.Host] = pp.Images
		fmt.Fprintf(stdout, "%s (%s): prepared: %d images pulled; kept from before: %s\n", c.Host, c.Role, len(pp.Images), orDash(strings.Join(pp.Archive, ", ")))
		for _, n := range pp.Notes {
			fmt.Fprintf(stdout, "  %s\n", n)
		}
	}
	if why := comparePulled(p, pulled); why != "" {
		release(false)
		fmt.Fprintf(stderr, "hermes: %s: %s: nothing was stopped on any host\n", p.Service, why)
		return end(updRefused, why)
	}
	fmt.Fprintf(stdout, "every copy holds the same images: %s\n", pulledText(pulled, p.Order))
	var updated []string
	for _, c := range p.Copies {
		items := p.Updates(c.Host)
		if len(items) == 0 {
			fmt.Fprintf(stdout, "%s: nothing changes (it runs the image already)\n", c.Host)
			continue
		}
		b, err := r.ask(ctx, c.Host, api.PairRequest{Service: p.Service, Phase: api.PairApply, Pair: id, Items: itemsJSON(items)})
		var ap pairApplied
		if err == nil {
			err = json.Unmarshal(b, &ap)
		}
		if err == nil && ap.Status == state.PlanDone {
			updated = append(updated, c.Host)
			fmt.Fprintf(stdout, "%s (%s): updated and healthy (plan %s)\n", c.Host, c.Role, ap.Plan)
			continue
		}
		if err == nil && ap.Rejected && r.reject != nil {
			r.reject(p.Service, rejection{From: digestsOf(pairUpdates(p)), Plan: id, Why: "on " + c.Host + ": " + ap.Error, At: r.now().UTC()})
		}
		known := err == nil && (ap.Status == state.PlanUndone || ap.Status == pairRefused)
		why := ""
		switch {
		case err != nil:
			why = fmt.Sprintf("%s did not say how its update ended (%v)", c.Host, err)
		case ap.Status == state.PlanUndone:
			why = fmt.Sprintf("%s's update was rolled back (%s)", c.Host, ap.Error)
		case ap.Status == pairRefused:
			why = fmt.Sprintf("%s refused its update (%s)", c.Host, ap.Error)
		default:
			why = fmt.Sprintf("%s's update %s failed and was not undone (%s)", c.Host, ap.Plan, ap.Error)
		}
		fmt.Fprintf(stderr, "hermes: %s: %s\n", p.Service, why)
		if ap.Output != "" {
			fmt.Fprintf(stderr, "%s\n", indent(ap.Output))
		}
		if !known {
			release(true)
			left := ""
			if len(updated) > 0 {
				left = fmt.Sprintf("; %s stays on the new version (a receiver ahead of its source is safe)", strings.Join(updated, " and "))
			}
			fmt.Fprintf(stderr, "hermes: %s: look at %s before anything else%s; the claims, the replica's hold and the windows end by themselves within %s\n",
				p.Service, c.Host, left, budget)
			return end(updFailed, why+left+": needs a person")
		}
		if len(updated) == 0 {
			release(ap.NotBack)
			if ap.NotBack {
				return end(updFailed, why+": needs a person")
			}
			if ap.Status == pairRefused {
				return end(updRefused, why)
			}
			return end(updRolledBack, why)
		}
		back := true
		for i := len(updated) - 1; i >= 0; i-- {
			h := updated[i]
			b, err := r.ask(ctx, h, api.PairRequest{Service: p.Service, Phase: api.PairRollback, Pair: id, Items: itemsJSON(p.Updates(h))})
			var rb pairApplied
			if err == nil {
				err = json.Unmarshal(b, &rb)
			}
			switch {
			case err != nil:
				back = false
				fmt.Fprintf(stderr, "hermes: %s: %s could not be taken back: %v\n", p.Service, h, err)
			case rb.Status != state.PlanDone:
				back = false
				fmt.Fprintf(stderr, "hermes: %s: taking %s back failed (plan %s, %s): %s\n", p.Service, h, rb.Plan, rb.Status, rb.Error)
			default:
				fmt.Fprintf(stdout, "%s: taken back to its version from before, on its data from before (plan %s)\n", h, rb.Plan)
			}
		}
		if !back {
			release(true)
			return end(updFailed, why+"; taking back the copies already updated failed: needs a person")
		}
		release(ap.NotBack)
		if ap.NotBack {
			return end(updFailed, why+fmt.Sprintf("; %s taken back; %s needs a person", strings.Join(updated, " and "), c.Host))
		}
		return end(updRolledBack, why+fmt.Sprintf("; %s taken back", strings.Join(updated, " and ")))
	}
	release(false)
	fmt.Fprintf(stdout, "%s: every copy is updated (%s); the replica's installs go on at their next run\n", p.Service, strings.Join(p.Order, ", then "))
	return end(updApplied, "every copy updated: "+strings.Join(p.Order, ", then "))
}

// itemsJSON is a copy's items as a request carries them (leanItems): the copy compares them with its own plan, and an earlier Hermes there acts on
// them.
func itemsJSON(items []update.HomeItem) json.RawMessage {
	b, _ := json.Marshal(leanItems(items))
	return b
}

// leanItems are the items without the report's newer versions, release notes and security advisories.
func leanItems(items []update.HomeItem) []update.HomeItem {
	lean := make([]update.HomeItem, len(items))
	for i, it := range items {
		it.Newer, it.ReleaseNotes, it.Note = nil, "", ""
		it.Advisories, it.Unchecked = nil, ""
		lean[i] = it
	}
	return lean
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n")
}

// comparePulled says why the images the copies pulled do not allow the update ("" when they do): every update of a copy must have pulled the
// registry digest it planned (Docker lists it among the image's repository digests), and every copy that pulled one repository must have
// pulled one digest of it.
func comparePulled(p update.PairPlan, pulled map[string][]pairImage) string {
	byRepo := map[string]map[string][]string{} // repository -> digest -> hosts
	for _, c := range p.Copies {
		for _, it := range p.Updates(c.Host) {
			var got *pairImage
			for i, im := range pulled[c.Host] {
				if im.Label == itemLabel(it) {
					got = &pulled[c.Host][i]
				}
			}
			want := imageref.Digest(it.From)
			if got == nil {
				return fmt.Sprintf("%s did not pull %s", c.Host, it.From)
			}
			has := false
			for _, d := range got.Digests {
				has = has || imageref.Digest(d) == want
			}
			if !has || want == "" {
				return fmt.Sprintf("%s's image for %s (%s) is not %s: it lists %s", c.Host, itemLabel(it), update.Short(got.ID), want, orDash(strings.Join(got.Digests, ", ")))
			}
			repo := imageref.Repo(it.Ref)
			if byRepo[repo] == nil {
				byRepo[repo] = map[string][]string{}
			}
			byRepo[repo][want] = append(byRepo[repo][want], c.Host)
		}
	}
	for repo, ds := range byRepo {
		if len(ds) > 1 {
			var parts []string
			for d, hosts := range ds {
				parts = append(parts, strings.Join(hosts, " and ")+" "+d)
			}
			slices.Sort(parts)
			return fmt.Sprintf("the copies pulled different images of %s (%s)", repo, strings.Join(parts, "; "))
		}
	}
	return ""
}

func pulledText(pulled map[string][]pairImage, order []string) string {
	var parts []string
	for _, h := range order {
		for _, im := range pulled[h] {
			parts = append(parts, fmt.Sprintf("%s %s %s", h, im.Label, shortDigestOf(im.From)))
		}
	}
	if len(parts) == 0 {
		return "nothing new to pull"
	}
	return strings.Join(parts, ", ")
}

func shortDigestOf(from string) string {
	d := imageref.Digest(from)
	if len(d) > len("sha256:")+12 {
		return d[:len("sha256:")+12]
	}
	return d
}

// pairedServices are the services of the plan that are pairs, in the plan's order: those with a PAIRED item, and with all, every pair this host
// runs a copy of that can be updated together, whatever its copy here says (a copy that is current here may have one behind it elsewhere).
func pairedServices(m *manifest.Manifest, self string, p update.HomePlan, all bool) []string {
	var out []string
	for _, it := range p.Items {
		if (it.Action == update.HomePaired || (all && pairService(m, self, it.Service))) && !slices.Contains(out, it.Service) {
			out = append(out, it.Service)
		}
	}
	return out
}

// withPairs puts each pair of the plan (its PAIRED items) in the plan as the pair (hermes #310): on its lead, or when the service was named
// (named), every copy is planned and the pair's own lines take the copy's place, with the pair's plan returned for printing and applying; on
// any other host, in a run of every service, the copy's lines say which host updates the pair (PAIR), so that only one host reports it. Without
// a coordinator (pairs nil) the plan is left as it is.
func (l *localUpdate) withPairs(ctx context.Context, plan update.HomePlan, named bool) (update.HomePlan, []update.PairPlan) {
	if l.pairs == nil {
		return plan, nil
	}
	var pps []update.PairPlan
	for _, svc := range pairedServices(l.m, l.self, plan, true) {
		_, lead, why := update.PairOrder(l.m, svc)
		if !named && lead != l.self {
			for i := range plan.Items {
				if it := &plan.Items[i]; it.Service == svc && it.Action == update.HomePaired {
					it.Action = update.HomePair
					if why != "" {
						it.Detail = fmt.Sprintf("a copy of a pair %s reports: %s", lead, why)
					} else {
						it.Detail = fmt.Sprintf("its copies are updated together from %s, the replica's source (`hermes update %s` there, or here)", lead, svc)
					}
				}
			}
			continue
		}
		pp := l.pairs.plan(ctx, svc)
		if pp.Action == update.HomeUpdate && !named {
			if why, held := rejectionOf(ctx, l.db, svc).holds(pairUpdates(pp)); held {
				pp.Hold(update.HomeRejected, why)
			}
		}
		if len(pp.Items) == 0 {
			// refused without asking the copies: the lines are this copy's, with the pair's reason
			for _, it := range plan.Items {
				if it.Service == svc {
					it.Action, it.Detail, it.Pair = pp.Action, pp.Detail, l.m.Services[svc].Live
					pp.Items = append(pp.Items, it)
				}
			}
		}
		var items []update.HomeItem
		placed := false
		for _, it := range plan.Items {
			if it.Service != svc {
				items = append(items, it)
				continue
			}
			if !placed {
				items = append(items, pp.Items...)
				placed = true
			}
		}
		plan.Items = items
		pps = append(pps, pp)
	}
	return plan, pps
}

// localItems are the plan's items that are this host's own, not a pair's lines.
func localItems(items []update.HomeItem) []update.HomeItem {
	var out []update.HomeItem
	for _, it := range items {
		if len(it.Pair) == 0 {
			out = append(out, it)
		}
	}
	return out
}

// printPairPlan prints a pair's copies, in order, each with its own plan of the service.
func printPairPlan(w io.Writer, p update.PairPlan) {
	fmt.Fprintf(w, "\npair %s: ", p.Service)
	if len(p.Order) > 0 {
		fmt.Fprintf(w, "%s (lead %s): %s %s\n", strings.Join(p.Order, ", then "), p.Lead, strings.ToUpper(p.Action), p.Detail)
	} else {
		fmt.Fprintf(w, "%s %s\n", strings.ToUpper(p.Action), p.Detail)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  #\tHOST\tROLE\tSERVICE\tIMAGE\tVERSION\tACTION\tDETAIL")
	for i, c := range p.Copies {
		if c.Err != "" {
			fmt.Fprintf(tw, "  %d\t%s\t%s\t-\t-\t-\tUNKNOWN\tnot asked: %s\n", i+1, c.Host, c.Role, c.Err)
			continue
		}
		for _, it := range c.Plan.Items {
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", i+1, c.Host, c.Role, itemLabel(it), shortRef(it.Ref), versionShown(it), strings.ToUpper(it.Action), it.Detail)
		}
		for _, u := range c.Plan.Unread {
			fmt.Fprintf(tw, "  %d\t%s\t%s\t-\t-\t-\tUNKNOWN\tnot read: %s\n", i+1, c.Host, c.Role, u)
		}
	}
	tw.Flush()
}
