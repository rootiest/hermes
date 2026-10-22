// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

type fakeCrontab struct {
	text     string
	writeErr error
	writes   int
}

func (c *fakeCrontab) Read() (string, error) { return c.text, nil }
func (c *fakeCrontab) Write(s string) error {
	if c.writeErr != nil {
		return c.writeErr
	}
	c.text, c.writes = s, c.writes+1
	return nil
}

const watcherCrontab = `*/5 * * * * $HOME/.local/share/hermes/hermes-job pull-rev -- $HOME/docker/failover/pull-rev.sh >/dev/null 2>&1
* * * * * $HOME/.local/share/hermes/hermes-job watch-rev -- $HOME/docker/failover/watch-rev.sh >/dev/null 2>&1
@reboot sleep 25 && $HOME/docker/failover/boot-guard.sh a >/dev/null 2>&1
`

type handoverRig struct {
	h       *Handover
	ct      *fakeCrontab
	dir     string
	backups []string
	locks   []string
	obs     Obs
	inLock  func() // runs while the watcher's lock is held (what a running watcher might have left)
}

func newHandoverRig(t *testing.T) *handoverRig {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 10, 22, 12, 30, 0, 0, time.UTC)
	r := &handoverRig{ct: &fakeCrontab{text: watcherCrontab}, dir: dir, obs: Obs{HTTP: Up, Tailscale: Up, Pool: PoolHealthy}}
	data := t.TempDir()
	r.h = &Handover{Group: "b", Script: filepath.Join(dir, "watch-rev.sh"), Dir: dir, LockName: ".watch.lock", Marker: filepath.Join(dir, "PROMOTED-REV"),
		File: TakeoverPath(data, "b"), ReadyFile: ReadyPath(data, "b"), RunLock: filepath.Join(data, "live-b.lock"), By: "test", DB: db,
		Observe:    func(context.Context) Obs { return r.obs },
		PlansBuild: func() error { return nil },
		Crontab:    r.ct,
		Flock: func(path string, _ time.Duration) (func(), error) {
			r.locks = append(r.locks, filepath.Base(path))
			if r.inLock != nil {
				r.inLock()
			}
			return func() {}, nil
		},
		Backup: func(label, content string) (string, error) {
			r.backups = append(r.backups, label+"\n"+content)
			return "/kept/" + label, nil
		},
		Now: func() time.Time { return now }}
	if err := os.WriteFile(r.h.ReadyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(r.h.ReadyFile, now, now)
	return r
}

func (r *handoverRig) touch(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func refused(t *testing.T, err error, want string) {
	t.Helper()
	var ref *Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), want) {
		t.Fatalf("want a refusal mentioning %q, got %v", want, err)
	}
}

func TestATakeoverSwitchesTheWatcherOffAndHermesOn(t *testing.T) {
	r := newHandoverRig(t)
	if err := r.h.Takeover(context.Background()); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(r.ct.text, "\n")
	if !strings.HasPrefix(lines[1], "#takeover b 20261022T1230Z: * * * * * ") || !strings.Contains(lines[1], "watch-rev.sh") {
		t.Errorf("the watcher's line is commented out, marked as the takeover's: %q", lines[1])
	}
	if lines[0] != strings.Split(watcherCrontab, "\n")[0] || lines[2] != strings.Split(watcherCrontab, "\n")[2] {
		t.Errorf("no other line changes: %q", r.ct.text)
	}
	if len(r.backups) != 1 || !strings.HasSuffix(r.backups[0], watcherCrontab) {
		t.Errorf("the crontab was kept as it was: %v", r.backups)
	}
	if r.locks[0] != ".watch.lock" {
		t.Errorf("under the watcher's own lock: %v", r.locks)
	}
	tk, on, err := ReadTakeover(r.h.File)
	if err != nil || !on || tk.By != "test" {
		t.Fatalf("the takeover file: %+v %v %v", tk, on, err)
	}
	refused(t, r.h.Takeover(context.Background()), "already taken over")
}

