// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
	"time"
)

func withNotify(extra string) string {
	return strings.Replace(base, "services:", extra+"\nservices:", 1)
}

func TestNotifiersAndRoutesValidate(t *testing.T) {
	good := withNotify(`notifiers:
  ntfy: {kind: ntfy, topic: rootiest-alerts, endpoints: ["https://ntfy.example.org", "http://100.64.0.5:8080"], secret: ntfy-token}
  backup: {kind: ntfy, topic: status, endpoints: ["http://100.64.0.6:8080"]}
notifications:
  routes:
    info: {notifiers: [backup]}
    warn: {notifiers: [ntfy, backup]}
    critical: {notifiers: [ntfy, backup], deliver: all}
    maintenance: {notifiers: [ntfy]}
  dedupe: {window: 30m}
  rate: {per_key: "1/10m", global: "30/h"}`)
	if err := parse(t, good).Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	for name, c := range map[string]struct{ y, want string }{
		"no endpoints":             {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: []}"), "notifiers.n.endpoints"},
		"unknown kind":             {withNotify("notifiers:\n  n: {kind: pager, topic: t, endpoints: [\"http://x\"]}"), "notifiers.n.kind"},
		"bad topic":                {withNotify("notifiers:\n  n: {kind: ntfy, topic: \"a b\", endpoints: [\"http://x\"]}"), "notifiers.n.topic"},
		"credentials in a URL":     {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"https://u:p@x\"]}"), "credentials"},
		"not http":                 {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"ftp://x\"]}"), "http or https"},
		"no host":                  {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://\"]}"), "no host"},
		"a secret value, not name": {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"], secret: \"tk_Abc123\"}"), "notifiers.n.secret"},
		"bad notifier id":          {withNotify("notifiers:\n  N_1: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}"), "notifiers.N_1"},
		"route to nowhere":         {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\nnotifications:\n  routes:\n    warn: {notifiers: [ghost]}"), "unknown notifier"},
		"route twice":              {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\nnotifications:\n  routes:\n    warn: {notifiers: [n, n]}"), "listed twice"},
		"empty route":              {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\nnotifications:\n  routes:\n    warn: {notifiers: []}"), "at least one notifier"},
		"bad deliver":              {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\nnotifications:\n  routes:\n    warn: {notifiers: [n], deliver: some}"), "deliver"},
		"bad window":               {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\nnotifications:\n  dedupe: {window: soon}"), "dedupe.window"},
		"bad rate":                 {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\nnotifications:\n  rate: {per_key: lots}"), "rate.per_key"},
		"bad global rate":          {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\nnotifications:\n  rate: {global: 0/h}"), "rate.global"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a problem naming %q, got %v", name, c.want, err)
		}
	}
}

// A malformed endpoint is a problem to report, never a crash: url.Parse returns no URL when it fails.
func TestAMalformedEndpointIsReportedNotDereferenced(t *testing.T) {
	for _, ep := range []string{"http://[::1", "http://x:bad port", "%zz", "http://a b"} {
		y := withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"" + ep + "\"]}")
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%q: Validate panicked: %v", ep, r)
				}
			}()
			err = parse(t, y).Validate()
		}()
		if err == nil || !strings.Contains(err.Error(), "notifiers.n.endpoints[0]") {
			t.Errorf("%q: %v", ep, err)
		}
	}
}

func TestStrictNotifyKeys(t *testing.T) {
	for name, y := range map[string]string{
		"a token on a notifier":    withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"], token: abc}"),
		"an unknown policy key":    withNotify("notifications:\n  quiet_hours: 22-7"),
		"the old top-level policy": withNotify("notify:\n  routes: {}"),
	} {
		if _, err := Parse(strings.NewReader(y)); err == nil {
			t.Errorf("%s must be refused by the strict parser", name)
		}
	}
}

