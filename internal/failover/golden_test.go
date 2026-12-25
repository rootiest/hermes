// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

// The golden tests: rootiest-hub's tests/test-failover-rev.sh (18 scenarios), translated one to one. The world below is that script's stubs: the
// channels answer whatever request is current with the reply set, a send can be made to fail, and promote and failback count their calls.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type stubChannel struct {
	w     *world
	mqtt  bool
	ok    bool
	reply Verb
	ts    time.Time // zero: the time of asking
	sent  int
}

func (c *stubChannel) Send(a Ask) error {
	if !c.ok {
		return errors.New("undeliverable")
	}
	c.sent++
	if !c.mqtt {
		c.w.lastKind, c.w.lastHeld, c.w.lastID = a.Kind, a.Held, a.ID
	}
	return nil
}

func (c *stubChannel) Answers(id string) []Answer {
	if c.reply == "" {
		return nil
	}
	at := c.ts
	if at.IsZero() {
		at = c.w.now
	}
	return []Answer{{ID: id, Verb: c.reply, At: at}}
}

type world struct {
	t          *testing.T
	now        time.Time
	s          State
	ntfy, mq   *stubChannel
	mqttOn     bool
	promotes   int
	failbacks  int
	promoteErr error
	fbErr      error
	abandons   int
	undoErr    error
	notes      []string
	statuses   []string
	ids        int
	lastKind   Kind
	lastHeld   bool
	lastID     string
	extra      []Answer // answered as they are, whatever the id
}

var start = time.Unix(1000000, 0).UTC()

func newWorld(t *testing.T) *world {
	w := &world{t: t, now: start}
	w.ntfy = &stubChannel{w: w, ok: true}
	w.mq = &stubChannel{w: w, mqtt: true, ok: true}
	return w
}

func (w *world) NewID() string { w.ids++; return fmt.Sprintf("id%d", w.ids) }
func (w *world) channels() Channels {
	if w.mqttOn {
		return Channels{w.ntfy, w.mq}
	}
	return Channels{w.ntfy}
}
func (w *world) Ask(a Ask) error            { return w.channels().Ask(a) }
func (w *world) Answers(id string) []Answer { return append(w.channels().Answers(id), w.extra...) }
func (w *world) Promote() error             { w.promotes++; return w.promoteErr }
func (w *world) Failback() error            { w.failbacks++; return w.fbErr }
func (w *world) Abandon(Kind) error         { w.abandons++; return w.undoErr }
func (w *world) Notify(n Note)              { w.notes = append(w.notes, n.Title) }
func (w *world) Status(_ string, st string) { w.statuses = append(w.statuses, st) }
func (w *world) Log(string)                 {}
func (w *world) min(n int)                  { w.now = w.now.Add(time.Duration(n) * time.Minute) }
func (w *world) sent() int                  { return w.ntfy.sent }
func (w *world) noted(sub string) bool      { return strings.Contains(strings.Join(w.notes, "|"), sub) }
func (w *world) said(st string) bool        { return strings.Contains(strings.Join(w.statuses, "|"), st) }
func (w *world) cfg() Config {
	return Config{Group: "T", Home: "Home", Backup: "Backup", What: "things"}
}
func (w *world) run(promoted bool, o Obs) {
	w.s.Promoted = promoted
	w.s = Step(w.cfg(), w.s, o, w.now, w)
}
func (w *world) check(h, t Check, p Pool) { w.run(false, Obs{HTTP: h, Tailscale: t, Pool: p}) }
func (w *world) down()                    { w.check(Down, Down, PoolUnhealthy) }
func (w *world) recovered()               { w.check(Up, Up, PoolHealthy) }
func (w *world) homeUp()                  { w.run(true, Obs{HTTP: Up, Tailscale: Up}) }
func (w *world) homeDown()                { w.run(true, Obs{HTTP: Down, Tailscale: Down}) }
func (w *world) promoteCleared() bool     { return w.s.Promote == nil && w.s.DownSince.IsZero() }
func (w *world) failbackCleared() bool    { return w.s.Failback == nil && w.s.UpSince.IsZero() }

func expect[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: want %v, got %v", what, want, got)
	}
}

func TestGolden01NothingIsAskedBeforeRequestMin(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(2)
	w.down()
	expect(t, "no request before 3 min", w.sent(), 0)
	w.min(1)
	w.down()
	expect(t, "request at 3 min", w.sent(), 1)
	expect(t, "it is a failover request", w.lastKind, KindPromote)
	w.min(4)
	w.down()
	expect(t, "not re-sent before RESEND_MIN", w.sent(), 1)
	w.min(1)
	w.down()
	expect(t, "re-sent after RESEND_MIN without an answer", w.sent(), 2)
	w.min(4)
	w.down()
	expect(t, "not re-sent again straight away", w.sent(), 2)
	w.ntfy.reply = Allow
	w.min(1)
	w.down()
	expect(t, "answered: no further sends", w.sent(), 2)
}

