// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package forge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/imagever"
)

func TestParseRepo(t *testing.T) {
	for in, want := range map[string]string{
		"github.com/thedevs-network/kutt":            "github.com/thedevs-network/kutt",
		"https://github.com/laurent22/joplin.git":    "github.com/laurent22/joplin",
		"git+https://GitHub.com/Luligu/matterbridge": "github.com/Luligu/matterbridge",
		"https://gitea.com/gitea/gitea-mcp":          "gitea.com/gitea/gitea-mcp",
		"https://example.org/a/b":                    "",
		"github.com/only-owner":                      "",
		"":                                           "",
	} {
		r, ok := ParseRepo(in)
		if got := r.String(); ok != (want != "") || (ok && got != want) {
			t.Errorf("ParseRepo(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
}

// The ranges are ones real advisories use.
func TestAffectsReadsTheRangesAuthorsWrite(t *testing.T) {
	for _, c := range []struct {
		cur, rng, patched string
		want              Verdict
	}{
		{"v3.2.7-longurl", ">= 3.0.0, <= 3.2.7", "", Yes},
		{"v3.2.8-longurl", ">= 3.0.0, <= 3.2.7", "", No},
		{"v3.4.0", "< 3.5.0", "3.5.0", Yes},
		{"v2.19.3", "<= v2.19.2", "v2.19.3", No},
		{"2.17.5", "<2.17.6", "2.17.6", Yes},
		{"1.22.5", "<= 1.22.4", "1.22.5", No},
		{"3.7.10", "3.7.10", "", Yes},
		{"3.7.11", "3.7.10", "", No},
		{"2.0.22", "1.5-1.6.13, 2.0-2.0.22, 2.1.0-2.1.2", "2.0.23, 2.1.3", Yes},
		{"2.0.23", "1.5-1.6.13, 2.0-2.0.22, 2.1.0-2.1.2", "2.0.23, 2.1.3", No},
		{"0.8.6", "< 0.8.6-rc1", "0.8.6", No},
		{"9.2.0", "<= 9.2.0-rc2", "", No},
		{"2.4.0", ">= 2.0.0", "2.4.1", Yes},
		{"2.4.1", ">= 2.0.0", "2.4.1", No},
		{"3.8.1", "current dev", ">= v3.7", No},
		{"3.7.6", "current dev", ">= v3.7", Unclear},
		{"3.7.6", "current dev", "", Unclear},
		{"3.7.6", "", "", Unclear},
		{"3.7.6", "", "3.8.0", Yes},
		{"16.16-alpine", "< 16.16.0", "", No},
		{"9.2.2", ">= 7.2", "7.2.9, 8.0.3, 8.1.1", No},
		{"8.0.2", ">= 7.2", "7.2.9, 8.0.3, 8.1.1", Yes},
		{"8.0.4", ">= 7.2", "7.2.9, 8.0.3, 8.1.1", No},
		{"9.1.1", "<= 9.1.1, <= 9.0.5, <= 8.1.9, <= 8.0.10", "9.1.2, 9.0.6, 8.1.10, 8.0.11", Yes},
		{"9.0.6", "<= 9.1.1, <= 9.0.5, <= 8.1.9, <= 8.0.10", "9.1.2, 9.0.6, 8.1.10, 8.0.11", No},
		{"8.0.5", "7.2.10 and below, 8.0.5 and below, 8.1.3 and below", "7.2.11 and above, 8.0.6 and above, 8.1.4 and above", Yes},
		{"8.0.6", "7.2.10 and below, 8.0.5 and below, 8.1.3 and below", "7.2.11 and above, 8.0.6 and above, 8.1.4 and above", No},
		{"0.8.7", "<= 0.8.6, < 0.8.8", "0.8.8", Yes},
		{"0.8.8", "= 0.8.7, < 0.8.9", "0.8.9", Yes},
		{"0.8.6", "= 0.8.7, < 0.8.9", "0.8.9", No},
		{"3.0.14", "3.0.13", "3.0.15", Yes},
		{"3.0.12", "3.0.13", "3.0.15", No},
		{"3.7.10", "3.7.10", ">= v3.7", Yes},
		{"1.35.9", "≤ 1.36.0 ", "1.37.0", Yes},
		{"9.0.1", "=>9.0.0, <= 9.0.2", "9.0.3", Yes},
		{"3.4.0", "3.2.2 through 3.5.6", "3.5.7", Yes},
		{"2.3.9", "v2.0.0 - v.2.4.0", "v.2.4.0", Yes},
		{"2.4.0", "v2.0.0 - v.2.4.0", "v.2.4.0", No},
		{"2.6.4", "2.6.x", "2.7.0", Yes},
		{"2.5.4", "2.6.x", "2.7.0", No},
		{"2.9.0", "<=latest", "v3.0.0", Yes},
		{"2.40.0", ">= 2.18.4, < 2.45.0", "null", Yes},
		{"28.5.0", "none released (only main between #40431 and #41226)", "29.0.0", No}, // GHSA-6pgr-frw3-h28m
		{"28.5.0", "None released", "", No},
		{"28.5.0", "none released on the 27 line, <= 28.5.0", "29.0.0", Yes}, // more than that is said: not read, so the fix decides
		{"28.5.0", "only main", "29.0.0", Yes},
	} {
		cur, ok := imagever.Parse(c.cur)
		if !ok {
			t.Fatal(c.cur)
		}
		if got, _ := (Advisory{Vulns: []Vuln{{Range: c.rng, Patched: c.patched}}}).Affects(cur); got != c.want {
			t.Errorf("%s in %q (fixed %q) = %v, want %v", c.cur, c.rng, c.patched, got, c.want)
		}
	}
}

// One branch's range that covers the version is enough, and its own fix is named.
func TestAffectsLooksAtEveryRange(t *testing.T) {
	a := Advisory{Vulns: []Vuln{{Range: "<= 1.22.4", Patched: "1.22.5"}, {Range: ">= 1.23.0, <= 1.26.0", Patched: "1.26.1"}}}
	cur, _ := imagever.Parse("1.24.0")
	if v, fixed := a.Affects(cur); v != Yes || fixed != "1.26.1" {
		t.Errorf("got %v %q", v, fixed)
	}
}

func TestMentionsSecurity(t *testing.T) {
	for body, want := range map[string]bool{
		"**Important Security Updates**":                          true,
		"This release contains many security related fixes":       true,
		"### 🔒 Security\n\n* Upgrade important dependencies":      true,
		"fixes CVE-2026-125939":                                   true,
		"* BRIDGE-719: Added native TLS certificate installation": false,
		"adds a security key page":                                false,
	} {
		if got := (Release{Body: body}).MentionsSecurity(); got != want {
			t.Errorf("%q = %v", body, got)
		}
	}
}

func TestTheClientKeepsAnswersAndNotFailures(t *testing.T) {
	asked, status := 0, http.StatusForbidden
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(status)
		if strings.Contains(r.URL.Path, "security-advisories") {
			_, _ = w.Write([]byte(`[{"ghsa_id":"GHSA-1","withdrawn_at":null},{"ghsa_id":"GHSA-2","withdrawn_at":"2026-12-01T00:00:00Z"}]`))
			return
		}
		_, _ = w.Write([]byte(`[{"tag_name":"v2"},{"tag_name":"v3-rc1","prerelease":true},{"tag_name":"v4","draft":true}]`))
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	c := New()
	c.Base, c.Now = func(string) string { return srv.URL }, func() time.Time { return now }
	r := Repo{"github.com", "o", "r"}
	if _, err := c.Releases(context.Background(), r); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("a refused request: %v", err)
	}
	status = http.StatusOK
	for range 2 {
		if rel, err := c.Releases(context.Background(), r); err != nil || len(rel) != 1 || rel[0].Tag != "v2" {
			t.Fatalf("releases: %v %v", rel, err)
		}
	}
	if asked != 2 {
		t.Errorf("asked %d times, want 2 (the failure, then once)", asked)
	}
	now = now.Add(7 * time.Hour)
	_, _ = c.Releases(context.Background(), r)
	if asked != 3 {
		t.Errorf("an old answer was used")
	}
	if adv, err := c.Advisories(context.Background(), r); err != nil || len(adv) != 1 || adv[0].ID != "GHSA-1" {
		t.Errorf("advisories: %v %v", adv, err)
	}
	before := asked
	if adv, err := c.Advisories(context.Background(), Repo{"gitea.com", "o", "r"}); err != nil || adv != nil || asked != before {
		t.Errorf("gitea has no advisories: %v %v", adv, err)
	}
}

// pagedForge serves pages of one advisory each, GHSA-1 to GHSA-n; the page in bad answers 500, and link writes the URL of page p.
func pagedForge(t *testing.T, n int, bad *int, link func(base string, p int) string) (*Client, *int) {
	asked := new(int)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked++
		p, _ := strconv.Atoi(r.URL.Query().Get("page"))
		p = max(p, 1)
		if p == *bad {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if p < n {
			w.Header().Set("Link", `<`+link(srv.URL, p-1)+`>; rel="prev", <`+link(srv.URL, p+1)+`>; rel="next"`)
		}
		_, _ = fmt.Fprintf(w, `[{"ghsa_id":"GHSA-%d"}]`, p)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.Base = func(string) string { return srv.URL }
	return c, asked
}

func TestAdvisoriesReadsEveryPage(t *testing.T) {
	// GitHub names the next page by the repository's number, not by its name
	own := func(base string, p int) string {
		return fmt.Sprintf("%s/repositories/7/security-advisories?page=%d", base, p)
	}
	r := Repo{"github.com", "o", "r"}
	bad := 0
	c, asked := pagedForge(t, 3, &bad, own)
	for range 2 {
		if adv, err := c.Advisories(context.Background(), r); err != nil || len(adv) != 3 || adv[2].ID != "GHSA-3" {
			t.Fatalf("%v %v", adv, err)
		}
	}
	if *asked != 3 {
		t.Errorf("asked %d times, want 3: every page is kept, with its next one", *asked)
	}

	// a page that fails: what was read is returned with the error, and only the failed page is asked again
	bad = 2
	c, asked = pagedForge(t, 3, &bad, own)
	if adv, err := c.Advisories(context.Background(), r); err == nil || !strings.Contains(err.Error(), "only the newest 100 were read") || len(adv) != 1 {
		t.Errorf("a failed page: %v %v", adv, err)
	}
	bad = 0
	if adv, err := c.Advisories(context.Background(), r); err != nil || len(adv) != 3 || *asked != 4 {
		t.Errorf("after it: %v %v, asked %d", adv, err, *asked)
	}

	c, asked = pagedForge(t, advisoryPages, &bad, own)
	if adv, err := c.Advisories(context.Background(), r); err != nil || len(adv) != advisoryPages {
		t.Errorf("as many pages as are read: %v %v", adv, err)
	}
	c, asked = pagedForge(t, advisoryPages+1, &bad, own)
	if adv, err := c.Advisories(context.Background(), r); err == nil || !strings.Contains(err.Error(), "there are more") || len(adv) != advisoryPages || *asked != advisoryPages {
		t.Errorf("more pages than are read: %v %v, asked %d", adv, err, *asked)
	}

	c, asked = pagedForge(t, 3, &bad, func(string, int) string { return "https://example.org/x" })
	if adv, err := c.Advisories(context.Background(), r); err == nil || !strings.Contains(err.Error(), "another host") || len(adv) != 1 || *asked != 1 {
		t.Errorf("a next page elsewhere: %v %v", adv, err)
	}
}
