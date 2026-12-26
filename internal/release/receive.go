// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// A Home Assistant OS host serves no API, so a courier reaches it over SSH, with a key that can run only `hermes release receive` there (docs/haos.md). The
// courier asks one of two things, as the SSH command:
//
//	status <release id>   where that release is here
//	install               take the release on stdin and start its install: a Parcel as one line of JSON, then the binary
//
// The answer is one Reply. Who carried a release proves nothing: everything is checked here, with this host's own pinned keys.

// Parcel is an approved release on its way to a host. The binary follows it.
type Parcel struct {
	Signed   []byte `json:"signed"` // the statement with both signatures, as a host keeps it (manifest.yaml.sig)
	Manifest []byte `json:"manifest"`
}

// Reply is what the host answers.
type Reply struct {
	Status
	Code  int    `json:"code,omitempty"` // of a refusal, as HTTP has them
	Error string `json:"error,omitempty"`
}

// ScriptStart starts a stage's installer detached from the session that asked for it, where there is no systemd.
func ScriptStart(ctx context.Context, _, stage string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "bash", filepath.Join(stage, "run-install.sh"), "start").CombinedOutput()
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("%w: run-install.sh did not answer in time", errMayRun)
	}
	if err != nil {
		return fmt.Errorf("run-install.sh: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Receive answers one courier: command is what it asked for over SSH.
func (h *Host) Receive(ctx context.Context, command string, in io.Reader) Reply {
	st, err := h.receive(ctx, command, in)
	if err == nil {
		return Reply{Status: st}
	}
	rep := Reply{Status: st, Code: http.StatusInternalServerError, Error: err.Error()}
	var no *refusal
	if errors.As(err, &no) {
		rep.Code = no.code
	}
	return rep
}

func (h *Host) receive(ctx context.Context, command string, in io.Reader) (Status, error) {
	none := Status{State: StateNone}
	word, id, _ := strings.Cut(command, " ")
	status := word == "status" && idRE.MatchString(id)
	if !status && command != "install" {
		return none, refuse(http.StatusBadRequest, "ask for: status <release id>, or install")
	}
	// every courier is a process of its own here
	if err := os.MkdirAll(h.stages(), 0o755); err != nil {
		return none, err
	}
	lock, err := os.OpenFile(filepath.Join(h.Root, "receive.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return none, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return none, refuse(http.StatusServiceUnavailable, "another courier is being answered")
	}
	if status {
		if st, err := h.Status(id); err == nil {
			return st, nil
		}
		return none, nil
	}
	return h.takeParcel(ctx, in)
}

func (h *Host) takeParcel(ctx context.Context, in io.Reader) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	none := Status{State: StateNone}
	r := bufio.NewReader(in)
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > maxJSON {
			return none, refuse(http.StatusRequestEntityTooLarge, "the release is too large")
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return none, refuse(http.StatusBadRequest, "the release did not arrive whole: %v", err)
		}
	}
	var p Parcel
	if err := json.Unmarshal(line, &p); err != nil {
		return none, refuse(http.StatusBadRequest, "not a release: %v", err)
	}

	// The same checks as on every host (Stage and Approve), but for the time the approval had to arrive in: a host that was away takes it later. It still
	// must be newer than what runs here and than the last one taken.
	keys, err := h.keys()
	if err != nil {
		return none, err
	}
	s, err := trust.ParseSignedRelease(p.Signed)
	if err != nil {
		return none, refuse(http.StatusBadRequest, "%v", err)
	}
	if s.Approval == nil {
		return none, refuse(http.StatusForbidden, "the release was not approved with a passkey")
	}
	now := h.now()
	if _, err := trust.VerifyManifest(p.Manifest, p.Signed, keys, now); err != nil {
		return none, refuse(http.StatusForbidden, "%v", err)
	}
	rel := s.Release
	if err := h.meant(rel); err != nil {
		return none, err
	}
	dir := filepath.Join(h.stages(), stagePrefix+rel.ID)
	if exists(filepath.Join(dir, fileStarted)) { // another courier was first
		return h.statusOf(dir), nil
	}
	if err := h.newer(rel); err != nil {
		return none, err
	}
	if rel.ManifestOnly() {
		if err := h.reads(p.Manifest); err != nil {
			return none, err
		}
	}
	if err := os.RemoveAll(dir); err != nil { // one that was cut off
		return none, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return none, err
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(dir)
		}
	}()
	for name, b := range map[string][]byte{fileStatement: s.Statement, fileReleaseSig: s.ReleaseSig, fileManifest: p.Manifest, fileSig: p.Signed} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return none, err
		}
	}
	if !rel.ManifestOnly() {
		if err := h.storeBinary(dir, rel, r); err != nil {
			return none, err
		}
	}
	h.adopt(dir, rel, nil)
	if err := h.setFloor(rel); err != nil {
		return none, err
	}
	if err := os.WriteFile(filepath.Join(dir, fileApproved), []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return none, err
	}
	st, err := h.launch(ctx, dir, rel, now)
	keep = err == nil
	return st, err
}

// storeBinary writes this host's binary of a release into a stage, if it is the one the release was signed for.
func (h *Host) storeBinary(dir string, rel trust.Release, in io.Reader) error {
	path := filepath.Join(dir, fileBinary)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.LimitReader(in, maxBinary))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return refuse(http.StatusBadRequest, "the binary did not arrive whole: %v", err)
	}
	if err := rel.CheckBinary(path, h.Platform); err != nil {
		return refuse(http.StatusBadRequest, "%v", err)
	}
	return nil
}

// reads refuses a manifest that the Hermes running here, which will have to run it, cannot read.
func (h *Host) reads(raw []byte) error {
	m, err := manifest.Parse(strings.NewReader(string(raw)))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		return refuse(http.StatusUnprocessableEntity, "hermes %s, which runs here, refuses the manifest (deploy Hermes with it): %v", h.Version, err)
	}
	return nil
}
