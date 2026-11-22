// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package registry asks an image registry, over the Docker Registry HTTP API v2, which tags a repository has and what a tag points at, without
// pulling anything (hermes #277). It asks as anyone: on a 401 it takes the anonymous bearer token the registry's challenge names (Docker Hub's
// auth.docker.io, ghcr.io, quay.io, ...), which public images allow. A manifest is asked for with HEAD, which Docker Hub does not count as a pull.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/imageref"
)

// ErrNotFound is a repository or tag the registry does not have, or will not show to anyone (Docker Hub answers 401 for a repository that does
// not exist).
var ErrNotFound = errors.New("not found")

// maxPages bounds a tag list (a page is up to 1000 tags; ghcr.io's immich-server has 34,000 commit and PR tags, its machine-learning image more
// than 200,000, not in order).
const maxPages = 50

// ErrTooMany is a tag list longer than maxPages pages: not all of it was read, so it cannot say which versions exist.
var ErrTooMany = fmt.Errorf("the registry lists more than %d tags", maxPages*1000)

// manifestTypes are the manifests a HEAD accepts, so the digest is the one Docker pulls by (an index for a multi-platform image).
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// Client asks registries, and remembers what it was told for its lifetime (one plan).
type Client struct {
	HTTP *http.Client
	// Base is the URL a registry host is reached at (default https://host); the tests point it at a local server.
	Base func(host string) string
	// Sleep waits before asking again after a 429 (default: a timer); the tests skip it.
	Sleep func(ctx context.Context, d time.Duration) error

	mu      sync.Mutex
	tokens  map[string]string   // host/path -> bearer token
	tags    map[string][]string // host/path -> tags
	digests map[string]string   // host/path:tag -> sha256:...
}

// New is a client with a 20 second timeout per request.
func New() *Client {
	return &Client{HTTP: &http.Client{Timeout: 20 * time.Second}}
}

// Locate is the registry host and repository path of an image reference: a first component with a dot or a colon, or localhost, is a host;
// anything else is Docker Hub (registry-1.docker.io), where a one-component name is an official image under library/.
func Locate(ref string) (host, path string) {
	repo := imageref.Repo(ref)
	first, rest, found := strings.Cut(repo, "/")
	if found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		host, path = first, rest
	} else {
		host, path = "registry-1.docker.io", repo
	}
	if host == "docker.io" || host == "index.docker.io" {
		host = "registry-1.docker.io"
	}
	if host == "registry-1.docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	return host, path
}

