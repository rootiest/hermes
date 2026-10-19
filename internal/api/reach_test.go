// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type asHost struct{}

func (asHost) Identify(*http.Request) (Identity, bool) {
	return Identity{Name: "beta", Kind: "host"}, true
}

func TestReachIsASecondOpinionForHostsOnly(t *testing.T) {
	s := newServer(t, asHost{}, true)
	var pinged []string
	up := true
	s.Reach = func(_ context.Context, addr string) error {
		pinged = append(pinged, addr)
		if up {
			return nil
		}
		return errors.New("timeout")
	}
	rec := get(t, s, "/v1/reach?target=beta")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"reachable": true`) || len(pinged) != 1 || pinged[0] != "100.64.0.2" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), pinged)
	}
	up = false
	if rec = get(t, s, "/v1/reach?target=beta"); !strings.Contains(rec.Body.String(), `"reachable": true`) || len(pinged) != 1 {
		t.Errorf("a result is reused for a while (no ping loop): %s %v", rec.Body.String(), pinged)
	}
	for _, q := range []string{"/v1/reach?target=alpha", "/v1/reach?target=zeus", "/v1/reach?target=100.64.0.2", "/v1/reach"} {
		if rec := get(t, s, q); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 (only another host of the manifest)", q, rec.Code)
		}
	}
	if rec := get(t, newServer(t, allowAll{}, true), "/v1/reach?target=beta"); rec.Code != http.StatusForbidden {
		t.Errorf("a device: %d, want 403", rec.Code)
	}
	if rec := get(t, newServer(t, denyAll{}, true), "/v1/reach?target=beta"); rec.Code != http.StatusForbidden {
		t.Errorf("unknown: %d, want 403", rec.Code)
	}
	if rec := get(t, newServer(t, asHost{}, true), "/v1/reach?target=beta"); rec.Code != http.StatusNotImplemented {
		t.Errorf("no Reach: %d", rec.Code)
	}
}
