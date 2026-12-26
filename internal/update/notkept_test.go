// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"context"
	"slices"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/imagever"
	"git.rootiest.dev/rootiest/hermes/internal/standby"
)

func TestNotKeptNamesTheWritableDataWithoutACopy(t *testing.T) {
	cfg, err := standby.ParseComposeJSON([]byte(`{"name":"mail","services":{
		"mail":{"image":"example/mail:1.2.3","volumes":[
			{"type":"bind","source":"/home/u/docker/mail/data","target":"/data"},
			{"type":"bind","source":"/home/u/docker/mail/config","target":"/config"},
			{"type":"bind","source":"/home/u/docker/mail/certs","target":"/certs","read_only":true},
			{"type":"bind","source":"/srv/spool","target":"/spool"},
			{"type":"bind","source":"/var/run/docker.sock","target":"/var/run/docker.sock"},
			{"type":"bind","source":"/","target":"/host"},
			{"type":"volume","source":"cache","target":"/cache"},
			{"type":"volume","target":"/anon"},
			{"type":"tmpfs","target":"/tmp"}]},
		"worker":{"image":"example/mail:1.2.3","volumes":[{"type":"bind","source":"/home/u/docker/mail/jobs","target":"/jobs"}]},
		"proxy":{"image":"example/proxy:1","volumes":[{"type":"bind","source":"/home/u/docker/mail/proxy","target":"/p"}]},
		"db":{"image":"postgres:17","volumes":[{"type":"bind","source":"/home/u/docker/mail/pg","target":"/var/lib/postgresql/data"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		kept, meant, want []string
	}{
		{"nothing kept", nil, nil, []string{"/anon", "/srv/spool", "cache", "docker/mail/config", "docker/mail/data", "docker/mail/jobs"}},
		{"kept whole, by a folder above, and in part", []string{"docker/mail/config", "docker/mail/data/mail.db", "docker/mail/jobs"}, nil, []string{"/anon", "/srv/spool", "cache"}},
		{"meant", []string{"docker/mail"}, []string{"/srv", "cache", "/anon"}, nil},
		{"a name that only begins the same", []string{"docker/mail/dat"}, []string{"docker/mail/conf", "docker/mail/jobs", "/srv", "cache", "/anon"}, []string{"docker/mail/config", "docker/mail/data"}},
	} {
		if got := NotKept(cfg, "mail", "example/mail:1.2.3", "/home/u", tc.kept, tc.meant); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The plan says it for a service that is current too, so that it is known before the update; it holds nothing. A service updated by hand is left out.
func TestThePlanSaysWhatAnUpdateKeepsNoCopyOf(t *testing.T) {
	remote, rng := "example/mail@sha256:new", ""
	var kept, meant []string
	h := &HomePlanner{Self: "atlas", HomeDir: "/home/u",
		Uses: func(context.Context) ([]standby.Use, []standby.Result, error) {
			return []standby.Use{{Service: "mail", Compose: "mail", Dir: "/home/u/docker/mail", Ref: "example/mail:1"}}, nil, nil
		},
		Running: func(context.Context, string, string) (Running, error) {
			return Running{Container: "mail", ImageID: "sha256:old", Digests: []string{"example/mail@sha256:old"}, Healthy: true, State: "running"}, nil
		},
		Remote:     func(context.Context, string) (string, error) { return remote, nil },
		Locked:     func(string) string { return "" },
		HealthHTTP: func(string) string { return "" },
		Paths:      func(string) []string { return kept },
		NoArchive:  func(string) []string { return meant },
		Range:      func(string, string) string { return rng },
		Compose: func(context.Context, string) (standby.Compose, error) {
			return standby.Compose{Services: map[string]standby.ComposeService{"mail": {Image: "example/mail:1",
				Volumes: []standby.ComposeVolume{{Type: "bind", Source: "/home/u/docker/mail/data", Target: "/data"}}}}}, nil
		}}
	item := func() HomeItem {
		t.Helper()
		p, err := h.Plan(context.Background(), nil)
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("%+v %v", p, err)
		}
		return p.Items[0]
	}
	want := []string{"docker/mail/data"}
	if it := item(); it.Action != HomeUpdate || !slices.Equal(it.NotKept, want) {
		t.Errorf("said, and not held: %+v", it)
	}
	remote = "example/mail@sha256:old"
	if it := item(); it.Action != HomeCurrent || !slices.Equal(it.NotKept, want) {
		t.Errorf("current: %+v", it)
	}
	if meant = want; len(item().NotKept) != 0 {
		t.Error("the manifest says it is meant")
	}
	if meant, kept = nil, want; len(item().NotKept) != 0 {
		t.Error("the archive holds it")
	}
	if kept, rng = nil, imagever.None; len(item().NotKept) != 0 {
		t.Error("updated by hand")
	}
}
