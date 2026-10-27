// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package dockeract

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var bg = context.Background()

// engine is a fake Docker Engine on a Unix socket, replying with canned JSON shaped like the real API (sampled from Docker 29 on 2026-10-16).
type engine struct {
	mu   sync.Mutex
	reqs []string
	h    http.HandlerFunc
	c    *Client
}

func newEngine(t *testing.T, h http.HandlerFunc) *engine {
	t.Helper()
	e := &engine{h: h}
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.reqs = append(e.reqs, r.Method+" "+r.URL.RequestURI())
		e.mu.Unlock()
		e.h(w, r)
	}))
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	e.c = New(sock)
	return e
}

func (e *engine) requests() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.reqs...)
}

func TestListings(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/images/json":
			w.Write([]byte(`[{"Id":"sha256:aa","RepoTags":["git.rootiest.dev/rootiest/hermes-ci:cb29788c","git.rootiest.dev/rootiest/hermes-ci:latest"],"RepoDigests":["git.rootiest.dev/rootiest/hermes-ci@sha256:ff"],"Created":1760000000,"Size":1500},
				{"Id":"sha256:bb","RepoTags":["<none>:<none>"],"Created":1,"Size":20},{"Id":"sha256:cc","RepoTags":null,"Created":2,"Size":30}]`))
		case "/containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("containers must be listed in every state")
			}
			w.Write([]byte(`[{"Id":"c1","Names":["/hub-status"],"Image":"rootiest-hub:latest","ImageID":"sha256:dd","State":"running","Created":1760000100,
				"Labels":{"com.docker.compose.project":"hub","com.docker.compose.project.working_dir":"/home/rootiest/docker/hub"},
				"Mounts":[{"Type":"bind","Source":"/x","Destination":"/data"},{"Type":"volume","Name":"act-toolcache","Destination":"/opt"}]},
				{"Id":"c2","Names":[],"Image":"x","ImageID":"sha256:ee","State":"exited","Created":3,"Mounts":null}]`))
		case "/volumes":
			w.Write([]byte(`{"Volumes":[{"Name":"act-toolcache","Driver":"local","CreatedAt":"2026-10-04T05:40:27Z"},{"Name":"nodate","Driver":"local"}],"Warnings":null}`))
		case "/system/df":
			if r.URL.Query().Get("type") != "build-cache" {
				t.Error("only the build cache is asked for")
			}
			w.Write([]byte(`{"BuildCache":[{"ID":"k1","InUse":false,"Size":467005984,"LastUsedAt":"2026-10-16T20:17:55.430939876Z","Type":"regular"," Parents":["k0","kx"]},{"ID":"k2","InUse":true,"Size":5,"LastUsedAt":null,"Parents":["k1"]}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	imgs, err := e.c.Images(bg)
	if err != nil || len(imgs) != 3 {
		t.Fatalf("images: %v %v", imgs, err)
	}
	if len(imgs[0].Tags) != 2 || imgs[0].Created.Unix() != 1760000000 || imgs[0].Size != 1500 {
		t.Errorf("tagged image: %+v", imgs[0])
	}
	if len(imgs[0].Digests) != 1 || len(imgs[1].Digests) != 0 {
		t.Errorf("digests: %+v %+v", imgs[0], imgs[1])
	}
	if len(imgs[1].Tags) != 0 || len(imgs[2].Tags) != 0 {
		t.Errorf("an untagged image has no tags, not a <none>:<none> one: %+v %+v", imgs[1], imgs[2])
	}
	cts, err := e.c.Containers(bg)
	if err != nil || len(cts) != 2 {
		t.Fatalf("containers: %v %v", cts, err)
	}
	if cts[0].Name != "hub-status" || cts[0].ImageID != "sha256:dd" || cts[0].State != "running" || len(cts[0].Volumes) != 1 || cts[0].Volumes[0] != "act-toolcache" {
		t.Errorf("only named volumes count, not bind mounts: %+v", cts[0])
	}
	if cts[0].Labels["com.docker.compose.project.working_dir"] != "/home/rootiest/docker/hub" {
		t.Errorf("labels: %+v", cts[0].Labels)
	}
	if cts[1].Name != "" || len(cts[1].Volumes) != 0 {
		t.Errorf("%+v", cts[1])
	}
	vols, err := e.c.Volumes(bg)
	if err != nil || len(vols) != 2 || vols[0].Created.Format(time.RFC3339) != "2026-10-04T05:40:27Z" || !vols[1].Created.IsZero() {
		t.Errorf("volumes: %+v %v", vols, err)
	}
	cache, err := e.c.BuildCache(bg)
	if len(cache) == 2 && (len(cache[0].Parents) != 2 || cache[0].Parents[0] != "k0" || len(cache[1].Parents) != 1 || cache[1].Parents[0] != "k1") {
		t.Errorf("parents come from Docker's ' Parents' (leading space) or Parents: %+v %+v", cache[0].Parents, cache[1].Parents)
	}
	if err != nil || len(cache) != 2 || cache[0].Size != 467005984 || cache[0].InUse || cache[0].LastUsed.Year() != 2026 || !cache[1].InUse || !cache[1].LastUsed.IsZero() {
		t.Errorf("cache: %+v %v", cache, err)
	}
}

func TestRemovalsAreNeverForced(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK); w.Write([]byte(`[]`)) })
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.c.RemoveImage(bg, "git.rootiest.dev/rootiest/hermes-ci:cb29788c"))
	must(e.c.RemoveImage(bg, "sha256:abc123"))
	must(e.c.RemoveContainer(bg, "GITEA-ACTIONS-TASK-1_x"))
	must(e.c.RemoveVolume(bg, "GITEA-ACTIONS-TASK-1"))
	reqs := e.requests()
	want := []string{
		"DELETE /images/git.rootiest.dev/rootiest/hermes-ci:cb29788c?force=0",
		"DELETE /images/sha256:abc123?force=0",
		"DELETE /containers/GITEA-ACTIONS-TASK-1_x?force=0&v=0",
		"DELETE /volumes/GITEA-ACTIONS-TASK-1?force=0",
	}
	for i, w := range want {
		if i >= len(reqs) || reqs[i] != w {
			t.Errorf("request %d: got %q, want %q", i, reqs, w)
		}
	}
	for _, r := range reqs {
		if strings.Contains(r, "force=1") || strings.Contains(r, "force=true") || strings.Contains(r, "v=1") {
			t.Errorf("a removal must never be forced or take volumes with it: %s", r)
		}
	}
}

func TestErrorsAreTyped(t *testing.T) {
	status := http.StatusConflict
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(`{"message":"conflict: unable to remove repository reference (must force) - container abc is using its referenced image"}`))
	})
	err := e.c.RemoveImage(bg, "x:y")
	if !errors.Is(err, ErrInUse) || !strings.Contains(err.Error(), "container abc is using") {
		t.Errorf("409 is ErrInUse and keeps Docker's message: %v", err)
	}
	status = http.StatusNotFound
	if err := e.c.RemoveVolume(bg, "v"); !errors.Is(err, ErrNotFound) {
		t.Errorf("404 is ErrNotFound: %v", err)
	}
	status = http.StatusInternalServerError
	err = e.c.RemoveContainer(bg, "c")
	if err == nil || errors.Is(err, ErrInUse) || errors.Is(err, ErrNotFound) {
		t.Errorf("anything else is a plain error: %v", err)
	}
}

func TestPruneBuildCache(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"CachesDeleted":["k1","k3"],"SpaceReclaimed":1234}`))
	})
	p, err := e.c.PruneBuildCache(bg, 168*time.Hour)
	if err != nil || len(p.Deleted) != 2 || p.Freed != 1234 {
		t.Fatalf("%+v %v", p, err)
	}
	reqs := e.requests()
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0], "POST /build/prune?") || !strings.Contains(reqs[0], "all=1") || !strings.Contains(reqs[0], "until") || !strings.Contains(reqs[0], "168h0m0s") {
		t.Errorf("request: %v", reqs)
	}
}

