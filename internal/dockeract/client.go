// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package dockeract is the Docker Engine client the maintenance tasks use: the few calls that list what exists and remove what a task has planned to
// remove, over the Engine's Unix socket. It is separate from the catalog's client, which can only read, so no read path can mutate.
//
// Removals never carry a force flag. Docker refuses to remove what is in use, and that refusal (ErrInUse) is the last line of defense behind a task's
// own checks (docs/rollout/tasks-and-icons.md, rule 5).
package dockeract

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultSocket is the Docker Engine's Unix socket.
const DefaultSocket = "/var/run/docker.sock"

// Errors a removal can fail with, so a task can tell "gone or in use meanwhile" (expected, skipped) from a real failure.
var (
	ErrInUse    = errors.New("in use")
	ErrNotFound = errors.New("not found")
)

// Image is an image as listed (intermediate layers are not).
type Image struct {
	ID      string // sha256:...
	Tags    []string
	Digests []string // repository@sha256:... references: an image pulled by digest has no tag but is not dangling
	Created time.Time
	Size    int64
}

// Container is a container in any state.
type Container struct {
	ID      string
	Name    string // without the leading slash
	Image   string // as it was started (a tag, or an ID)
	ImageID string
	State   string // running, exited, created, ...
	Created time.Time
	Volumes []string // named volumes it mounts (the volume's name, for bind mounts nothing)
	// Networks are the names of the networks it is configured on, in any state (a stopped container still names them).
	Networks []string
	Labels   map[string]string
}

// Network is a Docker network.
type Network struct {
	ID      string
	Name    string
	Driver  string
	Created time.Time
	// Attached are the IDs of the containers with an endpoint on it now (Docker's network inspect: the running ones).
	Attached []string
}

// Volume is a local volume.
type Volume struct {
	Name    string
	Created time.Time
	Driver  string
}

// CacheRecord is one build cache record.
type CacheRecord struct {
	ID       string
	Size     int64
	InUse    bool
	LastUsed time.Time
	Parents  []string // the records this one builds on: BuildKit never removes a record while one that builds on it is kept
}

// Pruned is what a build cache prune removed.
type Pruned struct {
	Deleted []string
	Freed   int64
}

// API is what the tasks need. *Client implements it over the Engine's socket; *Fake implements it in memory for tests.
type API interface {
	Images(ctx context.Context) ([]Image, error)
	Containers(ctx context.Context) ([]Container, error)
	Volumes(ctx context.Context) ([]Volume, error)
	// Networks lists the networks with the containers attached to each (one inspect per network: there are a handful).
	Networks(ctx context.Context) ([]Network, error)
	BuildCache(ctx context.Context) ([]CacheRecord, error)
	// RemoveImage removes an image reference: a repository:tag untags it (the image goes when it was the last tag), an ID removes the image.
	RemoveImage(ctx context.Context, ref string) error
	RemoveContainer(ctx context.Context, id string) error
	// StopContainer stops a running container (SIGTERM, then SIGKILL after timeout); stopping a stopped one is not an error. StartContainer is its reverse.
	StopContainer(ctx context.Context, id string, timeout time.Duration) error
	StartContainer(ctx context.Context, id string) error
	// PauseContainer freezes a running container's processes (the cgroup freezer: nothing is signalled or restarted) and UnpauseContainer thaws it.
	// Only a running container can be paused and only a paused one thawed: the caller looks at Containers' State first.
	PauseContainer(ctx context.Context, id string) error
	UnpauseContainer(ctx context.Context, id string) error
	// RootDir is the Engine's data directory (/var/lib/docker): the filesystem that fills when images and volumes pile up.
	RootDir(ctx context.Context) (string, error)
	RemoveVolume(ctx context.Context, name string) error
	// RemoveNetwork removes a network by ID, never forced: Docker refuses one with active endpoints (ErrInUse).
	RemoveNetwork(ctx context.Context, id string) error
	// PruneBuildCache removes unused build cache not used for olderThan.
	PruneBuildCache(ctx context.Context, olderThan time.Duration) (Pruned, error)
	// ReadFile reads one regular file from inside a container (running or stopped), at most max bytes: ErrNotFound if the container or the file is not
	// there, an error for a directory, a symlink or a larger file. It is read-only.
	ReadFile(ctx context.Context, container, path string, max int64) ([]byte, error)
	// Archive streams a path inside a container (a file or a directory tree) as a tar, through the Engine's read-only archive endpoint. The caller must close it
	// and must not trust the entries: a tar can name anything.
	Archive(ctx context.Context, container, path string) (io.ReadCloser, error)
	// MountDest says where a running or stopped container has a named volume mounted.
	MountDest(ctx context.Context, container, volume string) (string, error)
}

