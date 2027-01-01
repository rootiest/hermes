// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

// maintNow is the clock of the maintenance commands (a variable for the tests).
var maintNow = time.Now

// useMaintenance has an engine hold its messages while this host's maintenance window is open (docs/maintenance.md). The file is read at each send, so a
// window opened or closed from the command line applies to a daemon that is already running.
func useMaintenance(e *notify.Engine) {
	path := defaultMaintenancePath()
	var (
		mu   sync.Mutex
		told string // the last problem reported, so a daemon with a bad file says so once and not at every send
	)
	e.Maintenance = func(now time.Time) maintenance.State {
		st, err := maintenance.Read(path, now)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			// fail open: an alert wrongly sent costs a glance, one wrongly held can cost an outage
			if err.Error() != told {
				told = err.Error()
				log.Printf("hermes: ignoring the maintenance file: %v", err)
			}
			return maintenance.State{}
		}
		told = ""
		return st
	}
}

const maintenanceUsage = `usage: hermes maintenance on <duration> [--from TIME] [--notice TEXT --to AUDIENCE [--severity LEVEL]] [--until-reboot [--complete TEXT [--for D]]] [reason...]
                                                  hold this host's notifications below critical for 1m to 24h (30m, 2h, 1d), and say so on the status page
                                                  --from: plan it, to open by itself at TIME; an open window is left as it is
       hermes maintenance cancel <number>         forget a planned window
       hermes maintenance done [--complete TEXT [--for D] [--to AUDIENCE]]
                                                  end the window now, say what it held, withdraw its notice, and post that the work is done
       hermes maintenance off                     the same as done
       hermes maintenance status [--json]         is a window open, until when, its notice, what it has held, and what is planned
       hermes maintenance history [-n N] [--json] the windows that have ended, why they were open and what they held
       hermes maintenance active                  exit status 0 while a window is open, 1 when not (for scripts)

A window is per host and ends by itself. Messages of severity critical, messages with buttons and messages another host relayed here are sent as usual.
TIME is 22:00 (the next one), "2026-12-31 22:00" (this host's time zone) or RFC 3339, at most 90 days ahead.
--notice posts TEXT on the status page for AUDIENCE (public, signed-in, groups) until the window ends; on again moves it to the new end. --severity: info, notice (the
default), warn, critical. --complete posts TEXT for --for (default 3h, at most 7d), to the notice's audience unless --to says otherwise. A host without the status page's
token has a host running the page do it. --until-reboot: once this host has rebooted and its /problems is empty, the daemon closes the window as done does, posting
--complete given to on. Flags come before the reason.
Flags: --state <file>  the state database (default ~/.local/share/hermes/state.db); --manifest, --secrets for the status page; docs/maintenance.md
`

// noticeFlags are what the status page is told about a window.
type noticeFlags struct {
	notice, to, severity, complete *string
	forD                           *time.Duration
	manifest, secrets              *string
	untilReboot                    *bool
}

func addNoticeFlags(fs *flag.FlagSet) noticeFlags {
	return noticeFlags{
		notice:      fs.String("notice", "", "on: post this on the status page until the window ends"),
		to:          fs.String("to", "", "who may read the notice or the completion: public, signed-in, or groups separated by commas"),
		severity:    fs.String("severity", manifest.SeverityNotice, "the notice's severity: info, notice, warn or critical"),
		complete:    fs.String("complete", "", "done: post this on the status page once the window is closed"),
		forD:        fs.Duration("for", defaultCompleteFor, "done: how long the completion stays up (at most 7d)"),
		manifest:    fs.String("manifest", "", "manifest file, for the status page (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)"),
		secrets:     fs.String("secrets", "", "secrets file, for the status page's token"),
		untilReboot: fs.Bool("until-reboot", false, "on: close the window by itself once this host has rebooted and its checks pass"),
	}
}

// defaultCompleteFor is how long "the work is done" stays on the page: long enough for anyone who saw the notice to see it ended.
const defaultCompleteFor = 3 * time.Hour