func TestUnusableNamesAreRefusedBeforeAnythingIsSent(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {})
	for _, bad := range []string{"", " x", "a b", "x?force=1", "x#y", "../etc", "a/../b", "-x", "x\ny", "x%2fy"} {
		if err := e.c.RemoveImage(bg, bad); err == nil {
			t.Errorf("RemoveImage(%q) must be refused", bad)
		}
		if err := e.c.RemoveVolume(bg, bad); err == nil {
			t.Errorf("RemoveVolume(%q) must be refused", bad)
		}
	}
	if n := len(e.requests()); n != 0 {
		t.Errorf("%d requests were sent for unusable names", n)
	}
}

func TestUnreachableEngineAndCanceledContext(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "none.sock"))
	if _, err := c.Images(bg); err == nil || !strings.Contains(err.Error(), "docker:") {
		t.Errorf("no engine: %v", err)
	}
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(300 * time.Millisecond) })
	ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := e.c.Volumes(ctx); err == nil || time.Since(start) > time.Second {
		t.Errorf("a canceled context must stop the call: %v after %v", err, time.Since(start))
	}
}

// TestRealEngineListings reads a real Docker Engine (read-only: it lists, it never removes). Run it with HERMES_DOCKER_SMOKE=1 (and DOCKER_SOCK if the
// socket is elsewhere) after changing the client, to check the JSON shapes against the Engine and not only against the canned ones above.
func TestRealEngineListings(t *testing.T) {
	if os.Getenv("HERMES_DOCKER_SMOKE") == "" {
		t.Skip("set HERMES_DOCKER_SMOKE=1 to read a real Docker Engine")
	}
	sock := os.Getenv("DOCKER_SOCK")
	if sock == "" {
		sock = DefaultSocket
	}
	c := New(sock)
	imgs, err := c.Images(bg)
	if err != nil {
		t.Fatal(err)
	}
	cts, err := c.Containers(bg)
	if err != nil {
		t.Fatal(err)
	}
	vols, err := c.Volumes(bg)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := c.BuildCache(bg)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d images, %d containers, %d volumes, %d build cache records", len(imgs), len(cts), len(vols), len(cache))
	for _, im := range imgs {
		if !strings.HasPrefix(im.ID, "sha256:") || im.Created.Year() < 2013 {
			t.Errorf("image: %+v", im)
		}
	}
	for _, ct := range cts {
		if ct.ID == "" || ct.State == "" || strings.HasPrefix(ct.Name, "/") {
			t.Errorf("container: %+v", ct)
		}
	}
	for _, v := range vols {
		if v.Name == "" || v.Created.IsZero() {
			t.Errorf("volume (no creation time?): %+v", v)
		}
	}
}

