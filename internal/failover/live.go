// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Takeover is the record that Hermes decides a group (docs/rollout/failover.md, M4e): a file in Hermes's data directory, written by `hermes failover takeover`
// on the group's decider (once from the group's bash watcher, retired since). While it is there the live runner judges the group and the shadow
// does not; while it is not, the live runner does nothing at all.
type Takeover struct {
	Since time.Time `json:"since"`
	By    string    `json:"by"`
}

// TakeoverPath is the takeover file of a group.
func TakeoverPath(dataDir, group string) string {
	return filepath.Join(dataDir, "takeover-"+group+".json")
}

// ReadTakeover reads a group's takeover file; the bool is whether the group is taken over.
func ReadTakeover(path string) (Takeover, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Takeover{}, false, nil
	}
	if err != nil {
		return Takeover{}, false, err
	}
	var t Takeover
	if err := json.Unmarshal(b, &t); err != nil {
		return Takeover{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return t, true, nil
}

// WriteTakeover writes a group's takeover file (atomically: a restart never reads half of it).
func WriteTakeover(path string, t Takeover) error {
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadyPath is the file a live runner touches each run.
func ReadyPath(dataDir, group string) string { return filepath.Join(dataDir, "live-"+group+".ready") }

// Quiesced is the record that a drill stopped the home's services (docs/rollout/failover.md, M4e), by the request named Ref, or that a promotion under which the
// home's fence may have stopped them was undone. While it is there and no drill is on and the group is not promoted, the live runner has the home
// start them again: a drill that ends without a failback, or a promotion that is undone, leaves nothing stopped.
type Quiesced struct {
	Since time.Time `json:"since"`
	Ref   string    `json:"ref"`
	// NotBefore is when the home may be asked at the earliest: until it has heard that the marker is gone its fence would stop them again.
	NotBefore time.Time `json:"not_before,omitzero"`
	// Tries counts the requests that failed: each next one has a name of its own, since the home answers a name it knows with how that one ended.
	Tries int       `json:"tries,omitempty"`
	Told  time.Time `json:"told,omitzero"` // when a person was last told that they do not start
}

// HomeStartAfter is how long after an undone promotion the home is asked to start its services: by then its fence has heard that the marker is gone,
// or takes what it last heard for too old to act on (fence.DefaultParams.FreshFor, and one look more).
const HomeStartAfter = 150 * time.Second

// QuiescedPath is the quiesced file of a group.
func QuiescedPath(dataDir, group string) string {
	return filepath.Join(dataDir, "quiesced-"+group+".json")
}

// ReadQuiesced reads it; the bool is whether the home is quiesced.
func ReadQuiesced(path string) (Quiesced, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Quiesced{}, false, nil
	}
	if err != nil {
		return Quiesced{}, false, err
	}
	var q Quiesced
	if err := json.Unmarshal(b, &q); err != nil {
		return Quiesced{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return q, true, nil
}

// WriteQuiesced writes it (atomically).
func WriteQuiesced(path string, q Quiesced) error {
	b, err := json.Marshal(q)
	if err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// StartHomeLater writes at path that the home is to start its services once a promotion undone at now is forgotten (HomeStartAfter). A record a drill
// left keeps its request.
func StartHomeLater(path string, now time.Time) error {
	q, on, err := ReadQuiesced(path)
	if err != nil {
		return err
	}
	if !on {
		q = Quiesced{Since: now, Ref: "undo-" + now.Format("20060102T150405")}
	}
	q.NotBefore = now.Add(HomeStartAfter)
	return WriteQuiesced(path, q)
}

// LiveStateKey is where the live decider keeps its policy state: the shadow's is under the group's name, and its state is "as if it had acted",
// so the live decider starts from nothing instead.
func LiveStateKey(group string) string { return group + "@live" }

// Live is the decider of a group that has been taken over: the policy on the real checks, with real effects and no markings
// (docs/rollout/failover.md, M4e). It differs from a Drill only in where its checks come from, and that its requests and notices are the real ones.
type Live struct {
	Group   string
	Config  Config
	Observe func(context.Context) Obs
	File    string // TakeoverPath
	DB      *state.DB
	Do      Actions
	// Marker says whether the group's promoted marker is set (this host is the group's first backup); nil when it cannot read it.
	Marker func() bool
	// Lock takes the run lock (one run at a time: a run still going when the next is due holds it); ErrLockBusy when it is held, and the run is
	// then skipped. nil: no lock.
	Lock func() (release func(), err error)
	// ReadyFile is touched by every run, taken over or not: `hermes failover takeover` reads it as the proof that this runner is there to take over
	// (a host without its key, notifications or lending window has none, and a takeover would leave the group with no decider).
	ReadyFile string
	// DrillFile is the group's drill mode file (DrillPath): while drill mode is on the checks are the made-up ones, the timings a drill's and the
	// requests and notices marked as drills, but the state, the plans and the group's real markers are the live ones, so a drill that ends
	// half-way leaves a promoted group for the live decider to fail back. "" for none.
	DrillFile string
	// QuiescedFile is QuiescedPath; with Do.Unquiesce the runner starts the home's services again (see Quiesced). "" for none.
	QuiescedFile string
	// NoPool is a group without a pool: drill mode's made-up checks are then the witnesses' view (DrillObs).
	NoPool bool
	// Tier says whether this decider must leave the group alone this run, and why (failover.Tier on what it sees now, docs/rollout/second-backup.md): a decider
	// before it can act (ahead), or another backup holds the group. drill is whether drill mode is on. nil: never held.
	Tier func(ctx context.Context, st State, drill bool) (held, ahead bool, why string)
	// Shared says that the group has other deciders: a run after a pause then starts afresh (Resume).
	Shared bool
	// AskOnly is Obs.AskOnly for this run (docs/rollout/second-backup.md, D2: why a person must allow a promotion here, "" for none); not read in a drill. nil: none.
	AskOnly func(ctx context.Context, st State) string
	Now     func() time.Time
	Logf    func(string, ...any)
	// Health, when set, is called after each run with its error (nil when healthy again).
	Health func(error)
	// Grace is how long Run lets a run in progress go on once its context has ended (Hermes stops), so that a plan can finish; one that does not is
	// left as a crash leaves it. 0: not at all.
	Grace time.Duration

	stop       context.Context // Run's own context: once it has ended nothing is judged or begun
	lastObs    string
	lastLeft   Left
	lastTier   string // why the last run was held by Tier ("" when it was not)
	lastMarker *bool
	wasLive    bool
	lastDrill  string
	// the repair of a degraded promotion (docs/rollout/failover.md): when it may next try, how many times it has failed since, and when a person was last told
	repairNext, lastNagged time.Time
	repairTries            int
	degradedAt             time.Time
}

func (l *Live) now() time.Time {
	if l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

func (l *Live) stopping() bool { return l.stop != nil && l.stop.Err() != nil }

func (l *Live) record(ctx context.Context, kind, detail string) {
	ctx = context.WithoutCancel(ctx) // what happened is recorded, also while Hermes stops
	if err := l.DB.RecordFailoverEvent(ctx, state.FailoverEvent{Group: l.Group, At: l.now(), Kind: kind, Detail: detail}); err != nil && l.Logf != nil {
		l.Logf("live: group %s: recording %s: %v", l.Group, kind, err)
	}
	if kind != "log" && l.Logf != nil {
		l.Logf("live: group %s: %s %s", l.Group, kind, detail)
	}
}

// RunOnce is one run: the takeover read, the checks, the policy, the state saved. A group that is not taken over is not judged.
func (l *Live) RunOnce(ctx context.Context) error {
	if l.Lock != nil {
		release, err := l.Lock()
		if errors.Is(err, ErrLockBusy) {
			return nil
		}
		if err != nil {
			return err
		}
		defer release()
	}
	if l.ReadyFile != "" {
		_ = os.WriteFile(l.ReadyFile, []byte(l.now().Format(time.RFC3339)), 0o600)
	}
	tk, on, err := ReadTakeover(l.File)
	if err != nil {
		return err
	}
	if !on {
		l.wasLive, l.lastObs, l.lastMarker = false, "", nil
		return nil
	}
	if !l.wasLive {
		l.wasLive = true
		l.record(ctx, "live", fmt.Sprintf("Hermes decides group %s (taken over by %s since %s UTC)", l.Group, tk.By, tk.Since.UTC().Format("2006-01-02 15:04")))
	}
	var st State
	raw, updated, err := l.DB.LoadShadow(ctx, LiveStateKey(l.Group))
	if err != nil {
		return err
	}
	// a state older than this takeover is from an earlier one (a handback in between): the group starts from nothing, with its home at home
	if raw != nil && !updated.Before(tk.Since) {
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("live state of group %s: %w", l.Group, err)
		}
	}
	if l.Shared {
		var dropped *Request
		if st, dropped = Resume(st, updated, l.now()); dropped != nil {
			l.record(ctx, "tier", fmt.Sprintf("this decider last ran at %s UTC: its request %s no longer stands, and it watches the home afresh", updated.UTC().Format("15:04"), dropped.ID))
			l.Do.Status(dropped.ID, StatusCancelled)
		}
	}
	cfg, drilling := l.Config, false
	var o Obs
	mode, on, err := l.drillMode(ctx)
	if err != nil {
		return err
	}
	if on {
		drilling = true
		// as drill.env: a drill does not wait the real three minutes, nor an hour to be asked again after a failback that failed (found in group A's
		// first drill, 2026-10-22: the failback failed and the next ask was an hour away)
		cfg.Request, cfg.Failback, cfg.Remind = time.Minute, time.Minute, 2*time.Minute
		o = DrillObs(mode.Home == DrillDown, l.NoPool)
		if mode.Home != l.lastDrill {
			l.lastDrill = mode.Home
			l.record(ctx, "drill", fmt.Sprintf("drill mode: the checks see the home as %s (until %s UTC)", mode.Home, mode.Until.UTC().Format("15:04")))
		}
	} else {
		l.lastDrill = ""
		look := ctx
		if l.stop != nil {
			look = l.stop
		}
		o = l.Observe(look)
	}
	if l.stopping() {
		return nil // the checks were cut short: they say nothing about the home
	}
	if txt := o.String(); txt != l.lastObs {
		l.lastObs = txt
		l.record(ctx, "checks", txt)
	}
	if l.Marker != nil {
		if m := l.Marker(); l.lastMarker == nil || *l.lastMarker != m {
			l.lastMarker = &m
			l.record(ctx, "marker", map[bool]string{true: "the group's promoted marker is set", false: "the group's promoted marker is not set"}[m])
		}
	}
	fx := &liveEffects{l: l, ctx: ctx, drill: drilling}
	elsewhere := false // another backup has the group, or may have it
	if l.Tier != nil {
		held, ahead, why := l.Tier(ctx, st, drilling)
		elsewhere = held && !ahead
		o.Behind = ahead && !o.Held
		switch {
		case held && why != l.lastTier:
			l.record(ctx, "tier", "held: "+why)
		case !held && l.lastTier != "":
			l.record(ctx, "tier", "this host decides the group again")
		}
		if held {
			o.Held = true
			if st.Promoted {
				// held while its state says it holds the group: it does not (its promotion was superseded, docs/rollout/second-backup.md D3). Its state is
				// dropped, so that once a person has reconciled and removed the marker it watches the group afresh, and never fails back the
				// copy it no longer holds.
				l.record(ctx, "tier", "this host's state said it held the group; it does not: forgotten ("+why+")")
				st = State{}
			}
			if r := st.Promote; r != nil {
				// the policy, held, drops the request without a word: the owner's buttons are told it no longer stands
				fx.Status(r.ID, StatusCancelled)
				fx.Notify(Note{Title: l.Config.Backup + " stands down", Priority: "default", Tags: []string{"pause_button"},
					Body: fmt.Sprintf("%s; the failover request %s is cancelled, and %s promotes nothing.", why, r.ID, l.Config.Backup)})
			}
			l.lastTier = why
		} else {
			l.lastTier = ""
		}
	}
	if l.AskOnly != nil && !drilling && !o.Held {
		o.AskOnly = l.AskOnly(ctx, st)
	}
	if l.Do.Left != nil && (!o.Held || o.Behind) {
		if o.Left, o.LeftWhy = l.Do.Left(ctx, st.Promoted); o.Left != l.lastLeft {
			l.lastLeft = o.Left
			if what := map[Left]string{LeftShort: "stopped short of its end and can be undone", LeftBegun: "is to be finished", LeftDone: "is done",
				LeftUnclear: "is unclear: " + o.LeftWhy}[o.Left]; what != "" {
				l.record(ctx, "plan", "a plan this decider did not see the end of "+what)
			}
		}
	}
	next := Step(cfg, st, o, l.now(), fx)
	if marked := l.Marker != nil && l.Marker(); !drilling && !l.stopping() && !elsewhere && !marked && (o.Left == LeftNothing || o.Left == LeftDone) {
		l.reconcileQuiesced(ctx, next)
	}
	if !l.stopping() && o.Left == LeftNothing { // never beside a failback that has not ended
		l.repairDegraded(ctx, next)
	}
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return l.DB.SaveShadow(context.WithoutCancel(ctx), LiveStateKey(l.Group), b, l.now())
}

// RepairEvery is how soon the first repair of a degraded promotion is tried, and the pause it doubles from.
const RepairEvery = time.Minute

// repairMax is the longest pause between repairs, and how often a person is reminded that services are still down.
const repairMax, nagEvery = 15 * time.Minute, 30 * time.Minute

// repairDegraded runs again the services a degraded promotion could not start, while the group is promoted and no failback is under way: only the
// failed ones, with back-off (a minute, doubling to 15), and a person is reminded every half hour while any is down. A failback does not wait for
// it: the services that did not start are not running on the backup, and the failback stops what it finds.
func (l *Live) repairDegraded(ctx context.Context, st State) {
	if l.Do.Repair == nil || !st.Promoted || st.Failback != nil || l.now().Before(l.repairNext) {
		return
	}
	r, err := l.Do.Repair(ctx)
	switch {
	case err != nil:
		l.record(ctx, "repair", "repairing the services a degraded promotion did not start failed: "+err.Error())
	case len(r.Started) > 0 || len(r.Failed) > 0:
		if len(r.Started) > 0 {
			l.record(ctx, "repair", "started: "+serviceNames(r.Started))
			l.Do.Notify(Note{Title: l.Config.Backup + ": " + serviceNames(r.Started) + " started", Priority: "default", Tags: []string{"white_check_mark"},
				Body: "The services the promotion could not start are being brought up."})
		}
		if len(r.Failed) == 0 {
			l.record(ctx, "repair", "everything the promotion could not start is started")
			l.repairTries, l.repairNext = 0, time.Time{}
			return
		}
		l.record(ctx, "repair", "still not started: "+serviceNames(r.Failed))
		if l.now().Sub(l.lastNagged) >= nagEvery {
			l.lastNagged = l.now()
			l.Do.Notify(degradedNote(l.Config.Backup, l.Config.What, r.Failed))
		}
	default: // nothing to repair
		l.repairTries, l.repairNext = 0, l.now().Add(RepairEvery)
		return
	}
	l.repairTries++
	pause := RepairEvery << min(l.repairTries, 5)
	if pause > repairMax {
		pause = repairMax
	}
	l.repairNext = l.now().Add(pause)
}

// drillMode reads the group's drill mode; one that has expired is removed.
func (l *Live) drillMode(ctx context.Context) (DrillMode, bool, error) {
	if l.DrillFile == "" {
		return DrillMode{}, false, nil
	}
	mode, on, err := ReadDrill(l.DrillFile)
	if err != nil {
		return DrillMode{}, false, err
	}
	if on && !l.now().Before(mode.Until) {
		_ = os.Remove(l.DrillFile)
		l.record(ctx, "drill", "drill mode expired: the real checks judge the group again")
		on = false
	}
	return mode, on, nil
}

// reconcileQuiesced has the home start its services again when a drill stopped them and nothing is going to bring them back: the group is not
// promoted and no promotion is asked for. (A promoted group is brought home by its failback, whose receive starts them.)
func (l *Live) reconcileQuiesced(ctx context.Context, st State) {
	if l.QuiescedFile == "" || l.Do.Unquiesce == nil || st.Promoted || st.Promote != nil {
		return
	}
	q, on, err := ReadQuiesced(l.QuiescedFile)
	if err != nil {
		l.record(ctx, "drill", "the quiesced file cannot be read: "+err.Error())
		return
	}
	if !on || l.now().Before(q.NotBefore) {
		return
	}
	ref := q.Ref
	if q.Tries > 0 {
		ref = fmt.Sprintf("%s-%d", q.Ref, q.Tries+1)
	}
	if err := l.Do.Unquiesce(ctx, ref); err != nil {
		l.record(ctx, "drill", "starting the home's services again failed (it is tried again next run): "+err.Error())
		if q.Tries++; q.Tries >= 3 && l.now().Sub(q.Told) >= BlockedEvery {
			q.Told = l.now()
			l.Do.Notify(Note{Title: l.Config.Home + " does not start " + l.Config.What, Priority: "high", Tags: []string{"warning"},
				Body: fmt.Sprintf("%s is at home, but %s's services were stopped and do not start again: %v. Hermes asks again every minute.", l.Config.What, l.Config.Home, err)})
		}
		if err := WriteQuiesced(l.QuiescedFile, q); err != nil {
			l.record(ctx, "drill", "the quiesced file cannot be written: "+err.Error())
		}
		return
	}
	_ = os.Remove(l.QuiescedFile)
	l.record(ctx, "drill", "the home's services are started again")
}

// LiveEvery is how often the live decider runs: once a minute, as the bash watchers did and the shadow does (the policy counts runs for the blind
// check).
const LiveEvery = time.Minute

// runSafely is RunOnce with a panic turned into an error: a bug in what the decider does (a plan's step) must not take the daemon down with it, and
// restart it every few seconds into the same bug. The plan that was running is resumed at the next run, as after any failed run.
func (l *Live) runSafely(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("a panic in the live decider (it is tried again next run): %v\n%s", r, debug.Stack())
		}
	}()
	return l.RunOnce(ctx)
}

// Run runs every LiveEvery until ctx ends; a plan in progress then has Grace to finish.
func (l *Live) Run(ctx context.Context) {
	l.stop = ctx
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(l.Grace, cancel) })()
	failing := ""
	for {
		err := l.runSafely(run)
		if l.Health != nil {
			l.Health(err)
		}
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			if l.Logf != nil {
				l.Logf("live: group %s: %v", l.Group, err)
			}
		case err == nil:
			failing = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(LiveEvery):
		}
	}
}

