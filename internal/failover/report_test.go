// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"strings"
	"testing"
	"time"
)

// Lines as rev.log has them (2026-10-10's drill of group A), with the scripts' own output between them.
const revLog = `2026-10-10T16:05:01+00:00 Atlas down by all 3 checks; asking after 3 min
2026-10-10T16:08:01+00:00 asked the owner (promote request 92e9db12); automatic in 30 min without an answer
2026-10-10T16:13:01+00:00 no answer yet; re-sent promote request 92e9db12
 Container gitea Started
2026-10-10T16:15:02+00:00 down 10 min: promoting (you allowed it)
2026-10-10T17:01:01+00:00 Atlas answers again; asking about failback after 5 min
2026-10-10T17:06:01+00:00 asked the owner (failback request b61f16aa); automatic in 30 min without an answer
2026-10-10T17:20:01+00:00 healthy 19 min: failing back (you allowed it)
2026-10-10T17:29:24+00:00 failback A: done; services are on racknerd again
not a log line
`

var day = time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)

func at(h, m, s int) time.Time {
	return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
}

func TestParseBashLog(t *testing.T) {
	es := ParseBashLog(strings.NewReader(revLog), time.Time{})
	var got []string
	for _, e := range es {
		got = append(got, string(e.Decision))
	}
	if strings.Join(got, ",") != "down,ask-promote,promote,home-up,ask-failback,failback" {
		t.Errorf("decisions: %v", got)
	}
	if !es[0].At.Equal(at(16, 5, 1)) {
		t.Errorf("time: %v", es[0].At)
	}
	if n := len(ParseBashLog(strings.NewReader(revLog), at(17, 0, 0))); n != 3 {
		t.Errorf("since: %d", n)
	}
}

func shadowOf(lines ...string) []Entry {
	var out []Entry
	for _, l := range lines {
		ts, msg, _ := strings.Cut(l, " ")
		tm, _ := time.Parse(time.RFC3339, ts)
		if d, ok := Classify(msg); ok {
			out = append(out, Entry{At: tm, Decision: d, Text: msg})
		}
	}
	return out
}

func TestCompareAgreesWhenOnlyTheAnswerDiffers(t *testing.T) {
	bash := ParseBashLog(strings.NewReader(revLog), time.Time{})
	// the shadow, a few seconds off the cron minute, hearing no answers: promotes 30 min after asking, fails back 30 min after asking
	shadow := shadowOf(
		"2026-10-10T16:05:14Z Atlas down by all 3 checks; asking after 3 min",
		"2026-10-10T16:08:14Z asked the owner (promote request 1a2b3c4d); automatic in 30 min without an answer",
		"2026-10-10T16:38:14Z down 33 min: promoting (no answer in 30 min)",
		"2026-10-10T17:01:14Z Atlas answers again; asking about failback after 5 min",
		"2026-10-10T17:06:14Z asked the owner (failback request 5e6f7a8b); automatic in 30 min without an answer",
		"2026-10-10T17:36:14Z healthy 35 min: failing back (no answer in 30 min)",
	)
	c := Compare(bash, shadow, 2*time.Minute, DefaultApprove)
	if !c.Agree() || len(c.Matched) != 6 {
		t.Fatalf("%+v", c)
	}
	exp := 0
	for _, p := range c.Matched {
		if p.Expected != "" {
			exp++
		}
	}
	if exp != 2 {
		t.Errorf("the promotion and the failback differ only by the answers: %d expected", exp)
	}
}

func TestCompareFindsDisagreement(t *testing.T) {
	bash := ParseBashLog(strings.NewReader(revLog), time.Time{})
	// the shadow saw the outage 5 minutes late, and never saw it end
	shadow := shadowOf(
		"2026-10-10T16:10:14Z Atlas down by all 3 checks; asking after 3 min",
		"2026-10-10T16:13:14Z asked the owner (promote request 1a2b3c4d); automatic in 30 min without an answer",
		"2026-10-10T16:43:14Z down 33 min: promoting (no answer in 30 min)",
	)
	c := Compare(bash, shadow, 2*time.Minute, DefaultApprove)
	if c.Agree() {
		t.Fatal("must disagree")
	}
	var only []string
	for _, e := range c.OnlyBash {
		only = append(only, string(e.Decision))
	}
	if strings.Join(only, ",") != "down,ask-promote,home-up,ask-failback,failback" || len(c.OnlyShadow) != 2 {
		t.Errorf("only bash %v, only shadow %+v", only, c.OnlyShadow)
	}
	// an allowed promotion is matched within the approval time only: an hour later is a disagreement
	late := shadowOf("2026-10-10T17:20:00Z down 75 min: promoting (no answer in 30 min)")
	if c := Compare([]Entry{{At: at(16, 15, 2), Decision: DecPromote, Text: "down 10 min: promoting (you allowed it)"}}, late, 2*time.Minute, DefaultApprove); c.Agree() {
		t.Error("too late")
	}
	// a promotion that was not allowed must be on time
	if c := Compare([]Entry{{At: at(16, 38, 1), Decision: DecPromote, Text: "down 33 min: promoting (no answer in 30 min)"}},
		shadowOf("2026-10-10T16:45:00Z down 40 min: promoting (no answer in 30 min)"), 2*time.Minute, DefaultApprove); c.Agree() {
		t.Error("an unanswered promotion seven minutes apart")
	}
}

func TestARejectMakesTheShadowsActionExpected(t *testing.T) {
	bash := []Entry{
		{At: at(16, 5, 1), Decision: DecDown}, {At: at(16, 8, 1), Decision: DecAskPromote},
		{At: at(16, 9, 1), Decision: DecReject, Text: "owner rejected promote request 92e9db12; holding"},
	}
	shadow := []Entry{{At: at(16, 5, 14), Decision: DecDown}, {At: at(16, 8, 14), Decision: DecAskPromote}, {At: at(16, 38, 14), Decision: DecPromote}}
	c := Compare(bash, shadow, 2*time.Minute, DefaultApprove)
	if !c.Agree() || len(c.Matched) != 3 || !strings.Contains(c.Matched[2].Expected, "rejected") {
		t.Errorf("%+v", c)
	}
	// a promotion with no Reject since its request is a disagreement
	c = Compare(bash[:2], shadow, 2*time.Minute, DefaultApprove)
	if c.Agree() {
		t.Error("no reject: the shadow's promotion is its own")
	}
}
