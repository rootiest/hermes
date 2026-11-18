// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package statuspage posts messages to the Recent events list of the status page (rootiest-hub), for `hermes status` and the Mattermost command (docs/status-messages.md).
//
// The page runs on several hosts and each keeps its own database, so everything here is done on every page, and says which ones did it. A message's id and time are made
// once, here: posting it again, or to a page that missed it, is the same message.
package statuspage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const requestTimeout = 10 * time.Second

// Message is one message, as the page's /messages takes and lists it.
type Message struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	To       []string  `json:"to"`
	Severity string    `json:"severity"`
	Text     string    `json:"text"`
	By       string    `json:"by,omitempty"`
	Deleted  bool      `json:"deleted,omitempty"`
	// Wake asks a page to wake the Android apps when it first takes the message. A page never lists it, so a copy made by Sync wakes no one.
	Wake bool `json:"wake,omitempty"`
	// Until, when set, is when the pages withdraw the message by themselves, each on its own, so it goes on time even if no Hermes host is up then.
	Until time.Time `json:"until,omitzero"`
}

// Page is one running copy of the status page.
type Page struct {
	Host string
	URL  string
}

// PagesOf lists the manifest's status pages, by each host's tailnet address (the page's /messages is on its tailnet listener alone).
func PagesOf(m *manifest.Manifest) []Page {
	if m.StatusPage == nil {
		return nil
	}
	var out []Page
	for _, h := range m.StatusPage.Hosts {
		out = append(out, Page{Host: h, URL: fmt.Sprintf("http://%s:%d", m.Hosts[h].Tailnet, m.StatusPage.ListenPort())})
	}
	return out
}

// HostsOf lists the Hermes APIs of the hosts running the page, which is who a device asks to send a notification.
func HostsOf(m *manifest.Manifest) []Page {
	if m.StatusPage == nil {
		return nil
	}
	var out []Page
	for _, h := range m.StatusPage.Hosts {
		out = append(out, Page{Host: h, URL: fmt.Sprintf("http://%s:%d", m.Hosts[h].Tailnet, notify.DefaultAPIPort)})
	}
	return out
}

// Sender sends a notification. *notify.Engine's Send is one.
type Sender func(ctx context.Context, n notify.Message) (notify.Receipt, error)

// Client talks to every page.
type Client struct {
	Pages []Page
	Token string
	HTTP  *http.Client // nil: a client with the usual timeout
	Now   func() time.Time
	// Notify sends the notification a post asks for; nil: this machine cannot, and such a post is refused before anything is done.
	Notify Sender
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: requestTimeout}
}

// Result is what one page did.
type Result struct {
	Host     string
	NotFound bool // a delete: this page never had the message
	Err      error
}

// request makes one call and returns the status and body. A status of 400 or more that is not allowed by ok is an error carrying the page's own words.
func (c *Client) request(ctx context.Context, p Page, method, path string, body any, ok ...int) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.URL+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode >= 400 && !slices.Contains(ok, resp.StatusCode) {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			return resp.StatusCode, out, errors.New(e.Error)
		}
		return resp.StatusCode, out, fmt.Errorf("answered %d", resp.StatusCode)
	}
	return resp.StatusCode, out, nil
}

// each runs f on every page at once and returns the results in the pages' order.
func (c *Client) each(f func(Page) Result) []Result {
	out := make([]Result, len(c.Pages))
	var wg sync.WaitGroup
	for i, p := range c.Pages {
		wg.Go(func() {
			out[i] = f(p)
			out[i].Host = p.Host
		})
	}
	wg.Wait()
	return out
}

func (c *Client) postTo(ctx context.Context, p Page, m Message) Result {
	_, _, err := c.request(ctx, p, http.MethodPost, "/messages", m)
	return Result{Err: err}
}

