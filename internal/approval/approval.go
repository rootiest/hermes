// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package approval asks the owner to allow or reject a failover with signed buttons and hears the answer (docs/rollout/failover.md, M4d, E4d): the request
// goes out through the notification engine with an Allow and a Reject button, each a signed action token for the operation failover.answer on the
// decider, and a press, checked by the API (signature, expiry, target, single use), records the answer in the decider's state database, where the
// policy reads it. It replaces the failover-reply topic of the bash watchers.
package approval

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Op is the operation of an answer button.
const Op = "failover.answer"

// DrillPrefix starts the id of a drill's request: its answers are recorded like any other, and no decision ever reads them.
const DrillPrefix = "drill-"

var requestRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,63}$`)

// Answer records the answer a press carries, on the decider: the token says which group, which request and which verb, and has been checked by
// the API (signed by a host the manifest lists, not expired, for this host, never used before). by is who pressed. A press for a group this host
// is not a decider of is refused: the token's target names the decider that asked (any of the group's, docs/rollout/second-backup.md), so it could only be a
// manifest that changed since the button was sent.
func Answer(m *manifest.Manifest, self string, db *state.DB, now func() time.Time) func(ctx context.Context, t notify.ActionToken, by string) (string, error) {
	return func(ctx context.Context, t notify.ActionToken, by string) (string, error) {
		group, request, verb := t.Args["group"], t.Args["request"], failover.Verb(t.Args["verb"])
		if _, ok := m.FailoverGroups[group]; !ok {
			return "", fmt.Errorf("no failover group %q", group)
		}
		if ds := m.Deciders(group); !slices.Contains(ds, self) {
			return "", fmt.Errorf("group %s is decided by %v, not %s", group, ds, self)
		}
		if !requestRE.MatchString(request) {
			return "", fmt.Errorf("not a request id: %q", request)
		}
		if verb != failover.Allow && verb != failover.Reject {
			return "", fmt.Errorf("not an answer: %q", verb)
		}
		if err := db.RecordFailoverAnswer(ctx, state.FailoverAnswer{Group: group, Request: request, Verb: string(verb), At: now().UTC(), By: by, Channel: "button"}); err != nil {
			return "", err
		}
		what := t.Args["kind"]
		if what == "" {
			what = "failover"
		}
		return fmt.Sprintf("%s recorded for group %s's %s request %s", map[failover.Verb]string{failover.Allow: "Allow", failover.Reject: "Reject"}[verb], group, what, request), nil
	}
}

// Channel asks through the notification engine and hears the answers recorded for the request (a failover.Channel).
type Channel struct {
	Notify func(ctx context.Context, m notify.Message) (notify.Receipt, error)
	DB     *state.DB
	Group  string
	Self   string // the decider: the buttons' target
	Expire time.Duration
}

// Send asks with two buttons, at critical severity (every channel: ntfy and Home Assistant, as the bash watchers' requests).
func (c Channel) Send(a failover.Ask) error {
	if !requestRE.MatchString(a.ID) {
		return fmt.Errorf("not a request id: %q", a.ID)
	}
	args := func(v failover.Verb) map[string]string {
		return map[string]string{"group": c.Group, "request": a.ID, "verb": string(v), "kind": string(a.Kind)}
	}
	exp := 0
	if c.Expire > 0 {
		exp = int(c.Expire / time.Second)
	}
	msg := notify.Message{
		Source: c.Self + "/failover", Severity: string(manifest.SeverityCritical), Key: "failover/" + c.Group + "/" + a.ID,
		Title: a.Title, Body: a.Body, Tags: []string{"rotating_light"},
		Actions: []notify.Action{
			{Label: "Allow", Op: Op, Target: c.Self, Args: args(failover.Allow), ExpiresIn: exp},
			{Label: "Reject", Op: Op, Target: c.Self, Args: args(failover.Reject), ExpiresIn: exp},
		},
	}
	rc, err := c.Notify(context.Background(), msg)
	if err != nil {
		return err
	}
	if rc.Status == state.NotifyFailed {
		return fmt.Errorf("no notifier took the request")
	}
	return nil
}

// StatusRoute is the manifest's route for a request's status: the notifiers that show a request with buttons and replace it with its outcome (Home
// Assistant), not the ones a person reads every message on.
const StatusRoute = "failover-status"

// StatusEvent is the event a request's status is: data group, request, state and tag (the request's notification, which the status replaces).
const StatusEvent = "failover.status"

// Status tells the status route what became of a request (the policy's Effects.Status: held, promoted, failback-done, cancelled; a drill's
// allowed or rejected), so the notification with its buttons can be replaced.
func (c Channel) Status(id, st string) error {
	if !requestRE.MatchString(id) {
		return fmt.Errorf("not a request id: %q", id)
	}
	key := "failover/" + c.Group + "/" + id
	_, err := c.Notify(context.Background(), notify.Message{
		Source: c.Self + "/failover", Route: StatusRoute, Key: key + "/" + st, NoDedupe: true,
		Title: fmt.Sprintf("Group %s request %s: %s", c.Group, id, st), Body: fmt.Sprintf("The failover request %s for group %s is %s.", id, c.Group, st),
		Event: StatusEvent, Data: map[string]string{"group": c.Group, "request": id, "state": st, "tag": key},
	})
	return err
}

// Answers are the answers recorded for the request.
func (c Channel) Answers(id string) []failover.Answer {
	rows, err := c.DB.FailoverAnswers(context.Background(), c.Group, id)
	if err != nil {
		return nil
	}
	out := make([]failover.Answer, 0, len(rows))
	for _, r := range rows {
		out = append(out, failover.Answer{ID: r.Request, Verb: failover.Verb(r.Verb), At: r.At})
	}
	return out
}
