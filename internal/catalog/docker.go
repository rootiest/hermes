// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// DefaultSocket is the Docker Engine's Unix socket.
const DefaultSocket = "/var/run/docker.sock"

// Docker is a minimal Docker Engine API client: the handful of read-only calls the catalog needs, over the Unix socket.
type Docker struct {
	hc *http.Client

	mu        sync.Mutex
	digests   map[string][]string // the last image list's answer (RepoDigests)
	digestsOf map[string]bool     // the images in use when it was read
	digestsAt time.Time
}

// NewDocker returns a client for the Engine listening on socket.
func NewDocker(socket string) *Docker {
	return &Docker{hc: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
	}}
}

func (d *Docker) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("docker: GET %s: %s: %s", path, resp.Status, b)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// Only the fields the catalog uses are decoded. In particular the container's Config.Env is never read.

type dockerListItem struct {
	ID string `json:"Id"`
}

type dockerInspect struct {
	ID      string `json:"Id"`
	Name    string `json:"Name"`
	Image   string `json:"Image"` // image ID
	Created string `json:"Created"`
	State   struct {
		Status    string `json:"Status"`
		ExitCode  int    `json:"ExitCode"`
		StartedAt string `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Privileged    bool `json:"Privileged"`
		Memory        int64
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
		PortBindings map[string][]dockerBinding `json:"PortBindings"`
		NetworkMode  string                     `json:"NetworkMode"`
	} `json:"HostConfig"`
	Mounts []struct {
		Source string `json:"Source"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]json.RawMessage `json:"Networks"`
	} `json:"NetworkSettings"`
}

type dockerBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type dockerStats struct {
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

type dockerVersion struct {
	Version string `json:"Version"`
}

// ContainerIDs lists every container, running or not.
func (d *Docker) ContainerIDs(ctx context.Context) ([]string, error) {
	var items []dockerListItem
	if err := d.get(ctx, "/containers/json?all=1", &items); err != nil {
		return nil, err
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	return ids, nil
}

// digestsMaxAge is how old the image list may get while the containers keep using the same images: an image can gain a reference with no
// container changing (a push, or a pull of the same image under another name).
const digestsMaxAge = 10 * time.Minute

// RepoDigests is each local image's repository@sha256 references by image ID: what it was pulled as, so a peer can pull exactly it.
// inUse is the images the containers use now. Docker works out every image's size to answer, seconds of CPU with the containerd image store,
// so the list is read again only when a container uses an image that none did at the last read, or after digestsMaxAge. A read that fails
// returns the last answer with the error, and the next call tries again.
func (d *Docker) RepoDigests(ctx context.Context, inUse []string) (map[string][]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fresh := d.digests != nil && time.Since(d.digestsAt) < digestsMaxAge
	for _, id := range inUse {
		fresh = fresh && d.digestsOf[id]
	}
	if fresh {
		return d.digests, nil
	}
	var items []struct {
		ID          string   `json:"Id"`
		RepoDigests []string `json:"RepoDigests"`
	}
	if err := d.get(ctx, "/images/json", &items); err != nil {
		return d.digests, err
	}
	out := map[string][]string{}
	for _, it := range items {
		if len(it.RepoDigests) > 0 {
			out[it.ID] = it.RepoDigests
		}
	}
	of := make(map[string]bool, len(inUse))
	for _, id := range inUse {
		of[id] = true
	}
	d.digests, d.digestsOf, d.digestsAt = out, of, time.Now()
	return out, nil
}

func (d *Docker) inspect(ctx context.Context, id string) (*dockerInspect, error) {
	var c dockerInspect
	if err := d.get(ctx, "/containers/"+id+"/json", &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// memory returns the container's working-set memory, the way `docker stats` computes it (usage minus inactive file cache).
func (d *Docker) memory(ctx context.Context, id string) (uint64, error) {
	var s dockerStats
	if err := d.get(ctx, "/containers/"+id+"/stats?stream=false&one-shot=true", &s); err != nil {
		return 0, err
	}
	used := s.MemoryStats.Usage
	for _, k := range []string{"inactive_file", "total_inactive_file"} {
		if v, ok := s.MemoryStats.Stats[k]; ok && v < used {
			return used - v, nil
		}
	}
	return used, nil
}

// Version returns the Engine version.
func (d *Docker) Version(ctx context.Context) (string, error) {
	var v dockerVersion
	if err := d.get(ctx, "/version", &v); err != nil {
		return "", err
	}
	return v.Version, nil
}

// eventFilter asks for the events that can change what a scan finds. The exec events are left out: every healthcheck is three of them, so a
// host with a dozen containers would scan every few seconds for nothing. A changed health is an event of its own (health_status).
const eventFilter = `{"type":["container"],"event":["create","start","restart","stop","die","kill","oom","pause","unpause","rename","update","destroy","health_status"]}`

// Events calls onEvent for every container event that eventFilter lets through (start, stop, die, health change, ...) until ctx ends or the
// stream breaks. It is a trigger only: the caller rescans, so the event contents are never kept.
func (d *Docker) Events(ctx context.Context, onEvent func()) error {
	// No client timeout: the stream is long-lived.
	hc := &http.Client{Transport: d.hc.Transport}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/events?filters="+url.QueryEscape(eventFilter), nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker events: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker events: %s", resp.Status)
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var ev struct{}
		if err := dec.Decode(&ev); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("docker events: %w", err)
		}
		onEvent()
	}
}
