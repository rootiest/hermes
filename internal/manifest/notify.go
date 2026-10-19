// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Severity is one step of the ladder a notification is sent at. Rank orders the steps (a higher one is more urgent) and NtfyPriority is the ntfy priority
// (1 min, 2 low, 3 default, 4 high, 5 urgent) the step is published with. The ladder is this table and nothing else: a step added here is accepted by
// the CLI, the API and the manifest.
type Severity struct {
	Name         string
	Rank         int
	NtfyPriority int
}

// Severity names (docs/notify.md).
const (
	SeverityInfo     = "info"     // logged and published quietly (ntfy low): nothing to do, nothing to read soon
	SeverityNotice   = "notice"   // worth reading, nothing to do soon: planned maintenance, a finished deploy, the weekly digest
	SeverityWarn     = "warn"     // something is wrong or degrading: look today
	SeverityCritical = "critical" // act now
)

// Severities is the ladder, lowest first.
var Severities = []Severity{
	{SeverityInfo, 1, 2},
	{SeverityNotice, 2, 3},
	{SeverityWarn, 3, 4},
	{SeverityCritical, 4, 5},
}

// SeverityByName finds a step of the ladder.
func SeverityByName(name string) (Severity, bool) {
	for _, s := range Severities {
		if s.Name == name {
			return s, true
		}
	}
	return Severity{}, false
}

// SeverityNames lists the ladder, lowest first, for messages.
func SeverityNames() []string {
	out := make([]string, len(Severities))
	for i, s := range Severities {
		out[i] = s.Name
	}
	return out
}

// Notifier kinds (docs/notify.md).
const (
	NotifierNtfy       = "ntfy"
	NotifierMQTT       = "mqtt"
	NotifierMattermost = "mattermost"
)

// MQTTUser is the broker user of a notifier on a host: "{host}" in the manifest's user is the host's name.
func (n Notifier) MQTTUser(host string) string { return strings.ReplaceAll(n.User, "{host}", host) }

// MQTT payload formats: the plain text the bash alerts publish today, or a JSON object.
const (
	PayloadText = "text"
	PayloadJSON = "json"
)

// Route delivery modes: stop at the first notifier that takes the message, or send through every notifier of the route.
const (
	DeliverFirst = "first"
	DeliverAll   = "all"
)

// Notifier is one way to reach the owner. It holds addresses and the name of a secret, never a credential value.
type Notifier struct {
	Kind      string   `yaml:"kind"`
	Topic     string   `yaml:"topic,omitempty"`   // ntfy and mqtt
	Endpoints []string `yaml:"endpoints"`         // tried in order: the first that accepts the message wins (endpoint failover)
	Secret    string   `yaml:"secret,omitempty"`  // the name of the secret in the host's notify secrets file: an ntfy token, an mqtt password, a mattermost incoming-webhook id
	User      string   `yaml:"user,omitempty"`    // mqtt: the broker user (the password is the secret); "{host}" is this host's name, so "hermes-{host}" is a user of its own on every host
	Payload   string   `yaml:"payload,omitempty"` // mqtt: "text" (default, what the bash alerts publish) or "json"
	// Server is the host the Mattermost server runs on (mattermost): a button's press is made by that server, so POST /v1/act/mattermost takes presses
	// from this host only. Users are the Mattermost user ids that may press (id: name, the name recorded as who answered). A mattermost notifier with
	// neither shows a link to the confirmation page instead of buttons.
	Server string            `yaml:"server,omitempty"`
	Users  map[string]string `yaml:"users,omitempty"`
}

// MattermostButtons says whether the notifier shows buttons: it names the host its server runs on and who may press.
func (n Notifier) MattermostButtons() bool {
	return n.Kind == NotifierMattermost && n.Server != "" && len(n.Users) > 0
}

// MattermostPresser is who pressed a Mattermost button: the name of the user the request names, when a mattermost notifier whose server runs on host
// lists that user. It is false for anyone else, and for a press that did not come from a Mattermost host.
func (m *Manifest) MattermostPresser(host, userID string) (string, bool) {
	for _, id := range sortedKeys(m.Notifiers) {
		n := m.Notifiers[id]
		if !n.MattermostButtons() || n.Server != host {
			continue
		}
		if name, ok := n.Users[userID]; ok {
			return name, true
		}
	}
	return "", false
}

