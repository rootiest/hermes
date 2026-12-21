// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFromTailnet(t *testing.T) {
	for addr, want := range map[string]bool{
		"100.108.171.110:4000":    true,
		"100.64.0.1:1":            true,
		"100.127.255.255:1":       true,
		"127.0.0.1:5000":          true,
		"[::1]:5000":              true,
		"[fd7a:115c:a1e0::1]:80":  true,
		"[::ffff:100.100.1.1]:80": true,
		"100.128.0.1:1":           false,
		"192.168.1.20:5000":       false,
		"203.0.113.48:443":        false,
		"[2001:db8::1]:80":        false,
		"not an address":          false,
	} {
		if got := FromTailnet(addr); got != want {
			t.Errorf("FromTailnet(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestTailnetOnlyRefusesOthers(t *testing.T) {
	h := TailnetOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	for addr, want := range map[string]int{"100.70.1.2:5": http.StatusOK, "192.168.1.9:5": http.StatusForbidden} {
		r := httptest.NewRequest(http.MethodGet, "/vitals", nil)
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: %d, want %d", addr, w.Code, want)
		}
	}
}