func TestGolden02NoAnswerPromotesAtApproveMin(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.min(29)
	w.down()
	expect(t, "no promote at 29 min after request", w.promotes, 0)
	w.min(1)
	w.down()
	expect(t, "promote at 30 min after request", w.promotes, 1)
	expect(t, "owner told about the takeover", w.noted("took over"), true)
}

func TestGolden03AllowPromotesStraightAway(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply = Allow
	w.min(1)
	w.down()
	expect(t, "allow promotes", w.promotes, 1)
}

func TestGolden04RejectHoldsAndAsksAgain(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply = Reject
	w.min(1)
	w.down()
	expect(t, "reject: no promote", w.promotes, 0)
	w.min(40)
	w.down()
	expect(t, "reject: no promote after the timeout", w.promotes, 0)
	w.ntfy.reply = ""
	w.min(61)
	w.down()
	expect(t, "reject: asked again after REMIND_MIN", w.sent(), 2)
	expect(t, "reject: reminder says held", w.lastHeld, true)
	w.min(120)
	w.down()
	expect(t, "reject: never auto-promotes", w.promotes, 0)
	w.ntfy.reply = Allow
	w.min(1)
	w.down()
	expect(t, "reject: a later allow promotes", w.promotes, 1)
}

func TestGolden05RecoveryBeforePromotionCancels(t *testing.T) {
	w := newWorld(t)
	w.down()
	w.min(3)
	w.down()
	w.min(10)
	w.recovered()
	expect(t, "recovered: nothing promoted", w.promotes, 0)
	expect(t, "recovered: state cleared", w.promoteCleared(), true)
	w.min(40)
	w.down()
	expect(t, "fresh outage starts a fresh clock", w.sent(), 1)
}

func TestGolden06OneFailingCheckIsNotAnOutage(t *testing.T) {
	w := newWorld(t)
	w.check(Down, Up, PoolUnhealthy)
	w.min(10)
	w.check(Down, Up, PoolUnhealthy)
	expect(t, "partial agreement: no request", w.sent(), 0)
}

func TestGolden07AnUndeliverableRequestDoesNotStartTheClock(t *testing.T) {
	w := newWorld(t)
	w.ntfy.ok = false
	w.down()
	w.min(3)
	w.down()
	w.min(1)
	w.down()
	expect(t, "undeliverable: nothing promoted", w.promotes, 0)
	w.ntfy.ok = true
	w.min(1)
	w.down()
	expect(t, "undeliverable: sent once delivery works", w.sent(), 1)
	w.min(29)
	w.down()
	expect(t, "approval clock starts at delivery", w.promotes, 0)
	w.min(1)
	w.down()
	expect(t, "promotes 30 min after delivery", w.promotes, 1)
}

func TestGolden08AFailedPromotionIsReported(t *testing.T) {
	w := newWorld(t)
	w.promoteErr = errors.New("pin failed")
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply = Allow
	w.min(1)
	w.down()
	expect(t, "failed promote is attempted", w.promotes, 1)
	expect(t, "failed promote reported", w.noted("failover blocked"), true)
}

func TestGolden09FailbackWaitsForFailbackMin(t *testing.T) {
	w := newWorld(t)
	w.homeUp()
	w.min(4)
	w.homeUp()
	expect(t, "no failback request before 5 min", w.sent(), 0)
	w.min(1)
	w.homeUp()
	expect(t, "failback request at 5 min", w.sent(), 1)
	expect(t, "it is a failback request", w.lastKind, KindFailback)
	w.min(4)
	w.homeUp()
	expect(t, "failback not re-sent before RESEND_MIN", w.sent(), 1)
	w.min(1)
	w.homeUp()
	expect(t, "failback re-sent after RESEND_MIN", w.sent(), 2)
}

func TestGolden10NoAnswerFailsBackAtApproveMin(t *testing.T) {
	w := newWorld(t)
	w.homeUp()
	w.min(5)
	w.homeUp()
	w.min(29)
	w.homeUp()
	expect(t, "no failback at 29 min", w.failbacks, 0)
	w.min(1)
	w.homeUp()
	expect(t, "failback at 30 min", w.failbacks, 1)
	expect(t, "failback: state cleared", w.failbackCleared(), true)
}

