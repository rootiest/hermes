// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package statuspage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// A host posts and withdraws its own maintenance notices (docs/maintenance.md, "A notice on the status page"). One that holds the status page's token does it itself; one
// that does not asks a host running the page, which does it with its own token: POST /v1/status/relay, signed with the asking host's key.

// RelayPath is where a host running the page takes a notice from another host.
const RelayPath = "/v1/status/relay"

// MaxRelayUntil is the furthest ahead a relayed notice may be set to withdraw itself. Every relayed notice has an until, so one a host forgot, or posted from a key it
// should not have, leaves the page within a week whatever happens to that host.
const MaxRelayUntil = 7 * 24 * time.Hour

// RelayRequest is the body of POST /v1/status/relay: a post, or the id to withdraw.
type RelayRequest struct {
	Post     *Message `json:"post,omitempty"`
	Withdraw string   `json:"withdraw,omitempty"`
}

// NoticeResult is how posting or withdrawing a notice went, and the answer of POST /v1/status/relay. Text says it in words. For a post, OK is every page having it and
// Some at least one; for a withdrawal, OK is no page showing it any more (withdrawn, or never had it), and Some the same as OK.
type NoticeResult struct {
	Text string `json:"text"`
	OK   bool   `json:"ok"`
	Some bool   `json:"some"`
}

// NoticeID makes the id of a notice that host posts. The host's name comes first, which is how a relaying host knows the notice is the caller's to withdraw.
func NoticeID(host string) string { return host + "-" + NewID() }

// OwnsNotice says whether an id is one host may post or withdraw through a relay.
func OwnsNotice(host, id string) bool {
	rest, ok := strings.CutPrefix(id, host+"-")
	return ok && rest != "" && !strings.Contains(rest, "/")
}

// CheckRelayed checks a notice a host asks to have posted, before any page sees it: its id is the host's, it says when it ends, within MaxRelayUntil of now, and it is
// plain text, with no title and no link: a maintenance notice has neither, and a host must not get another's token to put a link in front of everyone.
func CheckRelayed(host string, m Message, now time.Time) error {
	switch {
	case !OwnsNotice(host, m.ID):
		return fmt.Errorf("a notice from %s has an id that starts with %q", host, host+"-")
	case m.Until.IsZero():
		return errors.New("a relayed notice must have an until")
	case !m.Until.After(now):
		return errors.New("its until has passed")
	case m.Until.Sub(now) > MaxRelayUntil:
		return fmt.Errorf("its until is more than %s away", MaxRelayUntil)
	case m.Title != "" || m.Link != "":
		return errors.New("a relayed notice has no title and no link")
	}
	return nil
}

// Noticer posts and withdraws a notice, and says how it went and whether every page did it.
type Noticer interface {
	PostNotice(ctx context.Context, m Message) NoticeResult
	WithdrawNotice(ctx context.Context, id string) NoticeResult
}

// PostNotice puts a notice on every page, with no notification.
func (c *Client) PostNotice(ctx context.Context, m Message) NoticeResult {
	m.Wake = false
	results := c.Post(ctx, m)
	text, ok := ReportPost(m, results)
	done, _, _ := split(results)
	return NoticeResult{Text: text, OK: ok, Some: len(done) > 0}
}

// WithdrawNotice withdraws a notice on every page. A page that never had it counts as done: a notice that is on no page is withdrawn.
func (c *Client) WithdrawNotice(ctx context.Context, id string) NoticeResult {
	results := c.Delete(ctx, id)
	text, _ := ReportDelete(id, results)
	_, failed, _ := split(results)
	return NoticeResult{Text: text, OK: len(failed) == 0, Some: len(failed) == 0}
}

// Relay asks the hosts running the page to post and withdraw this host's notices, the first that answers. Posting and withdrawing are the same whoever does them again (the
// id is made here), so asking the next host after one that did not answer cannot make two notices.
type Relay struct {
	Hosts []Page // the Hermes APIs of the hosts running the page (HostsOf)
	// Sign signs a request to target with this host's key.
	Sign func(req *http.Request, body []byte, target string) error
	HTTP *http.Client // nil: a client with the usual timeout
}

func (r *Relay) PostNotice(ctx context.Context, m Message) NoticeResult {
	m.Wake = false
	return r.ask(ctx, RelayRequest{Post: &m})
}

func (r *Relay) WithdrawNotice(ctx context.Context, id string) NoticeResult {
	return r.ask(ctx, RelayRequest{Withdraw: id})
}

func (r *Relay) ask(ctx context.Context, rq RelayRequest) NoticeResult {
	body, err := json.Marshal(rq)
	if err != nil {
		return NoticeResult{Text: err.Error()}
	}
	hc := r.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: requestTimeout + 5*time.Second} // the relaying host itself waits on the pages
	}
	var tried []string
	for _, h := range r.Hosts {
		ans, err := r.askOne(ctx, hc, h, body)
		if err == nil {
			ans.Text = fmt.Sprintf("%s (through %s)", ans.Text, h.Host)
			return ans
		}
		tried = append(tried, h.Host+": "+err.Error())
	}
	if len(tried) == 0 {
		return NoticeResult{Text: "No host runs the status page in the manifest."}
	}
	return NoticeResult{Text: "No host running the status page took it: " + strings.Join(tried, "; ")}
}

func (r *Relay) askOne(ctx context.Context, hc *http.Client, h Page, body []byte) (NoticeResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL+RelayPath, bytes.NewReader(body))
	if err != nil {
		return NoticeResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.Sign != nil {
		if err := r.Sign(req, body, h.Host); err != nil {
			return NoticeResult{}, fmt.Errorf("signing the request: %w", err)
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return NoticeResult{}, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var ans NoticeResult
	if resp.StatusCode != http.StatusOK || json.Unmarshal(out, &ans) != nil || ans.Text == "" {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			return NoticeResult{}, fmt.Errorf("%s (%d)", e.Error, resp.StatusCode)
		}
		return NoticeResult{}, fmt.Errorf("answered %d", resp.StatusCode)
	}
	return ans, nil
}
