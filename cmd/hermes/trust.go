// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// defaultOwnerKeys is where a host pins the owner's public keys: the keys whose signature a manifest must carry (docs/security.md).
func defaultOwnerKeys() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "hermes", "owner.keys")
}

// ownerKeys are this host's pinned owner keys; none (and no error) when the file does not exist. A file that exists but cannot be used is an error, so a
// broken pin never turns into no check.
func ownerKeys() ([]trust.PublicKey, string, error) {
	path := defaultOwnerKeys()
	if path == "" {
		return nil, "", nil
	}
	keys, err := trust.LoadOwnerKeys(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, path, nil
	}
	return keys, path, err
}

// loadManifest reads a manifest as every command on a host must: when the host pins owner keys, the manifest must carry an owner's signature (path + ".sig")
// of exactly the bytes that are parsed. It also says, for the daemon's log, how the manifest was trusted.
func loadManifestNote(path string) (*manifest.Manifest, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	keys, keysPath, err := ownerKeys()
	if err != nil {
		return nil, "", fmt.Errorf("owner keys: %w", err)
	}
	note := "manifest signatures are not checked on this host (no " + keysPath + ")"
	if len(keys) > 0 {
		sig, err := os.ReadFile(path + ".sig")
		if err != nil {
			return nil, "", fmt.Errorf("%s: this host runs only a manifest its owner signed, and there is no signature: %w", path, err)
		}
		res, err := trust.VerifyManifest(raw, sig, keys, time.Now())
		if err != nil {
			return nil, "", fmt.Errorf("%s: this host runs only a manifest its owner signed: %w", path, err)
		}
		note = fmt.Sprintf("the manifest is signed by %s at %s", res.By, res.Signed.Format(time.RFC3339))
	}
	m, err := manifest.Parse(bytes.NewReader(raw))
	return m, note, err
}

func loadManifest(path string) (*manifest.Manifest, error) {
	m, _, err := loadManifestNote(path)
	return m, err
}

// runManifestSign signs a manifest with an SSH key (`ssh-keygen -Y sign`, so a FIDO2 key asks for a touch) and writes <manifest>.sig. When the key's .pub
// is beside it the new signature is checked with it before it is written.
func runManifestSign(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manifest sign", flag.ContinueOnError)
	fs.SetOutput(stderr)
	key := fs.String("key", os.Getenv("HERMES_SIGN_KEY"), "the SSH private key (or FIDO2 key handle) to sign with (default $HERMES_SIGN_KEY)")
	out := fs.String("out", "", "where to write the signature (default <manifest>.sig)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 || *key == "" {
		fmt.Fprintln(stderr, "usage: hermes manifest sign --key <ssh key> [--out file] <manifest>")
		return 2
	}
	path := fs.Arg(0)
	if *out == "" {
		*out = path + ".sig"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "hermes manifest sign: %v\n", err)
		return 1
	}
	if _, err := manifest.Parse(bytes.NewReader(raw)); err != nil {
		fmt.Fprintf(stderr, "hermes manifest sign: %s: %v\n", path, err)
		return 1
	}
	st := trust.NewStatement(raw, time.Now())
	dir, err := os.MkdirTemp("", "hermes-sign-")
	if err != nil {
		fmt.Fprintf(stderr, "hermes manifest sign: %v\n", err)
		return 1
	}
	defer os.RemoveAll(dir)
	msg := filepath.Join(dir, "statement")
	if err := os.WriteFile(msg, st.Bytes(), 0o600); err != nil {
		fmt.Fprintf(stderr, "hermes manifest sign: %v\n", err)
		return 1
	}
	cmd := exec.Command("ssh-keygen", "-Y", "sign", "-n", trust.Namespace, "-f", *key, msg)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stderr, stderr // the touch prompt and a passphrase prompt are the owner's
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(stderr, "hermes manifest sign: ssh-keygen: %v\n", err)
		return 1
	}
	armored, err := os.ReadFile(msg + ".sig")
	if err != nil {
		fmt.Fprintf(stderr, "hermes manifest sign: %v\n", err)
		return 1
	}
	sig := trust.SigFile(st, armored)
	signer := "an SSH key"
	if line, err := os.ReadFile(*key + ".pub"); err == nil {
		pub, err := trust.ParseAuthorizedKey(string(line))
		if err != nil {
			fmt.Fprintf(stderr, "hermes manifest sign: %s.pub: %v\n", *key, err)
			return 1
		}
		if _, err := trust.VerifyManifest(raw, sig, []trust.PublicKey{pub}, time.Now()); err != nil {
			fmt.Fprintf(stderr, "hermes manifest sign: the new signature does not verify with %s.pub: %v\n", *key, err)
			return 1
		}
		signer = pub.String()
	}
	tmp := *out + ".new"
	if err := os.WriteFile(tmp, sig, 0o644); err != nil {
		fmt.Fprintf(stderr, "hermes manifest sign: %v\n", err)
		return 1
	}
	if err := os.Rename(tmp, *out); err != nil {
		os.Remove(tmp)
		fmt.Fprintf(stderr, "hermes manifest sign: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "signed %s (sha256 %s…) by %s at %s: %s\n", path, st.SHA256[:12], signer, st.Signed.Format(time.RFC3339), *out)
	return 0
}

// runManifestVerify checks a manifest's signature with owner keys, and with --current that it is not older than the manifest a host runs now: what the
// installer runs before it installs a manifest.
func runManifestVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("manifest verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keysPath := fs.String("owner-keys", defaultOwnerKeys(), "the owner keys, one authorized_keys line each")
	sigPath := fs.String("sig", "", "the signature (default <manifest>.sig)")
	current := fs.String("current", "", "the signature of the manifest in use: the new one must not be signed before it")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: hermes manifest verify [--owner-keys file] [--sig file] [--current file] <manifest>")
		return 2
	}
	path := fs.Arg(0)
	if *sigPath == "" {
		*sigPath = path + ".sig"
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "hermes manifest verify: %s: %v\n", path, err)
		return 1
	}
	keys, err := trust.LoadOwnerKeys(*keysPath)
	if err != nil {
		return fail(fmt.Errorf("owner keys: %w", err))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fail(err)
	}
	sig, err := os.ReadFile(*sigPath)
	if err != nil {
		return fail(err)
	}
	res, err := trust.VerifyManifest(raw, sig, keys, time.Now())
	if err != nil {
		return fail(err)
	}
	if *current != "" {
		cur, err := os.ReadFile(*current)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return fail(err)
		default:
			// the time of the signature in use is read, not checked: it was checked when it was installed, and it only sets a floor
			at, err := trust.SignedAt(cur)
			if err != nil {
				return fail(fmt.Errorf("the signature in use (%s): %w", *current, err))
			}
			if res.Signed.Before(at) {
				return fail(fmt.Errorf("it was signed at %s, before the manifest in use (%s): an older manifest is not installed over a newer one (sign it again to roll back)",
					res.Signed.Format(time.RFC3339), at.Format(time.RFC3339)))
			}
		}
	}
	fmt.Fprintf(stdout, "ok: signed by %s at %s\n", res.By, res.Signed.Format(time.RFC3339))
	return 0
}
