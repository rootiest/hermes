// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"
)

// localRoot runs the helper's script with sh on this host, its mounts mapped to their host paths: the scripts are tried for real, as this user.
type localRoot struct{}

func (localRoot) Run(ctx context.Context, mounts []executor.Mount, script string) error {
	for _, m := range mounts {
		re := regexp.MustCompile(`(^|[ ;])` + regexp.QuoteMeta(m.Container) + `($|[/ ;])`)
		script = re.ReplaceAllString(script, "${1}"+m.Host+"${2}")
	}
	if out, err := exec.CommandContext(ctx, "sh", "-c", script).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func TestTheHelperScriptsHashAndReplaceAStandbyFile(t *testing.T) {
	d := t.TempDir()
	dst := filepath.Join(d, "lib", "user.db")
	os.MkdirAll(filepath.Dir(dst), 0o755)
	if h, err := rootHash(context.Background(), localRoot{}, dst); err != nil || h != "" {
		t.Fatalf("no file yet: %q %v", h, err)
	}
	os.WriteFile(dst, []byte("old"), 0o640)
	os.WriteFile(dst+"-wal", []byte("w"), 0o640)
	h, err := rootHash(context.Background(), localRoot{}, dst)
	if err != nil || len(h) != 64 {
		t.Fatalf("%q %v", h, err)
	}
	src := filepath.Join(d, "in", "new.db")
	os.MkdirAll(filepath.Dir(src), 0o755)
	os.WriteFile(src, []byte("new"), 0o600)
	if err := rootReplace(context.Background(), localRoot{}, src, dst); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dst)
	st, _ := os.Stat(dst)
	if string(b) != "new" || st.Mode().Perm() != 0o640 {
		t.Errorf("replaced, keeping the mode: %q %v", b, st.Mode())
	}
	if _, err := os.Stat(dst + "-wal"); !os.IsNotExist(err) {
		t.Error("the -wal goes")
	}
	if h2, _ := rootHash(context.Background(), localRoot{}, dst); h2 == h || len(h2) != 64 {
		t.Errorf("the new file's hash: %q", h2)
	}
}

func TestHowAServiceIsInstalledOnThisHost(t *testing.T) {
	home := t.TempDir()
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"atlas": {PromotedMarker: "docker/failover/PROMOTED-REV"}}}
	hub := manifest.Service{Compose: "docker/hub", Live: []string{"atlas", "heracles"}, StandbyContainers: map[string][]string{"atlas": {"hub-support"}}}
	sub := []replicate.FallbackSubject{{Name: "support.db", Standby: filepath.Join(home, "missing.db")}}
	in := standbyInstall(m, "hub", hub, "atlas", home, sub)
	if in.Promoted == nil || in.Promoted() {
		t.Fatal("the host's promoted marker is watched (and absent)")
	}
	os.MkdirAll(filepath.Join(home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(home, "docker/failover/PROMOTED-REV"), nil, 0o644)
	if !in.Promoted() {
		t.Error("present")
	}
	if in.InUse == nil || in.Root {
		t.Errorf("the hub has a standby container here, which holds the install while it runs, and its file is ours: %+v", in)
	}
	if in.Stop != nil || in.Start != nil {
		t.Errorf("but its compose directory is not stopped and started around the install: that started the standby container (hub-support) on Atlas, 2026-10-22: %+v", in)
	}
	ntfy := manifest.Service{Compose: "docker/netfy", Live: []string{"atlas", "heracles"}}
	if in = standbyInstall(m, "ntfy", ntfy, "atlas", home, sub); in.Stop == nil || in.Start == nil || in.InUse != nil {
		t.Errorf("a live service with no standby container is still stopped around the replace (ntfy): %+v", in)
	}
	plain := manifest.Service{Compose: "docker/memos", Home: "atlas"}
	in = standbyInstall(&manifest.Manifest{Hosts: map[string]manifest.Host{"heracles": {}}}, "memos", plain, "heracles", home, nil)
	if in.Promoted != nil || in.InUse != nil || in.Stop != nil || in.Start != nil {
		t.Errorf("a stopped standby copy with no marker: nothing to bracket: %+v", in)
	}
}

func TestADrillGroupsMarkerHoldsTheInstallToo(t *testing.T) {
	home := t.TempDir()
	m := &manifest.Manifest{
		Hosts: map[string]manifest.Host{"heracles": {PromotedMarker: "docker/standby/PROMOTED"}},
		FailoverGroups: map[string]manifest.FailoverGroup{
			"d": {Home: "atlas", Backups: []string{"heracles"}, Drill: true, Marker: "docker/standby/PROMOTED-DRILL"},
		},
		Services: map[string]manifest.Service{"drill": {Compose: "docker/drill", Home: "atlas", Failover: "d"}},
	}
	in := standbyInstall(m, "drill", m.Services["drill"], "heracles", home, nil)
	if in.Promoted == nil || in.Promoted() {
		t.Fatal("the host's marker and the group's are watched, and both absent")
	}
	os.MkdirAll(filepath.Join(home, "docker/standby"), 0o755)
	os.WriteFile(filepath.Join(home, "docker/standby/PROMOTED-DRILL"), nil, 0o644)
	if !in.Promoted() {
		t.Error("the drill group is promoted: its copy serves, nothing is installed over it")
	}
	// on the group's home the marker is not the host's to read
	in = standbyInstall(m, "drill", m.Services["drill"], "atlas", home, nil)
	if in.Promoted != nil {
		t.Error("only the first backup keeps the group's marker")
	}
}

