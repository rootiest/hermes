// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package notify is the notification function of docs/notify.md: one place that decides where a message goes (severity routes over the notifiers the
// manifest declares), drops duplicates, limits the rate, tries each notifier's endpoints in turn and keeps a log of what happened.
package notify

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"
)

// minSecretLen is the shortest secret accepted. Redaction replaces every occurrence of a secret in an error, so a one-character secret would mangle
// every message; a real token or webhook id is far longer.
const minSecretLen = 6

// minActionKeyLen is the shortest action key accepted: it signs tokens that run operations.
const minActionKeyLen = 16

// Secrets are the credentials of a host's notifiers, by the names the manifest gives them.
type Secrets struct {
	Notifiers map[string]string `yaml:"notifiers"`
	// ActionKey signs and verifies the action tokens of buttons. Every host holds the same one, so the host that is pressed can check a token another
	// host made.
	ActionKey string `yaml:"action_key"`
}

// LoadSecrets reads a notification secrets file: strict YAML, and the file must not be readable by group or others. The error never contains a value from the
// file.
//
//	notifiers:
//	  ntfy-token: tk_...
//	action_key: <at least 16 characters>
func LoadSecrets(path string) (*Secrets, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("notify secrets: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("notify secrets %s: mode %04o lets others read it (want 0600)", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("notify secrets: %w", err)
	}
	s := &Secrets{}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(s); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("notify secrets %s: %s", path, scrubYAMLError(err))
	}
	for name, v := range s.Notifiers {
		if len(v) < minSecretLen {
			return nil, fmt.Errorf("notify secrets %s: the secret %q is shorter than %d characters", path, name, minSecretLen)
		}
	}
	if s.ActionKey != "" && len(s.ActionKey) < minActionKeyLen {
		return nil, fmt.Errorf("notify secrets %s: the action key is shorter than %d characters", path, minActionKeyLen)
	}
	return s, nil
}

// scrubYAMLError keeps the position and kind of a YAML error but not the text of a line, which could be a secret.
func scrubYAMLError(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, "cannot unmarshal"); i >= 0 {
		return "a value has the wrong type"
	}
	if i := strings.Index(msg, "field "); i >= 0 {
		if j := strings.Index(msg[i:], " not found"); j >= 0 {
			return msg[i : i+j+len(" not found")]
		}
	}
	return "not valid YAML"
}

// Redact replaces every secret in s, so an error or a log line never carries a token, a webhook id or a password.
func (s *Secrets) Redact(in string) string {
	if s == nil || in == "" {
		return in
	}
	out := in
	if len(s.ActionKey) >= minSecretLen {
		out = strings.ReplaceAll(out, s.ActionKey, "[redacted]")
	}
	for _, v := range s.Notifiers {
		if len(v) >= minSecretLen {
			out = strings.ReplaceAll(out, v, "[redacted]")
		}
	}
	return out
}
