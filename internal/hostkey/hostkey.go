// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package hostkey is each host's own identity (docs/security.md): an ed25519 key that never leaves the host, whose public half is in the manifest. A host
// signs what it asks another host to do; the other host checks the signature against the manifest's keys for the host the Tailscale identity says the
// caller is. A leaked or retired host is revoked by removing its key from the manifest; nothing is shared between hosts.
package hostkey

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Prefix is the algorithm part of a public key as the manifest writes it: "ed25519:<base64 of the 32 bytes>".
const Prefix = "ed25519:"

// Key is a host's private key.
type Key struct {
	priv ed25519.PrivateKey
}

// Public is the key's public half, as the manifest writes it.
func (k *Key) Public() string { return FormatPublic(k.priv.Public().(ed25519.PublicKey)) }

// Sign signs a message.
func (k *Key) Sign(msg []byte) []byte { return ed25519.Sign(k.priv, msg) }

// FormatPublic writes a public key as the manifest does.
func FormatPublic(pub ed25519.PublicKey) string {
	return Prefix + base64.StdEncoding.EncodeToString(pub)
}

// ParsePublic reads a public key as the manifest writes it.
func ParsePublic(s string) (ed25519.PublicKey, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), Prefix)
	if !ok {
		return nil, fmt.Errorf("a host key starts with %q", Prefix)
	}
	b, err := base64.StdEncoding.DecodeString(rest)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("a host key is %s and the base64 of %d bytes", Prefix, ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(b), nil
}

// Fingerprint is a short, stable name for a public key, for logs and listings: the first 16 hex characters of its SHA-256.
func Fingerprint(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:8])
}

// Generate makes a new key and writes it to path, mode 0600, by a rename. It never replaces a file that exists.
func Generate(path string) (*Key, error) {
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("%s exists: a host key is never replaced (write a new one elsewhere to rotate)", path)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := pem.Encode(tmp, &pem.Block{Type: "PRIVATE KEY", Bytes: der}); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	// a hard link instead of a rename: it fails if the path appeared meanwhile, so a key is never replaced by a race either
	if err := os.Link(tmp.Name(), path); err != nil {
		return nil, err
	}
	return &Key{priv: priv}, nil
}

// Load reads a key. The file must not be readable by group or others.
func Load(path string) (*Key, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s: mode %04o lets others read the host key (want 0600)", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("%s: not a PEM private key", path)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New(path + ": not an ed25519 key")
	}
	return &Key{priv: priv}, nil
}
