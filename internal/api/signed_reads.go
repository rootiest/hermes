// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
)

// signedRead checks the signature on a host's read of a replica or a lent copy. With RequireSignedReads a read that is not signed by the host that sent it is
// refused. Without it every read is served, one whose signature does not verify too (a key not listed yet, a clock that is off), so that no order of
// deploying the hosts stops a copy; what would be refused is logged, which is how to tell that the switch can be turned on.
func (s *Server) signedRead(w http.ResponseWriter, r *http.Request, caller string) bool {
	if s.Signed == nil {
		if !s.RequireSignedReads {
			return true
		}
		log.Printf("api: refused %s from %s: this host cannot check signatures", r.URL.Path, caller)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "not allowed"})
		return false
	}
	err := s.Signed.Verify(r, nil, caller)
	s.reads.note(caller, r.URL.Path, err, s.RequireSignedReads, time.Now())
	if err != nil && s.RequireSignedReads {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "signature: " + err.Error()})
		return false
	}
	return true
}

// readLogEvery is how often a host's reads without a good signature are logged: a tree's copy is a request per file.
const readLogEvery = time.Hour

// readSignatures logs how the hosts sign their reads: once that a host signs them, and at most every readLogEvery, with a count, that it did not or that its
// signature did not verify.
type readSignatures struct {
	mu     sync.Mutex
	signed map[string]bool
	bad    map[badReads]*badCount
}

// badReads is what is counted together. The kind and not the error's text: that can hold what the caller sent.
type badReads struct {
	host     string
	unsigned bool
}

type badCount struct {
	logged time.Time
	n      int // since then
}

func (l *readSignatures) note(host, path string, err error, refuse bool, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		if !l.signed[host] {
			if l.signed == nil {
				l.signed = map[string]bool{}
			}
			l.signed[host] = true
			log.Printf("api: replica reads from %s are signed", host)
		}
		return
	}
	k := badReads{host, errors.Is(err, hostkey.ErrNoSignature)}
	c := l.bad[k]
	if c == nil {
		if l.bad == nil {
			l.bad = map[badReads]*badCount{}
		}
		c = &badCount{}
		l.bad[k] = c
	}
	c.n++
	if !c.logged.IsZero() && now.Sub(c.logged) < readLogEvery {
		return
	}
	done := "served"
	if refuse {
		done = "refused"
	}
	log.Printf("api: %s %d replica read(s) from %s without a good signature, the last %s: %v", done, c.n, host, path, err)
	c.logged, c.n = now, 0
}
