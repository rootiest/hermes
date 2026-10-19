// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

const accessManifest = `
version: 1
hosts:
  alpha: {tailnet: 100.64.0.1, role: worker}
  beta:  {tailnet: 100.64.0.2, role: witness}
access: {tag: tag:rootiest-server, owner: Me@Example.com, device_tags: [tag:server]}
services:
  svc: {compose: docker/svc, home: alpha}
`

func accessMan(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(strings.NewReader(accessManifest))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return m
}

func who(name, login string, addrs []string, tags ...string) *WhoIs {
	w := &WhoIs{}
	w.Node.ComputedName = name
	w.Node.Name = name + ".tailnet.ts.net."
	w.Node.Tags = tags
	w.Node.Addresses = addrs
	w.UserProfile.LoginName = login
	return w
}

func identify(t *testing.T, w *WhoIs, err error) (Identity, bool) {
	t.Helper()
	a := NewTailscaleAuth(accessMan(t), func(context.Context, string) (*WhoIs, error) { return w, err })
	r := httptest.NewRequest(http.MethodGet, "/v1/host", nil)
	r.RemoteAddr = "100.64.0.1:5000"
	return a.Identify(r)
}

func TestTailscaleAuth(t *testing.T) {
	const tag = "tag:rootiest-server"
	cases := []struct {
		name string
		w    *WhoIs
		err  error
		want bool
		id   Identity
	}{
		{"a host: right tag, a manifest address", who("atlas", "tagged-devices", []string{"100.64.0.1/32", "fd7a::1/128"}, tag), nil, true, Identity{"alpha", "host"}},
		{"a host found by its other address too", who("x", "tagged-devices", []string{"fd7a::2/128", "100.64.0.2/32"}, tag), nil, true, Identity{"beta", "host"}},
		{"right tag but not a manifest host", who("rogue", "tagged-devices", []string{"100.64.0.99/32"}, tag), nil, false, Identity{}},
		{"another tag", who("cloud", "tagged-devices", []string{"100.64.0.1/32"}, "tag:claude-cloud"), nil, false, Identity{}},
		{"our tag among others", who("atlas", "tagged-devices", []string{"100.64.0.1/32"}, "tag:other", tag), nil, true, Identity{"alpha", "host"}},
		{"a device tag: a tagged machine of the owner's", who("talos", "tagged-devices", []string{"100.64.0.70/32"}, "tag:server"), nil, true, Identity{"talos", "device"}},
		{"a device tag among others", who("talos", "tagged-devices", []string{"100.64.0.70/32"}, "tag:other", "tag:server"), nil, true, Identity{"talos", "device"}},
		{"a host with the device tag too is a host", who("atlas", "tagged-devices", []string{"100.64.0.1/32"}, "tag:server", tag), nil, true, Identity{"alpha", "host"}},
		{"the access tag on an unknown address is refused, device tag or not", who("rogue", "tagged-devices", []string{"100.64.0.99/32"}, tag, "tag:server"), nil, false, Identity{}},
		{"the owner's device", who("zephyrus", "me@example.com", []string{"100.64.0.50/32"}), nil, true, Identity{"zephyrus", "device"}},
		{"the owner matched case-insensitively", who("phone", "ME@EXAMPLE.COM", []string{"100.64.0.51/32"}), nil, true, Identity{"phone", "device"}},
		{"someone else's device", who("friend", "other@example.com", []string{"100.64.0.60/32"}), nil, false, Identity{}},
		{"an untagged node owned by nobody we know", who("x", "", []string{"100.64.0.61/32"}), nil, false, Identity{}},
		{"tailscaled says no such node", nil, errors.New("no match for IP:port"), false, Identity{}},
		{"tailscaled unavailable fails closed", nil, errors.New("dial unix: no such file"), false, Identity{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, ok := identify(t, tc.w, tc.err)
			if ok != tc.want || id != tc.id {
				t.Errorf("got %+v allowed=%v, want %+v allowed=%v", id, ok, tc.id, tc.want)
			}
		})
	}
}

// A tagged node must never be admitted as the owner's device, even if the login field happens to match.
func TestTaggedNodeIsNeverADevice(t *testing.T) {
	id, ok := identify(t, who("x", "me@example.com", []string{"100.64.0.50/32"}, "tag:something"), nil)
	if ok {
		t.Errorf("a tagged node with the owner's login was admitted as %+v", id)
	}
}

func TestLocalClientWhoIs(t *testing.T) {
	dir, err := os.MkdirTemp("", "ts")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "t.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var gotHost, gotAddr, gotPath string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotAddr, gotPath = r.Host, r.URL.Query().Get("addr"), r.URL.Path
		if r.URL.Query().Get("addr") == "8.8.8.8:1" {
			http.Error(w, "no match for IP:port", http.StatusNotFound)
			return
		}
		w.Write([]byte(`{"Node":{"Name":"atlas.t.ts.net.","ComputedName":"atlas","Tags":["tag:rootiest-server"],"Addresses":["100.64.0.1/32"],"Extra":1},"UserProfile":{"LoginName":"tagged-devices"}}`))
	}))
	srv.Listener = l
	srv.Start()
	defer srv.Close()

	c := NewLocalClient(sock)
	w, err := c.WhoIs(context.Background(), "[fd7a::1]:4000")
	if err != nil {
		t.Fatal(err)
	}
	if gotHost != "local-tailscaled.sock" || gotPath != "/localapi/v0/whois" || gotAddr != "[fd7a::1]:4000" {
		t.Errorf("request: host %q path %q addr %q", gotHost, gotPath, gotAddr)
	}
	if w.Node.ComputedName != "atlas" || len(w.Node.Tags) != 1 || w.Node.Addresses[0] != "100.64.0.1/32" || w.UserProfile.LoginName != "tagged-devices" {
		t.Errorf("decoded: %+v", w)
	}
	if _, err := c.WhoIs(context.Background(), "8.8.8.8:1"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("an unknown address must be an error: %v", err)
	}
	if _, err := NewLocalClient(filepath.Join(dir, "none.sock")).WhoIs(context.Background(), "1.2.3.4:5"); err == nil {
		t.Error("an unreachable tailscaled must be an error")
	}
}
