// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	_ "modernc.org/sqlite"
)

var bg = context.Background()

type who struct{ id api.Identity }

func (w who) Identify(*http.Request) (api.Identity, bool) { return w.id, true }

type world struct {
	t         *testing.T
	owner     *replicate.Owner
	srv       *httptest.Server
	fb        *replicate.Fallback
	db        *state.DB
	live      string
	standby   string
	stamp     string
	installed string
	killed    bool
	transit   func(h http.Header, body []byte) []byte // what happens to a database on its way: the answer's headers and body, as sent
	lieHdr    bool                                    // the owner sends a wrong hash in the header
	lieIndex  bool                                    // the owner\'s index carries a wrong hash for the file
}

func exec(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func newWorld(t *testing.T, mode string, volatile ...string) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{t: t, live: filepath.Join(root, "owner", "svc.db"), standby: filepath.Join(root, "fallback", "standby", "svc.db"),
		stamp: filepath.Join(root, "owner", "STAMP"), installed: filepath.Join(root, "fallback", "LAST_SNAPSHOT")}
	os.MkdirAll(filepath.Dir(w.live), 0o755)
	os.MkdirAll(filepath.Dir(w.standby), 0o755)
	exec(t, w.live, `CREATE TABLE users (id INTEGER, n)`, `CREATE TABLE sessions (id INTEGER, tok)`, `INSERT INTO users VALUES (1,'a'),(2,'b')`, `INSERT INTO sessions VALUES (1,'t1')`)
	// the old pull's copy is a snapshot of the same data
	if _, err := replicate.SnapshotSQLite(bg, w.live, w.standby, time.Second); err != nil {
		t.Fatal(err)
	}
	w.setStamp("S1")
	w.owner = &replicate.Owner{Services: []replicate.OwnerService{{Name: "svc", Subjects: []replicate.Subject{{Name: "svc.db", Src: w.live}}, Stamp: w.stamp, To: []string{"heracles"}}},
		Out: filepath.Join(root, "owner", "out"), Wait: time.Second}
	if err := w.owner.Start(); err != nil {
		t.Fatal(err)
	}
	apiSrv := &api.Server{Auth: who{api.Identity{Name: "heracles", Kind: "host"}}, Replica: w.owner}
	h := apiSrv.Handler()
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if w.lieHdr && strings.Count(r.URL.Path, "/") == 5 {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			for k, v := range rec.Header() {
				rw.Header()[k] = v
			}
			rw.Header().Set("X-Hermes-SHA256", strings.Repeat("0", 64))
			rw.WriteHeader(rec.Code)
			rw.Write(rec.Body.Bytes())
			return
		}
		if w.lieIndex && strings.Count(r.URL.Path, "/") == 3 {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			body := rec.Body.String()
			i := strings.Index(body, `"sha256": "`) + len(`"sha256": "`)
			body = body[:i] + "ffffffffffff" + body[i+12:]
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(rec.Code)
			rw.Write([]byte(body))
			return
		}
		if w.transit != nil && strings.Count(r.URL.Path, "/") == 5 {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			for k, v := range rec.Header() {
				rw.Header()[k] = v
			}
			b := w.transit(rw.Header(), rec.Body.Bytes())
			rw.WriteHeader(rec.Code)
			rw.Write(b)
			return
		}
		h.ServeHTTP(rw, r)
	}))
	t.Cleanup(w.srv.Close)
	db, err := state.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	w.db = db
	w.fb = &replicate.Fallback{
		Services: []replicate.FallbackService{{Name: "svc", OwnerURL: w.srv.URL, InstalledStamp: w.installed, Mode: mode, Every: time.Hour,
			Subjects: []replicate.FallbackSubject{{Name: "svc.db", Standby: w.standby, Volatile: volatile}}}},
		Dir: filepath.Join(root, "fallback", "replicas"), State: db, Wait: time.Second, Killed: func() bool { return w.killed },
	}
	return w
}

func (w *world) setStamp(v string) {
	w.t.Helper()
	os.WriteFile(w.stamp, []byte(v+"\n"), 0o644)
}

func (w *world) install(v string) {
	w.t.Helper()
	os.WriteFile(w.installed, []byte(v+"\n"), 0o644)
}

