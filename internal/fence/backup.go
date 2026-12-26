// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package fence

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// A group with two backups can have two promoted markers at once (docs/rollout/second-backup.md, D3): the first backup promotes and dies before anyone hears it, and
// the second, seeing it unable to act, promotes too. The placement takes the newer for the owner. The older backup, back, must not serve, and its
// marker must not become the owner again when the newer one fails back and clears its own: its fence stops its copies and marks its marker
// superseded. The file stays, so the replica keeps away from the writes only it has, until a person reconciles them and removes it.

// BackupFacts is what a backup's fence knows about one group, at one moment.
type BackupFacts struct {
	// Own says this backup's own marker is there and not superseded: it was promoted here.
	Own bool
	// Owner is the placement's owner; Heard is when the owner last said it holds the group (zero: never), Since when the placement has said so.
	Owner        string
	Heard, Since time.Time
	Now          time.Time
	Killed       bool
}

// DecideBackup is the backup's policy, a pure function used by the daemon and the simulator: it acts only when its own promotion is there, another
// backup's newer one is the owner, freshly heard and settled.
func DecideBackup(f BackupFacts, self, home string, p Params) Decision {
	switch {
	case f.Killed:
		return Decision{Why: "the kill switch is set"}
	case !f.Own:
		return Decision{Why: "no promotion of its own here"}
	case f.Owner == "" || f.Owner == self:
		return Decision{Why: "this host holds the group"}
	case f.Owner == home:
		return Decision{Why: "the placement says the group is at home: the marker here is its own (a failback under way, or a person's to clear)"}
	case f.Heard.IsZero() || f.Now.Sub(f.Heard) > p.FreshFor:
		return Decision{Why: f.Owner + " has not been heard from lately: fail static"}
	case f.Now.Sub(f.Since) < p.SettleFor:
		return Decision{Why: f.Owner + "'s promotion is new: waiting to see it hold"}
	}
	return Decision{Stop: true, Why: f.Owner + "'s promotion is newer than this host's"}
}

// Backup is one group's fence on a backup that is not its only one.
type Backup struct {
	Group, Self, Home string
	Backups           []string // the group's, in order: the owner's word is read where it is kept
	Mode              string   // ModeDryRun unless set
	Params            Params
	DB                *state.DB
	Marker            string // this backup's promoted marker for the group, absolute
	Copies            func(ctx context.Context) ([]Copy, error)
	Stop              func(ctx context.Context, copies []Copy) error
	Ask               func(ctx context.Context, host string) (Said, error) // asked right before a stop, as Fence.Ask
	Killed            func() bool
	Notify            func(Note)
	Record            func(ctx context.Context, kind, detail string)
	Now               func() time.Time
	Logf              func(string, ...any)

	lastWould, spared string
}

func (b *Backup) now() time.Time {
	if b.Now != nil {
		return b.Now().UTC()
	}
	return time.Now().UTC()
}

func (b *Backup) logf(format string, a ...any) {
	if b.Logf != nil {
		b.Logf(format, a...)
	}
}

func (b *Backup) record(ctx context.Context, kind, detail string) {
	if b.Record != nil {
		b.Record(ctx, kind, detail)
	}
}

// Facts reads them: this host's marker, and the placement and the owner's word as Hermes last recorded them.
func (b *Backup) Facts(ctx context.Context) (BackupFacts, error) {
	f := BackupFacts{Now: b.now()}
	if c, err := os.ReadFile(b.Marker); err == nil {
		f.Own = executor.MarkerSuperseded(c) == ""
	}
	places, err := b.DB.Placements(ctx)
	if err != nil {
		return f, err
	}
	p := places[b.Group]
	f.Owner, f.Since = p.Owner, p.Since
	if i := slices.Index(b.Backups, p.Owner); i >= 0 {
		words, err := b.DB.GroupMarkers(ctx)
		if err != nil {
			return f, err
		}
		if w, ok := state.BackupWord(words, b.Group, p.Owner, i == 0); ok && w.Present {
			f.Heard = w.Seen
		}
	}
	if b.Killed != nil {
		f.Killed = b.Killed()
	}
	return f, nil
}