func TestPauseAndUnpause(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if err := e.c.PauseContainer(bg, "portainer"); err != nil {
		t.Fatal(err)
	}
	if err := e.c.UnpauseContainer(bg, "portainer"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.requests(), "|"); got != "POST /containers/portainer/pause|POST /containers/portainer/unpause" {
		t.Errorf("%s", got)
	}
	if e.c.PauseContainer(bg, "../x") == nil || e.c.UnpauseContainer(bg, "a b") == nil {
		t.Error("a name that is not a container's is refused before any request")
	}
	if len(e.requests()) != 2 {
		t.Errorf("%v", e.requests())
	}
}

func TestStopStartAndRootDir(t *testing.T) {
	status := http.StatusNoContent
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/info" {
			w.Write([]byte(`{"DockerRootDir":"/var/lib/docker","Driver":"overlay2"}`))
			return
		}
		w.WriteHeader(status)
	})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.c.StopContainer(bg, "act-runner-runner-1", 30*time.Second))
	must(e.c.StartContainer(bg, "act-runner-runner-1"))
	status = http.StatusNotModified // Docker's answer for a container that is already stopped or started
	must(e.c.StopContainer(bg, "act-runner-runner-1", 10*time.Second))
	must(e.c.StartContainer(bg, "act-runner-runner-1"))
	root, err := e.c.RootDir(bg)
	if err != nil || root != "/var/lib/docker" {
		t.Errorf("root dir: %q %v", root, err)
	}
	want := []string{"POST /containers/act-runner-runner-1/stop?t=30", "POST /containers/act-runner-runner-1/start", "POST /containers/act-runner-runner-1/stop?t=10", "POST /containers/act-runner-runner-1/start", "GET /info"}
	if got := e.requests(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("requests:\n got  %v\n want %v", got, want)
	}
	status = http.StatusNotFound
	if err := e.c.StopContainer(bg, "gone", time.Second); !errors.Is(err, ErrNotFound) {
		t.Errorf("a container that is not there: %v", err)
	}
	if err := e.c.StartContainer(bg, "bad name"); err == nil {
		t.Error("an unusable name is refused before anything is sent")
	}
}

