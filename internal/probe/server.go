// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// staleAfter is how old the last scan may be before the pages say so: the bash heartbeat used five minutes for its report.
const staleAfter = 5 * time.Minute

// Source is what the pages are built from: the catalog watcher.
type Source interface {
	Latest() *catalog.View
	ScanStatus() (attempt, ok time.Time, err error)
}

// Server serves the heartbeat pages the status page reads (docs/rollout/heartbeat.md). It is unauthenticated, like the heartbeat it replaces, and is
// meant to be bound to the host's tailnet address only.
type Server struct {
	Source   Source
	Manifest *manifest.Manifest
	Self     string
	Home     string // the home directory the promoted marker is relative to
	Proc     string // /proc, /sys and the root filesystem; overridable for tests
	Sys      string
	Root     string
	Online   func() bool     // the cached internet check
	Backups  *Backups        // backup reports to publish at /backup/<id>.json (nil: none)
	Checks   func() []string // the cached component checks for /checks (nil: none)
	// Extra adds lines to /problems that do not come from the scan: what Hermes's own tasks report (a tripped disk guard). It is asked on every request, so it
	// must be cheap, and its lines are shown even when the scan is stale or Docker does not answer (a full disk matters most then).
	Extra func(context.Context) []string
	// Owners are the owners of the failover groups as last recorded (group to host), so that a home whose group is served elsewhere is not told off for
	// the copies that promotion stopped (Rules.GroupAway); nil: none are known.
	Owners func() map[string]string
	// Planned supplies the lines of /maintenance (see Planned.Lines); nil: the page is empty.
	Planned func(context.Context) []string
	// Notices supplies the lines of /notices: what the status page shows without alerting (a scheduled job that is due, within its grace);
	// nil: the page is empty.
	Notices func(context.Context) []string
	// DeviceWindows supplies /devices/windows.json: the open device windows, or with all the closed ones too; nil: no devices check runs here.
	DeviceWindows func(ctx context.Context, all bool) ([]state.DeviceWindow, error)
	// Net supplies /net.json: the connectivity probe's last measurement (docs/netprobe.md), nil before the first; a nil Net (a host that does not run
	// the probe) answers 404.
	Net func() []byte
	Now func() time.Time
}

// Handler returns the handler for /, /problems, /notices, /vitals, /health, /checks, /maintenance, /devices/windows.json, /net.json and /backup/.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /net.json", func(w http.ResponseWriter, r *http.Request) {
		if s.Net == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if b := s.Net(); b != nil {
			_, _ = w.Write(b)
		}
	})
	mux.HandleFunc("GET /devices/windows.json", s.deviceWindows)
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /index.html", s.index)
	mux.HandleFunc("GET /problems", s.problems)
	mux.HandleFunc("GET /vitals", s.vitals)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if !s.fresh() {
			text(w, nil) // nothing is better than an old answer: the status page keeps what it had
			return
		}
		text(w, Health(s.Source.Latest().Snapshot))
	})
	mux.HandleFunc("GET /maintenance", func(w http.ResponseWriter, r *http.Request) {
		if s.Planned == nil {
			text(w, nil)
			return
		}
		text(w, s.Planned(r.Context()))
	})
	mux.HandleFunc("GET /notices", func(w http.ResponseWriter, r *http.Request) {
		if s.Notices == nil {
			text(w, nil)
			return
		}
		text(w, s.Notices(r.Context()))
	})
	mux.HandleFunc("GET /checks", func(w http.ResponseWriter, r *http.Request) {
		if s.Checks == nil {
			text(w, nil)
			return
		}
		text(w, s.Checks())
	})
	if s.Backups != nil {
		mux.Handle("GET /backup/", s.Backups.Handler())
	}
	return mux
}

// DeviceWindowsPage is /devices/windows.json, which hermes devices windows --fleet reads from every host (docs/devices.md).
type DeviceWindowsPage struct {
	Host     string               `json:"host"`
	Manifest string               `json:"manifest,omitempty"` // the SHA-256 of the manifest in use, so that a reader with another one knows
	Watching bool                 `json:"watching"`           // a devices check runs here
	Windows  []state.DeviceWindow `json:"windows"`
}