func (c *Client) deleteOn(ctx context.Context, p Page, id string) Result {
	code, _, err := c.request(ctx, p, http.MethodDelete, "/messages/"+url.PathEscape(id), nil, http.StatusNotFound)
	return Result{Err: err, NotFound: code == http.StatusNotFound}
}

// Post sends a message to every page.
func (c *Client) Post(ctx context.Context, m Message) []Result {
	return c.each(func(p Page) Result { return c.postTo(ctx, p, m) })
}

// Publish does what a post asked for. A message with no audience goes to the notifiers alone. One with an audience goes on the pages, then to the notifiers if withNotify
// says so and any page took it: a message every page refused (a group that does not exist, say) is not worth telling anyone about. A post that notifies also asks the pages to
// wake the Android apps.
func (c *Client) Publish(ctx context.Context, m Message, withNotify bool) (string, bool) {
	if withNotify && c.Notify == nil {
		return "Not sent: this machine cannot send notifications, so nothing was posted either.", false
	}
	if len(m.To) == 0 {
		return reportNotify(c.Notify(ctx, notification(m)))
	}
	m.Wake = withNotify
	results := c.Post(ctx, m)
	text, ok := ReportPost(m, results)
	if !withNotify {
		return text, ok
	}
	if done, _, _ := split(results); len(done) == 0 {
		return text + " No notification was sent.", false
	}
	note, sent := reportNotify(c.Notify(ctx, notification(m)))
	return text + " " + note, ok && sent
}

// maxNotifyTitle is the longest title the notifiers take, so a long list of groups cannot lose a notification.
const maxNotifyTitle = 256

// notification is what the owner's channels get for a message. It says whether the message is also on the page, and for whom.
func notification(m Message) notify.Message {
	title := "Status message"
	if len(m.To) > 0 {
		title = "Status page, for " + strings.Join(m.To, ", ")
	}
	if m.By != "" {
		title += ", from " + m.By
	}
	if len(title) > maxNotifyTitle {
		title = strings.ToValidUTF8(title[:maxNotifyTitle], "")
	}
	return notify.Message{Source: "status", Severity: m.Severity, Title: title, Body: m.Text}
}

// reportNotify says how a notification went, and whether it is on its way.
func reportNotify(rc notify.Receipt, err error) (string, bool) {
	if err != nil {
		return "Notification not sent: " + err.Error(), false
	}
	switch rc.Status {
	case state.NotifyDelivered:
		return fmt.Sprintf("Notification sent (route %s).", rc.Route), true
	case state.NotifyQueued:
		return fmt.Sprintf("Notification queued: no notifier has taken it yet, and it will be retried (%s).", rc.Error), true
	case state.NotifyHeld:
		return fmt.Sprintf("Notification held, not sent: %s. Only critical goes through a maintenance window.", rc.Error), false
	}
	return fmt.Sprintf("Notification not sent (%s): %s", rc.Status, rc.Error), false
}

// notifyPath is where a host takes a notification from one of the owner's devices.
const notifyPath = "/v1/status/notify"

// AskHosts is a Sender for a device, which has no notifier credentials: the hosts send for it, the first that takes the message. Only one that could not be reached, refused
// or failed is followed by the next, so a host that has queued the message keeps it.
func (c *Client) AskHosts(hosts []Page) Sender {
	return func(ctx context.Context, n notify.Message) (notify.Receipt, error) {
		last := errors.New("the manifest names no host to ask")
		for _, h := range hosts {
			_, body, err := c.request(ctx, h, http.MethodPost, notifyPath, n)
			if err != nil {
				last = fmt.Errorf("%s: %w", h.Host, err)
				continue
			}
			var rc notify.Receipt
			if err := json.Unmarshal(body, &rc); err != nil {
				last = fmt.Errorf("%s: reading its answer: %w", h.Host, err)
				continue
			}
			if rc.Status == state.NotifyFailed {
				last = fmt.Errorf("%s: %s", h.Host, rc.Error)
				continue
			}
			return rc, nil
		}
		return notify.Receipt{}, last
	}
}