func (w *world) runs() []state.ReplicaRun {
	w.t.Helper()
	r, err := w.db.ReplicaRuns(bg, "svc", "", time.Unix(0, 0), 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func TestAPairedSnapshotThatMatchesIsRecordedAndKeptInOnMode(t *testing.T) {
	w := newWorld(t, manifest.ModeOn)
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictMatch || r[0].Subject != "svc.db" || r[0].Kind != "sqlite" || r[0].Bytes == 0 {
		t.Fatalf("one matching run: %+v", r)
	}
	kept := filepath.Join(w.fb.Dir, "svc", "svc.db")
	if _, err := replicate.Digest(bg, kept, time.Second); err != nil {
		t.Errorf("on mode keeps Hermes's copy, a good database: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(w.fb.Dir, "svc")); len(ents) != 1 {
		t.Errorf("only the kept copy is there, no temporary files: %v", ents)
	}
	// The same generation is not compared twice.
	w.fb.Tick(bg)
	w.fb.Tick(bg)
	if len(w.runs()) != 1 {
		t.Errorf("a compared generation is not compared again: %d runs", len(w.runs()))
	}
}

func TestDryRunComparesAndKeepsNothing(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictMatch {
		t.Fatalf("%+v", r)
	}
	if ents, _ := os.ReadDir(filepath.Join(w.fb.Dir, "svc")); len(ents) != 0 {
		t.Errorf("a dry-run keeps no copy and leaves no temporary file: %v", ents)
	}
}

func TestTheKillSwitchTurnsOnIntoDryRun(t *testing.T) {
	w := newWorld(t, manifest.ModeOn)
	w.killed = true
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	if len(w.runs()) != 1 {
		t.Fatal("it still compares")
	}
	if ents, _ := os.ReadDir(filepath.Join(w.fb.Dir, "svc")); len(ents) != 0 {
		t.Errorf("but keeps nothing: %v", ents)
	}
}

func TestTheCopiesAreComparedOnlyWhenTheOldPullHasInstalledTheSameSnapshot(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	w.fb.Services[0].Every = time.Millisecond // no spacing here: this test is about pairing
	w.owner.Tick(bg)
	w.fb.Tick(bg) // the old pull has not installed anything yet: no stamp file
	if len(w.runs()) != 0 {
		t.Error("an unreadable installed stamp means wait")
	}
	w.install("S0") // it still has the previous snapshot
	w.fb.Tick(bg)
	if len(w.runs()) != 0 {
		t.Error("different stamps mean wait: never compare copies of different moments")
	}
	w.install("S1")
	w.fb.Tick(bg)
	if len(w.runs()) != 1 {
		t.Errorf("equal stamps: compare: %d runs", len(w.runs()))
	}
	// The next generation waits for its own pairing.
	w.setStamp("S2")
	w.owner.Tick(bg)
	w.fb.Tick(bg)
	if len(w.runs()) != 1 {
		t.Error("S2 is not installed yet")
	}
	w.install("S2")
	w.fb.Tick(bg)
	if len(w.runs()) != 2 {
		t.Errorf("S2 compared: %d", len(w.runs()))
	}
}

func TestADifferenceIsAMismatchUnlessItIsInAVolatileTable(t *testing.T) {
	// the old pull's copy is older: a user was added and a session changed in between
	for name, c := range map[string]struct {
		volatile []string
		changes  []string
		want     string
		diffs    []string
	}{
		"a real table":          {nil, []string{`INSERT INTO users VALUES (3,'c')`}, state.VerdictMismatch, []string{"users"}},
		"only a volatile table": {[]string{"sessions"}, []string{`INSERT INTO sessions VALUES (2,'t2')`}, state.VerdictExplained, []string{"sessions"}},
		"both":                  {[]string{"sessions"}, []string{`INSERT INTO sessions VALUES (2,'t2')`, `INSERT INTO users VALUES (3,'c')`}, state.VerdictMismatch, []string{"sessions", "users"}},
	} {
		w := newWorld(t, manifest.ModeDryRun, c.volatile...)
		exec(t, w.live, c.changes...)
		w.owner.Tick(bg)
		w.install("S1")
		w.fb.Tick(bg)
		r := w.runs()
		if len(r) != 1 || r[0].Verdict != c.want || len(r[0].Diffs) != len(c.diffs) {
			t.Errorf("%s: %+v", name, r)
			continue
		}
		for i, d := range c.diffs {
			if r[0].Diffs[i].What != d || r[0].Diffs[i].Kind != "rows" {
				t.Errorf("%s: diff %d: %+v", name, i, r[0].Diffs[i])
			}
		}
		if !strings.Contains(r[0].Summary, c.want) || !strings.Contains(r[0].Summary, c.diffs[0]) {
			t.Errorf("%s: summary %q", name, r[0].Summary)
		}
	}
}

func TestATamperedTransferIsRefusedAndLeavesNothingBehind(t *testing.T) {
	w := newWorld(t, manifest.ModeOn)
	w.fb.Client = plainClient() // a compressed one is refused by its reader already: transfer_e2e_test.go
	w.transit = func(_ http.Header, b []byte) []byte {
		b[100] ^= 0xff // one flipped byte in transit; the size stays the same
		return b
	}
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	r := w.runs()
	if len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "hash") {
		t.Fatalf("the corrupted copy is an error, not a verdict about the data: %+v", r)
	}
	if ents, _ := os.ReadDir(filepath.Join(w.fb.Dir, "svc")); len(ents) != 0 {
		t.Errorf("nothing kept, no temporary file left: %v", ents)
	}
}

func TestAnOwnerThatCannotBeReachedIsAnErrorRecordedOncePerInterval(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	w.srv.Close()
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	w.fb.Now = func() time.Time { return now }
	w.fb.Tick(bg)
	w.fb.Tick(bg)
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "owner") {
		t.Fatalf("one error, not one every poll: %+v", r)
	}
	now = now.Add(61 * time.Minute)
	w.fb.Tick(bg)
	if len(w.runs()) != 2 {
		t.Errorf("another after the interval: %d", len(w.runs()))
	}
}

func TestMissingOldCopyIsAnError(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	os.Remove(w.standby)
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "old pull's copy") {
		t.Errorf("%+v", r)
	}
}

