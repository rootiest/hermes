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
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// taskNotice sends a notice through this host's notification engine; the daemon sets it once the engine is up (nil on the command line, where the
// update task's digest is only logged).
var taskNotice atomic.Pointer[func(ctx context.Context, severity, title, body string) error]

// updateFindings are the findings of the update task's last run (updateTask.drift); the daemon's catalog reads them (nil: no update task).
var updateFindings atomic.Pointer[func() []catalog.Drift]

// findingsTTL is how long the findings read from the last run are kept: the catalog asks on every scan.
const findingsTTL = time.Minute

// announcedKey is the state database key (the policy-state table) that holds what the update task's digests have already said.
const announcedKey = "task:update:announced"

// advisoryPrefix starts the key of a security advisory's line.
const advisoryPrefix = "advisory:"

// maxUpdateDigest keeps the digest well inside ntfy's 4 KB limit.
const maxUpdateDigest = 3500

// updateTask is the scheduled update (hermes #278; docs/tasks.md, "update"): its plan is `hermes update --dry-run all` (the services this host
// updates: its own, and the groups it is the home of), its apply `hermes update all`, one service at a time with the same checks, archive, health
// judgement, rollback and standby follow. After every scheduled run, dry or not, it sends one digest: what was applied, rolled back or failed,
// and, said once each, what it would update (dry run), what a check holds, and the newer versions outside the range.
type updateTask struct {
	run  func(ctx context.Context, apply bool, stdout, stderr io.Writer) int // localUpdate.run of "all"
	db   *state.DB
	self string
	send func(ctx context.Context, severity, title, body string) error // nil: the digest is only logged
	logf func(string, ...any)
	now  func() time.Time
	// quiet tells only what needs a person (rolled back, failed) while the weekly digest is on somewhere (docs/digest.md): the rest is in the digest
	quiet  bool
	planR  *updateReport // what the last Plan saw
	applyR *updateReport // what the last Apply did (nil after a dry run)

	mu         sync.Mutex
	findings   []catalog.Drift // the last run's (drift), read at most once per findingsTTL
	findingsAt time.Time
}

// newUpdateTask is the update task over the real update command.
func newUpdateTask(m *manifest.Manifest, self, home string, db *state.DB, logf func(string, ...any)) *updateTask {
	l := realLocalUpdate(m, self, home, db)
	t := &updateTask{db: db, self: self, logf: logf, now: time.Now, quiet: digestOn(m),
		run: func(ctx context.Context, apply bool, stdout, stderr io.Writer) int {
			return l.run(ctx, "all", apply, false, stdout, stderr)
		},
		send: func(ctx context.Context, severity, title, body string) error {
			f := taskNotice.Load()
			if f == nil {
				return errNoNotifier
			}
			return (*f)(ctx, severity, title, body)
		}}
	d := t.drift
	updateFindings.Store(&d)
	return t
}

// drift is one info finding, update-available, per service the update task's last run would update and did not (a dry run's plan, or one it
// skipped, rolled back or failed), read from the run's record so that a restart keeps it. It replaces the homes' daily report-only watch: the
// task is the one place that asks the registry on a schedule.
func (t *updateTask) drift() []catalog.Drift {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.findingsAt.IsZero() || t.now().Sub(t.findingsAt) >= findingsTTL {
		t.findings, t.findingsAt = t.readFindings(), t.now()
	}
	return t.findings
}

func (t *updateTask) readFindings() []catalog.Drift {
	if t.db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	last, err := t.db.Last(ctx, t.Name())
	if err != nil || last == nil {
		return nil
	}
	run, err := t.db.Run(ctx, last.ID)
	if err != nil || run == nil {
		return nil
	}
	var out []catalog.Drift
	for _, it := range run.Items {
		if it.Outcome == state.ItemDone {
			continue
		}
		msg := it.Reason + ": the update task would take it (" + run.Started.UTC().Format("2006-01-02 15:04") + " UTC; `hermes update --dry-run all` shows the plan)"
		if it.Error != "" {
			msg = it.Reason + ": not updated: " + it.Error
		}
		service, _, _ := strings.Cut(it.ID, "/")
		out = append(out, catalog.Drift{Severity: catalog.Info, Code: "update-available", Service: service, Message: msg})
	}
	return out
}