// noticeTimeout bounds what the status page is told, so a page that does not answer cannot hold a reboot script.
const noticeTimeout = 30 * time.Second

// maintNoticer finds who posts this host's notices, and noticeSelf which host of the manifest this is (variables for the tests).
var (
	maintNoticer = statusNoticer
	noticeSelf   = catalog.Self
)

// statusNoticer is who posts and withdraws this host's notices, and this host's name: the pages themselves, with this machine's token when it has it; otherwise a host
// running the page, asked with this host's key.
func statusNoticer(f noticeFlags) (statuspage.Noticer, string, error) {
	path := *f.manifest
	if path == "" {
		if path = defaultManifestPath(); path == "" {
			return nil, "", fmt.Errorf("no manifest found (looked in %v); use --manifest", manifestSearch())
		}
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		return nil, "", err
	}
	if m.StatusPage == nil {
		return nil, "", errors.New("the manifest has no status_page section")
	}
	self := noticeSelf(m)
	home, _ := os.UserHomeDir()
	if secrets, err := loadHostSecrets(*f.secrets, m.Hosts[self], home); err == nil {
		if token, err := statusSecret(secrets, m.StatusPage.Secret); err == nil {
			name := self
			if name == "" {
				name, _ = os.Hostname()
			}
			return &statuspage.Client{Pages: statusPagesOf(m), Token: token}, name, nil
		}
	}
	if self == "" {
		return nil, "", errors.New("this machine is not a host of the manifest and has no status page token")
	}
	k := loadHostKey(m, self, defaultHostKey())
	if k == nil {
		return nil, "", fmt.Errorf("this host has neither the status page token nor a host key (%s) to ask a host running the page", defaultHostKey())
	}
	return &statuspage.Relay{Hosts: statusHostsOf(m), Sign: hostSigner(k, self)}, self, nil
}

func runMaintenance(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, maintenanceUsage)
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("maintenance "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", defaultStatePath(), "the state database, for the count of what a window held")
	asJSON := fs.Bool("json", false, "status, history: print JSON")
	limit := fs.Int("n", 20, "history: how many windows to list (0: all)")
	from := fs.String("from", "", "on: when the window opens (default: now)")
	nf := addNoticeFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	rest := fs.Args()
	if sub == "on" && len(rest) > 0 {
		// flags may also follow the duration: on 30m --notice ... reason
		if err := fs.Parse(rest[1:]); err != nil {
			return 2
		}
		rest = append([]string{rest[0]}, fs.Args()...)
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if msg := misplacedNoticeFlag(sub, set); msg != "" {
		fmt.Fprintf(stderr, "hermes: %s\n\n%s", msg, maintenanceUsage)
		return 2
	}
	path := defaultMaintenancePath()
	now := maintNow()
	switch sub {
	case "on":
		return maintenanceOn(path, *statePath, now, rest, *from, set["from"], nf, stdout, stderr)
	case "off", "done":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "hermes: maintenance %s takes no arguments, only flags\n\n%s", sub, maintenanceUsage)
			return 2
		}
		code := maintenanceOff(path, now, *statePath, maintenance.EndedByHand, nf, stdout, stderr)
		printPlans(path, stdout, stderr)
		return code
	case "cancel":
		return maintenanceCancel(path, rest, stdout, stderr)
	case "history":
		return maintenanceHistory(path, *limit, *asJSON, stdout, stderr)
	case "status":
		return maintenanceStatus(path, now, *statePath, *asJSON, stdout, stderr)
	case "active":
		st, err := maintenance.Read(path, now)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
		}
		if st.Active {
			return 0
		}
		return 1
	case "help", "-h", "--help":
		fmt.Fprint(stdout, maintenanceUsage)
		return 0
	}
	fmt.Fprintf(stderr, "hermes: unknown maintenance command %q\n\n%s", sub, maintenanceUsage)
	return 2
}

