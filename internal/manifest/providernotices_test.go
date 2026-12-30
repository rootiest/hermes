// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
)

func TestProviderNoticesValidation(t *testing.T) {
	const task = "maintenance: {provider-notices: {mode: on, schedule: every 15m}}"
	hosts := func(a, b string) string {
		return "version: 1\nhosts:\n  a: {tailnet: 100.64.0.1, role: witness, " + a + "}\n  b: {tailnet: 100.64.0.2, role: worker, " + b + "}\nservices: {}\n"
	}
	const at = "provider: {name: acme, location: east, node: ASH124KVM}"
	section := func(hosts, provider string) string {
		return "provider_notices: {hosts: " + hosts + ", time_zone: America/New_York, providers: {acme: {" + provider + "}}}\n"
	}
	const acme = `name: Acme, feed: "https://x.example/atom", match: "(?i)maintenance", ignore: website, node: '[A-Z]+\d+KVM', locations: {east: Ashburn}`
	const box = "mailbox: {url: 'https://mail.example', user: hermes, secret: box, server: mx.example}, "
	mail := func(box, from string) string {
		return strings.Replace(section("[a]", acme+", mail_from: ["+from+"]"), "time_zone:", box+"time_zone:", 1)
	}
	for name, c := range map[string]struct{ yaml, want string }{
		"good":              {hosts(task, at) + section("[a]", acme), ""},
		"mailbox":           {hosts(task, at) + mail(box, "acme.example"), ""},
		"no mailbox":        {hosts(task, at) + mail("", "acme.example"), "needs provider_notices.mailbox"},
		"nothing to read":   {hosts(task, at) + mail(box, ""), "no provider has mail_from"},
		"mail address":      {hosts(task, at) + mail(box, "help@acme.example"), "must be a domain"},
		"mailbox, http":     {hosts(task, at) + mail(strings.Replace(box, "https", "http", 1), "acme.example"), "mailbox.url"},
		"mailbox, server":   {hosts(task, at) + mail(strings.Replace(box, "mx.example", "''", 1), "acme.example"), "mailbox.server: is required"},
		"no section":        {hosts(task, "ssh: [b]"), "a is not in provider_notices.hosts"},
		"provider, nothing": {hosts("ssh: [a]", at), "needs the provider_notices section"},
		"no hosts":          {hosts("ssh: [a]", at) + section("[]", acme), "at least one host"},
		"unknown host":      {hosts(task, at) + section("[a, c]", acme), "not a host"},
		"twice":             {hosts(task, at) + section("[a, a]", acme), "listed twice"},
		"no task":           {hosts(task, at) + section("[a, b]", acme), "b needs the task"},
		"task not listed":   {hosts(task, task) + section("[a]", acme), "b is not in provider_notices.hosts"},
		"unknown provider":  {hosts(task, "provider: {name: other}") + section("[a]", acme), "must be one of provider_notices.providers"},
		"unknown location":  {hosts(task, "provider: {name: acme, location: west}") + section("[a]", acme), "one of acme's locations"},
		"node not found":    {hosts(task, "provider: {name: acme, node: web1}") + section("[a]", acme), "is not a name"},
		"http feed":         {hosts(task, at) + section("[a]", strings.Replace(acme, "https", "http", 1)), "must be an https URL"},
		"no match":          {hosts(task, at) + section("[a]", strings.Replace(acme, `"(?i)maintenance"`, `""`, 1)), "match: is required"},
		"bad pattern":       {hosts(task, at) + section("[a]", strings.Replace(acme, "website", `"(web"`, 1)), "missing closing"},
		"matches all":       {hosts(task, at) + section("[a]", strings.Replace(acme, "Ashburn", `"Ashburn|"`, 1)), "matches everything"},
		"bad zone":          {hosts(task, at) + strings.Replace(section("[a]", acme), "New_York", "Gotham", 1), "time_zone"},
		"bad schedule":      {hosts(strings.Replace(task, "every 15m", "often", 1), at) + section("[a]", acme), "provider-notices.schedule"},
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
