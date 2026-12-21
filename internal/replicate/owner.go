// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Subject is one SQLite database an owner snapshots for its fallbacks.
type Subject struct {
	Name string // its file name, which is how a fallback asks for it
	Src  string // the live database (absolute)
	// Fetch, when set, puts a copy of the database at dst instead of Src being read in place: for a database in a root-only Docker volume, read through a
	// container's archive endpoint. The copy is then snapshotted like any other file.
	Fetch func(ctx context.Context, dst string) error
	// Plain copies the file as it is, with its hash, instead of taking a SQLite snapshot: for a database that is at rest (a failback lends the
	// backup's copies with the services stopped) and is not SQLite (Portainer's BoltDB).
	Plain bool
}

// OwnerService is what an owner does for one service.
type OwnerService struct {
	Name     string
	Subjects []Subject
	Trees    []TreeSubject // directory trees served as manifests and files (the service's files data)
	Stamp    string        // absolute path of the file the old snapshot job writes when it has finished; "" to snapshot on a timer
	Every    time.Duration // the timer's interval when there is no Stamp
	To       []string      // the hosts allowed to fetch the snapshots (the service's fallbacks)
}

// Snapshot is one database of a generation.
type Snapshot struct {
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// Index describes one generation: the snapshots taken together after the old job's stamp changed (or on the timer).
type Index struct {
	Service string    `json:"service"`
	Gen     string    `json:"gen"`                // names this generation in a fetch
	Stamp   string    `json:"stamp"`              // the old job's stamp when this was taken
	StampAt time.Time `json:"stamp_at,omitempty"` // when the old job wrote that stamp (the stamp file's modification time)
	// Paired says the snapshots were taken right after the old job's (within Owner.Pairing of its stamp), which is what makes them comparable with the old
	// job's copy. The snapshot made when the owner starts is not: the stamp it finds may be minutes old.
	Paired    bool              `json:"paired"`
	TakenAt   time.Time         `json:"taken_at"`
	Snapshots []Snapshot        `json:"snapshots"`
	Errors    map[string]string `json:"errors,omitempty"` // subject -> why it could not be snapshotted
}

// Owner keeps fresh snapshots of the databases its services' fallbacks copy, and serves them (through the API) to those fallbacks only. It only reads the live
// databases; what it writes is under Out, a directory of its own.
type Owner struct {
	Services []OwnerService
	Out      string        // the directory the snapshots are kept in
	Wait     time.Duration // how long a snapshot waits for a writer (default 60 s)
	Poll     time.Duration // how often the stamps are looked at (default 5 s)
	Keep     int           // generations kept per service (default 3)
	Pairing  time.Duration // how soon after the old job's stamp a snapshot counts as paired with it (default 30 s)
	Now      func() time.Time
	Logf     func(format string, args ...any)

	mu     sync.RWMutex
	gens   map[string][]*Index // newest last
	last   map[string]string   // the stamp last snapshotted, per service
	taken  map[string]time.Time
	locks  map[string]*sync.Mutex
	logged map[string]bool
	trees  map[string]*treeState
}

func (o *Owner) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *Owner) logf(f string, a ...any) {
	if o.Logf != nil {
		o.Logf(f, a...)
	}
}

func (o *Owner) pairing() time.Duration {
	if o.Pairing > 0 {
		return o.Pairing
	}
	return 30 * time.Second
}

func (o *Owner) keep() int {
	if o.Keep > 0 {
		return o.Keep
	}
	return 3
}

func (o *Owner) service(name string) (OwnerService, bool) {
	for _, s := range o.Services {
		if s.Name == name {
			return s, true
		}
	}
	return OwnerService{}, false
}

