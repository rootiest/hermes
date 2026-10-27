// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package dockeract

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory Engine for tests. It refuses what Docker refuses: an image a container uses, a volume a container mounts, a running container,
// an image ID that still has several tags. Every call is logged in Calls.
type Fake struct {
	mu sync.Mutex

	ImageList     []Image
	ContainerList []Container
	VolumeList    []Volume
	NetworkList   []Network
	Cache         []CacheRecord
	Root          string                       // what RootDir answers
	Now           func() time.Time             // default time.Now
	Archives      map[string][]byte            // "container:/path" -> the tar Archive answers
	Mounts        map[string]map[string]string // container -> volume -> destination
	Binds         map[string]map[string]string // container -> bind destination -> host source
	Files         map[string][]byte            // "container:/path" -> the bytes ReadFile answers; a path with a trailing "/" key is a directory
	Fail          map[string]error             // "RemoveImage ref" (and so on) -> the error to return, to test failures
	Calls         []string
}

var _ API = (*Fake)(nil)

func (f *Fake) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *Fake) call(format string, a ...any) string {
	c := fmt.Sprintf(format, a...)
	f.Calls = append(f.Calls, c)
	return c
}

// Called reports the logged calls that start with prefix.
func (f *Fake) Called(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.Calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *Fake) Images(context.Context) ([]Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Image(nil), f.ImageList...), nil
}

func (f *Fake) Containers(context.Context) ([]Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Container(nil), f.ContainerList...), nil
}

func (f *Fake) Volumes(context.Context) ([]Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Volume(nil), f.VolumeList...), nil
}

func (f *Fake) Networks(context.Context) ([]Network, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Network(nil), f.NetworkList...), nil
}

func (f *Fake) BuildCache(context.Context) ([]CacheRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]CacheRecord(nil), f.Cache...), nil
}

func (f *Fake) imageUsed(id string) bool {
	for _, c := range f.ContainerList {
		if c.ImageID == id {
			return true
		}
	}
	return false
}

