// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/replicate"
	_ "modernc.org/sqlite"
)

type callerAuth struct{ id Identity }

func (c callerAuth) Identify(*http.Request) (Identity, bool) { return c.id, true }

func replicaServer(t *testing.T, who Identity, snapshot bool) (*Server, *replicate.Owner) {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join(root, "live.db")
	db, err := sql.Open("sqlite", "file:"+src)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`CREATE TABLE t (x)`)
	for i := 0; i < 200; i++ {
		db.Exec(`INSERT INTO t VALUES (?)`, strings.Repeat("row", 100))
	}
	db.Close()
	o := &replicate.Owner{Services: []replicate.OwnerService{{Name: "svc", Subjects: []replicate.Subject{{Name: "live.db", Src: src}}, Every: time.Minute, To: []string{"heracles"}}},
		Out: filepath.Join(root, "out"), Wait: time.Second}
	if err := o.Start(); err != nil {
		t.Fatal(err)
	}
	if snapshot {
		o.Tick(t.Context())
	}
	s := newServer(t, callerAuth{who}, true)
	s.Replica = o
	return s, o
}

func fallback() Identity { return Identity{Name: "heracles", Kind: "host"} }

func TestAFallbackHostCanReadTheIndexAndFetchASnapshot(t *testing.T) {
	s, o := replicaServer(t, fallback(), true)
	rec := get(t, s, "/v1/replica/svc")
	if rec.Code != http.StatusOK {
		t.Fatalf("index: %d %s", rec.Code, rec.Body)
	}
	var idx replicate.Index
	if err := json.Unmarshal(rec.Body.Bytes(), &idx); err != nil || idx.Service != "svc" || len(idx.Snapshots) != 1 || idx.Gen == "" {
		t.Fatalf("index: %+v %v", idx, err)
	}
	rec = get(t, s, "/v1/replica/svc/"+idx.Gen+"/live.db")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("file: %d %s", rec.Code, rec.Header())
	}
	sum := sha256.Sum256(rec.Body.Bytes())
	if got := hex.EncodeToString(sum[:]); got != idx.Snapshots[0].SHA256 || rec.Header().Get("X-Hermes-SHA256") != got {
		t.Errorf("the body hashes to %s, the index says %s, the header %s", got, idx.Snapshots[0].SHA256, rec.Header().Get("X-Hermes-SHA256"))
	}
	if int64(rec.Body.Len()) != idx.Snapshots[0].Bytes {
		t.Errorf("%d bytes against %d", rec.Body.Len(), idx.Snapshots[0].Bytes)
	}
	// A resumed download: the second half only.
	req := httptest.NewRequest(http.MethodGet, "/v1/replica/svc/"+idx.Gen+"/live.db", nil)
	req.Header.Set("Range", "bytes=100-")
	part := httptest.NewRecorder()
	s.Handler().ServeHTTP(part, req)
	if part.Code != http.StatusPartialContent || int64(part.Body.Len()) != idx.Snapshots[0].Bytes-100 {
		t.Errorf("range: %d, %d bytes", part.Code, part.Body.Len())
	}
	_ = o
}