// Client talks to the Engine.
type Client struct{ hc *http.Client }

var _ API = (*Client)(nil)

// New returns a client for the Engine listening on socket.
func New(socket string) *Client {
	return &Client{hc: &http.Client{
		Timeout: 5 * time.Minute, // a build cache prune can take a while; each task has its own, shorter, context
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
	}}
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, out any) error {
	u := "http://docker" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified: // already stopped, already started
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("docker: %s %s: %w", method, path, ErrNotFound)
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("docker: %s %s: %w: %s", method, path, ErrInUse, message(resp.Body))
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("docker: %s %s: %s: %s", method, path, resp.Status, message(resp.Body))
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func message(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 512))
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &m) == nil && m.Message != "" {
		return m.Message
	}
	return strings.TrimSpace(string(b))
}

func unix(sec int64) time.Time { return time.Unix(sec, 0).UTC() }

// Images lists images (not intermediate layers).
func (c *Client) Images(ctx context.Context) ([]Image, error) {
	var raw []struct {
		ID          string   `json:"Id"`
		RepoTags    []string `json:"RepoTags"`
		RepoDigests []string `json:"RepoDigests"`
		Created     int64    `json:"Created"`
		Size        int64    `json:"Size"`
	}
	if err := c.do(ctx, http.MethodGet, "/images/json", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]Image, 0, len(raw))
	for _, r := range raw {
		var tags []string
		for _, t := range r.RepoTags {
			if t != "<none>:<none>" {
				tags = append(tags, t)
			}
		}
		out = append(out, Image{ID: r.ID, Tags: tags, Digests: r.RepoDigests, Created: unix(r.Created), Size: r.Size})
	}
	return out, nil
}

// Containers lists containers in every state.
func (c *Client) Containers(ctx context.Context) ([]Container, error) {
	var raw []struct {
		ID      string            `json:"Id"`
		Names   []string          `json:"Names"`
		Image   string            `json:"Image"`
		ImageID string            `json:"ImageID"`
		State   string            `json:"State"`
		Created int64             `json:"Created"`
		Labels  map[string]string `json:"Labels"`
		Mounts  []struct {
			Type string `json:"Type"`
			Name string `json:"Name"`
		} `json:"Mounts"`
		NetworkSettings struct {
			Networks map[string]json.RawMessage `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := c.do(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}}, &raw); err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(raw))
	for _, r := range raw {
		ct := Container{ID: r.ID, Image: r.Image, ImageID: r.ImageID, State: r.State, Created: unix(r.Created), Labels: r.Labels}
		if len(r.Names) > 0 {
			ct.Name = strings.TrimPrefix(r.Names[0], "/")
		}
		for _, m := range r.Mounts {
			if m.Type == "volume" && m.Name != "" {
				ct.Volumes = append(ct.Volumes, m.Name)
			}
		}
		for name := range r.NetworkSettings.Networks {
			ct.Networks = append(ct.Networks, name)
		}
		sort.Strings(ct.Networks)
		out = append(out, ct)
	}
	return out, nil
}

// Volumes lists local volumes.
func (c *Client) Volumes(ctx context.Context) ([]Volume, error) {
	var raw struct {
		Volumes []struct {
			Name      string `json:"Name"`
			CreatedAt string `json:"CreatedAt"`
			Driver    string `json:"Driver"`
		} `json:"Volumes"`
	}
	if err := c.do(ctx, http.MethodGet, "/volumes", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]Volume, 0, len(raw.Volumes))
	for _, v := range raw.Volumes {
		created, _ := time.Parse(time.RFC3339Nano, v.CreatedAt) // a volume with no creation time is "now" to the age rules: never old enough
		out = append(out, Volume{Name: v.Name, Created: created.UTC(), Driver: v.Driver})
	}
	return out, nil
}

// Networks lists the networks, each with the containers attached to it now.
func (c *Client) Networks(ctx context.Context) ([]Network, error) {
	var list []struct {
		ID      string `json:"Id"`
		Name    string `json:"Name"`
		Driver  string `json:"Driver"`
		Created string `json:"Created"`
	}
	if err := c.do(ctx, http.MethodGet, "/networks", nil, &list); err != nil {
		return nil, err
	}
	out := make([]Network, 0, len(list))
	for _, n := range list {
		created, _ := time.Parse(time.RFC3339Nano, n.Created) // no creation time is "now" to the age rules: never old enough
		nw := Network{ID: n.ID, Name: n.Name, Driver: n.Driver, Created: created.UTC()}
		// the list does not say what is attached (it depends on the Engine); an inspect does
		var one struct {
			Containers map[string]json.RawMessage `json:"Containers"`
		}
		if err := c.do(ctx, http.MethodGet, "/networks/"+n.ID, nil, &one); err != nil {
			if errors.Is(err, ErrNotFound) { // removed since the list
				continue
			}
			return nil, err
		}
		for id := range one.Containers {
			nw.Attached = append(nw.Attached, id)
		}
		sort.Strings(nw.Attached)
		out = append(out, nw)
	}
	return out, nil
}

// BuildCache lists the build cache records.
func (c *Client) BuildCache(ctx context.Context) ([]CacheRecord, error) {
	var raw struct {
		BuildCache []struct {
			ID         string   `json:"ID"`
			Size       int64    `json:"Size"`
			InUse      bool     `json:"InUse"`
			LastUsedAt string   `json:"LastUsedAt"`
			Parents    []string `json:"Parents"`
			ParentsOld []string `json:" Parents"` // Docker 29 spells the field with a leading space
		} `json:"BuildCache"`
	}
	if err := c.do(ctx, http.MethodGet, "/system/df", url.Values{"type": {"build-cache"}}, &raw); err != nil {
		return nil, err
	}
	out := make([]CacheRecord, 0, len(raw.BuildCache))
	for _, r := range raw.BuildCache {
		last, _ := time.Parse(time.RFC3339Nano, r.LastUsedAt) // never used: the zero time, which is as old as it gets
		parents := r.Parents
		if len(parents) == 0 {
			parents = r.ParentsOld
		}
		out = append(out, CacheRecord{ID: r.ID, Size: r.Size, InUse: r.InUse, LastUsed: last.UTC(), Parents: parents})
	}
	return out, nil
}

// nameRE is the characters of image references, container and volume names and IDs. Anything else could change the path of the request, so it is refused
// before anything is sent.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@+-]*$`)

func validRef(ref string) error {
	if !nameRE.MatchString(ref) || strings.Contains(ref, "..") {
		return fmt.Errorf("dockeract: %q is not a usable name", ref)
	}
	return nil
}

// RemoveImage removes an image reference, never forced.
func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	if err := validRef(ref); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/images/"+ref, url.Values{"force": {"0"}}, nil)
}

// RemoveContainer removes a stopped container, never forced and without its volumes.
func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	if err := validRef(id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"0"}, "v": {"0"}}, nil)
}

