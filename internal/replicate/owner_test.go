// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type ownerEnv struct {
	o     *Owner
	stamp string
	live  string
	logs  *[]string
}

func newOwner(t *testing.T, subjects ...string) *ownerEnv {
	t.Helper()
	root := t.TempDir()
	live := filepath.Join(root, "live")
	os.MkdirAll(live, 0o755)
	var subs []Subject
	for _, n := range subjects {
		p := filepath.Join(live, n)
		db, err := sql.Open("sqlite", "file:"+p)
		if err != nil {
			t.Fatal(err)
		}
		db.Exec(`CREATE TABLE t (x)`)
		db.Exec(`INSERT INTO t VALUES (1)`)
		db.Close()
		subs = append(subs, Subject{Name: n, Src: p})
	}
	stamp := filepath.Join(root, "STAMP")
	os.WriteFile(stamp, []byte("2026-10-17T12:00:00+00:00\n"), 0o644)
	var logs []string
	o := &Owner{
		Services: []OwnerService{{Name: "svc", Subjects: subs, Stamp: stamp, To: []string{"heracles"}}},
		Out:      filepath.Join(root, "out"), Wait: time.Second, Keep: 3,
		Logf: func(f string, a ...any) {
			logs = append(logs, strings.TrimSpace(strings.ReplaceAll(sprintf(f, a...), "\n", " ")))
		},
	}
	if err := o.Start(); err != nil {
		t.Fatal(err)
	}
	return &ownerEnv{o: o, stamp: stamp, live: live, logs: &logs}
}

func sprintf(f string, a ...any) string { return strings.TrimSpace(fmt.Sprintf(f, a...)) }

