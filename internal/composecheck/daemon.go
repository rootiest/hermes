// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"encoding/json"
	"fmt"
	"os"
)

// daemonIssue is one H1 problem; Part (log-driver, log-opts, live-restore, file) is what an exception's service: names to excuse only it.
type daemonIssue struct{ Part, Detail string }

// checkDaemon reads Docker's daemon.json for H1: rotated logs and live-restore. It returns what is missing.
func checkDaemon(path string) []daemonIssue {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return []daemonIssue{{"file", path + " does not exist (no log rotation, no live-restore)"}}
	}
	if err != nil {
		return []daemonIssue{{"file", fmt.Sprintf("cannot read %s: %v", path, err)}}
	}
	var d struct {
		LogDriver   string            `json:"log-driver"`
		LogOpts     map[string]string `json:"log-opts"`
		LiveRestore bool              `json:"live-restore"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return []daemonIssue{{"file", fmt.Sprintf("%s is not valid JSON", path)}}
	}
	var out []daemonIssue
	switch d.LogDriver {
	case "", "json-file", "local":
		if d.LogOpts["max-size"] == "" || d.LogOpts["max-file"] == "" {
			out = append(out, daemonIssue{"log-opts", "max-size or max-file is not set (logs grow without bound)"})
		}
	default:
		out = append(out, daemonIssue{"log-driver", fmt.Sprintf("%s (want json-file or local)", d.LogDriver)})
	}
	if !d.LiveRestore {
		out = append(out, daemonIssue{"live-restore", "off (a dockerd restart stops every container)"})
	}
	return out
}