// misplacedNoticeFlag refuses a status page flag given to a command that does not use it, so that a typo is not silently a window with no notice.
func misplacedNoticeFlag(sub string, set map[string]bool) string {
	allowed := map[string][]string{"on": {"from", "notice", "to", "severity", "manifest", "secrets", "until-reboot", "complete", "for"}, "off": {"complete", "for", "to", "manifest", "secrets"}}
	allowed["done"] = allowed["off"]
	for _, name := range []string{"from", "notice", "to", "severity", "complete", "for", "manifest", "secrets", "until-reboot"} {
		if set[name] && !slices.Contains(allowed[sub], name) {
			return fmt.Sprintf("--%s is not a flag of maintenance %s", name, sub)
		}
	}
	switch {
	case sub == "on" && set["complete"] && !set["until-reboot"]:
		return "--complete on on is posted when the window closes itself after a reboot: add --until-reboot, or give --complete to done"
	case sub == "on" && set["to"] && !set["notice"] && !set["complete"]:
		return "--to says who reads the notice: add --notice TEXT"
	case sub == "on" && (set["notice"] || set["complete"]) && !set["to"]:
		return "--notice and --complete need --to (public, signed-in, or groups), so nothing is public by accident"
	case set["for"] && !set["complete"]:
		return "--for is how long --complete stays up: add --complete TEXT"
	}
	return ""
}

func maintenanceOn(path, statePath string, now time.Time, rest []string, from string, planned bool, nf noticeFlags, stdout, stderr io.Writer) int {
	if len(rest) == 0 {
		fmt.Fprint(stderr, "hermes: maintenance on needs a duration (30m, 2h, 1d)\n\n"+maintenanceUsage)
		return 2
	}
	d, err := maintenance.ParseDuration(rest[0])
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	var notice *maintenance.Notice
	if *nf.notice != "" {
		if notice, err = newNotice(nf); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 2
		}
	}
	var reboot *maintenance.Reboot
	if *nf.untilReboot {
		if reboot, err = newReboot(nf); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 2
		}
	}
	reason := strings.Join(rest[1:], " ")
	if planned {
		return maintenancePlan(path, now, from, d, reason, notice, reboot, stdout, stderr)
	}
	if reboot != nil {
		if reboot.BootID, err = maintenance.BootID(); err != nil {
			fmt.Fprintf(stderr, "hermes: --until-reboot cannot tell one boot from the next, so nothing was opened: %v\n", err)
			return 1
		}
	}
	return openWindow(path, statePath, now, d, reason, notice, reboot, nf, stdout, stderr)
}

// openWindow opens a window, or extends the open one, with its notice and its record for a reboot.
func openWindow(path, statePath string, now time.Time, d time.Duration, reason string, notice *maintenance.Notice, reboot *maintenance.Reboot, nf noticeFlags, stdout, stderr io.Writer) int {
	prev, _ := maintenance.Read(path, now)
	if prev.Expired { // the new window replaces its file
		if err := rememberWindow(path, statePath, prev, prev.Until, maintenance.EndedByTime); err != nil {
			fmt.Fprintf(stderr, "hermes: the earlier window is not in the history: %v\n", err)
		}
	}
	st, err := maintenance.Open(path, now, d, reason)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	verb := "on"
	if prev.Active {
		verb = "extended (it was open until " + clock(prev.Until) + ")"
	}
	fmt.Fprintf(stdout, "maintenance %s until %s (%s)%s\n", verb, clock(st.Until), d, reasonSuffix(st.Reason))
	code := 0
	switch {
	case reboot != nil:
		if err := maintenance.WriteReboot(path, *reboot); err != nil {
			fmt.Fprintf(stderr, "hermes: the window is on, but it will not close itself after a reboot: %v\n", err)
			code = 1
		} else {
			fmt.Fprintln(stdout, "it closes itself once this host has rebooted and its checks pass")
		}
	case !prev.Active: // a new window keeps nothing of an earlier one's; an extended one keeps what it had
		maintenance.ClearReboot(path)
	}
	if c := noticeOn(path, prev.Active, st, notice, nf, stdout, stderr); c > code {
		code = c
	}
	return code
}

