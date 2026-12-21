// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/catalog"
	"git.rootiest.dev/rootiest/hermes/internal/failover"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// A hold is a person in charge of a failover group (docs/flip.md, step 4): while a decider finds the group's hold file, its policy promotes
// nothing, fails nothing back and asks nothing, as it did for a pool someone disabled in Cloudflare. The file is on the decider, which reads it
// every run. A group with several deciders is held on every one (docs/rollout/second-backup.md, "A hold on every decider"): hold and release tell each other
// decider at once (signed POST /v1/failover/hold), and each decider's runner takes the hold of any other it hears (failover.SyncHold).

// holdPath is a group's hold file (a variable for the tests).
var holdPath = func(group string) string { return filepath.Join(dataDir(), "failover-hold-"+group+".json") }

type hold struct {
	Why string    `json:"why"`
	At  time.Time `json:"at"`
	// By is the decider the hold was written on; "" (a file from before holds reached every decider) is this host.
	By string `json:"by,omitempty"`
}

// readHold is the group's hold, if there is one. A file that cannot be read is a hold all the same: someone meant one.
func readHold(group string) (hold, bool) {
	b, err := os.ReadFile(holdPath(group))
	if err != nil {
		return hold{}, !os.IsNotExist(err)
	}
	var h hold
	if json.Unmarshal(b, &h) != nil {
		h.Why = "(an unreadable hold file)"
	}
	return h, true
}

// holdWord is this host's (self's) hold of group, as the other deciders are told it.
func holdWord(group, self string) failover.HoldWord {
	h, held := readHold(group)
	if !held {
		return failover.HoldWord{}
	}
	return failover.HoldWord{Held: true, Why: h.Why, At: h.At, By: firstNonEmpty(h.By, self)}
}