func TestHostNotifySecrets(t *testing.T) {
	withA := func(extra string) string {
		return strings.Replace(base, "a: {tailnet: 100.64.0.1, role: worker, edge: true}", "a: {tailnet: 100.64.0.1, role: worker, edge: true, "+extra+"}", 1)
	}
	if err := parse(t, withA(`notify: {secrets: .config/hermes/notify-secrets.yaml}`)).Validate(); err != nil {
		t.Errorf("a worker may name its secrets file: %v", err)
	}
	if err := parse(t, withA(`notify: {secrets: /etc/hermes/notify-secrets.yaml}`)).Validate(); err != nil {
		t.Errorf("an absolute one: %v", err)
	}
	for name, y := range map[string]string{
		"a path that escapes":   withA(`notify: {secrets: ../secrets.yaml}`),
		"ntfy_env on a worker":  withA(`notify: {ntfy_env: docker/ntfy.env}`),
		"an empty notify block": withA(`notify: {}`),
	} {
		if err := parse(t, y).Validate(); err == nil || !strings.Contains(err.Error(), "hosts.a.notify") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// the digest may use declared notifiers instead of an ntfy_env
	y := strings.Replace(withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}"), "b: {tailnet: 100.64.0.2, role: witness}",
		`b: {tailnet: 100.64.0.2, role: witness, maintenance: {icon-digest: {mode: dry-run, schedule: "mon 08:00"}}}`, 1)
	if err := parse(t, y).Validate(); err != nil {
		t.Errorf("the digest with declared notifiers and no ntfy_env: %v", err)
	}
}

func TestParseRate(t *testing.T) {
	for in, want := range map[string]struct {
		n int
		d time.Duration
	}{"1/10m": {1, 10 * time.Minute}, "30/h": {30, time.Hour}, "5/m": {5, time.Minute}, " 2 / 90s ": {2, 90 * time.Second}, "1/s": {1, time.Second}} {
		n, d, err := ParseRate(in)
		if err != nil || n != want.n || d != want.d {
			t.Errorf("%q: %d %v %v", in, n, d, err)
		}
	}
	for _, in := range []string{"", "5", "0/h", "-1/h", "x/h", "5/", "5/never", "5/500ms", "5/9000h", "100001/h"} {
		if _, _, err := ParseRate(in); err == nil {
			t.Errorf("%q must be refused", in)
		}
	}
}

func TestMQTTAndMattermostNotifiers(t *testing.T) {
	good := withNotify(`notifiers:
  mqtt: {kind: mqtt, topic: rootiest/failover/alert, endpoints: ["mqtt://100.64.0.5:1883", "mqtt://100.64.0.8:1883"], user: alerts, secret: broker-pass, payload: json}
  anon: {kind: mqtt, topic: alerts, endpoints: ["mqtt://broker.example.org:1883"]}
  mm: {kind: mattermost, endpoints: ["https://chat.example.org"], secret: mm-hook}
notifications:
  routes:
    critical: {notifiers: [mqtt, mm], deliver: all}`)
	if err := parse(t, good).Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	mq := func(extra string) string {
		return withNotify("notifiers:\n  n: {kind: mqtt, topic: a/b, endpoints: [\"mqtt://h:1883\"]" + extra + "}")
	}
	for name, c := range map[string]struct{ y, want string }{
		"wildcard topic":          {withNotify("notifiers:\n  n: {kind: mqtt, topic: a/#, endpoints: [\"mqtt://h:1883\"]}"), "notifiers.n.topic"},
		"topic with a space":      {withNotify("notifiers:\n  n: {kind: mqtt, topic: \"a b\", endpoints: [\"mqtt://h:1883\"]}"), "notifiers.n.topic"},
		"no topic":                {withNotify("notifiers:\n  n: {kind: mqtt, endpoints: [\"mqtt://h:1883\"]}"), "notifiers.n.topic"},
		"http for mqtt":           {withNotify("notifiers:\n  n: {kind: mqtt, topic: t, endpoints: [\"http://h:1883\"]}"), "mqtt://host:port"},
		"no port":                 {withNotify("notifiers:\n  n: {kind: mqtt, topic: t, endpoints: [\"mqtt://h\"]}"), "a host and a port"},
		"port out of range":       {withNotify("notifiers:\n  n: {kind: mqtt, topic: t, endpoints: [\"mqtt://h:70000\"]}"), "a host and a port"},
		"credentials in a URL":    {withNotify("notifiers:\n  n: {kind: mqtt, topic: t, endpoints: [\"mqtt://u:p@h:1883\"]}"), "credentials"},
		"a path":                  {withNotify("notifiers:\n  n: {kind: mqtt, topic: t, endpoints: [\"mqtt://h:1883/x\"]}"), "nothing after"},
		"user without secret":     {mq(", user: u"), "notifiers.n.secret"},
		"secret without user":     {mq(", secret: pw"), "notifiers.n.user"},
		"bad payload":             {mq(", payload: xml"), "notifiers.n.payload"},
		"mattermost no secret":    {withNotify("notifiers:\n  n: {kind: mattermost, endpoints: [\"https://c\"]}"), "notifiers.n.secret"},
		"mattermost topic":        {withNotify("notifiers:\n  n: {kind: mattermost, topic: t, endpoints: [\"https://c\"], secret: h}"), "notifiers.n.topic"},
		"mattermost not http":     {withNotify("notifiers:\n  n: {kind: mattermost, endpoints: [\"mqtt://c:1\"], secret: h}"), "http or https"},
		"user on ntfy":            {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"], user: u}"), "belongs on an mqtt or email notifier"},
		"payload on mattermost":   {withNotify("notifiers:\n  n: {kind: mattermost, endpoints: [\"https://c\"], secret: h, payload: json}"), "belongs on an mqtt notifier"},
		"unknown kind lists them": {withNotify("notifiers:\n  n: {kind: pager, topic: t, endpoints: [\"http://x\"]}"), "ntfy, mqtt, mattermost, email or app"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a problem naming %q, got %v", name, c.want, err)
		}
	}
	// a malformed MQTT endpoint is reported, not dereferenced
	for _, ep := range []string{"mqtt://[::1", "mqtt://h:bad", "%zz", "mqtt://a b:1"} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%q: Validate panicked: %v", ep, r)
				}
			}()
			err := parse(t, withNotify("notifiers:\n  n: {kind: mqtt, topic: t, endpoints: [\""+ep+"\"]}")).Validate()
			if err == nil || !strings.Contains(err.Error(), "notifiers.n.endpoints[0]") {
				t.Errorf("%q: %v", ep, err)
			}
		}()
	}
}

