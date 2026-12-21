// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/approval"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// op is what a button runs, once its token has been checked and used.
type op func(ctx context.Context, t notify.ActionToken, by string) (string, error)

// actor is the API's Actor (docs/rollout/failover.md, M4d E4d): the notification engine checks a token (its issuer's keys in the manifest, its expiry, this host as
// its target, its nonce) and the operation it names runs. An operation this host does not run is refused before the token is used.
type actor struct {
	check func(ctx context.Context, token string) (notify.ActionToken, error) // without using the token
	use   func(ctx context.Context, token string) (notify.ActionToken, error) // using it
	ops   map[string]op
}

func newActor(e *notify.Engine, ops map[string]op) *actor {
	return &actor{check: e.CheckAction, use: e.VerifyAction, ops: ops}
}

// Check checks the token and that this host runs its operation.
func (a *actor) Check(r *http.Request, token string) (notify.ActionToken, error) {
	t, err := a.check(r.Context(), token)
	if err != nil {
		return t, err
	}
	if a.ops[t.Op] == nil {
		return t, fmt.Errorf("this host runs no operation %q", t.Op)
	}
	return t, nil
}

// Act checks the token, uses it and runs its operation.
func (a *actor) Act(r *http.Request, token, by string) (string, error) {
	if _, err := a.Check(r, token); err != nil {
		return "", err
	}
	t, err := a.use(r.Context(), token)
	if err != nil {
		return "", err
	}
	return a.ops[t.Op](r.Context(), t, by)
}

// startActor serves the buttons this host's notifications carry: the answers to failover requests on a decider (startNotify switched actions on
// in the engine, since these routes are served).
func startActor(e *notify.Engine) (*actor, func()) {
	if e == nil {
		return nil, func() {}
	}
	db, err := state.Open(defaultStatePath())
	if err != nil {
		return nil, func() {}
	}
	return newActor(e, map[string]op{approval.Op: approval.Answer(e.Manifest, e.Self, db, time.Now)}), func() { db.Close() }
}

// failoverAsk sends a drill's failover request with real buttons, from the group's decider, and waits for the answer a press records: the whole path
// of an approval (the engine, the signed tokens, the phone, /v1/act, the state database) tried without any decision reading it.
func failoverAsk(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("failover ask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := notifyCommonFlags(fs)
	drill := fs.Bool("drill", false, "a drill: the request is marked as one, and no decision reads its answer (required)")
	wait := fs.Duration("wait", 10*time.Minute, "how long to wait for a press")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 || !*drill {
		fmt.Fprintln(stderr, "usage: hermes failover ask --drill [--wait 10m] <group>   (only drills are sent by hand)")
		return 2
	}
	group := fs.Arg(0)
	e, db, err := loadNotifyEngine(c, true)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer db.Close()
	if _, ok := e.Manifest.FailoverGroups[group]; !ok {
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return 1
	}
	if ds := e.Manifest.Deciders(group); !slices.Contains(ds, e.Self) {
		fmt.Fprintf(stderr, "hermes: group %s is decided by %v: run this on one of them (the buttons go to the decider that asks)\n", group, ds)
		return 1
	}
	e.ActionsEnabled = true
	id := approval.DrillPrefix + time.Now().UTC().Format("20060102T150405")
	ch := approval.Channel{Notify: e.Send, DB: db, Group: group, Self: e.Self, Expire: *wait}
	ask := failover.Ask{Kind: failover.KindPromote, ID: id, Title: fmt.Sprintf("DRILL: group %s failover request", group),
		Body: fmt.Sprintf("This is a drill of the approval buttons (request %s). Nothing will be done whatever you press: press Allow or Reject to check that the answer arrives.", id)}
	if err := ch.Send(ask); err != nil {
		fmt.Fprintf(stderr, "hermes: sending the drill: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "sent drill request %s for group %s; waiting up to %s for a press\n", id, group, *wait)
	deadline := time.Now().Add(*wait)
	for time.Now().Before(deadline) {
		if as := ch.Answers(id); len(as) > 0 {
			rows, _ := db.FailoverAnswers(context.Background(), group, id)
			last := rows[len(rows)-1]
			fmt.Fprintf(stdout, "answer: %s by %s at %s UTC\n", last.Verb, last.By, last.At.Format("15:04:05"))
			// the notification Home Assistant shows is replaced with the answer, wherever the press came from (a manifest without the route has nothing to replace)
			if n := e.Manifest.Notifications; n != nil && n.Routes[approval.StatusRoute].Notifiers != nil {
				if err := ch.Status(id, map[string]string{"allow": "allowed", "reject": "rejected"}[last.Verb]); err != nil {
					fmt.Fprintf(stderr, "hermes: sending the status: %v\n", err)
				}
			}
			return 0
		}
		time.Sleep(2 * time.Second)
	}
	fmt.Fprintln(stderr, "hermes: no press within the wait")
	return 1
}
