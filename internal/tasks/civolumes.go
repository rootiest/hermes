// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/dockeract"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// CIVolumesSettings are the ci-volumes task's settings. An age of zero switches that rule off.
type CIVolumesSettings struct {
	Volumes          time.Duration // GITEA-ACTIONS-TASK-* volumes that no container references
	Containers       time.Duration // stopped GITEA-ACTIONS-* containers
	AnonymousVolumes time.Duration // unreferenced volumes with a 64-hex name
	Networks         time.Duration // GITEA-ACTIONS-* networks no container is on
}

// CIVolumesSettingsFrom resolves the manifest's settings: the volume sweep defaults to 6 hours, the other two rules are off unless set.
func CIVolumesSettingsFrom(c manifest.CIVolumesConfig) (CIVolumesSettings, error) {
	parse := func(name, v, def string) (time.Duration, error) {
		if v == "" {
			v = def
		}
		if v == "" {
			return 0, nil
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", name, err)
		}
		return d, nil
	}
	var s CIVolumesSettings
	var err error
	if s.Volumes, err = parse("volumes_older_than", c.VolumesOlderThan, manifest.DefaultVolumesOlderThan); err != nil {
		return s, err
	}
	if s.Containers, err = parse("containers_older_than", c.ContainersOlderThan, ""); err != nil {
		return s, err
	}
	if s.AnonymousVolumes, err = parse("anonymous_volumes_older_than", c.AnonymousVolumesOlderThan, ""); err != nil {
		return s, err
	}
	s.Networks, err = parse("networks_older_than", c.NetworksOlderThan, "")
	return s, err
}

const (
	ciVolumePrefix    = "GITEA-ACTIONS-TASK-"
	ciContainerPrefix = "GITEA-ACTIONS-"
	ciNetworkPrefix   = "GITEA-ACTIONS-" // the runner names a job's network after the job's container, so the same prefix
)

var anonVolumeRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// CIVolumes removes what failed CI jobs leave behind (the runner removes a job's volume only after a successful job): volumes named GITEA-ACTIONS-TASK-*
// that no container references and that are older than a limit, and, where the host's settings ask for it, stopped GITEA-ACTIONS-* containers and
// unreferenced anonymous volumes and the networks of failed jobs. Replaces the volume sweep in ci-prune.sh and maintain.sh and maintain.sh's container and volume prune, which this
// narrows on purpose: a blanket container prune would remove a standby container, which is stopped by design (docs/rollout/tasks-and-icons.md, M2b).
type CIVolumes struct {
	Docker dockeract.API
	Set    CIVolumesSettings
	Now    func() time.Time
}

func (c *CIVolumes) Name() string { return "ci-volumes" }

func (c *CIVolumes) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func referenced(cts []dockeract.Container) map[string]string {
	ref := map[string]string{}
	for _, ct := range cts {
		for _, v := range ct.Volumes {
			if _, ok := ref[v]; !ok {
				ref[v] = ct.Name
			}
		}
	}
	return ref
}

// networkUsedBy names a container that holds the network: one attached to it now, or one in any state that is configured on it (a stopped one
// starts again on it). Containers in going are being removed by the same plan and do not count. "" when nothing holds it.
func networkUsedBy(n dockeract.Network, cts []dockeract.Container, going map[string]bool) string {
	if len(n.Attached) > 0 {
		return n.Attached[0] // an endpoint on it now: whoever it is, the network is in use
	}
	for _, ct := range cts {
		if going[ct.Name] {
			continue
		}
		for _, name := range ct.Networks {
			if name == n.Name {
				return ct.Name
			}
		}
	}
	return ""
}

func stopped(state string) bool { return state == "exited" || state == "created" || state == "dead" }

// old reports whether something created at t is older than age. An unknown creation time (the zero time) is never old: the age rules cannot be
// shown to hold, so the object is left alone.
func old(t time.Time, now time.Time, age time.Duration) bool {
	return !t.IsZero() && now.Sub(t) > age
}

// closedSet is the kind-specific check every item must pass; Plan refuses to return an item that fails it.
func (c *CIVolumes) closedSet(it Item) bool {
	switch it.Kind {
	case "volume":
		return (c.Set.Volumes > 0 && strings.HasPrefix(it.ID, ciVolumePrefix)) || (c.Set.AnonymousVolumes > 0 && anonVolumeRE.MatchString(it.ID))
	case "container":
		return c.Set.Containers > 0 && strings.HasPrefix(it.ID, ciContainerPrefix)
	case "network":
		return c.Set.Networks > 0 && strings.HasPrefix(it.ID, ciNetworkPrefix)
	}
	return false
}

