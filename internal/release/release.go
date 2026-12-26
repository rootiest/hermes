// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package release is a deploy approved with a passkey (docs/passkey-deploys.md), in its three parts: a host that takes and installs a release (Host), the
// page the owner approves it on (Page), and the workstation that sends it and follows it (Deploy). The signatures are checked by internal/trust.
package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// StageRequest is a release the workstation offers a host, before anybody has approved it.
type StageRequest struct {
	Statement  []byte `json:"statement"`
	ReleaseSig []byte `json:"release_sig"`
	Manifest   []byte `json:"manifest"`
	// Carry asks a courier to keep the release for the Home Assistant OS hosts, and pass it on once it is approved and every other host runs it.
	Carry *Carry `json:"carry,omitempty"`
}

// Carry is what a courier passes on: to which hosts, and the platform of the binary they run (none in a manifest-only release).
type Carry struct {
	Hosts    []string `json:"hosts"`
	Platform string   `json:"platform,omitempty"`
	Notify   []string `json:"notify,omitempty"` // the channels the owner was asked on, when the deploy chose them (NOTIFY=): the result goes there too
}

// StageReply is what the host answers: what it runs now, for the approval page, and whether it needs the binary sent.
type StageReply struct {
	Host       string `json:"host"`
	Version    string `json:"version"`
	Platform   string `json:"platform"`
	Manifest   []byte `json:"manifest"` // the one in use
	NeedBinary bool   `json:"need_binary"`
	Carries    bool   `json:"carries,omitempty"`      // it passes the release on, as asked
	NeedCarry  bool   `json:"need_carry,omitempty"`   // and needs the binary for that sent
	CannotWhy  string `json:"cannot_carry,omitempty"` // or why it does not
}

// The states of a release on a host.
const (
	StateNone     = "none"     // not here
	StateStaged   = "staged"   // files taken, not approved
	StateApproved = "approved" // the approval verified, not installed yet
	StateRunning  = "running"  // the install runs
	StateDone     = "done"     // it ended: RC says how
	StateDied     = "died"     // it was started and ended without saying how
)

// Status is where a release is on a host.
type Status struct {
	State string `json:"state"`
	RC    int    `json:"rc"`
	Log   string `json:"log,omitempty"`
}

// Request asks the owner to approve a release: the signed statement, and what the page shows about it.
type Request struct {
	Page       string   `json:"page"` // names the page: random, so only who has the link finds it
	Statement  []byte   `json:"statement"`
	ReleaseSig []byte   `json:"release_sig"`
	Source     []string `json:"source,omitempty"`  // where the release comes from
	Skipped    []string `json:"skipped,omitempty"` // hosts that will not get it, and why
	Commits    []string `json:"commits,omitempty"`
	Changes    string   `json:"changes,omitempty"` // the manifest's diff
	Notify     bool     `json:"notify,omitempty"`  // send the owner the link
	// Via are the channels to send it on, by name; none for the page's usual ones. A page host older than this refuses the field, so it is sent only when
	// it says something.
	Via []string `json:"via,omitempty"`
}

// The states of a request.
const (
	RequestWaiting  = "waiting"
	RequestApproved = "approved"
	RequestRejected = "rejected"
)

// RequestStatus is where a request is.
type RequestStatus struct {
	State    string          `json:"state"`
	Approval *trust.Approval `json:"approval,omitempty"`
	Notified bool            `json:"notified,omitempty"`
	Link     string          `json:"link,omitempty"` // where the owner opens it
	// Via are the channels that took the request just put up, and Missed why the others did not. A page that sends by severity has neither.
	Via    []string          `json:"via,omitempty"`
	Missed map[string]string `json:"missed,omitempty"`
}

// Result is how a deploy ended, for the owner, who may be nowhere near the workstation.
type Result struct {
	Statement  []byte `json:"statement"`
	ReleaseSig []byte `json:"release_sig"`
	OK         bool   `json:"ok"`
	Text       string `json:"text"`
	// Via are the channels the request went out on, for the result to follow. One the page does not know is left out, not refused: the owner must hear
	// how it ended.
	Via []string `json:"via,omitempty"`
}

// ResultReply is what the page answers to a result that at least one channel took.
type ResultReply struct {
	OK     bool              `json:"ok"`
	Via    []string          `json:"via,omitempty"`
	Missed map[string]string `json:"missed,omitempty"`
}

// unknownChannel is the status of a request that names a channel the page does not have.
const unknownChannel = http.StatusUnprocessableEntity

const (
	maxJSON   = 4 << 20   // a request's body: the manifest and a statement, or an approval page's texts
	maxBinary = 256 << 20 // a Hermes binary
)

var idRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// refusal is an answer of "no", and the HTTP status that says so.
type refusal struct {
	code   int
	msg    string
	missed map[string]string // a result nothing took: each channel's reason
}

func (r *refusal) Error() string { return r.msg }

func refuse(code int, format string, args ...any) error {
	return &refusal{code: code, msg: fmt.Sprintf(format, args...)}
}

func answer(w http.ResponseWriter, v any, err error) {
	code := http.StatusOK
	if err != nil {
		code = http.StatusInternalServerError
		no := map[string]any{"error": err.Error()}
		var r *refusal
		if errors.As(err, &r) {
			code = r.code
			if len(r.missed) > 0 {
				no["missed"] = r.missed
			}
		}
		v = no
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// decode reads a JSON body of a limited size, with no field it does not know and nothing after it.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return refuse(http.StatusBadRequest, "not a request: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return refuse(http.StatusBadRequest, "not a request: more than one JSON value")
	}
	return nil
}

// offered checks a statement nobody has approved yet: it is in its one form, a pinned release key signed it, and it is in time.
func offered(statement, sig []byte, keys trust.OwnerKeys, site string, now time.Time) (trust.Release, error) {
	rel, err := trust.ParseRelease(statement)
	if err != nil {
		return rel, refuse(http.StatusBadRequest, "%v", err)
	}
	if err := trust.VerifyReleaseSig(statement, sig, keys); err != nil {
		return rel, refuse(http.StatusForbidden, "%v", err)
	}
	if err := rel.CheckTime(now); err != nil {
		return rel, refuse(http.StatusConflict, "%v", err)
	}
	if len(sitePasskeys(keys, site)) == 0 {
		return rel, refuse(http.StatusPreconditionFailed, "no passkey for %s is pinned here (docs/passkey-deploys.md)", site)
	}
	return rel, nil
}

func sitePasskeys(keys trust.OwnerKeys, site string) []trust.Passkey {
	var out []trust.Passkey
	for _, k := range keys.Passkeys {
		if k.RPID == site {
			out = append(out, k)
		}
	}
	return out
}
