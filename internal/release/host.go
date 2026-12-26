// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

const (
	// InstallWindow is how long after a host took an approval its install may start: the hosts go one after another, the canary first.
	InstallWindow = 30 * time.Minute
	// startGrace is how long a started install may take to write its pid.
	startGrace = time.Minute
	// stagePrefix is what the stages made here are called, so they are told from those deploy.sh makes over SSH.
	stagePrefix = "approve-"
	// maxLog is how much of an install's log is sent.
	maxLog = 64 << 10
)

// Host takes releases on one host: it stores what the workstation sends, installs it once an approval of exactly that has verified, and says how it went.
// It keeps everything in the stage's files, because the install restarts the daemon this runs in.
type Host struct {
	Self         string
	Version      string
	Platform     string // GOOS/GOARCH
	Site         string // the approval page's host name
	Root         string // ~/.local/share/hermes
	ManifestPath string
	KeysPath     string
	Now          func() time.Time
	// Start starts the installer in a stage, outside the daemon's own service (SystemdRun).
	Start func(ctx context.Context, id, stage string) error
	// CanCarry says why this host cannot pass a release on to a Home Assistant OS host; nil when it is not a courier at all.
	CanCarry func() error

	mu sync.Mutex
}

// errMayRun is a start whose outcome is not known: the install must be taken as started.
var errMayRun = errors.New("the install may have started")

