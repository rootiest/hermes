// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package digest

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// MaxBody keeps the digest inside what one notification may carry (16 KB), with room for the line that says what was left out.
const MaxBody = 15000

// rolledBack is how the update task marks an item it rolled back (cmd/hermes, updRolledBack).
const rolledBack = "rolled-back"

// Finding is one current finding the digest shows as news: an update a check holds or a newer version outside the range (the update task's
// update-available findings), or an icon that needs attention.
type Finding struct {
	Host, Service, Code, Message string
}

// Heading is what the digest is called, at the top of its email (the subject is shorter, to fit one line on a phone).
const Heading = "Hermes Weekly Digest"

// Input is everything one digest is made of.
type Input struct {
	Now         time.Time
	Hosts       []string       // every host of the manifest, in order
	Histories   []*History     // what each host that answered recorded
	Unreachable []string       // hosts that could not be asked
	Updates     []Finding      // held and newer (code update-available)
	Icons       []Finding      // icon findings (what icon-digest sends where it still runs)
	Tags        map[string]Tag // what the owner said of issues, by IssueID
}

// Line is one line of the digest, in its section.
type Line struct {
	Section string
	Host    string
	Text    string
	// An issue's own: its ID, state and severity (empty for news).
	ID, State, Severity string
}

// Report is the rendered digest.
type Report struct {
	Clean     bool
	Title     string // the subject: the date and the counts first, so a cut-off subject still says how the week was
	Summary   string // the counts in words
	Date      string
	Body      string
	Lines     []Line
	PushTitle string // the short push that goes with a week that was not clean
	PushBody  string
}

// Sections, in the order the digest shows them.
const (
	SecNow     = "Needs attention now"
	SecIssues  = "Issues this week"
	SecUpdates = "Updates"
	SecHeld    = "Held and newer"
	SecIcons   = "Icons"
	SecDrills  = "Drills"
	SecLost    = "Notifications that did not arrive"
)

var sections = []string{SecNow, SecIssues, SecUpdates, SecHeld, SecIcons, SecDrills, SecLost}

// How a failover drill is recognised (internal/failover): its messages are titled "DRILL: ...", and its events follow the "drill" event that opened
// drill mode for the group. Drills raise alarms by design and do not make a week unclean.
const (
	drillTitle = "DRILL: "
	drillOpens = "drill mode: the checks see"
)