// newReboot checks what --until-reboot is given with: the completion it posts, if any, to whom and for how long.
func newReboot(nf noticeFlags) (*maintenance.Reboot, error) {
	r := &maintenance.Reboot{}
	if *nf.complete == "" {
		return r, nil
	}
	if *nf.forD <= 0 || *nf.forD > statuspage.MaxRelayUntil {
		return nil, fmt.Errorf("--for is between a second and %s, not %s", statuspage.MaxRelayUntil, *nf.forD)
	}
	n, err := newNotice(noticeFlags{notice: nf.complete, to: nf.to, severity: ptr(manifest.SeverityInfo)})
	if err != nil {
		return nil, err
	}
	r.Complete, r.For, r.To = n.Text, *nf.forD, n.To
	return r, nil
}

// newNotice checks what --notice, --to and --severity say, before anything is opened or posted.
func newNotice(nf noticeFlags) (*maintenance.Notice, error) {
	text := strings.Join(strings.Fields(*nf.notice), " ")
	var to []string
	for _, t := range strings.Split(*nf.to, ",") {
		if t = strings.TrimSpace(t); t != "" {
			to = append(to, t)
		}
	}
	switch {
	case text == "":
		return nil, errors.New("--notice has no text")
	case len(to) == 0 || slices.ContainsFunc(to, func(t string) bool { t = strings.ToLower(t); return t == "none" || t == "nobody" }):
		return nil, errors.New("--to must name who reads the notice: public, signed-in, or groups")
	}
	if _, ok := manifest.SeverityByName(*nf.severity); !ok {
		return nil, fmt.Errorf("--severity must be one of %s, not %q", strings.Join(manifest.SeverityNames(), ", "), *nf.severity)
	}
	return &maintenance.Notice{To: to, Severity: *nf.severity, Text: text}, nil
}

// noticeOn puts the window's notice on the status page until the window ends: a new one when --notice gives it, or, when an open window was extended, the one it had, posted
// again with the new end (a message's until cannot change, so it is a new message and the old is withdrawn). Opening a window with no notice leaves none of an earlier one.
func noticeOn(path string, extended bool, st maintenance.State, notice *maintenance.Notice, nf noticeFlags, stdout, stderr io.Writer) int {
	old, err := maintenance.ReadNotice(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v (ignored)\n", err)
	}
	if notice == nil && old != nil && extended {
		notice = &maintenance.Notice{To: old.To, Severity: old.Severity, Text: old.Text}
	}
	if notice == nil {
		if old != nil { // an earlier window's, which has withdrawn itself by its until
			maintenance.ClearNotice(path)
		}
		return 0
	}
	noticer, self, err := maintNoticer(nf)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: the window is on, but the notice was not posted: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), noticeTimeout)
	defer cancel()
	notice.ID = statuspage.NoticeID(self)
	m := statuspage.Message{ID: notice.ID, At: st.Started, To: notice.To, Severity: notice.Severity, Text: notice.Text, By: self, Until: st.Until}
	if extended {
		m.At = maintNow().UTC().Truncate(time.Second)
	}
	res := noticer.PostNotice(ctx, m)
	fmt.Fprintf(stdout, "notice: %s\n", res.Text)
	if !res.Some {
		fmt.Fprintln(stderr, "hermes: the window is on, but the notice was not posted")
		return 1
	}
	if err := maintenance.WriteNotice(path, *notice); err != nil {
		fmt.Fprintf(stderr, "hermes: the notice %s is posted but not recorded, so done cannot withdraw it (it withdraws itself at %s): %v\n", notice.ID, clock(st.Until), err)
		return 1
	}
	code := 0
	if !res.OK { // on some pages only: hermes status sync copies it to the others
		code = 1
	}
	if old != nil {
		w := noticer.WithdrawNotice(ctx, old.ID)
		fmt.Fprintf(stdout, "earlier notice: %s\n", w.Text)
		if !w.OK {
			code = 1
		}
	}
	return code
}