func TestASnapshotIsCompressedOnlyForACallerThatTakesGzip(t *testing.T) {
	s, o := replicaServer(t, fallback(), true)
	idx := o.Current("svc")
	path, want := "/v1/replica/svc/"+idx.Gen+"/live.db", idx.Snapshots[0]
	ask := func(method string, header map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for accept, compressed := range map[string]bool{
		"gzip": true, "br, GZIP;q=0.5": true, "zstd,gzip ; q=1": true,
		"": false, "identity": false, "br, zstd": false, "gzip;q=0": false, "gzip;q=0.000": false, "gzip;q=lots": false, "x-gzip-not": false,
	} {
		rec := ask(http.MethodGet, map[string]string{"Accept-Encoding": accept})
		body := rec.Body.Bytes()
		if rec.Code != http.StatusOK || rec.Header().Get("X-Hermes-SHA256") != want.SHA256 {
			t.Errorf("%q: %d %v", accept, rec.Code, rec.Header())
		}
		if got := rec.Header().Get("Content-Encoding"); (got == "gzip") != compressed || (got != "" && !compressed) {
			t.Errorf("%q: encoding %q", accept, got)
			continue
		}
		if compressed {
			if int64(len(body)) > want.Bytes/3 {
				t.Errorf("%q: %d bytes sent for %d", accept, len(body), want.Bytes)
			}
			z, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if body, err = io.ReadAll(z); err != nil {
				t.Fatal(err)
			}
		}
		if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != want.SHA256 {
			t.Errorf("%q: the file does not hash to what the index says", accept)
		}
	}
	// a part of a file is a part of the plain one, whatever the caller takes
	rec := ask(http.MethodGet, map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=100-"})
	if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Encoding") != "" || int64(rec.Body.Len()) != want.Bytes-100 {
		t.Errorf("range: %d %v, %d bytes", rec.Code, rec.Header(), rec.Body.Len())
	}
	// HEAD tells the plain file's size and compresses nothing
	rec = ask(http.MethodHead, map[string]string{"Accept-Encoding": "gzip"})
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Content-Length") != strconv.FormatInt(want.Bytes, 10) || rec.Body.Len() != 0 {
		t.Errorf("HEAD: %d %v, %d bytes", rec.Code, rec.Header(), rec.Body.Len())
	}
}

func TestEveryoneElseIsRefusedTheSameWay(t *testing.T) {
	refusal := ""
	for name, c := range map[string]struct {
		who  Identity
		path string
	}{
		"a host that is not a fallback":               {Identity{Name: "atlas", Kind: "host"}, "/v1/replica/svc"},
		"a device, even the owner's":                  {Identity{Name: "laptop", Kind: "device"}, "/v1/replica/svc"},
		"a device fetching a file":                    {Identity{Name: "laptop", Kind: "device"}, "/v1/replica/svc/g/live.db"},
		"a fallback asking for another one":           {fallback(), "/v1/replica/other"},
		"a fallback fetching another one's":           {fallback(), "/v1/replica/other/g/live.db"},
		"a host that is not one, fetching":            {Identity{Name: "atlas", Kind: "host"}, "/v1/replica/svc/g/live.db"},
		"a host named like the fallback, as a device": {Identity{Name: "heracles", Kind: "device"}, "/v1/replica/svc"},
	} {
		s, _ := replicaServer(t, c.who, true)
		rec := get(t, s, c.path)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if refusal == "" {
			refusal = rec.Body.String()
		} else if rec.Body.String() != refusal {
			t.Errorf("%s: a different refusal reveals something: %q", name, rec.Body)
		}
	}
	// A server with no replica source refuses the same.
	s := newServer(t, callerAuth{fallback()}, true)
	if rec := get(t, s, "/v1/replica/svc"); rec.Code != http.StatusForbidden {
		t.Errorf("no replica source: %d", rec.Code)
	}
	// And an unknown caller never gets past the identity check.
	deny := newServer(t, denyAll{}, true)
	deny.Replica = &replicate.Owner{}
	for _, p := range []string{"/v1/replica", "/v1/replica/svc", "/v1/replica/svc/g/live.db"} {
		if rec := get(t, deny, p); rec.Code != http.StatusForbidden {
			t.Errorf("%s unauthenticated: %d", p, rec.Code)
		}
	}
}

