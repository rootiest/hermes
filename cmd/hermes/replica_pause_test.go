// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const portainerManifest = `version: 1
hosts:
  atlas: {tailnet: 100.64.0.1, role: worker}
  heracles: {tailnet: 100.64.0.2, role: witness}
services:
  portainer:
    compose: docker/portainer
    home: atlas
    fallbacks: [heracles]
    data:
      - {path: docker/portainer/data/portainer.db, kind: boltdb}
      - {path: docker/portainer/data, kind: files, container: portainer, mount: /data, pause: true}
    replica: {mode: on, schedule: "every 5m"}
`

func dataTar() []byte {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	at := time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC)
	w.WriteHeader(&tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o700, ModTime: at})
	w.WriteHeader(&tar.Header{Name: "data/portainer.db", Typeflag: tar.TypeReg, Mode: 0o600, Size: 4, ModTime: at})
	w.Write([]byte("bolt"))
	w.WriteHeader(&tar.Header{Name: "data/certs/", Typeflag: tar.TypeDir, Mode: 0o700, ModTime: at})
	w.WriteHeader(&tar.Header{Name: "data/portainer.key", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3, ModTime: at})
	w.Write([]byte("key"))
	w.Close()
	return b.Bytes()
}

// watchedDocker is the fake Docker that notes the container's state at the moment its archive is read.
type watchedDocker struct {
	*dockeract.Fake
	stateAtArchive string
	archiveErr     error
	archiveBody    func() io.ReadCloser
	archiveCtx     func(context.Context) io.ReadCloser // a body that notices its request's context, as an HTTP body does
}

func (w *watchedDocker) Archive(ctx context.Context, container, p string) (io.ReadCloser, error) {
	w.stateAtArchive = w.Fake.ContainerList[0].State
	if w.archiveErr != nil {
		return nil, w.archiveErr
	}
	if w.archiveBody != nil {
		return w.archiveBody(), nil
	}
	if w.archiveCtx != nil {
		return w.archiveCtx(ctx), nil
	}
	return w.Fake.Archive(ctx, container, p)
}

func pauseRig(t *testing.T, state string) (*watchedDocker, func(context.Context) (string, error), string) {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(portainerManifest))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		t.Fatal(err)
	}
	fake := &dockeract.Fake{ContainerList: []dockeract.Container{{ID: "c1", Name: "portainer", State: state}},
		Archives: map[string][]byte{"portainer:/data": dataTar()}}
	w := &watchedDocker{Fake: fake}
	out := t.TempDir()
	o, skipped := replicaOwnerFor(m, "atlas", "/home/u", out, w)
	if o == nil || len(o.Services) != 1 || len(o.Services[0].Trees) != 1 || len(o.Services[0].Subjects) != 0 {
		t.Fatalf("one tree, no databases (the BoltDB is in the tree): %+v %v", o, skipped)
	}
	tr := o.Services[0].Trees[0]
	if tr.Name != "data" || tr.Source == nil || tr.Root != "" {
		t.Fatalf("%+v", tr)
	}
	return w, tr.Source, out
}

func TestPortainersDataIsReadThroughItsContainerWhilePaused(t *testing.T) {
	w, source, out := pauseRig(t, "running")
	root, err := source(context.Background())
	if err != nil || root != filepath.Join(out, "portainer", "mounts", "data") {
		t.Fatalf("%q %v", root, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "portainer.db")); err != nil || string(b) != "bolt" {
		t.Errorf("the BoltDB is in the copy: %q %v", b, err)
	}
	if st, _ := os.Stat(filepath.Join(root, "portainer.key")); st == nil || st.Mode().Perm() != 0o600 {
		t.Errorf("modes are kept: %v", st)
	}
	if w.stateAtArchive != "paused" {
		t.Errorf("the container was %s while its archive was read", w.stateAtArchive)
	}
	if got := strings.Join(w.Called(""), "|"); !strings.Contains(got, "PauseContainer portainer") || strings.Index(got, "PauseContainer") > strings.Index(got, "UnpauseContainer") {
		t.Errorf("paused, then thawed: %s", got)
	}
	if w.Fake.ContainerList[0].State != "running" {
		t.Errorf("thawed: %s", w.Fake.ContainerList[0].State)
	}
	if ents, _ := os.ReadDir(filepath.Join(out, "portainer", "mounts")); len(ents) != 1 {
		t.Errorf("no archive file or scratch folder left behind: %v", ents)
	}
}

func TestAFailedCopyStillThawsTheContainer(t *testing.T) {
	w, source, _ := pauseRig(t, "running")
	w.archiveErr = errors.New("engine hiccup")
	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "engine hiccup") {
		t.Fatalf("%v", err)
	}
	if w.Fake.ContainerList[0].State != "running" {
		t.Errorf("thawed after a failed copy: %s", w.Fake.ContainerList[0].State)
	}
	// a copy cut off by the size bound
	old := maxPausedArchive
	defer func() { maxPausedArchive = old }()
	maxPausedArchive = 10
	w.archiveErr = nil
	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "over 10 bytes") || w.Fake.ContainerList[0].State != "running" {
		t.Errorf("an archive over the bound is abandoned, thawed: %v %s", err, w.Fake.ContainerList[0].State)
	}
	// a stream that dies half way
	maxPausedArchive = old
	w.archiveBody = func() io.ReadCloser {
		return io.NopCloser(io.MultiReader(bytes.NewReader(dataTar()[:100]), errReader{}))
	}
	if _, err := source(context.Background()); err == nil || w.Fake.ContainerList[0].State != "running" {
		t.Errorf("a broken stream: %v %s", err, w.Fake.ContainerList[0].State)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestAnUnpauseThatFailsIsReported(t *testing.T) {
	w, source, _ := pauseRig(t, "running")
	w.Fake.Fail = map[string]error{"UnpauseContainer portainer": errors.New("engine down")}
	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "thawing portainer") {
		t.Errorf("%v", err)
	}
}

func TestNothingIsPausedWhenItIsNotHermessToPause(t *testing.T) {
	// already paused by something else: not touched, not thawed
	w, source, _ := pauseRig(t, "paused")
	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "already paused by something else") {
		t.Errorf("%v", err)
	}
	if got := w.Called("UnpauseContainer"); len(got) != 0 || w.Fake.ContainerList[0].State != "paused" {
		t.Errorf("left as it was: %v %s", got, w.Fake.ContainerList[0].State)
	}
	// not running: nothing to pause, the data is read as it is
	w, source, _ = pauseRig(t, "exited")
	if _, err := source(context.Background()); err != nil || len(w.Called("PauseContainer")) != 0 || w.stateAtArchive != "exited" {
		t.Errorf("%v %v", err, w.Called("PauseContainer"))
	}
	// the kill switch: not paused, no copy
	w, source, _ = pauseRig(t, "running")
	killed := true
	defer func(f func() bool) { killSwitchSet = f }(killSwitchSet)
	killSwitchSet = func() bool { return killed }
	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "kill switch") || len(w.Called("PauseContainer")) != 0 {
		t.Errorf("%v", err)
	}
	// a pause the Engine refuses
	killed = false
	w.Fake.Fail = map[string]error{"PauseContainer portainer": errors.New("no")}
	if _, err := source(context.Background()); err == nil || len(w.Called("UnpauseContainer")) != 0 {
		t.Errorf("a failed pause is not thawed: %v", err)
	}
}

func TestPortainerIsSkippedWithoutDocker(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(portainerManifest))
	if err != nil {
		t.Fatal(err)
	}
	if o, skipped := replicaOwnerFor(m, "atlas", "/home/u", t.TempDir(), nil); o != nil || !strings.Contains(strings.Join(skipped, " "), "cannot be read here") {
		t.Errorf("%v %v", o, skipped)
	}
}

func TestTheContainerIsThawedEvenWhenTheCopyPanics(t *testing.T) {
	w, source, _ := pauseRig(t, "running")
	w.archiveBody = func() io.ReadCloser { panic("boom") }
	func() {
		defer func() { _ = recover() }()
		source(context.Background())
	}()
	if w.Fake.ContainerList[0].State != "running" {
		t.Errorf("a panic does not leave Portainer frozen: %s", w.Fake.ContainerList[0].State)
	}
}

func TestTheCopyOfAFrozenContainerHasATimeLimit(t *testing.T) {
	old := pauseWindow
	defer func() { pauseWindow = old }()
	pauseWindow = 50 * time.Millisecond
	w, source, _ := pauseRig(t, "running")
	w.archiveCtx = func(ctx context.Context) io.ReadCloser { return slowBody{ctx} }
	start := time.Now()
	if _, err := source(context.Background()); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	if w.Fake.ContainerList[0].State != "running" {
		t.Errorf("thawed after the window: %s", w.Fake.ContainerList[0].State)
	}
}

// slowBody never gives a byte until its request's context ends.
type slowBody struct{ ctx context.Context }

func (b slowBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (slowBody) Close() error               { return nil }

func TestNoScratchFileMeansNoPause(t *testing.T) {
	w, source, out := pauseRig(t, "running")
	os.MkdirAll(filepath.Join(out, "portainer", "mounts"), 0o700)
	os.Chmod(filepath.Join(out, "portainer", "mounts"), 0o500)
	defer os.Chmod(filepath.Join(out, "portainer", "mounts"), 0o700)
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	if _, err := source(context.Background()); err == nil || len(w.Called("PauseContainer")) != 0 {
		t.Errorf("nothing is paused when the copy cannot even start: %v %v", err, w.Called("PauseContainer"))
	}
}

func TestOnlyAnEntryThatAsksForItPausesAContainer(t *testing.T) {
	m, err := manifest.Parse(strings.NewReader(strings.Replace(portainerManifest, ", pause: true", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	fake := &dockeract.Fake{ContainerList: []dockeract.Container{{ID: "c1", Name: "portainer", State: "running"}}, Archives: map[string][]byte{"portainer:/data": dataTar()}}
	o, _ := replicaOwnerFor(m, "atlas", "/home/u", t.TempDir(), fake)
	if _, err := o.Services[0].Trees[0].Source(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fake.Called("PauseContainer"); len(got) != 0 {
		t.Errorf("no pause: true, no pause: %v", got)
	}
}

func TestContainerPausedByHermesIsResumedAfterKill(t *testing.T) {
	// If Hermes paused portainer (ID c1) and was killed before thawing, the pause record stays on disk and lets Hermes resume it on the next copy.
	w, source, out := pauseRig(t, "running")
	// First run fails to unpause (simulating Hermes killed / unable to thaw), leaving portainer paused and the record present.
	w.Fake.Fail = map[string]error{"UnpauseContainer portainer": errors.New("killed before thaw")}
	if _, err := source(context.Background()); err == nil {
		t.Fatal("expected thaw error")
	}
	if w.Fake.ContainerList[0].State != "paused" {
		t.Fatalf("still paused: %s", w.Fake.ContainerList[0].State)
	}
	recPath := filepath.Join(out, "paused-portainer.json")
	if _, err := os.Stat(recPath); err != nil {
		t.Fatalf("pause record must remain while container is still paused: %v", err)
	}

	// Next copy sees portainer paused with matching ID c1: it must resume it and complete the copy, removing the record afterwards.
	w.Fake.Fail = nil
	if _, err := source(context.Background()); err != nil {
		t.Fatalf("expected recovery when record matches paused container ID: %v", err)
	}
	if w.Fake.ContainerList[0].State != "running" {
		t.Errorf("resumed and thawed: %s", w.Fake.ContainerList[0].State)
	}
	if _, err := os.Stat(recPath); !os.IsNotExist(err) {
		t.Errorf("pause record must be removed after thaw: %v", err)
	}

	// A paused container with a different ID must never be resumed (somebody else paused a recreated container).
	w, source, out = pauseRig(t, "paused")
	w.Fake.ContainerList[0].ID = "c2"
	if err := os.WriteFile(filepath.Join(out, "paused-portainer.json"), []byte(`{"container":"portainer","id":"c1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "already paused by something else") {
		t.Fatalf("different ID must be refused: %v", err)
	}
	if got := w.Called("UnpauseContainer"); len(got) != 0 {
		t.Errorf("must not unpause different ID: %v", got)
	}
}