// liveEffects are a live decider's effects: real.
type liveEffects struct {
	l     *Live
	ctx   context.Context
	drill bool // drill mode is on: what is sent says so, and its requests are named like a drill's
}

func (e *liveEffects) NewID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	if e.drill {
		return "drill-" + hex.EncodeToString(b)
	}
	return hex.EncodeToString(b)
}

func (e *liveEffects) Ask(a Ask) error {
	if e.drill {
		a.Title = drillTitle(a.Title)
	}
	err := e.l.Do.Ask(a)
	detail := fmt.Sprintf("asked: %s (request %s, %d min)", a.Kind, a.ID, a.Mins)
	if err != nil {
		detail += ", not delivered: " + err.Error()
	}
	e.l.record(e.ctx, "ask", detail)
	return err
}

func (e *liveEffects) Answers(id string) []Answer { return e.l.Do.Answers(id) }

// Promote promotes the group. One that fails and is undone leaves what an undone promotion does (Abandon): a home that came back while its marker stood
// may have stopped its copies.
func (e *liveEffects) Promote() error {
	err := e.act(KindPromote, e.l.Do.Promote)
	if l := e.l; err != nil && !errors.Is(err, ErrStopped) && l.QuiescedFile != "" && l.Do.Unquiesce != nil {
		if werr := StartHomeLater(l.QuiescedFile, l.now()); werr != nil {
			return errors.Join(err, werr)
		}
	}
	return err
}

