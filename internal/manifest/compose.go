// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"regexp"
	"slices"
	"strings"
)

// ComposeRules are the rules of the compose standard (rootiest-infra docs/compose-standard.md) that hermes compose check reports, by id, with the
// level each is reported at. An exception must name one of them.
var ComposeRules = map[string]string{
	"C1": "error", "C2": "error", "C3": "error", "C4": "error", "C5": "error",
	"F1": "error", "F2": "error", "F3": "warn", "F4": "error", "F5": "error",
	"S1": "error", "S2": "error", "S3": "warn", "S4": "warn", "S5": "warn", "S6": "warn",
	"K1": "error", "K2": "error",
	"D2": "error", "D3": "warn",
	"N2": "error",
	"H1": "warn",
}

// ComposeException excuses a project (or one of its Compose services) from a rule of the compose standard, saying why.
type ComposeException struct {
	Rule    string `yaml:"rule"`
	Service string `yaml:"service,omitempty"` // a service of the Compose file; empty means the whole project
	Reason  string `yaml:"reason"`
}

// Excuses reports whether one of the exceptions covers rule for the Compose service svc ("" for a finding about the project as a whole).
func Excuses(ex []ComposeException, rule, svc string) bool {
	return slices.ContainsFunc(ex, func(e ComposeException) bool {
		return e.Rule == rule && (e.Service == "" || e.Service == svc)
	})
}

// OnHost reports whether the service belongs on host: its home, a fallback, a live host, or a host with its own compose directory.
func (s Service) OnHost(host string) bool { return serviceOnHost(s, host) }

func validateComposeExceptions(where string, ex []ComposeException, add func(string, string, ...any)) {
	for i, e := range ex {
		if _, ok := ComposeRules[e.Rule]; !ok {
			add(where, "compose_exceptions[%d]: unknown rule %q", i, e.Rule)
		}
		if strings.TrimSpace(e.Reason) == "" {
			add(where, "compose_exceptions[%d] (%s): a reason is required", i, e.Rule)
		}
	}
}

var userRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

func validateSecretReaders(where string, users []string, add func(string, string, ...any)) {
	for _, u := range users {
		if !userRE.MatchString(u) {
			add(where, "secret_readers: %q must be a user name", u)
		}
	}
}

func validateSupportDirs(where string, dirs []string, add func(string, string, ...any)) {
	for _, d := range dirs {
		if d == "" || strings.ContainsAny(d, "/\\") || d == "." || d == ".." || strings.HasPrefix(d, ".") {
			add(where, "support_dirs: %q must be a plain name in ~/docker", d)
		}
	}
}
