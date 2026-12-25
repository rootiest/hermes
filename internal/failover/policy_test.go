// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

// What test-failover-rev.sh does not cover: the watchers' own rules (the blind decider, a disabled pool), answers that do not count, the state the
// executor is told about, and the one place Hermes departs from core.sh on purpose.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestABlindDeciderSaysSoOnceAnHour(t *testing.T) {
	w := newWorld(t)
	blind := func() int { return strings.Count(strings.Join(w.notes, "|"), "Backup watcher is blind") }
	for i := 0; i < 9; i++ {
		w.check(Up, Up, PoolUnknown)
		w.min(1)
	}
	expect(t, "not before 10 runs", blind(), 0)
	w.check(Up, Up, PoolUnknown)
	expect(t, "at 10 runs", blind(), 1)
	for i := 0; i < 59; i++ {
		w.min(1)
		w.check(Up, Up, PoolUnknown)
	}
	expect(t, "not again within the hour", blind(), 1)
	w.min(1)
	w.check(Up, Up, PoolUnknown)
	expect(t, "again after an hour", blind(), 2)
	w.check(Up, Up, PoolHealthy)
	expect(t, "a pool that can be read resets the count", w.s.CFFails, 0)
}

func TestADisabledPoolMeansAHumanIsInCharge(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.check(Down, Down, PoolDisabled)
	expect(t, "the request is dropped", w.promoteCleared(), true)
	for i := 0; i < 40; i++ {
		w.min(1)
		w.check(Down, Down, PoolDisabled)
	}
	expect(t, "nothing is asked or done", w.sent(), 1)
	expect(t, "nothing promoted", w.promotes, 0)
}

// As core.sh: a Cloudflare check that cannot be made is not "down", so it ends an outage in progress and cancels its request.
// hermes #94: an outage under way is not ended by an unreadable pool while the other two checks still fail; an unreadable pool never starts one,
// and a check that answers still ends it.
func TestAnUnreadablePoolDoesNotEndAnOutage(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	id := w.s.Promote.ID
	w.min(1)
	w.check(Down, Down, PoolUnknown)
	expect(t, "not cancelled", w.said(StatusCancelled), false)
	expect(t, "the request stands", w.s.Promote != nil && w.s.Promote.ID == id, true)
	w.check(Up, Down, PoolUnknown)
	expect(t, "an answering check still ends it", w.said(StatusCancelled), true)

	w = newWorld(t)
	w.check(Down, Down, PoolUnknown)
	expect(t, "an unreadable pool starts no outage", w.s.DownSince.IsZero(), true)
}

func TestAnswersThatDoNotCount(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	id := w.s.Promote.ID
	only := func(as ...Answer) { w.ntfy.reply = ""; w.extra = as }
	only(Answer{ID: "other", Verb: Allow, At: w.now}, Answer{ID: id, Verb: Allow, At: w.now.Add(-2 * time.Second)}, Answer{ID: id, Verb: "maybe", At: w.now})
	w.min(1)
	w.down()
	expect(t, "another request's, an earlier one's and a strange verb do not promote", w.promotes, 0)
	only(Answer{ID: id, Verb: Allow, At: w.now.Add(-time.Second - 60*time.Second)})
	w.min(1)
	w.down()
	expect(t, "an answer from a second before the request counts (core.sh's since=at-1)", w.promotes, 1)

	w = newWorld(t)
	w.down()
	w.min(3)
	w.down()
	id = w.s.Promote.ID
	only(Answer{ID: id, Verb: Allow, At: w.now}, Answer{ID: id, Verb: Reject, At: w.now})
	w.min(1)
	w.down()
	expect(t, "a tie goes to reject", w.promotes, 0)
	expect(t, "and holds", w.s.Promote.Rejected, true)
}

