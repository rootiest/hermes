// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package hostkey

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Header carries a request's signature: "host=<signer>; created=<unix seconds>; nonce=<32 hex>; sig=<base64>".
const Header = "Hermes-Signature"

// MaxSkew is how far a signature's time may be from the receiver's clock, either way. The hosts keep time with NTP; a request older than this is refused,
// and the nonces of the window are remembered, so a captured request cannot be sent again.
const MaxSkew = 5 * time.Minute

// signedString is what a signature covers: the method, the host the request is for (so a request signed for one host is refused by another), the path
// with its query, when, a nonce, the SHA-256 of the body and who signs. One field per line; none can hold a newline.
func signedString(method, target, pathQuery string, created int64, nonce, bodyHash, signer string) []byte {
	return []byte(strings.Join([]string{"hermes-request-v1", method, target, pathQuery, strconv.FormatInt(created, 10), nonce, bodyHash, signer}, "\n"))
}

func bodyHash(body []byte) string {
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// SignRequest signs req, whose body is body, as host signer for host target, at now.
func (k *Key) SignRequest(req *http.Request, body []byte, signer, target string, now time.Time) error {
	if signer == "" || target == "" || strings.ContainsAny(signer+target, "\n;= ") {
		return errors.New("a signed request needs plain signer and target host names")
	}
	var n [16]byte
	if _, err := rand.Read(n[:]); err != nil {
		return err
	}
	nonce := hex.EncodeToString(n[:])
	created := now.Unix()
	sig := k.Sign(signedString(req.Method, target, req.URL.RequestURI(), created, nonce, bodyHash(body), signer))
	req.Header.Set(Header, fmt.Sprintf("host=%s; created=%d; nonce=%s; sig=%s", signer, created, nonce, base64.StdEncoding.EncodeToString(sig)))
	return nil
}

// Why a signed request is refused.
var (
	ErrNoSignature  = errors.New("the request is not signed")
	ErrBadSignature = errors.New("the signature does not verify")
	ErrWrongSigner  = errors.New("the request is signed by another host than the one that sent it")
	ErrStale        = errors.New("the signature is too old or from the future")
	ErrReplay       = errors.New("the request was already received")
	ErrMalformed    = errors.New("the signature header is malformed")
)

type sigHeader struct {
	host    string
	created int64
	nonce   string
	sig     []byte
}

func parseHeader(v string) (sigHeader, error) {
	var h sigHeader
	seen := map[string]bool{}
	for _, part := range strings.Split(v, ";") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || seen[k] {
			return h, ErrMalformed
		}
		seen[k] = true
		switch k {
		case "host":
			h.host = val
		case "created":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return h, ErrMalformed
			}
			h.created = n
		case "nonce":
			if len(val) != 32 {
				return h, ErrMalformed
			}
			if _, err := hex.DecodeString(val); err != nil {
				return h, ErrMalformed
			}
			h.nonce = val
		case "sig":
			b, err := base64.StdEncoding.DecodeString(val)
			if err != nil || len(b) != ed25519.SignatureSize {
				return h, ErrMalformed
			}
			h.sig = b
		default:
			return h, ErrMalformed
		}
	}
	if h.host == "" || h.created == 0 || h.nonce == "" || h.sig == nil {
		return h, ErrMalformed
	}
	return h, nil
}

// Verifier checks signed requests to this host.
type Verifier struct {
	Self string                                // this host: a request must be signed for it
	Keys func(host string) []ed25519.PublicKey // the manifest's keys of a host
	Now  func() time.Time

	mu     sync.Mutex
	nonces map[string]time.Time // seen nonce -> when it can be forgotten
	pruned time.Time            // when nonces was last gone through for those
}

// pruneEvery is how often the remembered nonces are gone through for those that can be forgotten. Not on every request: a tree's copy is a signed request per
// file, and going through all of them each time would make every file cost more than the one before.
const pruneEvery = 30 * time.Second

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Verify checks that req (with body) was signed for this host by caller, the host the Tailscale identity says sent it, with one of caller's keys, recently,
// and not seen before. The nonce is remembered only when everything else holds, so a refused request cannot use one up.
func (v *Verifier) Verify(req *http.Request, body []byte, caller string) error {
	raw := req.Header.Get(Header)
	if raw == "" {
		return ErrNoSignature
	}
	h, err := parseHeader(raw)
	if err != nil {
		return err
	}
	if h.host != caller {
		return fmt.Errorf("%w (signed as %q, sent by %q)", ErrWrongSigner, h.host, caller)
	}
	now := v.now()
	if d := now.Sub(time.Unix(h.created, 0)); d > MaxSkew || d < -MaxSkew {
		return ErrStale
	}
	msg := signedString(req.Method, v.Self, req.URL.RequestURI(), h.created, h.nonce, bodyHash(body), h.host)
	ok := false
	for _, pub := range v.Keys(caller) {
		if ed25519.Verify(pub, msg, h.sig) {
			ok = true
			break
		}
	}
	if !ok {
		return ErrBadSignature
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.nonces == nil {
		v.nonces = map[string]time.Time{}
	}
	if d := now.Sub(v.pruned); d >= pruneEvery || d < 0 { // before it: the clock was set back
		v.pruned = now
		for n, until := range v.nonces {
			if now.After(until) {
				delete(v.nonces, n)
			}
		}
	}
	key := caller + "/" + h.nonce
	if _, dup := v.nonces[key]; dup {
		return ErrReplay
	}
	// remembered until the request could no longer pass the time check anyway
	v.nonces[key] = time.Unix(h.created, 0).Add(MaxSkew + time.Second)
	return nil
}
