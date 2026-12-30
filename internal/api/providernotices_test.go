// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestProviderNoticesAreForHostsOnly(t *testing.T) {
	const q = "/v1/provider-notices"
	serve := func(context.Context) (any, error) { return map[string]bool{"sending": true}, nil }
	s := newServer(t, asHost{}, true)
	if rec := get(t, s, q); rec.Code != http.StatusNotImplemented {
		t.Errorf("a host that watches nothing: %d, want 501", rec.Code)
	}
	s.ProviderNotices = serve
	if rec := get(t, s, q); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sending": true`) {
		t.Errorf("a host: %d %s", rec.Code, rec.Body.String())
	}
	for who, auth := range map[string]Authorizer{"a device": allowAll{}, "unknown": denyAll{}} {
		s := newServer(t, auth, true)
		s.ProviderNotices = serve
		if rec := get(t, s, q); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", who, rec.Code)
		}
	}
}