func (s *Server) deviceWindows(w http.ResponseWriter, r *http.Request) {
	page := DeviceWindowsPage{Host: s.Self, Watching: s.DeviceWindows != nil, Windows: []state.DeviceWindow{}}
	if v := s.Source.Latest(); v != nil && v.Snapshot != nil {
		page.Manifest = v.Snapshot.Host.ManifestSHA256
	}
	if s.DeviceWindows != nil {
		list, err := s.DeviceWindows(r.Context(), r.URL.Query().Get("all") == "1")
		if err != nil {
			http.Error(w, "reading the device windows: "+err.Error(), http.StatusInternalServerError)
			return
		}
		page.Windows = append(page.Windows, list...)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(page)
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func text(w http.ResponseWriter, lines []string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if len(lines) > 0 {
		fmt.Fprintln(w, strings.Join(lines, "\n"))
	}
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	state := "ok"
	if s.Online != nil && !s.Online() {
		state = "unhealthy"
	}
	text(w, []string{state})
}

// rules are the rules /problems is judged by now.
func (s *Server) rules() Rules {
	r := Rules{Self: s.Self, Manifest: s.Manifest, Promoted: s.promoted()}
	if s.Manifest != nil {
		r.GroupPromoted = GroupPromotedFunc(s.Manifest, s.Self, s.Home)
		r.GroupAway = GroupAwayFunc(s.Manifest, s.Self, s.Owners)
	}
	return r
}

func (s *Server) promoted() bool {
	if s.Manifest == nil {
		return false
	}
	m := s.Manifest.Hosts[s.Self].PromotedMarker
	if m == "" {
		return false
	}
	if !filepath.IsAbs(m) {
		m = filepath.Join(s.Home, m)
	}
	_, err := os.Stat(m)
	return err == nil
}

// fresh reports whether a scan succeeded recently enough to be believed.
func (s *Server) fresh() bool {
	_, ok, _ := s.Source.ScanStatus()
	return !ok.IsZero() && s.now().Sub(ok) < staleAfter
}

// withExtra adds the task lines to /problems lines and sorts the result.
func (s *Server) withExtra(ctx context.Context, lines []string) []string {
	if s.Extra == nil {
		return lines
	}
	lines = append(lines, s.Extra(ctx)...)
	sort.Strings(lines)
	return lines
}

func (s *Server) problems(w http.ResponseWriter, r *http.Request) {
	text(w, s.Problems(r.Context()))
}

// Problems is what /problems says now: nothing when the host is healthy. A host whose window closes itself after a reboot waits for it to be empty
// (docs/maintenance.md, "Closing after a reboot").
func (s *Server) Problems(ctx context.Context) []string {
	if !s.fresh() {
		return s.withExtra(ctx, []string{"report heartbeat stale (hermes has not completed a scan for 5 minutes)"})
	}
	v := s.Source.Latest()
	_, _, err := s.Source.ScanStatus()
	if err != nil {
		// The last scan failed (Docker did not answer): say so, and keep reporting the units from the last good scan.
		lines := []string{"docker daemon not answering"}
		for _, l := range Problems(&catalog.Snapshot{Units: v.Snapshot.Units}, Rules{}) {
			lines = append(lines, l)
		}
		return s.withExtra(ctx, lines)
	}
	return s.withExtra(ctx, Problems(v.Snapshot, s.rules()))
}

func (s *Server) vitals(w http.ResponseWriter, r *http.Request) {
	attempt, _, _ := s.Source.ScanStatus()
	if attempt.IsZero() {
		attempt = s.now()
	}
	lines := []string{fmt.Sprintf("beat %d", attempt.Unix())}
	if s.fresh() {
		proc, sys, root := orDefault(s.Proc, "/proc"), orDefault(s.Sys, "/sys"), orDefault(s.Root, "/")
		lines = append(lines, ReadVitals(proc, sys, root).Lines()...)
	}
	text(w, lines)
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// OnlineCache runs the internet check now and every 30 seconds, so a request never waits for it.
type OnlineCache struct {
	ok atomic.Bool
}

// NewOnlineCache starts the checks; they stop when ctx ends.
func NewOnlineCache(ctx context.Context, dial DialFunc) *OnlineCache {
	c := &OnlineCache{}
	c.ok.Store(Online(ctx, dial))
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.ok.Store(Online(ctx, dial))
			}
		}
	}()
	return c
}

// Get returns the latest result.
func (c *OnlineCache) Get() bool { return c.ok.Load() }
