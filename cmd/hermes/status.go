// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

const statusUsage = `usage:
  hermes status post --to AUDIENCE [--severity LEVEL] [--until WHEN] [--notify yes] TEXT   post on the status page's Recent events list, and send a notification
  hermes status list [--json]                                                              the messages, newest first, and what any page disagrees about
  hermes status delete ID                                                                  withdraw a message
  hermes status sync                                                                       bring the pages level after one missed something

--to is required: public, signed-in, a comma-separated list of groups, or none. A group must be one the status page's catalog names; the page lists them when refused.
--to none puts it on no page, so it needs --notify yes: the notification is all there is.
--notify is yes or no (true/false, on/off, 1/0), default no. It goes to the owner's notifiers whoever --to names.
--severity is info (the default), notice, warn or critical. Flags come before the text.
--until withdraws it by itself then, on every page, even if no Hermes host is up: a duration from now (90m, 3h, 2d) or an RFC 3339 time, at most 90 days on.

common flags: --manifest FILE, --secrets FILE, --timeout D (default 30s)
exit status: 0 when every page did it; 1 when any did not (the message says which, and sync catches it up); 2 for a usage error. docs/status-messages.md
`

// statusPagesOf finds the pages from the manifest, and statusHostsOf the hosts a device asks to notify for it (variables for the tests).
var (
	statusPagesOf = statuspage.PagesOf
	statusHostsOf = statuspage.HostsOf
)

type statusFlags struct {
	manifest, secrets *string
	timeout           *time.Duration
}

func addStatusFlags(fs *flag.FlagSet) statusFlags {
	return statusFlags{
		manifest: fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)"),
		secrets:  fs.String("secrets", "", "secrets file (default: the manifest's hosts.<h>.notify.secrets, then ~/.config/hermes/notify-secrets.yaml)"),
		timeout:  fs.Duration("timeout", 30*time.Second, "give up after this long"),
	}
}

// statusClient builds the client from the manifest and this machine's secrets, and what to call when done with it. It runs on a device as well as on a host: a machine that
// is not a host of the manifest uses the default secrets file. Asked to notify, a host sends for itself as `hermes notify` does; a device, which holds no notifier
// credentials, asks the hosts.
func statusClient(f statusFlags, notifying bool) (*statuspage.Client, string, func(), error) {
	done := func() {}
	path := *f.manifest
	if path == "" {
		if path = defaultManifestPath(); path == "" {
			return nil, "", done, fmt.Errorf("no manifest found (looked in %v); use --manifest", manifestSearch())
		}
	}
	m, err := loadManifest(path)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		return nil, "", done, err
	}
	if m.StatusPage == nil {
		return nil, "", done, errors.New("the manifest has no status_page section")
	}
	self := catalog.Self(m)
	home, _ := os.UserHomeDir()
	secrets, err := loadHostSecrets(*f.secrets, m.Hosts[self], home)
	if err != nil {
		return nil, "", done, err
	}
	token, err := statusSecret(secrets, m.StatusPage.Secret)
	if err != nil {
		return nil, "", done, err
	}
	c := &statuspage.Client{Pages: statusPagesOf(m), Token: token}
	if notifying && self != "" {
		st := defaultStatePath()
		e, db, err := loadNotifyEngine(notifyCommon{manifest: &path, host: &self, state: &st, secrets: f.secrets}, true)
		if err != nil {
			return nil, "", done, fmt.Errorf("notifications cannot be sent from this host, so nothing was posted: %w", err)
		}
		e.Timeout = *f.timeout
		c.Notify, done = hostSender(e), func() { db.Close() }
	} else if notifying {
		c.Notify = c.AskHosts(statusHostsOf(m))
	}
	if self == "" {
		self, _ = os.Hostname()
	}
	return c, self, done, nil
}

// hostSender sends a status message's notification from this host, under this host's name.
func hostSender(e *notify.Engine) statuspage.Sender {
	return func(ctx context.Context, n notify.Message) (notify.Receipt, error) {
		n.Source = e.Self + "/" + n.Source
		return e.Send(ctx, n)
	}
}

func statusSecret(s *notify.Secrets, name string) (string, error) {
	if s == nil || s.Notifiers[name] == "" {
		return "", fmt.Errorf("the secret %q is not in this machine's notify secrets file", name)
	}
	return s.Notifiers[name], nil
}

