// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
)

func TestHARepairs(t *testing.T) {
	host := func(block string) string {
		return strings.Replace(base, "b: {tailnet: 100.64.0.2, role: witness}",
			"b: {tailnet: 100.64.0.2, role: witness, maintenance: {ha-repairs: "+block+"}}", 1)
	}
	const os = `ignore: [hassio/unsupported_system_os]`
	valid := map[string]string{
		"defaults":     `{schedule: "every 5m", ` + os + `}`,
		"example":      `{mode: dry-run, schedule: "every 5m", ignore: [hassio/unsupported_system_os, hassio/unsupported_system_software, hassio/unsupported_system_job_conditions]}`,
		"https":        `{mode: on, schedule: "every 5m", url: "https://ha.example:8123", ` + os + `}`,
		"slash only":   `{schedule: "every 5m", url: "http://127.0.0.1:8123/", ` + os + `}`,
		"rel token":    `{schedule: "every 5m", token_file: secrets/ha-token, ` + os + `}`,
		"abs token":    `{schedule: "every 5m", token_file: /etc/hermes/ha-token, ` + os + `}`,
		"switched off": `{mode: "off", schedule: "every 5m", ` + os + `}`,
	}
	for name, block := range valid {
		if err := parse(t, host(block)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	invalid := map[string]struct{ block, where string }{
		"no schedule":       {`{` + os + `}`, "ha-repairs.schedule"},
		"no ignore":         {`{schedule: "every 5m"}`, "ha-repairs.ignore"},
		"empty ignore":      {`{schedule: "every 5m", ignore: []}`, "ha-repairs.ignore"},
		"wildcard":          {`{schedule: "every 5m", ignore: ["hassio/unsupported_system_*"]}`, "ignore[0]"},
		"other domain":      {`{schedule: "every 5m", ignore: [homeassistant/deprecated_yaml]}`, "ignore[0]"},
		"other hassio":      {`{schedule: "every 5m", ignore: [hassio/unhealthy_system_docker]}`, "ignore[0]"},
		"no name":           {`{schedule: "every 5m", ignore: [hassio/unsupported_system_]}`, "ignore[0]"},
		"upper case":        {`{schedule: "every 5m", ignore: [hassio/unsupported_system_OS]}`, "ignore[0]"},
		"twice":             {`{schedule: "every 5m", ignore: [hassio/unsupported_system_os, hassio/unsupported_system_os]}`, "ignore[1]"},
		"ftp url":           {`{schedule: "every 5m", url: "ftp://127.0.0.1", ` + os + `}`, "ha-repairs.url"},
		"no host":           {`{schedule: "every 5m", url: "http://", ` + os + `}`, "ha-repairs.url"},
		"path":              {`{schedule: "every 5m", url: "http://127.0.0.1:8123/api", ` + os + `}`, "ha-repairs.url"},
		"query":             {`{schedule: "every 5m", url: "http://127.0.0.1:8123?x=1", ` + os + `}`, "ha-repairs.url"},
		"credentials":       {`{schedule: "every 5m", url: "http://u:p@127.0.0.1:8123", ` + os + `}`, "credentials"},
		"token dotdot":      {`{schedule: "every 5m", token_file: ../ha-token, ` + os + `}`, "ha-repairs.token_file"},
		"token bare dotdot": {`{schedule: "every 5m", token_file: "..", ` + os + `}`, "ha-repairs.token_file"},
		"token unclean":     {`{schedule: "every 5m", token_file: a/../b, ` + os + `}`, "ha-repairs.token_file"},
		"token abs unclean": {`{schedule: "every 5m", token_file: /etc/../root/t, ` + os + `}`, "ha-repairs.token_file"},
		"bad mode":          {`{mode: maybe, schedule: "every 5m", ` + os + `}`, "ha-repairs.mode"},
	}
	for name, c := range invalid {
		err := parse(t, host(c.block)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected at %s: %v", name, c.where, err)
		}
	}
	// A token in the manifest is a mistake the strict parser refuses: there is no field for it.
	if _, err := Parse(strings.NewReader(host(`{schedule: "every 5m", token: abc, ` + os + `}`))); err == nil {
		t.Error("a token key must be rejected")
	}
}
