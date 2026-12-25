// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// FallbackSubject is one database this host keeps a copy of.
type FallbackSubject struct {
	Name     string   // the owner's file name for it
	Standby  string   // the old pull's copy on this host (absolute): what Hermes's copy is compared with
	Volatile []string // tables whose differences are explained
	// InstallIgnore names tables and columns (table.column) that do not make a new copy worth stopping a live service for.
	InstallIgnore []string
}

// FallbackService is what this host does for one service whose live data is elsewhere.
type FallbackService struct {
	Name           string
	Owner          string // the owner's name in the manifest: what a request to it is signed for
	OwnerURL       string // http://<tailnet address>:<port> of the owner's API
	InstalledStamp string // the old pull's copy of the owner's stamp (absolute), or "" to compare without pairing the copies
	Subjects       []FallbackSubject
	Trees          []FallbackTree
	MaxBytes       int64         // the most one run of a tree copy transfers (default 2 GiB); a larger one is started by hand with --large
	Moving         time.Duration // a differing file modified this close to the old copy is moving, not a mismatch (default 5 minutes)
	Mode           string        // manifest.ModeDryRun or manifest.ModeOn
	Every          time.Duration // how often a comparison is expected (an error is recorded at most this often)
	// Install, when set, makes Hermes install its verified copies into the standby paths instead of comparing them with the old pull's (the
	// cutover, docs/rollout/replication.md): the old pull is retired.
	Install *StandbyInstall
}

// Fallback fetches the owners' snapshots, compares them with the old pull's copies and records the verdicts. It writes only under Dir, the temporary file it
// is fetching, and the state database; it never touches the old pull's copies.
type Fallback struct {
	Services    []FallbackService
	Dir         string // where kept replicas live: <Dir>/<service>/<name>
	State       *state.DB
	Client      *http.Client
	Wait        time.Duration // reading a SQLite file (default 60 s)
	Poll        time.Duration // how often the owners are asked (default 30 s)
	MaxManifest int64         // the most a tree manifest from an owner may be (default 64 MiB)
	Killed      func() bool   // the kill switch: a service in "on" mode only compares, and nothing is installed
	// RootHash and RootReplace read and replace a root-owned standby file through the helper container (a StandbyInstall with Root).
	RootHash    func(ctx context.Context, path string) (string, error)
	RootReplace func(ctx context.Context, src, dst string) error
	// RootChown hands a standby tree back to Hermes's user through the helper container before Hermes installs into it.
	RootChown func(ctx context.Context, dir string) error
	// PromotedGrace is how long an install goes on once this host is promoted (default PromotedGrace; the tests shorten it).
	PromotedGrace time.Duration
	// Sign signs a request to the host target as this host (docs/security.md); nil: this host has no key and asks the owners unsigned.
	Sign func(req *http.Request, body []byte, target string) error
	Now  func() time.Time
	Logf func(format string, args ...any)

	mu         sync.Mutex
	done       map[string]string    // the generation last compared, per service
	errAt      map[string]time.Time // when an error was last recorded, per service
	waiting    map[string]waitState // what a service is waiting for, since when, and whether that was logged
	compared   map[string]time.Time // when a service was last compared
	takenAt    map[string]time.Time // when the owner took the generation that was compared then
	treeCaches map[string]*treeCaches

	api string // the owner's API path, "/v1/replica" unless set (a failback stages from "/v1/lend")
}

func (f *Fallback) base(s FallbackService) string {
	if f.api != "" {
		return s.OwnerURL + f.api
	}
	return s.OwnerURL + "/v1/replica"
}

func (f *Fallback) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *Fallback) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf(format, args...)
	}
}

