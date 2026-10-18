// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package trust checks that the manifest a host runs is one its owner signed (docs/security.md). The owner signs with an SSH key, typically a FIDO2 token
// (`ssh-keygen -Y sign`), so the private key never leaves the token and each signature takes a touch. Each host pins the owner's public keys in a file of
// its own, never in the manifest, which cannot vouch for itself.
package trust

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// The SSH key types an owner key may be. Both are ed25519; the second lives on a FIDO2 token.
const (
	TypeEd25519   = "ssh-ed25519"
	TypeSKEd25519 = "sk-ssh-ed25519@openssh.com"
)

// skUserPresent is the FIDO2 flag that the token was touched for the signature.
const skUserPresent = 0x01

// PublicKey is an owner key as an authorized_keys line writes it.
type PublicKey struct {
	Type        string
	Blob        []byte // the SSH wire form, which is what a signature names
	Key         ed25519.PublicKey
	Application string // a FIDO2 key's application ("ssh:" by default); "" for a plain one
	Comment     string
}

// Fingerprint is the key as ssh-keygen -l prints it: "SHA256:<unpadded base64>".
func (k PublicKey) Fingerprint() string {
	h := sha256.Sum256(k.Blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(h[:])
}

// String is the key and its comment, for logs.
func (k PublicKey) String() string {
	if k.Comment != "" {
		return k.Fingerprint() + " (" + k.Comment + ")"
	}
	return k.Fingerprint()
}

// reader takes SSH wire fields off a byte slice.
type reader struct {
	b   []byte
	err error
}

func (r *reader) string() []byte {
	if r.err != nil {
		return nil
	}
	if len(r.b) < 4 {
		r.err = errors.New("truncated")
		return nil
	}
	n := binary.BigEndian.Uint32(r.b)
	if uint64(n) > uint64(len(r.b)-4) {
		r.err = errors.New("truncated")
		return nil
	}
	s := r.b[4 : 4+n]
	r.b = r.b[4+n:]
	return s
}

func (r *reader) uint32() uint32 {
	if r.err != nil {
		return 0
	}
	if len(r.b) < 4 {
		r.err = errors.New("truncated")
		return 0
	}
	v := binary.BigEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *reader) byte() byte {
	if r.err != nil {
		return 0
	}
	if len(r.b) < 1 {
		r.err = errors.New("truncated")
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

// done is the reader's error, or one when bytes are left over: every field is accounted for.
func (r *reader) done() error {
	if r.err == nil && len(r.b) != 0 {
		return errors.New("trailing bytes")
	}
	return r.err
}

func appendString(b, s []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

// parseKeyBlob reads an SSH public key in its wire form; only the two ed25519 types are accepted.
func parseKeyBlob(blob []byte) (PublicKey, error) {
	r := &reader{b: blob}
	k := PublicKey{Type: string(r.string()), Blob: blob}
	switch k.Type {
	case TypeEd25519:
		k.Key = ed25519.PublicKey(r.string())
	case TypeSKEd25519:
		k.Key = ed25519.PublicKey(r.string())
		k.Application = string(r.string())
	default:
		if r.err == nil {
			return PublicKey{}, fmt.Errorf("an owner key is %s or %s, not %q", TypeEd25519, TypeSKEd25519, k.Type)
		}
	}
	if err := r.done(); err != nil {
		return PublicKey{}, fmt.Errorf("not an SSH public key: %v", err)
	}
	if len(k.Key) != ed25519.PublicKeySize {
		return PublicKey{}, errors.New("not an ed25519 key")
	}
	return k, nil
}

// ParseAuthorizedKey reads one line as an authorized_keys file writes it: type, base64 and an optional comment (no options).
func ParseAuthorizedKey(line string) (PublicKey, error) {
	f := strings.Fields(line)
	if len(f) < 2 {
		return PublicKey{}, errors.New("an owner key is a line of: type, base64 key, comment")
	}
	blob, err := base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return PublicKey{}, errors.New("the key is not base64")
	}
	k, err := parseKeyBlob(blob)
	if err != nil {
		return PublicKey{}, err
	}
	if k.Type != f[0] {
		return PublicKey{}, fmt.Errorf("the line says %s but the key is %s", f[0], k.Type)
	}
	k.Comment = strings.Join(f[2:], " ")
	return k, nil
}

const (
	armorBegin = "-----BEGIN SSH SIGNATURE-----"
	armorEnd   = "-----END SSH SIGNATURE-----"
	sigMagic   = "SSHSIG"
)

// Why a signature is refused.
var (
	ErrMalformed   = errors.New("the signature is malformed")
	ErrUnknownKey  = errors.New("the signature is by a key that is not an owner key")
	ErrBadSig      = errors.New("the signature does not verify")
	ErrNoPresence  = errors.New("the security key was not touched for the signature")
	ErrWrongDomain = errors.New("the signature was made for another purpose (namespace)")
)

// Verify checks an armored SSH signature (PROTOCOL.sshsig, what `ssh-keygen -Y sign -n namespace` writes) of message: made for namespace, by one of keys,
// and, for a FIDO2 key, with the token touched. It returns the key that signed.
func Verify(armored, message []byte, namespace string, keys []PublicKey) (PublicKey, error) {
	text := strings.TrimSpace(string(armored))
	body, ok := strings.CutPrefix(text, armorBegin)
	if !ok {
		return PublicKey{}, ErrMalformed
	}
	body, ok = strings.CutSuffix(body, armorEnd)
	if !ok {
		return PublicKey{}, ErrMalformed
	}
	blob, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(body), ""))
	if err != nil || !bytes.HasPrefix(blob, []byte(sigMagic)) {
		return PublicKey{}, ErrMalformed
	}
	r := &reader{b: blob[len(sigMagic):]}
	version := r.uint32()
	keyBlob := r.string()
	ns := r.string()
	reserved := r.string()
	hashAlg := string(r.string())
	sig := r.string()
	if r.done() != nil || version != 1 {
		return PublicKey{}, ErrMalformed
	}
	if string(ns) != namespace {
		return PublicKey{}, ErrWrongDomain
	}
	var signer PublicKey
	found := false
	for _, k := range keys {
		if bytes.Equal(k.Blob, keyBlob) {
			signer, found = k, true
			break
		}
	}
	if !found {
		return PublicKey{}, ErrUnknownKey
	}
	var h []byte
	switch hashAlg {
	case "sha512":
		s := sha512.Sum512(message)
		h = s[:]
	case "sha256":
		s := sha256.Sum256(message)
		h = s[:]
	default:
		return PublicKey{}, ErrMalformed
	}
	signed := []byte(sigMagic)
	signed = appendString(signed, ns)
	signed = appendString(signed, reserved)
	signed = appendString(signed, []byte(hashAlg))
	signed = appendString(signed, h)

	sr := &reader{b: sig}
	sigType := string(sr.string())
	raw := sr.string()
	switch signer.Type {
	case TypeEd25519:
		if sr.done() != nil || sigType != TypeEd25519 {
			return PublicKey{}, ErrMalformed
		}
		if !ed25519.Verify(signer.Key, signed, raw) {
			return PublicKey{}, ErrBadSig
		}
	case TypeSKEd25519:
		// a FIDO2 token signs sha256(application) || flags || counter || sha256(data)
		flags := sr.byte()
		counter := sr.uint32()
		if sr.done() != nil || sigType != TypeSKEd25519 {
			return PublicKey{}, ErrMalformed
		}
		app := sha256.Sum256([]byte(signer.Application))
		data := sha256.Sum256(signed)
		msg := append(app[:], flags)
		msg = binary.BigEndian.AppendUint32(msg, counter)
		msg = append(msg, data[:]...)
		if !ed25519.Verify(signer.Key, msg, raw) {
			return PublicKey{}, ErrBadSig
		}
		if flags&skUserPresent == 0 {
			return PublicKey{}, ErrNoPresence
		}
	}
	return signer, nil
}