var errNoNotifier = errors.New("this process has no notification engine")

func (*updateTask) Name() string { return "update" }

// updateGrace is how long a stopping Hermes waits for the service update in progress to end (tasks.Finisher). It covers a typical update with its
// archive and health wait, not a service's whole budget: one still going after it is carried on by the next run (the pending record). It must stay
// inside TimeoutStopSec in deploy/hermes.service.
const updateGrace = 15 * time.Minute

// Grace makes the update task a tasks.Finisher: a restart lets the service in progress finish its update instead of cutting it off.
func (*updateTask) Grace() time.Duration { return updateGrace }

// Plan is the dry run of `hermes update all`: one item per service it would update.
func (t *updateTask) Plan(ctx context.Context) (tasks.Plan, error) {
	rep := &updateReport{}
	var errb bytes.Buffer
	if code := t.run(withReport(ctx, rep), false, io.Discard, &errb); code != 0 {
		return tasks.Plan{}, fmt.Errorf("planning: %s", strings.Join(strings.Fields(errb.String()), " "))
	}
	t.planR, t.applyR = rep, nil
	var p tasks.Plan
	held, newer, bare := 0, 0, 0
	resumed := map[string]bool{}
	for _, u := range rep.Interrupted { // carried on first, so they are items even when nothing else has an update
		for _, it := range u.Pending.all() {
			resumed[itemLabel(it)] = true
			p.Items = append(p.Items, tasks.Item{Kind: "update", ID: itemLabel(it), Reason: "carries on the interrupted " + u.Pending.what() + ": " + updateWhat(u.Group, it)})
		}
	}
	for _, g := range slices.Sorted(maps.Keys(rep.Unfollowed)) { // asked again first, so they are items too
		for _, u := range rep.Unfollowed[g] {
			if id := itemLabel(u.Item); !resumed[id] {
				resumed[id] = true
				p.Items = append(p.Items, tasks.Item{Kind: "update", ID: id, Reason: "asks " + strings.Join(u.Backups, " and ") + " again to follow: " + updateWhat(g, u.Item)})
			}
		}
	}
	for _, hp := range rep.Plans {
		bare += len(notKept(hp.Items))
		for _, it := range hp.Items {
			newer += len(it.Newer)
			switch {
			case it.Action == update.HomeUpdate && resumed[itemLabel(it)]:
			case it.Action == update.HomeUpdate:
				p.Items = append(p.Items, tasks.Item{Kind: "update", ID: itemLabel(it), Reason: updateWhat(hp.Group, it)})
			case it.Candidate != "" && it.InRange && it.Action != update.HomeCurrent && it.Action != update.HomePair:
				held++ // a copy of a pair another host updates is that host's to report (hermes #310)
			}
		}
	}
	var note []string
	if held > 0 {
		note = append(note, fmt.Sprintf("%d held by a check", held))
	}
	if newer > 0 {
		note = append(note, fmt.Sprintf("%d newer versions not taken", newer))
	}
	if bare > 0 {
		note = append(note, fmt.Sprintf("%d services with data an update keeps no copy of", bare))
	}
	note = append(note, rep.Notes...)
	p.Note = strings.Join(note, "; ")
	return p, nil
}

// updateWhat is one service's update as the plan and the digest say it: "26.11.0 -> 26.11.2 (group a)", or the image within its tag.
func updateWhat(group string, it update.HomeItem) string {
	s := versionShown(it)
	if it.Candidate == "" || it.Candidate == it.Current {
		s = "a new image for " + shortRef(it.Ref)
	}
	if group != "" {
		s += " (group " + group + ")"
	}
	if len(it.Pair) > 1 {
		s += " (pair: " + strings.Join(it.Pair, ", then ") + ")"
	}
	return s
}

