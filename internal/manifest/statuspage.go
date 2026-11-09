// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

// defaultStatusPagePort is the port the status page's tailnet listener is published on.
const defaultStatusPagePort = 8081

// StatusPage says where the status page runs, for `hermes status` and the Mattermost command (docs/status-messages.md). It holds the names of secrets, never a value.
type StatusPage struct {
	Hosts         []string `yaml:"hosts"`                    // the hosts running a copy: each keeps its own database, so each is told
	Port          int      `yaml:"port,omitempty"`           // the tailnet listener's port on each host, default 8081
	Secret        string   `yaml:"secret"`                   // the name of the secret holding the page's STATUS_MESSAGE_TOKEN
	CommandSecret string   `yaml:"command_secret,omitempty"` // the name of the secret holding the Mattermost slash command's token; empty: the command is off
}

// ListenPort is the port of the tailnet listener.
func (s StatusPage) ListenPort() int {
	if s.Port != 0 {
		return s.Port
	}
	return defaultStatusPagePort
}

func (m *Manifest) validateStatusPage(add func(string, string, ...any)) {
	s := m.StatusPage
	if s == nil {
		return
	}
	if len(s.Hosts) == 0 {
		add("status_page.hosts", "at least one host is required")
	}
	seen := map[string]bool{}
	for _, h := range s.Hosts {
		if _, ok := m.Hosts[h]; !ok {
			add("status_page.hosts", "%q is not a host of this manifest", h)
		}
		if seen[h] {
			add("status_page.hosts", "%q is listed twice", h)
		}
		seen[h] = true
	}
	if s.Port < 0 || s.Port > 65535 {
		add("status_page.port", "must be a port number, got %d", s.Port)
	}
	if !nameRE.MatchString(s.Secret) {
		add("status_page.secret", "is required, the name of a secret (matching %s), never a credential: %q", nameRE, s.Secret)
	}
	if s.CommandSecret != "" {
		if !nameRE.MatchString(s.CommandSecret) {
			add("status_page.command_secret", "must be the name of a secret (matching %s), never a credential: %q", nameRE, s.CommandSecret)
		}
		found := false
		for _, n := range m.Notifiers {
			found = found || n.MattermostButtons()
		}
		if !found {
			add("status_page.command_secret", "the command is allowed for the users a mattermost notifier lists, and no notifier has server and users")
		}
	}
}