func maintenanceOff(path string, now time.Time, statePath, how string, nf noticeFlags, stdout, stderr io.Writer) int {
	if *nf.forD <= 0 || *nf.forD > statuspage.MaxRelayUntil {
		fmt.Fprintf(stderr, "hermes: --for is between a second and %s, not %s\n", statuspage.MaxRelayUntil, *nf.forD)
		return 2
	}
	old, err := maintenance.ReadNotice(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v (ignored)\n", err)
	}
	// who reads the completion is settled before anything is closed, so a refusal changes nothing
	var to []string
	if *nf.complete != "" {
		switch {
		case *nf.to != "":
			n, err := newNotice(noticeFlags{notice: nf.complete, to: nf.to, severity: ptr(manifest.SeverityInfo)})
			if err != nil {
				fmt.Fprintf(stderr, "hermes: %v\n", err)
				return 2
			}
			to = n.To
		case old != nil:
			to = old.To
		default:
			fmt.Fprintln(stderr, "hermes: --complete needs --to: this window posted no notice to take the audience from")
			return 2
		}
	}
	code := closeWindow(path, now, statePath, how, stdout, stderr)
	if err := maintenance.ClearReboot(path); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
	}
	if c := noticeOff(path, now, old, to, nf, stdout, stderr); c > code {
		code = c
	}
	return code
}

// noticeOff withdraws the window's notice and posts --complete. The window is already closed: whatever the status page does, the host is out of maintenance. A notice that
// could not be withdrawn stays recorded, so done again tries again; it withdraws itself at the window's end in any case.
func noticeOff(path string, now time.Time, old *maintenance.Notice, to []string, nf noticeFlags, stdout, stderr io.Writer) int {
	if old == nil && *nf.complete == "" {
		return 0
	}
	noticer, self, err := maintNoticer(nf)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: the status page was not told: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), noticeTimeout)
	defer cancel()
	code := 0
	if old != nil {
		w := noticer.WithdrawNotice(ctx, old.ID)
		fmt.Fprintf(stdout, "notice: %s\n", w.Text)
		if w.OK {
			maintenance.ClearNotice(path)
		} else {
			code = 1
		}
	}
	if *nf.complete != "" {
		at := now.UTC().Truncate(time.Second)
		m := statuspage.Message{ID: statuspage.NoticeID(self), At: at, To: to, Severity: manifest.SeverityInfo, Text: strings.Join(strings.Fields(*nf.complete), " "),
			By: self, Until: at.Add(*nf.forD)}
		res := noticer.PostNotice(ctx, m)
		fmt.Fprintf(stdout, "complete: %s\n", res.Text)
		if !res.OK {
			code = 1
		}
	}
	return code
}

func ptr[T any](v T) *T { return &v }

func closeWindow(path string, now time.Time, statePath, how string, stdout, stderr io.Writer) int {
	st, err := maintenance.Read(path, now)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v (removing the file anyway)\n", err)
	}
	if err := maintenance.Close(path); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	ended := now
	if st.Expired {
		ended, how = st.Until, maintenance.EndedByTime
	}
	if err := rememberWindow(path, statePath, st, ended, how); err != nil {
		fmt.Fprintf(stderr, "hermes: the window is not in the history: %v\n", err)
	}
	if !st.Active {
		fmt.Fprintln(stdout, "maintenance was not on")
		return 0
	}
	fmt.Fprintf(stdout, "maintenance off (it was open for %s)\n", now.Sub(st.Started).Round(time.Second))
	printHeld(stdout, statePath, st.Started)
	return 0
}

