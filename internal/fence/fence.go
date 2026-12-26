// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package fence is the home's guard against a second writer (docs/rollout/failover.md, "The fence"): when the backup holds the group, the home does not run its
// own copies of it. It is what `boot-guard.sh` did once at boot, done continuously. It only ever STOPS: it has no way to start anything (a host
// never starts a service on its own initiative, docs/design.md section 6), it acts only on a fresh answer (fail static), which it asks for again right before a stop (Spare), and it leaves a home alone
// whose own receive of this promotion has begun, since from then on the home's copies are the failback's to start and stop.
package fence

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// Modes of a group's fence (the manifest's failover_groups.<g>.fence).
const (
	ModeOff    = "off"
	ModeDryRun = "dry-run" // the default: it says what it would stop and stops nothing
	ModeOn     = "on"
)

// Facts is what the fence knows about one group, on its home, at one moment.
type Facts struct {
	// Promoted says the placement names another owner, Owner: that backup's promoted marker is set.
	Promoted bool
	Owner    string
	// Heard is when the owner last said so (zero: never). Since is when the placement has said so.
	Heard, Since time.Time
	Now          time.Time
	// ReceiveHolds says this host's receive of this promotion is running, or past its point of no return: its copies are its own to start.
	ReceiveHolds bool
	// Killed is the kill switch (tasks.off): nothing acts while it is set.
	Killed bool
}

// Params are the two durations of the decision.
type Params struct {
	// FreshFor is how old the backup's last answer may be and still be acted on. An older answer changes nothing: the home is the default owner.
	FreshFor time.Duration
	// SettleFor is how long a promotion must have been the placement before the home stops anything: a marker set a moment ago may be a
	// promotion that is not under way yet.
	SettleFor time.Duration
}

// DefaultParams are the daemon's: placement is refreshed every 30 seconds, so two minutes is a few missed answers and a minute lets a plan begin.
var DefaultParams = Params{FreshFor: 2 * time.Minute, SettleFor: time.Minute}

// Decision is what the fence does and why.
type Decision struct {
	Stop bool
	Why  string
}

// Decide is the whole policy, a pure function, used by the daemon and by the simulator (internal/sim), so the invariants proved there hold here.
func Decide(f Facts, p Params) Decision {
	switch {
	case f.Killed:
		return Decision{Why: "the kill switch is set"}
	case !f.Promoted:
		return Decision{Why: "the group is at home"}
	case f.Heard.IsZero() || f.Now.Sub(f.Heard) > p.FreshFor:
		return Decision{Why: "the backup has not been heard from lately: fail static, the home stays the owner"}
	case f.Now.Sub(f.Since) < p.SettleFor:
		return Decision{Why: "the promotion is new: waiting to see it hold"}
	case f.ReceiveHolds:
		return Decision{Why: "this host's receive of this promotion is under way: the failback has its copies"}
	}
	return Decision{Stop: true, Why: "the backup holds the group"}
}

// Copy is one running container that is a copy of the group's services on this host.
type Copy struct {
	Service string // the manifest's service
	Dir     string // its compose directory
	Compose string // the compose service (the container the fence stops)
}

func (c Copy) String() string { return c.Service + "/" + c.Compose }

// Note is what a stop tells the owner.
type Note struct{ Title, Body string }

// Fence is one group's fence on its home.
type Fence struct {
	Group, Home string
	Backups     []string // the group's, in order: the owner's word is read where it is kept (docs/rollout/second-backup.md)
	Mode        string   // ModeDryRun unless set
	Params      Params
	DB          *state.DB
	// Copies are the group's copies running on this host now.
	Copies func(ctx context.Context) ([]Copy, error)
	// Stop stops them (and only stops: there is no Start).
	Stop func(ctx context.Context, copies []Copy) error
	// Ask asks a host what it says of the group now, right before a stop.
	Ask    func(ctx context.Context, host string) (Said, error)
	Killed func() bool
	// Notify tells the owner that copies were stopped (nil: nobody).
	Notify func(Note)
	// Record writes an event (the failover events: `hermes failover events`).
	Record func(ctx context.Context, kind, detail string)
	Now    func() time.Time
	Logf   func(string, ...any)

	lastWould string // the dry run says it once per change
	spared    string // why the last look stopped nothing it would have stopped, said once per change
}

func (f *Fence) now() time.Time {
	if f.Now != nil {
		return f.Now().UTC()
	}
	return time.Now().UTC()
}

func (f *Fence) logf(format string, a ...any) {
	if f.Logf != nil {
		f.Logf(format, a...)
	}
}