// SystemdRun starts a stage's installer in a unit of its own: the install restarts hermes.service, which ends every process in that unit.
func SystemdRun(ctx context.Context, id, stage string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	run := exec.CommandContext(ctx, "systemd-run", "--user", "--quiet", "--collect", "--unit=hermes-install-"+id,
		"--description=Install an approved Hermes release", "/usr/bin/env", "bash", filepath.Join(stage, "run-install.sh"), "run")
	out, err := run.CombinedOutput()
	if err != nil && ctx.Err() != nil { // cut off, not answered: the unit may run, or start any moment
		return fmt.Errorf("%w: systemd-run did not answer in time", errMayRun)
	}
	if err != nil {
		return fmt.Errorf("systemd-run: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// Routes adds the host's endpoints to mux, each behind allow (which says whether the caller may send a release, and answers when not).
func (h *Host) Routes(mux *http.ServeMux, allow func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("POST /v1/release/stage", allow(func(w http.ResponseWriter, r *http.Request) {
		var req StageRequest
		if err := decode(w, r, &req); err != nil {
			answer(w, nil, err)
			return
		}
		rep, err := h.Stage(req)
		answer(w, rep, err)
	}))
	mux.HandleFunc("PUT /v1/release/stage/{id}/binary", allow(func(w http.ResponseWriter, r *http.Request) {
		err := h.TakeBinary(r.PathValue("id"), http.MaxBytesReader(w, r.Body, maxBinary))
		answer(w, map[string]bool{"ok": true}, err)
	}))
	mux.HandleFunc("PUT /v1/release/stage/{id}/carry", allow(func(w http.ResponseWriter, r *http.Request) {
		err := h.TakeCarried(r.PathValue("id"), http.MaxBytesReader(w, r.Body, maxBinary))
		answer(w, map[string]bool{"ok": true}, err)
	}))
	mux.HandleFunc("POST /v1/release/stage/{id}/approve", allow(func(w http.ResponseWriter, r *http.Request) {
		var a trust.Approval
		if err := decode(w, r, &a); err != nil {
			answer(w, nil, err)
			return
		}
		st, err := h.Approve(r.PathValue("id"), a)
		if err != nil {
			log.Printf("release: an approval from %s is refused: %v", r.RemoteAddr, err)
		}
		answer(w, st, err)
	}))
	mux.HandleFunc("POST /v1/release/stage/{id}/install", allow(func(w http.ResponseWriter, r *http.Request) {
		st, err := h.Install(context.WithoutCancel(r.Context()), r.PathValue("id"))
		if err != nil {
			log.Printf("release: not installed: %v", err)
		}
		answer(w, st, err)
	}))
	mux.HandleFunc("POST /v1/release/stage/{id}/told", allow(func(w http.ResponseWriter, r *http.Request) {
		answer(w, map[string]bool{"ok": true}, h.Told(r.PathValue("id")))
	}))
	mux.HandleFunc("GET /v1/release/stage/{id}", allow(func(w http.ResponseWriter, r *http.Request) {
		st, err := h.Status(r.PathValue("id"))
		answer(w, st, err)
	}))
	mux.HandleFunc("DELETE /v1/release/stage/{id}", allow(func(w http.ResponseWriter, r *http.Request) {
		answer(w, map[string]bool{"ok": true}, h.Withdraw(r.PathValue("id")))
	}))
}

func (h *Host) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// meant refuses a release that was signed for other hosts.
func (h *Host) meant(rel trust.Release) error {
	if !slices.Contains(rel.Hosts, h.Self) {
		return refuse(http.StatusForbidden, "the release is signed for %s, not for %s", strings.Join(rel.Hosts, ", "), h.Self)
	}
	return nil
}

func (h *Host) stages() string { return filepath.Join(h.Root, "staging") }

// stage is the directory of a release that was staged here.
func (h *Host) stage(id string) (string, error) {
	if !idRE.MatchString(id) {
		return "", refuse(http.StatusNotFound, "no such release")
	}
	dir := filepath.Join(h.stages(), stagePrefix+id)
	if _, err := os.Stat(filepath.Join(dir, fileStatement)); err != nil {
		return "", refuse(http.StatusNotFound, "no such release is staged on %s", h.Self)
	}
	return dir, nil
}

// keys are the pinned keys an approval is checked with: of the passkeys, those of the approval page as it is now. One made for a name the page had before
// stays pinned while the release it approved is in use, but approves nothing new.
func (h *Host) keys() (trust.OwnerKeys, error) {
	keys, err := trust.LoadOwnerKeys(h.KeysPath)
	if errors.Is(err, os.ErrNotExist) {
		return keys, refuse(http.StatusPreconditionFailed, "no owner keys are pinned here")
	}
	keys.Passkeys = sitePasskeys(keys, h.Site)
	return keys, err
}

// Stage takes a release's statement and manifest, signed by the workstation. Nothing in it is run, and nothing on the host changes but its staging folder.
func (h *Host) Stage(req StageRequest) (StageReply, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rep := StageReply{Host: h.Self, Version: h.Version, Platform: h.Platform}
	keys, err := h.keys()
	if err != nil {
		return rep, err
	}
	rel, err := offered(req.Statement, req.ReleaseSig, keys, h.Site, h.now())
	if err != nil {
		return rep, err
	}
	if err := h.meant(rel); err != nil {
		return rep, err
	}
	if trust.SHA512(req.Manifest) != rel.Manifest {
		return rep, refuse(http.StatusBadRequest, "the manifest is not the one the release was signed for")
	}
	if err := h.newer(rel); err != nil {
		return rep, err
	}
	if rel.ManifestOnly() {
		// this Hermes will run it, so it says now whether it can
		if err := h.reads(req.Manifest); err != nil {
			return rep, err
		}
	} else if rel.Binaries[h.Platform] == "" {
		return rep, refuse(http.StatusUnprocessableEntity, "the release has no binary for %s", h.Platform)
	}
	if rep.Manifest, err = os.ReadFile(h.ManifestPath); err != nil {
		return rep, err
	}
	files := map[string][]byte{fileReleaseSig: req.ReleaseSig, fileManifest: req.Manifest, fileStatement: req.Statement}
	if req.Carry != nil {
		if err := h.checkCarry(*req.Carry, rel); err != nil {
			rep.CannotWhy = err.Error()
			req.Carry = nil
		} else if files[fileCarry], err = json.Marshal(req.Carry); err != nil {
			return rep, err
		}
	}
	rep.Carries = req.Carry != nil
	dir := filepath.Join(h.stages(), stagePrefix+rel.ID)
	needs := func(file string) bool { return !rel.ManifestOnly() && !exists(filepath.Join(dir, file)) }
	if err := os.MkdirAll(h.stages(), 0o755); err != nil {
		return rep, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) { // the same request again: its answer was lost
			rep.NeedBinary, rep.NeedCarry = needs(fileBinary), rep.Carries && needs(fileCarried)
			return rep, nil
		}
		return rep, err
	}
	// (0644, as the installer copies the manifest with its mode; the folder itself is private)
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			os.RemoveAll(dir)
			return rep, err
		}
	}
	h.adopt(dir, rel, req.Carry)
	rep.NeedBinary, rep.NeedCarry = needs(fileBinary), rep.Carries && needs(fileCarried)
	return rep, nil
}

