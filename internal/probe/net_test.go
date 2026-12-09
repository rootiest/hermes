// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNetPage(t *testing.T) {
	get := func(s *Server) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/net.json", nil))
		return w
	}
	if w := get(&Server{}); w.Code != http.StatusNotFound {
		t.Errorf("a host without the probe: %d", w.Code)
	}
	if w := get(&Server{Net: func() []byte { return nil }}); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Errorf("before the first measurement: %d %q", w.Code, w.Body.String())
	}
	w := get(&Server{Net: func() []byte { return []byte(`{"host":"a"}`) }})
	if w.Code != http.StatusOK || w.Body.String() != `{"host":"a"}` || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("%d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
}