// Apply runs `hermes update all` and says how each planned service ended. The run stops at the first service that does not end well, as the
// command does: the services after it are skipped, with why.
func (t *updateTask) Apply(ctx context.Context, p tasks.Plan) ([]tasks.Outcome, error) {
	rep := &updateReport{}
	// not canceled by the task's timeout: a service's update stopped between its steps would be undone on a canceled context, which fails, and
	// leave a plan that needs a person. Each service is bounded by its own budget; a run past the timeout is recorded as one, and carries on.
	// Nor by Hermes stopping (a restart, a deploy: hermes #366): ctx canceled, not timed out, means stop before the next service, and the runner
	// waits for the one in progress (Grace).
	stop := func() bool { return errors.Is(ctx.Err(), context.Canceled) }
	t.run(withStop(withReport(context.WithoutCancel(ctx), rep), stop), true, io.Discard, io.Discard)
	t.applyR = rep
	ended := map[string]updateOutcome{}
	for _, o := range rep.Outcomes {
		ended[itemLabel(o.Item)] = o
	}
	replanned := map[string]update.HomeItem{}
	for _, hp := range rep.Plans {
		for _, it := range hp.Items {
			replanned[itemLabel(it)] = it
		}
	}
	out := make([]tasks.Outcome, len(p.Items))
	for i, item := range p.Items {
		o, ok := ended[item.ID]
		switch {
		case ok && o.Result == updApplied:
			out[i] = tasks.Outcome{State: state.ItemDone}
		case ok && o.Result == updRefused:
			out[i] = tasks.Outcome{State: state.ItemSkipped, Err: "refused: " + o.Detail}
		case ok:
			out[i] = tasks.Outcome{State: state.ItemFailed, Err: o.Result + ": " + o.Detail}
		default:
			why := "not reached: the run stopped at an earlier service"
			if it, seen := replanned[item.ID]; seen && it.Action != update.HomeUpdate {
				why = "no longer an update when applied: " + strings.ToUpper(it.Action) + " " + it.Detail
			} else if len(rep.Notes) > 0 {
				why = "not reached: " + strings.Join(rep.Notes, "; ")
			}
			out[i] = tasks.Outcome{State: state.ItemSkipped, Err: why}
		}
	}
	return out, nil
}

// digestLine is one line of the digest; key, when set, is what makes it said once (announced).
type digestLine struct {
	section, text, key string
	item               string // a security advisory's image
}

// The digest's sections, in the order it shows them.
var digestSections = []string{secAdvisories, "Rolled back", "Failed, needs a person", "Updated", "Would update (dry run)", "Not updated now", "Held by a check",
	secNotKept, "Newer versions outside the range", secUnchecked}

// secAdvisories is the section of the security advisories that cover a version that runs: told at once, whatever the weekly digest does. secUnchecked
// is the section of the services whose advisories or releases could not be judged, so that a gap in the check is not read as "nothing found".
const (
	secAdvisories = "Security advisories, update these soon"
	secUnchecked  = "Not checked for security fixes"
)

// secNotKept is the section of the services whose data an update keeps no copy of: said before one of them has to be rolled back.
const secNotKept = "No copy kept of some data"