func TestRootDirNeedsAnAnswer(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) })
	if _, err := e.c.RootDir(bg); err == nil {
		t.Error("an Engine that does not say must be an error, not an empty path")
	}
}

func tarOf(t *testing.T, hdr tar.Header, body string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if hdr.Typeflag == tar.TypeReg {
		hdr.Size = int64(len(body))
	}
	if err := w.WriteHeader(&hdr); err != nil {
		t.Fatal(err)
	}
	if hdr.Typeflag == tar.TypeReg {
		w.Write([]byte(body))
	}
	w.Close()
	return b.Bytes()
}

func TestReadFileFromAContainer(t *testing.T) {
	var answer []byte
	status := http.StatusOK
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			http.Error(w, `{"message":"no such file"}`, status)
			return
		}
		w.Write(answer)
	})
	answer = tarOf(t, tar.Header{Name: "logo.png", Typeflag: tar.TypeReg, Mode: 0o644}, "PNGBYTES")
	got, err := e.c.ReadFile(bg, "kutt", "/kutt/custom/images/logo.png", 1024)
	if err != nil || string(got) != "PNGBYTES" {
		t.Fatalf("read: %q %v", got, err)
	}
	if want := "GET /containers/kutt/archive?path=%2Fkutt%2Fcustom%2Fimages%2Flogo.png"; e.requests()[0] != want {
		t.Errorf("request %q, want %q", e.requests()[0], want)
	}
	// Exactly the limit is fine; one more is not.
	if _, err := e.c.ReadFile(bg, "kutt", "/x", 8); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	if _, err := e.c.ReadFile(bg, "kutt", "/x", 7); err == nil {
		t.Error("larger than the limit must be refused")
	}
	// What is not a regular file is not read.
	answer = tarOf(t, tar.Header{Name: "images", Typeflag: tar.TypeDir, Mode: 0o755}, "")
	if _, err := e.c.ReadFile(bg, "kutt", "/kutt/custom/images", 1024); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a directory: %v", err)
	}
	answer = tarOf(t, tar.Header{Name: "logo.png", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777}, "")
	if _, err := e.c.ReadFile(bg, "kutt", "/kutt/custom/images/logo.png", 1024); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a symlink is not followed: %v", err)
	}
	answer = nil // an empty answer is not a tar
	if _, err := e.c.ReadFile(bg, "kutt", "/x", 1024); err == nil {
		t.Error("an empty answer is an error")
	}
	status = http.StatusNotFound
	if _, err := e.c.ReadFile(bg, "kutt", "/missing", 1024); !errors.Is(err, ErrNotFound) {
		t.Errorf("not there: %v", err)
	}
	status = http.StatusInternalServerError
	if _, err := e.c.ReadFile(bg, "kutt", "/x", 1024); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a server error is not 'not found': %v", err)
	}
	if _, err := e.c.ReadFile(bg, "bad name", "/x", 1024); err == nil {
		t.Error("an unusable container name is refused before anything is sent")
	}
}

func TestFakeReadFile(t *testing.T) {
	f := &Fake{ContainerList: []Container{{ID: "abc", Name: "kutt"}}, Files: map[string][]byte{"kutt:/a.png": []byte("bytes")}}
	if b, err := f.ReadFile(bg, "kutt", "/a.png", 10); err != nil || string(b) != "bytes" {
		t.Errorf("read: %q %v", b, err)
	}
	if _, err := f.ReadFile(bg, "kutt", "/b.png", 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such file: %v", err)
	}
	if _, err := f.ReadFile(bg, "nope", "/a.png", 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such container: %v", err)
	}
	if _, err := f.ReadFile(bg, "kutt", "/a.png", 3); err == nil {
		t.Error("larger than the limit")
	}
}

