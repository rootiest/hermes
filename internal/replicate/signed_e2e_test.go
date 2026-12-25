// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// signing is a host's key as its Hermes uses it, and a verifier for the host target that lists it.
func signing(t testing.TB, signer, target string) (func(*http.Request, []byte, string) error, *hostkey.Verifier) {
	t.Helper()
	k, err := hostkey.Generate(filepath.Join(t.TempDir(), "host.key"))
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := hostkey.ParsePublic(k.Public())
	return func(req *http.Request, body []byte, to string) error {
			return k.SignRequest(req, body, signer, to, time.Now())
		},
		&hostkey.Verifier{Self: target, Keys: func(h string) []ed25519.PublicKey {
			if h != signer {
				return nil
			}
			return []ed25519.PublicKey{pub}
		}}
}

// versions are the pairs a deploy goes through, host by host, and the switch after it.
var versions = map[string]struct {
	signs, checks, requires bool
	refused                 bool
}{
	"neither signs nor checks":                        {},
	"a host that does not sign yet, one that checks":  {checks: true},
	"a host that signs, one that does not check yet":  {signs: true},
	"both, the switch off":                            {signs: true, checks: true},
	"both, the switch on":                             {signs: true, checks: true, requires: true},
	"a host that does not sign, one that requires it": {checks: true, requires: true, refused: true},
}

func TestATreeIsCopiedWhicheverHostIsDeployedFirst(t *testing.T) {
	for name, v := range versions {
		t.Run(name, func(t *testing.T) {
			w := newTreeWorld(t, manifest.ModeOn)
			sign, check := signing(t, "heracles", "atlas")
			s := &api.Server{Auth: who{api.Identity{Name: "heracles", Kind: "host"}}, Replica: w.owner, RequireSignedReads: v.requires}
			if v.checks {
				s.Signed = check
			}
			srv := httptest.NewServer(s.Handler())
			defer srv.Close()
			w.fb.Services[0].Owner, w.fb.Services[0].OwnerURL = "atlas", srv.URL
			if v.signs {
				w.fb.Sign = sign
			}
			// names whose escaping the signature has to survive
			files := []string{"plain", "with space", "a+b&c=d;e", "100%", "%2F", "ünï/cödé", "q?x#y", `quo"te`}
			for _, rel := range files {
				w.put(w.src, rel, "content of "+rel, time.Hour)
			}
			w.cycle("S1")
			if v.refused {
				if _, err := os.Stat(w.replica()); !os.IsNotExist(err) {
					t.Errorf("something was copied: %v", err)
				}
				if _, err := w.fb.SyncTree(bg, "svc", "data", replicate.TreeOptions{}); err == nil || !strings.Contains(err.Error(), "401") {
					t.Errorf("the refusal is said: %v", err)
				}
				return
			}
			for _, rel := range files {
				if got := read(t, filepath.Join(w.replica(), filepath.FromSlash(rel))); got != "content of "+rel {
					t.Errorf("%q: %q", rel, got)
				}
			}
		})
	}
}

func TestLentCopiesAreStagedWhicheverHostIsDeployedFirst(t *testing.T) {
	for name, v := range versions {
		t.Run(name, func(t *testing.T) {
			w := newStageWorld(t)
			put(t, w.backup, "a b/new.txt", "the backup's", 0o644)
			w.lend()
			sign, check := signing(t, "atlas", "heracles")
			s := &api.Server{Auth: who{api.Identity{Name: "atlas", Kind: "host"}}, Lend: w.lender, RequireSignedReads: v.requires}
			if v.checks {
				s.Signed = check
			}
			srv := httptest.NewServer(s.Handler())
			defer srv.Close()
			st := w.stager()
			st.From, st.Host = srv.URL, "heracles"
			if v.signs {
				st.Sign = sign
			}
			got, err := st.Stage(bg, w.gitea(false))
			switch {
			case v.refused:
				if err == nil || !strings.Contains(err.Error(), "401") {
					t.Errorf("%v", err)
				}
			case err != nil || got.Fetched != 1:
				t.Errorf("%+v %v", got, err)
			}
		})
	}
}

// BenchmarkTreeCopy is the first copy of a tree of small files, a request per file, unsigned and signed. Run it with -benchtime=1x: one copy is 50,000 files.
// Over the loopback a request costs the least it can, so what signing adds shows the most; "5ms" adds a round trip between two hosts to each request.
func BenchmarkTreeCopy(b *testing.B) {
	const files = 50_000
	src := b.TempDir()
	for i := 0; i < files; i++ {
		dir := filepath.Join(src, fmt.Sprintf("%03d", i/250))
		if i%250 == 0 {
			if err := os.Mkdir(dir, 0o755); err != nil {
				b.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), []byte(fmt.Sprint("file ", i)), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	for _, c := range []struct {
		name   string
		signed bool
		rtt    time.Duration
	}{{"loopback/unsigned", false, 0}, {"loopback/signed", true, 0}, {"5ms/unsigned", false, 5 * time.Millisecond}, {"5ms/signed", true, 5 * time.Millisecond}} {
		b.Run(c.name, func(b *testing.B) {
			l := &replicate.Lender{Out: b.TempDir()}
			defer l.Close()
			svcs := []replicate.OwnerService{{Name: "gitea", Trees: []replicate.TreeSubject{{Name: "d0", Root: src}}}}
			if err := l.Lend(context.Background(), "atlas", svcs, time.Hour); err != nil {
				b.Fatal(err)
			}
			sign, check := signing(b, "atlas", "heracles")
			s := &api.Server{Auth: who{api.Identity{Name: "atlas", Kind: "host"}}, Lend: l, Signed: check, RequireSignedReads: c.signed}
			h := s.Handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(c.rtt)
				h.ServeHTTP(w, r)
			}))
			defer srv.Close()
			st := &replicate.Stager{From: srv.URL, Host: "heracles"}
			if c.signed {
				st.Sign = sign
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				st.Dir = b.TempDir()
				got, err := st.Stage(context.Background(), replicate.StagedService{Name: "gitea", Trees: []replicate.StagedTree{{Name: "d0", Home: filepath.Join(st.Dir, "none")}}})
				if err != nil || got.Fetched != files {
					b.Fatalf("%+v %v", got, err)
				}
				b.StopTimer()
				os.RemoveAll(st.Dir)
				b.StartTimer()
			}
			b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/files, "µs/file")
		})
	}
}