func TestTheExecutorIsToldTheOutcome(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply = Allow
	w.min(1)
	w.s = Step(w.cfg(), w.s, Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}, w.now, w)
	expect(t, "promoted", w.s.Promoted, true)
	expect(t, "promote state cleared", w.promoteCleared(), true)
	w.ntfy.reply = ""
	w.s = Step(w.cfg(), w.s, Obs{HTTP: Up, Tailscale: Up, Pool: PoolUnknown}, w.now, w)
	expect(t, "promoted, Cloudflare is not read", w.s.CFFails, 0)
	w.min(5)
	w.s = Step(w.cfg(), w.s, Obs{HTTP: Up, Tailscale: Up}, w.now, w)
	w.ntfy.reply = Allow
	w.min(1)
	w.s = Step(w.cfg(), w.s, Obs{HTTP: Up, Tailscale: Up}, w.now, w)
	expect(t, "failed back", w.s.Promoted, false)
	expect(t, "failback state cleared", w.failbackCleared(), true)
	expect(t, "said so", w.said(StatusFailbackDone), true)
}

// As core.sh: a promotion that fails leaves the request standing, so the next run tries again.
// hermes #94: a failed promotion is tried again after a backoff, and the "failover blocked" notice is said once, again when the error changes.
func TestAFailedPromotionIsTriedAgainAfterABackoffAndSaidOnce(t *testing.T) {
	w := newWorld(t)
	w.promoteErr = errors.New("pin failed")
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply = Allow
	w.min(1)
	w.down() // the first try fails: next in 1 min
	expect(t, "tried", w.promotes, 1)
	blocked := func() int { return strings.Count(strings.Join(w.notes, "|"), " failover blocked") }
	expect(t, "said once", blocked(), 1)
	for i := 0; i < 6; i++ { // 1 min later (2nd), then 2 later (3rd), 4 later would be the 4th
		w.min(1)
		w.down()
	}
	expect(t, "tried at +1 and +3 only (1, 2 min of backoff)", w.promotes, 3)
	expect(t, "the same error is not said again", blocked(), 1)
	w.promoteErr = errors.New("the home's receive did not answer")
	for i := 0; i < 2; i++ {
		w.min(1)
		w.down()
	}
	expect(t, "a new error is said", blocked(), 2)
	w.promoteErr = nil
	for i := 0; i < 16; i++ {
		w.min(1)
		w.down()
	}
	expect(t, "it goes through at the next try (after 8 min of backoff)", w.said(StatusPromoted), true)
	expect(t, "tried five times in all, not every minute", w.promotes >= 5 && w.promotes < 9, true)
}

func TestPromoteBackoff(t *testing.T) {
	for fails, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 4: 8 * time.Minute, 5: 15 * time.Minute, 9: 15 * time.Minute} {
		if got := promoteBackoff(fails); got != want {
			t.Errorf("%d: %s, want %s", fails, got, want)
		}
	}
}

// Where Hermes departs from core.sh: there, after a failback that failed, the Allow that started it is still the newest answer to the same id, so the
// next run tries again (every minute), against the script's own comment. Here that answer is ignored, and it waits for the next reminder.
func TestAFailedFailbackIgnoresTheAnswerThatStartedIt(t *testing.T) {
	w := newWorld(t)
	w.fbErr = errors.New("rsync failed")
	w.homeUp()
	w.min(5)
	w.homeUp()
	w.min(1)
	w.ntfy.reply, w.ntfy.ts = Allow, w.now // tapped once, and the answer stays on the topic
	w.homeUp()
	expect(t, "attempted", w.failbacks, 1)
	for i := 0; i < 59; i++ {
		w.min(1)
		w.homeUp()
	}
	expect(t, "not again before the reminder", w.failbacks, 1)
	w.ntfy.reply = ""
	w.min(1)
	w.homeUp()
	expect(t, "the reminder goes out", w.lastHeld, true)
	w.fbErr = nil
	w.ntfy.reply, w.ntfy.ts = Allow, time.Time{}
	w.min(1)
	w.homeUp()
	expect(t, "an Allow to the reminder fails back", w.failbacks, 2)
	expect(t, "done", w.s.Promoted, false)
}

