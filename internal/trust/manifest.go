// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Namespace is what an owner's signature is made for (`ssh-keygen -Y sign -n hermes-manifest`), so a signature made for anything else (a git commit, a
// file) can never pass for a manifest's.
const Namespace = "hermes-manifest"

// statementHeader is the first line of what is signed.
const statementHeader = "hermes-manifest-v1"

// MaxFuture is how far in the future a signature's time may be: the workstation and the hosts keep time with NTP. A manifest signed far ahead would refuse
// every later one until that time.
const MaxFuture = time.Hour

// Statement is what the owner signs: the manifest's SHA-256 and when.
type Statement struct {
	SHA256 string
	Signed time.Time
}

// Bytes is the statement as it is signed: three lines.
func (s Statement) Bytes() []byte {
	return []byte(statementHeader + "\nsha256 " + s.SHA256 + "\nsigned " + s.Signed.UTC().Format(time.RFC3339) + "\n")
}

// NewStatement is the statement for a manifest's bytes, at now.
func NewStatement(manifest []byte, now time.Time) Statement {
	h := sha256.Sum256(manifest)
	return Statement{SHA256: hex.EncodeToString(h[:]), Signed: now.UTC().Truncate(time.Second)}
}

// SigFile is a manifest's signature file: the statement, then the SSH signature of it.
func SigFile(s Statement, armored []byte) []byte {
	return append(s.Bytes(), bytes.TrimSpace(armored)...)
}

// parseSigFile splits a signature file into the statement (as signed, and read) and the armored signature.
func parseSigFile(b []byte) ([]byte, Statement, []byte, error) {
	lines := strings.SplitAfterN(string(b), "\n", 4)
	if len(lines) != 4 || lines[0] != statementHeader+"\n" {
		return nil, Statement{}, nil, errors.New("not a Hermes manifest signature")
	}
	var s Statement
	hexsum, ok := strings.CutPrefix(lines[1], "sha256 ")
	hexsum = strings.TrimSuffix(hexsum, "\n")
	if raw, err := hex.DecodeString(hexsum); !ok || err != nil || len(raw) != sha256.Size || hexsum != strings.ToLower(hexsum) {
		return nil, Statement{}, nil, errors.New("the signature's sha256 line is malformed")
	}
	s.SHA256 = hexsum
	when, ok := strings.CutPrefix(lines[2], "signed ")
	t, err := time.Parse(time.RFC3339, strings.TrimSuffix(when, "\n"))
	if !ok || err != nil {
		return nil, Statement{}, nil, errors.New("the signature's signed line is malformed")
	}
	s.Signed = t.UTC()
	if !bytes.Equal(s.Bytes(), []byte(lines[0]+lines[1]+lines[2])) {
		return nil, Statement{}, nil, errors.New("the signature's statement is not in its one form")
	}
	return []byte(lines[0] + lines[1] + lines[2]), s, []byte(lines[3]), nil
}

// Result is what a verified manifest signature says.
type Result struct {
	Statement
	By Signer
	// Release is the release the manifest was signed in, nil when the signature is the manifest's own (hermes-manifest-v1).
	Release *Release
}

// VerifyManifest checks that sig is an owner's signature of manifest, not made in the future. It takes both forms: the manifest's own statement, signed
// with an SSH key for Namespace (a FIDO2 key touched), and a signed release that names the manifest (release.go). A host that pins a release key takes
// only the second, with that key's signature on it.
func VerifyManifest(manifest, sig []byte, keys OwnerKeys, now time.Time) (Result, error) {
	st := NewStatement(manifest, now)
	if isRelease(sig) {
		s, err := ParseSignedRelease(sig)
		if err != nil {
			return Result{}, err
		}
		if s.Release.Manifest != SHA512(manifest) {
			return Result{}, errors.New("the signature is for another manifest (its sha512 differs)")
		}
		by, err := s.Verify(keys, now)
		if err != nil {
			return Result{}, err
		}
		return Result{Statement: Statement{SHA256: st.SHA256, Signed: s.Release.Made}, By: by, Release: &s.Release}, nil
	}
	signed, s, armored, err := parseSigFile(sig)
	if err != nil {
		return Result{}, err
	}
	if s.SHA256 != st.SHA256 {
		return Result{}, errors.New("the signature is for another manifest (its sha256 differs)")
	}
	if s.Signed.After(now.Add(MaxFuture)) {
		return Result{}, fmt.Errorf("the signature is dated %s, in the future", s.Signed.Format(time.RFC3339))
	}
	if len(keys.Release) > 0 {
		return Result{}, ErrNoReleaseSig
	}
	by, err := Verify(armored, signed, Namespace, keys.SSH)
	if err != nil {
		return Result{}, err
	}
	return Result{Statement: s, By: by}, nil
}

// SignedAt reads when a signature file says it was signed, without checking it: for comparing with a newer one that is checked.
func SignedAt(sig []byte) (time.Time, error) {
	if isRelease(sig) {
		s, err := ParseSignedRelease(sig)
		return s.Release.Made, err
	}
	_, s, _, err := parseSigFile(sig)
	return s.Signed, err
}