// mattermostUserRE is a Mattermost id: 26 lower-case letters and digits.
var mattermostUserRE = regexp.MustCompile(`^[a-z0-9]{26}$`)

// Notifications is the routing and limiting policy of the notification function (docs/notify.md).
type Notifications struct {
	Routes map[string]NotifyRoute `yaml:"routes,omitempty"`
	Dedupe *NotifyDedupe          `yaml:"dedupe,omitempty"`
	Rate   *NotifyRate            `yaml:"rate,omitempty"`
	Outbox *NotifyOutbox          `yaml:"outbox,omitempty"`
	// Actions lets a notification carry buttons that run an operation (docs/notify.md): which operations, and how long a button stays valid.
	Actions *NotifyActions `yaml:"actions,omitempty"`
	// Relay turns off asking the other hosts to send a message this host could not (default true).
	Relay *bool `yaml:"relay,omitempty"`
}

// NotifyActions is what a notification may ask the owner to press: only the listed operations (a host that posts an action for another operation is
// refused, so a compromised host cannot put a button for anything it likes in front of the owner), each valid for TTL.
type NotifyActions struct {
	Ops []string `yaml:"ops"`
	TTL string   `yaml:"ttl,omitempty"` // a Go duration, default 1h
}

var opRE = regexp.MustCompile(`^[a-z][a-z0-9]*([.-][a-z0-9]+)*$`)

// NotifyOutbox is what happens to a message no notifier took: it is kept and retried, a line shows in /problems when it has waited AlertAfter, and it is
// dropped (and counted in /problems for a day) when it has waited ExpireAfter.
type NotifyOutbox struct {
	AlertAfter  string `yaml:"alert_after,omitempty"`  // a Go duration, default 1h
	ExpireAfter string `yaml:"expire_after,omitempty"` // a Go duration, default 24h
}

// NotifyRoute is an ordered list of notifiers (channel fallback). A route named after a severity serves that severity.
type NotifyRoute struct {
	Notifiers []string `yaml:"notifiers"`
	Deliver   string   `yaml:"deliver,omitempty"` // "first" (the default below critical) or "all" (the default for critical)
}

// NotifyDedupe is how long a message with the same key and severity as an earlier one is suppressed.
type NotifyDedupe struct {
	Window string `yaml:"window,omitempty"` // a Go duration, default 1h (what the bash alert.sh does per kind)
}

// NotifyRate limits how many messages are sent ("1/10m", "30/h"). Critical messages are never rate limited.
type NotifyRate struct {
	PerKey string `yaml:"per_key,omitempty"`
	Global string `yaml:"global,omitempty"`
}

var ntfyTopicRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ParseRate reads a rate limit such as "1/10m" or "30/h" into a count and a window.
func ParseRate(s string) (int, time.Duration, error) {
	numStr, durStr, ok := strings.Cut(strings.TrimSpace(s), "/")
	if !ok {
		return 0, 0, fmt.Errorf("%q is not a rate (for example 1/10m or 30/h)", s)
	}
	n, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil || n < 1 || n > 100000 {
		return 0, 0, fmt.Errorf("%q is not a rate: the count must be at least 1", s)
	}
	durStr = strings.TrimSpace(durStr)
	if durStr == "s" || durStr == "m" || durStr == "h" {
		durStr = "1" + durStr
	}
	d, err := time.ParseDuration(durStr)
	if err != nil || d < time.Second || d > 365*24*time.Hour {
		return 0, 0, fmt.Errorf("%q is not a rate: the window must be between 1s and 8760h", s)
	}
	return n, d, nil
}

// rejectMQTTFields flags the mqtt-only fields on a notifier of another kind: a typo that would be ignored silently otherwise.
func (n Notifier) rejectMQTTFields(where string, add func(string, string, ...any), kind string) {
	if n.User != "" {
		add(where+".user", "belongs on an mqtt notifier, not %s", kind)
	}
	if n.Payload != "" {
		add(where+".payload", "belongs on an mqtt notifier, not %s", kind)
	}
}

