// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package forge asks the forge a project is developed on (GitHub, or Gitea at gitea.com and codeberg.org) for its releases and, on GitHub, its
// published security advisories, and says whether an advisory covers a version. It asks as anyone: GitHub allows 60 requests an hour from one
// address, so answers are kept for a while (TTL).
package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Repo is a repository on a forge.
type Repo struct{ Host, Owner, Name string }

func (r Repo) String() string { return r.Host + "/" + r.Owner + "/" + r.Name }

// URL is the repository's page.
func (r Repo) URL() string { return "https://" + r.String() }

var hosts = map[string]bool{"github.com": true, "gitea.com": true, "codeberg.org": true}

// ParseRepo reads github.com/owner/name, with or without a scheme, git+ or .git. ok is false for anything else.
func ParseRepo(s string) (Repo, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "git+")
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !hosts[strings.ToLower(u.Host)] {
		return Repo{}, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return Repo{}, false
	}
	r := Repo{Host: strings.ToLower(u.Host), Owner: parts[0], Name: strings.TrimSuffix(parts[1], ".git")}
	return r, r.Owner != "" && r.Name != ""
}

// Release is one published release.
type Release struct {
	Tag        string `json:"tag_name"`
	Body       string `json:"body"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// Advisory is one published security advisory of a repository.
type Advisory struct {
	ID        string    `json:"ghsa_id"`
	Severity  string    `json:"severity"` // low, medium, high or critical
	Summary   string    `json:"summary"`
	URL       string    `json:"html_url"`
	Published time.Time `json:"published_at"`
	Withdrawn *string   `json:"withdrawn_at"`
	Vulns     []Vuln    `json:"vulnerabilities"`
}

// Vuln is one range of versions an advisory covers, as its author wrote it.
type Vuln struct {
	Package Package `json:"package"`
	Range   string  `json:"vulnerable_version_range"`
	Patched string  `json:"patched_versions"`
}

// Package is what the range is about, when a repository holds several.
type Package struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
}

// Client asks forges and keeps each answer for TTL. Failures are not kept.
type Client struct {
	HTTP *http.Client
	TTL  time.Duration
	Now  func() time.Time
	// Base is the API's URL for a forge host; the tests point it at a local server.
	Base func(host string) string

	mu   sync.Mutex
	kept map[string]answer
}

type answer struct {
	body []byte
	next string // the URL of the next page, "" on the last
	at   time.Time
}

// advisoryPages is how many pages of 100 advisories are read. The largest known list has 3 (Gitea); each page is one of GitHub's 60 requests an hour.
const advisoryPages = 10

// New is a client with a 20 second timeout per request that keeps answers for six hours.
func New() *Client {
	return &Client{HTTP: &http.Client{Timeout: 20 * time.Second}, TTL: 6 * time.Hour, Now: time.Now, Base: apiBase}
}

func apiBase(host string) string {
	if host == "github.com" {
		return "https://api.github.com"
	}
	return "https://" + host + "/api/v1"
}

// Releases are the repository's newest published releases (one page: 100 on GitHub, 50 on Gitea), without drafts and pre-releases.
func (c *Client) Releases(ctx context.Context, r Repo) ([]Release, error) {
	q := "?per_page=100"
	if r.Host != "github.com" {
		q = "?limit=50"
	}
	var all, out []Release
	if _, err := c.get(ctx, r, c.repoURL(r)+"/releases"+q, &all); err != nil {
		return nil, err
	}
	for _, x := range all {
		if !x.Draft && !x.Prerelease {
			out = append(out, x)
		}
	}
	return out, nil
}

// Advisories are the repository's published advisories, newest first. Only GitHub has them: none, and no error, elsewhere. When the list could not
// be read to its end, those that were read come with the error.
func (c *Client) Advisories(ctx context.Context, r Repo) ([]Advisory, error) {
	if r.Host != "github.com" {
		return nil, nil
	}
	var out []Advisory
	u := c.repoURL(r) + "/security-advisories?per_page=100&state=published&sort=published&direction=desc"
	for n := 0; n < advisoryPages; n++ {
		var page []Advisory
		next, err := c.get(ctx, r, u, &page)
		if err != nil {
			if n > 0 {
				err = fmt.Errorf("only the newest %d were read: %w", n*100, err)
			}
			return out, err
		}
		for _, a := range page {
			if a.Withdrawn == nil {
				out = append(out, a)
			}
		}
		if next == "" {
			return out, nil
		}
		if u, err = nextPage(next, u); err != nil {
			return out, fmt.Errorf("only the newest %d were read: %w", (n+1)*100, err)
		}
	}
	return out, fmt.Errorf("only the newest %d were read, there are more", advisoryPages*100)
}

func (c *Client) repoURL(r Repo) string {
	return c.Base(r.Host) + "/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name)
}

var nextRE = regexp.MustCompile(`<([^<>]+)>\s*;\s*rel="next"`)

// nextPage is the URL of the page after asked, as the forge named it. One on another host is refused: only the forge is asked.
func nextPage(next, asked string) (string, error) {
	a, err := url.Parse(asked)
	if err != nil {
		return "", err
	}
	n, err := a.Parse(next)
	if err != nil {
		return "", err
	}
	if n.Scheme != a.Scheme || n.Host != a.Host {
		return "", fmt.Errorf("its next page is on another host (%s)", n.Host)
	}
	return n.String(), nil
}

// get reads the page at u into into, from the kept answers when it is there, and returns the URL of the next page the forge names.
func (c *Client) get(ctx context.Context, r Repo, u string, into any) (string, error) {
	c.mu.Lock()
	a, ok := c.kept[u]
	c.mu.Unlock()
	if !ok || c.Now().Sub(a.at) >= c.TTL {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "hermes")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			if resp.Header.Get("X-Ratelimit-Remaining") == "0" {
				return "", fmt.Errorf("%s: its limit of anonymous requests is reached (HTTP %d)", r.Host, resp.StatusCode)
			}
			return "", fmt.Errorf("%s: HTTP %d", r, resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			return "", err
		}
		a = answer{b, "", c.Now()}
		if m := nextRE.FindStringSubmatch(strings.Join(resp.Header.Values("Link"), ", ")); m != nil {
			a.next = m[1]
		}
		if err := json.Unmarshal(b, into); err != nil {
			return "", fmt.Errorf("%s: %w", r, err)
		}
		c.mu.Lock()
		if c.kept == nil {
			c.kept = map[string]answer{}
		}
		c.kept[u] = a
		c.mu.Unlock()
		return a.next, nil
	}
	return a.next, json.Unmarshal(a.body, into)
}
