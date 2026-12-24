// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// dockerOn serves mux as the Engine on a Unix socket and returns a client for it.
func dockerOn(t *testing.T, mux *http.ServeMux) *Docker {
	t.Helper()
	dir, err := os.MkdirTemp("", "hd") // short: a socket path has a length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return NewDocker(sock)
}

func TestRepoDigestsReadsTheImageListOnlyWhenItCanHaveChanged(t *testing.T) {
	reads, broken := 0, false
	mux := http.NewServeMux()
	mux.HandleFunc("/images/json", func(w http.ResponseWriter, r *http.Request) {
		reads++
		if broken {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`[{"Id":"a","RepoDigests":["r@sha256:1"]},{"Id":"built","RepoDigests":[]}]`))
	})
	d := dockerOn(t, mux)
	step := func(what string, wantReads int, wantErr bool, inUse ...string) {
		t.Helper()
		got, err := d.RepoDigests(context.Background(), inUse)
		if (err != nil) != wantErr {
			t.Errorf("%s: err = %v, want an error: %v", what, err, wantErr)
		}
		if reads != wantReads {
			t.Errorf("%s: the image list was read %d times, want %d", what, reads, wantReads)
		}
		if len(got) != 1 || !slices.Equal(got["a"], []string{"r@sha256:1"}) {
			t.Errorf("%s: digests = %v", what, got)
		}
	}
	step("the first call", 1, false, "a", "built", "gone")
	step("the same images, one without a digest and one that is no longer there", 1, false, "a", "built", "gone")
	step("a container went away", 1, false, "a")
	step("a new image", 2, false, "a", "new")
	d.digestsAt = time.Now().Add(-digestsMaxAge)
	step("an old list", 3, false, "a", "new")
	broken = true
	step("a failed read keeps the last answer", 4, true, "a", "newer")
	step("and is tried again", 5, true, "a", "newer")
	broken = false
	step("until it works", 6, false, "a", "newer")
	step("and is kept", 6, false, "a", "newer")
}

func TestCollectReadsTheImageListOnce(t *testing.T) {
	reads := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[{"Id":"id-web"}]`)) })
	mux.HandleFunc("/containers/id-web/json", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(container("web", "nginx:1", "", "", "no", nil))
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"Version":"29.0.0"}`)) })
	mux.HandleFunc("/images/json", func(w http.ResponseWriter, r *http.Request) {
		reads++
		w.Write([]byte(`[{"Id":"sha256:web","RepoDigests":["nginx@sha256:1"]}]`))
	})
	d := dockerOn(t, mux)
	for i := range 3 {
		snap, err := Collect(context.Background(), d, Options{Self: "gamma", Home: "/home/u", Manifest: testMan(t), Proc: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Services[0].Containers[0].ImageDigests; !slices.Equal(got, []string{"nginx@sha256:1"}) {
			t.Errorf("scan %d: digests = %v", i, got)
		}
	}
	if reads != 1 {
		t.Errorf("the image list was read %d times in three scans, want 1", reads)
	}
}

func TestEventsAsksForChangesAndNotForExecs(t *testing.T) {
	asked := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		asked <- r.URL.Query().Get("filters")
		w.Write([]byte(`{"Action":"start"}` + "\n" + `{"Action":"health_status: healthy"}` + "\n"))
	})
	d := dockerOn(t, mux)
	n := 0
	if err := d.Events(context.Background(), func() { n++ }); err == nil {
		t.Error("a stream that ends is an error, so that the watcher reconnects")
	}
	if n != 2 {
		t.Errorf("onEvent ran %d times, want 2", n)
	}
	var f map[string][]string
	if err := json.Unmarshal([]byte(<-asked), &f); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f["type"], []string{"container"}) {
		t.Errorf("type filter = %v", f["type"])
	}
	for _, want := range []string{"create", "start", "stop", "die", "destroy", "rename", "health_status"} {
		if !slices.Contains(f["event"], want) {
			t.Errorf("the event filter leaves out %s: %v", want, f["event"])
		}
	}
	for _, e := range f["event"] {
		if len(e) >= 4 && e[:4] == "exec" {
			t.Errorf("the event filter asks for %s, which every healthcheck causes", e)
		}
	}
}
