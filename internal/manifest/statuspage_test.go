// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
)

const statusBase = "version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness}\n  b: {tailnet: 100.64.0.2, role: worker}\nservices: {}\n"
const statusMattermost = "notifiers:\n  mm: {kind: mattermost, endpoints: [\"http://100.64.0.1:8065\"], secret: hook, server: a, users: {798yooud8bgx5mpfj7nkuhpgqo: rootiest}}\n"

func TestStatusPageValidation(t *testing.T) {
	for name, c := range map[string]struct{ yaml, want string }{
		"good":              {statusBase + "status_page: {hosts: [a, b], secret: status-messages}\n", ""},
		"good with command": {statusBase + statusMattermost + "status_page: {hosts: [a], secret: s1, command_secret: s2}\n", ""},
		"no hosts":          {statusBase + "status_page: {hosts: [], secret: s1}\n", "at least one host"},
		"unknown host":      {statusBase + "status_page: {hosts: [c], secret: s1}\n", "not a host"},
		"twice":             {statusBase + "status_page: {hosts: [a, a], secret: s1}\n", "listed twice"},
		"no secret":         {statusBase + "status_page: {hosts: [a]}\n", "status_page.secret"},
		"a credential":      {statusBase + "status_page: {hosts: [a], secret: \"not a name!\"}\n", "status_page.secret"},
		"bad port":          {statusBase + "status_page: {hosts: [a], secret: s1, port: 70000}\n", "status_page.port"},
		"command, no users": {statusBase + "status_page: {hosts: [a], secret: s1, command_secret: s2}\n", "no notifier has server and users"},
	} {
		m, err := Parse(strings.NewReader(c.yaml))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = m.Validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestStatusPagePort(t *testing.T) {
	if p := (StatusPage{}).ListenPort(); p != 8081 {
		t.Errorf("default: %d", p)
	}
	if p := (StatusPage{Port: 9000}).ListenPort(); p != 9000 {
		t.Errorf("set: %d", p)
	}
}