// checkCarry says why this host does not pass a release on as asked.
func (h *Host) checkCarry(c Carry, rel trust.Release) error {
	if h.CanCarry == nil {
		return errors.New("the manifest it runs does not name it in release.couriers")
	}
	for _, t := range c.Hosts {
		if t == h.Self || !slices.Contains(rel.Hosts, t) {
			return fmt.Errorf("the release is not signed for %q", t)
		}
	}
	if len(c.Hosts) == 0 || (rel.Binaries[c.Platform] == "" && !rel.ManifestOnly()) {
		return errors.New("the release has nothing to pass on")
	}
	return h.CanCarry()
}

// adopt clears the other releases staged here that are not being installed: one deploy at a time, the newest. A binary one of them already has, if it is
// the one this release names, moves over, so asking again after an expiry sends nothing twice.
func (h *Host) adopt(dir string, rel trust.Release, carry *Carry) {
	want := map[string]string{fileBinary: h.Platform}
	if carry != nil {
		want[fileCarried] = carry.Platform
	}
	others, _ := filepath.Glob(filepath.Join(h.stages(), stagePrefix+"*"))
	for _, o := range others {
		if o == dir {
			continue
		}
		if exists(filepath.Join(o, fileStarted)) {
			if h.statusOf(o).State == StateRunning {
				continue
			}
		} else if !rel.ManifestOnly() {
			for file, platform := range want {
				if !exists(filepath.Join(dir, file)) && rel.CheckBinary(filepath.Join(o, file), platform) == nil {
					_ = os.Rename(filepath.Join(o, file), filepath.Join(dir, file)) // when it fails the binary is sent again
				}
			}
		}
		os.RemoveAll(o)
	}
}

// TakeBinary stores a staged release's binary, if it is the one the release was signed for.
func (h *Host) TakeBinary(id string, body io.Reader) error {
	return h.take(id, fileBinary, func(string) (string, error) { return h.Platform, nil }, body)
}

// TakeCarried stores the binary a courier passes on, if it is the one the release was signed for.
func (h *Host) TakeCarried(id string, body io.Reader) error {
	return h.take(id, fileCarried, func(dir string) (string, error) {
		c, err := readCarry(dir)
		if err != nil {
			return "", refuse(http.StatusConflict, "%s was not asked to pass this release on", h.Self)
		}
		return c.Platform, nil
	}, body)
}