func TestTimingsAndText(t *testing.T) {
	w := newWorld(t)
	var asked []Ask
	rec := &recorder{world: w, asks: &asked}
	c := Config{Group: "B", Home: "Heracles", Backup: "Atlas", What: "the support desk", Request: time.Minute, Approve: 2 * time.Minute}
	s := State{}
	for i := 0; i < 4; i++ {
		s = Step(c, s, Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}, w.now, rec)
		w.min(1)
	}
	expect(t, "asked after 1 min (custom timings, as drill.env sets them)", len(asked) > 0, true)
	expect(t, "promoted after 2 more", w.promotes, 1)
	a := asked[0]
	expect(t, "title", a.Title, "Heracles is down: allow failover?")
	expect(t, "body", a.Body, "Heracles has been unreachable for 1 min (all 3 checks agree). Atlas will pin DNS and take over the support desk "+
		"automatically in 2 min unless you answer. Request id1.")
	if d := (Config{}).withDefaults(); d.Request != 3*time.Minute || d.Approve != 30*time.Minute || d.Remind != time.Hour || d.Failback != 5*time.Minute || d.Resend != 5*time.Minute {
		t.Errorf("defaults: %+v", d)
	}
	fb := (&machine{c: c.withDefaults()}).request(KindFailback, "x", 5, false)
	expect(t, "failback title", fb.Title, "Heracles is back: move the support desk home?")
	held := (&machine{c: c.withDefaults()}).request(KindPromote, "y", 70, true)
	expect(t, "held body", held.Body, "Still waiting on this decision after 70 min; held at your request. It will not act on its own. Allow it now? Request y.")
}

type recorder struct {
	*world
	asks *[]Ask
}

func (r *recorder) Ask(a Ask) error { *r.asks = append(*r.asks, a); return nil }

func TestChannelsWithNone(t *testing.T) {
	if err := (Channels{}).Ask(Ask{}); err == nil {
		t.Error("no channel cannot deliver")
	}
}

func TestMoreThanTheGoldenTests(t *testing.T) {
	// a disabled pool is not a recovery: nothing is said about it
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.check(Down, Down, PoolDisabled)
	expect(t, "disabled: no cancelled status", w.said(StatusCancelled), false)
	expect(t, "disabled: no recovered note", w.noted("recovered"), false)

	// promoted, the home is up only when both checks say so
	w = newWorld(t)
	for _, o := range []Obs{{HTTP: Up, Tailscale: Down}, {HTTP: Down, Tailscale: Up}} {
		w.run(true, o)
		w.min(10)
		w.run(true, o)
	}
	expect(t, "one check up is not the home back", w.sent(), 0)
	expect(t, "no healthy clock", w.s.UpSince.IsZero(), true)

	// a request stands when the timing it was made under grows (a new manifest)
	w = newWorld(t)
	w.down()
	w.min(3)
	w.down()
	c := w.cfg()
	c.Request = time.Hour
	w.min(30)
	w.s = Step(c, w.s, Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}, w.now, w)
	expect(t, "the open request still times out", w.promotes, 1)
	w = newWorld(t)
	w.homeUp()
	w.min(5)
	w.homeUp()
	c = w.cfg()
	c.Failback = time.Hour
	w.min(30)
	w.s.Promoted = true
	w.s = Step(c, w.s, Obs{HTTP: Up, Tailscale: Up}, w.now, w)
	expect(t, "the open failback request still times out", w.failbacks, 1)

	// held once, said once
	w = newWorld(t)
	w.down()
	w.min(3)
	w.down()
	first := w.lastID
	w.ntfy.reply = Reject
	for i := 0; i < 10; i++ {
		w.min(1)
		w.down()
	}
	expect(t, "held is said once", strings.Count(strings.Join(w.notes, "|"), "promote held"), 1)
	expect(t, "and told once", strings.Count(strings.Join(w.statuses, "|"), StatusHeld), 1)
	w.ntfy.reply = ""
	w.min(60)
	w.down()
	expect(t, "the reminder has fresh buttons (a new id)", w.lastID != first && w.lastID != "", true)
	expect(t, "and the answers to it are what counts", w.s.Promote.ID, w.lastID)

	// an answer that is not allow or reject does not hide one that is
	w = newWorld(t)
	w.down()
	w.min(3)
	w.down()
	id := w.s.Promote.ID
	w.extra = []Answer{{ID: id, Verb: Allow, At: w.now}, {ID: id, Verb: "maybe", At: w.now.Add(time.Second)}}
	w.min(1)
	w.down()
	expect(t, "allow under a newer strange verb", w.promotes, 1)
}

