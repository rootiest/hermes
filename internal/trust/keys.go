// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust

import (
	"bufio"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// The key types owner.keys may hold besides the SSH ones (sshsig.go). Both are ML-DSA-87 (FIPS 204, category 5), and no other algorithm is accepted, so
// neither has a weaker fallback.
const (
	// TypeRelease is the workstation's release key, a key file: it signs every release a host with one pinned takes, beside an owner's own signature.
	TypeRelease = "release-mldsa87"
	// TypePasskey is a passkey of the owner's (WebAuthn, COSE algorithm -50), which approves a release from a browser.
	TypePasskey = "passkey-mldsa87"
)

const (
	// maxOwnerKeys is how many owner keys, SSH keys and passkeys together, a host may pin: a token and a backup, for each way to approve.
	maxOwnerKeys = 4
	// maxReleaseKeys is how many release keys: one, and the next while it is rotated.
	maxReleaseKeys = 2
)

// Signer is a key that signed: for logs and answers.
type Signer interface {
	Fingerprint() string
	String() string
}

// ReleaseKey is the public half of a workstation's release key.
type ReleaseKey struct {
	Blob    []byte
	Key     *mldsa.PublicKey
	Comment string
}

// Fingerprint names the key as SSH does its own.
func (k ReleaseKey) Fingerprint() string { return fingerprint(k.Blob) }

func (k ReleaseKey) String() string { return named(k.Fingerprint(), k.Comment) }

// Line is the key as owner.keys holds it.
func (k ReleaseKey) Line() string { return keyLine(TypeRelease, k.Blob, k.Comment) }

// Passkey is the public half of a passkey and the site it was made for.
type Passkey struct {
	Blob         []byte
	RPID         string // the relying party: the approval page's host name, which the browser binds the passkey to
	Key          *mldsa.PublicKey
	CredentialID []byte // names the passkey to the browser; nothing is trusted because of it
	Comment      string
}

// Fingerprint names the passkey as SSH does its keys.
func (k Passkey) Fingerprint() string { return fingerprint(k.Blob) }

func (k Passkey) String() string {
	return named(k.Fingerprint(), strings.TrimSpace("passkey for "+k.RPID+" "+k.Comment))
}

// Line is the passkey as owner.keys holds it.
func (k Passkey) Line() string { return keyLine(TypePasskey, k.Blob, k.Comment) }

// OwnerKeys is what a host pins (~/.config/hermes/owner.keys): whose signatures it runs a manifest or a release by.
type OwnerKeys struct {
	SSH      []PublicKey
	Passkeys []Passkey
	// Release are the workstation's keys. With one pinned, nothing is accepted without its signature too: an owner's signature alone is not enough.
	Release []ReleaseKey
}

// Empty says whether nothing is pinned.
func (k OwnerKeys) Empty() bool { return len(k.SSH)+len(k.Passkeys)+len(k.Release) == 0 }

// All are the keys, for listing.
func (k OwnerKeys) All() []Signer {
	var out []Signer
	for _, s := range k.SSH {
		out = append(out, s)
	}
	for _, s := range k.Passkeys {
		out = append(out, s)
	}
	for _, s := range k.Release {
		out = append(out, s)
	}
	return out
}

func fingerprint(blob []byte) string {
	h := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(h[:])
}

func named(fp, comment string) string {
	if comment != "" {
		return fp + " (" + comment + ")"
	}
	return fp
}

func keyLine(typ string, blob []byte, comment string) string {
	return strings.TrimSpace(typ + " " + base64.StdEncoding.EncodeToString(blob) + " " + strings.Join(strings.Fields(comment), " "))
}

// newReleaseKey is the release key of a public key.
func newReleaseKey(pub *mldsa.PublicKey, comment string) ReleaseKey {
	return ReleaseKey{Blob: appendString(appendString(nil, []byte(TypeRelease)), pub.Bytes()), Key: pub, Comment: comment}
}

// NewPasskey is the passkey of a public key made for site rpID.
func NewPasskey(rpID string, pub *mldsa.PublicKey, credentialID []byte, comment string) Passkey {
	b := appendString(nil, []byte(TypePasskey))
	b = appendString(b, []byte(rpID))
	b = appendString(b, pub.Bytes())
	b = appendString(b, credentialID)
	return Passkey{Blob: b, RPID: rpID, Key: pub, CredentialID: credentialID, Comment: comment}
}

// splitKeyLine reads a line of type, base64 and comment, and checks that the blob starts with the type the line names.
func splitKeyLine(line string) (typ string, r *reader, blob []byte, comment string, err error) {
	f := strings.Fields(line)
	if len(f) < 2 {
		return "", nil, nil, "", errors.New("a key is a line of: type, base64 key, comment")
	}
	blob, err = base64.StdEncoding.DecodeString(f[1])
	if err != nil {
		return "", nil, nil, "", errors.New("the key is not base64")
	}
	r = &reader{b: blob}
	if t := string(r.string()); r.err != nil || t != f[0] {
		return "", nil, nil, "", fmt.Errorf("the line says %s but the key is not one", f[0])
	}
	return f[0], r, blob, strings.Join(f[2:], " "), nil
}

// ParseReleaseKey reads a release key's line.
func ParseReleaseKey(line string) (ReleaseKey, error) {
	typ, r, blob, comment, err := splitKeyLine(line)
	if err != nil {
		return ReleaseKey{}, err
	}
	raw := r.string()
	if err := r.done(); err != nil || typ != TypeRelease {
		return ReleaseKey{}, errors.New("not a release key")
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
	if err != nil {
		return ReleaseKey{}, fmt.Errorf("not an ML-DSA-87 key: %v", err)
	}
	return ReleaseKey{Blob: blob, Key: pub, Comment: comment}, nil
}

// ParsePasskey reads a passkey's line.
func ParsePasskey(line string) (Passkey, error) {
	typ, r, blob, comment, err := splitKeyLine(line)
	if err != nil {
		return Passkey{}, err
	}
	rpID, raw, cred := string(r.string()), r.string(), r.string()
	if err := r.done(); err != nil || typ != TypePasskey {
		return Passkey{}, errors.New("not a passkey")
	}
	if !SiteRE.MatchString(rpID) {
		return Passkey{}, fmt.Errorf("the passkey's site is not a host name: %q", rpID)
	}
	if len(cred) == 0 || len(cred) > maxCredentialID {
		return Passkey{}, errors.New("the passkey has no usable credential id")
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
	if err != nil {
		return Passkey{}, fmt.Errorf("not an ML-DSA-87 key: %v", err)
	}
	return Passkey{Blob: blob, RPID: rpID, Key: pub, CredentialID: cred, Comment: comment}, nil
}

// LoadOwnerKeys reads a host's pinned keys: one line each (blank lines and # comments skipped). There are one to four owner keys, SSH keys and passkeys
// together, and at least one is an SSH key, so that a host can always be deployed to from the workstation. A passkey needs a release key beside it: a
// release approved with one carries both signatures. The file must not be writable by group or others: it is what decides what the host runs.
func LoadOwnerKeys(path string) (OwnerKeys, error) {
	f, err := os.Open(path)
	if err != nil {
		return OwnerKeys{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return OwnerKeys{}, err
	}
	if st.Mode().Perm()&0o022 != 0 {
		return OwnerKeys{}, fmt.Errorf("%s: mode %04o lets others change the owner keys (want 0644 or stricter)", path, st.Mode().Perm())
	}
	var keys OwnerKeys
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var blob []byte
		switch strings.Fields(line)[0] {
		case TypeRelease:
			k, err := ParseReleaseKey(line)
			if err != nil {
				return OwnerKeys{}, fmt.Errorf("%s:%d: %v", path, n, err)
			}
			keys.Release, blob = append(keys.Release, k), k.Blob
		case TypePasskey:
			k, err := ParsePasskey(line)
			if err != nil {
				return OwnerKeys{}, fmt.Errorf("%s:%d: %v", path, n, err)
			}
			keys.Passkeys, blob = append(keys.Passkeys, k), k.Blob
		default:
			k, err := ParseAuthorizedKey(line)
			if err != nil {
				return OwnerKeys{}, fmt.Errorf("%s:%d: %v", path, n, err)
			}
			keys.SSH, blob = append(keys.SSH, k), k.Blob
		}
		if seen[string(blob)] {
			return OwnerKeys{}, fmt.Errorf("%s:%d: the key is listed twice", path, n)
		}
		seen[string(blob)] = true
	}
	if err := sc.Err(); err != nil {
		return OwnerKeys{}, err
	}
	if n := len(keys.SSH) + len(keys.Passkeys); n == 0 || n > maxOwnerKeys {
		return OwnerKeys{}, fmt.Errorf("%s: 1 to %d owner keys, got %d", path, maxOwnerKeys, n)
	}
	if len(keys.SSH) == 0 {
		return OwnerKeys{}, fmt.Errorf("%s: at least one owner key must be an SSH key: a passkey alone would leave no way to deploy from the workstation", path)
	}
	if len(keys.Release) > maxReleaseKeys {
		return OwnerKeys{}, fmt.Errorf("%s: at most %d release keys, got %d", path, maxReleaseKeys, len(keys.Release))
	}
	if len(keys.Passkeys) > 0 && len(keys.Release) == 0 {
		return OwnerKeys{}, fmt.Errorf("%s: a passkey needs a release key (%s) pinned beside it", path, TypeRelease)
	}
	return keys, nil
}