func TestArchiveStreamsATarAndMountDestFindsTheVolume(t *testing.T) {
	body := tarOf(t, tar.Header{Name: "custom/", Typeflag: tar.TypeDir, Mode: 0o755}, "")
	status := http.StatusOK
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			http.Error(w, `{"message":"no such container"}`, status)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/json") {
			w.Write([]byte(`{"Mounts":[{"Type":"bind","Name":"","Destination":"/etc/x"},{"Type":"volume","Name":"kutt_custom","Destination":"/kutt/custom"},{"Type":"volume","Name":"kutt_db","Destination":"/var/lib/kutt"}]}`))
			return
		}
		w.Write(body)
	})
	rc, err := e.c.Archive(bg, "kutt", "/kutt/custom")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, body) {
		t.Errorf("the tar comes through as it is: %d bytes against %d", len(got), len(body))
	}
	if want := "GET /containers/kutt/archive?path=%2Fkutt%2Fcustom"; e.requests()[0] != want {
		t.Errorf("request %q, want %q", e.requests()[0], want)
	}
	if d, err := e.c.MountDest(bg, "kutt", "kutt_db"); err != nil || d != "/var/lib/kutt" {
		t.Errorf("mount: %q %v", d, err)
	}
	if _, err := e.c.MountDest(bg, "kutt", "no_such_volume"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a volume the container does not have: %v", err)
	}
	if _, err := e.c.MountDest(bg, "kutt", "bad name"); err == nil {
		t.Error("an unusable volume name is refused")
	}
	if _, err := e.c.Archive(bg, "bad name", "/x"); err == nil {
		t.Error("an unusable container name is refused")
	}
	status = http.StatusNotFound
	if _, err := e.c.Archive(bg, "kutt", "/missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("not there: %v", err)
	}
	if _, err := e.c.MountDest(bg, "ghost", "v"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such container: %v", err)
	}
	status = http.StatusInternalServerError
	if _, err := e.c.Archive(bg, "kutt", "/x"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a server error is not 'not found': %v", err)
	}
}

func TestFakeArchiveAndMountDest(t *testing.T) {
	f := &Fake{Archives: map[string][]byte{"kutt:/kutt/custom": []byte("tarbytes")}, Mounts: map[string]map[string]string{"kutt": {"kutt_custom": "/kutt/custom"}}}
	rc, err := f.Archive(bg, "kutt", "/kutt/custom")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "tarbytes" {
		t.Errorf("%q", b)
	}
	if _, err := f.Archive(bg, "kutt", "/other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
	if d, err := f.MountDest(bg, "kutt", "kutt_custom"); err != nil || d != "/kutt/custom" {
		t.Errorf("%q %v", d, err)
	}
	if _, err := f.MountDest(bg, "kutt", "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("%v", err)
	}
}

// TestRealEngineArchive reads a volume through a real container's archive endpoint. Opt in with HERMES_DOCKER_SMOKE=1 and say what to read:
// HERMES_SMOKE_CONTAINER, HERMES_SMOKE_VOLUME (mounted in it) and optionally HERMES_SMOKE_PATH (inside the volume).
func TestRealEngineArchive(t *testing.T) {
	if os.Getenv("HERMES_DOCKER_SMOKE") == "" || os.Getenv("HERMES_SMOKE_CONTAINER") == "" {
		t.Skip("set HERMES_DOCKER_SMOKE=1, HERMES_SMOKE_CONTAINER and HERMES_SMOKE_VOLUME to read a real container's volume")
	}
	sock := os.Getenv("DOCKER_SOCK")
	if sock == "" {
		sock = DefaultSocket
	}
	c := New(sock)
	container, volume := os.Getenv("HERMES_SMOKE_CONTAINER"), os.Getenv("HERMES_SMOKE_VOLUME")
	dest, err := c.MountDest(bg, container, volume)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s has %s at %s", container, volume, dest)
	p := dest
	if sub := os.Getenv("HERMES_SMOKE_PATH"); sub != "" {
		p = dest + "/" + sub
	}
	rc, err := c.Archive(bg, container, p)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	n := 0
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		n++
		if n <= 5 {
			t.Logf("  %c %s (%d bytes)", h.Typeflag, h.Name, h.Size)
		}
	}
	if n == 0 {
		t.Error("the archive has no entries")
	}
	t.Logf("%d entries", n)
}

