// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package trusttest is a passkey in software, for tests: it answers as a browser and a security key do together, and each part of the answer can be
// made wrong.
package trusttest

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// Passkey is a passkey and its private half.
type Passkey struct {
	Site  string
	Key   *mldsa.PrivateKey
	Cred  []byte
	Flags byte // of the authenticator data: 0x05, touched and verified

	// What the browser says, when a test wants it to be wrong.
	Origin string
	Type   string
	RPID   string
	Extra  map[string]any
}

// New makes a passkey for site.
func New(site string) *Passkey {
	k, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		panic(err)
	}
	cred := make([]byte, 32)
	rand.Read(cred)
	return &Passkey{Site: site, Key: k, Cred: cred, Flags: 0x05, Origin: "https://" + site, Type: "webauthn.get", RPID: site}
}

// Public is what a host pins.
func (p *Passkey) Public() trust.Passkey {
	return trust.NewPasskey(p.Site, p.Key.PublicKey(), p.Cred, "test")
}

func (p *Passkey) authData(flags byte) []byte {
	h := sha256.Sum256([]byte(p.RPID))
	return binary.BigEndian.AppendUint32(append(h[:], flags), 0)
}

// Approve signs a challenge.
func (p *Passkey) Approve(challenge []byte) trust.Approval {
	cd := map[string]any{"type": p.Type, "challenge": base64.RawURLEncoding.EncodeToString(challenge), "origin": p.Origin, "crossOrigin": false}
	for k, v := range p.Extra {
		cd[k] = v
	}
	raw, _ := json.Marshal(cd)
	a := trust.Approval{AuthenticatorData: p.authData(p.Flags), ClientData: raw}
	h := sha256.Sum256(raw)
	sig, err := p.Key.Sign(nil, append(append([]byte{}, a.AuthenticatorData...), h[:]...), nil)
	if err != nil {
		panic(err)
	}
	a.Signature = sig
	return a
}

// Attested is the authenticator data the browser returns when the passkey is made, with a COSE key of the given algorithm (-50 is ML-DSA-87).
func (p *Passkey) Attested(alg int) []byte {
	b := append(p.authData(p.Flags|0x40), make([]byte, 16)...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(p.Cred)))
	b = append(b, p.Cred...)
	pub := p.Key.PublicKey().Bytes()
	b = append(b, 0xa3, 0x01, 0x07, 0x03, 0x38, byte(-1-alg)) // {1: 7, 3: alg, ...
	b = append(b, 0x20, 0x59, byte(len(pub)>>8), byte(len(pub)))
	return append(b, pub...)
}