// setHold writes the group's hold file (w.Held) or removes it.
func setHold(group string, w failover.HoldWord) error {
	p := holdPath(group)
	if !w.Held {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(hold{Why: w.Why, At: w.At, By: w.By})
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

// otherDeciders are the group's deciders but self.
func otherDeciders(m *manifest.Manifest, group, self string) []string {
	var out []string
	for _, d := range m.Deciders(group) {
		if d != self {
			out = append(out, d)
		}
	}
	return out
}

// holdKeeper is this host's api.Holder.
type holdKeeper struct {
	m    *manifest.Manifest
	self string
}

func (k holdKeeper) Hold(group string) (failover.HoldWord, error) {
	if !slices.Contains(k.m.Deciders(group), k.self) {
		return failover.HoldWord{}, nil
	}
	return holdWord(group, k.self), nil
}

func (k holdKeeper) SetHold(group, caller string, w failover.HoldWord) error {
	if ds := k.m.Deciders(group); caller == k.self || !slices.Contains(ds, k.self) || !slices.Contains(ds, caller) {
		return fmt.Errorf("%w: group %s is decided by %v (this host %s, asked by %s)", api.ErrNotAllowed, group, ds, k.self, caller)
	}
	return setHold(group, w)
}

// pushHold tells each of the group's other deciders this host's hold (w.Held) or its release, signed; what each answered (nil: it took it).
func pushHold(ctx context.Context, m *manifest.Manifest, group, self string, w failover.HoldWord, sign func(*http.Request, []byte, string) error) map[string]error {
	client := &http.Client{Timeout: 10 * time.Second}
	body, _ := json.Marshal(struct {
		Group string `json:"group"`
		failover.HoldWord
	}{group, w})
	out := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range otherDeciders(m, group, self) {
		wg.Go(func() {
			err := func() error {
				if sign == nil {
					return errors.New("this host has no host key to sign with")
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, peerBase(m.Hosts[d])+"/v1/failover/hold", bytes.NewReader(body))
				if err != nil {
					return err
				}
				req.Header.Set("Content-Type", "application/json")
				if err := sign(req, body, d); err != nil {
					return err
				}
				resp, err := client.Do(req)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
					return fmt.Errorf("answered %s: %s", resp.Status, bytes.TrimSpace(msg))
				}
				return nil
			}()
			mu.Lock()
			out[d] = err
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

// heardHolds asks each of the group's other deciders for its hold (GET /v1/failover/hold/<group>); one that does not answer, or answers for
// another host or group, is left out.
func heardHolds(ctx context.Context, m *manifest.Manifest, group, self string, client *http.Client) map[string]failover.HoldWord {
	out := map[string]failover.HoldWord{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range otherDeciders(m, group, self) {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerBase(m.Hosts[d])+"/v1/failover/hold/"+url.PathEscape(group), nil)
			if err != nil {
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var a api.HoldAnswer
			if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&a) != nil || a.Host != d || a.Group != group {
				return
			}
			mu.Lock()
			out[d] = a.HoldWord
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

// syncedHold is the live runner's Held for self, one of a group's several deciders: before it reads its own hold file it hears the others' and
// takes or drops a hold as failover.SyncHold says, writing the file. A decider that does not answer changes nothing.
func syncedHold(m *manifest.Manifest, group, self string) func() bool {
	client := &http.Client{Timeout: 5 * time.Second}
	return func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		heard := heardHolds(ctx, m, group, self, client)
		next, change := failover.SyncHold(self, holdWord(group, self), heard)
		if change != "" {
			if err := setHold(group, next); err != nil {
				log.Printf("live %s: the hold: %s, but it could not be written: %v", group, change, err)
			} else {
				log.Printf("live %s: the hold: %s", group, change)
			}
		}
		_, held := readHold(group)
		return held || next.Held
	}
}

// holdDecider loads the host's manifest and checks the group is one this host decides, as any of its deciders (a hold anywhere else is read by no
// one).
func holdDecider(group string, stderr io.Writer) (*manifest.Manifest, string, bool) {
	mp := defaultManifestPath()
	if mp == "" {
		fmt.Fprintf(stderr, "hermes: no manifest found (looked in %v)\n", manifestSearch())
		return nil, "", false
	}
	m, err := loadManifest(mp)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return nil, "", false
	}
	if _, ok := m.FailoverGroups[group]; !ok {
		fmt.Fprintf(stderr, "hermes: no failover group %q\n", group)
		return nil, "", false
	}
	self, ds := catalog.Self(m), m.Deciders(group)
	if !slices.Contains(ds, self) {
		fmt.Fprintf(stderr, "hermes: group %s is decided by %v, not this host (%s): hold it there\n", group, ds, self)
		return nil, "", false
	}
	return m, self, true
}

// tellDeciders sends w to the group's other deciders and says which took it; false when one did not.
func tellDeciders(m *manifest.Manifest, group, self string, w failover.HoldWord, stdout, stderr io.Writer) bool {
	others := otherDeciders(m, group, self)
	if len(others) == 0 {
		return true
	}
	var sign func(*http.Request, []byte, string) error
	if k := loadHostKey(m, self, defaultHostKey()); k != nil {
		sign = hostSigner(k, self)
	}
	what := map[bool]string{true: "the hold", false: "the release"}[w.Held]
	answers := pushHold(context.Background(), m, group, self, w, sign)
	var missed []string
	for _, d := range others {
		if err := answers[d]; err != nil {
			fmt.Fprintf(stderr, "hermes: %s did not take %s: %v\n", d, what, err)
			missed = append(missed, d)
		} else {
			fmt.Fprintf(stdout, "%s took %s\n", d, what)
		}
	}
	if len(missed) == 0 {
		return true
	}
	sort.Strings(missed)
	if w.Held {
		fmt.Fprintf(stderr, "hermes: group %s is held here and on every decider that took it; %s did not take it now, and holds once it hears one that does\n", group, strings.Join(missed, ", "))
	} else {
		fmt.Fprintf(stderr, "hermes: %s did not take the release: a hold there stands, and the deciders that hear it hold again; run `hermes failover release %s` again once it answers\n", strings.Join(missed, ", "), group)
	}
	return false
}

// failoverHold is `hermes failover hold <group> <why...>`.
func failoverHold(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Fprintln(stdout, "usage: hermes failover hold <group> <why...>   (on any of the group's deciders)")
		return 0
	}
	if len(args) < 2 {
		fmt.Fprintln(stderr, "usage: hermes failover hold <group> <why...>   (on any of the group's deciders)")
		return 2
	}
	group, why := args[0], strings.Join(args[1:], " ")
	m, self, ok := holdDecider(group, stderr)
	if !ok {
		return 1
	}
	w := failover.HoldWord{Held: true, Why: why, At: time.Now().UTC(), By: self}
	if err := setHold(group, w); err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "group %s is held: nothing is promoted or failed back until `hermes failover release %s` (%s)\n", group, group, why)
	if !tellDeciders(m, group, self, w, stdout, stderr) {
		return 1
	}
	return 0
}

// failoverRelease is `hermes failover release <group>`.
func failoverRelease(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Fprintln(stdout, "usage: hermes failover release <group>   (on any of the group's deciders)")
		return 0
	}
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: hermes failover release <group>   (on any of the group's deciders)")
		return 2
	}
	group := args[0]
	m, self, ok := holdDecider(group, stderr)
	if !ok {
		return 1
	}
	h, held := readHold(group)
	if held {
		if err := setHold(group, failover.HoldWord{}); err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "group %s is released (it was held since %s: %s); the decider counts afresh from its next run\n", group, h.At.Format("2006-01-02 15:04 UTC"), h.Why)
	} else {
		fmt.Fprintf(stdout, "group %s is not held here\n", group)
	}
	if !tellDeciders(m, group, self, failover.HoldWord{}, stdout, stderr) {
		return 1
	}
	return 0
}
