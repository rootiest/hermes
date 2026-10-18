// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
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

// maxOwnerKeys is how many owner keys a host may pin: a token, and a backup.
const maxOwnerKeys = 4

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
	By PublicKey
}

// VerifyManifest checks that sig is an owner's signature of manifest: the statement is well formed and names the manifest's SHA-256, it is not signed in
// the future, and its SSH signature verifies with one of keys for Namespace (a FIDO2 key touched).
func VerifyManifest(manifest, sig []byte, keys []PublicKey, now time.Time) (Result, error) {
	signed, s, armored, err := parseSigFile(sig)
	if err != nil {
		return Result{}, err
	}
	if want := NewStatement(manifest, now).SHA256; s.SHA256 != want {
		return Result{}, errors.New("the signature is for another manifest (its sha256 differs)")
	}
	if s.Signed.After(now.Add(MaxFuture)) {
		return Result{}, fmt.Errorf("the signature is dated %s, in the future", s.Signed.Format(time.RFC3339))
	}
	by, err := Verify(armored, signed, Namespace, keys)
	if err != nil {
		return Result{}, err
	}
	return Result{Statement: s, By: by}, nil
}

// SignedAt reads when a signature file says it was signed, without checking it: for comparing with a newer one that is checked.
func SignedAt(sig []byte) (time.Time, error) {
	_, s, _, err := parseSigFile(sig)
	return s.Signed, err
}

// LoadOwnerKeys reads a host's pinned owner keys: one authorized_keys line each (blank lines and # comments skipped), at least one and at most four. The
// file must not be writable by group or others: it is what decides which manifests the host runs.
func LoadOwnerKeys(path string) ([]PublicKey, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%s: mode %04o lets others change the owner keys (want 0644 or stricter)", path, st.Mode().Perm())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var keys []PublicKey
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, err := ParseAuthorizedKey(line)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %v", path, n, err)
		}
		if seen[string(k.Blob)] {
			return nil, fmt.Errorf("%s:%d: the key is listed twice", path, n)
		}
		seen[string(k.Blob)] = true
		keys = append(keys, k)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 || len(keys) > maxOwnerKeys {
		return nil, fmt.Errorf("%s: 1 to %d owner keys, got %d", path, maxOwnerKeys, len(keys))
	}
	return keys, nil
}