// Report sends the digest of a scheduled run (a run by hand prints its own plan). The lines said once each are remembered only once the digest
// went out, so a digest that could not be sent says them again next time.
func (t *updateTask) Report(ctx context.Context, run state.Run) {
	if run.Manual {
		return
	}
	announced := t.announced(ctx)
	lines, seen := t.digestLines(run)
	t.saveHeld(ctx, lines)
	notices := t.securityNotices(ctx, run)
	defer func() { t.saveSecurityNotices(ctx, notices) }()
	var fresh []digestLine
	for _, l := range lines {
		if t.quiet && l.section != secAdvisories && l.section != "Rolled back" && l.section != "Failed, needs a person" {
			continue // the weekly digest tells it
		}
		if l.key == "" || !announced[l.key] {
			fresh = append(fresh, l)
		}
	}
	keep := map[string]bool{}
	for k := range seen {
		if announced[k] {
			keep[k] = true // still true and already said: it stays said (a key no longer seen is forgotten, and said again if it comes back)
		}
	}
	if len(fresh) == 0 {
		t.saveAnnounced(ctx, keep)
		return
	}
	severity, title := t.digestHead(run, fresh)
	body := digestText(fresh)
	from := t.now()
	if err := t.send(ctx, severity, title, body); err != nil {
		if t.logf != nil {
			t.logf("task update: the digest was not sent (%v): %s: %s", err, title, strings.ReplaceAll(body, "\n", " | "))
		}
		return
	}
	if n, ok := securityNotice(title, from, t.now(), fresh); ok {
		notices = append(notices, n)
	}
	for _, l := range fresh {
		if l.key != "" {
			keep[l.key] = true
		}
	}
	t.saveAnnounced(ctx, keep)
}

// digestLines are everything the run has to say, and the keys of the said-once lines that are true now.
func (t *updateTask) digestLines(run state.Run) ([]digestLine, map[string]bool) {
	var out []digestLine
	seen := map[string]bool{}
	once := func(section, key, text string) {
		seen[key] = true
		out = append(out, digestLine{section: section, text: text, key: key})
	}
	if run.Status != state.StatusOK && run.Status != state.StatusInterrupted && len(run.Items) == 0 {
		out = append(out, digestLine{section: "Failed, needs a person", text: "the update task " + run.Status + ": " + run.Error})
	}
	what := map[string]string{}
	for _, it := range run.Items {
		what[it.ID] = it.Reason
	}
	for _, it := range run.Items {
		switch {
		case !run.Applied:
			once("Would update (dry run)", "would:"+it.ID+":"+it.Reason, it.ID+": "+it.Reason)
		case it.Outcome == state.ItemDone:
			out = append(out, digestLine{section: "Updated", text: it.ID + ": " + it.Reason})
		case it.Outcome == state.ItemSkipped:
			out = append(out, digestLine{section: "Not updated now", text: it.ID + ": " + it.Reason + ": " + it.Error})
		case strings.HasPrefix(it.Error, updRolledBack):
			out = append(out, digestLine{section: "Rolled back", text: it.ID + ": " + it.Reason + ": " + strings.TrimPrefix(it.Error, updRolledBack+": ")})
		default:
			out = append(out, digestLine{section: "Failed, needs a person", text: it.ID + ": " + it.Reason + ": " + it.Error})
		}
	}
	if t.planR == nil {
		return out, seen
	}
	// a follow that failed after the home's update: the run's item says applied, the report says why it is not
	if t.applyR != nil {
		for _, o := range t.applyR.Outcomes {
			if o.Result == updFailed && strings.Contains(o.Detail, "did not follow") {
				if _, planned := what[itemLabel(o.Item)]; planned {
					out = append(out, digestLine{section: "Failed, needs a person", text: itemLabel(o.Item) + ": " + o.Detail})
				}
			}
		}
	}
	for _, hp := range t.planR.Plans {
		for _, l := range securityLines(hp.Items) {
			once(secAdvisories, advisoryPrefix+l.key, l.text)
			out[len(out)-1].item = l.item
		}
		for _, l := range notKept(hp.Items) {
			once(secNotKept, "notkept:"+l.service+":"+l.paths, fmt.Sprintf("%s: an update keeps no copy of %s, so a rollback could not put it back", l.service, l.paths))
		}
		for _, it := range hp.Items {
			label := itemLabel(it)
			if it.Unchecked != "" && it.Action != update.HomePair {
				once(secUnchecked, "unchecked:"+label+":"+it.Unchecked, label+": "+it.Unchecked)
			}
			if it.Action != update.HomeUpdate && it.Action != update.HomeCurrent && it.Action != update.HomePair && it.Candidate != "" && it.InRange {
				once("Held by a check", "held:"+label+":"+it.Candidate+":"+it.Action,
					fmt.Sprintf("%s: %s, %s: %s", label, updateWhat(hp.Group, it), strings.ToUpper(it.Action), it.Detail))
			}
			for _, n := range it.Newer {
				if strings.HasPrefix(n.Why, "in range, not taken") {
					continue // the check that held it is said above
				}
				text := fmt.Sprintf("%s: %s (%s): %s", label, n.Version, n.Level, newerWhy(n))
				if n.Notes != "" {
					text += " " + n.Notes
				}
				once("Newer versions outside the range", "newer:"+label+":"+n.Version, text)
			}
		}
	}
	return out, seen
}