func (c *CIVolumes) Plan(ctx context.Context) (Plan, error) {
	cts, err := c.Docker.Containers(ctx)
	if err != nil {
		return Plan{}, err
	}
	vols, err := c.Docker.Volumes(ctx)
	if err != nil {
		return Plan{}, err
	}
	now := c.now()
	ref := referenced(cts)
	var items []Item
	var nVols, nConts, nAnon, nNets, inUse int

	if c.Set.Containers > 0 {
		for _, ct := range cts {
			if strings.HasPrefix(ct.Name, ciContainerPrefix) && stopped(ct.State) && old(ct.Created, now, c.Set.Containers) {
				items = append(items, Item{Kind: "container", ID: ct.Name, Reason: fmt.Sprintf("stopped CI job container (%s), created more than %s ago", ct.State, c.Set.Containers)})
				nConts++
			}
		}
	}
	if c.Set.Networks > 0 {
		nets, err := c.Docker.Networks(ctx)
		if err != nil {
			return Plan{}, err
		}
		// the stopped containers this plan removes no longer hold a network: it can go in the same run, after them (items sort containers first)
		going := map[string]bool{}
		for _, it := range items {
			if it.Kind == "container" {
				going[it.ID] = true
			}
		}
		for _, n := range nets {
			if !strings.HasPrefix(n.Name, ciNetworkPrefix) {
				continue
			}
			if by := networkUsedBy(n, cts, going); by != "" {
				inUse++
				continue
			}
			if old(n.Created, now, c.Set.Networks) {
				items = append(items, Item{Kind: "network", ID: n.Name, Reason: fmt.Sprintf("CI job network no container is on, created more than %s ago (it holds a /16 of Docker's address pool)", c.Set.Networks)})
				nNets++
			}
		}
	}
	for _, v := range vols {
		isCI := strings.HasPrefix(v.Name, ciVolumePrefix) && c.Set.Volumes > 0
		isAnon := c.Set.AnonymousVolumes > 0 && anonVolumeRE.MatchString(v.Name)
		if !isCI && !isAnon {
			continue
		}
		if _, used := ref[v.Name]; used {
			inUse++
			continue
		}
		switch {
		case isCI && old(v.Created, now, c.Set.Volumes):
			items = append(items, Item{Kind: "volume", ID: v.Name, Reason: fmt.Sprintf("CI job volume no container references, created more than %s ago", c.Set.Volumes)})
			nVols++
		case isAnon && old(v.Created, now, c.Set.AnonymousVolumes):
			items = append(items, Item{Kind: "volume", ID: v.Name, Reason: fmt.Sprintf("anonymous volume no container references, created more than %s ago", c.Set.AnonymousVolumes)})
			nAnon++
		}
	}
	for _, it := range items {
		if !c.closedSet(it) {
			return Plan{}, fmt.Errorf("refusing to plan: %s %s is outside what ci-volumes may remove; nothing was removed", it.Kind, it.ID)
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Kind != items[j].Kind {
			return items[i].Kind < items[j].Kind
		}
		return items[i].ID < items[j].ID
	})
	note := fmt.Sprintf("%d CI volumes", nVols)
	if c.Set.Containers > 0 {
		note += fmt.Sprintf(", %d stopped job containers", nConts)
	}
	if c.Set.AnonymousVolumes > 0 {
		note += fmt.Sprintf(", %d anonymous volumes", nAnon)
	}
	if c.Set.Networks > 0 {
		note += fmt.Sprintf(", %d job networks", nNets)
	}
	if inUse > 0 {
		note += fmt.Sprintf("; %d left alone because a container references them", inUse)
	}
	return Plan{Items: items, Note: note + " (sizes are not known for volumes, containers and networks)"}, nil
}

func (c *CIVolumes) Apply(ctx context.Context, plan Plan) ([]Outcome, error) {
	cts, err := c.Docker.Containers(ctx)
	if err != nil {
		return nil, err
	}
	ref := referenced(cts)
	byName := map[string]dockeract.Container{}
	for _, ct := range cts {
		byName[ct.Name] = ct
	}
	out := make([]Outcome, len(plan.Items))
	var nets []dockeract.Network    // listed when the first network item is reached, after the containers before it were removed
	var fresh []dockeract.Container // the containers at that moment
	for i, it := range plan.Items {
		var err error
		switch it.Kind {
		case "container":
			ct, ok := byName[it.ID]
			switch {
			case !ok:
				err = fmt.Errorf("%w: already gone", dockeract.ErrNotFound)
			case !stopped(ct.State):
				out[i] = Outcome{State: state.ItemSkipped, Err: "it is " + ct.State + " now"}
				continue
			default:
				err = c.Docker.RemoveContainer(ctx, ct.ID)
			}
		case "network":
			// looked at again now: the containers removed earlier in this run no longer count, and a job may have started since the plan
			if nets == nil {
				if nets, err = c.Docker.Networks(ctx); err != nil {
					out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
					continue
				}
				if fresh, err = c.Docker.Containers(ctx); err != nil {
					out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
					continue
				}
			}
			var found *dockeract.Network
			for k := range nets {
				if nets[k].Name == it.ID {
					found = &nets[k]
				}
			}
			switch {
			case found == nil:
				err = fmt.Errorf("%w: already gone", dockeract.ErrNotFound)
			case networkUsedBy(*found, fresh, nil) != "":
				out[i] = Outcome{State: state.ItemSkipped, Err: "a container is on it now (" + networkUsedBy(*found, fresh, nil) + ")"}
				continue
			default:
				err = c.Docker.RemoveNetwork(ctx, found.ID)
			}
		case "volume":
			if by, used := ref[it.ID]; used {
				out[i] = Outcome{State: state.ItemSkipped, Err: "a container references it now (" + by + ")"}
				continue
			}
			err = c.Docker.RemoveVolume(ctx, it.ID)
		default:
			out[i] = Outcome{State: state.ItemFailed, Err: "unknown kind " + it.Kind}
			continue
		}
		switch {
		case err == nil:
			out[i] = Outcome{State: state.ItemDone}
		case errors.Is(err, dockeract.ErrInUse):
			out[i] = Outcome{State: state.ItemSkipped, Err: "in use: " + err.Error()}
		case errors.Is(err, dockeract.ErrNotFound):
			out[i] = Outcome{State: state.ItemSkipped, Err: "already gone"}
		default:
			out[i] = Outcome{State: state.ItemFailed, Err: err.Error()}
		}
	}
	return out, nil
}
