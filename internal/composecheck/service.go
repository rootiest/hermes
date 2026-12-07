// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	secretRE   = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|_PASS$|_PASS_|PRIVATE|SALT|API_?KEY|_KEY$|_KEY_|CREDENTIAL|ENCRYPTION)`)
	floating   = []string{"latest", "stable", "main", "master", "lts", "nightly", "edge", "dev", "develop", "release", "beta", "rc"}
	notSecret  = regexp.MustCompile(`(?i)(URL|URI|PATH|_FILE|_DIR|_HOST|_PORT|_USER|_USERNAME|_NAME|_EXPIRY|_TTL)$`)
	partialRE  = regexp.MustCompile(`^v?\d+(\.\d+)?$`)
	ourImageRE = regexp.MustCompile(`^git\.rootiest\.dev/`)
)

// checkService applies the service rules (S, K1, D2, N2) to one Compose service, as merged from the project's files.
func (p *project) checkService(name string, s map[string]any) {
	oneShot := false
	switch r := s["restart"].(type) {
	case string:
		oneShot = r == "no"
		if r != "unless-stopped" && !oneShot {
			p.add("S2", name, "restart: %s (want unless-stopped)", r)
		}
	case bool: // restart: no
		oneShot = !r
	case nil:
		p.add("S2", name, "restart is not set (want unless-stopped)")
	}

	if img, _ := s["image"].(string); s["build"] == nil {
		if lvl, why := imageTag(img); lvl != "" {
			p.addAt(lvl, "S1", name, "%s: %s", img, why)
		}
	}

	cn, _ := s["container_name"].(string)
	switch {
	case cn == "":
		p.add("S3", name, "container_name is not set (want %s or %s-%s)", p.name, p.name, name)
	case cn != p.name && cn != p.name+"-"+name:
		p.add("S3", name, "container_name %s (want %s or %s-%s)", cn, p.name, p.name, name)
	}
	if s["healthcheck"] == nil && !oneShot {
		p.add("S4", name, "no healthcheck")
	}
	if s["logging"] != nil {
		p.add("S5", name, "has a logging: block (logs are set per host in daemon.json)")
	}
	if p.host.RAMMB > 0 && p.host.RAMMB <= 2048 && s["mem_limit"] == nil && dig(s, "deploy", "resources", "limits", "memory") == nil {
		p.add("S6", name, "no mem_limit on a %d MB host", p.host.RAMMB)
	}

	var secrets []string
	for k, v := range envOf(s["environment"]) {
		if v != "" && !strings.Contains(v, "$") && secretRE.MatchString(k) && !notSecret.MatchString(k) && v != "true" && v != "false" {
			secrets = append(secrets, k)
		}
	}
	if len(secrets) > 0 {
		slices.Sort(secrets)
		p.add("K1", name, "literal values for %s (move them to .env as ${VAR})", strings.Join(secrets, ", "))
	}

	for _, v := range list(s["volumes"]) {
		src := volumeSource(v)
		switch {
		case src == "":
		case strings.HasPrefix(src, "/home/") || strings.HasPrefix(src, "~") || strings.HasPrefix(src, "$HOME") || strings.HasPrefix(src, "${HOME"):
			p.add("D2", name, "mounts %s (use a path relative to the project)", src)
		}
	}

	for _, port := range list(s["ports"]) {
		if hp, all := publishes(port); all && (hp == 0 || !slices.Contains(p.public, hp)) {
			p.add("N2", name, "publishes %v on every interface (name a tailnet IP or 127.0.0.1, or list the port in public_ports)", port)
		}
	}
}

// imageTag says what is wrong with an image's tag: "error" for a floating or missing tag, "warn" for a major- or minor-only one, "" when it is
// pinned, a digest, ours, or cannot be read (a ${VAR}).
func imageTag(img string) (level, why string) {
	if img == "" || strings.Contains(img, "$") || strings.Contains(img, "@sha256:") || ourImageRE.MatchString(img) {
		return "", ""
	}
	tag := ""
	if i := strings.LastIndex(img, ":"); i > strings.LastIndex(img, "/") {
		tag = img[i+1:]
	}
	base, _, _ := strings.Cut(tag, "-")
	switch {
	case tag == "":
		return "error", "no tag (pin an exact version)"
	case slices.Contains(floating, strings.ToLower(base)):
		return "error", "floating tag (pin an exact version)"
	case partialRE.MatchString(base):
		return "warn", "major- or minor-only tag"
	}
	return "", ""
}

// envOf reads environment: in either syntax (a map, or a list of KEY=value). A key with no value reads as "".
func envOf(v any) map[string]string {
	out := map[string]string{}
	switch e := v.(type) {
	case map[string]any:
		for k, x := range e {
			if x != nil {
				out[k] = fmt.Sprint(x)
			} else {
				out[k] = ""
			}
		}
	case []any:
		for _, x := range e {
			k, val, _ := strings.Cut(fmt.Sprint(x), "=")
			out[k] = val
		}
	}
	return out
}

func volumeSource(v any) string {
	switch x := v.(type) {
	case string:
		if src, _, ok := strings.Cut(x, ":"); ok {
			return src
		}
	case map[string]any:
		s, _ := x["source"].(string)
		return s
	}
	return ""
}

// volumeTarget is the container path of a volumes: entry: the second field of the short syntax (the only one for an anonymous volume), or
// target: in the long one.
func volumeTarget(v any) string {
	switch x := v.(type) {
	case string:
		f := strings.Split(x, ":")
		if len(f) == 1 {
			return f[0]
		}
		return f[1]
	case map[string]any:
		s, _ := x["target"].(string)
		return s
	}
	return ""
}

// isNamedVolume says whether a volumes: entry mounts a named volume: its source is a name, not a path (or, in the long syntax, its type is volume).
func isNamedVolume(v any) bool {
	if m, ok := v.(map[string]any); ok {
		if t, _ := m["type"].(string); t != "" && t != "volume" {
			return false
		}
	}
	src := volumeSource(v)
	return src != "" && !strings.ContainsAny(src[:1], "/.~$")
}

// publishes reads a ports: entry: the host port (0 when Docker picks one or it cannot be read) and whether it binds every interface.
func publishes(v any) (hostPort int, all bool) {
	switch x := v.(type) {
	case int:
		return 0, true
	case string:
		if strings.Contains(x, "$") {
			return 0, false
		}
		x, _, _ = strings.Cut(x, "/")
		parts := strings.Split(x, ":")
		switch len(parts) {
		case 1:
			return 0, true
		case 2:
			return atoi(parts[0]), true
		default:
			ip := strings.Join(parts[:len(parts)-2], ":")
			return atoi(parts[len(parts)-2]), ip == "" || ip == "0.0.0.0" || ip == "::" || ip == "[::]"
		}
	case map[string]any:
		ip, _ := x["host_ip"].(string)
		return atoi(fmt.Sprint(x["published"])), ip == "" || ip == "0.0.0.0" || ip == "::"
	}
	return 0, false
}

func atoi(s string) int {
	s, _, _ = strings.Cut(s, "-") // a range: its first port
	n, _ := strconv.Atoi(s)
	return n
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func dig(v any, keys ...string) any {
	for _, k := range keys {
		v = asMap(v)[k]
	}
	return v
}
