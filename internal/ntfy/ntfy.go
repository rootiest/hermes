// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package ntfy publishes a message to an ntfy topic with the credentials in an env file, the format the bash scripts on the hosts already source
// (NTFY_URL, NTFY_TOPIC, NTFY_TOKEN). It is the first notifier of docs/notify.md in its smallest form: the token is read from the file and never
// appears in an error, a log line or the manifest.
package ntfy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var topicRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Sender publishes to one topic.
type Sender struct {
	URL, Topic, Token string
	HTTP              *http.Client
}

// Message is what is published. Title and Tags are sent as headers, so they must be plain ASCII on one line; Priority is 1 to 5 (0 means the default).
type Message struct {
	Title    string
	Body     string
	Tags     []string
	Priority int
	Click    string // the address a tap on the notification opens, plain ASCII
	Actions  string // the value of the Actions header (ntfy's action buttons), plain ASCII on one line
}

// ParseEnv reads KEY=VALUE lines (blank lines, comments, an optional `export`, and one pair of quotes around a value are allowed).
func ParseEnv(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, sc.Err()
}

// FromEnvFile builds a Sender from an env file. The error never contains a value from the file.
func FromEnvFile(path string) (*Sender, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	env, err := ParseEnv(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s := &Sender{URL: strings.TrimRight(env["NTFY_URL"], "/"), Topic: env["NTFY_TOPIC"], Token: env["NTFY_TOKEN"]}
	if u, err := url.Parse(s.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s: NTFY_URL is missing or not an http(s) URL", path)
	}
	if !topicRE.MatchString(s.Topic) {
		return nil, fmt.Errorf("%s: NTFY_TOPIC is missing or not a plain topic name", path)
	}
	return s, nil
}

func plain(s string) bool {
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

// Send publishes the message.
func (s *Sender) Send(ctx context.Context, m Message) error {
	if !plain(m.Title) || !plain(strings.Join(m.Tags, ",")) || !plain(m.Actions) || !plain(m.Click) {
		return fmt.Errorf("ntfy: a title, tags, actions and a link must be plain ASCII on one line")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/"+s.Topic, strings.NewReader(m.Body))
	if err != nil {
		return err
	}
	if m.Title != "" {
		req.Header.Set("Title", m.Title)
	}
	if len(m.Tags) > 0 {
		req.Header.Set("Tags", strings.Join(m.Tags, ","))
	}
	if m.Actions != "" {
		req.Header.Set("Actions", m.Actions)
	}
	if m.Click != "" {
		req.Header.Set("Click", m.Click)
	}
	if m.Priority > 0 {
		req.Header.Set("Priority", fmt.Sprint(m.Priority))
	}
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	hc := s.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		msg := err.Error()
		if s.Token != "" { // an empty token would match between every character
			msg = strings.ReplaceAll(msg, s.Token, "<token>") // a transport error can carry the URL, never the header, but be sure
		}
		return fmt.Errorf("ntfy: %s", msg)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("ntfy: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}