func TestStepLeavesTheStateItIsGivenAlone(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.homeUp() // a failback request too
	w.min(5)
	w.homeUp()
	before := w.s
	p, f := *before.Promote, *before.Failback
	w.ntfy.reply = Reject
	w.min(1)
	_ = Step(w.cfg(), before, Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy}, w.now, w)
	before.Promoted = true
	_ = Step(w.cfg(), before, Obs{HTTP: Up, Tailscale: Up}, w.now, w)
	expect(t, "the promote request is unchanged", *before.Promote, p)
	expect(t, "the failback request is unchanged", *before.Failback, f)
}

func TestSelfFenceComesBeforeTheEarliestPromotion(t *testing.T) {
	for req, want := range map[time.Duration]time.Duration{0: 2 * time.Minute, 3 * time.Minute: 2 * time.Minute, 10 * time.Minute: 9 * time.Minute, time.Minute: 0, 30 * time.Second: 0} {
		if got := SelfFenceAfter(Config{Request: req}); got != want {
			t.Errorf("request %v: %v, want %v", req, got, want)
		}
	}
}

// docs/flip.md, step 4: the hold file takes the disabled pool's place. A held group is a person's: no promotion while it is held, however long
// the home is down, and no failback while it is promoted; once released it starts counting afresh.
func TestAHeldGroupIsAPersonsWhetherPromotedOrNot(t *testing.T) {
	w := newWorld(t)
	held := Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy, Held: true}
	w.down()
	w.min(3)
	w.down()
	expect(t, "a request was open", w.s.Promote != nil, true)
	w.run(false, held)
	expect(t, "the hold drops it", w.promoteCleared(), true)
	for i := 0; i < 60; i++ {
		w.min(1)
		w.run(false, held)
	}
	expect(t, "nothing promoted while held", w.promotes, 0)
	expect(t, "the blind counter is not fed", w.s.CFFails, 0)
	w.down()
	expect(t, "released, the outage starts afresh", w.s.DownSince.Equal(w.now), true)

	p := newWorld(t)
	for i := 0; i < 30; i++ {
		p.run(true, Obs{HTTP: Up, Tailscale: Up, Held: true})
		p.min(1)
	}
	expect(t, "no failback asked while held", p.failbackCleared(), true)
	expect(t, "nothing failed back", p.failbacks, 0)
}

// A failback that failed once the home had the data leaves nothing serving: the owner is told so, and it is tried again with the promotion's backoff,
// with nobody asked again, although nobody ever answered.
func TestAFailbackTheHomeHasTheDataOfGoesOnByItself(t *testing.T) {
	w := newWorld(t)
	var notes []Note
	left := LeftNothing
	run := func(up Check) {
		w.s.Promoted = true
		w.s = Step(w.cfg(), w.s, Obs{HTTP: up, Tailscale: up, Left: left}, w.now, noted{w, &notes})
	}
	w.fbErr = fmt.Errorf("%w: step 9 (point the target): Cloudflare down", ErrHomeHasIt)
	run(Up)
	w.min(5)
	run(Up)
	w.min(30)
	run(Up) // silence is a yes
	expect(t, "tried", w.failbacks, 1)
	last := notes[len(notes)-1]
	expect(t, "it says nothing may serve", strings.Contains(last.Body, "may NOT be reachable") && !strings.Contains(last.Body, "still serving") && last.Priority == "high", true)
	expect(t, "the request is not held", w.s.Failback != nil && !w.s.Failback.Rejected, true)
	left = LeftBegun
	n, asked := len(notes), w.sent()
	for i := 0; i < 15; i++ { // after 1, 2, 4 and 8 minutes
		w.min(1)
		run(Up)
	}
	expect(t, "tried after a growing pause", w.failbacks, 5)
	expect(t, "said once", len(notes), n)
	expect(t, "not asked again", w.sent(), asked)
	w.fbErr = nil
	w.min(15)
	w.s.Promoted = true
	w.s = Step(w.cfg(), w.s, Obs{HTTP: Up, Tailscale: Up, Left: left}, w.now, noted{w, &notes})
	expect(t, "home", w.s.Promoted, false)
	expect(t, "told", notes[len(notes)-1].Title, "things is back on Home")
	expect(t, "the request is answered", w.said(StatusFailbackDone), true)
	expect(t, "nothing is kept", w.s.Finish, Retry{})
}