func TestOutboxAndRelaySettings(t *testing.T) {
	n := "notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\n"
	if err := parse(t, withNotify(n+"notifications:\n  relay: false\n  outbox: {alert_after: 30m, expire_after: 12h}")).Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	m := parse(t, withNotify(n+"notifications:\n  relay: false"))
	if m.Notifications.Relay == nil || *m.Notifications.Relay {
		t.Error("relay: false is read as false, and absent stays unset")
	}
	if m := parse(t, withNotify(n+"notifications:\n  dedupe: {window: 1h}")); m.Notifications.Relay != nil {
		t.Error("an absent relay is nil (the default is on)")
	}
	for name, c := range map[string]struct{ y, want string }{
		"alert too short":      {n + "notifications:\n  outbox: {alert_after: 30s}", "outbox.alert_after"},
		"expire not a time":    {n + "notifications:\n  outbox: {expire_after: tomorrow}", "outbox.expire_after"},
		"expire too long":      {n + "notifications:\n  outbox: {expire_after: 9000h}", "outbox.expire_after"},
		"alert after expire":   {n + "notifications:\n  outbox: {alert_after: 24h, expire_after: 12h}", "must be shorter than expire_after"},
		"alert equals expire":  {n + "notifications:\n  outbox: {alert_after: 2h, expire_after: 2h}", "must be shorter than expire_after"},
		"relay is a yes or no": {n + "notifications:\n  relay: sometimes", ""},
	} {
		y := withNotify(c.y)
		m, err := Parse(strings.NewReader(y))
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: the strict parser must refuse it", name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := m.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// only one of the two set: the other keeps its default and is not compared
	if err := parse(t, withNotify(n+"notifications:\n  outbox: {alert_after: 100h}")).Validate(); err != nil {
		t.Errorf("an alert time alone is fine: %v", err)
	}
}

func TestNotificationActionsPolicy(t *testing.T) {
	n := "notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"]}\n"
	if err := parse(t, withNotify(n+"notifications:\n  actions: {ops: [failover.takeover, witness.adopt, flip-back], ttl: 30m}")).Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	for name, c := range map[string]struct{ y, want string }{
		"no operations":      {"actions: {ttl: 1h}", "notifications.actions.ops"},
		"an empty list":      {"actions: {ops: []}", "notifications.actions.ops"},
		"upper case":         {"actions: {ops: [Failover]}", "not an operation name"},
		"a path":             {"actions: {ops: [\"../x\"]}", "not an operation name"},
		"a space":            {"actions: {ops: [\"a b\"]}", "not an operation name"},
		"a trailing dot":     {"actions: {ops: [\"a.\"]}", "not an operation name"},
		"twice":              {"actions: {ops: [a.b, a.b]}", "listed twice"},
		"a ttl of seconds":   {"actions: {ops: [a.b], ttl: 10s}", "notifications.actions.ttl"},
		"a ttl of a month":   {"actions: {ops: [a.b], ttl: 720h}", "notifications.actions.ttl"},
		"a ttl that is junk": {"actions: {ops: [a.b], ttl: soon}", "notifications.actions.ttl"},
	} {
		err := parse(t, withNotify(n+"notifications:\n  "+c.y)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestAnMQTTUserCanBeNamedAfterTheHost(t *testing.T) {
	mq := func(user string) string {
		return withNotify("notifiers:\n  m: {kind: mqtt, topic: a/b, endpoints: [\"mqtt://h:1883\"], user: \"" + user + "\", secret: broker-pw}")
	}
	for _, u := range []string{"failover", "hermes-{host}", "{host}", "alerts-{host}-v2"} {
		if err := parse(t, mq(u)).Validate(); err != nil {
			t.Errorf("%q should be valid: %v", u, err)
		}
	}
	for _, u := range []string{"hermes-{hos}", "hermes-{{host}}", "hermes-{host", "a b", "a:b", "x}"} {
		if err := parse(t, mq(u)).Validate(); err == nil || !strings.Contains(err.Error(), "notifiers.m.user") {
			t.Errorf("%q must be refused naming the user: %v", u, err)
		}
	}
	n := Notifier{User: "hermes-{host}"}
	if n.MQTTUser("atlas") != "hermes-atlas" || (Notifier{User: "failover"}).MQTTUser("atlas") != "failover" || (Notifier{}).MQTTUser("atlas") != "" {
		t.Error("MQTTUser")
	}
}

func TestHostKeys(t *testing.T) {
	const k1 = "ed25519:11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo="
	const k2 = "ed25519:3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c"
	withKeys := func(a, b string) string {
		y := strings.Replace(base, "a: {tailnet: 100.64.0.1, role: worker, edge: true}", "a: {tailnet: 100.64.0.1, role: worker, edge: true, keys: ["+a+"]}", 1)
		return strings.Replace(y, "b: {tailnet: 100.64.0.2, role: witness}", "b: {tailnet: 100.64.0.2, role: witness, keys: ["+b+"]}", 1)
	}
	const k3 = "ed25519:" + "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	if err := parse(t, withKeys(`"`+k1+`"`, `"`+k3+`"`)).Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	m := parse(t, withKeys(`"`+k1+`", "`+k3+`"`, ""))
	if err := m.Validate(); err != nil || len(m.HostPublicKeys("a")) != 2 || len(m.HostPublicKeys("b")) != 0 {
		t.Errorf("two keys while rotating: %v %d", err, len(m.HostPublicKeys("a")))
	}
	for name, c := range map[string]struct{ a, b, want string }{
		"not base64":         {`"` + k2 + `"`, "", "hosts.a.keys[0]"},
		"another algorithm":  {`"rsa:AAAA"`, "", "ed25519:"},
		"too short":          {`"ed25519:AAAA"`, "", "32 bytes"},
		"two hosts, one key": {`"` + k1 + `"`, `"` + k1 + `"`, "every host has its own"},
		"listed twice":       {`"` + k1 + `", "` + k1 + `"`, "", "listed twice"},
		"three keys":         {`"` + k1 + `", "` + k3 + `", "ed25519:` + "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8=" + `"`, "", "at most 2"},
	} {
		if err := parse(t, withKeys(c.a, c.b)).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestSignedReadsNeedAKeyOnEveryHostThatCopies(t *testing.T) {
	const ka = `"ed25519:11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo="`
	const kb = `"ed25519:AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="`
	y := func(aHost, bHost, mode, receive string) string {
		return `version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: worker, edge: true` + aHost + `}
  b: {tailnet: 100.64.0.2, role: witness, edge: true, promoted_marker: docker/standby/PROMOTED` + bHost + `}
failover_groups:
  g: {home: a, backups: [b]` + receive + `}
services:
  s:
    compose: docker/s
    home: a
    fallbacks: [b]
    failover: g
    data: [{path: docker/s/s.db, kind: sqlite}]
    replica: {mode: ` + mode + `, schedule: "every 5m"}
`
	}
	const req, recv = ", require_signed_reads: true", ", receive: {}"
	keys := func(k string) string { return ", keys: [" + k + "]" }
	for name, c := range map[string]struct{ y, want string }{
		"off, no keys":                        {y("", "", "on", recv), ""},
		"the owner requires, the copy signs":  {y(req, keys(kb), "on", recv), ""},
		"the owner requires, no key":          {y(req, "", "on", recv), "hosts.a.require_signed_reads: b keeps a copy of s and has no keys"},
		"a replica that is off":               {y(req, "", `"off"`, recv), ""},
		"the backup requires, the home signs": {y(keys(ka), req, "on", recv), ""},
		"the backup requires, no key":         {y("", req, "on", recv), "hosts.b.require_signed_reads: a is the home of group g and has no keys"},
		"a group that is never received":      {y("", req, "on", ""), ""},
		"both":                                {y(req+keys(ka), req+keys(kb), "on", recv), ""},
	} {
		m := parse(t, c.y)
		err := m.Validate()
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if m := parse(t, y(req, keys(kb), "on", recv)); !m.Hosts["a"].RequireSignedReads || m.Hosts["b"].RequireSignedReads {
		t.Error("the switch is a host's own, and off unless it is set")
	}
}

func TestMattermostButtonsNeedTheirServerAndWhoMayPress(t *testing.T) {
	const uid, uid2 = "abcdefghijklmnopqrstuvwxyz", "0123456789abcdefghijklmnop"
	mm := func(extra string) string {
		return withNotify("notifiers:\n  mm: {kind: mattermost, endpoints: [\"https://c\"], secret: h" + extra + "}")
	}
	m := parse(t, mm(", server: b, users: {"+uid+": rootiest}"))
	if err := m.Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	if !m.Notifiers["mm"].MattermostButtons() || parse(t, mm("")).Notifiers["mm"].MattermostButtons() {
		t.Error("buttons with a server and users; links without")
	}
	for name, n := range map[string]Notifier{
		"users, no server": {Kind: NotifierMattermost, Users: map[string]string{uid: "r"}},
		"server, no users": {Kind: NotifierMattermost, Server: "b"},
		"not mattermost":   {Kind: NotifierNtfy, Server: "b", Users: map[string]string{uid: "r"}},
	} {
		if n.MattermostButtons() {
			t.Errorf("%s: no buttons", name)
		}
	}
	if name, ok := m.MattermostPresser("b", uid); !ok || name != "rootiest" {
		t.Errorf("a listed user pressing on the Mattermost host: %q %v", name, ok)
	}
	for who, c := range map[string][2]string{"another host": {"a", uid}, "an unlisted user": {"b", uid2}, "no user": {"b", ""}} {
		if _, ok := m.MattermostPresser(c[0], c[1]); ok {
			t.Errorf("%s may not press", who)
		}
	}
	for name, c := range map[string]struct{ y, want string }{
		"server not a host":    {mm(", server: zz, users: {" + uid + ": r}"), "notifiers.mm.server"},
		"users without server": {mm(", users: {" + uid + ": r}"), "need both server"},
		"server without users": {mm(", server: b"), "need both server"},
		"not a user id":        {mm(", server: b, users: {rootiest: r}"), "not a Mattermost user id"},
		"a user without name":  {mm(", server: b, users: {" + uid + ": \"\"}"), "needs a name"},
		"server on ntfy":       {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"], server: b}"), "belong on a mattermost notifier"},
		"users on mqtt":        {withNotify("notifiers:\n  n: {kind: mqtt, topic: t, endpoints: [\"mqtt://h:1\"], users: {" + uid + ": r}}"), "belong on a mattermost notifier"},
	} {
		if err := parse(t, c.y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a problem naming %q, got %v", name, c.want, err)
		}
	}
}

func TestRouteStepsAreANameOrAFallbackGroup(t *testing.T) {
	y := withNotify(`notifiers:
  a: {kind: ntfy, topic: t, endpoints: ["http://a"]}
  b: {kind: ntfy, topic: t, endpoints: ["http://b"]}
  c: {kind: ntfy, topic: t, endpoints: ["http://c"]}
notifications:
  routes:
    digest: {notifiers: [[a, b], c], deliver: all}`)
	m := parse(t, y)
	if err := m.Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	r := m.Notifications.Routes["digest"]
	if len(r.Notifiers) != 2 || strings.Join(r.Notifiers[0], ",") != "a,b" || strings.Join(r.Notifiers[1], ",") != "c" || strings.Join(r.NotifierIDs(), ",") != "a,b,c" {
		t.Fatalf("steps: %+v", r.Notifiers)
	}
	for name, c := range map[string]struct{ y, want string }{
		"twice across groups": {strings.Replace(y, "[[a, b], c]", "[[a, b], a]", 1), "listed twice"},
		"empty group":         {strings.Replace(y, "[[a, b], c]", "[[], c]", 1), "empty fallback group"},
		"unknown in a group":  {strings.Replace(y, "[[a, b], c]", "[[a, ghost], c]", 1), "unknown notifier \"ghost\""},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a problem naming %q, got %v", name, c.want, err)
		}
	}
}

func TestEmailNotifier(t *testing.T) {
	good := `notifiers:
  mail: {kind: email, endpoints: ["smtps://mx.example.org:465", "smtp://mx2.example.org:587"], user: noreply@example.org, secret: mail-password, from: "Rootiest Hermes <noreply@example.org>", to: [a@example.org, "B <b@example.net>"]}`
	if err := parse(t, withNotify(good)).Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	swap := func(from, to string) string { return withNotify(strings.Replace(good, from, to, 1)) }
	for name, c := range map[string]struct{ y, want string }{
		"plain smtp port 25 url with path": {swap("smtp://mx2.example.org:587", "smtp://mx2.example.org:587/x"), "nothing after host:port"},
		"http endpoint":                    {swap("smtps://mx.example.org:465", "https://mx.example.org"), "needs smtps://host:port"},
		"no port":                          {swap("smtps://mx.example.org:465", "smtps://mx.example.org"), "needs a host and a port"},
		"credentials in the url":           {swap("smtps://mx.example.org:465", "smtps://u:p@mx.example.org:465"), "credentials"},
		"user without secret":              {swap(", secret: mail-password", ""), "needs both user and secret"},
		"bad from":                         {swap(`"Rootiest Hermes <noreply@example.org>"`, "nobody"), "notifiers.mail.from"},
		"no recipients":                    {swap(`[a@example.org, "B <b@example.net>"]`, "[]"), "at least one recipient"},
		"bad recipient":                    {swap(`[a@example.org, "B <b@example.net>"]`, "[a@example.org, nope]"), "notifiers.mail.to[1]"},
		"recipient twice":                  {swap(`[a@example.org, "B <b@example.net>"]`, "[a@example.org, A@example.org]"), "listed twice"},
		"topic on email":                   {swap("kind: email,", "kind: email, topic: t,"), "not a topic"},
		"payload on email":                 {swap("kind: email,", "kind: email, payload: json,"), "belongs on an mqtt notifier"},
		"to on ntfy":                       {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"], to: [a@example.org]}"), "belongs on an email or app notifier"},
		"from on mattermost":               {withNotify("notifiers:\n  n: {kind: mattermost, endpoints: [\"https://c\"], secret: hook, from: a@example.org}"), "belongs on an email notifier"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a problem naming %q, got %v", name, c.want, err)
		}
	}
}

func TestMattermostChannel(t *testing.T) {
	good := withNotify(`notifiers:
  alerts: {kind: mattermost, endpoints: ["https://chat.example.org"], secret: mm-bot, channel: rootiest/service-alerts}
  digest: {kind: mattermost, endpoints: ["https://chat.example.org"], secret: mm-bot, channel: abcdefghijklmnopqrstuvwxyz}`)
	if err := parse(t, good).Validate(); err != nil {
		t.Fatalf("should be valid: %v", err)
	}
	for name, c := range map[string]struct{ y, want string }{
		"bare name":       {strings.Replace(good, "rootiest/service-alerts", "service-alerts", 1), "notifiers.alerts.channel"},
		"capitals":        {strings.Replace(good, "rootiest/service-alerts", "Rootiest/Service", 1), "notifiers.alerts.channel"},
		"path traversal":  {strings.Replace(good, "rootiest/service-alerts", "rootiest/../x", 1), "notifiers.alerts.channel"},
		"channel on ntfy": {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"], channel: a/b}"), "belongs on a mattermost notifier"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a problem naming %q, got %v", name, c.want, err)
		}
	}
}

func TestAppNotifier(t *testing.T) {
	const page = "status_page: {hosts: [a, b], secret: status-messages}\n"
	with := func(n, extra string) string { return withNotify(page + "notifiers:\n  app: " + n + "\n" + extra) }
	for _, y := range []string{
		with("{kind: app, to: [admins]}", ""),
		with("{kind: app, to: [admins, home_access]}", "notifications:\n  routes:\n    deploy-app: {notifiers: [app]}"),
		with("{kind: app, to: [public]}", ""),
		with("{kind: app, to: [signed-in]}\n  family: {kind: app, to: [family]}", "notifications:\n  routes:\n    one: {notifiers: [app]}\n    two: {notifiers: [family]}"),
	} {
		if err := parse(t, y).Validate(); err != nil {
			t.Errorf("%s: %v", y, err)
		}
	}
	for name, c := range map[string]struct{ y, want string }{
		"no status page":       {withNotify("notifiers:\n  app: {kind: app, to: [admins]}"), "the manifest has none"},
		"no audience":          {with("{kind: app}", ""), "notifiers.app.to"},
		"an empty audience":    {with("{kind: app, to: [\"\"]}", ""), "notifiers.app.to[0]"},
		"a list in one":        {with("{kind: app, to: [\"admins, family\"]}", ""), "notifiers.app.to[0]"},
		"twice":                {with("{kind: app, to: [admins, Admins]}", ""), "listed twice"},
		"public and a group":   {with("{kind: app, to: [admins, public]}", ""), "stands alone"},
		"signed-in and more":   {with("{kind: app, to: [signed-in, admins]}", ""), "stands alone"},
		"endpoints":            {with("{kind: app, to: [admins], endpoints: [\"http://x\"]}", ""), "notifiers.app.endpoints"},
		"a secret":             {with("{kind: app, to: [admins], secret: other}", ""), "notifiers.app.secret"},
		"a topic":              {with("{kind: app, to: [admins], topic: t}", ""), "notifiers.app.topic"},
		"a user":               {with("{kind: app, to: [admins], user: u}", ""), "notifiers.app.user"},
		"a sender":             {with("{kind: app, to: [admins], from: a@example.org}", ""), "notifiers.app.from"},
		"a payload":            {with("{kind: app, to: [admins], payload: json}", ""), "notifiers.app.payload"},
		"a server":             {with("{kind: app, to: [admins], server: a}", ""), "server and users belong"},
		"users":                {with("{kind: app, to: [admins], users: {abcdefghijklmnopqrstuvwxyz: r}}", ""), "server and users belong"},
		"a channel":            {with("{kind: app, to: [admins], channel: t/c}", ""), "notifiers.app.channel"},
		"two in one route":     {with("{kind: app, to: [admins]}\n  family: {kind: app, to: [family]}", "notifications:\n  routes:\n    warn: {notifiers: [app, family], deliver: all}"), "a page takes a message once"},
		"an audience for ntfy": {withNotify("notifiers:\n  n: {kind: ntfy, topic: t, endpoints: [\"http://x\"], to: [admins]}"), "belongs on an email or app notifier"},
		"an unknown kind":      {withNotify("notifiers:\n  n: {kind: pager, endpoints: [\"http://x\"]}"), "email or app"},
	} {
		if err := parse(t, c.y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want a problem naming %q, got %v", name, c.want, err)
		}
	}
}