func (f *Fake) RemoveImage(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail[f.call("RemoveImage %s", ref)]; err != nil {
		return err
	}
	for i, im := range f.ImageList {
		if im.ID == ref { // by ID
			if len(im.Tags) > 1 {
				return fmt.Errorf("%w: %s is referenced in multiple repositories", ErrInUse, ref)
			}
			if f.imageUsed(im.ID) {
				return fmt.Errorf("%w: a container uses %s", ErrInUse, ref)
			}
			f.ImageList = append(f.ImageList[:i], f.ImageList[i+1:]...)
			return nil
		}
		for j, t := range im.Tags { // by reference: untag, and remove the image with its last tag
			if t != ref {
				continue
			}
			if len(im.Tags) == 1 && f.imageUsed(im.ID) {
				return fmt.Errorf("%w: a container uses %s", ErrInUse, ref)
			}
			f.ImageList[i].Tags = append(append([]string(nil), im.Tags[:j]...), im.Tags[j+1:]...)
			if len(f.ImageList[i].Tags) == 0 {
				f.ImageList = append(f.ImageList[:i], f.ImageList[i+1:]...)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, ref)
}

func (f *Fake) RemoveContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail[f.call("RemoveContainer %s", id)]; err != nil {
		return err
	}
	for i, c := range f.ContainerList {
		if c.ID == id || c.Name == id {
			if c.State == "running" || c.State == "restarting" || c.State == "paused" {
				return fmt.Errorf("%w: %s is %s", ErrInUse, id, c.State)
			}
			f.ContainerList = append(f.ContainerList[:i], f.ContainerList[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

func (f *Fake) setState(call, id, to string) error {
	if err := f.Fail[call]; err != nil {
		return err
	}
	for i, c := range f.ContainerList {
		if c.ID == id || c.Name == id {
			f.ContainerList[i].State = to
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

func (f *Fake) StopContainer(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setState(f.call("StopContainer %s", id), id, "exited")
}

func (f *Fake) StartContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setState(f.call("StartContainer %s", id), id, "running")
}

func (f *Fake) PauseContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setStateFrom(f.call("PauseContainer %s", id), id, "running", "paused")
}

func (f *Fake) UnpauseContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setStateFrom(f.call("UnpauseContainer %s", id), id, "paused", "running")
}

// setStateFrom moves a container from one state to another, and refuses it in any other state, as the Engine does (409).
func (f *Fake) setStateFrom(call, id, from, to string) error {
	if err := f.Fail[call]; err != nil {
		return err
	}
	for i, c := range f.ContainerList {
		if c.ID == id || c.Name == id {
			if c.State != from {
				return fmt.Errorf("container %s is %s, not %s", id, c.State, from)
			}
			f.ContainerList[i].State = to
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

func (f *Fake) RootDir(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Root == "" {
		return "/var/lib/docker", nil
	}
	return f.Root, nil
}

func (f *Fake) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail[f.call("RemoveVolume %s", name)]; err != nil {
		return err
	}
	for i, v := range f.VolumeList {
		if v.Name != name {
			continue
		}
		for _, c := range f.ContainerList {
			for _, m := range c.Volumes {
				if m == name {
					return fmt.Errorf("%w: %s is mounted by %s", ErrInUse, name, c.Name)
				}
			}
		}
		f.VolumeList = append(f.VolumeList[:i], f.VolumeList[i+1:]...)
		return nil
	}
	return fmt.Errorf("%w: %s", ErrNotFound, name)
}

func (f *Fake) RemoveNetwork(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail[f.call("RemoveNetwork %s", id)]; err != nil {
		return err
	}
	for i, n := range f.NetworkList {
		if n.ID != id {
			continue
		}
		if len(n.Attached) > 0 {
			return fmt.Errorf("%w: %s has active endpoints", ErrInUse, n.Name)
		}
		f.NetworkList = append(f.NetworkList[:i], f.NetworkList[i+1:]...)
		return nil
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

func (f *Fake) PruneBuildCache(_ context.Context, olderThan time.Duration) (Pruned, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.Fail[f.call("PruneBuildCache %s", olderThan)]; err != nil {
		return Pruned{}, err
	}
	cutoff := f.now().Add(-olderThan)
	// Like BuildKit: a record goes only if it is old and unused AND no record that builds on it stays.
	remove := map[string]bool{}
	for _, r := range f.Cache {
		if !r.InUse && r.LastUsed.Before(cutoff) {
			remove[r.ID] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, r := range f.Cache {
			if remove[r.ID] {
				continue
			}
			for _, par := range r.Parents {
				if remove[par] {
					delete(remove, par)
					changed = true
				}
			}
		}
	}
	var p Pruned
	var keep []CacheRecord
	for _, r := range f.Cache {
		if remove[r.ID] {
			p.Deleted = append(p.Deleted, r.ID)
			p.Freed += r.Size
			continue
		}
		keep = append(keep, r)
	}
	f.Cache = keep
	return p, nil
}

// ReadFile answers from Files, keyed "container:/path"; a container that is not in ContainerList is not found.
func (f *Fake) ReadFile(_ context.Context, container, path string, max int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("ReadFile %s:%s", container, path)
	if err := f.Fail["ReadFile "+container+":"+path]; err != nil {
		return nil, err
	}
	known := false
	for _, c := range f.ContainerList {
		if c.ID == container || c.Name == container {
			known = true
		}
	}
	if !known {
		return nil, fmt.Errorf("%w: container %s", ErrNotFound, container)
	}
	b, ok := f.Files[container+":"+path]
	if !ok {
		return nil, fmt.Errorf("%w: %s in %s", ErrNotFound, path, container)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s in %s is larger than %d bytes", path, container, max)
	}
	return b, nil
}

// Archive answers from Archives, keyed "container:/path"; an unknown container or path is not found.
func (f *Fake) Archive(_ context.Context, container, path string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("Archive %s:%s", container, path)
	if err := f.Fail["Archive "+container+":"+path]; err != nil {
		return nil, err
	}
	b, ok := f.Archives[container+":"+path]
	if !ok {
		return nil, fmt.Errorf("%w: %s in %s", ErrNotFound, path, container)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// MountDest answers from Mounts.
func (f *Fake) MountDest(_ context.Context, container, volume string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("MountDest %s:%s", container, volume)
	if d, ok := f.Mounts[container][volume]; ok {
		return d, nil
	}
	return "", fmt.Errorf("%w: %s has no volume %s", ErrNotFound, container, volume)
}

// BindSource answers from Binds.
func (f *Fake) BindSource(_ context.Context, container, path string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.call("BindSource %s:%s", container, path)
	return bindSource(f.Binds[container], container, path)
}