// Facts reads them: the placement and the owner's marker as Hermes last recorded them, and this host's receive plans.
func (f *Fence) Facts(ctx context.Context) (Facts, error) {
	now := f.now()
	facts := Facts{Now: now}
	places, err := f.DB.Placements(ctx)
	if err != nil {
		return facts, err
	}
	p, ok := places[f.Group]
	facts.Promoted = ok && p.Owner != "" && p.Owner != f.Home
	facts.Owner, facts.Since = p.Owner, p.Since
	// the group's marker, as the owner last said it. No word yet (the daemon asks as it starts) is not heard: a host row from before group markers
	// would be one word for every group the backup holds, and the fence must not stop copies on another group's marker. At home it is the first
	// backup's word, for `hermes failover fence`.
	gm, err := f.DB.GroupMarkers(ctx)
	if err != nil {
		return facts, err
	}
	host := p.Owner
	if !facts.Promoted && len(f.Backups) > 0 {
		host = f.Backups[0]
	}
	if i := slices.Index(f.Backups, host); i >= 0 {
		if m, ok := state.BackupWord(gm, f.Group, host, i == 0); ok && m.Present {
			facts.Heard = m.Seen
		}
	}
	if f.Killed != nil {
		facts.Killed = f.Killed()
	}
	if facts.Promoted {
		// A receive of this promotion (made since the placement changed) that is running, done or failed past its point of no return holds the
		// group: the home's copies are the failback's. One that was undone left the home's services stopped and the backup serving: the fence applies.
		plans, err := f.DB.Plans(ctx, f.Group, 20)
		if err != nil {
			return facts, err
		}
		for _, pl := range plans {
			if pl.Kind == "receive" && !pl.Created.Before(p.Since) && pl.Status != state.PlanUndone {
				facts.ReceiveHolds = true
			}
		}
	}
	return facts, nil
}

// Check is one look: what it knows, what it decides, and, when it should stop, the copies running now. It returns what it did.
func (f *Fence) Check(ctx context.Context) (string, error) {
	facts, err := f.Facts(ctx)
	if err != nil {
		return "", err
	}
	d := Decide(facts, f.Params)
	if !d.Stop {
		f.lastWould, f.spared = "", ""
		return d.Why, nil
	}
	copies, err := f.Copies(ctx)
	if err != nil {
		return "", fmt.Errorf("looking for the copies running here: %w", err)
	}
	if len(copies) == 0 {
		f.lastWould, f.spared = "", ""
		return "the backup holds the group and none of its copies runs here", nil
	}
	names := make([]string, len(copies))
	for i, c := range copies {
		names[i] = c.String()
	}
	sort.Strings(names)
	list := strings.Join(names, ", ")
	if why := ask(ctx, f.Ask, facts.Owner); why != "" {
		if f.lastWould = ""; why != f.spared {
			f.spared = why
			f.logf("fence: group %s: %s runs here: %s", f.Group, list, why)
			if f.Record != nil {
				f.Record(ctx, "fence", "left "+list+" running: "+why)
			}
		}
		return why, nil
	}
	f.spared = ""
	mode := f.Mode
	if mode == "" {
		mode = ModeDryRun
	}
	if mode != ModeOn {
		if list != f.lastWould {
			f.lastWould = list
			f.logf("fence: group %s: %s holds the group and these copies run here: it would stop %s (dry run)", f.Group, facts.Owner, list)
			if f.Record != nil {
				f.Record(ctx, "fence", "would stop (dry run): "+list)
			}
		}
		return "dry run: would stop " + list, nil
	}
	f.logf("fence: group %s: %s holds the group: stopping %s here", f.Group, facts.Owner, list)
	if err := f.Stop(ctx, copies); err != nil {
		if f.Record != nil {
			f.Record(ctx, "fence", "stopping "+list+" failed (tried again at the next look): "+err.Error())
		}
		return "", fmt.Errorf("stopping %s: %w", list, err)
	}
	if f.Record != nil {
		f.Record(ctx, "fence", "stopped "+list+": "+facts.Owner+" holds the group")
	}
	if f.Notify != nil {
		f.Notify(Note{Title: fmt.Sprintf("%s's stale copies were stopped while %s serves group %s", f.Home, facts.Owner, f.Group),
			Body: fmt.Sprintf("%s was running %s while %s holds the group (a reboot, or a home that came back). The fence stopped them; they return through the failback.", f.Home, list, facts.Owner)})
	}
	return "stopped " + list, nil
}

// Every is how often a fence looks.
const Every = 30 * time.Second

// Run looks every Every until ctx ends. A look that fails is logged when it starts failing.
func (f *Fence) Run(ctx context.Context) {
	failing := ""
	for {
		_, err := f.Check(ctx)
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			f.logf("fence: group %s: %v", f.Group, err)
		case err == nil:
			failing = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(Every):
		}
	}
}