// Tags lists every tag of ref's repository.
func (c *Client) Tags(ctx context.Context, ref string) ([]string, error) {
	host, path := Locate(ref)
	key := host + "/" + path
	c.mu.Lock()
	if t, ok := c.tags[key]; ok {
		c.mu.Unlock()
		return t, nil
	}
	c.mu.Unlock()
	var all []string
	next := c.base(host) + "/v2/" + path + "/tags/list?n=1000"
	for page := 0; next != "" && page < maxPages; page++ {
		resp, err := c.do(ctx, http.MethodGet, next, host, path, "")
		if err != nil {
			return nil, err
		}
		var body struct {
			Tags []string `json:"tags"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&body)
		link := resp.Header.Get("Link")
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("the tag list of %s: %w", key, err)
		}
		all = append(all, body.Tags...)
		next = nextPage(c.base(host), link)
	}
	if next != "" {
		return nil, fmt.Errorf("%s: %w: not all were read", key, ErrTooMany)
	}
	c.mu.Lock()
	if c.tags == nil {
		c.tags = map[string][]string{}
	}
	c.tags[key] = all
	c.mu.Unlock()
	return all, nil
}

// Digest is what tag points at in ref's repository now (sha256:..., the digest Docker pulls it by).
func (c *Client) Digest(ctx context.Context, ref, tag string) (string, error) {
	host, path := Locate(ref)
	key := host + "/" + path + ":" + tag
	c.mu.Lock()
	if d, ok := c.digests[key]; ok {
		c.mu.Unlock()
		return d, nil
	}
	c.mu.Unlock()
	resp, err := c.do(ctx, http.MethodHead, c.base(host)+"/v2/"+path+"/manifests/"+tag, host, path, manifestTypes)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	d := resp.Header.Get("Docker-Content-Digest")
	if !strings.HasPrefix(d, "sha256:") {
		return "", fmt.Errorf("%s/%s:%s: the registry gave no digest", host, path, tag)
	}
	c.mu.Lock()
	if c.digests == nil {
		c.digests = map[string]string{}
	}
	c.digests[key] = d
	c.mu.Unlock()
	return d, nil
}

func (c *Client) pause(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) base(host string) string {
	if c.Base != nil {
		return c.Base(host)
	}
	return "https://" + host
}

// do sends a request with the repository's token, and on a 401 takes a new anonymous token from the challenge and sends it again.
func (c *Client) do(ctx context.Context, method, u, host, path, accept string) (*http.Response, error) {
	key := host + "/" + path
	authed, waits := false, 0
	for {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		c.mu.Lock()
		tok := c.tokens[key]
		c.mu.Unlock()
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			return resp, nil
		case resp.StatusCode == http.StatusUnauthorized && !authed:
			authed = true
			challenge := resp.Header.Get("WWW-Authenticate")
			resp.Body.Close()
			tok, err := c.token(ctx, challenge, path)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			c.mu.Lock()
			if c.tokens == nil {
				c.tokens = map[string]string{}
			}
			c.tokens[key] = tok
			c.mu.Unlock()
			continue
		case resp.StatusCode == http.StatusTooManyRequests && waits < 4:
			// ghcr.io limits a fast walk through a long tag list; a short pause is enough
			resp.Body.Close()
			waits++
			if err := c.pause(ctx, time.Duration(1<<waits)*time.Second); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized:
			resp.Body.Close()
			return nil, fmt.Errorf("%s: %w (%s)", key, ErrNotFound, resp.Status)
		default:
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
			resp.Body.Close()
			return nil, fmt.Errorf("%s: the registry answered %s: %s", key, resp.Status, strings.TrimSpace(string(b)))
		}
	}
}

// token is the anonymous pull token a Bearer challenge names (realm, service, and the repository's pull scope).
func (c *Client) token(ctx context.Context, challenge, path string) (string, error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("the registry wants %q credentials: only public images can be asked", scheme)
	}
	p := parseParams(params)
	if p["realm"] == "" {
		return "", errors.New("the registry's challenge names no realm")
	}
	q := url.Values{}
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	q.Set("scope", "repository:"+path+":pull")
	sep := "?"
	if strings.Contains(p["realm"], "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p["realm"]+sep+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the anonymous token: %s", resp.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", fmt.Errorf("the anonymous token: %w", err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", errors.New("the anonymous token is empty")
	}
	return t.Token, nil
}

// parseParams reads key="value", key=value pairs of a challenge.
func parseParams(s string) map[string]string {
	out := map[string]string{}
	for s != "" {
		s = strings.TrimLeft(s, " ,")
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			end := strings.Index(rest[1:], `"`)
			if end < 0 {
				v, s = rest[1:], ""
			} else {
				v, s = rest[1:end+1], rest[end+2:]
			}
		} else {
			v, s, _ = strings.Cut(rest, ",")
		}
		out[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return out
}

// nextPage is the URL of the next page a Link header names (`</v2/x/tags/list?last=y&n=1000>; rel="next"`), "" when there is none.
func nextPage(base, link string) string {
	if !strings.Contains(link, `rel="next"`) {
		return ""
	}
	start, end := strings.Index(link, "<"), strings.Index(link, ">")
	if start < 0 || end < start {
		return ""
	}
	u := link[start+1 : end]
	if strings.HasPrefix(u, "/") {
		return base + u
	}
	return u
}