func TestWithoutAnInstalledStampTheLatestIsComparedAtOnce(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	w.fb.Services[0].InstalledStamp = ""
	w.owner.Tick(bg)
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictMatch {
		t.Errorf("%+v", r)
	}
}

func TestOneBrokenDatabaseOnTheOwnerIsAnErrorForThatOneOnly(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	other := filepath.Join(filepath.Dir(w.live), "bad.db")
	os.WriteFile(other, []byte(strings.Repeat("not a database ", 100)), 0o644)
	w.owner.Services[0].Subjects = append(w.owner.Services[0].Subjects, replicate.Subject{Name: "bad.db", Src: other})
	w.fb.Services[0].Subjects = append(w.fb.Services[0].Subjects, replicate.FallbackSubject{Name: "bad.db", Standby: w.standby})
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	verdicts := map[string]string{}
	for _, r := range w.runs() {
		verdicts[r.Subject] = r.Verdict
	}
	if verdicts["svc.db"] != state.VerdictMatch || verdicts["bad.db"] != state.VerdictError {
		t.Errorf("%v", verdicts)
	}
}

func TestARefusedFallbackIsAnError(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	w.owner.Services[0].To = []string{"someone-else"}
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "403") {
		t.Errorf("a host that is not a fallback is refused and says so: %+v", r)
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	w.fb.Poll = 10 * time.Millisecond
	w.owner.Tick(bg)
	w.install("S1")
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { w.fb.Run(ctx); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for len(w.runs()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no comparison within 3 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestEachIntegrityCheckCatchesWhatTheOthersWouldNot(t *testing.T) {
	// the owner's header lies, the body and the index agree
	w := newWorld(t, manifest.ModeOn)
	w.lieHdr = true
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "owner sent") {
		t.Errorf("a hash in the header that is not the body's: %+v", r)
	}
	// the index lies about the hash, the body and the header agree
	w = newWorld(t, manifest.ModeOn)
	w.lieIndex = true
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, "the index says") {
		t.Errorf("an index whose hash is not the body's: %+v", r)
	}
	if ents, _ := os.ReadDir(filepath.Join(w.fb.Dir, "svc")); len(ents) != 0 {
		t.Errorf("nothing kept: %v", ents)
	}
}

func TestTheScheduleIsTheLeastTimeBetweenComparisons(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	w.fb.Now = func() time.Time { return now }
	w.fb.Services[0].Every = 30 * time.Minute
	n := 0
	cycle := func() { // the old pull makes a new snapshot and installs it; the owner follows its stamp
		n++
		stamp := sprintfStamp(n)
		w.setStamp(stamp)
		w.owner.Tick(bg)
		w.install(stamp)
		w.fb.Tick(bg)
	}
	cycle()
	if len(w.runs()) != 1 {
		t.Fatal("the first comparison is made at once")
	}
	for _, min := range []int{5, 10, 15, 20, 25, 26} {
		now = time.Date(2026, 10, 17, 12, min, 0, 0, time.UTC)
		cycle()
		if len(w.runs()) != 1 {
			t.Fatalf("%d minutes in: still inside the spacing (a tenth of slack makes it 27): %d runs", min, len(w.runs()))
		}
	}
	now = time.Date(2026, 10, 17, 12, 27, 0, 0, time.UTC)
	cycle()
	if len(w.runs()) != 2 {
		t.Fatalf("27 minutes is 90%% of the interval: due: %d runs", len(w.runs()))
	}
	// A skipped generation is not remembered as done; the next compared one is compared against its own pairing.
	now = now.Add(30 * time.Minute)
	cycle()
	if len(w.runs()) != 3 {
		t.Errorf("%d runs", len(w.runs()))
	}
}

func sprintfStamp(n int) string { return "S" + strings.Repeat("x", n) }

func TestAnUnpairedGenerationIsNotComparedAndTheNextOneIs(t *testing.T) {
	w := newWorld(t, manifest.ModeDryRun)
	w.fb.Services[0].Every = time.Millisecond
	old := time.Now().Add(-4 * time.Minute)
	os.Chtimes(w.stamp, old, old) // the owner starts long after the old job's stamp
	w.owner.Tick(bg)
	w.install("S1")
	w.fb.Tick(bg)
	w.fb.Tick(bg)
	if len(w.runs()) != 0 {
		t.Fatalf("copies four minutes apart are not compared: %+v", w.runs())
	}
	w.setStamp("S2")
	w.owner.Tick(bg)
	w.install("S2")
	w.fb.Tick(bg)
	if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictMatch {
		t.Errorf("the next, paired, generation is compared: %+v", r)
	}
}