func TestATakeoverRefusesUnlessTheGroupIsIdleAndChangesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(t *testing.T, r *handoverRig)
		want  string
	}{
		"a request is open":      {func(t *testing.T, r *handoverRig) { r.touch(t, ".req-id") }, "in the middle of something (.req-id)"},
		"the home was seen down": {func(t *testing.T, r *handoverRig) { r.touch(t, ".down-since") }, ".down-since"},
		"promoted":               {func(t *testing.T, r *handoverRig) { r.touch(t, "PROMOTED-REV") }, "the promoted marker"},
		"the home is down":       {func(t *testing.T, r *handoverRig) { r.obs = Obs{HTTP: Down, Tailscale: Up, Pool: PoolHealthy} }, "not healthy"},
		"the pool is unknown":    {func(t *testing.T, r *handoverRig) { r.obs.Pool = PoolUnknown }, "not healthy"},
		"the kill switch":        {func(t *testing.T, r *handoverRig) { r.h.Killed = func() bool { return true } }, "kill switch"},
		"a plan cannot be built": {func(t *testing.T, r *handoverRig) { r.h.PlansBuild = func() error { return errors.New("no room") } }, "no room"},
		"no live decider":        {func(t *testing.T, r *handoverRig) { os.Remove(r.h.ReadyFile) }, "not running here"},
		"a stale live decider": {func(t *testing.T, r *handoverRig) {
			old := r.h.now().Add(-time.Hour)
			os.Chtimes(r.h.ReadyFile, old, old)
		}, "not running here"},
		"the wrong host's watcher": {func(t *testing.T, r *handoverRig) { r.ct.text = "* * * * * something-else\n" }, "no cron line mentions watch-rev.sh"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoverRig(t)
			c.setup(t, r)
			before := r.ct.text
			refused(t, r.h.Takeover(context.Background()), c.want)
			if r.ct.text != before || r.ct.writes != 0 || len(r.backups) != 0 {
				t.Errorf("nothing is changed: %q", r.ct.text)
			}
			if _, on, _ := ReadTakeover(r.h.File); on {
				t.Error("no takeover file")
			}
		})
	}
}

func TestAWatcherThatLeavesStateWhileWeWaitForItsLockIsNotTakenOver(t *testing.T) {
	r := newHandoverRig(t)
	r.inLock = func() { r.touch(t, ".req-id") } // a run that was going when we asked ends having opened a request
	refused(t, r.h.Takeover(context.Background()), ".req-id")
	if r.ct.text != watcherCrontab || r.ct.writes != 0 {
		t.Errorf("the crontab is as it was: %q", r.ct.text)
	}
	if _, on, _ := ReadTakeover(r.h.File); on {
		t.Error("no takeover file")
	}
}

func TestAWatcherThatNeverFinishesRefusesTheTakeover(t *testing.T) {
	r := newHandoverRig(t)
	r.h.Flock = func(string, time.Duration) (func(), error) { return nil, ErrLockBusy }
	refused(t, r.h.Takeover(context.Background()), "did not finish")
	if r.ct.writes != 0 {
		t.Error("nothing is changed")
	}
}

func TestIfTheTakeoverFileCannotBeWrittenTheWatcherGoesBackOn(t *testing.T) {
	r := newHandoverRig(t)
	dir := filepath.Dir(r.h.File)
	os.Chmod(dir, 0o500) // a data directory it cannot write to
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	err := r.h.Takeover(context.Background())
	if err == nil || errors.As(err, new(*Refusal)) {
		t.Fatalf("a failure, not a refusal: %v", err)
	}
	if r.ct.text != watcherCrontab {
		t.Errorf("Hermes is not on, so the watcher's line is back exactly as it was: %q", r.ct.text)
	}
}

func TestAHandbackPutsTheWatcherBackExactly(t *testing.T) {
	r := newHandoverRig(t)
	if err := r.h.Takeover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.h.Handback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.ct.text != watcherCrontab {
		t.Errorf("the crontab is as it was before the takeover:\n%q\n%q", r.ct.text, watcherCrontab)
	}
	if _, on, _ := ReadTakeover(r.h.File); on {
		t.Error("the takeover file is gone")
	}
	if r.locks[len(r.locks)-1] != "live-b.lock" {
		t.Errorf("a handback waits for a live run in progress: %v", r.locks)
	}
	refused(t, r.h.Handback(context.Background()), "is not taken over")
}

