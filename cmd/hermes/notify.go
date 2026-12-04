// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

const notifyUsage = `usage:
  hermes notify [flags] [BODY]         send a notification (BODY from the arguments, or from stdin when piped)
  hermes notify check [--send]         is every notifier set up on this host (and with --send, does each endpoint take a message)
  hermes notify log [-n N] [--json]    the recent notifications and what became of them

send flags:
  --severity S    one of info (quiet), notice, warn, critical (default info)
  --title T       a title
  --key K         messages with the same key and severity inside the dedupe window are sent once
  --no-dedupe     send even if the key was sent inside the window
  --route R       a named route of the manifest instead of the severity's
  --source S      who is sending (host/component; the host is added when missing)
  --tags a,b      tags
  --timeout D     give up after D (default 30s)
  --json          print the receipt as JSON

common flags: --manifest FILE, --host NAME, --state FILE, --secrets FILE
exit status: 0 when the message was delivered, queued for retry (no notifier took it yet: the daemon keeps trying, and asks the other hosts to send it), suppressed as a duplicate, rate limited or held by a maintenance window (docs/maintenance.md); 1 when it is not valid or the notifiers cannot be set up. A script that must never fail adds || true.
`

// notifyStdin is what a piped message body is read from.
var notifyStdin io.Reader = os.Stdin

func runNotify(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "check":
			return runNotifyCheck(args[1:], stdout, stderr)
		case "log":
			return runNotifyLog(args[1:], stdout, stderr)
		case "help", "-h", "--help":
			fmt.Fprint(stdout, notifyUsage)
			return 0
		}
	}
	return runNotifySend(args, stdout, stderr)
}

type notifyCommon struct {
	manifest, host, state, secrets *string
}

func notifyCommonFlags(fs *flag.FlagSet) notifyCommon {
	return notifyCommon{
		manifest: fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)"),
		host:     fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)"),
		state:    fs.String("state", defaultStatePath(), "state database"),
		secrets:  fs.String("secrets", "", "notification secrets file (default: the manifest's hosts.<h>.notify.secrets, then ~/.config/hermes/notify-secrets.yaml)"),
	}
}

// loadNotifyEngine reads the manifest and this host's secrets and builds the engine. The state database is opened (and returned, for the caller to close)
// only when withState is true.
func loadNotifyEngine(c notifyCommon, withState bool) (*notify.Engine, *state.DB, error) {
	m, self, err := manifestAndSelf(*c.manifest, *c.host)
	if err != nil {
		return nil, nil, err
	}
	h := m.Hosts[self]
	home, _ := os.UserHomeDir()
	secrets, err := loadHostSecrets(*c.secrets, h, home)
	if err != nil {
		return nil, nil, err
	}
	var db *state.DB
	if withState {
		if db, err = state.Open(*c.state); err != nil {
			return nil, nil, err
		}
	}
	e, err := notify.New(notify.Config{Manifest: m, Self: self, Home: home, Secrets: secrets, Store: db})
	if err == nil {
		useHostKey(e, m, self)
		useMaintenance(e)
	}
	if err != nil {
		if db != nil {
			db.Close()
		}
		return nil, nil, err
	}
	return e, db, nil
}

// loadHostSecrets reads the host's secrets file: the one asked for (it must exist), the manifest's, or the default when there is one. A host with none has no
// secrets, which is fine for notifiers that name none.
func loadHostSecrets(flagPath string, h manifest.Host, home string) (*notify.Secrets, error) {
	path, must := flagPath, flagPath != ""
	if path == "" && h.Notify != nil && h.Notify.Secrets != "" {
		path, must = h.Notify.Secrets, true
		if !filepath.IsAbs(path) && home != "" {
			path = filepath.Join(home, path)
		}
	}
	if path == "" {
		path = defaultNotifySecrets()
	}
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) && !must {
			return nil, nil
		}
		return nil, err
	}
	return notify.LoadSecrets(path)
}

