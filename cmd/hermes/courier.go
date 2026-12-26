// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/release"
)

// haosHome is the Hermes add-on's home as the SSH add-on of a Home Assistant OS host sees it (deploy/haos/install-haos.sh).
const haosHome = "/addon_configs/local_hermes"

// courierSSH is how a courier reaches the Home Assistant OS hosts: with a key of its own, beside the owner keys.
func courierSSH(m *manifest.Manifest) release.SSH {
	dir := filepath.Dir(defaultOwnerKeys())
	return release.SSH{Key: filepath.Join(dir, "courier.key"), KnownHosts: filepath.Join(dir, "courier.known_hosts"),
		Address: func(host string) string { return m.Hosts[host].Tailnet }}
}

// receiveRelease answers a courier on a Home Assistant OS host.
func receiveRelease(ctx context.Context, self, command string, in io.Reader) release.Reply {
	no := func(err error) release.Reply {
		return release.Reply{Status: release.Status{State: release.StateNone}, Code: 500, Error: err.Error()}
	}
	path := defaultManifestPath()
	m, err := loadManifest(path)
	if err != nil {
		return no(err)
	}
	if h, ok := m.Hosts[self]; !ok || !h.HAOS() || m.Release == nil {
		return no(fmt.Errorf("the manifest here has no %s host %s that takes releases", manifest.PlatformHAOS, self))
	}
	h := &release.Host{Self: self, Version: version, Platform: platform(), Site: m.Release.Site, Root: dataDir(), ManifestPath: path, KeysPath: defaultOwnerKeys(),
		Start: release.ScriptStart}
	return h.Receive(ctx, command, in)
}

// courierKey sets a courier up: its key, the host keys of the hosts it goes to, and the line that lets it in there. It keeps what is there already.
func courierKey(self string, stdout, stderr io.Writer) error {
	m, err := loadManifest(defaultManifestPath())
	if err != nil {
		return err
	}
	if self == "" {
		self = catalog.Self(m)
	}
	if m.Release == nil || !slices.Contains(m.Release.Couriers, self) {
		return fmt.Errorf("the manifest does not name this host (%q) in release.couriers", self)
	}
	ssh := courierSSH(m)
	if _, err := os.Stat(ssh.Key); errors.Is(err, os.ErrNotExist) {
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "hermes-courier@"+self, "-f", ssh.Key).CombinedOutput(); err != nil {
			return fmt.Errorf("ssh-keygen: %v: %s", err, bytes.TrimSpace(out))
		}
	} else if err != nil {
		return err
	}
	pub, err := os.ReadFile(ssh.Key + ".pub")
	if err != nil {
		return err
	}
	var targets []string
	for name, h := range m.Hosts {
		if h.HAOS() {
			targets = append(targets, name)
		}
	}
	slices.Sort(targets)
	if _, err := os.Stat(ssh.KnownHosts); errors.Is(err, os.ErrNotExist) {
		var known bytes.Buffer
		for _, t := range targets {
			out, err := exec.Command("ssh-keyscan", "-T", "10", "-t", "ed25519", ssh.Address(t)).Output()
			if err != nil || len(bytes.TrimSpace(out)) == 0 {
				return fmt.Errorf("%s does not show its SSH host key: %v", t, err)
			}
			known.Write(out)
		}
		if err := replaceFile(ssh.KnownHosts, known.Bytes(), 0o600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	prints, err := exec.Command("ssh-keygen", "-lf", ssh.KnownHosts).Output()
	if err != nil {
		return fmt.Errorf("%s: %w", ssh.KnownHosts, err)
	}
	fmt.Fprintf(stderr, "Compare these host keys with the ones on the hosts (ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub there); if one is wrong, remove %s:\n%s", ssh.KnownHosts, prints)
	for _, t := range targets {
		fmt.Fprintf(stderr, "Add this line to the authorized keys of %s's SSH add-on:\n", t)
		fmt.Fprintf(stdout, "restrict,from=\"%s\",command=\"env HOME=%s %s/.local/share/hermes/current/hermes release receive --host %s\" %s\n",
			m.Hosts[self].Tailnet, haosHome, haosHome, t, strings.TrimSpace(string(pub)))
	}
	return nil
}