func (e *liveEffects) Failback() error { return e.act(KindFailback, e.l.Do.Failback) }

// Abandon undoes a promotion. While its marker stood the home's fence may have stopped the home's copies, and a fence starts nothing: the home is
// asked to start them once it knows the marker is gone. That is written down first, so that a crash after the undo does not forget it.
func (e *liveEffects) Abandon(kind Kind) error {
	if l := e.l; kind == KindPromote && l.QuiescedFile != "" && l.Do.Unquiesce != nil && !l.stopping() {
		if err := StartHomeLater(l.QuiescedFile, l.now()); err != nil {
			return err
		}
	}
	return e.act("undo", func(ctx context.Context) error { return e.l.Do.Abandon(ctx, kind) })
}

func (e *liveEffects) act(kind Kind, do func(context.Context) error) error {
	if e.l.stopping() {
		return ErrStopped
	}
	e.l.record(e.ctx, string(kind), "running the "+string(kind)+" plan")
	if err := do(e.ctx); err != nil {
		var dp *DegradedPromotion
		if errors.As(err, &dp) {
			// Done, and promoted: failback, the fence and the idle checks must see a promoted group. What did not start is told to a person, and the
			// repair loop (RunOnce) tries it again.
			e.l.record(e.ctx, string(kind), "the "+string(kind)+" plan is done, degraded: not started: "+serviceNames(dp.Failed))
			e.l.Do.Notify(degradedNote(e.l.Config.Backup, e.l.Config.What, dp.Failed))
			e.l.degradedAt, e.l.repairTries = e.l.now(), 0
			e.l.repairNext, e.l.lastNagged = e.l.now().Add(RepairEvery), e.l.now()
			e.l.record(e.ctx, "notify", "degraded: "+serviceNames(dp.Failed))
			return nil
		}
		if errors.Is(err, ErrStopped) {
			e.l.record(e.ctx, string(kind), "the "+string(kind)+" plan was cut short: "+err.Error())
			return err
		}
		e.l.record(e.ctx, string(kind), "the "+string(kind)+" plan failed: "+err.Error())
		return err
	}
	e.l.record(e.ctx, string(kind), "the "+string(kind)+" plan is done")
	return nil
}

func (e *liveEffects) Notify(n Note) {
	if e.drill {
		n.Title = drillTitle(n.Title)
	}
	e.l.Do.Notify(n)
	e.l.record(e.ctx, "notify", n.Title)
}

func (e *liveEffects) Status(id, st string) {
	e.l.Do.Status(id, st)
	e.l.record(e.ctx, "status", id+" "+st)
}

func (e *liveEffects) Log(msg string) { e.l.record(e.ctx, "log", msg) }

// RemoveTakeover removes a group's takeover file (Handover.Undo: Hermes then decides nothing for it here); a group that is not taken over is already
// as it should be.
func RemoveTakeover(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
