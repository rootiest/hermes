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