func TestDaemonStartupResumesOnlyContainerPausedByHermes(t *testing.T) {
	out := t.TempDir()
	rec := pauseRecord{Container: "portainer", ID: "c1", At: time.Now().UTC()}
	if err := writePauseRecord(pauseRecordPath(out, "portainer"), rec); err != nil {
		t.Fatal(err)
	}

	// Matching paused container is unpaused and its record removed.
	fake := &dockeract.Fake{ContainerList: []dockeract.Container{{ID: "c1", Name: "portainer", State: "paused"}}}
	resumePausedContainers(context.Background(), out, fake, nil)
	if fake.ContainerList[0].State != "running" || len(fake.Called("UnpauseContainer")) != 1 {
		t.Fatalf("expected unpause on matching paused container: %s %v", fake.ContainerList[0].State, fake.Called("UnpauseContainer"))
	}
	if _, err := os.Stat(pauseRecordPath(out, "portainer")); !os.IsNotExist(err) {
		t.Errorf("record must be removed after unpause: %v", err)
	}

	// Different container ID (recreated and paused by someone else) must NOT be unpaused; stale record is cleaned up.
	if err := writePauseRecord(pauseRecordPath(out, "portainer"), rec); err != nil {
		t.Fatal(err)
	}
	other := &dockeract.Fake{ContainerList: []dockeract.Container{{ID: "c2", Name: "portainer", State: "paused"}}}
	resumePausedContainers(context.Background(), out, other, nil)
	if other.ContainerList[0].State != "paused" || len(other.Called("UnpauseContainer")) != 0 {
		t.Fatalf("must not unpause different ID: %s %v", other.ContainerList[0].State, other.Called("UnpauseContainer"))
	}
	if _, err := os.Stat(pauseRecordPath(out, "portainer")); !os.IsNotExist(err) {
		t.Errorf("stale record must be cleaned up: %v", err)
	}

	// If UnpauseContainer fails at startup, the record stays so a later run can retry.
	if err := writePauseRecord(pauseRecordPath(out, "portainer"), rec); err != nil {
		t.Fatal(err)
	}
	failing := &dockeract.Fake{
		ContainerList: []dockeract.Container{{ID: "c1", Name: "portainer", State: "paused"}},
		Fail:          map[string]error{"UnpauseContainer portainer": errors.New("docker busy")},
	}
	resumePausedContainers(context.Background(), out, failing, nil)
	if _, err := os.Stat(pauseRecordPath(out, "portainer")); err != nil {
		t.Errorf("record must remain when unpause fails: %v", err)
	}
}