// Start removes what a crashed run left behind. Call it before Run.
func (o *Owner) Start() error {
	o.mu.Lock()
	o.gens, o.last, o.taken, o.locks, o.logged = map[string][]*Index{}, map[string]string{}, map[string]time.Time{}, map[string]*sync.Mutex{}, map[string]bool{}
	o.mu.Unlock()
	for _, s := range o.Services {
		dir := filepath.Join(o.Out, s.Name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range ents {
			// a generation is only ever renamed into place when it is complete, so everything else is debris, and so are generations from an earlier run:
			// the index is rebuilt from the next snapshot
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

// Run looks at the stamps every Poll until ctx ends and snapshots what is due.
func (o *Owner) Run(ctx context.Context) {
	poll := o.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		o.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// readStamp is the stamp file's content with the white space trimmed.
func readStamp(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// Tick snapshots every service that is due: its stamp changed since the last snapshot, or (with no stamp) its interval passed.
func (o *Owner) Tick(ctx context.Context) {
	for _, s := range o.Services {
		if ctx.Err() != nil {
			return
		}
		stamp := ""
		if s.Stamp != "" {
			st, err := readStamp(s.Stamp)
			if err != nil {
				o.mu.Lock()
				first := !o.logged[s.Name]
				o.logged[s.Name] = true
				o.mu.Unlock()
				if first {
					o.logf("hermes: replica %s: cannot read the stamp %s: %v", s.Name, s.Stamp, err)
				}
				continue
			}
			stamp = st
		}
		o.mu.RLock()
		last, taken := o.last[s.Name], o.taken[s.Name]
		o.mu.RUnlock()
		due := false
		switch {
		case s.Stamp != "":
			due = stamp != last
		default:
			due = taken.IsZero() || o.now().Sub(taken) >= s.Every
		}
		if due {
			o.take(ctx, s, stamp)
		}
	}
}

func (o *Owner) lock(name string) *sync.Mutex {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.locks[name] == nil {
		o.locks[name] = &sync.Mutex{}
	}
	return o.locks[name]
}

// take snapshots every subject of a service into a new generation, renamed into place when it is complete.
func (o *Owner) take(ctx context.Context, s OwnerService, stamp string) {
	l := o.lock(s.Name)
	l.Lock()
	defer l.Unlock()
	start := o.now()
	sum := sha256.Sum256([]byte(stamp + start.Format(time.RFC3339Nano)))
	gen := start.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(sum[:3])
	svcDir := filepath.Join(o.Out, s.Name)
	tmp := filepath.Join(svcDir, ".tmp-"+gen)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		o.logf("hermes: replica %s: %v", s.Name, err)
		return
	}
	idx := &Index{Service: s.Name, Gen: gen, Stamp: stamp, TakenAt: start.UTC(), Paired: s.Stamp == ""}
	if s.Stamp != "" {
		if st, err := os.Stat(s.Stamp); err == nil {
			idx.StampAt = st.ModTime().UTC()
			idx.Paired = start.Sub(st.ModTime()) <= o.pairing()
		}
	}
	wait := o.Wait
	if wait <= 0 {
		wait = 60 * time.Second
	}
	for _, sub := range s.Subjects {
		src := sub.Src
		if sub.Fetch != nil {
			src = filepath.Join(tmp, ".fetch-"+sub.Name)
			if err := sub.Fetch(ctx, src); err != nil {
				if idx.Errors == nil {
					idx.Errors = map[string]string{}
				}
				idx.Errors[sub.Name] = err.Error()
				o.logf("hermes: replica %s: %s: %v", s.Name, sub.Name, err)
				os.Remove(src)
				continue
			}
		}
		var info Info
		var err error
		if sub.Plain {
			info, err = copyPlain(src, filepath.Join(tmp, sub.Name))
		} else {
			info, err = SnapshotSQLite(ctx, src, filepath.Join(tmp, sub.Name), wait)
		}
		if sub.Fetch != nil {
			os.Remove(src)
		}
		if err != nil {
			if idx.Errors == nil {
				idx.Errors = map[string]string{}
			}
			idx.Errors[sub.Name] = err.Error()
			o.logf("hermes: replica %s: %s: %v", s.Name, sub.Name, err)
			continue
		}
		idx.Snapshots = append(idx.Snapshots, Snapshot{Name: sub.Name, Bytes: info.Bytes, SHA256: info.SHA256})
	}
	b, _ := json.MarshalIndent(idx, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "index.json"), b, 0o600); err != nil {
		os.RemoveAll(tmp)
		o.logf("hermes: replica %s: %v", s.Name, err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(svcDir, gen)); err != nil {
		os.RemoveAll(tmp)
		o.logf("hermes: replica %s: %v", s.Name, err)
		return
	}
	o.mu.Lock()
	o.gens[s.Name] = append(o.gens[s.Name], idx)
	o.last[s.Name], o.taken[s.Name] = stamp, start
	var drop []*Index
	if n := len(o.gens[s.Name]); n > o.keep() {
		drop = o.gens[s.Name][:n-o.keep()]
		o.gens[s.Name] = o.gens[s.Name][n-o.keep():]
	}
	o.mu.Unlock()
	for _, d := range drop {
		os.RemoveAll(filepath.Join(svcDir, d.Gen)) // a fetch that has the file open keeps reading it
	}
}

// Allowed says whether host may fetch service's snapshots.
func (o *Owner) Allowed(service, host string) bool {
	s, ok := o.service(service)
	if !ok {
		return false
	}
	for _, h := range s.To {
		if h == host {
			return true
		}
	}
	return false
}

// Current is the newest generation of a service, or nil when none has been taken yet.
func (o *Owner) Current(service string) *Index {
	o.mu.RLock()
	defer o.mu.RUnlock()
	g := o.gens[service]
	if len(g) == 0 {
		return nil
	}
	c := *g[len(g)-1]
	c.Snapshots = append([]Snapshot(nil), c.Snapshots...)
	if c.Errors != nil {
		errs := make(map[string]string, len(c.Errors))
		for k, v := range c.Errors {
			errs[k] = v
		}
		c.Errors = errs
	}
	return &c
}

// ErrNoSuchSnapshot is returned for a generation or a name that is not (or no longer) there.
var ErrNoSuchSnapshot = errors.New("no such snapshot")

// Open opens one snapshot for reading. gen and name are looked up in what the owner holds, never used as paths.
func (o *Owner) Open(service, gen, name string) (*os.File, Snapshot, error) {
	o.mu.RLock()
	var found *Index
	for _, g := range o.gens[service] {
		if g.Gen == gen {
			found = g
		}
	}
	o.mu.RUnlock()
	if found == nil {
		return nil, Snapshot{}, ErrNoSuchSnapshot
	}
	for _, sn := range found.Snapshots {
		if sn.Name == name {
			f, err := os.Open(filepath.Join(o.Out, service, found.Gen, sn.Name))
			if err != nil {
				return nil, Snapshot{}, ErrNoSuchSnapshot
			}
			return f, sn, nil
		}
	}
	return nil, Snapshot{}, ErrNoSuchSnapshot
}

// Generations lists the generation names held for a service, oldest first (for tests and the status).
func (o *Owner) Generations(service string) []string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	var out []string
	for _, g := range o.gens[service] {
		out = append(out, g.Gen)
	}
	sort.Strings(out)
	return out
}

// Status says, per service, the latest generation and when it was taken, for /v1/replica.
func (o *Owner) Status() []map[string]any {
	var out []map[string]any
	for _, s := range o.Services {
		row := map[string]any{"service": s.Name, "subjects": len(s.Subjects), "trees": len(s.Trees), "to": s.To}
		if c := o.Current(s.Name); c != nil {
			row["gen"], row["stamp"], row["taken_at"], row["errors"] = c.Gen, c.Stamp, c.TakenAt, len(c.Errors)
		}
		out = append(out, row)
	}
	return out
}

// copyPlain copies a file at rest and hashes the copy.
func copyPlain(src, dst string) (Info, error) {
	in, err := os.Open(src)
	if err != nil {
		return Info{}, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Info{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return Info{}, err
	}
	return Info{Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// TakeNow snapshots one service at once, whatever its schedule, and returns the new generation (docs/rollout/gitea-move.md, a planned move: the stopped home's
// last copy). An error is a generation that could not be made or that misses a subject: a move must not start a copy older than the home's stop.
func (o *Owner) TakeNow(ctx context.Context, service string) (*Index, error) {
	s, ok := o.service(service)
	if !ok {
		return nil, fmt.Errorf("this host owns no replica of %q", service)
	}
	before := o.Current(service)
	o.take(ctx, s, "")
	idx := o.Current(service)
	if idx == nil || (before != nil && idx.Gen == before.Gen) {
		return nil, fmt.Errorf("no new generation of %s could be taken (see this host's log)", service)
	}
	if len(idx.Errors) > 0 {
		var errs []string
		for name, e := range idx.Errors {
			errs = append(errs, name+": "+e)
		}
		sort.Strings(errs)
		return idx, fmt.Errorf("the generation %s of %s misses %s", idx.Gen, service, strings.Join(errs, "; "))
	}
	return idx, nil
}
