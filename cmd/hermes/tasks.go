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
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/jobs"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/tasks"
)

// hostTasks is what Hermes runs and watches on this host: its maintenance tasks, and the cron jobs it observes. Either part may be nil.
type hostTasks struct {
	Runner   *tasks.Runner
	Observer *jobs.Observer
	close    func()
}

// newHostTasks opens the state database and builds the tasks and the job observer the manifest asks for. It returns nil (and no error) for a host that has
// neither, so no state database is made for it.
func newHostTasks(m *manifest.Manifest, self, statePath, dockerSocket string, local func() *catalog.View, logf func(string, ...any)) (*hostTasks, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	h := m.Hosts[self]
	if h.Maintenance == nil && len(h.Jobs) == 0 {
		return nil, nil // nothing to run or watch, so no state database
	}
	db, err := state.Open(statePath)
	if err != nil {
		return nil, err
	}
	ht := &hostTasks{close: func() { db.Close() }}
	deps := tasks.Deps{Docker: dockeract.New(dockerSocket), Home: home, State: db, KillSwitch: defaultKillSwitch(),
		Update: func() tasks.Task { return newUpdateTask(m, self, home, db, logf) },
		Digest: func() tasks.Task { return newFleetDigest(m, self, local, db, logf) },
		Notices: func(on func() bool) (tasks.Task, error) {
			return newProviderNotices(m, self, on, local == nil, db, logf)
		}}
	if h.Notify != nil {
		deps.IconFleet, deps.Notify = fleetIconFindings(m, self, local), ntfyNotifier(home, h.Notify.NtfyEnv)
	}
	entries, err := tasks.ForHost(m, self, deps)
	if err != nil {
		db.Close()
		return nil, err
	}
	if len(entries) > 0 {
		ht.Runner = &tasks.Runner{State: db, Entries: entries, KillSwitch: defaultKillSwitch(), LockFile: defaultLockPath(), Logf: logf}
	}
	if len(h.Jobs) > 0 {
		watches, err := jobs.WatchesFor(h, home)
		if err != nil {
			db.Close()
			return nil, err
		}
		ht.Observer = &jobs.Observer{State: db, Watches: watches}
	}
	if ht.Runner == nil && ht.Observer == nil {
		db.Close()
		return nil, nil
	}
	return ht, nil
}

// newTaskRunner is the tasks only, for the command line. It returns nil when the host has no maintenance tasks.
func newTaskRunner(m *manifest.Manifest, self, statePath, dockerSocket string, logf func(string, ...any)) (*tasks.Runner, func(), error) {
	ht, err := newHostTasks(m, self, statePath, dockerSocket, nil, logf)
	if err != nil {
		return nil, nil, err
	}
	if ht == nil {
		return nil, func() {}, nil
	}
	if ht.Runner == nil {
		ht.close()
		return nil, func() {}, nil
	}
	return ht.Runner, ht.close, nil
}

