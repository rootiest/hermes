// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// SiteRE is a site a passkey may be made for: a plain lower-case host name with a dot in it, no port.
var SiteRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// coseMLDSA87 is ML-DSA-87's COSE algorithm (RFC 9964), the only one a passkey here signs with.
const coseMLDSA87 = -50

// maxCredentialID is WebAuthn's own limit.
const maxCredentialID = 1023

// The flags of WebAuthn's authenticator data.
const (
	flagUserPresent  = 0x01
	flagUserVerified = 0x04
	flagAttested     = 0x40
)

// authDataLen is the fixed part of the authenticator data: the site's hash, the flags and the counter.
const authDataLen = sha256.Size + 1 + 4

// Why an approval is refused.
var (
	ErrWrongChallenge = errors.New("the passkey signed another release (the challenge differs)")
	ErrWrongOrigin    = errors.New("the passkey was used on another site (the origin differs)")
	ErrWrongSite      = errors.New("the passkey's signature is for another site (the relying party differs)")
	ErrNotTouched     = errors.New("the key was not touched for the approval")
	ErrNotVerified    = errors.New("the key did not check its user (no PIN or biometric)")
	ErrUnknownPasskey = errors.New("the approval is not by a passkey this host pins")
)

// Approval is what a browser returns for a passkey's signature (WebAuthn's assertion).
type Approval struct {
	AuthenticatorData []byte `json:"authenticator_data"`
	ClientData        []byte `json:"client_data"` // clientDataJSON, exactly as the browser made it
	Signature         []byte `json:"signature"`
}

// VerifyApproval checks that a passkey of keys signed challenge, on its own site, with the key touched and its user verified. Every check is on what the
// passkey signed, so whoever carries the approval can change nothing in it.
func VerifyApproval(challenge []byte, a Approval, keys []Passkey) (Passkey, error) {
	cdHash := sha256.Sum256(a.ClientData)
	signed := append(bytes.Clone(a.AuthenticatorData), cdHash[:]...)
	var by Passkey
	found := false
	for _, k := range keys {
		if mldsa.Verify(k.Key, signed, a.Signature, nil) == nil {
			by, found = k, true
			break
		}
	}
	if !found {
		return Passkey{}, ErrUnknownPasskey
	}
	// The raw map keeps the names exact: decoding into a struct would take "Challenge" for "challenge".
	var cd map[string]json.RawMessage
	if err := json.Unmarshal(a.ClientData, &cd); err != nil {
		return Passkey{}, ErrMalformed
	}
	field := func(name string) string {
		var s string
		if json.Unmarshal(cd[name], &s) != nil {
			return ""
		}
		return s
	}
	if field("type") != "webauthn.get" {
		return Passkey{}, errors.New("the passkey's signature is not an approval")
	}
	if len(challenge) == 0 || field("challenge") != base64.RawURLEncoding.EncodeToString(challenge) {
		return Passkey{}, ErrWrongChallenge
	}
	if field("origin") != "https://"+by.RPID {
		return Passkey{}, ErrWrongOrigin
	}
	if v, ok := cd["crossOrigin"]; ok && string(v) != "false" {
		return Passkey{}, ErrWrongOrigin
	}
	if _, ok := cd["topOrigin"]; ok {
		return Passkey{}, ErrWrongOrigin
	}
	if len(a.AuthenticatorData) < authDataLen {
		return Passkey{}, ErrMalformed
	}
	if site := sha256.Sum256([]byte(by.RPID)); !bytes.Equal(a.AuthenticatorData[:sha256.Size], site[:]) {
		return Passkey{}, ErrWrongSite
	}
	flags := a.AuthenticatorData[sha256.Size]
	if flags&flagUserPresent == 0 {
		return Passkey{}, ErrNotTouched
	}
	if flags&flagUserVerified == 0 {
		return Passkey{}, ErrNotVerified
	}
	return by, nil
}