func TestNoSnapshotYetAndNoSuchSnapshot(t *testing.T) {
	s, _ := replicaServer(t, fallback(), false)
	if rec := get(t, s, "/v1/replica/svc"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("before the first snapshot: %d", rec.Code)
	}
	s, o := replicaServer(t, fallback(), true)
	gen := o.Current("svc").Gen
	for _, p := range []string{
		"/v1/replica/svc/" + gen + "/other.db", "/v1/replica/svc/nope/live.db", "/v1/replica/svc/" + gen + "/index.json",
		"/v1/replica/svc/" + gen + "/..%2Findex.json", "/v1/replica/svc/..%2Fsvc%2F" + gen + "/live.db",
	} {
		if rec := get(t, s, p); rec.Code != http.StatusNotFound && rec.Code != http.StatusMovedPermanently {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
	// Nothing is writable.
	req := httptest.NewRequest(http.MethodPost, "/v1/replica/svc", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", rec.Code)
	}
}

func TestTheReplicaStatusIsForAnyCallerTheAPIKnows(t *testing.T) {
	s, o := replicaServer(t, Identity{Name: "laptop", Kind: "device"}, true)
	rec := get(t, s, "/v1/replica")
	var st struct {
		Host     string
		Services []map[string]any
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &st) != nil || len(st.Services) != 1 || st.Services[0]["service"] != "svc" || st.Services[0]["gen"] == nil {
		t.Errorf("status: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), o.Out) || strings.Contains(rec.Body.String(), "live.db") {
		t.Error("the status does not reveal paths")
	}
	plain := newServer(t, allowAll{}, true)
	if rec := get(t, plain, "/v1/replica"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"services": []`) {
		t.Errorf("a host with nothing to snapshot answers an empty list: %d %s", rec.Code, rec.Body)
	}
}

func treeServer(t *testing.T, who Identity) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "repos/x"), 0o755)
	os.WriteFile(filepath.Join(root, "repos/x/HEAD"), []byte("ref: main"), 0o644)
	os.WriteFile(filepath.Join(root, "keep.txt"), []byte(strings.Repeat("k", 500)), 0o644)
	os.WriteFile(filepath.Join(root, "skip.tar.gz"), []byte("excluded"), 0o644)
	o := &replicate.Owner{Services: []replicate.OwnerService{{Name: "svc", To: []string{"heracles"},
		Trees: []replicate.TreeSubject{{Name: "data", Root: root, Excludes: []string{"*.tar.gz"}}}}}, Out: t.TempDir()}
	if err := o.Start(); err != nil {
		t.Fatal(err)
	}
	s := newServer(t, callerAuth{who}, true)
	s.Replica = o
	return s, root
}

func TestAFallbackFetchesATreeManifestAndItsFiles(t *testing.T) {
	s, _ := treeServer(t, fallback())
	rec := get(t, s, "/v1/replica/svc/tree/data")
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest: %d %s", rec.Code, rec.Body)
	}
	var m replicate.TreeManifest
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || m.Service != "svc" || m.Name != "data" || m.Manifest == nil {
		t.Fatalf("%v %+v", err, m)
	}
	var names []string
	var keep replicate.Entry
	for _, e := range m.Manifest.Entries {
		names = append(names, e.Path)
		if e.Path == "keep.txt" {
			keep = e
		}
	}
	if strings.Join(names, ",") != "keep.txt,repos,repos/x,repos/x/HEAD" || keep.Size != 500 || len(keep.SHA256) != 64 {
		t.Errorf("the excludes apply and the files are hashed: %v %+v", names, keep)
	}
	rec = get(t, s, "/v1/replica/svc/tree/data/file?path=keep.txt")
	sum := sha256.Sum256(rec.Body.Bytes())
	if rec.Code != http.StatusOK || hex.EncodeToString(sum[:]) != keep.SHA256 || rec.Header().Get("X-Hermes-SHA256") != keep.SHA256 {
		t.Errorf("file: %d, hash header %s", rec.Code, rec.Header().Get("X-Hermes-SHA256"))
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/replica/svc/tree/data/file?path=keep.txt", nil)
	req.Header.Set("Range", "bytes=100-")
	part := httptest.NewRecorder()
	s.Handler().ServeHTTP(part, req)
	if part.Code != http.StatusPartialContent || part.Body.Len() != 400 {
		t.Errorf("range: %d, %d bytes", part.Code, part.Body.Len())
	}
	// A file in a subdirectory, named by its path.
	if rec := get(t, s, "/v1/replica/svc/tree/data/file?path=repos/x/HEAD"); rec.Code != http.StatusOK || rec.Body.String() != "ref: main" {
		t.Errorf("nested: %d %q", rec.Code, rec.Body)
	}
}

func TestOnlyListedFilesAreServedAndOnlyToAFallback(t *testing.T) {
	s, _ := treeServer(t, fallback())
	get(t, s, "/v1/replica/svc/tree/data") // serve a manifest first
	for _, p := range []string{
		"/v1/replica/svc/tree/data/file?path=skip.tar.gz", "/v1/replica/svc/tree/data/file?path=../x", "/v1/replica/svc/tree/data/file?path=%2Fetc%2Fpasswd",
		"/v1/replica/svc/tree/data/file?path=repos", "/v1/replica/svc/tree/data/file", "/v1/replica/svc/tree/data/file?path=nope",
	} {
		if rec := get(t, s, p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if rec := get(t, s, "/v1/replica/svc/tree/other"); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown tree: %d", rec.Code)
	}
	refusal := ""
	for name, who := range map[string]Identity{"a device": {Name: "laptop", Kind: "device"}, "another host": {Name: "atlas", Kind: "host"}} {
		d, _ := treeServer(t, who)
		for _, p := range []string{"/v1/replica/svc/tree/data", "/v1/replica/svc/tree/data/file?path=keep.txt", "/v1/replica/nope/tree/data"} {
			rec := get(t, d, p)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s, %s: %d", name, p, rec.Code)
			}
			if refusal == "" {
				refusal = rec.Body.String()
			} else if rec.Body.String() != refusal {
				t.Errorf("%s: a different refusal: %q", name, rec.Body)
			}
		}
	}
	deny := newServer(t, denyAll{}, true)
	deny.Replica = &replicate.Owner{}
	if rec := get(t, deny, "/v1/replica/svc/tree/data"); rec.Code != http.StatusForbidden {
		t.Errorf("unauthenticated: %d", rec.Code)
	}
}

func TestTheLendingWindowIsServedAtV1LendOnly(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "standby.db")
	db, err := sql.Open("sqlite", "file:"+src)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`CREATE TABLE t (x)`)
	db.Close()
	tree := filepath.Join(root, "tree")
	os.MkdirAll(tree, 0o755)
	os.WriteFile(filepath.Join(tree, "a"), []byte("A"), 0o644)
	l := &replicate.Lender{Out: filepath.Join(root, "lend")}
	svcs := []replicate.OwnerService{{Name: "gitea", Subjects: []replicate.Subject{{Name: "d0.db", Src: src}}, Trees: []replicate.TreeSubject{{Name: "d1", Root: tree}}}}

	home := Identity{Name: "atlas", Kind: "host"}
	s := newServer(t, callerAuth{home}, true)
	s.Lend = l
	if rec := get(t, s, "/v1/lend/gitea"); rec.Code != http.StatusForbidden {
		t.Errorf("no window: %d", rec.Code)
	}
	if err := l.Lend(t.Context(), "atlas", svcs, time.Minute); err != nil {
		t.Fatal(err)
	}
	rec := get(t, s, "/v1/lend/gitea")
	var idx replicate.Index
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &idx) != nil || len(idx.Snapshots) != 1 {
		t.Fatalf("index: %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, s, "/v1/lend/gitea/"+idx.Gen+"/d0.db"); rec.Code != http.StatusOK || rec.Header().Get("X-Hermes-SHA256") != idx.Snapshots[0].SHA256 {
		t.Errorf("snapshot: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/lend/gitea/"+idx.Gen+"/d0.db", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	packed := httptest.NewRecorder()
	if s.Handler().ServeHTTP(packed, req); packed.Code != http.StatusOK || packed.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("a lent snapshot is compressed too: %d %v", packed.Code, packed.Header())
	}
	if rec := get(t, s, "/v1/lend/gitea/tree/d1"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"a"`) {
		t.Errorf("tree: %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, s, "/v1/lend/gitea/tree/d1/file?path=a"); rec.Code != http.StatusOK || rec.Body.String() != "A" {
		t.Errorf("tree file: %d", rec.Code)
	}
	// the lent copies are not this host's replicas, and the replicas are not lent
	if rec := get(t, s, "/v1/replica/gitea"); rec.Code != http.StatusForbidden {
		t.Errorf("/v1/replica does not serve the lent copies: %d", rec.Code)
	}
	for _, who := range []Identity{{Name: "hestia", Kind: "host"}, {Name: "atlas", Kind: "device"}} {
		other := newServer(t, callerAuth{who}, true)
		other.Lend = l
		if rec := get(t, other, "/v1/lend/gitea"); rec.Code != http.StatusForbidden {
			t.Errorf("%+v: %d", who, rec.Code)
		}
	}
	l.Close()
	if rec := get(t, s, "/v1/lend/gitea"); rec.Code != http.StatusForbidden {
		t.Errorf("closed: %d", rec.Code)
	}
}