type pauseErrorDocker struct {
	*dockeract.Fake
	pauseSideEffect func()
	containersErr   error
	containersCalls int
}

func (d *pauseErrorDocker) PauseContainer(ctx context.Context, id string) error {
	if d.pauseSideEffect != nil {
		d.pauseSideEffect()
	}
	return d.Fake.PauseContainer(ctx, id)
}

func (d *pauseErrorDocker) Containers(ctx context.Context) ([]dockeract.Container, error) {
	d.containersCalls++
	if d.containersErr != nil && d.containersCalls > 1 {
		return nil, d.containersErr
	}
	return d.Fake.Containers(ctx)
}

func TestPauseErrorChecksActualContainerState(t *testing.T) {
	// 1. PauseContainer returns an error (e.g. timeout) after Docker already paused the container: must thaw it and remove the record.
	w, _, out := pauseRig(t, "running")
	ped := &pauseErrorDocker{
		Fake: w.Fake,
		pauseSideEffect: func() {
			w.Fake.ContainerList[0].State = "paused"
		},
	}
	ped.Fake.Fail = map[string]error{"PauseContainer portainer": context.DeadlineExceeded}
	m, err := manifest.Parse(strings.NewReader(portainerManifest))
	if err != nil {
		t.Fatal(err)
	}
	o, _ := replicaOwnerFor(m, "atlas", "/home/u", out, ped)
	if _, err := o.Services[0].Trees[0].Source(context.Background()); err == nil {
		t.Fatal("expected error from PauseContainer")
	}
	if ped.Fake.ContainerList[0].State != "running" {
		t.Fatalf("container paused despite error must be thawed: state=%s", ped.Fake.ContainerList[0].State)
	}
	if len(ped.Called("UnpauseContainer")) != 1 {
		t.Fatalf("expected UnpauseContainer call, got %v", ped.Called("UnpauseContainer"))
	}
	if _, err := os.Stat(pauseRecordPath(out, "portainer")); !os.IsNotExist(err) {
		t.Errorf("record must be removed after thawing: %v", err)
	}

	// 2. PauseContainer fails and container is still running: no thaw, record removed.
	w, _, out = pauseRig(t, "running")
	ped = &pauseErrorDocker{Fake: w.Fake}
	ped.Fake.Fail = map[string]error{"PauseContainer portainer": errors.New("refused")}
	o, _ = replicaOwnerFor(m, "atlas", "/home/u", out, ped)
	if _, err := o.Services[0].Trees[0].Source(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if len(ped.Called("UnpauseContainer")) != 0 {
		t.Errorf("must not unpause running container: %v", ped.Called("UnpauseContainer"))
	}
	if _, err := os.Stat(pauseRecordPath(out, "portainer")); !os.IsNotExist(err) {
		t.Errorf("record must be removed when container is not paused: %v", err)
	}

	// 3. PauseContainer fails and state lookup fails (unknown state): keep the record.
	w, _, out = pauseRig(t, "running")
	ped = &pauseErrorDocker{Fake: w.Fake, containersErr: errors.New("daemon unreachable")}
	ped.Fake.Fail = map[string]error{"PauseContainer portainer": context.DeadlineExceeded}
	o, _ = replicaOwnerFor(m, "atlas", "/home/u", out, ped)
	if _, err := o.Services[0].Trees[0].Source(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if _, err := os.Stat(pauseRecordPath(out, "portainer")); err != nil {
		t.Errorf("record must be kept when state is unknown: %v", err)
	}
}

func TestLeftoverPauseRecordRemovedWhenContainerRunningEvenWithKillSwitch(t *testing.T) {
	w, source, out := pauseRig(t, "running")
	rec := pauseRecord{Container: "portainer", ID: "c1", At: time.Now().UTC()}
	recPath := pauseRecordPath(out, "portainer")
	if err := writePauseRecord(recPath, rec); err != nil {
		t.Fatal(err)
	}
	killed := true
	defer func(f func() bool) { killSwitchSet = f }(killSwitchSet)
	killSwitchSet = func() bool { return killed }

	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "kill switch") {
		t.Fatalf("expected kill switch error, got %v", err)
	}
	if _, err := os.Stat(recPath); !os.IsNotExist(err) {
		t.Fatalf("leftover record must be removed when container is running: %v", err)
	}

	// Somebody else pauses portainer later: neither startup nor snapshot may unpause it.
	killed = false
	w.Fake.ContainerList[0].State = "paused"
	resumePausedContainers(context.Background(), out, w.Fake, nil)
	if _, err := source(context.Background()); err == nil || !strings.Contains(err.Error(), "already paused by something else") {
		t.Fatalf("must refuse someone else's pause: %v", err)
	}
	if len(w.Called("UnpauseContainer")) != 0 {
		t.Errorf("must not unpause someone else's container: %v", w.Called("UnpauseContainer"))
	}
}