// Check is one look. It returns what it did.
func (b *Backup) Check(ctx context.Context) (string, error) {
	f, err := b.Facts(ctx)
	if err != nil {
		return "", err
	}
	d := DecideBackup(f, b.Self, b.Home, b.Params)
	if !d.Stop {
		b.lastWould, b.spared = "", ""
		return d.Why, nil
	}
	copies, err := b.Copies(ctx)
	if err != nil {
		return "", fmt.Errorf("looking for the copies running here: %w", err)
	}
	names := make([]string, len(copies))
	for i, c := range copies {
		names[i] = c.String()
	}
	sort.Strings(names)
	list := strings.Join(names, ", ")
	if list == "" {
		list = "no copy (none runs)"
	}
	if why := ask(ctx, b.Ask, f.Owner); why != "" {
		if b.lastWould = ""; why != b.spared {
			b.spared = why
			b.logf("fence: group %s: %s: %s", b.Group, d.Why, why)
			b.record(ctx, "fence", "left "+list+" and the marker as they are: "+why)
		}
		return why, nil
	}
	b.spared = ""
	mode := b.Mode
	if mode == "" {
		mode = ModeDryRun
	}
	if mode != ModeOn {
		if b.lastWould != list {
			b.lastWould = list
			b.logf("fence: group %s: %s; it would stop %s and mark this host's marker superseded (dry run)", b.Group, d.Why, list)
			b.record(ctx, "fence", "would stop "+list+" and mark the marker superseded (dry run): "+d.Why)
		}
		return "dry run: would stop " + list, nil
	}
	if len(copies) > 0 {
		if err := b.Stop(ctx, copies); err != nil {
			b.record(ctx, "fence", "stopping "+list+" failed (tried again at the next look): "+err.Error())
			return "", fmt.Errorf("stopping %s: %w", list, err)
		}
	}
	if err := executor.Supersede(b.Marker, f.Owner, f.Now); err != nil {
		b.record(ctx, "fence", "marking the marker superseded failed (tried again at the next look): "+err.Error())
		return "", fmt.Errorf("marking %s superseded: %w", b.Marker, err)
	}
	// a promotion of this host's that a crash left running would be resumed by the next one: it is a person's now
	failed, resolve := "", ""
	if pl, err := b.DB.RunningPlan(ctx, b.Group); err == nil && pl != nil && pl.Kind == "promote" {
		if err := b.DB.UpdatePlan(ctx, pl.ID, pl.Done, state.PlanFailed, "superseded by "+f.Owner+"'s promotion: a person reconciles", f.Now); err == nil {
			failed = "; its promotion plan " + pl.ID + " that a crash left running is marked failed"
			resolve = fmt.Sprintf(", and run `hermes failover resolve %s` there (until then it promotes nothing)", pl.ID)
		}
	}
	b.logf("fence: group %s: %s: stopped %s and marked this host's marker superseded%s", b.Group, d.Why, list, failed)
	b.record(ctx, "fence", "stopped "+list+", marker superseded: "+d.Why+failed)
	if b.Notify != nil {
		b.Notify(Note{Title: fmt.Sprintf("%s's promotion of group %s was superseded by %s's", b.Self, b.Group, f.Owner),
			Body: fmt.Sprintf("Both %s and %s promoted group %s (%s could not be heard when %s did). %s's is newer and serves. %s stopped %s and "+
				"marked its marker superseded%s. Writes made on %s since its promotion are only there: reconcile them, then remove %s on %s%s.",
				b.Self, f.Owner, b.Group, b.Self, f.Owner, f.Owner, b.Self, list, failed, b.Self, b.Marker, b.Self, resolve)})
	}
	return "stopped " + list + ", marker superseded", nil
}

// Run looks every Every until ctx ends.
func (b *Backup) Run(ctx context.Context) {
	failing := ""
	for {
		_, err := b.Check(ctx)
		switch {
		case err != nil && err.Error() != failing:
			failing = err.Error()
			b.logf("fence: group %s: %v", b.Group, err)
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
