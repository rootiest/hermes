// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"slices"
	"strings"
	"testing"
)

const base = `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: worker, edge: true}
  b: {tailnet: 100.64.0.2, role: witness}
  h: {tailnet: 100.64.0.9, role: standalone}
services:
  svc:
    compose: docker/svc
    home: a
    fallbacks: [b]
`

func parse(t *testing.T, y string) *Manifest {
	t.Helper()
	m, err := Parse(strings.NewReader(y))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return m
}

func TestExampleIsValid(t *testing.T) {
	m, err := Load("../../docs/examples/manifest.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("the example manifest must stay valid: %v", err)
	}
}

func TestBaseIsValid(t *testing.T) {
	if err := parse(t, base).Validate(); err != nil {
		t.Fatalf("base manifest: %v", err)
	}
}

func TestValidateProblems(t *testing.T) {
	tests := []struct {
		name string
		edit func(string) string
		want string
	}{
		{"wrong version", func(s string) string { return strings.Replace(s, "version: 1", "version: 2", 1) }, "version: must be 1"},
		{"bad role", func(s string) string { return strings.Replace(s, "role: worker", "role: boss", 1) }, "hosts.a.role"},
		{"no witness", func(s string) string { return strings.Replace(s, "role: witness", "role: worker", 1) }, "exactly one host must have role witness, found 0"},
		{"two witnesses", func(s string) string { return strings.Replace(s, "role: worker", "role: witness", 1) }, "found 2"},
		{"bad tailnet address", func(s string) string { return strings.Replace(s, "100.64.0.1", "not-an-ip", 1) }, "hosts.a.tailnet"},
		{"standalone edge", func(s string) string {
			return strings.Replace(s, "h: {tailnet: 100.64.0.9, role: standalone}", "h: {tailnet: 100.64.0.9, role: standalone, edge: true}", 1)
		}, "standalone host cannot be an edge"},
		{"unknown home", func(s string) string { return strings.Replace(s, "home: a", "home: zz", 1) }, `unknown host "zz"`},
		{"home in fallbacks", func(s string) string { return strings.Replace(s, "fallbacks: [b]", "fallbacks: [a]", 1) }, "is the home host"},
		{"duplicate fallback", func(s string) string { return strings.Replace(s, "fallbacks: [b]", "fallbacks: [b, b]", 1) }, "listed twice"},
		{"standalone fallback", func(s string) string { return strings.Replace(s, "fallbacks: [b]", "fallbacks: [h]", 1) }, "standalone and cannot take over"},
		{"no placement", func(s string) string { return strings.Replace(s, "    home: a\n    fallbacks: [b]\n", "", 1) }, "set home"},
		{"home and live", func(s string) string { return strings.Replace(s, "home: a", "home: a\n    live: [a, b]", 1) }, "either home or live"},
		{"unclean absolute compose", func(s string) string { return strings.Replace(s, "docker/svc", "/srv/../svc", 1) }, "must be a clean path"},
		{"compose escapes home", func(s string) string { return strings.Replace(s, "docker/svc", "../svc", 1) }, "clean path inside the home"},
		{"bad public port", func(s string) string { return s + "    public_ports: [0]\n" }, "public_ports"},
		{"compose_on unknown host", func(s string) string { return s + "    compose_on: {zz: docker/x}\n" }, "compose_on"},
		{"compose_on escapes home", func(s string) string { return s + "    compose_on: {a: ../x}\n" }, "compose_on.a"},
		{"bad logo", func(s string) string { return s + "    logo: Rootiest Status.svg\n" }, "services.svc.logo"},
		{"bad icon role", func(s string) string { return s + "    icons: {Bad_Role: icon-ok}\n" }, "role must match"},
		{"bad icon name", func(s string) string { return s + "    icons: {ok: ../icon-ok}\n" }, "services.svc.icons.ok"},
		{"bad criticality", func(s string) string { return s + "    criticality: urgent\n" }, "criticality"},
		{"negative budget", func(s string) string { return s + "    budget: {ram_mb: -1}\n" }, "budget"},
		{"health both", func(s string) string { return s + "    health: {http: \"http://{host}/\", tcp: \"{host}:1\"}\n" }, "http or tcp, not both"},
		{"health not a url", func(s string) string { return s + "    health: {http: \"ftp://{host}/\"}\n" }, "not an http(s) URL"},
		{"health bad tcp", func(s string) string { return s + "    health: {tcp: \"{host}\"}\n" }, "not host:port"},
		{"data kind", func(s string) string { return s + "    data: [{path: x, kind: magic}]\n" }, "data[0].kind"},
		{"data none with path", func(s string) string { return s + "    data: [{path: x, kind: none}]\n" }, "empty for kind none"},
		{"exclude on sqlite", func(s string) string { return s + "    data: [{path: x, kind: sqlite, exclude: [y]}]\n" }, "only valid for kind files"},
		{"interval too short", func(s string) string { return s + "    data: [{path: x, kind: sqlite, interval: 10s}]\n" }, "at least 1m"},
		{"bad hostname", func(s string) string { return s + "    edge: {hostnames: [Not_A_Name]}\n" }, "not a lowercase DNS name"},
		{"empty edge hostnames", func(s string) string { return s + "    edge: {hostnames: []}\n" }, "at least one hostname"},
		{"empty version lock", func(s string) string { return s + "    version_lock: {image: \"\"}\n" }, "version_lock.image"},
		{"changelog not a url", func(s string) string { return s + "    changelog: \"docs/{version}\"\n" }, "changelog: must be an http(s) URL"},
		{"upstream not a repository", func(s string) string { return s + "    upstream: {default: example.org/x}\n" }, "upstream: must be a repository"},
		{"accepted advisory not an ID", func(s string) string { return s + "    accepted_advisories: {CVE-2026-1: no fix}\n" }, "accepted_advisories: must be a GitHub advisory's ID"},
		{"accepted advisory without a reason", func(s string) string { return s + "    accepted_advisories: {GHSA-66m4-5jjr-2rg5: \"\"}\n" }, "GHSA-66m4-5jjr-2rg5: must say why"},
		{"bad update range", func(s string) string { return s + "    update: major\n" }, "must be patch, minor or none"},
		{"update range with a lock", func(s string) string { return s + "    update: minor\n    version_lock: {image: \"x:1\"}\n" }, "would move the version that version_lock pins"},
		{"bad compose update range", func(s string) string { return s + "    update: {default: patch, postgres: major}\n" }, "services.svc.update.postgres: must be patch, minor or none"},
		{"compose update range with a lock", func(s string) string {
			return s + "    update: {postgres: minor}\n    version_lock: {image: \"x:1\"}\n"
		}, "update.postgres: minor would move"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := parse(t, tc.edit(base)).Validate()
			if err == nil {
				t.Fatalf("expected a problem containing %q, got none", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestUpdateRanges(t *testing.T) {
	for _, r := range []string{"patch", "minor", "none"} {
		if err := parse(t, base+"    update: "+r+"\n").Validate(); err != nil {
			t.Errorf("update: %s: %v", r, err)
		}
	}
	if err := parse(t, base+"    update: none\n    version_lock: {image: \"x:1\"}\n").Validate(); err != nil {
		t.Errorf("update: none beside a lock: %v", err)
	}
	// a range per compose service, with a default for the rest
	m := parse(t, base+"    update: {default: patch, postgres: minor}\n")
	if err := m.Validate(); err != nil {
		t.Fatalf("a map: %v", err)
	}
	u := m.Services["svc"].Update
	if u.For("postgres") != "minor" || u.For("app") != "patch" || u.IsZero() {
		t.Errorf("per compose service: %+v", u)
	}
	u = parse(t, base+"    update: {postgres: minor}\n").Services["svc"].Update
	if u.For("postgres") != "minor" || u.For("app") != "" {
		t.Errorf("no default: the rest has no range: %+v", u)
	}
	if u := parse(t, base+"    update: minor\n").Services["svc"].Update; u.For("anything") != "minor" {
		t.Errorf("a plain range is every compose service's: %+v", u)
	}
	if u := parse(t, base).Services["svc"].Update; !u.IsZero() || u.For("x") != "" {
		t.Errorf("unset: %+v", u)
	}
	if err := parse(t, base+"    update: {default: none, postgres: none}\n    version_lock: {image: \"x:1\"}\n").Validate(); err != nil {
		t.Errorf("none everywhere beside a lock: %v", err)
	}
	if _, err := Parse(strings.NewReader(base + "    update: [patch]\n")); err == nil || !strings.Contains(err.Error(), "a range (patch, minor, none) or a map") {
		t.Errorf("a list: %v", err)
	}
}

func TestUpdateArchive(t *testing.T) {
	data := "    data:\n      - {path: docker/svc/data/app.db, kind: sqlite}\n      - {path: docker/svc/data, kind: files, exclude: [\"app.db*\", cache]}\n"
	m := parse(t, base+data+"    update: {default: minor, archive: [docker/svc/data/app.db, docker/svc/data/conf]}\n")
	if err := m.Validate(); err != nil {
		t.Fatalf("an archive list: %v", err)
	}
	u := m.Services["svc"].Update
	if u.Default != "minor" || len(u.ByCompose) != 0 || !slices.Equal(u.Archive, []string{"docker/svc/data/app.db", "docker/svc/data/conf"}) {
		t.Errorf("archive is not a compose service: %+v", u)
	}
	if u.For("archive") != "minor" {
		t.Errorf("a compose service named archive takes the default: %q", u.For("archive"))
	}
	// the archive alone: no range, the tag is kept
	if u := parse(t, base+data+"    update: {archive: [docker/svc/data]}\n").Services["svc"].Update; !u.IsZero() || len(u.Archive) != 1 {
		t.Errorf("an archive without a range: %+v", u)
	}
	if u := parse(t, base+data+"    update: minor\n").Services["svc"].Update; u.Archive != nil {
		t.Errorf("unset: %+v", u.Archive)
	}
	for _, c := range []struct{ update, want string }{
		{"{archive: []}", "must name at least one path"},
		{"{archive: [/srv/x]}", "must be relative"},
		{"{archive: [docker/svc/../x]}", "clean path"},
		{"{archive: [docker/other, docker/svc/data/app.db]}", "docker/other is in none of the service's data entries"},
		{"{archive: [docker/svc/data/conf]}", "leaves out the database docker/svc/data/app.db"},
	} {
		err := parse(t, base+data+"    update: "+c.update+"\n").Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("update: %s: want %q, got %v", c.update, c.want, err)
		}
	}
	for _, y := range []string{"{archive: docker/svc/data}", "{default: [minor]}"} {
		if _, err := Parse(strings.NewReader(base + data + "    update: " + y + "\n")); err == nil {
			t.Errorf("update: %s must be refused", y)
		}
	}
}

func TestDuplicateHostnameAcrossServices(t *testing.T) {
	y := base + "    edge: {hostnames: [x.example.com]}\n  other:\n    compose: docker/other\n    home: a\n    edge: {hostnames: [x.example.com]}\n"
	err := parse(t, y).Validate()
	if err == nil || !strings.Contains(err.Error(), "already served by") {
		t.Fatalf("want a duplicate hostname problem, got %v", err)
	}
}

func TestReportsEveryProblemSorted(t *testing.T) {
	y := strings.Replace(strings.Replace(base, "home: a", "home: zz", 1), "role: witness", "role: boss", 1)
	err := parse(t, y).Validate()
	p, ok := err.(Problems)
	if !ok || len(p) < 2 {
		t.Fatalf("want several problems, got %v", err)
	}
	for i := 1; i < len(p); i++ {
		if p[i-1] > p[i] {
			t.Errorf("problems are not sorted: %q before %q", p[i-1], p[i])
		}
	}
}

func TestParseRejectsUnknownFieldsAndEmpty(t *testing.T) {
	if _, err := Parse(strings.NewReader(base + "    typo_field: 1\n")); err == nil {
		t.Error("an unknown field must be rejected")
	}
	if _, err := Parse(strings.NewReader("")); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("an empty manifest must be rejected, got %v", err)
	}
	for name, y := range map[string]string{
		"second YAML document":       base + "---\nextra: 1\n",
		"trailing document marker":   base + "---\n",
		"broken YAML after document": base + "---\n:\n",
	} {
		if _, err := Parse(strings.NewReader(y)); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
	if _, err := Parse(strings.NewReader("---\n" + base)); err != nil {
		t.Errorf("a single document with a leading --- must be accepted: %v", err)
	}
}

func TestHostAddressesAndRelPathDotDot(t *testing.T) {
	for name, y := range map[string]string{
		"duplicate host tailnet":      strings.Replace(base, "100.64.0.2", "100.64.0.1", 1),
		"duplicate host public":       strings.Replace(strings.Replace(base, "role: worker", "role: worker, public: 192.0.2.1", 1), "role: witness", "role: witness, public: 192.0.2.1", 1),
		"device shares host tailnet":  base + "devices:\n  laptop: {tailnet: 100.64.0.1}\n",
		"duplicate device tailnet":    base + "devices:\n  one: {tailnet: 100.64.0.50}\n  two: {tailnet: 100.64.0.50}\n",
		"private IPv4 as tailnet":     strings.Replace(base, "100.64.0.1", "192.168.1.1", 1),
		"public IPv4 as tailnet":      strings.Replace(base, "100.64.0.1", "203.0.113.1", 1),
		"loopback as tailnet":         strings.Replace(base, "100.64.0.1", "127.0.0.1", 1),
		"non-tailnet IPv6 as tailnet": strings.Replace(base, "100.64.0.1", "2001:db8::1", 1),
		"device outside tailnet":      base + "devices:\n  laptop: {tailnet: 192.168.1.50}\n",
		"compose is dot-dot":          strings.Replace(base, "docker/svc", "..", 1),
		"data path is dot-dot":        base + "    data: [{path: .., kind: files}]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := parse(t, y).Validate(); err == nil {
				t.Errorf("%s must be rejected", name)
			}
		})
	}
	if err := parse(t, strings.Replace(base, "100.64.0.1", "fd7a:115c:a1e0::1", 1)).Validate(); err != nil {
		t.Errorf("Tailscale IPv6 range is valid for tailnet: %v", err)
	}
}

func TestComposeDir(t *testing.T) {
	m := parse(t, base+"    compose_on: {b: docks/svc}\n")
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	s := m.Services["svc"]
	if got := s.ComposeDir("a"); got != "docker/svc" {
		t.Errorf("default dir = %q", got)
	}
	if got := s.ComposeDir("b"); got != "docks/svc" {
		t.Errorf("override dir = %q", got)
	}
}

func TestAbsoluteComposeDirIsAllowed(t *testing.T) {
	m := parse(t, strings.Replace(base, "docker/svc", "/var/lib/portainer/compose/15", 1))
	if err := m.Validate(); err != nil {
		t.Fatalf("an absolute, clean Compose directory is allowed: %v", err)
	}
}

func TestDevices(t *testing.T) {
	ok := parse(t, base+"devices:\n  laptop: {tailnet: 100.64.0.50}\n")
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid device: %v", err)
	}
	for name, y := range map[string]string{
		"bad address":     base + "devices:\n  laptop: {tailnet: nope}\n",
		"clashes a host":  base + "devices:\n  a: {tailnet: 100.64.0.50}\n",
		"bad device name": base + "devices:\n  Laptop: {tailnet: 100.64.0.50}\n",
	} {
		if err := parse(t, y).Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestLogoAndLint(t *testing.T) {
	m := parse(t, base+"    logo: rootiest-status\n    icons: {ok: icon-ok, warn: icon-warn}\n")
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if notes := m.Lint(); len(notes) != 0 {
		t.Errorf("a service with a logo needs no note: %v", notes)
	}
	none := parse(t, base+"    logo: none\n")
	if err := none.Validate(); err != nil || len(none.Lint()) != 0 {
		t.Errorf("logo: none is a decision: %v / %v", err, none.Lint())
	}
	unset := parse(t, base)
	if notes := unset.Lint(); len(notes) != 1 || !strings.Contains(notes[0], "services.svc.logo") {
		t.Errorf("a service with no logo field gets a note: %v", notes)
	}
}

func TestAccess(t *testing.T) {
	ok := parse(t, base+"access:\n  tag: tag:hermes\n  owner: me@example.com\n  device_tags: [tag:server]\n")
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid access: %v", err)
	}
	for name, y := range map[string]string{
		"tag without the prefix":          base + "access:\n  tag: hestia\n  owner: me@example.com\n",
		"uppercase tag":                   base + "access:\n  tag: tag:Servers\n  owner: me@example.com\n",
		"owner is not a login":            base + "access:\n  tag: tag:s\n  owner: me\n",
		"empty access":                    base + "access: {}\n",
		"a device tag without the prefix": base + "access:\n  tag: tag:s\n  owner: me@example.com\n  device_tags: [server]\n",
		"the hosts' tag as a device tag":  base + "access:\n  tag: tag:s\n  owner: me@example.com\n  device_tags: [tag:s]\n",
		"a device tag twice":              base + "access:\n  tag: tag:s\n  owner: me@example.com\n  device_tags: [tag:d, tag:d]\n",
	} {
		if err := parse(t, y).Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestHeartbeatFields(t *testing.T) {
	ok := parse(t, `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness, heartbeat_port: 8098, promoted_marker: docker/failover/PROMOTED-REV, maintenance_pages: docker/caddy/errors/maintenance, units: [act_runner, "docker.service"]}
  b: {tailnet: 100.64.0.2, role: worker}
services:
  hub: {compose: docker/hub, live: [a, b], standby_containers: {a: [hub-support]}, paused_when_promoted: true, watch: ignore}
`)
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid heartbeat fields: %v", err)
	}
	for name, edit := range map[string]func(string) string{
		"port collides with the API": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, heartbeat_port: 8421", 1)
		},
		"port out of range": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, heartbeat_port: 70000", 1)
		},
		"unclean marker": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, promoted_marker: ../x", 1)
		},
		"unclean maintenance pages": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, maintenance_pages: docker/../../x", 1)
		},
		"bad unit":                  func(s string) string { return strings.Replace(s, "role: worker", "role: worker, units: [\"a b\"]", 1) },
		"bad watch":                 func(s string) string { return s + "    watch: always\n" },
		"standby host unknown":      func(s string) string { return s + "    standby_containers: {zz: [x]}\n" },
		"standby name with a space": func(s string) string { return s + "    standby_containers: {a: [\"x y\"]}\n" },
	} {
		if err := parse(t, edit(base)).Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestBackupsAndRunnerDB(t *testing.T) {
	const bk = `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness, backups: [{id: git, report: docker/restic/stage/reports/git.json, service: svc, paths: [docker/svc/data]}, {id: hist, report: r/hist.json, service: svc, stays: true}, {id: orphan, report: /abs/report.json}]}
  b: {tailnet: 100.64.0.2, role: worker, backup_reports: docker/restic/stage/reports}
services:
  svc: {compose: docker/svc, home: a, runner_db: docker/svc/data/gitea.db}
`
	if err := parse(t, bk).Validate(); err != nil {
		t.Fatalf("valid backups: %v", err)
	}
	for name, edit := range map[string]func(string) string{
		"duplicate id across hosts": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, backups: [{id: git, report: x/y.json}]", 1)
		},
		"bad id": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, backups: [{id: Bad_ID, report: x/y.json}]", 1)
		},
		"unclean report": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, backups: [{id: x, report: ../y.json}]", 1)
		},
		"unknown service": func(s string) string {
			return strings.Replace(s, "role: worker", "role: worker, backups: [{id: x, report: y/z.json, service: nope}]", 1)
		},
		"bad runner_db": func(s string) string { return strings.Replace(s, "docker/svc/data/gitea.db", "../gitea.db", 1) },
		"unclean paths": func(s string) string { return strings.Replace(s, "paths: [docker/svc/data]", "paths: [../data]", 1) },
		"stays without a service": func(s string) string {
			return strings.Replace(s, "report: /abs/report.json}", "report: /abs/report.json, stays: true}", 1)
		},
		"unclean backup_reports": func(s string) string {
			return strings.Replace(s, "backup_reports: docker/restic/stage/reports", "backup_reports: ../r", 1)
		},
	} {
		if err := parse(t, edit(bk)).Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestBackupJob(t *testing.T) {
	const bj = `
version: 1
hosts:
  a:
    tailnet: 100.64.0.1
    role: witness
    backup_job:
      paths: [docker, {path: /var/lib/docker/volumes/caddy_data/_data, ro: true}, /var/lib/homeassistant]
      excludes: [docker/restic, "/home/x/docker/obsidian/.config/**/Code Cache", "*.log"]
    backups:
      - {id: vault, report: docker/restic/stage/reports/vault.json, service: vw, paths: [docker/vaultwarden]}
      - {id: home, report: docker/restic/stage/reports/home.json, paths: [/var/lib]}
      - {id: wakapi, report: docker/restic/stage/reports/wakapi.json, service: wakapi, paths: [docker/wakapi], dumps: [wakapi-db.sql]}
  b: {tailnet: 100.64.0.2, role: worker}
failover_groups:
  g: {home: a, backups: [b], marker: docker/failover/PROMOTED-G}
services:
  vw: {compose: docker/vaultwarden, home: a, fallbacks: [b], failover: g}
  wakapi: {compose: docker/wakapi, home: a, failover: none}
`
	m := parse(t, bj)
	if err := m.Validate(); err != nil {
		t.Fatalf("valid backup_job: %v", err)
	}
	if got := m.Hosts["a"].BackupJob.Paths; len(got) != 3 || got[0] != (JobPath{Path: "docker"}) || !got[1].RO || got[2].RO {
		t.Errorf("a plain path and {path, ro} both read: %+v", got)
	}
	for name, edit := range map[string]func(string) string{
		"a backup without paths": func(s string) string { return strings.Replace(s, ", paths: [docker/vaultwarden]", "", 1) },
		"paths outside the job": func(s string) string {
			return strings.Replace(s, "paths: [docker/vaultwarden]", "paths: [srv/vaultwarden]", 1)
		},
		"absolute vs relative": func(s string) string {
			return strings.Replace(s, "paths: [docker/vaultwarden]", "paths: [/home/x/docker/vaultwarden]", 1)
		},
		"a dump with a slash": func(s string) string {
			return strings.Replace(s, "dumps: [wakapi-db.sql]", "dumps: [x/wakapi-db.sql]", 1)
		},
		"a dump listed twice": func(s string) string { return strings.Replace(s, "dumps: [wakapi-db.sql]", "dumps: [a.sql, a.sql]", 1) },
		"no job paths": func(s string) string {
			return strings.Replace(s, "paths: [docker, {path: /var/lib/docker/volumes/caddy_data/_data, ro: true}, /var/lib/homeassistant]", "paths: []", 1)
		},
		"a job path listed twice": func(s string) string { return strings.Replace(s, "paths: [docker,", "paths: [docker, docker,", 1) },
		"a job path with a colon": func(s string) string { return strings.Replace(s, "paths: [docker,", "paths: [docker, \"x:y\",", 1) },
		"an unclean job path":     func(s string) string { return strings.Replace(s, "paths: [docker,", "paths: [../docker,", 1) },
		"an empty exclude":        func(s string) string { return strings.Replace(s, `"*.log"]`, `"*.log", ""]`, 1) },
		"stays without a service": func(s string) string {
			return strings.Replace(s, "paths: [/var/lib]}", "paths: [/var/lib], stays: true}", 1)
		},
		"moving, elsewhere on a backup": func(s string) string {
			return strings.Replace(s, "vw: {compose: docker/vaultwarden,", "vw: {compose: docker/vaultwarden, compose_on: {b: docker/vw2},", 1)
		},
	} {
		if err := parse(t, edit(bj)).Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
	// a host without backup_job keeps the old rules: paths optional
	if err := parse(t, strings.Replace(bj, "    backup_job:\n      paths: [docker, {path: /var/lib/docker/volumes/caddy_data/_data, ro: true}, /var/lib/homeassistant]\n      excludes: [docker/restic, \"/home/x/docker/obsidian/.config/**/Code Cache\", \"*.log\"]\n", "", 1)).Validate(); err != nil {
		t.Errorf("without backup_job the backups are as before: %v", err)
	}
	for name, badPath := range map[string]string{
		"unknown key in backup_job.paths":   "{path: /var/lib/docker/volumes/caddy_data/_data, r0: true}",
		"duplicate key in backup_job.paths": "{path: docker, ro: true, ro: false}",
		"non-mapping in backup_job.paths":   "[docker]",
	} {
		y := strings.Replace(bj, "{path: /var/lib/docker/volumes/caddy_data/_data, ro: true}", badPath, 1)
		if _, err := Parse(strings.NewReader(y)); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
	if err := parse(t, strings.Replace(bj, "paths: [docker,", "paths: [..,", 1)).Validate(); err == nil {
		t.Error("backup_job.paths containing '..' must be rejected")
	}
}

func TestChecks(t *testing.T) {
	const ck = `
version: 1
hosts:
  a: {tailnet: 100.64.0.1, role: witness, checks: {ma-zigbee: {kind: z2m, target: app_z2m}, ma-thread: {kind: otbr, target: "http://127.0.0.1:8081"}, ma-matter: {kind: matter, target: "app_matter:5580"}, mqtt: {kind: mqtt, target: "127.0.0.1:1883"}, ma-bluetooth: {kind: bluetooth, target: "http://127.0.0.1:8123"}, ma-devices: {kind: devices, target: "http://127.0.0.1:8124"}}}
services:
  svc: {compose: docker/svc, home: a}
`
	if err := parse(t, ck).Validate(); err != nil {
		t.Fatalf("valid checks: %v", err)
	}
	for name, edit := range map[string]func(string) string{
		"unknown kind":        func(s string) string { return strings.Replace(s, "kind: z2m", "kind: ping", 1) },
		"z2m with a port":     func(s string) string { return strings.Replace(s, "target: app_z2m", "target: app_z2m:80", 1) },
		"otbr not a URL":      func(s string) string { return strings.Replace(s, "http://127.0.0.1:8081", "127.0.0.1:8081", 1) },
		"matter no port":      func(s string) string { return strings.Replace(s, "app_matter:5580", "app_matter", 1) },
		"matter port range":   func(s string) string { return strings.Replace(s, "app_matter:5580", "app_matter:70000", 1) },
		"mqtt no port":        func(s string) string { return strings.Replace(s, "127.0.0.1:1883", "127.0.0.1", 1) },
		"mqtt no host":        func(s string) string { return strings.Replace(s, "127.0.0.1:1883", ":1883", 1) },
		"mqtt port range":     func(s string) string { return strings.Replace(s, "127.0.0.1:1883", "127.0.0.1:0", 1) },
		"bluetooth not a URL": func(s string) string { return strings.Replace(s, "http://127.0.0.1:8123", "127.0.0.1:8123", 1) },
		"bluetooth with a password": func(s string) string {
			return strings.Replace(s, "http://127.0.0.1:8123", "http://a:b@127.0.0.1:8123", 1)
		},
		"devices not a URL":   func(s string) string { return strings.Replace(s, "http://127.0.0.1:8124", "127.0.0.1:8124", 1) },
		"supervisor off haos": func(s string) string { return strings.Replace(s, "http://127.0.0.1:8123", "supervisor", 1) },
		"bad id":              func(s string) string { return strings.Replace(s, "ma-zigbee:", "Ma_Zigbee:", 1) },
	} {
		if err := parse(t, edit(ck)).Validate(); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestMaintenance(t *testing.T) {
	with := func(task string) string {
		return strings.Replace(base, "b: {tailnet: 100.64.0.2, role: witness}",
			"b: {tailnet: 100.64.0.2, role: witness, maintenance: {selftest: "+task+"}}", 1)
	}
	for name, task := range map[string]string{
		"defaults":         `{schedule: "every 1h"}`,
		"everything":       `{mode: on, schedule: "sun 04:13", timeout: 30m, max_objects: 50, max_gb: 5}`,
		"dry-run, daily":   `{mode: dry-run, schedule: "daily 03:00"}`,
		"switched off":     `{mode: "off", schedule: "every 5m"}`,
		"shortest timeout": `{schedule: "every 1m", timeout: 1s}`,
	} {
		if err := parse(t, with(task)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	for name, task := range map[string]string{
		"no schedule":        `{mode: on}`,
		"unknown mode":       `{mode: maybe, schedule: "every 1h"}`,
		"bad schedule":       `{schedule: "whenever"}`,
		"schedule too short": `{schedule: "every 10s"}`,
		"bad timeout":        `{schedule: "every 1h", timeout: soon}`,
		"timeout too long":   `{schedule: "every 1h", timeout: 25h}`,
		"negative objects":   `{schedule: "every 1h", max_objects: -1}`,
		"negative gigabytes": `{schedule: "every 1h", max_gb: -2}`,
	} {
		err := parse(t, with(task)).Validate()
		if err == nil || !strings.Contains(err.Error(), "hosts.b.maintenance.selftest") {
			t.Errorf("%s must be rejected, naming the field: %v", name, err)
		}
	}
	// An unknown task is a typo, not a silent no-op.
	if _, err := Parse(strings.NewReader(strings.Replace(base, "role: witness}", "role: witness, maintenance: {defrag: {schedule: \"every 1h\"}}}", 1))); err == nil {
		t.Error("a task Hermes does not have must be rejected by the strict parser")
	}
}

func TestPruneAndCIVolumesAndToolingImages(t *testing.T) {
	host := func(block string) string {
		return strings.Replace(base, "b: {tailnet: 100.64.0.2, role: witness}",
			"b: {tailnet: 100.64.0.2, role: witness, maintenance: {"+block+"}}", 1)
	}
	valid := map[string]string{
		"prune defaults":   `prune: {schedule: "sun 04:13"}`,
		"prune everything": `prune: {mode: on, schedule: "sun 04:13", ci_image_tags: ["git.rootiest.dev/rootiest/*-ci", "git.rootiest.dev/other/ci-*"], dangling_images: false, build_cache_older_than: 72h}`,
		"prune superseded": `prune: {mode: on, schedule: "daily 04:41", superseded_older_than: 336h, superseded_keep: 2}`,
		"prune orphaned":   `prune: {mode: on, schedule: "daily 04:41", orphaned_older_than: 336h}`,
		"ci-volumes":       `ci-volumes: {schedule: "every 1h"}`,
		"ci-volumes all":   `ci-volumes: {schedule: "every 1h", volumes_older_than: 6h, containers_older_than: 24h, anonymous_volumes_older_than: 48h, networks_older_than: 24h}`,
		"both":             `prune: {schedule: "daily 03:00"}, ci-volumes: {schedule: "every 30m"}`,
	}
	for name, block := range valid {
		if err := parse(t, host(block)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	invalid := map[string]struct{ block, where string }{
		"prune without a schedule":  {`prune: {mode: on}`, "hosts.b.maintenance.prune.schedule"},
		"bare wildcard tag":         {`prune: {schedule: "every 1h", ci_image_tags: ["*"]}`, "ci_image_tags[0]"},
		"wildcard owner":            {`prune: {schedule: "every 1h", ci_image_tags: ["git.rootiest.dev/*/x-ci"]}`, "ci_image_tags[0]"},
		"wildcard registry":         {`prune: {schedule: "every 1h", ci_image_tags: ["*/rootiest/x-ci"]}`, "ci_image_tags[0]"},
		"no registry":               {`prune: {schedule: "every 1h", ci_image_tags: ["*-ci"]}`, "ci_image_tags[0]"},
		"tag in the pattern":        {`prune: {schedule: "every 1h", ci_image_tags: ["git.rootiest.dev/rootiest/x-ci:latest"]}`, "ci_image_tags[0]"},
		"broken glob":               {`prune: {schedule: "every 1h", ci_image_tags: ["git.rootiest.dev/rootiest/[x"]}`, "ci_image_tags[0]"},
		"cache age too small":       {`prune: {schedule: "every 1h", build_cache_older_than: 10m}`, "build_cache_older_than"},
		"cache age not a duration":  {`prune: {schedule: "every 1h", build_cache_older_than: week}`, "build_cache_older_than"},
		"superseded age too small":  {`prune: {schedule: "every 1h", superseded_older_than: 30m}`, "superseded_older_than"},
		"superseded keep too many":  {`prune: {schedule: "every 1h", superseded_older_than: 336h, superseded_keep: 11}`, "superseded_keep"},
		"superseded keep negative":  {`prune: {schedule: "every 1h", superseded_older_than: 336h, superseded_keep: -1}`, "superseded_keep"},
		"orphaned age too small":    {`prune: {schedule: "every 1h", orphaned_older_than: 30m}`, "orphaned_older_than"},
		"superseded keep alone":     {`prune: {schedule: "every 1h", superseded_keep: 1}`, "superseded_keep"},
		"volumes age too small":     {`ci-volumes: {schedule: "every 1h", volumes_older_than: 30m}`, "volumes_older_than"},
		"containers age bad":        {`ci-volumes: {schedule: "every 1h", containers_older_than: soon}`, "containers_older_than"},
		"networks age bad":          {`ci-volumes: {schedule: "every 1h", networks_older_than: soon}`, "networks_older_than"},
		"anonymous volumes age bad": {`ci-volumes: {schedule: "every 1h", anonymous_volumes_older_than: 5m}`, "anonymous_volumes_older_than"},
		"ci-volumes bad mode":       {`ci-volumes: {schedule: "every 1h", mode: yes-please}`, "hosts.b.maintenance.ci-volumes.mode"},
	}
	for name, c := range invalid {
		err := parse(t, host(c.block)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}

	tool := func(list string) *Manifest { return parse(t, base+"tooling_images: "+list+"\n") }
	if err := tool(`[restic-backup, "restic-backup:latest", "restic-*", failback-rsync, standby-sqlite]`).Validate(); err != nil {
		t.Errorf("tooling_images: %v", err)
	}
	for name, list := range map[string]string{"empty entry": `[""]`, "everything": `["*"]`, "only wildcards": `["*:*"]`, "spaces": `["restic backup"]`, "digest": `["x@sha256:ab"]`, "broken glob": `["a[b"]`} {
		if err := tool(list).Validate(); err == nil || !strings.Contains(err.Error(), "tooling_images[0]") {
			t.Errorf("%s must be rejected: %v", name, err)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"6GiB": 6 << 30, "6GB": 6e9, "512MiB": 512 << 20, "1.5GiB": 3 << 29, "100MB": 100e6, " 2 TiB ": 2 << 40, "64KiB": 64 << 10, "10kB": 10e3,
	} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "6", "GiB", "-1GiB", "0GiB", "6 gigs", "1e400GiB", "6GiBB", "2000000GiB"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) should fail", bad)
		}
	}
}

func TestDiskGuard(t *testing.T) {
	// base has services svc (home a, fallback b) and hosts a, b, h.
	with := func(block string) string {
		return strings.Replace(base, "a: {tailnet: 100.64.0.1, role: worker, edge: true}",
			"a: {tailnet: 100.64.0.1, role: worker, edge: true, maintenance: {disk-guard: "+block+"}}", 1) +
			"  other:\n    compose: docker/other\n    home: b\n"
	}
	for name, block := range map[string]string{
		"minimal":      `{schedule: "every 1m", low: 6GiB}`,
		"everything":   `{mode: on, schedule: "every 1m", low: 6GiB, resume: 8GiB, path: /var/lib/docker, stop: [svc], auto_resume: true, prune_first: false}`,
		"monitor only": `{schedule: "every 5m", low: 500MB}`,
	} {
		if err := parse(t, with(block)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	for name, c := range map[string]struct{ block, where string }{
		"no low":                  {`{schedule: "every 1m"}`, "disk-guard.low"},
		"low without a unit":      {`{schedule: "every 1m", low: 6}`, "disk-guard.low"},
		"low too small":           {`{schedule: "every 1m", low: 10MiB}`, "disk-guard.low"},
		"resume not above low":    {`{schedule: "every 1m", low: 6GiB, resume: 6GiB}`, "disk-guard.resume"},
		"resume below low":        {`{schedule: "every 1m", low: 6GiB, resume: 2GiB}`, "disk-guard.resume"},
		"resume not a size":       {`{schedule: "every 1m", low: 6GiB, resume: lots}`, "disk-guard.resume"},
		"relative path":           {`{schedule: "every 1m", low: 6GiB, path: var/lib/docker}`, "disk-guard.path"},
		"unknown stop service":    {`{schedule: "every 1m", low: 6GiB, stop: [ghost]}`, "stop[0]"},
		"service not on the host": {`{schedule: "every 1m", low: 6GiB, stop: [other]}`, "stop[0]"},
		"listed twice":            {`{schedule: "every 1m", low: 6GiB, stop: [svc, svc]}`, "stop[1]"},
		"resume with nothing":     {`{schedule: "every 1m", low: 6GiB, auto_resume: true}`, "auto_resume"},
		"no schedule":             {`{low: 6GiB}`, "disk-guard.schedule"},
	} {
		err := parse(t, with(c.block)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
}

func TestJobs(t *testing.T) {
	with := func(block string) string {
		return strings.Replace(base, "a: {tailnet: 100.64.0.1, role: worker, edge: true}",
			"a: {tailnet: 100.64.0.1, role: worker, edge: true, jobs: {"+block+"}}", 1)
	}
	for name, block := range map[string]string{
		"a wrapped job":    `caddy-sync: {max_age: 15m}`,
		"an artifact job":  `restic: {max_age: 7h, artifact: docker/restic/stage/reports/git.json}`,
		"absolute":         `x: {max_age: 1h, artifact: /var/log/x.log}`,
		"with notes":       `y: {max_age: 24h, notes: "daily pull"}`,
		"quiet":            `mullvad-sign: {max_age: 3h, alert: false}`,
		"longest and many": `a: {max_age: 8760h}, b: {max_age: 1m}`,
		"scheduled":        `restic-copy: {schedule: "sun 03:00", grace: 48h}`,
		"scheduled every":  `c: {schedule: "every 6h", grace: 720h, artifact: docker/c/done}`,
	} {
		if err := parse(t, with(block)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	for name, c := range map[string]struct{ block, where string }{
		"no max_age":             {`caddy-sync: {}`, "jobs.caddy-sync.max_age"},
		"max_age too small":      {`j: {max_age: 30s}`, "jobs.j.max_age"},
		"max_age too large":      {`j: {max_age: 9000h}`, "jobs.j.max_age"},
		"max_age not a duration": {`j: {max_age: soon}`, "jobs.j.max_age"},
		"bad name":               {`"Bad Name": {max_age: 1h}`, "jobs.Bad Name"},
		"artifact escapes":       {`j: {max_age: 1h, artifact: ../etc/passwd}`, "jobs.j.artifact"},
		"artifact unclean":       {`j: {max_age: 1h, artifact: /var//log/x}`, "jobs.j.artifact"},
		"schedule and max_age":   {`j: {max_age: 1h, schedule: "sun 03:00", grace: 48h}`, "jobs.j.max_age"},
		"schedule without grace": {`j: {schedule: "sun 03:00"}`, "jobs.j.grace"},
		"grace without schedule": {`j: {grace: 48h}`, "jobs.j.schedule"},
		"bad schedule":           {`j: {schedule: "sunday 3am", grace: 48h}`, "jobs.j.schedule"},
		"grace too large":        {`j: {schedule: "sun 03:00", grace: 800h}`, "jobs.j.grace"},
	} {
		err := parse(t, with(c.block)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
	if _, err := Parse(strings.NewReader(strings.Replace(base, "role: worker, edge: true}", "role: worker, edge: true, jobs: {j: {max_age: 1h, every: 5m}}}", 1))); err == nil {
		t.Error("an unknown job field is a typo")
	}
}

func TestIconTargets(t *testing.T) {
	with := func(block string) string {
		return strings.Replace(base, "    fallbacks: [b]\n", "    fallbacks: [b]\n    logo: rootiest-svc\n"+block, 1)
	}
	ok := map[string]string{
		"a file":                   "    icon_targets:\n      - {source: color/raster/rootiest-svc/apple-touch-icon.png, verify: {file: docker/caddy/static/x.png}}\n",
		"an absolute file":         "    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {file: /srv/x/logo.svg}}\n",
		"a container file":         "    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {container: kutt, path: /kutt/custom/images/logo.svg}}\n",
		"a url":                    "    icon_targets:\n      - {source: color/raster/rootiest-svc/rootiest-svc-256px.webp, verify: {url: \"https://svc.example.com/logo.webp\"}}\n",
		"a record":                 "    icon_targets:\n      - {source: color/rootiest-svc.svg, record: true, note: set in the UI}\n",
		"on another host":          "    icon_targets:\n      - {source: color/rootiest-svc.svg, host: b, record: true}\n",
		"two targets, one source":  "    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {file: a/logo.svg}}\n      - {source: color/rootiest-svc.svg, verify: {file: b/logo.svg}}\n",
		"untracked, with a reason": "    icons_untracked: set from the UI and nothing serves it\n",
		"a theme stylesheet":       "    icon_targets:\n      - {source: themes/svc.css, verify: {file: docker/caddy/static/theme/svc.css}}\n",
		"a theme json and font":    "    icon_targets:\n      - {source: themes/svc-mocha.json, record: true}\n      - {source: themes/fonts/x.woff2, verify: {file: a/x.woff2}}\n",
		"a theme script":           "    icon_targets:\n      - {source: themes/svc.js, verify: {file: docker/caddy/static/theme/svc.js}}\n",
		"theme and untracked":      "    icons_untracked: set from the UI\n    icon_targets:\n      - {source: themes/svc.css, verify: {file: a/svc.css}}\n",
	}
	for name, block := range ok {
		if err := parse(t, with(block)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	bad := map[string]struct{ block, where string }{
		"no way to look":         {"    icon_targets:\n      - {source: color/rootiest-svc.svg}\n", "icon_targets[0]"},
		"both ways":              {"    icon_targets:\n      - {source: color/rootiest-svc.svg, record: true, verify: {file: a.svg}}\n", "icon_targets[0]"},
		"verify says nothing":    {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {}}\n", "verify"},
		"verify says two":        {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {file: a.svg, url: \"https://x.test/a.svg\"}}\n", "verify"},
		"container no path":      {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {container: kutt}}\n", "verify.path"},
		"relative in container":  {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {container: kutt, path: x/logo.svg}}\n", "verify.path"},
		"unclean in container":   {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {container: kutt, path: /a/../b.svg}}\n", "verify.path"},
		"bad container":          {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {container: \"a b\", path: /x.svg}}\n", "verify.container"},
		"path without container": {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {file: a.svg, path: /x}}\n", "verify.path"},
		"file escapes":           {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {file: ../x.svg}}\n", "verify.file"},
		"url scheme":             {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {url: \"file:///etc/passwd\"}}\n", "verify.url"},
		"url credentials":        {"    icon_targets:\n      - {source: color/rootiest-svc.svg, verify: {url: \"https://u:p@x.test/a.svg\"}}\n", "verify.url"},
		"source escapes":         {"    icon_targets:\n      - {source: ../secrets/key.svg, record: true}\n", "source"},
		"source absolute":        {"    icon_targets:\n      - {source: /etc/passwd.png, record: true}\n", "source"},
		"source not an image":    {"    icon_targets:\n      - {source: color/rootiest-svc.txt, record: true}\n", "source"},
		"css outside themes":     {"    icon_targets:\n      - {source: color/rootiest-svc.css, record: true}\n", "source"},
		"theme not a theme file": {"    icon_targets:\n      - {source: themes/svc.txt, record: true}\n", "source"},
		"script outside themes":  {"    icon_targets:\n      - {source: color/svc.js, record: true}\n", "source"},
		"theme escapes":          {"    icon_targets:\n      - {source: themes/../../x.css, record: true}\n", "source"},
		"source unclean":         {"    icon_targets:\n      - {source: color//rootiest-svc.svg, record: true}\n", "source"},
		"unknown host":           {"    icon_targets:\n      - {source: color/rootiest-svc.svg, host: nowhere, record: true}\n", "host"},
		"host without it":        {"    icon_targets:\n      - {source: color/rootiest-svc.svg, host: h, record: true}\n", "does not carry"},
		"duplicate":              {"    icon_targets:\n      - {source: color/rootiest-svc.svg, record: true}\n      - {source: color/rootiest-svc.svg, record: true}\n", "duplicates"},
		"targets and untracked":  {"    icons_untracked: because\n    icon_targets:\n      - {source: color/rootiest-svc.svg, record: true}\n", "icons_untracked"},
	}
	for name, c := range bad {
		err := parse(t, with(c.block)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
	m := parse(t, with("    icon_targets:\n      - {source: color/rootiest-svc.svg, record: true}\n      - {source: color/rootiest-svc.svg, host: b, record: true}\n"))
	s := m.Services["svc"]
	if s.IconHost(s.IconTargets[0]) != "a" || s.IconHost(s.IconTargets[1]) != "b" {
		t.Errorf("a target defaults to the service's home host: %q %q", s.IconHost(s.IconTargets[0]), s.IconHost(s.IconTargets[1]))
	}
	if _, err := Parse(strings.NewReader(with("    icon_targets:\n      - {source: color/x.svg, record: true, hash: abc}\n"))); err == nil {
		t.Error("an unknown target field is a typo")
	}
}

func TestNotifyAndIconDigest(t *testing.T) {
	// base has b as the witness and a, h as other hosts.
	withB := func(extra string) string {
		return strings.Replace(base, "b: {tailnet: 100.64.0.2, role: witness}", "b: {tailnet: 100.64.0.2, role: witness, "+extra+"}", 1)
	}
	withA := func(extra string) string {
		return strings.Replace(base, "a: {tailnet: 100.64.0.1, role: worker, edge: true}", "a: {tailnet: 100.64.0.1, role: worker, edge: true, "+extra+"}", 1)
	}
	for name, y := range map[string]string{
		"the witness with notify":       withB(`notify: {ntfy_env: docker/ntfy.env}`),
		"an absolute env file":          withB(`notify: {ntfy_env: /etc/hermes/ntfy.env}`),
		"digest with notify on witness": withB(`notify: {ntfy_env: docker/ntfy.env}, maintenance: {icon-digest: {mode: dry-run, schedule: "mon 08:00"}}`),
		"notify without the digest":     withB(`notify: {ntfy_env: docker/ntfy.env}, maintenance: {selftest: {schedule: "every 1h"}}`),
	} {
		if err := parse(t, y).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	for name, c := range map[string]struct{ y, where string }{
		"digest without notify":   {withB(`maintenance: {icon-digest: {schedule: "mon 08:00"}}`), "icon-digest"},
		"digest on a worker":      {withA(`notify: {ntfy_env: docker/ntfy.env}, maintenance: {icon-digest: {schedule: "mon 08:00"}}`), "runs on the witness only"},
		"notify on a worker":      {withA(`notify: {ntfy_env: docker/ntfy.env}`), "hosts.a.notify"},
		"env file escapes":        {withB(`notify: {ntfy_env: ../ntfy.env}`), "notify.ntfy_env"},
		"env file empty":          {withB(`notify: {ntfy_env: ""}`), "notify.ntfy_env"},
		"digest needs a schedule": {withB(`notify: {ntfy_env: docker/ntfy.env}, maintenance: {icon-digest: {mode: on}}`), "icon-digest"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
	if _, err := Parse(strings.NewReader(withB(`notify: {ntfy_env: docker/ntfy.env, token: x}`))); err == nil {
		t.Error("a token in the manifest is a typo the strict parser must refuse")
	}
}

func TestVolumeAndVolatileData(t *testing.T) {
	with := func(data string) string { return base + "    data: [" + data + "]\n" }
	for name, d := range map[string]string{
		"a sqlite file inside a volume": `{path: data.sqlite, kind: sqlite, volume: kutt_db_data_sqlite}`,
		"a whole volume of files":       `{kind: files, volume: kutt_custom}`,
		"a tree inside a volume":        `{kind: files, volume: kutt_custom, path: images}`,
		"a boltdb in a volume":          `{kind: boltdb, volume: portainer_data, path: portainer.db}`,
		"volatile tables":               `{path: x.db, kind: sqlite, volatile: [sessions, audit_log]}`,
		"install_ignore":                `{path: x.db, kind: sqlite, install_ignore: [usage, user_token.last_access]}`,
	} {
		if err := parse(t, with(d)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	for name, c := range map[string]struct{ d, where string }{
		"a volume with a bad name":       {`{kind: files, volume: "a b"}`, "volume"},
		"a volume name that is a path":   {`{kind: files, volume: "../x"}`, "volume"},
		"a sqlite file needs its path":   {`{kind: sqlite, volume: v}`, "path"},
		"a path that escapes the volume": {`{kind: sqlite, volume: v, path: ../x.db}`, "path"},
		"an absolute path in a volume":   {`{kind: sqlite, volume: v, path: /x.db}`, "path"},
		"a volume on postgres":           {`{kind: postgres, volume: v, path: x}`, "volume"},
		"a volume on none":               {`{kind: none, volume: v}`, "volume"},
		"files with no path, no volume":  {`{kind: files}`, "path"},
		"volatile on files":              {`{kind: files, path: x, volatile: [t]}`, "volatile"},
		"a volatile that is not a name":  {`{path: x.db, kind: sqlite, volatile: ["a; drop"]}`, "volatile"},
		"install_ignore on files":        {`{kind: files, path: x, install_ignore: [t]}`, "install_ignore"},
		"install_ignore of three parts":  {`{path: x.db, kind: sqlite, install_ignore: [a.b.c]}`, "install_ignore"},
		"install_ignore with no column":  {`{path: x.db, kind: sqlite, install_ignore: ["a."]}`, "install_ignore"},
	} {
		err := parse(t, with(c.d)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
}

func TestReplicaBlock(t *testing.T) {
	// base: svc runs on a (home) with b as a fallback; h is standalone.
	withSvc := func(extra string) string {
		return base + "    data: [{path: docker/svc/x.db, kind: sqlite}]\n" + extra
	}
	ok := map[string]string{
		"defaults from home and fallbacks": "    replica: {mode: dry-run, schedule: \"every 5m\"}\n",
		"explicit from and to":             "    replica: {schedule: \"every 5m\", from: a, to: [b]}\n",
		"every task setting":               "    replica: {mode: on, schedule: \"every 5m\", timeout: 20m, max_gb: 4}\n",
	}
	for name, r := range ok {
		if err := parse(t, withSvc(r)).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	bad := map[string]struct{ extra, where string }{
		"no schedule":            {"    replica: {mode: on}\n", "replica.schedule"},
		"unknown mode":           {"    replica: {mode: maybe, schedule: \"every 5m\"}\n", "replica.mode"},
		"from is not a host":     {"    replica: {schedule: \"every 5m\", from: nowhere, to: [b]}\n", "replica.from"},
		"from does not carry it": {"    replica: {schedule: \"every 5m\", from: h, to: [b]}\n", "replica.from"},
		"to is not a host":       {"    replica: {schedule: \"every 5m\", to: [nowhere]}\n", "replica.to"},
		"to is the owner":        {"    replica: {schedule: \"every 5m\", to: [a]}\n", "where the data is"},
		"to twice":               {"    replica: {schedule: \"every 5m\", to: [b, b]}\n", "twice"},
		"to does not carry it":   {"    replica: {schedule: \"every 5m\", to: [h]}\n", "does not carry"},
	}
	for name, c := range bad {
		err := parse(t, withSvc(c.extra)).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
	// A service that runs on several hosts at once has no home: it must say where the data is and where it goes.
	live := strings.Replace(base, "    home: a\n    fallbacks: [b]\n", "    live: [a, b]\n", 1) + "    data: [{path: docker/svc/x.db, kind: sqlite}]\n"
	if err := parse(t, live+"    replica: {schedule: \"every 5m\", from: b, to: [a]}\n").Validate(); err != nil {
		t.Errorf("a live service with from and to: %v", err)
	}
	if err := parse(t, live+"    replica: {schedule: \"every 5m\"}\n").Validate(); err == nil || !strings.Contains(err.Error(), "replica.from") {
		t.Errorf("a live service with no from: %v", err)
	}
	if err := parse(t, live+"    replica: {schedule: \"every 5m\", from: a}\n").Validate(); err == nil || !strings.Contains(err.Error(), "replica.to") {
		t.Errorf("a live service with a from and nowhere to copy to: %v", err)
	}
	// What M3 cannot copy, and a replica with nothing to copy.
	for name, d := range map[string]string{
		"postgres": "    data: [{path: docker/svc/pg, kind: postgres}]\n",
		"couchdb":  "    data: [{path: docker/svc/couch, kind: couchdb}]\n",
		"nothing":  "    data: [{kind: none}]\n",
	} {
		err := parse(t, base+d+"    replica: {schedule: \"every 5m\"}\n").Validate()
		if err == nil {
			t.Errorf("a replica of %s must be rejected", name)
		}
	}
	// ReplicaHosts
	s := parse(t, withSvc("    replica: {schedule: \"every 5m\"}\n")).Services["svc"]
	if from, to := s.ReplicaHosts(); from != "a" || len(to) != 1 || to[0] != "b" {
		t.Errorf("defaults: %q %v", from, to)
	}
	if from, to := (Service{}).ReplicaHosts(); from != "" || to != nil {
		t.Errorf("no replica block: %q %v", from, to)
	}
	if _, err := Parse(strings.NewReader(withSvc("    replica: {schedule: \"every 5m\", copy: x}\n"))); err == nil {
		t.Error("an unknown replica field is a typo")
	}
}

func TestReplicaStampsAndStandbyPath(t *testing.T) {
	svc := func(replica, data string) string {
		return base + "    data: [" + data + "]\n    replica: " + replica + "\n"
	}
	ok := `{path: docker/svc/x.db, kind: sqlite}`
	for name, y := range map[string]string{
		"a stamp":                   svc(`{schedule: "every 5m", stamp: docker/.standby/snap/STAMP}`, ok),
		"a stamp and its installed": svc(`{schedule: "every 5m", stamp: docker/.standby/snap/STAMP, installed_stamp: docker/standby/LAST_SNAPSHOT}`, ok),
		"a standby path":            svc(`{schedule: "every 5m"}`, `{path: docker/svc/x.db, kind: sqlite, standby: docker/svc/standby-data/x.db}`),
	} {
		if err := parse(t, y).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	for name, c := range map[string]struct{ y, where string }{
		"a stamp that escapes":            {svc(`{schedule: "every 5m", stamp: ../x}`, ok), "replica.stamp"},
		"an absolute stamp":               {svc(`{schedule: "every 5m", stamp: /var/x}`, ok), "replica.stamp"},
		"installed without a stamp":       {svc(`{schedule: "every 5m", installed_stamp: docker/standby/LAST}`, ok), "installed_stamp"},
		"an installed stamp that escapes": {svc(`{schedule: "every 5m", stamp: a/S, installed_stamp: ../L}`, ok), "installed_stamp"},
		"a standby path that escapes":     {svc(`{schedule: "every 5m"}`, `{path: x.db, kind: sqlite, standby: ../y.db}`), "standby"},
		"a standby path on postgres":      {svc(`{schedule: "every 5m"}`, `{path: x, kind: postgres, standby: y}`), "standby"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
}

func TestContainerForAVolume(t *testing.T) {
	data := func(d string) string { return base + "    data: [" + d + "]\n" }
	rep := func(d string) string { return data(d) + "    replica: {schedule: \"every 5m\"}\n" }
	for name, y := range map[string]string{
		"a volume with its container, replicated":    rep(`{path: data.sqlite, kind: sqlite, volume: kutt_db, container: kutt, standby: docker/kutt/standby-data/db/data.sqlite}`),
		"a whole volume with its container":          rep(`{kind: files, volume: kutt_custom, container: kutt, standby: docker/kutt/standby-data/custom}`),
		"a volume not replicated needs no container": data(`{kind: boltdb, volume: portainer_data, path: portainer.db}`),
	} {
		if err := parse(t, y).Validate(); err != nil {
			t.Errorf("%s should be valid: %v", name, err)
		}
	}
	for name, c := range map[string]struct{ y, where string }{
		"a replicated volume without a container":    {rep(`{path: data.sqlite, kind: sqlite, volume: kutt_db, standby: x/y.db}`), "data[0].container"},
		"a replicated volume without a standby path": {rep(`{path: data.sqlite, kind: sqlite, volume: kutt_db, container: kutt}`), "data[0].standby"},
		"a container without a volume":               {data(`{path: x.db, kind: sqlite, container: kutt}`), "container"},
		"a container with a bad name":                {rep(`{path: d.sqlite, kind: sqlite, volume: v, container: "a b", standby: x/y}`), "container"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %s: %v", name, c.where, err)
		}
	}
}

func TestIgnoreModeIsForFilesOnly(t *testing.T) {
	data := func(d string) string { return base + "    data: [" + d + "]\n" }
	if err := parse(t, data(`{path: x, kind: files, ignore_mode: true}`)).Validate(); err != nil {
		t.Errorf("files: %v", err)
	}
	if err := parse(t, data(`{path: x.db, kind: sqlite, ignore_mode: true}`)).Validate(); err == nil || !strings.Contains(err.Error(), "ignore_mode") {
		t.Errorf("sqlite: %v", err)
	}
}

func TestReplicaInstallIsTheCutover(t *testing.T) {
	svc := func(replica, data string) string {
		return base + "    data: [" + data + "]\n    replica: " + replica + "\n"
	}
	ok := `{path: docker/svc/x.db, kind: sqlite}`
	on := `{mode: on, schedule: "every 5m", install: true, installed_stamp: docker/standby/LAST}`
	if err := parse(t, svc(on, ok)).Validate(); err != nil {
		t.Fatalf("install, with the old pull's stamp kept as a guard and no snapshot stamp: %v", err)
	}
	if err := parse(t, svc(`{mode: on, schedule: "every 5m", install: true}`, ok)).Validate(); err != nil {
		t.Errorf("install with no stamps at all: %v", err)
	}
	if err := parse(t, svc(on, ok+`, {path: docker/svc/data, kind: files, exclude: ["x.db*"]}`)).Validate(); err != nil {
		t.Errorf("a database and its tree: %v", err)
	}
	for name, c := range map[string]struct{ y, where string }{
		"install in dry-run":      {svc(`{mode: dry-run, schedule: "every 5m", install: true}`, ok), "needs mode: on"},
		"install with no mode":    {svc(`{schedule: "every 5m", install: true}`, ok), "needs mode: on"},
		"install keeping the job": {svc(`{mode: on, schedule: "every 5m", install: true, stamp: a/S}`, ok), "goes with install"},
		"install of a bolt db":    {svc(on, `{path: docker/svc/p.db, kind: boltdb}`), "installed as part of a files tree"},
		"install into a volume":   {svc(on, `{path: data.sqlite, kind: sqlite, volume: v, container: c, standby: docker/svc/sd/data.sqlite}`), "installing into a volume comes later"},
		"half of one old pull": {svc(on, ok) + `  other:
    compose: docker/other
    home: a
    fallbacks: [b]
    data: [{path: docker/other/y.db, kind: sqlite}]
    replica: {mode: on, schedule: "every 5m", stamp: a/S, installed_stamp: docker/standby/LAST}
`, "switch together"},
	} {
		err := parse(t, c.y).Validate()
		if err == nil || !strings.Contains(err.Error(), c.where) {
			t.Errorf("%s must be rejected naming %q: %v", name, c.where, err)
		}
	}
	// two services of one pull, both switched: fine
	both := svc(on, ok) + `  other:
    compose: docker/other
    home: a
    fallbacks: [b]
    data: [{path: docker/other/y.db, kind: sqlite}]
    replica: {mode: on, schedule: "every 5m", install: true, installed_stamp: docker/standby/LAST}
`
	if err := parse(t, both).Validate(); err != nil {
		t.Errorf("one pull, all switched: %v", err)
	}
}

func TestMountAndPauseReadABindMountThroughItsContainer(t *testing.T) {
	data := func(files, extra string) string {
		return base + "    data:\n      - {path: docker/svc/data/p.db, kind: boltdb}\n      - {path: docker/svc/data, kind: files" + files + "}\n" + extra
	}
	on := `    replica: {mode: on, schedule: "every 5m", install: true}` + "\n"
	good := data(`, container: svc, mount: /data, pause: true`, on)
	if err := parse(t, good).Validate(); err != nil {
		t.Fatalf("a root-only folder read through its container, paused, installed: %v", err)
	}
	// the BoltDB inside the tree is installed with it; not when the tree leaves it out
	if err := parse(t, data(`, container: svc, mount: /data, exclude: [p.db]`, on)).Validate(); err == nil {
		t.Error("a BoltDB the tree excludes is not installed by anything")
	}
	for name, c := range map[string]struct{ y, want string }{
		"mount without a container": {data(`, mount: /data`, ""), "needs container"},
		"container without either":  {data(`, container: svc`, ""), "belongs with volume or mount"},
		"mount with a volume":       {data(`, volume: v, container: svc, mount: /data`, ""), "volume's place in the container"},
		"a relative mount":          {data(`, container: svc, mount: data`, ""), "clean absolute path"},
		"the root as the mount":     {data(`, container: svc, mount: /`, ""), "clean absolute path"},
		"mount on a database":       {base + "    data: [{path: docker/svc/x.db, kind: sqlite, container: svc, mount: /data}]\n", "only valid for kind files"},
		"pause without a container": {data(`, pause: true`, ""), "needs container and kind files"},
		"pause on a database":       {base + "    data: [{path: docker/svc/x.db, kind: sqlite, volume: v, container: svc, pause: true}]\n", "needs container and kind files"},
		"a bolt db in no tree":      {base + "    data: [{path: docker/svc/p.db, kind: boltdb}]\n" + on, "installed as part of a files tree"},
	} {
		if err := parse(t, c.y).Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s must be rejected naming %q: %v", name, c.want, err)
		}
	}
}

func TestDeployOrder(t *testing.T) {
	m := parse(t, base+"    logo: none\ndeploy_order: [h, a]\n")
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if hosts, listed := m.HostOrder(); strings.Join(hosts, " ") != "h a b" || listed != 2 {
		t.Errorf("order %v, %d listed; want h a b, 2 listed", hosts, listed)
	}
	if notes := m.Lint(); len(notes) != 1 || !strings.Contains(notes[0], "deploy_order: b is not listed") {
		t.Errorf("an unlisted host gets a note: %v", notes)
	}
	if hosts, listed := parse(t, base).HostOrder(); strings.Join(hosts, " ") != "a b h" || listed != 0 {
		t.Errorf("without deploy_order: %v, %d listed; want a b h by name, none listed", hosts, listed)
	}
	if notes := parse(t, base+"    logo: none\n").Lint(); len(notes) != 0 {
		t.Errorf("without deploy_order no host is noted: %v", notes)
	}
	for list, want := range map[string]string{
		"[a, zz]": `deploy_order[1]: "zz" is not a host`,
		"[a, a]":  `deploy_order[1]: "a" is listed twice`,
	} {
		err := parse(t, base+"deploy_order: "+list+"\n").Validate()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("deploy_order %s: %v, want %s", list, err, want)
		}
	}
}

// update.no_archive names the data an update leaves without a copy on purpose; the ranges beside it stay what they were.
func TestUpdateNoArchive(t *testing.T) {
	u := parse(t, base+"    update: {default: patch, no_archive: [docker/svc/cache, /srv/media, model-cache]}\n")
	if r := u.Services["svc"].Update; r.For("svc") != "patch" || len(r.ByCompose) != 0 || !slices.Equal(r.NoArchive, []string{"docker/svc/cache", "/srv/media", "model-cache"}) {
		t.Errorf("%+v", r)
	}
	if err := u.Validate(); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{`""`, "../x", "/", "docker/svc/", "."} {
		if err := parse(t, base+"    update: {no_archive: ["+bad+"]}\n").Validate(); err == nil || !strings.Contains(err.Error(), "update.no_archive[0]") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	if _, err := Parse(strings.NewReader(base + "    update: {no_archive: {a: b}}\n")); err == nil || !strings.Contains(err.Error(), "list of folders") {
		t.Errorf("%v", err)
	}
}
