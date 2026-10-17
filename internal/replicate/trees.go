// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// TreeSubject is a directory tree an owner serves to its fallbacks: a service's files data.
type TreeSubject struct {
	Name string // how a fallback asks for it
	Root string // the live tree (absolute)
	// Source, when set, makes the tree's root: it is called whenever the manifest is rebuilt and returns the directory to describe (a scratch copy of a
	// root-only Docker volume, refreshed from a container's archive). Root is then ignored.
	Source   func(ctx context.Context) (string, error)
	Excludes []string // the manifest's exclude patterns
}

// TreeManifest is the owner's description of a tree at a moment.
type TreeManifest struct {
	Service  string    `json:"service"`
	Name     string    `json:"name"`
	TakenAt  time.Time `json:"taken_at"`
	Manifest *Manifest `json:"manifest"`
}

// treeState is what the owner keeps per tree: a hash cache, and the newest manifest, which is also the list of files a fallback may fetch.
type treeState struct {
	mu     sync.Mutex
	cache  HashCache
	latest *TreeManifest
	byPath map[string]Entry
	root   string // the directory the latest manifest describes: what files are fetched from
}

// treeTTL is how long a manifest is reused: several fallbacks, or one asking twice, share a walk.
const treeTTL = 15 * time.Second

func (o *Owner) tree(service, name string) (*TreeSubject, *treeState, bool) {
	s, ok := o.service(service)
	if !ok {
		return nil, nil, false
	}
	for i := range s.Trees {
		if s.Trees[i].Name == name {
			o.mu.Lock()
			defer o.mu.Unlock()
			if o.trees == nil {
				o.trees = map[string]*treeState{}
			}
			key := service + "\x00" + name
			if o.trees[key] == nil {
				o.trees[key] = &treeState{cache: HashCache{}}
			}
			return &s.Trees[i], o.trees[key], true
		}
	}
	return nil, nil, false
}

// ErrNoSuchTree is returned for a service or tree the owner does not serve, or a file that is not in the tree.
var ErrNoSuchTree = errors.New("no such tree or file")

// Tree describes a tree now: a walk with hashes (only files whose size or time changed are read again), reused for a few seconds.
func (o *Owner) Tree(ctx context.Context, service, name string) (*TreeManifest, error) {
	sub, st, ok := o.tree(service, name)
	if !ok {
		return nil, ErrNoSuchTree
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.latest != nil && o.now().Sub(st.latest.TakenAt) < treeTTL {
		return st.latest, nil
	}
	rootPath := sub.Root
	if sub.Source != nil {
		var err error
		if rootPath, err = sub.Source(ctx); err != nil {
			return nil, fmt.Errorf("preparing %s/%s: %w", service, name, err)
		}
	}
	root, err := filepath.EvalSymlinks(rootPath) // the configured root may itself be a link (a home directory); what is below it never is followed
	if err != nil {
		return nil, fmt.Errorf("walking %s/%s: %w", service, name, err)
	}
	m, err := Walk(ctx, root, sub.Excludes, true, st.cache)
	if err != nil {
		return nil, fmt.Errorf("walking %s/%s: %w", service, name, err)
	}
	// forget cache entries of files that are gone, so the cache does not grow for ever
	live := make(map[string]bool, len(m.Entries))
	by := make(map[string]Entry, len(m.Entries))
	for _, e := range m.Entries {
		live[e.Path] = true
		by[e.Path] = e
	}
	for p := range st.cache {
		if !live[p] {
			delete(st.cache, p)
		}
	}
	st.latest = &TreeManifest{Service: service, Name: name, TakenAt: o.now().UTC(), Manifest: m}
	st.byPath, st.root = by, root
	return st.latest, nil
}

// OpenTreeFile opens a regular file of a tree for a fallback. rel must be a file in the manifest the owner last served (nothing else is reachable), and the
// path it resolves to must still be inside the tree: a directory swapped for a symlink since the walk leads nowhere.
func (o *Owner) OpenTreeFile(service, name, rel string) (*os.File, Entry, error) {
	_, st, ok := o.tree(service, name)
	if !ok {
		return nil, Entry{}, ErrNoSuchTree
	}
	st.mu.Lock()
	e, listed := st.byPath[rel]
	rootNow := st.root
	st.mu.Unlock()
	if !listed || e.Type != "file" {
		return nil, Entry{}, ErrNoSuchTree
	}
	// If any part of the path is a symlink, what it resolves to is not the plain join of the tree's real root (the one the manifest was made from) and the
	// relative path: refuse.
	root, err := filepath.EvalSymlinks(rootNow)
	if err != nil {
		return nil, Entry{}, ErrNoSuchTree
	}
	want := filepath.Join(root, filepath.FromSlash(rel))
	real, err := filepath.EvalSymlinks(want)
	if err != nil || real != want {
		return nil, Entry{}, ErrNoSuchTree
	}
	fi, err := os.Lstat(real)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, Entry{}, ErrNoSuchTree
	}
	f, err := os.Open(real)
	if err != nil {
		return nil, Entry{}, ErrNoSuchTree
	}
	return f, e, nil
}
