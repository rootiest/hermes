// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestReloadReplacesTheSecretsAndTheHostKey(t *testing.T) {
	r := actionRig(t)
	n := manifest.Notifier{Secret: "tok"}
	if v, ok := r.e.secretFor(n); !ok || v != "tk_secret_value" {
		t.Fatalf("%q %v", v, ok)
	}
	// a rotated secret, and the same key
	if err := r.e.Reload(&Secrets{Notifiers: map[string]string{"tok": "tk_rotated_value"}}, r.e.Key, nil); err != nil {
		t.Fatal(err)
	}
	if v, ok := r.e.secretFor(n); !ok || v != "tk_rotated_value" {
		t.Errorf("the rotated secret is used: %q %v", v, ok)
	}
	if got := r.e.redact("a tk_rotated_value b"); strings.Contains(got, "tk_rotated_value") {
		t.Errorf("and redacted: %q", got)
	}
	if rc := r.send(Message{Body: "x", Actions: []Action{take()}}); rc.Status != state.NotifyDelivered {
		t.Errorf("the key still signs: %+v", rc)
	}
	// no secrets and no key: what a restart would have
	if err := r.e.Reload(nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.e.secretFor(n); ok {
		t.Error("a secret that is gone from the file is gone")
	}
	if _, err := r.e.Send(context.Background(), Message{Body: "x", Actions: []Action{take()}}); err == nil || !strings.Contains(err.Error(), "hermes keys init") {
		t.Errorf("a key that is gone signs nothing: %v", err)
	}
	// a new key that the manifest does not list is not used for buttons
	r.e.Reload(nil, newKey(t), nil)
	if _, err := r.e.Send(context.Background(), Message{Body: "x", Actions: []Action{take()}}); err == nil || !strings.Contains(err.Error(), "hosts.h1.keys") {
		t.Errorf("%v", err)
	}
}

func TestReloadReadsTheTokenOfAnNtfyEnvAgain(t *testing.T) {
	var mu sync.Mutex
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
	}))
	defer srv.Close()
	home := t.TempDir()
	env := filepath.Join(home, "ntfy.env")
	write := func(token string) {
		os.WriteFile(env, []byte("NTFY_URL="+srv.URL+"\nNTFY_TOPIC=rootiest-alerts\nNTFY_TOKEN="+token+"\n"), 0o600)
	}
	write("tk_legacy_token")
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1", Notify: &manifest.Notify{NtfyEnv: "ntfy.env"}}}}
	e, err := New(Config{Manifest: m, Self: "h1", Home: home})
	if err != nil {
		t.Fatal(err)
	}
	sent := func() string {
		t.Helper()
		if rc, err := e.Send(context.Background(), Message{Body: "b", Severity: "critical"}); err != nil || rc.Status != state.NotifyDelivered {
			t.Fatalf("%+v %v", rc, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return auth
	}
	write("tk_rotated_token")
	if got := sent(); got != "Bearer tk_legacy_token" {
		t.Errorf("not before a reload: %q", got)
	}
	if err := e.Reload(nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := sent(); got != "Bearer tk_rotated_token" {
		t.Errorf("after a reload: %q", got)
	}
	// an env file that cannot be read: an error, without its value, and nothing is replaced
	os.WriteFile(env, []byte("NTFY_URL=nope\nNTFY_TOKEN=tk_broken_token\n"), 0o600)
	if err := e.Reload(nil, newKey(t), nil); err == nil || strings.Contains(err.Error(), "tk_broken_token") {
		t.Errorf("%v", err)
	}
	if got := sent(); got != "Bearer tk_rotated_token" || e.Key != nil {
		t.Errorf("the credentials it had are kept: %q %v", got, e.Key)
	}
}

// go test -race: a reload while messages are being sent and relayed.
func TestReloadWhileSending(t *testing.T) {
	r := newRig(t, map[string]manifest.Notifier{"n": ntfyN("tok")}, &manifest.Notifications{Actions: &manifest.NotifyActions{Ops: []string{"failover.takeover"}}})
	r.e.Manifest.Hosts["atlas"] = manifest.Host{Tailnet: "100.64.0.7"}
	r.e.ActionsEnabled, r.e.Relay = true, false
	key := giveKey(t, r.e)
	var wg sync.WaitGroup
	wg.Add(2)
	stop := make(chan struct{})
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				r.e.Reload(&Secrets{Notifiers: map[string]string{"tok": "tk_secret_value"}}, key, nil)
			}
		}
	}()
	go func() {
		defer wg.Done()
		defer close(stop)
		for i := 0; i < 50; i++ {
			if rc, err := r.e.Send(context.Background(), Message{Body: "x", Actions: []Action{take()}}); err != nil || rc.Status != state.NotifyDelivered {
				t.Errorf("%+v %v", rc, err)
				return
			}
			r.e.redact("x")
		}
	}()
	wg.Wait()
}