func TestNetworksAreListedWithWhatIsAttached(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/networks":
			w.Write([]byte(`[{"Id":"n1","Name":"GITEA-ACTIONS-TASK-7-WORKFLOW-x-test-network","Driver":"bridge","Created":"2026-10-10T02:22:21.5Z"},
				{"Id":"n2","Name":"caddy_net","Driver":"bridge","Created":"2026-09-01T00:00:00Z"},
				{"Id":"gone","Name":"vanished","Driver":"bridge","Created":"2026-09-01T00:00:00Z"}]`))
		case "/networks/n1":
			w.Write([]byte(`{"Containers":{}}`))
		case "/networks/n2":
			w.Write([]byte(`{"Containers":{"zz":{"Name":"b"},"aa":{"Name":"a"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound) // removed between the list and the inspect
		}
	})
	got, err := e.c.Networks(bg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "GITEA-ACTIONS-TASK-7-WORKFLOW-x-test-network" || len(got[0].Attached) != 0 ||
		!got[0].Created.Equal(time.Date(2026, 10, 10, 2, 22, 21, 500000000, time.UTC)) {
		t.Fatalf("the CI network, nothing attached, created when Docker says: %+v", got)
	}
	if got[1].Name != "caddy_net" || len(got[1].Attached) != 2 || got[1].Attached[0] != "aa" {
		t.Errorf("attached containers, sorted: %+v", got[1])
	}
}

func TestAContainerNamesTheNetworksItIsOn(t *testing.T) {
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"Id":"c1","Names":["/gitea"],"State":"exited","NetworkSettings":{"Networks":{"hooks_net":{},"caddy_net":{}}}},
			{"Id":"c2","Names":["/lone"],"State":"running","NetworkSettings":{"Networks":{}}}]`))
	})
	cts, err := e.c.Containers(bg)
	if err != nil {
		t.Fatal(err)
	}
	if len(cts) != 2 || strings.Join(cts[0].Networks, ",") != "caddy_net,hooks_net" || len(cts[1].Networks) != 0 {
		t.Errorf("networks by name, sorted, in any state: %+v", cts)
	}
}

func TestANetworkIsRemovedNeverForcedAndInUseIsTyped(t *testing.T) {
	status := http.StatusNoContent
	e := newEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		if status == http.StatusForbidden {
			w.Write([]byte(`{"message":"error while removing network: network GITEA-ACTIONS-x has active endpoints"}`))
		}
	})
	if err := e.c.RemoveNetwork(bg, "abc123"); err != nil {
		t.Fatal(err)
	}
	if got := e.requests(); len(got) != 1 || got[0] != "DELETE /networks/abc123" {
		t.Errorf("one DELETE, no force: %v", got)
	}
	status = http.StatusForbidden
	if err := e.c.RemoveNetwork(bg, "abc123"); !errors.Is(err, ErrInUse) {
		t.Errorf("403 with active endpoints is ErrInUse: %v", err)
	}
	status = http.StatusConflict
	if err := e.c.RemoveNetwork(bg, "abc123"); !errors.Is(err, ErrInUse) {
		t.Errorf("409 too: %v", err)
	}
	status = http.StatusNotFound
	if err := e.c.RemoveNetwork(bg, "abc123"); !errors.Is(err, ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	if err := e.c.RemoveNetwork(bg, "../x"); err == nil {
		t.Error("an unusable id is refused before anything is sent")
	}
}

func TestFakeNetworks(t *testing.T) {
	f := &Fake{NetworkList: []Network{{ID: "a", Name: "idle"}, {ID: "b", Name: "busy", Attached: []string{"c1"}}}}
	if err := f.RemoveNetwork(bg, "b"); !errors.Is(err, ErrInUse) {
		t.Errorf("a network with an endpoint: %v", err)
	}
	if err := f.RemoveNetwork(bg, "a"); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveNetwork(bg, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("gone: %v", err)
	}
	if got, _ := f.Networks(bg); len(got) != 1 || got[0].Name != "busy" {
		t.Errorf("%+v", got)
	}
}

func TestBindSource(t *testing.T) {
	binds := map[string]string{"/kutt/custom": "/home/u/docker/kutt/data/custom", "/kutt": "/srv/kutt", "/var/lib/kutt": "/home/u/docker/kutt/data/db"}
	for path, want := range map[string]string{
		"/kutt/custom/images/favicon.ico": "/home/u/docker/kutt/data/custom/images/favicon.ico", // the longest destination wins
		"/kutt/other":                     "/srv/kutt/other",
		"/kutt/custom":                    "/home/u/docker/kutt/data/custom",
		"/kuttx/a":                        "",
		"/etc/hosts":                      "",
	} {
		got, err := bindSource(binds, "kutt", path)
		if want == "" {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: want not found, got %q %v", path, got, err)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", path, got, err, want)
		}
	}
}
