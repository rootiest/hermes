// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// A promotion while a database is fetched: past the grace nothing is put over the copy that serves, a service stopped for it is started, and the generation is
// installed if the promotion is undone.
func TestAPromotionStopsADatabaseInstallUnderWay(t *testing.T) {
	w, in := installWorld(t)
	w.fb.PromotedGrace = 20 * time.Millisecond
	var promoted atomic.Bool
	in.Promoted = promoted.Load
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.transit = func(_ http.Header, b []byte) []byte {
		if !promoted.Load() {
			exec(t, w.standby, `INSERT INTO users VALUES (10,'written here'),(11,'x'),(12,'y')`)
			promoted.Store(true) // last: the fetch is given up soon after it, whatever still goes on here
			time.Sleep(300 * time.Millisecond)
		}
		return b
	}
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 5 {
		t.Fatalf("what the promoted copy wrote stays: %d users", n)
	}
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "promoted while the install ran") {
		t.Errorf("recorded: %+v", r)
	}
	promoted.Store(false)
	w.transit = nil
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 {
		t.Errorf("the same generation is installed once not promoted: %d users", n)
	}

	// promoted while the service is being stopped for the replace
	calls := ""
	in.Stop = func(context.Context) error {
		calls += "stop "
		promoted.Store(true)
		time.Sleep(200 * time.Millisecond)
		return nil
	}
	in.Start = func(ctx context.Context) error {
		if ctx.Err() == nil {
			calls += "start"
		}
		return ctx.Err()
	}
	w.newGeneration("S3", `INSERT INTO users VALUES (4,'d')`)
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 || calls != "stop start" {
		t.Errorf("not replaced, and started again: %d users, %s", n, calls)
	}
}

// A move sets the marker itself before it installs the home's last copy: that install is not stopped by it, however long it takes.
func TestAMovesOwnMarkerDoesNotStopItsLastCopy(t *testing.T) {
	w, in := installWorld(t)
	w.fb.PromotedGrace = 20 * time.Millisecond
	in.Promoted = func() bool { return true }
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	w.transit = func(_ http.Header, b []byte) []byte {
		time.Sleep(200 * time.Millisecond)
		return b
	}
	if err := w.fb.InstallNow(bg, "svc", time.Time{}, replicate.TreeOptions{}); err != nil || users(t, w.standby) != 3 {
		t.Errorf("installed whole: %v", err)
	}
}

func TestAPromotionStopsATreeInstallUnderWay(t *testing.T) {
	w := installTreeWorld(t)
	w.fb.PromotedGrace = 20 * time.Millisecond
	var promoted atomic.Bool
	w.fb.Services[0].Install.Promoted = promoted.Load
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		w.put(w.src, f, "home "+f, time.Hour)
		w.put(w.old, f, "old", time.Hour)
	}
	w.onFile = func(rel string) {
		if rel == "b.txt" && !promoted.Load() {
			w.put(w.old, "b.txt", "written here", 0)
			w.put(w.old, "c.txt", "written here", 0)
			promoted.Store(true)
			time.Sleep(300 * time.Millisecond)
		}
	}
	w.generation("S2")
	for f, want := range map[string]string{"a.txt": "home a.txt", "b.txt": "written here", "c.txt": "written here"} {
		if got := read(t, filepath.Join(w.old, f)); got != want {
			t.Errorf("%s: %q, want %q", f, got, want)
		}
	}
	if ents, _ := os.ReadDir(w.old); len(ents) != 3 {
		t.Errorf("nothing half fetched is left: %v", ents)
	}
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "promoted while the install ran") || !strings.Contains(r[0].Summary, "1 of 3 file(s)") {
		t.Errorf("recorded: %+v", r)
	}
}

// An install that ends within the grace is finished: the promotion waits for it and then serves a whole copy.
func TestAPromotionLetsAnInstallThatIsNearlyDoneEnd(t *testing.T) {
	w := installTreeWorld(t)
	var promoted atomic.Bool
	w.fb.Services[0].Install.Promoted = promoted.Load
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		w.put(w.src, f, "home", time.Hour)
	}
	waited := make(chan error, 1)
	w.onFile = func(rel string) {
		if rel == "a.txt" {
			promoted.Store(true)
			go func() {
				err := replicate.WaitAllInstalls(bg, w.fb.Dir, []string{"other", "svc"}, 20*time.Second)
				if _, serr := os.Stat(filepath.Join(w.old, "c.txt")); err == nil {
					err = serr
				}
				waited <- err
			}()
		}
		time.Sleep(100 * time.Millisecond)
	}
	w.generation("S2")
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictInstalled {
		t.Errorf("%+v", r)
	}
	if err := <-waited; err != nil {
		t.Errorf("the wait ends when the copy is whole: %v", err)
	}
}

// One limit for all the services, however many installs run.
func TestTheWaitForSeveralInstallsHasOneLimit(t *testing.T) {
	w, _ := installWorld(t)
	var services []string
	for _, id := range []string{"a", "b", "c", "d"} {
		unlock, err := w.fb.InstallLockForTest(bg, id)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		services = append(services, id)
	}
	began := time.Now()
	err := replicate.WaitAllInstalls(bg, w.fb.Dir, append(services, "free"), 700*time.Millisecond)
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("waited %s", took)
	}
	if err == nil || !strings.Contains(err.Error(), "a: ") || !strings.Contains(err.Error(), "d: ") || strings.Contains(err.Error(), "free") {
		t.Errorf("names what still runs: %v", err)
	}
}

// refusing is a transport whose connections fail for files, as when the owner goes away during a copy.
type refusing struct{ asked atomic.Int64 }

func (r *refusing) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/file") {
		r.asked.Add(1)
		return nil, &net.OpError{Op: "dial", Err: errors.New("no route to host")}
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestATreeInstallGivesUpOnAnOwnerThatStopsAnswering(t *testing.T) {
	w := installTreeWorld(t)
	for _, f := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		w.put(w.src, f, f, time.Hour)
	}
	tr := &refusing{}
	w.fb.Client = &http.Client{Transport: tr}
	w.generation("S2")
	if n := tr.asked.Load(); n != 3 {
		t.Errorf("asked %d times", n)
	}
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "the owner does not answer") {
		t.Errorf("%+v", r)
	}
}
