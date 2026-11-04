// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"encoding/json"
	"fmt"
	"os"
)

// checkDaemon reads Docker's daemon.json for H1: rotated logs and live-restore. It returns what is missing.
func checkDaemon(path string) []string {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return []string{path + " does not exist (no log rotation, no live-restore)"}
	}
	if err != nil {
		return []string{fmt.Sprintf("cannot read %s: %v", path, err)}
	}
	var d struct {
		LogDriver   string            `json:"log-driver"`
		LogOpts     map[string]string `json:"log-opts"`
		LiveRestore bool              `json:"live-restore"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return []string{fmt.Sprintf("%s is not valid JSON", path)}
	}
	var out []string
	switch d.LogDriver {
	case "", "json-file", "local":
		if d.LogOpts["max-size"] == "" || d.LogOpts["max-file"] == "" {
			out = append(out, "log-opts lack max-size or max-file (logs grow without bound)")
		}
	default:
		out = append(out, fmt.Sprintf("log-driver %s (want json-file or local)", d.LogDriver))
	}
	if !d.LiveRestore {
		out = append(out, "live-restore is off (a dockerd restart stops every container)")
	}
	return out
}