func (f *Fallback) client() *http.Client {
	if f.Client != nil {
		return f.Client
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

func (f *Fallback) wait() time.Duration {
	if f.Wait > 0 {
		return f.Wait
	}
	return 60 * time.Second
}

// Run asks the owners every Poll until ctx ends.
func (f *Fallback) Run(ctx context.Context) {
	poll := f.Poll
	if poll <= 0 {
		poll = 30 * time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		f.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// initMaps makes the per-service memory the first time it is needed: by the daemon's first tick, or a sync by hand (which has no tick).
func (f *Fallback) initMaps() {
	f.mu.Lock()
	if f.done == nil {
		f.done, f.errAt, f.waiting = map[string]string{}, map[string]time.Time{}, map[string]waitState{}
		f.compared, f.takenAt = map[string]time.Time{}, map[string]time.Time{}
	}
	f.mu.Unlock()
}

// Tick looks at every service once.
func (f *Fallback) Tick(ctx context.Context) {
	f.initMaps()
	for _, s := range f.Services {
		if ctx.Err() != nil {
			return
		}
		f.service(ctx, s)
	}
}

// waitState tracks one service's wait for the old pull: a normal wait (the old pull installs about two minutes after the owner's snapshot) is silent, one that
// lasts a long time is said once.
type waitState struct {
	kind   string
	since  time.Time
	logged bool
}

// slowWait is how long a wait may last before it is worth a line in the journal.
const slowWait = 10 * time.Minute

// setWaiting says what a service is waiting for (kind is stable across cycles; why is the detail), or that it is not waiting (kind "").
func (f *Fallback) setWaiting(name, kind, why string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if kind == "" {
		delete(f.waiting, name)
		return
	}
	w := f.waiting[name]
	if w.kind != kind {
		w = waitState{kind: kind, since: f.now()}
	}
	if !w.logged && f.now().Sub(w.since) >= slowWait {
		w.logged = true
		f.logf("hermes: replica %s: %s (for %s)", name, why, f.now().Sub(w.since).Round(time.Minute))
	}
	f.waiting[name] = w
}

// fetchError records that the comparison could not be made, at most once per interval so that an owner that is down does not fill the table.
func (f *Fallback) fetchError(s FallbackService, subject string, started time.Time, err error) {
	f.mu.Lock()
	last := f.errAt[s.Name+"/"+subject]
	due := last.IsZero() || f.now().Sub(last) >= s.Every
	if due {
		f.errAt[s.Name+"/"+subject] = f.now()
	}
	f.mu.Unlock()
	if !due {
		return
	}
	f.logf("hermes: replica %s: %s: %v", s.Name, subject, err)
	_, rerr := f.State.RecordReplicaRun(context.Background(), state.ReplicaRun{Service: s.Name, Subject: subject, Kind: manifest.KindSQLite, Started: started, Finished: f.now(),
		Verdict: state.VerdictError, Summary: err.Error()})
	if rerr != nil {
		f.logf("hermes: replica %s: recording: %v", s.Name, rerr)
	}
}

// Limits on what an owner's answer may be: an index is small, a manifest of a big tree is megabytes (Gitea's 10,354 files are about 2 MB) and is bounded so a
// misbehaving owner cannot make the fallback read for ever.
const (
	maxIndexBytes    = 1 << 20
	maxManifestBytes = 64 << 20
)

// get asks a service's owner for u, a URL of its API, signed when this host has a key. An owner that does not check signatures ignores it.
func (f *Fallback) get(ctx context.Context, s FallbackService, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if f.Sign != nil {
		if err := f.Sign(req, nil, s.Owner); err != nil {
			return nil, fmt.Errorf("signing the request: %w", err)
		}
	}
	return f.client().Do(req)
}

func (f *Fallback) getJSON(ctx context.Context, s FallbackService, u string, v any, limit int64) (int, error) {
	resp, err := f.get(ctx, s, u)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, fmt.Errorf("the owner answered %s", resp.Status)
	}
	lr := &io.LimitedReader{R: resp.Body, N: limit + 1}
	if err := json.NewDecoder(lr).Decode(v); err != nil {
		if lr.N <= 0 {
			return resp.StatusCode, fmt.Errorf("the owner's answer is larger than %d bytes", limit)
		}
		return resp.StatusCode, err
	}
	return resp.StatusCode, nil
}

func (f *Fallback) service(ctx context.Context, s FallbackService) {
	started := f.now()
	var idx Index
	if _, err := f.getJSON(ctx, s, f.base(s)+"/"+url.PathEscape(s.Name), &idx, maxIndexBytes); err != nil {
		for _, sub := range s.Subjects {
			f.fetchError(s, sub.Name, started, fmt.Errorf("asking the owner for the index: %w", err))
		}
		return
	}
	f.mu.Lock()
	done := f.done[s.Name]
	f.mu.Unlock()
	if idx.Gen == done {
		f.setWaiting(s.Name, "", "")
		return
	}
	if !f.due(s, idx) {
		return
	}
	if s.Install != nil {
		if f.Killed != nil && f.Killed() {
			f.setWaiting(s.Name, "killed", "not installing: the kill switch is set")
			return
		}
		f.installService(ctx, s, idx)
		return
	}
	// Databases are only comparable when the owner snapshotted them right after the old job's stamp (the snapshot made when the owner starts is not); the file
	// trees do not depend on that.
	snapshotsOK := idx.Paired || len(s.Subjects) == 0
	if !snapshotsOK && len(s.Trees) == 0 {
		f.setWaiting(s.Name, "unpaired", fmt.Sprintf("waiting: the owner's snapshot %s was not taken right after the old job's stamp (%s), so it is not compared", idx.Gen, idx.Stamp))
		f.mu.Lock()
		f.done[s.Name] = idx.Gen
		f.mu.Unlock()
		return
	}
	// Pair the copies: the old pull must have installed the very snapshot whose stamp Hermes's was taken for.
	stampAt := f.now()
	if s.InstalledStamp != "" {
		have, err := readStamp(s.InstalledStamp)
		switch {
		case err != nil:
			f.setWaiting(s.Name, "stamp-unreadable", fmt.Sprintf("waiting: the old pull's stamp %s cannot be read yet (%v)", s.InstalledStamp, err))
			return
		case have != idx.Stamp:
			f.setWaiting(s.Name, "stamp-behind", fmt.Sprintf("waiting: the old pull has installed %q and Hermes's snapshot is for %q", have, idx.Stamp))
			return
		}
		if st, err := os.Stat(s.InstalledStamp); err == nil {
			stampAt = st.ModTime()
		}
	}
	f.setWaiting(s.Name, "", "")
	byName := map[string]Snapshot{}
	for _, sn := range idx.Snapshots {
		byName[sn.Name] = sn
	}
	for _, sub := range s.Subjects {
		if !snapshotsOK {
			break
		}
		sn, ok := byName[sub.Name]
		if !ok {
			why := idx.Errors[sub.Name]
			if why == "" {
				why = "the owner's snapshot does not include it"
			}
			f.fetchError(s, sub.Name, started, fmt.Errorf("%s", why))
			continue
		}
		f.compareOne(ctx, s, idx, sub, sn)
	}
	for _, t := range s.Trees {
		f.compareTree(ctx, s, t, stampAt, TreeOptions{})
	}
	f.markDone(s, idx, started)
}

// due says whether the schedule lets a new generation be fetched now. The schedule is the least time between comparisons: a big database is fetched every
// half hour, not every cycle of the old pull. A tenth of slack, so that the jitter of the old pull's own schedule does not make every other generation
// skipped. The time is counted from the last run, or from generation to generation if that is sooner: a run that came late (the owner or this host
// restarted, and the schedule held the new generation back) would otherwise make the next ones late too, for hours.
func (f *Fallback) due(s FallbackService, idx Index) bool {
	f.mu.Lock()
	last, taken := f.compared[s.Name], f.takenAt[s.Name]
	f.mu.Unlock()
	spacing := s.Every - s.Every/10
	return last.IsZero() || f.now().Sub(last) >= spacing || idx.TakenAt.Sub(taken) >= spacing
}

// markDone remembers the generation a run handled, whatever came of it, and when.
func (f *Fallback) markDone(s FallbackService, idx Index, started time.Time) {
	f.mu.Lock()
	f.done[s.Name], f.compared[s.Name], f.takenAt[s.Name] = idx.Gen, started, idx.TakenAt
	f.mu.Unlock()
}

// fetch downloads one snapshot to a temporary file in dir, checks its size and hash against the index and the header, and returns the file's path. The owner
// sends it compressed: Go's transport asks for gzip and unpacks it, so everything here, the limit on what is written included, is about the plain file.
func (f *Fallback) fetch(ctx context.Context, s FallbackService, gen string, sn Snapshot, dir string) (string, error) {
	u := fmt.Sprintf("%s/%s/%s/%s", f.base(s), url.PathEscape(s.Name), url.PathEscape(gen), url.PathEscape(sn.Name))
	resp, err := f.get(ctx, s, u)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("the owner answered %s", resp.Status)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".fetch-*")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, sn.Bytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	sum := hex.EncodeToString(h.Sum(nil))
	switch {
	case err != nil:
	case n != sn.Bytes:
		err = fmt.Errorf("received %d bytes, the index says %d", n, sn.Bytes)
	case sum != sn.SHA256:
		err = fmt.Errorf("the copy hashes to %s, the index says %s", sum[:12], sn.SHA256[:12])
	case resp.Header.Get("X-Hermes-SHA256") != "" && resp.Header.Get("X-Hermes-SHA256") != sum:
		err = fmt.Errorf("the copy does not match the hash the owner sent")
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// compareOne fetches one database, compares it with the old pull's copy and records the verdict.
func (f *Fallback) compareOne(ctx context.Context, s FallbackService, idx Index, sub FallbackSubject, sn Snapshot) {
	started := f.now()
	dir := filepath.Join(f.Dir, s.Name)
	tmp, err := f.fetch(ctx, s, idx.Gen, sn, dir)
	if err != nil {
		f.fetchError(s, sub.Name, started, fmt.Errorf("fetching %s: %w", sub.Name, err))
		return
	}
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmp)
		}
	}()
	mine, err := Digest(ctx, tmp, f.wait())
	if err != nil {
		f.fetchError(s, sub.Name, started, fmt.Errorf("reading Hermes's copy of %s: %w", sub.Name, err))
		return
	}
	old, err := Digest(ctx, sub.Standby, f.wait())
	if err != nil {
		f.fetchError(s, sub.Name, started, fmt.Errorf("reading the old pull's copy %s: %w", sub.Standby, err))
		return
	}
	res := Compare(old, mine, sub.Volatile)
	run := state.ReplicaRun{Service: s.Name, Subject: sub.Name, Kind: manifest.KindSQLite, Started: started, Finished: f.now(), Verdict: res.Verdict, Bytes: sn.Bytes}
	var tables []string
	for _, d := range res.Diffs {
		run.Diffs = append(run.Diffs, state.ReplicaDiff{What: d.Table, Kind: d.Kind, Detail: d.Detail})
		tables = append(tables, d.Table)
	}
	switch res.Verdict {
	case Match:
		run.Summary = "the same as the old pull's copy"
	default:
		sort.Strings(tables)
		run.Summary = fmt.Sprintf("%s: %s", res.Verdict, strings.Join(tables, ", "))
	}
	if _, err := f.State.RecordReplicaRun(context.Background(), run); err != nil {
		f.logf("hermes: replica %s: recording: %v", s.Name, err)
	}
	if res.Verdict == Mismatch {
		f.logf("hermes: replica %s: %s differs from the old pull's copy: %s", s.Name, sub.Name, strings.Join(tables, ", "))
	}
	if s.Mode == manifest.ModeOn && (f.Killed == nil || !f.Killed()) {
		if err := os.Rename(tmp, filepath.Join(dir, sub.Name)); err != nil {
			f.logf("hermes: replica %s: keeping %s: %v", s.Name, sub.Name, err)
			return
		}
		keep = true
	}
}
