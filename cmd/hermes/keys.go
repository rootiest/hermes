// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

const keysUsage = `usage:
  hermes keys init [--key FILE]   make this host's identity key (never replaces one) and print its public half for the manifest
  hermes keys show [--key FILE]   print the public half of this host's key and its fingerprint
The key stays on the host, mode 0600 (default ~/.config/hermes/host.key). The public half goes in the manifest, hosts.<h>.keys (docs/security.md).
`

// defaultHostKey is where a host keeps its identity key.
func defaultHostKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "hermes", "host.key")
}

func runKeys(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, keysUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub := args[0]
	fs := flag.NewFlagSet("keys "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("key", defaultHostKey(), "the host key file")
	if _, err := parseInterspersed(fs, args[1:]); err != nil {
		return 2
	}
	var k *hostkey.Key
	var err error
	switch sub {
	case "init":
		k, err = hostkey.Generate(*path)
	case "show":
		k, err = hostkey.Load(*path)
	default:
		fmt.Fprintf(stderr, "hermes keys: unknown subcommand %q\n\n%s", sub, keysUsage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "hermes keys %s: %v\n", sub, err)
		return 1
	}
	pub, _ := hostkey.ParsePublic(k.Public())
	fmt.Fprintf(stdout, "%s\nfingerprint %s (%s)\n", k.Public(), hostkey.Fingerprint(pub), *path)
	return 0
}

// useHostKey gives an engine this host's key: it signs requests to other hosts and the action tokens of buttons. Without a key it does neither.
func useHostKey(e *notify.Engine, m *manifest.Manifest, self string) {
	if k := loadHostKey(m, self, defaultHostKey()); k != nil {
		e.Key, e.Sign = k, hostSigner(k, self)
	}
}

// hostSigner is what signs a request to another host with k, as host self.
func hostSigner(k *hostkey.Key, self string) func(req *http.Request, body []byte, target string) error {
	return func(req *http.Request, body []byte, target string) error {
		return k.SignRequest(req, body, self, target, time.Now())
	}
}

// replicaSigner is what signs this host's reads of the copies other hosts hold; nil when it has no key.
func replicaSigner(m *manifest.Manifest, self string) func(req *http.Request, body []byte, target string) error {
	if k := loadHostKey(m, self, defaultHostKey()); k != nil {
		return hostSigner(k, self)
	}
	return nil
}

// loadHostKey loads this host's key; nil when there is no key yet. A key that the manifest does not list for this host is logged: the other hosts will
// refuse what it signs.
func loadHostKey(m *manifest.Manifest, self, path string) *hostkey.Key {
	k, err := hostkey.Load(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("hermes: the host key is not usable, requests to other hosts are not signed: %v", err)
		} else if len(m.Hosts[self].Keys) > 0 {
			log.Printf("hermes: the manifest lists keys for %s but there is no %s: the other hosts will refuse its requests", self, path)
		}
		return nil
	}
	listed := false
	for _, pub := range m.HostPublicKeys(self) {
		listed = listed || hostkey.FormatPublic(pub) == k.Public()
	}
	if !listed && len(m.Hosts[self].Keys) > 0 {
		log.Printf("hermes: this host's key (%s) is not one the manifest lists for %s: the other hosts will refuse its requests", k.Public(), self)
	}
	return k
}