func runNotifySend(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := notifyCommonFlags(fs)
	severity := fs.String("severity", manifest.SeverityInfo, "info, notice, warn or critical")
	title := fs.String("title", "", "title")
	key := fs.String("key", "", "dedupe and rate-limit key")
	noDedupe := fs.Bool("no-dedupe", false, "send even if the key was sent inside the dedupe window")
	route := fs.String("route", "", "a named route")
	source := fs.String("source", "", "who is sending")
	tags := fs.String("tags", "", "comma-separated tags")
	timeout := fs.Duration("timeout", notify.DefaultTimeout, "give up after this long")
	asJSON := fs.Bool("json", false, "print the receipt as JSON")
	rest, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	body := strings.TrimSpace(strings.Join(rest, " "))
	if body == "" && len(rest) == 0 {
		if b, err := io.ReadAll(io.LimitReader(notifyStdin, 64<<10)); err == nil {
			body = strings.TrimSpace(string(b))
		}
	}
	if body == "" && *title == "" {
		fmt.Fprint(stderr, notifyUsage)
		return 2
	}
	var tagList []string
	for _, t := range strings.Split(*tags, ",") {
		if t = strings.TrimSpace(t); t != "" {
			tagList = append(tagList, t)
		}
	}
	e, db, err := loadNotifyEngine(c, true)
	if err != nil {
		fmt.Fprintf(stderr, "hermes notify: %v\n", err)
		return 1
	}
	defer db.Close()
	e.Timeout = *timeout
	rc, err := e.Send(context.Background(), notify.Message{Source: *source, Severity: *severity, Route: *route, Key: *key, Title: *title, Body: body,
		Tags: tagList, NoDedupe: *noDedupe})
	if err != nil {
		fmt.Fprintf(stderr, "hermes notify: %v\n", err)
		return 1
	}
	if *asJSON {
		if code := printJSON(stdout, stderr, rc); code != 0 {
			return code
		}
	} else {
		fmt.Fprintf(stdout, "notification %d: %s (route %s)", rc.ID, rc.Status, rc.Route)
		if rc.Error != "" {
			fmt.Fprintf(stdout, ": %s", rc.Error)
		}
		fmt.Fprintln(stdout)
	}
	if rc.Status == state.NotifyFailed {
		return 1
	}
	return 0
}

func runNotifyCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notify check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := notifyCommonFlags(fs)
	probe := fs.Bool("send", false, "send a quiet info message to every endpoint")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parseInterspersed(fs, args); err != nil {
		return 2
	}
	e, _, err := loadNotifyEngine(c, false)
	if err != nil {
		fmt.Fprintf(stderr, "hermes notify check: %v\n", err)
		return 1
	}
	entries := e.Check(context.Background(), *probe)
	if len(entries) == 0 {
		fmt.Fprintln(stderr, "hermes notify check: no notifiers are declared in the manifest (and this host has no ntfy_env)")
		return 1
	}
	failed := false
	for _, en := range entries {
		failed = failed || en.Status == "fail"
	}
	if *asJSON {
		if code := printJSON(stdout, stderr, entries); code != 0 {
			return code
		}
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NOTIFIER\tKIND\tENDPOINT\tSTATUS\tDETAIL")
		for _, en := range entries {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", en.Notifier, en.Kind, en.Endpoint, en.Status, en.Error)
		}
		tw.Flush()
		if !*probe {
			fmt.Fprintln(stdout, "nothing was sent: \"configured\" means the secret is here and the endpoint looks right; --send tries each one")
		}
	}
	if failed {
		return 1
	}
	return 0
}

func runNotifyLog(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notify log", flag.ContinueOnError)
	fs.SetOutput(stderr)
	statePath := fs.String("state", defaultStatePath(), "state database")
	limit := fs.Int("n", 20, "how many notifications to list")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parseInterspersed(fs, args); err != nil {
		return 2
	}
	db, err := state.Open(*statePath)
	if err != nil {
		fmt.Fprintf(stderr, "hermes notify log: %v\n", err)
		return 1
	}
	defer db.Close()
	msgs, err := db.Notifications(context.Background(), *limit)
	if err != nil {
		fmt.Fprintf(stderr, "hermes notify log: %v\n", err)
		return 1
	}
	if *asJSON {
		return printJSON(stdout, stderr, msgs)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tWHEN (UTC)\tSOURCE\tSEVERITY\tROUTE\tSTATUS\tKEY\tTITLE")
	for _, m := range msgs {
		status := m.Status
		switch {
		case m.SuppressedCount > 0 && m.Status == state.NotifyDelivered:
			status += fmt.Sprintf(" (+%d suppressed)", m.SuppressedCount)
		case m.Status == state.NotifyQueued:
			status += fmt.Sprintf(" (%d retries, until %s)", m.Retries, m.Expires.UTC().Format("Jan 2 15:04"))
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, m.Created.Format(time.DateTime), m.Source, m.Severity, m.Route, status, m.Key, m.Title)
	}
	tw.Flush()
	return 0
}

// manifestAndSelf reads the manifest (mp, or the default one) and finds this host in it (self, or by its tailnet address).
func manifestAndSelf(mp, self string) (*manifest.Manifest, string, error) {
	if mp == "" {
		if mp = defaultManifestPath(); mp == "" {
			return nil, "", fmt.Errorf("no manifest found (looked in %v); use --manifest", manifestSearch())
		}
	}
	m, err := loadManifest(mp)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		return nil, "", err
	}
	if self == "" {
		if self = catalog.Self(m); self == "" {
			return nil, "", errors.New("this host's tailnet address is not in the manifest; use --host")
		}
	}
	if _, ok := m.Hosts[self]; !ok {
		return nil, "", fmt.Errorf("host %q is not in the manifest", self)
	}
	return m, self, nil
}
