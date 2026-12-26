// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package fence

import (
	"context"
	"errors"
	"fmt"
)

// A fence decides from what this host last heard, which can be two minutes old: long enough for a move to be undone and the home's copies to be
// started again, the only good ones by then. Nothing starts what a fence stops, so the host said to hold the group is asked once more, right
// before the stop.

// Copies is what the host that is said to hold the group says of its own copies.
type Copies int

const (
	CopiesUnsaid  Copies = iota // it does not say: its Docker did not answer, or its Hermes is older than the question
	CopiesRun                   // at least one runs
	CopiesStopped               // none runs
)

// Said is what the host that is said to hold the group answers now: whether its promoted marker is there (and not superseded), and its copies.
type Said struct {
	Marker bool
	Copies Copies
}

// Spare is why the copies here must not be stopped after all, "" when they are to be: a pure function, used by the daemon and the simulator.
//
//   - No answer: nothing is stopped, and the next look asks again. A home that cannot reach the other host is the owner by default, and the
//     self-fence's when it is cut off.
//   - No marker there: the promotion is over or undone, and the copies here may be the only good ones.
//   - Its copies do not run: there is no second writer, and stopping these could leave none.
//   - The marker is there and its copies are not spoken of: they are taken to run. The marker, asked now, is what says that the copies here are
//     stale; to leave them running on this doubt would allow two writers, for as long as that host runs an older Hermes.
func Spare(owner string, s Said, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("%s cannot be asked whether it still holds the group (%v): nothing is stopped", owner, err)
	case !s.Marker:
		return owner + " says that it does not hold the group: nothing is stopped"
	case s.Copies == CopiesStopped:
		return owner + " has the group's marker, but none of its copies runs: nothing is stopped"
	}
	return ""
}

func ask(ctx context.Context, f func(context.Context, string) (Said, error), owner string) string {
	if f == nil {
		return Spare(owner, Said{}, errors.New("no way to ask"))
	}
	s, err := f(ctx, owner)
	return Spare(owner, s, err)
}