// A copy of the group that runs on its backup is in use, marker or not: nothing is installed over it.
func TestACopyRunningOnTheBackupHoldsTheInstall(t *testing.T) {
	home := t.TempDir()
	m := &manifest.Manifest{
		Hosts: map[string]manifest.Host{"atlas": {}, "heracles": {}},
		FailoverGroups: map[string]manifest.FailoverGroup{
			"a": {Home: "atlas", Backups: []string{"heracles"}, Marker: "docker/standby/PROMOTED"},
		},
		Services: map[string]manifest.Service{"gitea": {Compose: "docker/gitea", Home: "atlas", Failover: "a"}, "memos": {Compose: "docker/memos", Home: "atlas", Failover: "a"}},
	}
	copyOf := func(service, st string) dockeract.Container {
		return dockeract.Container{ID: service, Name: service, State: st, Labels: map[string]string{
			"com.docker.compose.project.working_dir": filepath.Join(home, "docker", service), "com.docker.compose.service": service}}
	}
	docker := &dockeract.Fake{ContainerList: []dockeract.Container{copyOf("gitea", "running"), copyOf("memos", "exited")}}
	was := standbyDocker
	standbyDocker = func() dockeract.API { return docker }
	defer func() { standbyDocker = was }()
	for id, want := range map[string]bool{"gitea": true, "memos": false} {
		in := standbyInstall(m, id, m.Services[id], "heracles", home, nil)
		if in.InUse == nil {
			t.Fatalf("%s: whether its copy runs here is not looked at", id)
		}
		if used, err := in.InUse(context.Background()); err != nil || used != want {
			t.Errorf("%s: in use %v (%v), want %v", id, used, err, want)
		}
	}
}

func TestTheHelperHandsAStandbyTreeBack(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, "sub"), 0o755)
	os.WriteFile(filepath.Join(d, "sub", "f"), nil, 0o644)
	var got string
	rec := recordRoot{script: &got}
	if err := rootChown(context.Background(), rec, d, 1000, 1001); err != nil {
		t.Fatal(err)
	}
	if got != "chown -R 1000:1001 /d" {
		t.Errorf("%q", got)
	}
	// and the script runs: to this user, as the tests may
	if err := rootChown(context.Background(), localRoot{}, d, os.Getuid(), os.Getgid()); err != nil {
		t.Errorf("%v", err)
	}
}

type recordRoot struct{ script *string }

func (r recordRoot) Run(_ context.Context, _ []executor.Mount, script string) error {
	*r.script = script
	return nil
}

func TestTheShadowKnowsWhichSubjectsHermesInstalls(t *testing.T) {
	promoted := false
	killed := false
	f := &replicate.Fallback{Killed: func() bool { return killed }, Services: []replicate.FallbackService{
		{Name: "hub", Every: time.Minute, Subjects: []replicate.FallbackSubject{{Name: "support.db"}}, Install: &replicate.StandbyInstall{Promoted: func() bool { return promoted }}},
		{Name: "memos", Every: time.Minute, Subjects: []replicate.FallbackSubject{{Name: "memos.db"}}, Trees: []replicate.FallbackTree{{Name: "data"}}},
	}}
	subs := shadowSubjects(f, "Atlas")
	if len(subs) != 3 {
		t.Fatalf("%+v", subs)
	}
	hub, db, tree := subs[0], subs[1], subs[2]
	if !hub.Install || hub.Host != "Atlas" || hub.Quiet == nil || hub.Quiet() {
		t.Errorf("an installed subject: %+v", hub)
	}
	promoted = true
	if !hub.Quiet() {
		t.Error("quiet while promoted")
	}
	promoted, killed = false, true
	if !hub.Quiet() {
		t.Error("quiet while killed")
	}
	if db.Install || db.Quiet != nil || tree.Install || tree.Subject != "data/" {
		t.Errorf("a subject that is only compared: %+v %+v", db, tree)
	}
}

func TestAHostIsNamedByItsNickname(t *testing.T) {
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"heracles": {Nickname: "Heracles (edge2)"}, "atlas": {}}}
	if nicknameOf(m, "heracles") != "Heracles (edge2)" || nicknameOf(m, "atlas") != "atlas" {
		t.Errorf("%q %q", nicknameOf(m, "heracles"), nicknameOf(m, "atlas"))
	}
}

// A later backup's copy in use (docs/rollout/second-backup.md): atlas, group c's second backup, holds the group, and the replica that keeps its copy current must
// not install over it. Before, only the first backup's marker was watched, and atlas would have been installed over while it served.
func TestALaterBackupsMarkerHoldsTheInstall(t *testing.T) {
	home := t.TempDir()
	m := &manifest.Manifest{
		Hosts: map[string]manifest.Host{"atlas": {}, "heracles": {}},
		FailoverGroups: map[string]manifest.FailoverGroup{
			"c": {Home: "prometheus", Backups: []string{"heracles", "atlas"}, Marker: "docker/failover/PROMOTED-C"},
		},
		Services: map[string]manifest.Service{"gitea": {Compose: "docker/gitea", Home: "prometheus", Failover: "c"}},
	}
	in := standbyInstall(m, "gitea", m.Services["gitea"], "atlas", home, nil)
	if in.Promoted == nil || in.Promoted() {
		t.Fatal("the group's marker is watched on its second backup, and absent")
	}
	os.MkdirAll(filepath.Join(home, "docker/failover"), 0o755)
	os.WriteFile(filepath.Join(home, "docker/failover/PROMOTED-C"), nil, 0o644)
	if !in.Promoted() {
		t.Error("atlas holds group c: its copy serves, nothing is installed over it")
	}
}