// mqttEndpoint says why an endpoint is not mqtt://host:port, or "" if it is. A URL that does not parse is reported, never dereferenced.
func mqttEndpoint(ep string) string {
	u, err := url.Parse(ep)
	if err != nil {
		return "is not a URL"
	}
	port, perr := strconv.Atoi(u.Port())
	switch {
	case u.Scheme != "mqtt":
		return "needs mqtt://host:port"
	case u.Hostname() == "" || perr != nil || port < 1 || port > 65535:
		return "needs a host and a port (mqtt://host:1883)"
	case u.User != nil:
		return "must not carry credentials (the secret is a name)"
	case u.Path != "" || u.RawQuery != "" || u.Fragment != "":
		return "has nothing after host:port"
	}
	return ""
}

// httpEndpoint says why an endpoint is not an http(s) URL without credentials, or "" if it is one. A URL that does not parse is reported, never dereferenced.
func httpEndpoint(ep string) string {
	u, err := url.Parse(ep)
	switch {
	case err != nil:
		return "is not a URL"
	case u.Scheme != "http" && u.Scheme != "https":
		return "needs an http or https URL"
	case u.Host == "":
		return "has no host"
	case u.User != nil:
		return "must not carry credentials (the secret is a name)"
	case u.Fragment != "":
		return "must not have a fragment"
	}
	return ""
}

