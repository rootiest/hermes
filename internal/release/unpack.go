// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"fmt"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"strings"

	"git.rootiest.dev/rootiest/hermes/deploy"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// The names of a stage's files. The installer (deploy/run-install.sh, deploy/install-on-host.sh) knows the ones it reads by these names.
const (
	fileStatement  = "statement"
	fileReleaseSig = "release.sig"
	fileManifest   = "manifest.yaml"
	fileSig        = "manifest.yaml.sig"
	fileBinary     = "hermes"
	fileApproved   = "approved" // when the approval was taken
	fileStarted    = "started"  // when the install was started
)

// Unpack writes the installer that is inside this binary into a stage, and the settings it runs with for host, from the stage's statement and manifest. For
// a whole release the staged binary does this itself, so that its own scripts install it.
func Unpack(stage, host string) error {
	raw, err := os.ReadFile(filepath.Join(stage, fileStatement))
	if err != nil {
		return err
	}
	rel, err := trust.ParseRelease(raw)
	if err != nil {
		return err
	}
	m, err := manifest.Load(filepath.Join(stage, fileManifest))
	if err != nil {
		return err
	}
	if err := m.Validate(); err != nil {
		return fmt.Errorf("the manifest is not valid: %w", err)
	}
	h, ok := m.Hosts[host]
	if !ok {
		return fmt.Errorf("the manifest has no host %s", host)
	}
	addr, err := netip.ParseAddr(h.Tailnet) // the values go into a file bash reads: each is of a kind that holds nothing special to it
	if err != nil {
		return err
	}
	var env strings.Builder
	if rel.ManifestOnly() {
		env.WriteString("MANIFEST_ONLY=1\n")
	} else {
		sum, err := fileSHA256(filepath.Join(stage, fileBinary))
		if err != nil {
			return err
		}
		fmt.Fprintf(&env, "VERSION=%s\nSHA256=%s\n", rel.Version, sum)
	}
	fmt.Fprintf(&env, "TAILNET=%s\n", addr)
	if h.HeartbeatPort > 0 {
		fmt.Fprintf(&env, "HEARTBEAT_PORT=%d\n", h.HeartbeatPort)
	}
	files := []string{"run-install.sh", "install-on-host.sh", "hermes.service", "hermes-job"}
	if h.HAOS() {
		files = []string{"run-install.sh", "haos/install-haos.sh", "haos/config.yaml", "haos/Dockerfile"}
	}
	for _, n := range files {
		b, err := deploy.Files.ReadFile(n)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(stage, path.Base(n)), b, 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(stage, "install.env"), []byte(env.String()), 0o644)
}
