// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/statuspage"
)

func TestDocsAPIRoutes(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	docBytes, err := os.ReadFile("../../docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(docBytes)

	callRE := regexp.MustCompile(`mux\.HandleFunc\(([^,\n]+)`)
	litRE := regexp.MustCompile(`^"([A-Z]+) ([^"]+)"$`)
	relayRE := regexp.MustCompile(`^"([A-Z]+) "\s*\+\s*statuspage\.RelayPath$`)
	paramRE := regexp.MustCompile(`\{[^}]+\}`)

	matches := callRE.FindAllStringSubmatch(string(src), -1)
	if len(matches) == 0 {
		t.Fatal("found no mux.HandleFunc calls in server.go")
	}

	for _, m := range matches {
		arg := strings.TrimSpace(m[1])
		var method, path string
		switch {
		case litRE.MatchString(arg):
			parts := litRE.FindStringSubmatch(arg)
			method, path = parts[1], parts[2]
		case relayRE.MatchString(arg):
			parts := relayRE.FindStringSubmatch(arg)
			method, path = parts[1], statuspage.RelayPath
		default:
			t.Errorf("unrecognized mux.HandleFunc route expression in server.go: %s", arg)
			continue
		}

		// Match "METHOD /path" in docs/api.md, allowing {param} or <param> for path parameters.
		var pat strings.Builder
		pat.WriteString(regexp.QuoteMeta(method + " "))
		last := 0
		for _, loc := range paramRE.FindAllStringIndex(path, -1) {
			pat.WriteString(regexp.QuoteMeta(path[last:loc[0]]))
			pat.WriteString(`(?:\{[^}]+\}|<[^>]+>)`)
			last = loc[1]
		}
		pat.WriteString(regexp.QuoteMeta(path[last:]))
		pat.WriteString(`(?:[?\s` + "`" + `]|$)`)

		if !regexp.MustCompile(pat.String()).MatchString(doc) {
			t.Errorf("docs/api.md does not document route %s %s", method, path)
		}
	}
}