// Delete withdraws a message on every page.
func (c *Client) Delete(ctx context.Context, id string) []Result {
	return c.each(func(p Page) Result { return c.deleteOn(ctx, p, id) })
}

// Entry is one message across the pages: On are the pages showing it, Withdrawn the ones that have withdrawn it and Missing the ones that have never had it.
type Entry struct {
	Message
	On, Withdrawn, Missing []string
}

// List reads every page and merges what they hold, newest first. A page that could not be read is in the results and in no entry.
func (c *Client) List(ctx context.Context) ([]Entry, []Result) {
	lists := make([][]Message, len(c.Pages))
	results := c.each(func(p Page) Result {
		_, body, err := c.request(ctx, p, http.MethodGet, "/messages", nil)
		if err != nil {
			return Result{Err: err}
		}
		var got struct {
			Messages []Message `json:"messages"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			return Result{Err: fmt.Errorf("reading its answer: %w", err)}
		}
		lists[slices.Index(c.Pages, p)] = got.Messages
		return Result{}
	})
	return merge(c.Pages, lists, results), results
}

func merge(pages []Page, lists [][]Message, results []Result) []Entry {
	by := map[string]*Entry{}
	for i, list := range lists {
		for _, m := range list {
			e, seen := by[m.ID]
			if !seen {
				e = &Entry{Message: m}
				by[m.ID] = e
			} else if e.Text == "" && m.Text != "" {
				e.Message = m // what a page that has withdrawn it no longer holds
			}
			if m.Deleted {
				e.Withdrawn = append(e.Withdrawn, pages[i].Host)
			} else {
				e.On = append(e.On, pages[i].Host)
			}
		}
	}
	out := make([]Entry, 0, len(by))
	for _, e := range by {
		e.Deleted = len(e.Withdrawn) > 0
		for i, p := range pages {
			if results[i].Err == nil && !slices.Contains(e.On, p.Host) && !slices.Contains(e.Withdrawn, p.Host) {
				e.Missing = append(e.Missing, p.Host)
			}
		}
		out = append(out, *e)
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].At.Equal(out[b].At) {
			return out[a].At.After(out[b].At)
		}
		return out[a].ID > out[b].ID
	})
	return out
}

// SyncReport is what Sync did.
type SyncReport struct {
	Copied, Withdrawn int
	Failed            []string
}

// Sync brings the pages level: a message some page lacks is copied to it, and one any page has withdrawn is withdrawn everywhere. It needs every page, since from a
// partial view a page's silence cannot be told from its not having the message.
func (c *Client) Sync(ctx context.Context) (SyncReport, error) {
	var r SyncReport
	entries, results := c.List(ctx)
	for _, res := range results {
		if res.Err != nil {
			return r, fmt.Errorf("%s did not answer, so nothing was changed: %w", res.Host, res.Err)
		}
	}
	page := func(host string) Page {
		return c.Pages[slices.IndexFunc(c.Pages, func(p Page) bool { return p.Host == host })]
	}
	for _, e := range entries {
		switch {
		case e.Deleted:
			for _, h := range e.On {
				if res := c.deleteOn(ctx, page(h), e.ID); res.Err != nil {
					r.Failed = append(r.Failed, fmt.Sprintf("withdrawing %s on %s: %v", e.ID, h, res.Err))
				} else {
					r.Withdrawn++
				}
			}
		default:
			for _, h := range e.Missing {
				if res := c.postTo(ctx, page(h), e.Message); res.Err != nil {
					r.Failed = append(r.Failed, fmt.Sprintf("copying %s to %s: %v", e.ID, h, res.Err))
				} else {
					r.Copied++
				}
			}
		}
	}
	return r, nil
}

// NewID makes a message id: short enough to type back to delete it.
func NewID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the system's randomness is gone; nothing here can go on
	}
	return hex.EncodeToString(b)
}

// PostFlags are the flags that say what a message is, shared by `hermes status post` and the Mattermost command.
type PostFlags struct {
	to, severity, until *string
	notify              *toggle
}

// toggle is a yes-or-no flag that takes its value as the next word (--notify yes). A flag.Bool would not: it would leave the "yes" to be published as the first word of the
// message.
type toggle struct{ on bool }

func (t *toggle) String() string {
	if t != nil && t.on {
		return "yes"
	}
	return "no"
}

func (t *toggle) Set(v string) error {
	switch strings.ToLower(v) {
	case "yes", "y", "true", "t", "on", "1":
		t.on = true
	case "no", "n", "false", "f", "off", "0":
		t.on = false
	default:
		return errors.New("say yes or no")
	}
	return nil
}

// AddPostFlags adds them to a flag set.
func AddPostFlags(fs *flag.FlagSet) PostFlags {
	f := PostFlags{
		to:       fs.String("to", "", "who may read it, required: public, signed-in, a comma-separated list of groups, or none to put it on no page"),
		severity: fs.String("severity", manifest.SeverityInfo, "info, notice, warn or critical"),
		until:    fs.String("until", "", "withdraw it by itself then: a duration from now (90m, 3h, 2d) or a time (2026-11-18T22:00:00Z), at most 90 days on"),
		notify:   &toggle{},
	}
	fs.Var(f.notify, "notify", "also send it as a notification: yes or no (default no)")
	return f
}

// Notify says whether the post asks for a notification.
func (f PostFlags) Notify() bool { return f.notify.on }

var strayFlagRE = regexp.MustCompile(`^--?(to|severity|until|notify|manifest|secrets|timeout)(=|$)`)

// MaxUntil is the furthest ahead a message may be set to withdraw itself; the pages refuse more.
const MaxUntil = 90 * 24 * time.Hour

// ParseUntil reads when a message withdraws itself: a duration from now (a Go duration, or whole days such as 2d) or an RFC 3339 time. It must be after now and at most
// MaxUntil on, and is kept to the second, as the pages store it.
func ParseUntil(s string, now time.Time) (time.Time, error) {
	var until time.Time
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		until = t
	} else if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil {
			return time.Time{}, fmt.Errorf("--until %q is not a duration or a time (try 3h, 2d or 2026-11-18T22:00:00Z)", s)
		}
		until = now.Add(time.Duration(days) * 24 * time.Hour)
	} else if d, err := time.ParseDuration(s); err == nil {
		until = now.Add(d)
	} else {
		return time.Time{}, fmt.Errorf("--until %q is not a duration or a time (try 3h, 2d or 2026-11-18T22:00:00Z)", s)
	}
	until = until.UTC().Truncate(time.Second)
	switch {
	case !until.After(now):
		return time.Time{}, fmt.Errorf("--until %s is not in the future", s)
	case until.Sub(now) > MaxUntil:
		return time.Time{}, fmt.Errorf("--until %s is more than %d days away", s, MaxUntil/(24*time.Hour))
	}
	return until, nil
}

// isNone says whether an audience is the one that puts a message on no page.
func isNone(to string) bool {
	to = strings.ToLower(to)
	return to == "none" || to == "nobody"
}

// Message builds the message from the flags and the words of the text. The flags must come first: flag parsing ends at the first word of the text, so a flag after it
// would otherwise be published as part of the message. A message for none has no audience: it goes to the notifiers and on no page.
func (f PostFlags) Message(words []string, by string, now time.Time) (Message, error) {
	for _, w := range words {
		if strayFlagRE.MatchString(w) {
			return Message{}, fmt.Errorf("%s comes after the text: put flags before it", w)
		}
	}
	var to []string
	for _, t := range strings.Split(*f.to, ",") {
		if t = strings.TrimSpace(t); t != "" {
			to = append(to, t)
		}
	}
	if len(to) == 0 {
		return Message{}, errors.New("--to is required: public, signed-in, a comma-separated list of groups, or none")
	}
	if slices.ContainsFunc(to, isNone) {
		if len(to) > 1 {
			return Message{}, errors.New("--to none stands alone: it cannot be listed with anything else")
		}
		if !f.Notify() {
			return Message{}, errors.New("--to none puts it on no page, so with no notification it goes nowhere: add --notify yes")
		}
		if *f.until != "" {
			return Message{}, errors.New("--to none puts it on no page, so there is nothing for --until to withdraw")
		}
		to = nil
	}
	now = now.UTC().Truncate(time.Second)
	var until time.Time
	if *f.until != "" {
		var err error
		if until, err = ParseUntil(*f.until, now); err != nil {
			return Message{}, err
		}
	}
	if _, ok := manifest.SeverityByName(*f.severity); !ok {
		return Message{}, fmt.Errorf("--severity must be one of %s, not %q", strings.Join(manifest.SeverityNames(), ", "), *f.severity)
	}
	text := strings.Join(strings.Fields(strings.Join(words, " ")), " ")
	if text == "" {
		return Message{}, errors.New("there is no text to post")
	}
	return Message{ID: NewID(), At: now, To: to, Severity: *f.severity, Text: text, By: by, Until: until}, nil
}

// split sorts results into the pages that did it and the ones that failed.
func split(results []Result) (done, failed []string, notFound int) {
	for _, r := range results {
		switch {
		case r.Err != nil:
			failed = append(failed, r.Host+": "+r.Err.Error())
		case r.NotFound:
			notFound++
		default:
			done = append(done, r.Host)
		}
	}
	return done, failed, notFound
}

// allFailed words a failure of every page: once when they all said the same, as when the pages refuse a message.
func allFailed(results []Result, failed []string) string {
	for _, r := range results {
		if r.Err == nil || r.Err.Error() != results[0].Err.Error() {
			return strings.Join(failed, "; ")
		}
	}
	return results[0].Err.Error()
}

// retry is what to do about a page that missed something.
const retry = "When it is back, run sync."

// ReportPost says how a post went, and whether every page has it.
func ReportPost(m Message, results []Result) (string, bool) {
	done, failed, _ := split(results)
	about := fmt.Sprintf("%s (%s, for %s%s)", m.ID, m.Severity, strings.Join(m.To, ","), untilText(m.Until))
	switch {
	case len(failed) == 0:
		return fmt.Sprintf("Posted %s on %s.", about, strings.Join(done, ", ")), true
	case len(done) == 0:
		return "Not posted: " + allFailed(results, failed), false
	}
	return fmt.Sprintf("Posted %s on %s only. Missed by %s. %s", about, strings.Join(done, ", "), strings.Join(failed, "; "), retry), false
}

// untilText says when a message withdraws itself, for a report: nothing when it does not.
func untilText(until time.Time) string {
	if until.IsZero() {
		return ""
	}
	return ", until " + until.UTC().Format("2006-01-02 15:04") + " UTC"
}

// ReportDelete says how a withdrawal went, and whether it is done everywhere it could be.
func ReportDelete(id string, results []Result) (string, bool) {
	done, failed, notFound := split(results)
	switch {
	case len(failed) == 0 && len(done) == 0:
		return fmt.Sprintf("No page has a message %s.", id), false
	case len(failed) == 0:
		return fmt.Sprintf("Withdrew %s on %s.", id, strings.Join(done, ", ")), true
	case len(done) == 0 && notFound == 0:
		return "Not withdrawn: " + allFailed(results, failed), false
	}
	return fmt.Sprintf("Withdrew %s on %s only. Missed by %s. %s", id, strings.Join(done, ", "), strings.Join(failed, "; "), retry), false
}

// ReportList writes the messages one to a line, newest first, limit at most (0: all), saying what any page disagrees about. It is false when a page could not be read.
func ReportList(entries []Entry, results []Result, limit int) (string, bool) {
	var b strings.Builder
	ok := true
	for _, r := range results {
		if r.Err != nil {
			ok = false
			fmt.Fprintf(&b, "%s could not be read: %v\n", r.Host, r.Err)
		}
	}
	shown := 0
	for _, e := range entries {
		if limit > 0 && shown == limit {
			fmt.Fprintf(&b, "... and %d older\n", len(entries)-shown)
			break
		}
		shown++
		note := ""
		switch {
		case e.Deleted && len(e.On) > 0:
			note = " [withdrawn, but still on " + strings.Join(e.On, ", ") + ": run sync]"
		case e.Deleted:
			note = " [withdrawn]"
		case len(e.Missing) > 0:
			note = " [missing on " + strings.Join(e.Missing, ", ") + ": run sync]"
		}
		if !e.Deleted && !e.Until.IsZero() {
			note += " [until " + e.Until.UTC().Format("2006-01-02 15:04") + "]"
		}
		fmt.Fprintf(&b, "%s  %s  %s  for %s  %s%s\n", e.ID, e.At.UTC().Format("2006-01-02 15:04"), e.Severity, strings.Join(e.To, ","), e.Text, note)
	}
	if shown == 0 && ok {
		b.WriteString("No messages.\n")
	}
	return strings.TrimRight(b.String(), "\n"), ok
}

// ReportSync says how a sync went.
func ReportSync(r SyncReport, err error) (string, bool) {
	if err != nil {
		return "Not synced: " + err.Error(), false
	}
	text := fmt.Sprintf("Copied %d, withdrew %d.", r.Copied, r.Withdrawn)
	if len(r.Failed) > 0 {
		return text + " Failed: " + strings.Join(r.Failed, "; "), false
	}
	if r.Copied == 0 && r.Withdrawn == 0 {
		return "The pages already agree.", true
	}
	return text, true
}

// CommandHelp is what the Mattermost command answers to help.
const CommandHelp = "`post --to AUDIENCE [--severity LEVEL] [--until WHEN] [--notify yes] TEXT` posts on the status page. AUDIENCE: `public`, `signed-in`, groups separated by commas, or `none` for no page. LEVEL: `info` (default), `notice`, `warn`, `critical`. `--until 3h` (or `2d`, or a time such as `2026-11-18T22:00:00Z`) withdraws it by itself then. `--notify yes` also sends it as a notification; with `--to none` that is all it does.\n" +
	"`list` shows the newest messages and their ids. `delete ID` withdraws one. `sync` brings the pages level after one missed something."

// commandList is how many messages the Mattermost command lists: a chat answer, not a report.
const commandList = 15

// Command carries out one line of the Mattermost command and returns the answer.
func (c *Client) Command(ctx context.Context, line, by string) string {
	words := strings.Fields(line)
	if len(words) == 0 {
		return CommandHelp
	}
	verb, args := words[0], words[1:]
	switch verb {
	case "post":
		fs := flag.NewFlagSet("post", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		f := AddPostFlags(fs)
		if err := fs.Parse(args); err != nil {
			return "Not posted: " + err.Error() + ". " + CommandHelp
		}
		m, err := f.Message(fs.Args(), by, c.now())
		if err != nil {
			return "Not posted: " + err.Error()
		}
		text, _ := c.Publish(ctx, m, f.Notify())
		return text
	case "list":
		text, _ := ReportList(listOf(c.List(ctx)))
		return "```\n" + text + "\n```"
	case "delete":
		if len(args) != 1 {
			return "Say which: `delete ID`."
		}
		text, _ := ReportDelete(args[0], c.Delete(ctx, args[0]))
		return text
	case "sync":
		text, _ := ReportSync(c.Sync(ctx))
		return text
	case "help":
		return CommandHelp
	}
	return "Unknown: `" + verb + "`. " + CommandHelp
}

func listOf(entries []Entry, results []Result) ([]Entry, []Result, int) {
	return entries, results, commandList
}
