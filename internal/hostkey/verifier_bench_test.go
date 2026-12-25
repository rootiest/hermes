// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hostkey

import (
	"crypto/ed25519"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkVerifyManyRemembered is one verification while the nonces of a big tree's copy are still remembered (docs/rollout/replication.md: a request per
// file): it must cost what a verification costs, whatever was received in the last minutes.
func BenchmarkVerifyManyRemembered(b *testing.B) {
	for _, remembered := range []int{0, 50_000} {
		b.Run(map[int]string{0: "none", 50_000: "50000"}[remembered], func(b *testing.B) {
			k, err := Generate(filepath.Join(b.TempDir(), "host.key"))
			if err != nil {
				b.Fatal(err)
			}
			pub, _ := ParsePublic(k.Public())
			v := &Verifier{Self: "atlas", Keys: func(string) []ed25519.PublicKey { return []ed25519.PublicKey{pub} }}
			sign := func() *http.Request {
				q := req("GET", "/v1/replica/svc/tree/data/file?path=a", nil)
				if err := k.SignRequest(q, nil, "heracles", "atlas", time.Now()); err != nil {
					b.Fatal(err)
				}
				return q
			}
			v.nonces = map[string]time.Time{}
			for i := 0; i < remembered; i++ {
				v.nonces[sign().Header.Get(Header)] = time.Now().Add(MaxSkew)
			}
			reqs := make([]*http.Request, b.N)
			for i := range reqs {
				reqs[i] = sign()
			}
			b.ResetTimer()
			for _, q := range reqs {
				if err := v.Verify(q, nil, "heracles"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkSign is what a request costs the host that asks.
func BenchmarkSign(b *testing.B) {
	k, err := Generate(filepath.Join(b.TempDir(), "host.key"))
	if err != nil {
		b.Fatal(err)
	}
	q := req("GET", "/v1/replica/svc/tree/data/file?path=a", nil)
	for i := 0; i < b.N; i++ {
		if err := k.SignRequest(q, nil, "heracles", "atlas", time.Now()); err != nil {
			b.Fatal(err)
		}
	}
}