func (e *ownerEnv) setStamp(t *testing.T, v string) {
	t.Helper()
	if err := os.WriteFile(e.stamp, []byte(v+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTheOwnerSnapshotsWhenTheStampChangesAndOnlyThen(t *testing.T) {
	e := newOwner(t, "a.db", "b.db")
	e.o.Tick(bg)
	c := e.o.Current("svc")
	if c == nil || c.Stamp != "2026-10-17T12:00:00+00:00" || len(c.Snapshots) != 2 || len(c.Errors) != 0 {
		t.Fatalf("the first tick snapshots what is there: %+v", c)
	}
	first := c.Gen
	e.o.Tick(bg)
	e.o.Tick(bg)
	if got := e.o.Generations("svc"); len(got) != 1 {
		t.Errorf("an unchanged stamp snapshots nothing more: %v", got)
	}
	e.setStamp(t, "2026-10-17T12:05:00+00:00")
	e.o.Tick(bg)
	c2 := e.o.Current("svc")
	if c2.Gen == first || c2.Stamp != "2026-10-17T12:05:00+00:00" || len(e.o.Generations("svc")) != 2 {
		t.Errorf("a new stamp is a new generation: %+v", c2)
	}
	// What was written is a real, checked snapshot with the hash the index says.
	f, sn, err := e.o.Open("svc", c2.Gen, "a.db")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := Digest(bg, filepath.Join(e.o.Out, "svc", c2.Gen, "a.db"), time.Second)
	if err != nil || d.Tables["t"].Rows != 1 || sn.Name != "a.db" || sn.Bytes == 0 || len(sn.SHA256) != 64 {
		t.Errorf("snapshot: %+v %+v %v", sn, d, err)
	}
	b, _ := os.ReadFile(filepath.Join(e.o.Out, "svc", c2.Gen, "index.json"))
	if !strings.Contains(string(b), c2.Gen) || !strings.Contains(string(b), "a.db") {
		t.Errorf("the index is written beside the snapshots: %s", b)
	}
}

func TestAnUnreadableStampSnapshotsNothingAndSaysSoOnce(t *testing.T) {
	e := newOwner(t, "a.db")
	os.Remove(e.stamp)
	e.o.Tick(bg)
	e.o.Tick(bg)
	e.o.Tick(bg)
	if e.o.Current("svc") != nil {
		t.Error("without a stamp there is no way to pair a snapshot with the old one: nothing is taken")
	}
	n := 0
	for _, l := range *e.logs {
		if strings.Contains(l, "cannot read the stamp") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("said once, not every five seconds: %d times in %v", n, *e.logs)
	}
	e.setStamp(t, "back")
	e.o.Tick(bg)
	if e.o.Current("svc") == nil {
		t.Error("it recovers when the stamp comes back")
	}
}

func TestOneBrokenDatabaseDoesNotStopTheOthers(t *testing.T) {
	e := newOwner(t, "good.db", "bad.db")
	os.WriteFile(filepath.Join(e.live, "bad.db"), []byte(strings.Repeat("not a database ", 100)), 0o644)
	e.o.Tick(bg)
	c := e.o.Current("svc")
	if c == nil || len(c.Snapshots) != 1 || c.Snapshots[0].Name != "good.db" || c.Errors["bad.db"] == "" {
		t.Fatalf("the good one is served, the bad one is reported: %+v", c)
	}
	if _, _, err := e.o.Open("svc", c.Gen, "bad.db"); err == nil {
		t.Error("what could not be snapshotted cannot be fetched")
	}
}

func TestOnlyTheNewestGenerationsAreKept(t *testing.T) {
	e := newOwner(t, "a.db")
	var gens []string
	for i := 0; i < 6; i++ {
		e.setStamp(t, sprintf("stamp-%d", i))
		e.o.Tick(bg)
		gens = append(gens, e.o.Current("svc").Gen)
	}
	held := e.o.Generations("svc")
	if len(held) != 3 {
		t.Fatalf("keeps 3: %v", held)
	}
	ents, _ := os.ReadDir(filepath.Join(e.o.Out, "svc"))
	if len(ents) != 3 {
		t.Errorf("the old ones are removed from disk too: %d directories", len(ents))
	}
	if _, _, err := e.o.Open("svc", gens[0], "a.db"); err == nil {
		t.Error("an old generation is gone")
	}
	if f, _, err := e.o.Open("svc", gens[5], "a.db"); err != nil {
		t.Errorf("the newest is there: %v", err)
	} else {
		f.Close()
	}
	// A fetch that has a file open keeps reading it when its generation is dropped.
	f, _, err := e.o.Open("svc", gens[3], "a.db")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := 6; i < 9; i++ {
		e.setStamp(t, sprintf("stamp-%d", i))
		e.o.Tick(bg)
	}
	if _, err := f.Stat(); err != nil {
		t.Error(err)
	}
	buf := make([]byte, 16)
	if n, err := f.Read(buf); n == 0 || err != nil {
		t.Errorf("the open file is still readable: %d %v", n, err)
	}
}

func TestWithoutAStampTheOwnerSnapshotsOnATimer(t *testing.T) {
	e := newOwner(t, "a.db")
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	e.o.Now = func() time.Time { return now }
	e.o.Services[0].Stamp, e.o.Services[0].Every = "", 5*time.Minute
	e.o.Tick(bg)
	if len(e.o.Generations("svc")) != 1 {
		t.Fatal("the first tick snapshots")
	}
	now = now.Add(4 * time.Minute)
	e.o.Tick(bg)
	if len(e.o.Generations("svc")) != 1 {
		t.Error("not due yet")
	}
	now = now.Add(time.Minute)
	e.o.Tick(bg)
	if len(e.o.Generations("svc")) != 2 {
		t.Errorf("due at the interval: %v", e.o.Generations("svc"))
	}
}

func TestOpenNeverUsesItsArgumentsAsPaths(t *testing.T) {
	e := newOwner(t, "a.db")
	e.o.Tick(bg)
	gen := e.o.Current("svc").Gen
	secret := filepath.Join(e.o.Out, "svc", "secret.txt")
	os.WriteFile(secret, []byte("do not serve"), 0o600)
	for _, c := range []struct{ svc, gen, name string }{
		{"svc", gen, "../secret.txt"}, {"svc", gen, "index.json"}, {"svc", gen, "a.db/../../secret.txt"}, {"svc", gen, ""},
		{"svc", "../svc/" + gen, "a.db"}, {"svc", ".", "a.db"}, {"other", gen, "a.db"}, {"..", gen, "a.db"},
	} {
		if f, _, err := e.o.Open(c.svc, c.gen, c.name); err == nil {
			f.Close()
			t.Errorf("Open(%q, %q, %q) must be refused", c.svc, c.gen, c.name)
		}
	}
}

func TestAllowedIsTheServicesFallbacksOnly(t *testing.T) {
	e := newOwner(t, "a.db")
	for _, c := range []struct {
		svc, host string
		want      bool
	}{{"svc", "heracles", true}, {"svc", "atlas", false}, {"svc", "", false}, {"nope", "heracles", false}} {
		if got := e.o.Allowed(c.svc, c.host); got != c.want {
			t.Errorf("Allowed(%q, %q) = %v", c.svc, c.host, got)
		}
	}
}

func TestStartRemovesWhatACrashedRunLeft(t *testing.T) {
	e := newOwner(t, "a.db")
	dir := filepath.Join(e.o.Out, "svc")
	os.MkdirAll(filepath.Join(dir, ".tmp-20261017T000000Z-abc"), 0o700)
	os.MkdirAll(filepath.Join(dir, "20261017T000000Z-old"), 0o700)
	if err := e.o.Start(); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("debris and generations of an earlier run are removed: %v", ents)
	}
	if e.o.Current("svc") != nil {
		t.Error("nothing is served until a snapshot has been taken")
	}
}

func TestRunTakesTheFirstSnapshotAndStopsWithItsContext(t *testing.T) {
	e := newOwner(t, "a.db")
	e.o.Poll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { e.o.Run(ctx); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for e.o.Current("svc") == nil {
		if time.Now().After(deadline) {
			t.Fatal("no snapshot within 3 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
	st := e.o.Status()
	if len(st) != 1 || st[0]["service"] != "svc" || st[0]["gen"] == nil {
		t.Errorf("status: %+v", st)
	}
}

func TestCurrentReturnsACopy(t *testing.T) {
	e := newOwner(t, "a.db")
	e.o.Tick(bg)
	c := e.o.Current("svc")
	c.Stamp = "tampered"
	c.Snapshots[0].SHA256 = "tampered"
	if again := e.o.Current("svc"); again.Stamp == "tampered" || again.Snapshots[0].SHA256 == "tampered" {
		t.Errorf("the owner's own record is not shared: %+v", again)
	}
}

func TestOnlyASnapshotTakenRightAfterTheStampIsPaired(t *testing.T) {
	e := newOwner(t, "a.db")
	// The owner starts four minutes after the old job finished: the stamp it finds is old.
	old := time.Now().Add(-4 * time.Minute)
	os.Chtimes(e.stamp, old, old)
	e.o.Tick(bg)
	c := e.o.Current("svc")
	if c == nil || c.Paired {
		t.Fatalf("the snapshot made at startup is not paired with a stamp from four minutes ago: %+v", c)
	}
	if d := c.StampAt.Sub(old); d < -time.Second || d > time.Second {
		t.Errorf("the stamp's time is recorded: %v against %v", c.StampAt, old)
	}
	// The old job runs again: its stamp is new, so this snapshot is paired.
	e.setStamp(t, "next")
	e.o.Tick(bg)
	if c := e.o.Current("svc"); !c.Paired || c.Stamp != "next" {
		t.Errorf("a snapshot taken right after a new stamp: %+v", c)
	}
	// A snapshot that takes too long to be made after the stamp is not paired either.
	e.o.Pairing = time.Nanosecond
	e.setStamp(t, "slow")
	time.Sleep(5 * time.Millisecond)
	e.o.Tick(bg)
	if c := e.o.Current("svc"); c.Paired {
		t.Errorf("outside the pairing window: %+v", c)
	}
	// With no stamp to pair with (a timer), every snapshot is paired by definition.
	e2 := newOwner(t, "a.db")
	e2.o.Services[0].Stamp, e2.o.Services[0].Every = "", time.Minute
	e2.o.Tick(bg)
	if c := e2.o.Current("svc"); !c.Paired || !c.StampAt.IsZero() {
		t.Errorf("timer mode: %+v", c)
	}
}

func TestASubjectCanBeFetchedInsteadOfReadInPlace(t *testing.T) {
	e := newOwner(t, "a.db")
	// A database that only a container can read: Fetch writes a copy where it is told.
	fetched := 0
	e.o.Services[0].Subjects = append(e.o.Services[0].Subjects,
		Subject{Name: "volume.db", Fetch: func(_ context.Context, dst string) error {
			fetched++
			return copyFile(filepath.Join(e.live, "a.db"), dst)
		}},
		Subject{Name: "gone.db", Fetch: func(_ context.Context, dst string) error {
			os.WriteFile(dst, []byte("part of a copy"), 0o600) // the container went away half way
			return errors.New("kutt: container not found")
		}},
		Subject{Name: "garbage.db", Fetch: func(_ context.Context, dst string) error {
			return os.WriteFile(dst, []byte(strings.Repeat("not a database ", 50)), 0o600)
		}})
	e.o.Tick(bg)
	c := e.o.Current("svc")
	if c == nil || fetched != 1 {
		t.Fatalf("%+v (fetched %d)", c, fetched)
	}
	names := map[string]bool{}
	for _, s := range c.Snapshots {
		names[s.Name] = true
	}
	if !names["a.db"] || !names["volume.db"] || len(names) != 2 {
		t.Errorf("the fetched database is snapshotted like any other: %v", names)
	}
	if !strings.Contains(c.Errors["gone.db"], "container not found") || c.Errors["garbage.db"] == "" || len(c.Errors) != 2 {
		t.Errorf("a failed fetch and a fetch that is not a database are errors for that one only: %v", c.Errors)
	}
	d, err := Digest(bg, filepath.Join(e.o.Out, "svc", c.Gen, "volume.db"), time.Second)
	if err != nil || d.Tables["t"].Rows != 1 {
		t.Errorf("%+v %v", d, err)
	}
	ents, _ := os.ReadDir(filepath.Join(e.o.Out, "svc", c.Gen))
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), ".fetch-") {
			t.Errorf("the raw copy is removed: %s", en.Name())
		}
	}
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o600)
}