func (m *Manifest) validateNotify(add func(string, string, ...any)) {
	for _, id := range sortedKeys(m.Notifiers) {
		n := m.Notifiers[id]
		where := "notifiers." + id
		if !nameRE.MatchString(id) {
			add(where, "the id must match %s: %q", nameRE, id)
		}
		if len(n.Endpoints) == 0 {
			add(where+".endpoints", "at least one endpoint is required")
		}
		if n.Secret != "" && !nameRE.MatchString(n.Secret) {
			add(where+".secret", "must be the name of a secret (matching %s), never a credential: %q", nameRE, n.Secret)
		}
		if n.Kind != NotifierMattermost && (n.Server != "" || len(n.Users) > 0) {
			add(where, "server and users belong on a mattermost notifier, not %s", n.Kind)
		}
		switch n.Kind {
		case NotifierNtfy:
			n.rejectMQTTFields(where, add, "ntfy")
			if !ntfyTopicRE.MatchString(n.Topic) {
				add(where+".topic", "ntfy needs a plain topic name (%s), got %q", ntfyTopicRE, n.Topic)
			}
			for i, ep := range n.Endpoints {
				if why := httpEndpoint(ep); why != "" {
					add(fmt.Sprintf("%s.endpoints[%d]", where, i), "ntfy %s, got %q", why, ep)
				}
			}
		case NotifierMQTT:
			if n.Topic == "" || strings.ContainsAny(n.Topic, " \t+#") || strings.HasPrefix(n.Topic, "/") || strings.HasSuffix(n.Topic, "/") || len(n.Topic) > 256 {
				add(where+".topic", "mqtt needs a publish topic without wildcards or spaces, got %q", n.Topic)
			}
			if strings.Contains(strings.ReplaceAll(n.User, "{host}", ""), "{") || strings.Contains(strings.ReplaceAll(n.User, "{host}", ""), "}") || strings.ContainsAny(n.User, " \t:") {
				add(where+".user", "must be a broker user name, with {host} as the only placeholder: %q", n.User)
			}
			if n.User != "" && n.Secret == "" {
				add(where+".secret", "a broker user needs the secret that holds its password")
			}
			if n.User == "" && n.Secret != "" {
				add(where+".user", "a password needs the broker user it belongs to")
			}
			switch n.Payload {
			case "", PayloadText, PayloadJSON:
			default:
				add(where+".payload", "must be %s or %s, got %q", PayloadText, PayloadJSON, n.Payload)
			}
			for i, ep := range n.Endpoints {
				if why := mqttEndpoint(ep); why != "" {
					add(fmt.Sprintf("%s.endpoints[%d]", where, i), "mqtt %s, got %q", why, ep)
				}
			}
		case NotifierMattermost:
			n.rejectMQTTFields(where, add, "mattermost")
			if n.Topic != "" {
				add(where+".topic", "mattermost posts to an incoming webhook, not a topic")
			}
			if n.Secret == "" {
				add(where+".secret", "is required for mattermost: the name of the secret that holds the incoming-webhook id")
			}
			for i, ep := range n.Endpoints {
				if why := httpEndpoint(ep); why != "" {
					add(fmt.Sprintf("%s.endpoints[%d]", where, i), "mattermost %s, got %q", why, ep)
				}
			}
			if n.Server != "" {
				if _, ok := m.Hosts[n.Server]; !ok {
					add(where+".server", "must be a host of the manifest (the one Mattermost runs on), got %q", n.Server)
				}
			}
			if (n.Server == "") != (len(n.Users) == 0) {
				add(where, "buttons need both server (the host Mattermost runs on) and users (who may press)")
			}
			for _, uid := range sortedKeys(n.Users) {
				if !mattermostUserRE.MatchString(uid) {
					add(where+".users", "%q is not a Mattermost user id (26 lower-case letters and digits)", uid)
				}
				if strings.TrimSpace(n.Users[uid]) == "" {
					add(where+".users."+uid, "needs a name: it is recorded as who answered")
				}
			}
		default:
			add(where+".kind", "must be %s, %s or %s, got %q", NotifierNtfy, NotifierMQTT, NotifierMattermost, n.Kind)
		}
	}
	np := m.Notifications
	if np == nil {
		return
	}
	for _, rname := range sortedKeys(np.Routes) {
		r := np.Routes[rname]
		rw := "notifications.routes." + rname
		if !nameRE.MatchString(rname) {
			add(rw, "the name must match %s: %q", nameRE, rname)
		}
		if len(r.Notifiers) == 0 {
			add(rw+".notifiers", "at least one notifier is required")
		}
		seen := map[string]bool{}
		for _, nid := range r.Notifiers {
			if _, ok := m.Notifiers[nid]; !ok {
				add(rw+".notifiers", "unknown notifier %q", nid)
			}
			if seen[nid] {
				add(rw+".notifiers", "%q is listed twice", nid)
			}
			seen[nid] = true
		}
		switch r.Deliver {
		case "", DeliverFirst, DeliverAll:
		default:
			add(rw+".deliver", "must be %s or %s, got %q", DeliverFirst, DeliverAll, r.Deliver)
		}
	}
	if d := np.Dedupe; d != nil && d.Window != "" {
		if w, err := time.ParseDuration(d.Window); err != nil || w < time.Second || w > 168*time.Hour {
			add("notifications.dedupe.window", "must be a duration between 1s and 168h, got %q", d.Window)
		}
	}
	if a := np.Actions; a != nil {
		if len(a.Ops) == 0 {
			add("notifications.actions.ops", "at least one operation is required (the only ones a notification may carry a button for)")
		}
		seen := map[string]bool{}
		for _, op := range a.Ops {
			if !opRE.MatchString(op) {
				add("notifications.actions.ops", "%q is not an operation name (lower case words joined by . or -)", op)
			}
			if seen[op] {
				add("notifications.actions.ops", "%q is listed twice", op)
			}
			seen[op] = true
		}
		if a.TTL != "" {
			if d, err := time.ParseDuration(a.TTL); err != nil || d < time.Minute || d > 168*time.Hour {
				add("notifications.actions.ttl", "must be a duration between 1m and 168h, got %q", a.TTL)
			}
		}
	}
	if o := np.Outbox; o != nil {
		var alert, expire time.Duration
		for _, c := range []struct {
			v, name string
			into    *time.Duration
		}{{o.AlertAfter, "alert_after", &alert}, {o.ExpireAfter, "expire_after", &expire}} {
			if c.v == "" {
				continue
			}
			d, err := time.ParseDuration(c.v)
			if err != nil || d < time.Minute || d > 30*24*time.Hour {
				add("notifications.outbox."+c.name, "must be a duration between 1m and 720h, got %q", c.v)
				continue
			}
			*c.into = d
		}
		if alert > 0 && expire > 0 && alert >= expire {
			add("notifications.outbox", "alert_after (%s) must be shorter than expire_after (%s), or a message expires before anyone is told", o.AlertAfter, o.ExpireAfter)
		}
	}
	if r := np.Rate; r != nil {
		if r.PerKey != "" {
			if _, _, err := ParseRate(r.PerKey); err != nil {
				add("notifications.rate.per_key", "%v", err)
			}
		}
		if r.Global != "" {
			if _, _, err := ParseRate(r.Global); err != nil {
				add("notifications.rate.global", "%v", err)
			}
		}
	}
}
