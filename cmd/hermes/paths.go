// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
)

// manifestSearch lists where the manifest is looked for when --manifest is not given: the user's config directory first (where deploy
// puts it, so installing needs no root), then /etc/hermes.
func manifestSearch() []string {
	var paths []string
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".config", "hermes", "manifest.yaml"))
	}
	return append(paths, "/etc/hermes/manifest.yaml")
}

// defaultManifestPath returns the first manifest that exists, or "" if there is none.
func defaultManifestPath() string {
	for _, p := range manifestSearch() {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}