func (h *Host) take(id, file string, platformOf func(dir string) (string, error), body io.Reader) error {
	h.mu.Lock()
	dir, err := h.stage(id)
	var rel trust.Release
	var platform string
	if err == nil {
		rel, err = readRelease(dir)
	}
	if err == nil {
		platform, err = platformOf(dir)
	}
	h.mu.Unlock()
	if err != nil {
		return err
	}
	want := rel.Binaries[platform]
	if want == "" {
		return refuse(http.StatusConflict, "the release has no binary for %s", platform)
	}
	f, err := os.CreateTemp(dir, "upload-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	sum := sha512.New()
	_, err = io.Copy(io.MultiWriter(f, sum), body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return refuse(http.StatusBadRequest, "the binary did not arrive whole: %v", err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != want {
		return refuse(http.StatusBadRequest, "the binary is not the one the release was signed for")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if exists(filepath.Join(dir, fileApproved)) {
		return refuse(http.StatusConflict, "the release is approved already")
	}
	if err := os.Chmod(f.Name(), 0o700); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, file))
}

// Approve takes the owner's approval of a staged release. Every check is made here, on this host's own pinned keys and clock: who carried it proves nothing.
func (h *Host) Approve(id string, a trust.Approval) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	dir, err := h.stage(id)
	if err != nil {
		return Status{}, err
	}
	if exists(filepath.Join(dir, fileApproved)) { // the same approval again: its answer was lost
		return h.statusOf(dir), nil
	}
	keys, err := h.keys()
	if err != nil {
		return Status{}, err
	}
	s, man, err := readSigned(dir)
	if err != nil {
		return Status{}, err
	}
	s.Approval = &a
	now := h.now()
	if err := s.Release.CheckTime(now); err != nil {
		return Status{}, refuse(http.StatusConflict, "%v", err)
	}
	if _, err := offered(s.Statement, s.ReleaseSig, keys, h.Site, now); err != nil {
		return Status{}, err
	}
	if err := h.meant(s.Release); err != nil {
		return Status{}, err
	}
	sig, err := s.Encode()
	if err != nil {
		return Status{}, err
	}
	res, err := trust.VerifyManifest(man, sig, keys, now)
	if err != nil {
		return Status{}, refuse(http.StatusForbidden, "%v", err)
	}
	if !s.Release.ManifestOnly() {
		if err := s.Release.CheckBinary(filepath.Join(dir, fileBinary), h.Platform); err != nil {
			return Status{}, refuse(http.StatusConflict, "%v", err)
		}
	}
	if err := h.newer(s.Release); err != nil {
		return Status{}, err
	}
	if exists(filepath.Join(dir, fileCarry)) { // kept apart from the stage, which the next deploy clears
		if err := h.keepForOthers(dir, s.Release, man, sig, now); err != nil {
			return Status{}, fmt.Errorf("keeping the release for the hosts it is passed on to: %w", err)
		}
	}
	// The floor first: from here on this statement is used up, whatever happens next.
	if err := h.setFloor(s.Release); err != nil {
		return Status{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, fileSig), sig, 0o644); err != nil {
		return Status{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, fileApproved), []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return Status{}, err
	}
	log.Printf("release: %s (%s) is approved by %s", s.Release.Version, trust.ShortDigest(s.Statement), res.By)
	return h.statusOf(dir), nil
}

// Install starts an approved release's install. Started once, it is not started again, whatever became of it.
func (h *Host) Install(ctx context.Context, id string) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	dir, err := h.stage(id)
	if err != nil {
		return Status{}, err
	}
	st := h.statusOf(dir)
	switch st.State {
	case StateStaged:
		return st, refuse(http.StatusForbidden, "the release is not approved")
	case StateApproved:
	default:
		return st, nil
	}
	at, err := readTime(filepath.Join(dir, fileApproved))
	if err != nil {
		return st, err
	}
	now := h.now()
	if now.Before(at.Add(-time.Minute)) || !now.Before(at.Add(InstallWindow)) {
		return st, refuse(http.StatusConflict, "the approval was for an install within %s of %s: ask again", InstallWindow, at.Format(time.RFC3339))
	}
	s, man, err := readSigned(dir)
	if err != nil {
		return st, err
	}
	if err := h.newerThanInUse(s.Release); err != nil { // deployed from the workstation in the meantime
		return st, err
	}
	// Checked again, with the keys pinned now: a key may have been unpinned since, and the files waited on the disk.
	keys, err := h.keys()
	if err != nil {
		return st, err
	}
	sig, err := os.ReadFile(filepath.Join(dir, fileSig))
	if err != nil {
		return st, err
	}
	if _, err := trust.VerifyManifest(man, sig, keys, now); err != nil {
		return st, refuse(http.StatusForbidden, "%v", err)
	}
	return h.launch(ctx, dir, s.Release, now)
}

// launch unpacks a release that is checked and approved, and starts its installer.
func (h *Host) launch(ctx context.Context, dir string, rel trust.Release, now time.Time) (Status, error) {
	st := h.statusOf(dir)
	var err error
	if rel.ManifestOnly() {
		err = Unpack(dir, h.Self)
	} else {
		bin := filepath.Join(dir, fileBinary)
		if err := rel.CheckBinary(bin, h.Platform); err != nil {
			return st, refuse(http.StatusConflict, "%v", err)
		}
		uctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		var out []byte
		if out, err = exec.CommandContext(uctx, bin, "release", "unpack", "--host", h.Self, dir).CombinedOutput(); err != nil {
			err = fmt.Errorf("%v: %s", err, bytes.TrimSpace(out))
		}
	}
	if err != nil {
		return st, refuse(http.StatusUnprocessableEntity, "the release cannot be installed here, and nothing was changed: %v", err)
	}
	started := filepath.Join(dir, fileStarted)
	if err := os.WriteFile(started, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return st, err
	}
	if err := h.Start(ctx, rel.ID, dir); errors.Is(err, errMayRun) {
		log.Printf("release: %v", err) // run-install.sh says so when it does; until then, and if it never does, this counts as started
	} else if err != nil {
		os.Remove(started)
		return st, fmt.Errorf("the install could not be started, and nothing was changed: %w", err)
	}
	log.Printf("release: installing %s (%s)", rel.Version, trust.ShortDigest(rel.Bytes()))
	return h.statusOf(dir), nil
}

// Status is where a release is.
func (h *Host) Status(id string) (Status, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	dir, err := h.stage(id)
	if err != nil {
		return Status{}, err
	}
	return h.statusOf(dir), nil
}