func TestGolden11AllowExpeditesFailback(t *testing.T) {
	w := newWorld(t)
	w.homeUp()
	w.min(5)
	w.homeUp()
	w.ntfy.reply = Allow
	w.min(1)
	w.homeUp()
	expect(t, "allow fails back at once", w.failbacks, 1)
}

func TestGolden12RejectBlocksFailback(t *testing.T) {
	w := newWorld(t)
	w.homeUp()
	w.min(5)
	w.homeUp()
	w.ntfy.reply = Reject
	w.min(1)
	w.homeUp()
	expect(t, "reject blocks failback", w.failbacks, 0)
	w.min(45)
	w.ntfy.reply = ""
	w.homeUp()
	expect(t, "reject: still blocked after the timeout", w.failbacks, 0)
	w.min(30)
	w.homeUp()
	expect(t, "reject: asked again", w.sent(), 2)
	expect(t, "reject: reminder says held", w.lastHeld, true)
	w.ntfy.reply = Allow
	w.min(1)
	w.homeUp()
	expect(t, "reject: later allow fails back", w.failbacks, 1)
}

func TestGolden13AFlapCancelsTheFailbackRequest(t *testing.T) {
	w := newWorld(t)
	w.homeUp()
	w.min(5)
	w.homeUp()
	w.min(3)
	w.homeDown()
	expect(t, "flap: state cleared", w.failbackCleared(), true)
	w.min(1)
	w.homeUp()
	w.min(5)
	w.homeUp()
	expect(t, "flap: a new request after it is stable again", w.sent(), 2)
}

func TestGolden14AFailedFailbackKeepsServingAndWaits(t *testing.T) {
	w := newWorld(t)
	w.fbErr = errors.New("rsync failed")
	w.homeUp()
	w.min(5)
	w.homeUp()
	w.ntfy.reply = Allow
	w.min(1)
	w.homeUp()
	expect(t, "failed failback attempted once", w.failbacks, 1)
	expect(t, "failed failback reported", w.noted("Failback to Home failed"), true)
	w.ntfy.reply = ""
	w.min(5)
	w.homeUp()
	expect(t, "failed failback is not retried every minute", w.failbacks, 1)
}

func TestGolden15MQTTAloneCanAnswer(t *testing.T) {
	w := newWorld(t)
	w.mqttOn = true
	w.down()
	w.min(3)
	w.down()
	expect(t, "mqtt is asked too", w.mq.sent, 1)
	w.mq.reply = Allow
	w.min(1)
	w.down()
	expect(t, "an mqtt answer promotes", w.promotes, 1)
}

func TestGolden16OneChannelDownIsNotUndelivered(t *testing.T) {
	w := newWorld(t)
	w.mqttOn, w.ntfy.ok = true, false
	w.down()
	w.min(3)
	w.down()
	expect(t, "ntfy failed, mqtt took it", w.mq.sent, 1)
	expect(t, "request must stand when one channel delivered", w.s.Promote != nil, true)
	w = newWorld(t)
	w.mqttOn, w.ntfy.ok, w.mq.ok = true, false, false
	w.down()
	w.min(3)
	w.down()
	expect(t, "both channels failed: request must be retried", w.s.Promote == nil, true)
}

func TestGolden17TheNewestAnswerWins(t *testing.T) {
	w := newWorld(t)
	w.mqttOn = true
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply, w.ntfy.ts = Reject, w.now
	w.mq.reply, w.mq.ts = Allow, w.now.Add(30*time.Second)
	w.min(1)
	w.down()
	expect(t, "newer mqtt allow beats older ntfy reject", w.promotes, 1)
	w = newWorld(t)
	w.mqttOn = true
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply, w.ntfy.ts = Allow, w.now
	w.mq.reply, w.mq.ts = Reject, w.now.Add(120*time.Second)
	w.min(1)
	w.down()
	expect(t, "newer mqtt reject beats older ntfy allow", w.promotes, 0)
	expect(t, "mqtt reject must hold", w.s.Promote != nil && w.s.Promote.Rejected, true)
}

func TestGolden18HomeAssistantIsToldHowItEnded(t *testing.T) {
	w := newWorld(t)
	w.mqttOn = true
	w.down()
	w.min(3)
	w.down()
	w.ntfy.reply = Allow
	w.min(1)
	w.down()
	expect(t, "status promoted published", w.said(StatusPromoted), true)
	w = newWorld(t)
	w.mqttOn = true
	w.down()
	w.min(3)
	w.down()
	w.min(5)
	w.recovered()
	expect(t, "status cancelled published", w.said(StatusCancelled), true)
}