func runTasks(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, tasksUsage)
		return 2
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("tasks "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	manifestPath := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
	statePath := fs.String("state", defaultStatePath(), "state database")
	dockerSocket := fs.String("docker", dockeract.DefaultSocket, "Docker socket")
	var apply, large *bool
	var limit *int
	switch sub {
	case "run":
		apply = fs.Bool("apply", false, "apply the plan (without it the run is a dry-run, recorded)")
		large = fs.Bool("large", false, "allow a plan beyond the bounds (max_objects, max_gb)")
	case "history":
		limit = fs.Int("n", 20, "how many runs to list")
	case "list", "plan", "show":
	case "help", "-h", "--help":
		fmt.Fprint(stdout, tasksUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "hermes tasks: unknown subcommand %q\n\n%s", sub, tasksUsage)
		return 2
	}
	rest, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	need := map[string]int{"plan": 1, "run": 1, "show": 1}[sub]
	if len(rest) != need && !(sub == "history" && len(rest) <= 1) {
		fmt.Fprintf(stderr, "hermes tasks %s: wrong number of arguments\n\n%s", sub, tasksUsage)
		return 2
	}

	mp := *manifestPath
	if mp == "" {
		if mp = defaultManifestPath(); mp == "" {
			fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v); use --manifest\n", manifestSearch())
			return 1
		}
	}
	m, err := loadManifest(mp)
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	self := *host
	if self == "" {
		if self = catalog.Self(m); self == "" {
			fmt.Fprintln(stderr, "hermes: this host's tailnet address is not in the manifest; use --host")
			return 1
		}
	}
	if _, ok := m.Hosts[self]; !ok {
		fmt.Fprintf(stderr, "hermes: host %q is not in the manifest\n", self)
		return 1
	}
	r, closeDB, err := newTaskRunner(m, self, *statePath, *dockerSocket, func(f string, a ...any) {
		if f != "task %s" { // the run's own summary is printed below; keep the rest (a panic's stack)
			fmt.Fprintf(stderr, f+"\n", a...)
		}
	})
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	defer closeDB()
	if r == nil {
		fmt.Fprintf(stderr, "hermes: host %s has no maintenance tasks in the manifest\n", self)
		return 1
	}
	ctx := context.Background()

	switch sub {
	case "list":
		ov, err := r.Status(ctx, nil)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		if ov.KillSwitch {
			fmt.Fprintf(stdout, "KILL SWITCH ON (%s): tasks only plan\n\n", defaultKillSwitch())
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TASK\tMODE\tNOW\tSCHEDULE\tLAST RUN")
		for _, t := range ov.Tasks {
			last := "never"
			if t.Last != nil {
				last = fmt.Sprintf("%s %s (%s, %d objects)", t.Last.Status, t.Last.Started.Format("2006-01-02 15:04 UTC"), t.Last.Mode, t.Last.Objects)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", t.Name, t.Mode, t.Effective, t.Schedule, last)
		}
		tw.Flush()
	case "plan":
		p, err := r.Plan(ctx, rest[0])
		if err != nil {
			return taskErr(stderr, err)
		}
		var total int64
		for _, it := range p.Items {
			total += it.Bytes
		}
		fmt.Fprintf(stdout, "%s: %d objects, %d bytes%s\n", rest[0], len(p.Items), total, note(p.Note))
		printItems(stdout, itemsOf(p))
	case "run":
		if rest[0] == "digest" && *apply {
			noSecrets := ""
			e, db, err := loadNotifyEngine(notifyCommon{manifest: &mp, host: &self, state: statePath, secrets: &noSecrets}, true)
			if err != nil {
				fmt.Fprintf(stderr, "hermes: the digest cannot be sent: %v\n", err)
				return 1
			}
			defer db.Close()
			send := digestSender(e, self)
			taskRouteSend.Store(&send)
		}
		if rest[0] == "provider-notices" && *apply {
			noSecrets := ""
			e, db, err := loadNotifyEngine(notifyCommon{manifest: &mp, host: &self, state: statePath, secrets: &noSecrets}, true)
			if err != nil {
				fmt.Fprintf(stderr, "hermes: the notices cannot be sent: %v\n", err)
				return 1
			}
			defer db.Close()
			send := providerNoticeSender(e, self)
			providerNoticeSend.Store(&send)
		}
		run, err := r.Run(ctx, rest[0], tasks.RunOptions{Apply: *apply, Large: *large, Manual: true})
		if err != nil {
			return taskErr(stderr, err)
		}
		fmt.Fprintf(stdout, "run %d: %s\n", run.ID, tasks.Summary(*run))
		got, _ := r.State.Run(ctx, run.ID)
		if got != nil {
			printItems(stdout, got.Items)
		}
		if run.Status != state.StatusOK {
			return 1
		}
	case "history":
		task := ""
		if len(rest) == 1 {
			task = rest[0]
		}
		runs, err := r.State.Runs(ctx, task, *limit)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "RUN\tTASK\tSTARTED\tMODE\tSTATUS\tOBJECTS\tSUMMARY")
		for _, x := range runs {
			by := ""
			if x.Manual {
				by = " (by hand)"
			}
			sum := x.Summary
			if x.Error != "" {
				sum = x.Error
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s%s\t%s\t%d\t%s\n", x.ID, x.Task, x.Started.Format("2006-01-02 15:04"), x.Mode, by, x.Status, x.Objects, sum)
		}
		tw.Flush()
	case "show":
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			fmt.Fprintf(stderr, "hermes tasks show: %q is not a run number (see `hermes tasks history`)\n", rest[0])
			return 2
		}
		x, err := r.State.Run(ctx, id)
		if err != nil || x == nil {
			fmt.Fprintf(stderr, "hermes: no run %d\n", id)
			return 1
		}
		fmt.Fprintf(stdout, "run %d: %s, started %s, took %s\n  mode %s, applied %v, %d objects, %d bytes\n", x.ID, tasks.Summary(*x),
			x.Started.Format(time.RFC3339), x.Finished.Sub(x.Started).Round(time.Millisecond), x.Mode, x.Applied, x.Objects, x.Bytes)
		printItems(stdout, x.Items)
	}
	return 0
}

const tasksUsage = `usage: hermes tasks <subcommand> [flags]

  list                   the tasks on this host: mode, what they run as now, schedule, last run
  plan <task>            what the task would do now; changes nothing and records nothing
  run <task> [--apply] [--large]
                         run it once by hand and record it. Without --apply it is a dry-run. --apply is refused while
                         ~/.config/hermes/tasks.off exists; --large allows a plan beyond max_objects / max_gb
  history [task] [-n N]  recent runs
  show <run>             one run with every object of its plan and what happened to it

Flags for all: --manifest FILE, --host NAME, --state FILE, --docker SOCKET. Docs: docs/tasks.md.
`

// parseInterspersed parses flags wherever they appear, so `hermes tasks run selftest --apply` works as well as `run --apply selftest`
// (the flag package stops at the first argument that is not a flag, which would silently ignore a trailing --apply).
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func note(n string) string {
	if n == "" {
		return ""
	}
	return " (" + n + ")"
}