// Render makes the digest. A week is clean when every host answered and nothing needs a person: no open problems, no warn or critical messages
// (drills aside), no failed task runs, nothing rolled back or failed in an update and no notification that did not arrive. Updates that went well,
// holds, newer versions and icons are news, not problems.
func Render(in Input) Report {
	var lines []Line
	add := func(sec, host, text string) { lines = append(lines, Line{Section: sec, Host: host, Text: text}) }
	issues, rollbacks, failures, lost, updated, fixed, ignored := 0, 0, 0, 0, 0, 0, 0
	// issue adds a line with its tag; only what is still broken is counted
	issue := func(count *int, sec, host, about, severity string, last time.Time, isFixed bool, text string) {
		id := IssueID(host, about)
		st := stateOf(in.Tags[id], severity, last, in.Now, isFixed)
		switch st {
		case Fixed:
			fixed++
		case Ignored:
			ignored++
		default:
			*count++
		}
		lines = append(lines, Line{Section: sec, Host: host, Text: "[" + st + "] " + text, ID: id, State: st, Severity: severity})
	}
	var since time.Time
	for _, h := range in.Histories {
		if since.IsZero() || h.Since.Before(since) {
			since = h.Since
		}
		for _, p := range h.Problems {
			issue(&issues, SecNow, h.Host, p, "warn", in.Now, false, p)
		}
		for _, t := range h.Held {
			add(SecHeld, h.Host, t)
		}
		failedBack := map[string]time.Time{} // when each failover group was last moved home again, completely
		for _, e := range h.Failover {
			if e.Kind == "failback" && e.Detail == "the failback plan is done" {
				failedBack[e.Group] = e.At
			}
		}
		// issues: warn and critical messages, grouped by key (or title), with how many times (a suppressed repeat is a message of its own in the log)
		type group struct {
			n           int
			first, last time.Time
			sev, title  string
			drill, told bool
			fixed       bool
		}
		groups := map[string]*group{}
		var order []string
		updateBad := false // the update runs already say what went wrong: their alert is shown, not counted again
		for _, r := range h.Runs {
			updateBad = updateBad || failedItems(r)
		}
		for _, n := range h.Notifications {
			if n.Status == state.NotifyFailed || n.Status == state.NotifyExpired || n.Status == state.NotifyQueued {
				add(SecLost, h.Host, fmt.Sprintf("%s %s: %s (%s)", n.Created.Format("Mon 15:04"), n.Severity, label(n.Title, n.Key), n.Status))
				lost++
			}
			if n.Severity != "warn" && n.Severity != "critical" || strings.HasSuffix(n.Source, "/digest") || strings.HasSuffix(n.Source, "/release") {
				continue // the digest's own push must not make the next week unclean, and a request to approve a deploy is a question, not an issue
			}
			k := n.Key
			if k == "" {
				k = n.Title
			}
			g := groups[k]
			if g == nil {
				g = &group{first: n.Created, title: label(n.Title, n.Key), drill: strings.HasPrefix(n.Title, drillTitle),
					told: updateBad && strings.HasSuffix(n.Source, "/update")}
				groups[k] = g
				order = append(order, k)
			}
			g.n++
			g.last, g.sev, g.fixed = n.Created, maxSev(g.sev, n.Severity), n.Fixed && (g.n == 1 || g.fixed) // two with one title can tell of different things
		}
		for _, k := range order {
			g := groups[k]
			text := g.sev + ": " + g.title
			if g.drill {
				text = strings.TrimPrefix(g.title, drillTitle)
			}
			if g.n > 1 {
				text += fmt.Sprintf(" (%d times, %s to %s)", g.n, g.first.Format("Mon 15:04"), g.last.Format("Mon 15:04"))
			} else {
				text += " (" + g.first.Format("Mon 15:04") + ")"
			}
			switch { // only an issue is listed as one
			case g.drill:
				add(SecDrills, h.Host, text)
			case g.told:
				add(SecUpdates, h.Host, text)
			default:
				issue(&issues, SecIssues, h.Host, k, g.sev, g.last, g.fixed, text)
			}
		}
		drilling := map[string]bool{}
		for _, e := range h.Failover {
			if e.Kind == "drill" {
				if strings.HasPrefix(e.Detail, drillOpens) {
					drilling[e.Group] = true
				} else if strings.HasPrefix(e.Detail, "drill mode expired") || strings.HasPrefix(e.Detail, "drill mode ended") {
					drilling[e.Group] = false
				}
				continue
			}
			text := fmt.Sprintf("failover group %s, %s: %s (%s)", e.Group, e.Kind, oneLine(e.Detail), e.At.Format("Mon 15:04"))
			if drilling[e.Group] {
				add(SecDrills, h.Host, text)
				continue
			}
			issue(&issues, SecIssues, h.Host, "failover "+e.Group+" "+e.Kind, "critical", e.At, !e.At.After(failedBack[e.Group]), text)
		}
		doneAt := map[string]time.Time{} // when each service was last updated: an earlier failure is fixed by it
		for _, r := range h.Runs {
			for _, it := range r.Items {
				if r.Task == ItemsTask && r.Applied && it.Outcome == state.ItemDone && r.Started.After(doneAt[it.ID]) {
					doneAt[it.ID] = r.Started
				}
			}
		}
		done := map[string]int{} // a moving tag is updated again and again to "a new image": one line, with how many times
		var doneOrder []string
		for _, r := range h.Runs {
			if r.Status != state.StatusOK && r.Status != state.StatusInterrupted && !failedItems(r) { // a clean stop of Hermes is not an issue (hermes #366)
				issue(&issues, SecIssues, h.Host, "task "+r.Task, "warn", r.Started, slices.Contains(h.Healthy, r.Task),
					fmt.Sprintf("task %s %s: %s (%s)", r.Task, r.Status, oneLine(first(r.Error, r.Summary)), r.Started.Format("Mon 15:04")))
			}
			if r.Task != ItemsTask || !r.Applied {
				continue
			}
			for _, it := range r.Items {
				switch {
				case it.Outcome == state.ItemDone:
					text := fmt.Sprintf("updated %s: %s", it.ID, it.Reason)
					if done[text] == 0 {
						doneOrder = append(doneOrder, text)
					}
					done[text]++
					updated++
				case it.Outcome != state.ItemFailed:
					// skipped (not updated now) or still planned: not news
				case strings.HasPrefix(it.Error, rolledBack):
					issue(&rollbacks, SecUpdates, h.Host, "update "+it.ID, "warn", r.Started, doneAt[it.ID].After(r.Started), fmt.Sprintf("ROLLED BACK %s: %s: %s", it.ID, it.Reason, strings.TrimPrefix(strings.TrimPrefix(it.Error, rolledBack), ": ")))
				default:
					issue(&failures, SecUpdates, h.Host, "update "+it.ID, "warn", r.Started, doneAt[it.ID].After(r.Started), fmt.Sprintf("FAILED %s: %s: %s", it.ID, it.Reason, it.Error))
				}
			}
		}
		for _, text := range doneOrder {
			if n := done[text]; n > 1 {
				add(SecUpdates, h.Host, fmt.Sprintf("%s (%d times)", text, n))
			} else {
				add(SecUpdates, h.Host, text)
			}
		}
		if h.Clipped {
			add(SecIssues, h.Host, fmt.Sprintf("history before %s is no longer kept: this host's earlier days are not in this digest", h.Since.Format("Mon 2 Jan")))
		}
	}
	for _, f := range in.Updates {
		add(SecHeld, f.Host, fmt.Sprintf("%s: %s", f.Service, f.Message))
	}
	for _, f := range in.Icons {
		add(SecIcons, f.Host, fmt.Sprintf("%s: %s", f.Service, f.Message))
	}
	unreachable := append([]string(nil), in.Unreachable...)
	sort.Strings(unreachable)

	clean := len(unreachable) == 0 && issues == 0 && rollbacks == 0 && failures == 0 && lost == 0
	var counts []string
	for _, c := range []struct {
		n           int
		one, plural string
	}{{issues, "issue", "issues"}, {rollbacks, "rollback", "rollbacks"}, {failures, "failed update", "failed updates"},
		{lost, "lost notification", "lost notifications"}, {len(unreachable), "host not reached", "hosts not reached"}} {
		switch {
		case c.n == 1:
			counts = append(counts, "1 "+c.one)
		case c.n > 1:
			counts = append(counts, fmt.Sprintf("%d %s", c.n, c.plural))
		}
	}
	verdict := "all clean"
	if !clean {
		verdict = strings.Join(counts, ", ")
	}
	date := in.Now.Format("2006-01-02")
	var glance []string
	for _, c := range []struct {
		n    int
		sign string
	}{{issues + lost + len(unreachable), "⚠"}, {rollbacks, "↺"}, {failures, "✗"}, {updated, "⟳"}} {
		if c.n > 0 {
			glance = append(glance, fmt.Sprintf("%d%s", c.n, c.sign))
		}
	}
	if clean {
		glance = append([]string{"✓"}, glance...)
	}
	var settled []string // not counted above, said in the summary
	if fixed > 0 {
		settled = append(settled, fmt.Sprintf("%d fixed", fixed))
	}
	if ignored > 0 {
		settled = append(settled, fmt.Sprintf("%d ignored", ignored))
	}
	rep := Report{Clean: clean, Date: date, Summary: strings.Join(counts, " · "), Lines: lines,
		Title: fmt.Sprintf("%s (%s) - Summary", date, strings.Join(glance, "|"))}
	if clean {
		rep.Summary = "All clean"
	}
	rep.Summary = strings.Join(append([]string{rep.Summary}, settled...), " · ")

	var b strings.Builder
	if since.IsZero() {
		since = in.Now.Add(-7 * 24 * time.Hour)
	}
	fmt.Fprintf(&b, "**Summary**\n- Period: %s to %s\n", since.Format("Mon 2 Jan 15:04 MST"), in.Now.Format("Mon 2 Jan 15:04 MST"))
	var asked []string
	for _, h := range in.Histories {
		asked = append(asked, h.Host)
	}
	fmt.Fprintf(&b, "- Hosts: %s\n", strings.Join(asked, ", "))
	if len(unreachable) > 0 {
		fmt.Fprintf(&b, "- Could not ask: %s (their week is in the next digest)\n", strings.Join(unreachable, ", "))
	}
	fmt.Fprintf(&b, "- %s; %d updated\n", strings.Join(append([]string{verdictLine(clean, counts)}, settled...), ", "), updated)
	omitted := 0
	for _, sec := range sections {
		var in []Line
		for _, l := range lines {
			if l.Section == sec {
				in = append(in, l)
			}
		}
		if len(in) == 0 {
			continue
		}
		head := "\n**" + sec + "**\n"
		if b.Len()+len(head) > MaxBody {
			omitted += len(in)
			continue
		}
		b.WriteString(head)
		for _, l := range in {
			line := "- " + l.Host + ": " + l.Text + "\n"
			if b.Len()+len(line) > MaxBody {
				omitted++
				continue
			}
			b.WriteString(line)
		}
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "\n(%d more lines left out: the digest is at its size limit)\n", omitted)
	}
	rep.Body = strings.TrimRight(b.String(), "\n")
	if !clean {
		rep.PushTitle = "Weekly digest: " + verdict
		rep.PushBody = "The weekly Hermes digest is in your email and in the hermes-digest channel."
	}
	return rep
}

func verdictLine(clean bool, counts []string) string {
	if clean {
		return "All clean"
	}
	return strings.Join(counts, ", ")
}

// failedItems says whether an update run has items that failed or were rolled back: they are told one by one, not as a failed run.
func failedItems(r state.Run) bool {
	if r.Task != ItemsTask || !r.Applied {
		return false
	}
	for _, it := range r.Items {
		if it.Outcome == state.ItemFailed {
			return true
		}
	}
	return false
}

func label(title, key string) string {
	if t := oneLine(title); t != "" {
		return t
	}
	if key != "" {
		return key
	}
	return "(untitled)"
}

func first(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func maxSev(a, b string) string {
	if a == "critical" || b == "critical" {
		return "critical"
	}
	if a == "" {
		return b
	}
	return a
}