func TestAHandbackRefusesWhileHermesHasSomethingOpen(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		setup func(t *testing.T, r *handoverRig)
		want  string
	}{
		"promoted": {func(t *testing.T, r *handoverRig) { r.liveState(t, State{Promoted: true}) }, "is promoted"},
		"a request is open": {func(t *testing.T, r *handoverRig) {
			r.liveState(t, State{Promote: &Request{ID: "x"}})
		}, "a request is open"},
		"the home is down":  {func(t *testing.T, r *handoverRig) { r.liveState(t, State{DownSince: r.h.now()}) }, "is down"},
		"a plan is running": {func(t *testing.T, r *handoverRig) { r.plan(t, state.PlanRunning) }, "is running"},
		"a plan failed":     {func(t *testing.T, r *handoverRig) { r.plan(t, state.PlanFailed) }, "needs a person"},
		"the marker is set": {func(t *testing.T, r *handoverRig) { r.touch(t, "PROMOTED-REV") }, "marker is set"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoverRig(t)
			if err := r.h.Takeover(ctx); err != nil {
				t.Fatal(err)
			}
			c.setup(t, r)
			taken := r.ct.text
			refused(t, r.h.Handback(ctx), c.want)
			if r.ct.text != taken {
				t.Error("the crontab is not touched")
			}
			if _, on, _ := ReadTakeover(r.h.File); !on {
				t.Error("Hermes still decides")
			}
		})
	}
}

func TestAHandbackThatCannotPutTheLineBackKeepsHermesOn(t *testing.T) {
	r := newHandoverRig(t)
	if err := r.h.Takeover(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.ct.writeErr = errors.New("crontab: read-only")
	err := r.h.Handback(context.Background())
	if err == nil || errors.As(err, new(*Refusal)) || !strings.Contains(err.Error(), "Hermes still decides") {
		t.Fatalf("%v", err)
	}
	if _, on, _ := ReadTakeover(r.h.File); !on {
		t.Error("the watcher is not back, so Hermes stays on")
	}
}

func TestOnlyTheTakeoversLinesAreRestored(t *testing.T) {
	ct := "#takeover b 20261022T1230Z: * * * * * watch-rev.sh\n#takeover a 20261022T1230Z: * * * * * watch-fwd.sh\n# watch-rev.sh was here\n"
	got, n := RestoreWatcher(ct, "b")
	if n != 1 || got != "* * * * * watch-rev.sh\n#takeover a 20261022T1230Z: * * * * * watch-fwd.sh\n# watch-rev.sh was here\n" {
		t.Errorf("%d %q", n, got)
	}
	if a, c := WatcherLines("#REPLACED-BY-watch-fwd# * * * * * $HOME/docker/standby/watch.sh\n", "docker/failover/watch-fwd.sh"); a != 0 || c != 0 {
		t.Errorf("another script's old line is not the watcher's: %d %d", a, c)
	}
}

func (r *handoverRig) liveState(t *testing.T, st State) {
	t.Helper()
	b, _ := json.Marshal(st)
	if err := r.h.DB.SaveShadow(context.Background(), LiveStateKey("b"), b, r.h.now()); err != nil {
		t.Fatal(err)
	}
}

func (r *handoverRig) plan(t *testing.T, status string) {
	t.Helper()
	p := state.Plan{ID: "b-promote-1", Group: "b", Kind: "promote", Created: r.h.now()}
	if err := r.h.DB.CreatePlan(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if status != state.PlanRunning {
		if err := r.h.DB.UpdatePlan(context.Background(), p.ID, 0, status, "x", r.h.now()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestATakeoverIsRefusedWhileTheStandbyIsNotReady(t *testing.T) {
	r := newHandoverRig(t)
	r.h.Standby = func(context.Context) ([]string, error) {
		return []string{"gitea: network: external network hooks_net does not exist on heracles", "kutt/server: build: the image kutt-server:latest is neither on heracles nor buildable there"}, nil
	}
	err := r.h.Takeover(context.Background())
	refused(t, err, "the standby is not ready: gitea: network: external network hooks_net")
	if !strings.Contains(err.Error(), "kutt/server: build") {
		t.Errorf("every failing service is named: %v", err)
	}
	if r.ct.writes != 0 {
		t.Error("nothing was changed")
	}
	r.h.Standby = func(context.Context) ([]string, error) { return nil, errors.New("docker is not answering") }
	refused(t, r.h.Takeover(context.Background()), "readiness check could not run")
	r.h.Standby = func(context.Context) ([]string, error) { return nil, nil }
	if err := r.h.Takeover(context.Background()); err != nil {
		t.Errorf("a ready standby: %v", err)
	}
}