// PasskeyFromAttested reads a new passkey from the authenticator data the browser returns when one is made for site rpID.
func PasskeyFromAttested(rpID string, authData []byte, comment string) (Passkey, error) {
	if !SiteRE.MatchString(rpID) {
		return Passkey{}, fmt.Errorf("not a host name: %q", rpID)
	}
	if len(authData) < authDataLen+16+2 {
		return Passkey{}, ErrMalformed
	}
	if site := sha256.Sum256([]byte(rpID)); !bytes.Equal(authData[:sha256.Size], site[:]) {
		return Passkey{}, ErrWrongSite
	}
	flags := authData[sha256.Size]
	switch {
	case flags&flagUserPresent == 0:
		return Passkey{}, ErrNotTouched
	case flags&flagUserVerified == 0:
		return Passkey{}, ErrNotVerified
	case flags&flagAttested == 0:
		return Passkey{}, ErrMalformed
	}
	rest := authData[authDataLen+16:] // after the AAGUID, which says what model it is and proves nothing
	n := int(binary.BigEndian.Uint16(rest))
	rest = rest[2:]
	if n == 0 || n > maxCredentialID || len(rest) < n {
		return Passkey{}, ErrMalformed
	}
	cred := bytes.Clone(rest[:n])
	pub, err := parseCOSEKey(rest[n:])
	if err != nil {
		return Passkey{}, err
	}
	return NewPasskey(rpID, pub, cred, comment), nil
}

// parseCOSEKey reads an ML-DSA-87 key in COSE form (RFC 9964): a CBOR map of kty (1) = AKP (7), alg (3) = -50 and pub (-1). Bytes after the map are the
// authenticator's extensions and are left alone.
func parseCOSEKey(b []byte) (*mldsa.PublicKey, error) {
	major, n, b, err := cborHead(b)
	if err != nil || major != 5 || n > 16 {
		return nil, ErrMalformed
	}
	ints := map[int64]int64{}
	var pub []byte
	for range n {
		var key, val int64
		if key, b, err = cborInt(b); err != nil {
			return nil, ErrMalformed
		}
		if key == -1 {
			m, l, rest, err := cborHead(b)
			if err != nil || m != 2 || l > uint64(len(rest)) {
				return nil, errors.New("the passkey is not an ML-DSA-87 one")
			}
			pub, b = rest[:l], rest[l:]
			continue
		}
		if val, b, err = cborInt(b); err != nil {
			return nil, errors.New("the passkey is not an ML-DSA-87 one")
		}
		ints[key] = val
	}
	if ints[1] != 7 || ints[3] != coseMLDSA87 {
		return nil, errors.New("the passkey is not an ML-DSA-87 one")
	}
	return mldsa.NewPublicKey(mldsa.MLDSA87(), pub)
}

// cborHead reads a CBOR item's major type and argument (a definite length only).
func cborHead(b []byte) (major byte, arg uint64, rest []byte, err error) {
	if len(b) == 0 {
		return 0, 0, nil, ErrMalformed
	}
	major, info := b[0]>>5, b[0]&0x1f
	b = b[1:]
	if info < 24 {
		return major, uint64(info), b, nil
	}
	if info > 27 {
		return 0, 0, nil, ErrMalformed
	}
	size := 1 << (info - 24)
	if len(b) < size {
		return 0, 0, nil, ErrMalformed
	}
	for _, c := range b[:size] {
		arg = arg<<8 | uint64(c)
	}
	return major, arg, b[size:], nil
}

func cborInt(b []byte) (int64, []byte, error) {
	major, arg, rest, err := cborHead(b)
	if err != nil || arg > 1<<31 {
		return 0, nil, ErrMalformed
	}
	switch major {
	case 0:
		return int64(arg), rest, nil
	case 1:
		return -1 - int64(arg), rest, nil
	}
	return 0, nil, ErrMalformed
}