// StopContainer stops a container, waiting up to timeout for it to exit before Docker kills it.
func (c *Client) StopContainer(ctx context.Context, id string, timeout time.Duration) error {
	if err := validRef(id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/stop", url.Values{"t": {strconv.Itoa(int(timeout.Seconds()))}}, nil)
}

// StartContainer starts a stopped container.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	if err := validRef(id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil)
}

// PauseContainer freezes a running container.
func (c *Client) PauseContainer(ctx context.Context, id string) error {
	if err := validRef(id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/pause", nil, nil)
}

// UnpauseContainer thaws a paused container.
func (c *Client) UnpauseContainer(ctx context.Context, id string) error {
	if err := validRef(id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/unpause", nil, nil)
}

// RootDir asks the Engine where it keeps its data.
func (c *Client) RootDir(ctx context.Context) (string, error) {
	var raw struct {
		DockerRootDir string `json:"DockerRootDir"`
	}
	if err := c.do(ctx, http.MethodGet, "/info", nil, &raw); err != nil {
		return "", err
	}
	if raw.DockerRootDir == "" {
		return "", errors.New("docker: the Engine did not say where its data directory is")
	}
	return raw.DockerRootDir, nil
}

// ReadFile reads a file out of a container through the Engine's archive endpoint, which answers with a tar of just that path.
func (c *Client) ReadFile(ctx context.Context, container, path string, max int64) ([]byte, error) {
	if err := validRef(container); err != nil {
		return nil, err
	}
	u := "http://docker/containers/" + container + "/archive?" + url.Values{"path": {path}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("docker: %s in %s: %w", path, container, ErrNotFound)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("docker: read %s in %s: %s: %s", path, container, resp.Status, message(resp.Body))
	}
	tr := tar.NewReader(resp.Body)
	hdr, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("docker: read %s in %s: %w", path, container, err)
	}
	if hdr.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("docker: %s in %s is not a regular file", path, container)
	}
	if hdr.Size > max {
		return nil, fmt.Errorf("docker: %s in %s is larger than %d bytes", path, container, max)
	}
	b, err := io.ReadAll(io.LimitReader(tr, max+1))
	if err != nil {
		return nil, fmt.Errorf("docker: read %s in %s: %w", path, container, err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("docker: %s in %s is larger than %d bytes", path, container, max)
	}
	return b, nil
}

// Archive streams a path of a container as a tar. It is read-only, like ReadFile, and returns ErrNotFound for a container or a path that is not there.
func (c *Client) Archive(ctx context.Context, container, path string) (io.ReadCloser, error) {
	if err := validRef(container); err != nil {
		return nil, err
	}
	u := "http://docker/containers/" + container + "/archive?" + url.Values{"path": {path}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		resp.Body.Close()
		return nil, fmt.Errorf("docker: %s in %s: %w", path, container, ErrNotFound)
	case resp.StatusCode != http.StatusOK:
		defer resp.Body.Close()
		return nil, fmt.Errorf("docker: archive %s in %s: %s: %s", path, container, resp.Status, message(resp.Body))
	}
	return resp.Body, nil
}

// MountDest finds the destination of a named volume in a container's mounts.
func (c *Client) MountDest(ctx context.Context, container, volume string) (string, error) {
	if err := validRef(container); err != nil {
		return "", err
	}
	if err := validRef(volume); err != nil {
		return "", err
	}
	var raw struct {
		Mounts []struct {
			Type        string `json:"Type"`
			Name        string `json:"Name"`
			Destination string `json:"Destination"`
		} `json:"Mounts"`
	}
	if err := c.do(ctx, http.MethodGet, "/containers/"+container+"/json", nil, &raw); err != nil {
		return "", err
	}
	for _, m := range raw.Mounts {
		if m.Type == "volume" && m.Name == volume {
			return m.Destination, nil
		}
	}
	return "", fmt.Errorf("docker: %s does not have the volume %s mounted: %w", container, volume, ErrNotFound)
}

// BindSource is the host path behind path in a container, through the bind mount whose destination holds it: how a file in a container is
// written from the host (hermes icons deploy, docs/rollout/backups-and-icon-deploys.md, M5f). ErrNotFound when no bind mount holds path.
func (c *Client) BindSource(ctx context.Context, container, path string) (string, error) {
	if err := validRef(container); err != nil {
		return "", err
	}
	var raw struct {
		Mounts []struct {
			Type        string `json:"Type"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
		} `json:"Mounts"`
	}
	if err := c.do(ctx, http.MethodGet, "/containers/"+container+"/json", nil, &raw); err != nil {
		return "", err
	}
	binds := map[string]string{}
	for _, m := range raw.Mounts {
		if m.Type == "bind" {
			binds[m.Destination] = m.Source
		}
	}
	return bindSource(binds, container, path)
}

// bindSource maps path through the longest bind destination that holds it.
func bindSource(binds map[string]string, container, path string) (string, error) {
	best := ""
	for dest := range binds {
		if (path == dest || strings.HasPrefix(path, strings.TrimSuffix(dest, "/")+"/")) && len(dest) > len(best) {
			best = dest
		}
	}
	if best == "" {
		return "", fmt.Errorf("docker: no bind mount of %s holds %s: %w", container, path, ErrNotFound)
	}
	return binds[best] + strings.TrimPrefix(path, best), nil
}

// RemoveVolume removes a volume, never forced.
func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	if err := validRef(name); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/volumes/"+name, url.Values{"force": {"0"}}, nil)
}

// RemoveNetwork removes a network, never forced. Docker answers a network that still has endpoints with 403 ("has active endpoints") on current
// Engines and 409 on older ones; both are ErrInUse.
func (c *Client) RemoveNetwork(ctx context.Context, id string) error {
	if err := validRef(id); err != nil {
		return err
	}
	err := c.do(ctx, http.MethodDelete, "/networks/"+id, nil, nil)
	if err != nil && !errors.Is(err, ErrInUse) && !errors.Is(err, ErrNotFound) && strings.Contains(err.Error(), "active endpoints") {
		return fmt.Errorf("docker: DELETE /networks/%s: %w: %v", id, ErrInUse, err)
	}
	return err
}

// PruneBuildCache removes all unused build cache not used for olderThan (the equivalent of `docker builder prune -a --filter until=...`).
func (c *Client) PruneBuildCache(ctx context.Context, olderThan time.Duration) (Pruned, error) {
	filters, _ := json.Marshal(map[string][]string{"until": {olderThan.String()}})
	var raw struct {
		CachesDeleted  []string `json:"CachesDeleted"`
		SpaceReclaimed int64    `json:"SpaceReclaimed"`
	}
	if err := c.do(ctx, http.MethodPost, "/build/prune", url.Values{"all": {"1"}, "filters": {string(filters)}}, &raw); err != nil {
		return Pruned{}, err
	}
	return Pruned{Deleted: raw.CachesDeleted, Freed: raw.SpaceReclaimed}, nil
}
