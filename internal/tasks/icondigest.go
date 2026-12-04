// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package tasks

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// DigestFinding is one icon finding of one host, as that host's catalog drift reports it.
type DigestFinding struct {
	Host, Service, Code, Message string
}

// The drift codes the digest is about. Info-level ones (icon-unrecorded, icon-untracked) are for `hermes icons status`, not for a push.
var digestCodes = map[string]int{"icon-missing-upstream": 0, "icon-stale": 1, "icon-unreadable": 2}

// IconNeedsAttention says whether an icon finding is one a digest tells.
func IconNeedsAttention(code string) bool { _, ok := digestCodes[code]; return ok }

// maxDigestBody keeps the message well inside ntfy's 4 KB limit.
const maxDigestBody = 3500

// IconDigest sends the weekly ntfy digest of icons that are stale, unreadable or gone upstream, for the whole fleet. It runs on the witness only. Its
// "removal" is a message: the plan is the findings it would put in it, and a dry-run records the plan and sends nothing.
type IconDigest struct {
	// Fleet gathers every host's icon findings and names the hosts that could not be asked.
	Fleet func(ctx context.Context) (findings []DigestFinding, unreachable []string, err error)
	// Send publishes the message.
	Send func(ctx context.Context, title, body string) error
}

func (IconDigest) Name() string { return "icon-digest" }

func (d *IconDigest) Plan(ctx context.Context) (Plan, error) {
	all, unreachable, err := d.Fleet(ctx)
	if err != nil {
		return Plan{}, err
	}
	var items []Item
	hosts := map[string]bool{}
	for _, f := range all {
		if _, ok := digestCodes[f.Code]; !ok {
			continue
		}
		hosts[f.Host] = true
		items = append(items, Item{Kind: "icon-finding", ID: f.Host + "/" + f.Service + "/" + f.Code, Reason: f.Message})
	}
	sort.SliceStable(items, func(i, j int) bool {
		ci, cj := digestCodes[codeOf(items[i].ID)], digestCodes[codeOf(items[j].ID)]
		if ci != cj {
			return ci < cj
		}
		return items[i].ID < items[j].ID
	})
	note := "every icon is current"
	if len(items) > 0 {
		note = fmt.Sprintf("%d finding(s) on %d host(s)", len(items), len(hosts))
	}
	if len(unreachable) > 0 {
		sort.Strings(unreachable)
		note += "; could not ask " + strings.Join(unreachable, ", ")
	}
	return Plan{Items: items, Note: note}, nil
}

func codeOf(id string) string { return id[strings.LastIndex(id, "/")+1:] }

// body lays the findings out by host, worst first within a host, and stops before the message gets too long.
func digestBody(items []Item, note string) string {
	byHost := map[string][]Item{}
	var hosts []string
	for _, it := range items {
		h := it.ID[:strings.Index(it.ID, "/")]
		if _, ok := byHost[h]; !ok {
			hosts = append(hosts, h)
		}
		byHost[h] = append(byHost[h], it)
	}
	sort.Strings(hosts)
	var b strings.Builder
	shown := 0
	for _, h := range hosts {
		head := h + "\n"
		if b.Len()+len(head) > maxDigestBody {
			break
		}
		b.WriteString(head)
		for _, it := range byHost[h] {
			line := "- " + it.Reason + "\n"
			if b.Len()+len(line) > maxDigestBody {
				break
			}
			b.WriteString(line)
			shown++
		}
	}
	if shown < len(items) {
		fmt.Fprintf(&b, "... and %d more (hermes icons status on each host)\n", len(items)-shown)
	}
	if i := strings.Index(note, "; could not ask"); i >= 0 {
		b.WriteString("\n" + note[i+2:] + ": their findings may be missing\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func (d *IconDigest) Apply(ctx context.Context, p Plan) ([]Outcome, error) {
	if len(p.Items) == 0 {
		return nil, nil // nothing to tell: a digest of good news is not sent
	}
	title := fmt.Sprintf("Icons need attention: %d", len(p.Items))
	if err := d.Send(ctx, title, digestBody(p.Items, p.Note)); err != nil {
		// Nothing was sent, so the items stay "planned" and the run says why (the framework's rule for an Apply that fails).
		return nil, fmt.Errorf("sending the digest: %w", err)
	}
	out := make([]Outcome, len(p.Items))
	for i := range out {
		out[i] = Outcome{State: state.ItemDone}
	}
	return out, nil
}
