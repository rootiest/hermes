// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// releaseContext is the ML-DSA context string of a release key's signature, so one made for anything else never passes for it.
const releaseContext = "hermes-release-v1"

// ErrNoReleaseSig is a release or manifest without the signature of a pinned release key.
var ErrNoReleaseSig = errors.New("it is not signed by a release key this host pins")

// ReleaseSigner is a release key's private half.
type ReleaseSigner struct {
	key *mldsa.PrivateKey
	pub ReleaseKey
}

// Public is the key's public half.
func (s *ReleaseSigner) Public() ReleaseKey { return s.pub }

// Sign signs a release statement.
func (s *ReleaseSigner) Sign(statement []byte) ([]byte, error) {
	return s.key.Sign(nil, statement, &mldsa.Options{Context: releaseContext})
}

// verifyReleaseSig finds the pinned release key that signed the statement.
func verifyReleaseSig(statement, sig []byte, keys []ReleaseKey) (ReleaseKey, error) {
	for _, k := range keys {
		if len(sig) > 0 && mldsa.Verify(k.Key, statement, sig, &mldsa.Options{Context: releaseContext}) == nil {
			return k, nil
		}
	}
	return ReleaseKey{}, ErrNoReleaseSig
}

// GenerateReleaseKey makes a release key and writes it to path, mode 0600. It never replaces a file that exists.
func GenerateReleaseKey(path, comment string) (*ReleaseSigner, error) {
	k, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%s exists: a release key is never replaced (write a new one elsewhere to rotate)", path)
		}
		return nil, err
	}
	err = pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	return &ReleaseSigner{key: k, pub: newReleaseKey(k.PublicKey(), comment)}, nil
}

// LoadReleaseKey reads a release key. The file must not be readable by group or others.
func LoadReleaseKey(path, comment string) (*ReleaseSigner, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s: mode %04o lets others read the release key (want 0600)", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("%s: not a PEM private key", path)
	}
	any, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	k, ok := any.(*mldsa.PrivateKey)
	if !ok || k.PublicKey().Parameters() != mldsa.MLDSA87() {
		return nil, fmt.Errorf("%s: not an ML-DSA-87 key", path)
	}
	return &ReleaseSigner{key: k, pub: newReleaseKey(k.PublicKey(), comment)}, nil
}