func runStatus(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, statusUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	if isHelp(verb) {
		fmt.Fprint(stdout, statusUsage)
		return 0
	}
	switch verb {
	case "post", "list", "delete", "sync":
	default:
		fmt.Fprintf(stderr, "hermes status: unknown command %q\n\n%s", verb, statusUsage)
		return 2
	}
	fs := flag.NewFlagSet("status "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	common := addStatusFlags(fs)
	var post statuspage.PostFlags
	asJSON := new(bool)
	switch verb {
	case "post":
		post = statuspage.AddPostFlags(fs)
	case "list":
		asJSON = fs.Bool("json", false, "print JSON")
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, statusUsage)
			return 0
		}
		fmt.Fprint(stderr, statusUsage)
		return 2
	}
	var m statuspage.Message
	if verb == "post" {
		var err error
		if m, err = post.Message(fs.Args(), "", time.Now()); err != nil {
			fmt.Fprintf(stderr, "hermes status post: %v\n", err)
			return 2
		}
	} else if want := map[string]int{"list": 0, "delete": 1, "sync": 0}[verb]; fs.NArg() != want {
		fmt.Fprint(stderr, statusUsage)
		return 2
	}
	c, by, done, err := statusClient(common, verb == "post" && post.Notify())
	if err != nil {
		fmt.Fprintf(stderr, "hermes status: %v\n", err)
		return 1
	}
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), *common.timeout)
	defer cancel()

	var text string
	var ok bool
	switch verb {
	case "post":
		m.By = by
		text, ok = c.Publish(ctx, m, post.Notify())
	case "list":
		entries, results := c.List(ctx)
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			enc.Encode(entries)
			for _, r := range results {
				if r.Err != nil {
					fmt.Fprintf(stderr, "%s could not be read: %v\n", r.Host, r.Err)
					return 1
				}
			}
			return 0
		}
		text, ok = statuspage.ReportList(entries, results, 0)
	case "delete":
		text, ok = statuspage.ReportDelete(fs.Arg(0), c.Delete(ctx, fs.Arg(0)))
	case "sync":
		text, ok = statuspage.ReportSync(c.Sync(ctx))
	}
	if !ok {
		fmt.Fprintln(stderr, text)
		return 1
	}
	fmt.Fprintln(stdout, text)
	return 0
}

// statusCommander answers the Mattermost command on this host. The secrets are read at each use, so adding them needs no restart.
type statusCommander struct {
	m      *manifest.Manifest
	self   string
	home   string
	engine *notify.Engine // sends what the command asks to notify; nil: this host has no notifiers
}

// newStatusCommander is nil when the manifest does not switch the command on.
func newStatusCommander(m *manifest.Manifest, self, home string) *statusCommander {
	if m.StatusPage == nil || m.StatusPage.CommandSecret == "" {
		return nil
	}
	return &statusCommander{m: m, self: self, home: home}
}

func (c *statusCommander) secrets() (*notify.Secrets, error) {
	return loadHostSecrets("", c.m.Hosts[c.self], c.home)
}

func (c *statusCommander) CheckToken(token string) bool {
	s, err := c.secrets()
	if err == nil {
		var want string
		if want, err = statusSecret(s, c.m.StatusPage.CommandSecret); err == nil {
			return sameSecret(token, want)
		}
	}
	log.Printf("status command: %v", err)
	return false
}

// sameSecret compares a secret without saying how much of it matched.
func sameSecret(got, want string) bool {
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// statusTokenCheck says whether a token is the status page's own, which is what lets one of the owner's devices ask this host for a notification. The secrets are read at
// each use, so adding them needs no restart.
func statusTokenCheck(m *manifest.Manifest, self, home string) func(string) bool {
	return func(token string) bool {
		s, err := loadHostSecrets("", m.Hosts[self], home)
		if err == nil {
			var want string
			if want, err = statusSecret(s, m.StatusPage.Secret); err == nil {
				return sameSecret(token, want)
			}
		}
		log.Printf("status notify: %v", err)
		return false
	}
}

func (c *statusCommander) Run(ctx context.Context, line, by string) string {
	s, err := c.secrets()
	var token string
	if err == nil {
		token, err = statusSecret(s, c.m.StatusPage.Secret)
	}
	if err != nil {
		log.Printf("status command: %v", err)
		return "This host cannot post: its status page secret is not set up."
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	client := &statuspage.Client{Pages: statusPagesOf(c.m), Token: token}
	if c.engine != nil {
		client.Notify = hostSender(c.engine)
	}
	return client.Command(ctx, line, by)
}

// statusRelayer posts and withdraws other hosts' maintenance notices on the pages, with this host's token, read at each use so that adding it needs no restart.
type statusRelayer struct {
	m          *manifest.Manifest
	self, home string
}

func (r statusRelayer) Noticer() (statuspage.Noticer, error) {
	s, err := loadHostSecrets("", r.m.Hosts[r.self], r.home)
	if err != nil {
		return nil, err
	}
	token, err := statusSecret(s, r.m.StatusPage.Secret)
	if err != nil {
		return nil, err
	}
	return &statuspage.Client{Pages: statusPagesOf(r.m), Token: token}, nil
}
