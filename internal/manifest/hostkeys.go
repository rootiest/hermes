// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"crypto/ed25519"
	"fmt"

	"git.rootiest.dev/rootiest/hermes/internal/hostkey"
)

// maxHostKeys is how many keys a host may list: its key, and the next one while it is rotated.
const maxHostKeys = 2

// HostPublicKeys are the public keys of a host the manifest lists, skipping any that does not parse (Validate reports those).
func (m *Manifest) HostPublicKeys(host string) []ed25519.PublicKey {
	var out []ed25519.PublicKey
	for _, k := range m.Hosts[host].Keys {
		if pub, err := parseHostKey(k); err == nil {
			out = append(out, pub)
		}
	}
	return out
}

func parseHostKey(s string) (ed25519.PublicKey, error) { return hostkey.ParsePublic(s) }

func (m *Manifest) validateHostKeys(add func(string, string, ...any)) {
	owner := map[string]string{}
	for _, name := range sortedKeys(m.Hosts) {
		keys := m.Hosts[name].Keys
		where := "hosts." + name + ".keys"
		if len(keys) > maxHostKeys {
			add(where, "at most %d (the key, and the next one while it is rotated), got %d", maxHostKeys, len(keys))
		}
		for i, k := range keys {
			if _, err := parseHostKey(k); err != nil {
				add(fmt.Sprintf("%s[%d]", where, i), "%v", err)
				continue
			}
			if other, dup := owner[k]; dup {
				if other == name {
					add(fmt.Sprintf("%s[%d]", where, i), "is listed twice")
				} else {
					add(fmt.Sprintf("%s[%d]", where, i), "is also %s's key: every host has its own", other)
				}
				continue
			}
			owner[k] = name
		}
	}
}
