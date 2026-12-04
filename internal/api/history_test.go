// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHistoryIsForHostsOnlyAndRateLimited(t *testing.T) {
	s := newServer(t, asHost{}, true)
	var asked []time.Time
	s.History = func(_ context.Context, since time.Time) (any, error) {
		asked = append(asked, since)
		return map[string]string{"host": "alpha"}, nil
	}
	since := time.Now().Add(-7 * 24 * time.Hour).Unix()
	q := "/v1/history?since=" + strconv.FormatInt(since, 10)
	rec := get(t, s, q)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"host": "alpha"`) || len(asked) != 1 || asked[0].Unix() != since {
		t.Fatalf("%d %s %v", rec.Code, rec.Body.String(), asked)
	}
	if rec := get(t, s, q); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || len(asked) != 1 {
		t.Errorf("a second ask at once: %d, %d reads", rec.Code, len(asked))
	}
	s.historyAt = time.Time{}
	future := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	for _, bad := range []string{"/v1/history", "/v1/history?since=soon", "/v1/history?since=0", "/v1/history?since=" + future} {
		if rec := get(t, s, bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", bad, rec.Code)
		}
	}
	if rec := get(t, newServer(t, allowAll{}, true), q); rec.Code != http.StatusForbidden {
		t.Errorf("a device: %d, want 403", rec.Code)
	}
	if rec := get(t, newServer(t, denyAll{}, true), q); rec.Code != http.StatusForbidden {
		t.Errorf("unknown: %d, want 403", rec.Code)
	}
	if rec := get(t, newServer(t, asHost{}, true), q); rec.Code != http.StatusNotImplemented {
		t.Errorf("no state database: %d, want 501", rec.Code)
	}
}