// noted keeps the notices whole.
type noted struct {
	*world
	notes *[]Note
}

func (n noted) Notify(x Note) { *n.notes = append(*n.notes, x); n.world.Notify(x) }

// A failback whose undo failed is undone by itself while the next one waits for the owner, also when the home goes away.
func TestAFailbackThatIsNotUndoneIsUndoneByItself(t *testing.T) {
	w := newWorld(t)
	w.fbErr = fmt.Errorf("%w: undoing step 1 (stop docker/gitea): docker", ErrNotUndone)
	w.homeUp()
	w.min(5)
	w.homeUp()
	w.ntfy.reply = Allow
	w.min(1)
	w.homeUp()
	w.ntfy.reply = ""
	expect(t, "it does not say the backup serves", w.s.Failback.Rejected && w.noted("Failback to Home failed"), true)
	w.undoErr = errors.New("docker")
	for i := 0; i < 3; i++ { // after 0 and 1 minute
		w.min(1)
		w.run(true, Obs{HTTP: Down, Tailscale: Down, Left: LeftShort})
	}
	expect(t, "tried again with a pause", w.abandons, 2)
	w.undoErr = nil
	w.min(1)
	w.run(true, Obs{HTTP: Up, Tailscale: Up, Left: LeftShort})
	expect(t, "undone", w.abandons, 3)
	expect(t, "and said", w.noted("Backup serves things again"), true)
	expect(t, "no second failback meanwhile", w.failbacks, 1)
}

// The home had not begun after all: the plan is undone, the backup serves, and the next failback waits for the owner as after any failure.
func TestAFailbackCarriedOnThatIsUndoneWaitsAgain(t *testing.T) {
	w := newWorld(t)
	w.s.Failback = &Request{ID: "r", At: w.now, Sent: w.now}
	w.fbErr = fmt.Errorf("the home refused; %w", ErrUndone)
	w.run(true, Obs{HTTP: Up, Tailscale: Up, Left: LeftBegun})
	expect(t, "held until the reminder", w.s.Failback.Rejected && w.noted("Failback to Home failed"), true)
	// one that ran nothing says nothing about who serves, and is paused like any other
	w = newWorld(t)
	w.fbErr = errors.New("the kill switch is on")
	for i := 0; i < 8; i++ {
		w.run(true, Obs{HTTP: Up, Tailscale: Up, Left: LeftBegun})
		w.min(1)
	}
	expect(t, "after 1, 2 and 4 minutes", w.failbacks, 4)
	expect(t, "told once", len(w.notes), 1)
	expect(t, "as not finished", w.noted("Failback to Home is not finished"), true)
}

// This host's marker and copy may be from a promotion that is over: in the next outage a person decides whether that copy may serve.
func TestAnUnclearPromotionIsNeverAutomatic(t *testing.T) {
	w := newWorld(t)
	for i := 0; i < 60; i++ {
		w.run(false, Obs{HTTP: Down, Tailscale: Down, Pool: PoolUnhealthy, Left: LeftUnclear, LeftWhy: "its copy may be an old one"})
		w.min(1)
	}
	expect(t, "asked, and not done on silence", w.sent() > 0 && w.promotes == 0, true)
	// and one look that failed is not told
	w = newWorld(t)
	for _, l := range []Left{LeftUnclear, LeftUnclear, LeftNothing, LeftUnclear} {
		w.run(false, Obs{HTTP: Up, Tailscale: Up, Left: l, LeftWhy: "Cloudflare did not answer"})
		w.min(1)
	}
	expect(t, "a look or two that failed are not told", len(w.notes), 0)
}

func TestAPromotedGroupThatIsElsewhereIsNotMovedHome(t *testing.T) {
	w := newWorld(t)
	for i := 0; i < 70; i++ {
		w.run(true, Obs{HTTP: Up, Tailscale: Up, Left: LeftUnclear, LeftWhy: "its target points at atlas"})
		w.min(1)
	}
	expect(t, "nothing is asked", w.sent(), 0)
	expect(t, "nothing is done", w.failbacks+w.abandons, 0)
	expect(t, "told every hour", len(w.notes), 2)
}
