// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package netprobe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Speed is the last speed test: how fast the host downloaded and uploaded a fixed amount from a speed-test server.
type Speed struct {
	Time      time.Time `json:"ts"`
	DownMbps  *float64  `json:"down_mbps,omitempty"`
	UpMbps    *float64  `json:"up_mbps,omitempty"`
	DownBytes int64     `json:"down_bytes"`
	UpBytes   int64     `json:"up_bytes"`
	Error     string    `json:"error,omitempty"` // what failed; a leg that ran still has its figure
}

// SpeedTester runs a speed test against an endpoint speaking Cloudflare's speed-test API: GET <base>/__down?bytes=N sends N bytes, POST <base>/__up takes
// a body. Each leg stops at Limit, and its figure is what moved by then.
type SpeedTester struct {
	Base      string // default https://speed.cloudflare.com
	DownBytes int64
	UpBytes   int64
	Limit     time.Duration // per leg, default 20s
	HTTP      *http.Client
	Now       func() time.Time
}

// DefaultSpeedBase is the speed-test endpoint used when none is given.
const DefaultSpeedBase = "https://speed.cloudflare.com"

func (s *SpeedTester) base() string {
	if s.Base != "" {
		return strings.TrimRight(s.Base, "/")
	}
	return DefaultSpeedBase
}

func (s *SpeedTester) limit() time.Duration {
	if s.Limit > 0 {
		return s.Limit
	}
	return 20 * time.Second
}

func (s *SpeedTester) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{} // each leg has its own deadline
}

// Run runs the download leg, then the upload leg.
func (s *SpeedTester) Run(ctx context.Context) Speed {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	out := Speed{Time: now().UTC()}
	var errs []string
	if n, secs, err := s.down(ctx); n > 0 && secs > 0 {
		out.DownBytes, out.DownMbps = n, mbps(n, secs)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			errs = append(errs, "download: "+err.Error())
		}
	} else if err != nil {
		errs = append(errs, "download: "+err.Error())
	}
	if ctx.Err() == nil {
		if n, secs, err := s.up(ctx); err == nil && secs > 0 {
			out.UpBytes, out.UpMbps = n, mbps(n, secs)
		} else if err != nil {
			errs = append(errs, "upload: "+err.Error())
		}
	}
	out.Error = strings.Join(errs, "; ")
	return out
}

func mbps(n int64, secs float64) *float64 {
	v := math.Round(float64(n)*8/secs/1e6*10) / 10
	return &v
}

// down fetches DownBytes and counts what arrived, from the first byte of the body to the last (the connection and the server's first answer are not the
// line's speed). A leg cut short by its limit still reports what it read.
func (s *SpeedTester) down(ctx context.Context) (int64, float64, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limit())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base()+"/__down?bytes="+strconv.FormatInt(s.DownBytes, 10), nil)
	if err != nil {
		return 0, 0, err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	buf := make([]byte, 64<<10)
	var n int64
	var start time.Time
	for {
		k, err := resp.Body.Read(buf)
		if k > 0 && start.IsZero() {
			start = time.Now()
			k = 0 // the first chunk starts the clock; it is not counted, so the figure is what flowed while the clock ran
		}
		n += int64(k)
		if err != nil {
			secs := 0.0
			if !start.IsZero() {
				secs = time.Since(start).Seconds()
			}
			if errors.Is(err, io.EOF) {
				return n, secs, nil
			}
			if ctx.Err() != nil {
				return n, secs, context.DeadlineExceeded
			}
			return n, secs, err
		}
	}
}

// up posts UpBytes and times it until the server answers.
func (s *SpeedTester) up(ctx context.Context) (int64, float64, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limit())
	defer cancel()
	body := bytes.NewReader(make([]byte, s.UpBytes))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base()+"/__up", body)
	if err != nil {
		return 0, 0, err
	}
	req.ContentLength = s.UpBytes
	req.Header.Set("Content-Type", "application/octet-stream")
	start := time.Now()
	resp, err := s.client().Do(req)
	if err != nil {
		return 0, 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	secs := time.Since(start).Seconds()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return s.UpBytes, secs, nil
}