func itemsOf(p tasks.Plan) []state.Item {
	out := make([]state.Item, len(p.Items))
	for i, it := range p.Items {
		out[i] = state.Item{Kind: it.Kind, ID: it.ID, Reason: it.Reason, Bytes: it.Bytes}
	}
	return out
}

func printItems(w io.Writer, items []state.Item) {
	for _, it := range items {
		line := fmt.Sprintf("  %-12s %s  (%s", it.Kind, it.ID, it.Reason)
		if it.Bytes > 0 {
			line += fmt.Sprintf(", %d bytes", it.Bytes)
		}
		line += ")"
		if it.Outcome != "" {
			line += " -> " + it.Outcome
		}
		if it.Error != "" {
			line += ": " + it.Error
		}
		fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
}

func taskErr(stderr io.Writer, err error) int {
	switch {
	case errors.Is(err, tasks.ErrUnknownTask):
		fmt.Fprintln(stderr, "hermes: no such task on this host (see `hermes tasks list`)")
	case errors.Is(err, tasks.ErrOff):
		fmt.Fprintln(stderr, "hermes: the task is off on this host (mode: off in the manifest); `hermes tasks plan` still works")
	case errors.Is(err, tasks.ErrKilled):
		fmt.Fprintf(stderr, "hermes: the kill switch is on (%s exists): tasks only plan. Remove the file to allow --apply\n", defaultKillSwitch())
	case errors.Is(err, tasks.ErrBusy):
		fmt.Fprintln(stderr, "hermes: another task run is in progress on this host (the daemon's scheduler or another hand-started run); try again in a moment")
	default:
		fmt.Fprintf(stderr, "hermes: %v\n", err)
	}
	return 1
}

// startTasks runs this host's scheduler in the background until ctx ends, starts watching its cron jobs, and returns what the API and the heartbeat pages
// use (notices: the /notices lines of the jobs that are due within their grace). Failure to open the state database is logged and the daemon carries on
// without them: the heartbeat pages and the catalog must never depend on it.
func startTasks(ctx context.Context, m *manifest.Manifest, self, dockerSocket string, local func() *catalog.View) (status func(context.Context) (any, error), problems, notices func(context.Context) []string, closeFn func()) {
	ht, err := newHostTasks(m, self, defaultStatePath(), dockerSocket, local, log.Printf)
	if err != nil {
		log.Printf("hermes: maintenance tasks and job watching are off: %v", err)
		return nil, nil, nil, func() {}
	}
	if ht == nil {
		return nil, nil, nil, func() {}
	}
	sctx, cancel := context.WithCancel(ctx)
	var sched *tasks.Scheduler
	done := make(chan struct{})
	close(done)
	if r := ht.Runner; r != nil {
		sched = &tasks.Scheduler{R: r}
		sched.Prepare(sctx) // before the API can be asked, so every task already has a next time
		done = make(chan struct{})
		go func() { sched.Run(sctx); close(done) }()
		for _, e := range r.Entries {
			log.Printf("hermes: task %s: mode %s, schedule %s (state %s)", e.Task.Name(), e.Cfg.Mode, e.Cfg.Schedule, defaultStatePath())
		}
		if r.Killed() {
			log.Printf("hermes: the kill switch %s is on: tasks only plan", defaultKillSwitch())
		}
	}
	if o := ht.Observer; o != nil {
		if err := o.Start(sctx); err != nil {
			log.Printf("hermes: noting the watched jobs: %v", err)
		}
		for _, w := range o.Watches {
			how := "through hermes-job"
			if w.Artifact != "" {
				how = "by its file " + w.Artifact
			}
			log.Printf("hermes: job %s: watched %s, must succeed %s", w.Name, how, w.Describe())
		}
	}
	status = func(ctx context.Context) (any, error) {
		resp := struct {
			tasks.Overview
			Jobs []jobs.Status `json:"jobs"`
		}{Overview: tasks.Overview{Tasks: []tasks.TaskStatus{}}, Jobs: []jobs.Status{}}
		if ht.Runner != nil {
			ov, err := ht.Runner.Status(ctx, sched)
			if err != nil {
				return nil, err
			}
			resp.Overview = ov
		}
		if ht.Observer != nil {
			js, err := ht.Observer.Statuses(ctx)
			if err != nil {
				return nil, err
			}
			resp.Jobs = js
		}
		return resp, nil
	}
	problems = func(ctx context.Context) []string {
		var out []string
		if ht.Runner != nil {
			out = append(out, ht.Runner.Problems(ctx)...)
		}
		if ht.Observer != nil {
			out = append(out, ht.Observer.Problems(ctx)...)
		}
		sort.Strings(out)
		return out
	}
	if ht.Observer != nil {
		notices = ht.Observer.Notices
	}
	var once sync.Once
	// safe to call twice: the daemon drains the tasks first when it stops (a run in progress may wait for its step, hermes #366), then defers it
	return status, problems, notices, func() { once.Do(func() { cancel(); <-done; ht.close() }) }
}