func maintenanceStatus(path string, now time.Time, statePath string, asJSON bool, stdout, stderr io.Writer) int {
	st, err := maintenance.Read(path, now)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v (treated as off)\n", err)
	}
	held := 0
	if st.Active || st.Expired {
		if msgs, err := heldSince(statePath, st.Started); err == nil {
			held = len(msgs)
		}
	}
	notice, err := maintenance.ReadNotice(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
	}
	reboot, err := maintenance.ReadReboot(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
	}
	if !st.Active {
		reboot = nil // a record a closed window left behind means nothing
	}
	plans, planErr := maintenance.Plans(path)
	if asJSON {
		if planErr != nil {
			fmt.Fprintf(stderr, "hermes: the planned windows cannot be read: %v\n", planErr)
		}
		return printJSON(stdout, stderr, struct {
			maintenance.State
			File    string              `json:"file"`
			Held    int                 `json:"held"`
			Notice  *maintenance.Notice `json:"notice,omitempty"`
			Reboot  *maintenance.Reboot `json:"until_reboot,omitempty"`
			Planned []maintenance.Plan  `json:"planned,omitempty"`
		}{st, path, held, notice, reboot, plans})
	}
	defer func() {
		if notice != nil {
			fmt.Fprintf(stdout, "notice: %s for %s: %s\n", notice.ID, strings.Join(notice.To, ","), notice.Text)
		}
		if reboot != nil {
			line := "closes itself once this host has rebooted and its checks pass"
			if id, err := maintenance.BootID(); err == nil && id != reboot.BootID {
				line = "this host has rebooted: it closes once its checks pass"
			}
			if reboot.Complete != "" {
				line += fmt.Sprintf(", then posts %q for %s", reboot.Complete, reboot.For)
			}
			fmt.Fprintln(stdout, line)
		}
		printPlans(path, stdout, stderr)
	}()
	switch {
	case st.Active:
		fmt.Fprintf(stdout, "maintenance: on until %s (%s left), since %s%s\n", clock(st.Until), st.Remaining(now).Round(time.Second), clock(st.Started), reasonSuffix(st.Reason))
		fmt.Fprintf(stdout, "held so far: %d (hermes notify log)\n", held)
	case st.Expired:
		fmt.Fprintf(stdout, "maintenance: off (the window ended at %s%s); it held %d\n", clock(st.Until), reasonSuffix(st.Reason), held)
	default:
		fmt.Fprintln(stdout, "maintenance: off")
	}
	return 0
}

// heldSince reads the messages a window held from the state database; a host with no database held none.
func heldSince(statePath string, since time.Time) ([]state.NotifyMessage, error) {
	if _, err := os.Stat(statePath); err != nil {
		return nil, err
	}
	db, err := state.Open(statePath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.HeldSince(context.Background(), since)
}

// printHeld says what the window held back, grouped by what it was, so ending it is the moment the owner learns what they missed.
func printHeld(w io.Writer, statePath string, since time.Time) {
	msgs, err := heldSince(statePath, since)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(w, "(could not read what it held: %v)\n", err)
		}
		fmt.Fprintln(w, "held: 0")
		return
	}
	if len(msgs) == 0 {
		fmt.Fprintln(w, "held: 0")
		return
	}
	fmt.Fprintf(w, "held: %d\n", len(msgs))
	for _, k := range heldKinds(msgs) {
		fmt.Fprintf(w, "  %s\n", k)
	}
}

// heldKinds is the messages a window held by what they were, one line for each kind, the latest first, at most ten.
func heldKinds(msgs []state.NotifyMessage) []string {
	type group struct {
		line string
		n    int
		last time.Time
	}
	groups := map[string]*group{}
	for _, m := range msgs {
		title := m.Title
		if title == "" {
			title = firstLine(m.Body)
		}
		k := m.Severity + "\x00" + m.Source + "\x00" + title
		g := groups[k]
		if g == nil {
			g = &group{line: fmt.Sprintf("%s %s: %s", m.Severity, m.Source, title)}
			groups[k] = g
		}
		g.n++
		g.last = m.Created
	}
	list := make([]*group, 0, len(groups))
	for _, g := range groups {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].last.After(list[j].last) })
	var out []string
	for i, g := range list {
		if i == 10 {
			out = append(out, fmt.Sprintf("... and %d more kinds (hermes notify log)", len(list)-i))
			break
		}
		if g.n > 1 {
			g.line += fmt.Sprintf(" x%d", g.n)
		}
		out = append(out, g.line)
	}
	return out
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 80 {
		s = s[:77] + "..."
	}
	return s
}

func clock(t time.Time) string { return t.UTC().Format("15:04 UTC") }

func reasonSuffix(r string) string {
	if r == "" {
		return ""
	}
	return ": " + r
}
