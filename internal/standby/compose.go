// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package standby

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"syscall"
	"time"
)

// ComposeCLI reads a compose directory with `docker compose config --format json`: compose itself resolves the files, includes, extends,
// variables and env_files, and says so when one is wrong, which is what a promotion would hit. It changes nothing.
func ComposeCLI(ctx context.Context, dir string) (Compose, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "compose", "config", "--format", "json")
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return Compose{}, fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return ParseComposeJSON(out.Bytes())
}

// ParseComposeJSON reduces `docker compose config --format json` to what the check needs.
func ParseComposeJSON(b []byte) (Compose, error) {
	var raw struct {
		Name     string `json:"name"`
		Services map[string]struct {
			Image string `json:"image"`
			Build *struct {
				Context    string `json:"context"`
				Dockerfile string `json:"dockerfile"`
			} `json:"build"`
			NetworkMode string                     `json:"network_mode"`
			Networks    map[string]json.RawMessage `json:"networks"`
			Volumes     []struct {
				Type     string `json:"type"`
				Source   string `json:"source"`
				Target   string `json:"target"`
				ReadOnly bool   `json:"read_only"`
			} `json:"volumes"`
		} `json:"services"`
		Networks map[string]struct {
			Name     string          `json:"name"`
			External json.RawMessage `json:"external"`
		} `json:"networks"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return Compose{}, fmt.Errorf("docker compose config: %w", err)
	}
	var whole struct {
		Services map[string]map[string]json.RawMessage `json:"services"`
	}
	if err := json.Unmarshal(b, &whole); err != nil {
		return Compose{}, fmt.Errorf("docker compose config: %w", err)
	}
	c := Compose{Project: raw.Name, Services: map[string]ComposeService{}, Networks: map[string]ComposeNetwork{}, Hashes: Hashes(whole.Services)}
	for name, s := range raw.Services {
		cs := ComposeService{Image: s.Image, NetworkMode: s.NetworkMode}
		if s.Build != nil {
			cs.Build = &ComposeBuild{Context: s.Build.Context, Dockerfile: s.Build.Dockerfile}
		}
		for key := range s.Networks {
			cs.Networks = append(cs.Networks, key)
		}
		sort.Strings(cs.Networks)
		for _, v := range s.Volumes {
			cs.Volumes = append(cs.Volumes, ComposeVolume{Type: v.Type, Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly})
		}
		c.Services[name] = cs
	}
	for key, n := range raw.Networks {
		// "external": true, or (older Compose) an object naming the network
		ext := strings.TrimSpace(string(n.External))
		c.Networks[key] = ComposeNetwork{Name: n.Name, External: ext == "true" || strings.HasPrefix(ext, "{")}
	}
	return c, nil
}

// FreeBytes is the free space on the filesystem that holds path, for an unprivileged user.
func FreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// Hashes is each key of the compose services, as `docker compose config` resolves them, hashed: "<service>.<field>" for each field, with the
// environment and networks one key per variable and per network ("gitea.environment.USER_UID", "gitea.networks.caddy_net"). Two hosts' compose
// files are compared by these (docs/rollout/second-backup.md, "Compose drift"), so neither ever sends the other a value: an environment may hold a secret.
func Hashes(services map[string]map[string]json.RawMessage) map[string]string {
	out := map[string]string{}
	for svc, fields := range services {
		for field, v := range fields {
			switch field {
			case "environment", "networks":
				var m map[string]json.RawMessage
				if json.Unmarshal(v, &m) == nil {
					for k, sub := range m {
						out[svc+"."+field+"."+k] = hashJSON(sub)
					}
					continue
				}
			}
			out[svc+"."+field] = hashJSON(v)
		}
	}
	return out
}

// hashJSON hashes a JSON value in a canonical form (objects' keys sorted), so equal values hash equally whatever order compose printed them in.
func hashJSON(v json.RawMessage) string {
	var x any
	if json.Unmarshal(v, &x) == nil {
		if b, err := json.Marshal(x); err == nil {
			v = b
		}
	}
	sum := sha256.Sum256(v)
	return hex.EncodeToString(sum[:16])
}