// digestHead is the digest's severity and title: warn when something was rolled back or failed, notice when something was updated, info else.
func (t *updateTask) digestHead(run state.Run, lines []digestLine) (string, string) {
	count := map[string]int{}
	for _, l := range lines {
		count[l.section]++
	}
	severity := string(manifest.SeverityInfo)
	switch {
	case count[secAdvisories] > 0 || count["Rolled back"] > 0 || count["Failed, needs a person"] > 0:
		severity = string(manifest.SeverityWarn)
	case count["Updated"] > 0:
		severity = string(manifest.SeverityNotice)
	}
	var parts []string
	for _, c := range []struct{ section, what string }{{secAdvisories, "to update for security"}, {"Updated", "updated"}, {"Rolled back", "rolled back"}, {"Failed, needs a person", "failed"},
		{"Would update (dry run)", "would update"}, {"Held by a check", "held"}, {secNotKept, "without a copy of all data"}, {"Newer versions outside the range", "newer"}, {secUnchecked, "not checked for security fixes"}} {
		if n := count[c.section]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, c.what))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%d not updated now", count["Not updated now"]))
	}
	return severity, fmt.Sprintf("Updates on %s: %s", t.self, strings.Join(parts, ", "))
}

// digestText lays the lines out by section and stops before the message gets too long.
func digestText(lines []digestLine) string {
	var b strings.Builder
	shown := 0
	for _, sec := range digestSections {
		var in []string
		for _, l := range lines {
			if l.section == sec {
				in = append(in, l.text)
			}
		}
		if len(in) == 0 {
			continue
		}
		sort.Strings(in)
		if b.Len()+len(sec)+2 > maxUpdateDigest {
			break
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(sec + ":\n")
		for _, l := range in {
			line := "- " + l + "\n"
			if b.Len()+len(line) > maxUpdateDigest {
				break
			}
			b.WriteString(line)
			shown++
		}
	}
	if shown < len(lines) {
		fmt.Fprintf(&b, "... and %d more (hermes update --dry-run all)\n", len(lines)-shown)
	}
	return strings.TrimRight(b.String(), "\n")
}

// saveHeld keeps what a check holds, the data an update keeps no copy of and the newer versions for the weekly digest (digest.History.Held). A run that could not plan keeps the last ones.
func (t *updateTask) saveHeld(ctx context.Context, lines []digestLine) {
	if t.db == nil || t.planR == nil {
		return
	}
	held := []string{}
	for _, l := range lines {
		if l.section == secAdvisories || l.section == secUnchecked || l.section == "Held by a check" || l.section == secNotKept || l.section == "Newer versions outside the range" {
			held = append(held, l.text)
		}
	}
	b, _ := json.Marshal(held)
	if err := t.db.SaveShadow(ctx, digest.HeldKey, b, t.now()); err != nil && t.logf != nil {
		t.logf("task update: keeping the held updates for the digest: %v", err)
	}
}

// securityNotice is the record of a digest just sent, when security advisories are all that made it a warning: one that also tells of a failed
// or rolled back update is not fixed by a version.
func securityNotice(title string, from, to time.Time, lines []digestLine) (digest.SecurityNotice, bool) {
	// the message's own time lies between the two; the state database keeps whole seconds
	n := digest.SecurityNotice{Title: title, From: from.Truncate(time.Second), To: to.Add(time.Second), Open: map[string]string{}}
	for _, l := range lines {
		switch l.section {
		case secAdvisories:
			n.Open[strings.TrimPrefix(l.key, advisoryPrefix)] = l.item
		case "Rolled back", "Failed, needs a person":
			return n, false
		}
	}
	return n, len(n.Open) > 0
}

// securityNotices are the notices sent so far, without the advisories that this run saw no longer apply. Only an image the run could judge
// closes one: an advisory stays open when the run made no plan, when its image was not in it or could not be checked, and when the update that
// fixes it did not go through.
func (t *updateTask) securityNotices(ctx context.Context, run state.Run) []digest.SecurityNotice {
	if t.db == nil {
		return nil
	}
	b, _, err := t.db.LoadShadow(ctx, digest.AdvisoriesKey)
	if err != nil {
		if t.logf != nil {
			t.logf("task update: reading the security notices: %v", err)
		}
		return nil
	}
	var all, out []digest.SecurityNotice
	if b != nil {
		_ = json.Unmarshal(b, &all)
	}
	judged, open := map[string]bool{}, map[string]bool{}
	if t.planR != nil {
		done := map[string]bool{}
		for _, it := range run.Items {
			done[it.ID] = run.Applied && it.Outcome == state.ItemDone
		}
		for _, hp := range t.planR.Plans {
			for _, it := range hp.Items {
				if it.Action == update.HomePair {
					continue // another host judges it
				}
				label := itemLabel(it)
				was, seen := judged[label]
				judged[label] = (was || !seen) && it.Unchecked == "" && it.Action != update.HomeUnknown
				for _, l := range securityLines([]update.HomeItem{it}) {
					open[l.key] = true
				}
				for _, a := range it.Advisories {
					if a.Taken && !a.Settled() && !done[label] {
						open[it.Service+":"+a.ID] = true
					}
				}
			}
		}
	}
	for _, n := range all {
		if n.To.Before(t.now().Add(-digest.MaxWindow)) {
			continue // no history reaches back to it
		}
		for key, item := range n.Open {
			if judged[item] && !open[key] {
				delete(n.Open, key)
			}
		}
		out = append(out, n)
	}
	return out
}

func (t *updateTask) saveSecurityNotices(ctx context.Context, notices []digest.SecurityNotice) {
	if t.db == nil || notices == nil {
		return // none, or they could not be read: what is stored stays
	}
	b, _ := json.Marshal(notices)
	if err := t.db.SaveShadow(ctx, digest.AdvisoriesKey, b, t.now()); err != nil && t.logf != nil {
		t.logf("task update: keeping the security notices: %v", err)
	}
}

func (t *updateTask) announced(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	if t.db == nil {
		return out
	}
	b, _, err := t.db.LoadShadow(ctx, announcedKey)
	if err != nil || b == nil {
		return out
	}
	var keys []string
	if json.Unmarshal(b, &keys) == nil {
		for _, k := range keys {
			out[k] = true
		}
	}
	return out
}

func (t *updateTask) saveAnnounced(ctx context.Context, keys map[string]bool) {
	if t.db == nil {
		return
	}
	var list []string
	for k := range keys {
		list = append(list, k)
	}
	slices.Sort(list)
	b, _ := json.Marshal(list)
	if err := t.db.SaveShadow(ctx, announcedKey, b, t.now()); err != nil && t.logf != nil {
		t.logf("task update: remembering what the digest said: %v", err)
	}
}