// Told notes that the owner has heard that this release's deploy did not finish: a courier then does not report that it waits.
func (h *Host) Told(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, dir := range h.keptAs(id) {
		if err := os.WriteFile(filepath.Join(dir, fileTold), nil, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Withdraw forgets a release that is not being installed, for the hosts it was to be passed on to as well.
func (h *Host) Withdraw(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	dir, err := h.stage(id)
	if err != nil {
		return nil // gone already, or never here
	}
	if exists(filepath.Join(dir, fileStarted)) {
		return refuse(http.StatusConflict, "the install was started")
	}
	for _, k := range h.keptAs(id) {
		os.RemoveAll(k)
	}
	return os.RemoveAll(dir)
}

// statusOf reads a stage: run-install.sh writes install.pid when it starts and install.rc when it ends.
func (h *Host) statusOf(dir string) Status {
	if !exists(filepath.Join(dir, fileApproved)) {
		return Status{State: StateStaged}
	}
	started, err := readTime(filepath.Join(dir, fileStarted))
	if err != nil {
		return Status{State: StateApproved}
	}
	st := Status{State: StateDied, RC: -1}
	if pid, err := readInt(filepath.Join(dir, "install.pid")); err == nil {
		if pid > 0 && syscall.Kill(pid, 0) == nil {
			st.State = StateRunning
		}
	} else if h.now().Sub(started) < startGrace {
		st.State = StateRunning
	}
	// after the pid: an install that ends between the two has written its status by then
	if rc, err := readInt(filepath.Join(dir, "install.rc")); err == nil {
		st.State, st.RC = StateDone, rc
	}
	st.Log = tail(filepath.Join(dir, "install.log"))
	return st
}

// floor is the newest release an approval was taken for: that one and every older one are used up.
type floor struct {
	ID   string    `json:"id"`
	Made time.Time `json:"made"`
}

func (h *Host) floorPath() string { return filepath.Join(h.Root, "approved-release.json") }

func (h *Host) setFloor(rel trust.Release) error {
	b, err := json.Marshal(floor{ID: rel.ID, Made: rel.Made})
	if err != nil {
		return err
	}
	tmp := h.floorPath() + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync() // a power cut must not bring a used approval back
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, h.floorPath())
}

// newer refuses a release whose approval was used here, one made no later than such a release, and one older than the manifest in use.
func (h *Host) newer(rel trust.Release) error {
	b, err := os.ReadFile(h.floorPath())
	if err == nil {
		var f floor
		if err := json.Unmarshal(b, &f); err != nil {
			return fmt.Errorf("%s: %w", h.floorPath(), err)
		}
		if !rel.Made.After(f.Made) {
			return refuse(http.StatusConflict, "an approval is used once, and this release is not newer than the last one approved here (%s)", f.Made.Format(time.RFC3339))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return h.newerThanInUse(rel)
}

func (h *Host) newerThanInUse(rel trust.Release) error {
	sig, err := os.ReadFile(h.ManifestPath + ".sig")
	if err != nil {
		return fmt.Errorf("the signature of the manifest in use: %w", err)
	}
	at, err := trust.SignedAt(sig)
	if err != nil {
		return fmt.Errorf("the signature of the manifest in use: %w", err)
	}
	if !rel.Made.After(at) {
		return refuse(http.StatusConflict, "the release is not newer than the one in use (%s)", at.Format(time.RFC3339))
	}
	return nil
}

func readRelease(dir string) (trust.Release, error) {
	b, err := os.ReadFile(filepath.Join(dir, fileStatement))
	if err != nil {
		return trust.Release{}, err
	}
	return trust.ParseRelease(b)
}

// readSigned reads a stage's release, with the workstation's signature only, and its manifest.
func readSigned(dir string) (trust.SignedRelease, []byte, error) {
	var s trust.SignedRelease
	var err error
	if s.Statement, err = os.ReadFile(filepath.Join(dir, fileStatement)); err != nil {
		return s, nil, err
	}
	if s.Release, err = trust.ParseRelease(s.Statement); err != nil {
		return s, nil, err
	}
	if s.ReleaseSig, err = os.ReadFile(filepath.Join(dir, fileReleaseSig)); err != nil {
		return s, nil, err
	}
	man, err := os.ReadFile(filepath.Join(dir, fileManifest))
	return s, man, err
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readTime(path string) (time.Time, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
}

func readInt(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

// tail is the end of a file, "" when it cannot be read.
func tail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(b) > maxLog {
		b = b[len(b)-maxLog:]
	}
	return string(b)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
