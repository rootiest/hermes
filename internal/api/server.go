// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

// Server is the API (docs/api.md; docs/design.md, section 5.3).
type Server struct {
	Self     string
	Manifest *manifest.Manifest
	Watcher  *catalog.Watcher
	Fleet    *Fleet
	Auth     Authorizer
	Version  string
	// Tasks reports the maintenance tasks (docs/tasks.md); nil on a host that has none.
	Tasks func(context.Context) (any, error)
	// History answers GET /v1/history, what this host recorded since a time, for the weekly digest (docs/digest.md); nil: no state database.
	History   func(ctx context.Context, since time.Time) (any, error)
	historyMu sync.Mutex
	historyAt time.Time
	// ProviderNotices answers GET /v1/provider-notices, what this watcher read and told of the providers' maintenance (docs/provider-notices.md); nil: it watches none.
	ProviderNotices func(context.Context) (any, error)
	// Reach pings a host for GET /v1/reach, the second opinion (docs/rollout/failover.md, M4d); nil: this host gives none.
	Reach Reacher
	// EdgeCheck fetches a live target's check at an edge for GET /v1/edge, a witness's view (docs/flip.md, step 2); nil: this host gives none.
	EdgeCheck EdgeChecker
	// GroupCheck fetches a failover group's check at its home for GET /v1/edge?group=, a witness's view (docs/flip.md, step 4); nil: none.
	GroupCheck EdgeChecker
	// Placement reports who serves each failover group (docs/rollout/failover.md, M4a); nil on a host whose manifest has no groups.
	Placement func(context.Context) (any, error)
	// Icons reports the host's icon targets and what is wrong with them (docs/rollout/tasks-and-icons.md, M2e); nil if the host does not track icons.
	Icons func() any
	// Replica serves this host's snapshots to the fallbacks of the services it holds the live data of (docs/rollout/replication.md); nil on a host that has none.
	Replica ReplicaSource
	// Snapshot takes a generation of a replicated service now, for POST /v1/replica/{service}/now (docs/rollout/gitea-move.md); nil: this host takes none.
	Snapshot Snapshotter
	// Lend serves a failback's lending window at /v1/lend (docs/rollout/failover.md, M4d E3); nil: this host lends nothing.
	Lend ReplicaSource
	// Receive runs this host's receive of a failback when it is a group's home (docs/rollout/failover.md, M4d E3c); nil: it receives nothing.
	Receive Receiver
	// Quiesce stops and starts this host's services for a drill of a group it is the home of (docs/rollout/failover.md, M4e); nil: it does neither.
	Quiesce Quiescer
	// Holds keeps this host's holds of the failover groups it decides, for the other deciders (docs/rollout/second-backup.md, "A hold on every decider"); nil: it
	// decides no group.
	Holds Holder
	// ComposeHashes answers GET /v1/compose/{service} for the backups' drift check (docs/rollout/second-backup.md, "Compose drift"); nil: none.
	ComposeHashes ComposeHasher
	// Sync pulls a group's images here as its home runs them, when the home asks after an update (docs/rollout/failover.md, "Updating the home"); nil: this host
	// is no group's first backup.
	Sync StandbySyncer
	// Moves answers GET /v1/update/moves/{group}, on a group's home, for its backups; nil: this host is no group's home.
	Moves MovesReader
	// Pair does this host's part of a live pair's update, for the host that runs it (docs/rollout/failover.md, "Updating a live pair"); nil: this host runs no
	// copy of a pair.
	Pair PairAgent
	// Act checks and runs the tokens of notification buttons (POST /v1/act, GET /v1/act/confirm, POST /v1/act/mattermost); nil: no button leads here.
	Act Actor
	// StatusCommand answers the Mattermost command that writes on the status page (POST /v1/status/mattermost, docs/status-messages.md); nil: this host does not take it.
	StatusCommand StatusCommander
	// StatusToken says whether a token is the status page's, which a device needs for POST /v1/status/notify; nil: this host does not take it.
	StatusToken func(token string) bool
	// StatusRelay posts and withdraws another host's maintenance notices (POST /v1/status/relay); nil: this host runs no status page.
	StatusRelay StatusRelay
	// Notify sends what POST /v1/notify is given (docs/notify.md); nil on a host with no notifiers.
	Notify Notifier
	// Release are the endpoints of a deploy approved with a passkey (docs/passkey-deploys.md): taking a release, and on a page's host asking for the
	// approval. Only the devices the manifest names in release.from reach them. Empty: this host takes none.
	Release []ReleaseRoutes
	// Signed checks the signature on a write from another host (docs/security.md). A host the manifest lists keys for must sign; one with none is let through
	// unsigned (and logged), so keys can be rolled out a host at a time. Nil: no host has keys yet.
	Signed *hostkey.Verifier
	// RequireSignedReads refuses a host's read of a replica or a lent copy that is not signed by it (the manifest's hosts.<h>.require_signed_reads). Off, a
	// signature is checked when there is one and the read is served either way; what is missing is logged (docs/security.md).
	RequireSignedReads bool
	// HostKeys says whether the manifest lists keys for a host.
	HostKeys func(host string) bool

	notifyLimit  notifyLimiter
	reachMu      reachCacheMap
	edgeMu       edgeCacheMap
	unsignedOnce sync.Once
	reads        readSignatures
}

