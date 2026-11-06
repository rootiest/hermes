// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Where rootiest-icons is read from. The published files are public; the repository is private since 2026-11-05, so Gitea's API needs a token
// that can read it (DefaultTokenFile, or HERMES_GITEA_TOKEN on a workstation).
const (
	DefaultPagesURL = "https://pages.rootiest.fyi/icons/"
	DefaultAPIURL   = "https://git.rootiest.dev/api/v1/repos/rootiest/rootiest-icons"
	// DefaultTokenFile holds the host's Gitea token (the read-only `hermes` user's), relative to the home directory. Only API requests carry it.
	DefaultTokenFile = ".config/hermes/gitea-token"
)

// MaxFileBytes is the most a file is read for: an icon is far smaller, and a bigger answer is a mistake or an attack.
const MaxFileBytes = 8 << 20

// ErrNotFound is returned when the file is not in rootiest-icons (a 404 from the server that publishes it).
var ErrNotFound = errors.New("not in rootiest-icons")

// Commit is one commit of rootiest-icons.
type Commit struct {
	SHA     string
	Date    time.Time
	Message string // the first line
}

// Fetcher reads rootiest-icons: files from where they are published, commits from Gitea's API. Zero values of the URLs use the defaults.
type Fetcher struct {
	HTTP     *http.Client
	PagesURL string // where icons/ is published, ending in a slash
	APIURL   string // Gitea's API for the repository
	// Token is sent to Gitea's API, never to PagesURL. When it is empty, TokenFile is read on each API request (so a new token needs no restart):
	// a missing file means no token, and a file that group or others can read is refused.
	Token     string
	TokenFile string
}

func (f *Fetcher) client() *http.Client {
	if f.HTTP != nil {
		return f.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (f *Fetcher) pages() string {
	if f.PagesURL != "" {
		return f.PagesURL
	}
	return DefaultPagesURL
}

func (f *Fetcher) api() string {
	if f.APIURL != "" {
		return strings.TrimRight(f.APIURL, "/")
	}
	return DefaultAPIURL
}

// escapePath escapes each segment of a slash-separated path.
func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func (f *Fetcher) get(ctx context.Context, u string) (*http.Response, error) {
	return f.do(ctx, u, "")
}

func (f *Fetcher) do(ctx context.Context, u, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hermes-icons")
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	return f.client().Do(req)
}

// token is the Gitea token for API requests: Token, else TokenFile's content, else none.
func (f *Fetcher) token() (string, error) {
	if f.Token != "" || f.TokenFile == "" {
		return f.Token, nil
	}
	fi, err := os.Stat(f.TokenFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("the Gitea token: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("the Gitea token %s can be read by group or others (chmod 600 it)", f.TokenFile)
	}
	b, err := os.ReadFile(f.TokenFile)
	if err != nil {
		return "", fmt.Errorf("the Gitea token: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// apiGet is a request to Gitea's API, with the token when there is one. anonymous is true when none was sent: a private repository then answers 404.
func (f *Fetcher) apiGet(ctx context.Context, u string) (resp *http.Response, anonymous bool, err error) {
	t, err := f.token()
	if err != nil {
		return nil, false, err
	}
	resp, err = f.do(ctx, u, t)
	return resp, t == "", err
}

// noTokenHint explains a 404 from the API to a request that carried no token.
const noTokenHint = "Gitea answered 404 to a request without a token; rootiest-icons is private, so Hermes needs one (" + DefaultTokenFile + ")"

// read returns at most MaxFileBytes of a response, and an error for a larger one.
func read(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxFileBytes {
		return nil, fmt.Errorf("larger than %d bytes", MaxFileBytes)
	}
	return b, nil
}

// Sum is the hex SHA-256 of bytes.
func Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Hash is the SHA-256 of the file as published at the public icons URL.
func (f *Fetcher) Hash(ctx context.Context, source string) (string, error) {
	b, err := f.File(ctx, source)
	if err != nil {
		return "", err
	}
	return Sum(b), nil
}

// File is the file as published at the public icons URL.
func (f *Fetcher) File(ctx context.Context, source string) ([]byte, error) {
	resp, err := f.get(ctx, f.pages()+escapePath(source))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%s: %s", source, resp.Status)
	}
	b, err := read(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return b, nil
}

type apiCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message   string `json:"message"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

func (c apiCommit) commit() Commit {
	msg, _, _ := strings.Cut(c.Commit.Message, "\n")
	return Commit{SHA: c.SHA, Date: c.Commit.Committer.Date.UTC(), Message: strings.TrimSpace(msg)}
}

// commitsFor asks for the newest commit that changed icons/<source>, at or before until when that is set. The server's limit is advisory, so only the first is used.
func (f *Fetcher) commitsFor(ctx context.Context, source string, until time.Time) (*Commit, error) {
	q := url.Values{"path": {"icons/" + source}, "limit": {"1"}, "stat": {"false"}, "verification": {"false"}, "files": {"false"}}
	if !until.IsZero() {
		q.Set("until", until.UTC().Format(time.RFC3339))
	}
	resp, anonymous, err := f.apiGet(ctx, f.api()+"/commits?"+q.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound && anonymous:
		return nil, fmt.Errorf("commits of %s: %s", source, noTokenHint)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("commits of %s: %s", source, resp.Status)
	}
	b, err := read(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("commits of %s: %w", source, err)
	}
	var list []apiCommit
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("commits of %s: %w", source, err)
	}
	if len(list) == 0 {
		return nil, nil
	}
	c := list[0].commit()
	return &c, nil
}

// LastCommit is the newest commit that changed the file, or ErrNotFound if no commit touched it.
func (f *Fetcher) LastCommit(ctx context.Context, source string) (Commit, error) {
	c, err := f.commitsFor(ctx, source, time.Time{})
	if err != nil {
		return Commit{}, err
	}
	if c == nil {
		return Commit{}, ErrNotFound
	}
	return *c, nil
}

// CommitAt is the newest commit at or before until that changed the file (for a baseline: the file as it was at a moment, not as it is now).
func (f *Fetcher) CommitAt(ctx context.Context, source string, until time.Time) (Commit, error) {
	c, err := f.commitsFor(ctx, source, until)
	if err != nil {
		return Commit{}, err
	}
	if c == nil {
		return Commit{}, ErrNotFound
	}
	return *c, nil
}

// HashAt is the SHA-256 of the file as it was at a commit, read through the repository's raw endpoint.
func (f *Fetcher) HashAt(ctx context.Context, source, sha string) (string, error) {
	resp, anonymous, err := f.apiGet(ctx, f.api()+"/raw/"+escapePath("icons/"+source)+"?ref="+url.QueryEscape(sha))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound && anonymous:
		// Not at that commit, or a private repository: without a token Gitea cannot tell us which.
		return "", fmt.Errorf("%s at %.8s: %w (or %s)", source, sha, ErrNotFound, noTokenHint)
	case resp.StatusCode == http.StatusNotFound:
		return "", ErrNotFound
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("%s at %.8s: %s", source, sha, resp.Status)
	}
	b, err := read(resp.Body)
	if err != nil {
		return "", fmt.Errorf("%s at %.8s: %w", source, sha, err)
	}
	return Sum(b), nil
}