// Handler returns the HTTP handler. Every endpoint except /healthz requires a caller the Authorizer knows.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /v1/host", s.authed(s.host))
	mux.HandleFunc("GET /v1/services", s.authed(s.services))
	mux.HandleFunc("GET /v1/services/{id}", s.authed(s.service))
	mux.HandleFunc("GET /v1/drift", s.authed(s.drift))
	mux.HandleFunc("GET /v1/snapshot", s.authed(s.snapshot))
	mux.HandleFunc("GET /v1/fleet", s.authed(s.fleet))
	mux.HandleFunc("GET /v1/events", s.authed(s.events))
	mux.HandleFunc("GET /v1/tasks", s.authed(s.tasks))
	mux.HandleFunc("GET /v1/icons", s.authed(s.icons))
	mux.HandleFunc("GET /v1/placement", s.authed(s.placement))
	mux.HandleFunc("GET /v1/reach", s.reach)
	mux.HandleFunc("GET /v1/history", s.history)
	mux.HandleFunc("GET /v1/provider-notices", s.providerNotices)
	mux.HandleFunc("GET /v1/edge", s.edge)
	mux.HandleFunc("GET /v1/replica", s.replicaStatus)
	mux.HandleFunc("GET /v1/replica/{service}", s.replicaIndex(ownReplicas))
	mux.HandleFunc("POST /v1/replica/{service}/now", s.replicaNow)
	mux.HandleFunc("GET /v1/replica/{service}/{gen}/{name}", s.replicaFile(ownReplicas))
	mux.HandleFunc("GET /v1/replica/{service}/tree/{name}", s.replicaTree(ownReplicas))
	mux.HandleFunc("GET /v1/replica/{service}/tree/{name}/file", s.replicaTreeFile(ownReplicas))
	// a failback's lending window (docs/rollout/failover.md, M4d E3): the same answers, from the backup's standby copies, for the home only
	mux.HandleFunc("GET /v1/lend/{service}", s.replicaIndex(lent))
	mux.HandleFunc("GET /v1/lend/{service}/{gen}/{name}", s.replicaFile(lent))
	mux.HandleFunc("GET /v1/lend/{service}/tree/{name}", s.replicaTree(lent))
	mux.HandleFunc("GET /v1/lend/{service}/tree/{name}/file", s.replicaTreeFile(lent))
	mux.HandleFunc("POST /v1/notify", s.notifyPost)
	mux.HandleFunc("POST /v1/status/notify", s.statusNotify)
	mux.HandleFunc("POST "+statuspage.RelayPath, s.statusRelay)
	mux.HandleFunc("POST /v1/failover/receive", s.receivePost)
	mux.HandleFunc("POST /v1/failover/quiesce", s.quiescePost)
	mux.HandleFunc("GET /v1/failover/quiesce/{group}/{ref}", s.quiesceGet)
	mux.HandleFunc("GET /v1/compose/{service}", s.composeGet)
	mux.HandleFunc("GET /v1/failover/hold/{group}", s.holdGet)
	mux.HandleFunc("POST /v1/failover/hold", s.holdPost)
	mux.HandleFunc("POST /v1/update/sync", s.syncPost)
	mux.HandleFunc("GET /v1/update/moves/{group}", s.movesGet)
	mux.HandleFunc("POST /v1/update/pair", s.pairPost)
	mux.HandleFunc("POST /v1/act", s.actPost)
	mux.HandleFunc("GET /v1/act/confirm", s.actConfirm)
	mux.HandleFunc("POST /v1/act/mattermost", s.actMattermost)
	mux.HandleFunc("POST /v1/status/mattermost", s.statusMattermost)
	mux.HandleFunc("GET /v1/failover/receive/{group}/{ref}", s.receiveGet)
	for _, r := range s.Release {
		r.Routes(mux, s.fromWorkstation)
	}
	return mux
}

func (s *Server) authed(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.Auth.Identify(r); !ok {
			log.Printf("api: refused %s from %s", r.URL.Path, r.RemoteAddr)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
			return
		}
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// view returns the latest view or answers 503 when there is none yet.
func (s *Server) view(w http.ResponseWriter) *catalog.View {
	v := s.Watcher.Latest()
	if v == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no scan yet"})
	}
	return v
}

// icons answers with the host's icon report; a host that does not track icons answers an empty one.
func (s *Server) icons(w http.ResponseWriter, r *http.Request) {
	if s.Icons == nil {
		writeJSON(w, http.StatusOK, map[string]any{"host": s.Self, "targets": []any{}, "untracked": []any{}, "findings": []any{}, "fetch_errors": map[string]string{}})
		return
	}
	writeJSON(w, http.StatusOK, s.Icons())
}

// tasks answers with the host's maintenance tasks and their last runs; a host with none answers an empty list.
func (s *Server) tasks(w http.ResponseWriter, r *http.Request) {
	if s.Tasks == nil {
		writeJSON(w, http.StatusOK, map[string]any{"kill_switch": false, "tasks": []any{}})
		return
	}
	v, err := s.Tasks(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type internetAsked struct{}

// InternetAsked says whether a request for the placement also asks if this host sees the internet itself (`?internet=1`), which takes a look at it.
func InternetAsked(ctx context.Context) bool { return ctx.Value(internetAsked{}) != nil }

// placement answers with the failover groups and their owners; a host with none answers an empty list.
func (s *Server) placement(w http.ResponseWriter, r *http.Request) {
	if s.Placement == nil {
		writeJSON(w, http.StatusOK, map[string]any{"host": s.Self, "groups": []any{}, "uncovered": []any{}})
		return
	}
	ctx := r.Context()
	if r.URL.Query().Get("internet") == "1" {
		ctx = context.WithValue(ctx, internetAsked{}, true)
	}
	v, err := s.Placement(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	Healthz(s.Self, s.Version, s.Watcher.Latest)(w, r)
}

// Healthz answers /healthz from the latest scan: ok, the version, the host, the scan's age and the manifest in use. It is unauthenticated: a deploy
// reads it to confirm a host took the release, and a Home Assistant OS host (docs/haos.md), which serves no API, serves it beside its heartbeat pages.
func Healthz(self, version string, latest func() *catalog.View) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := latest()
		if v == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "version": version, "error": "no scan yet"})
			return
		}
		body := map[string]any{
			"ok": true, "version": version, "host": self, "scan_age_seconds": int64(time.Since(v.Snapshot.TakenAt).Seconds()),
		}
		// the manifest in use, as the 12 characters of its SHA-256 that a deploy prints: a deploy confirms each host took the one it shipped
		if sum := v.Snapshot.Host.ManifestSHA256; len(sum) >= manifestSumLen {
			body["manifest"] = sum[:manifestSumLen]
		}
		writeJSON(w, http.StatusOK, body)
	}
}

// manifestSumLen is how much of the manifest's SHA-256 /healthz reports (docs/deploy.md).
const manifestSumLen = 12

func (s *Server) host(w http.ResponseWriter, r *http.Request) {
	if v := s.view(w); v != nil {
		writeJSON(w, http.StatusOK, v.Snapshot.Host)
	}
}

// visible reports whether a service belongs in the default listing: Compose and declared services with at least one non-CI container.
func visible(sv catalog.Service) bool {
	if !sv.Compose && !sv.Declared {
		return false
	}
	for _, c := range sv.Containers {
		if !c.Ephemeral {
			return true
		}
	}
	return false
}

func (s *Server) services(w http.ResponseWriter, r *http.Request) {
	v := s.view(w)
	if v == nil {
		return
	}
	all := r.URL.Query().Get("all") != ""
	out := []catalog.Service{}
	for _, sv := range v.Snapshot.Services {
		if all || visible(sv) {
			out = append(out, sv)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) service(w http.ResponseWriter, r *http.Request) {
	v := s.view(w)
	if v == nil {
		return
	}
	id := r.PathValue("id")
	for _, sv := range v.Snapshot.Services {
		if sv.ID == id {
			writeJSON(w, http.StatusOK, sv)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service on this host"})
}

func (s *Server) drift(w http.ResponseWriter, r *http.Request) {
	v := s.view(w)
	if v == nil {
		return
	}
	all := r.URL.Query().Get("all") != ""
	out := []catalog.Drift{}
	for _, d := range v.Drift {
		if all || d.Severity != catalog.Info {
			out = append(out, d)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// snapshot is what peers fetch to build the fleet view: the whole view of this host.
func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	if v := s.view(w); v != nil {
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) fleet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"taken_at": time.Now().UTC(), "hosts": s.Fleet.Collect(r.Context())})
}

// events streams a short notice after every scan (server-sent events), so a client can refetch what it cares about.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming is not supported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	ch, cancel := s.Watcher.Subscribe()
	defer cancel()
	send := func() {
		if v := s.Watcher.Latest(); v != nil {
			b, _ := json.Marshal(map[string]any{"taken_at": v.Snapshot.TakenAt, "services": len(v.Snapshot.Services), "drift": len(v.Drift)})
			fmt.Fprintf(w, "event: scan\ndata: %s\n\n", b)
			fl.Flush()
		}
	}
	send()
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			send()
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			fl.Flush()
		}
	}
}
