// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// unfollowed is an update of one image on a group's home that a backup has not followed yet. It is kept from right after the update until each
// backup has followed, so that one which was restarting or down is asked again by the home's next run, or makes the move itself (homeMoves).
type unfollowed struct {
	Item    update.HomeItem `json:"item"`
	Backups []string        `json:"backups"`
}

// unfollowedKey is where a group's are kept in the state database (the policy-state table, as rejectedKey).
func unfollowedKey(group string) string { return "update:unfollowed:" + group }

func loadUnfollowed(ctx context.Context, db *state.DB, group string) ([]unfollowed, error) {
	b, _, err := db.LoadShadow(ctx, unfollowedKey(group))
	if err != nil || b == nil {
		return nil, err
	}
	var out []unfollowed
	return out, json.Unmarshal(b, &out)
}

func saveUnfollowed(ctx context.Context, db *state.DB, group string, list []unfollowed) error {
	if list == nil {
		list = []unfollowed{}
	}
	b, _ := json.Marshal(list)
	return db.SaveShadow(context.WithoutCancel(ctx), unfollowedKey(group), b, time.Now())
}

// noteUnfollowed keeps that backups have not followed the update of it (none: every one has). A newer update of the same image takes the older
// one's place, but for a tag the older one moved and the newer one kept: a backup that missed that move still has to make it.
func noteUnfollowed(ctx context.Context, db *state.DB, group string, it update.HomeItem, backups []string) error {
	list, err := loadUnfollowed(ctx, db, group)
	if err != nil {
		return err
	}
	it = leanItems([]update.HomeItem{it})[0]
	var out []unfollowed
	for _, u := range list {
		if u.Item.Service != it.Service || u.Item.Compose != it.Compose {
			out = append(out, u)
			continue
		}
		if len(backups) > 0 && it.To == "" && u.Item.To != "" && update.SameImage(u.Item.To, it.Ref) {
			it.Ref, it.File, it.Written, it.To = u.Item.Ref, u.Item.File, u.Item.Written, u.Item.To
		}
	}
	if len(backups) > 0 {
		out = append(out, unfollowed{Item: it, Backups: backups})
	}
	return saveUnfollowed(ctx, db, group, out)
}

// stillNamed says whether the home's compose file names the image the update left it on: a person may have changed it since, and a backup must
// follow what the home names, not what it named once. An error when it cannot be told.
func stillNamed(it update.HomeItem) (bool, error) {
	var files []string
	if it.File != "" {
		files = []string{it.File}
	}
	_, image, err := update.ImageAt(it.Dir, it.Compose, files)
	switch {
	case err != nil && it.To == "":
		return true, nil // no file is moved for it: asking pulls the image that runs, at worst for nothing
	case err != nil:
		return false, err
	}
	return update.SameImage(image, followedRef(it)), nil
}

// askBackup is askBackupToSync, replaced by the tests.
var askBackup = askBackupToSync

// refollow asks the group's backups again to follow the updates they have not followed (only, when not empty, those of these services), as right
// after the update: a backup makes a move only under update.FollowMove's rules. Its code is codeGoOn when one still did not: the run goes on, since
// what the home runs is healthy and the next moves are checked with every backup anyway (checkMoves).
func refollow(ctx context.Context, m *manifest.Manifest, group, self string, db *state.DB, only []string, record func(string), stdout, stderr io.Writer) int {
	list, err := loadUnfollowed(ctx, db, group)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: group %s: the updates a backup did not follow could not be read: %v\n", group, err)
		return codeGoOn
	}
	code := 0
	for _, u := range list {
		it := u.Item
		if len(only) > 0 && !slices.Contains(only, it.Service) {
			continue
		}
		if stopBefore(ctx, "asking again to follow the update of "+itemLabel(it), stderr) {
			return codeGoOn
		}
		var backups []string
		for _, b := range u.Backups {
			if slices.Contains(m.FailoverGroups[group].Backups, b) && slices.Contains(m.GroupServices(group), it.Service) {
				backups = append(backups, b)
			}
		}
		named, err := stillNamed(it)
		if err != nil {
			why := fmt.Sprintf("updated on %s, but %s did not follow, and is not asked again: which image %s names now cannot be told (%v)", self, strings.Join(backups, " and "), itemLabel(it), err)
			fmt.Fprintf(stderr, "hermes: %s: %s\n", itemLabel(it), why)
			reportOf(ctx).outcome(group, it, updFailed, why)
			code = codeGoOn
			continue
		}
		if !named || len(backups) == 0 {
			record(fmt.Sprintf("%s is not asked again to follow the update of %s to %s: %s names another image by now, or that host is no longer its backup",
				strings.Join(u.Backups, " and "), itemLabel(it), followedRef(it), self))
			if err := noteUnfollowed(ctx, db, group, it, nil); err != nil {
				fmt.Fprintf(stderr, "hermes: %v\n", err)
			}
			continue
		}
		fmt.Fprintf(stdout, "%s did not follow the update of %s to %s: asking again\n", strings.Join(backups, " and "), itemLabel(it), followedRef(it))
		reportOf(ctx).outcome(group, it, updApplied, "")
		if follow1(ctx, m, group, self, it, backups, db, record, stdout, stderr) != 0 {
			code = codeGoOn
		}
	}
	return code
}

// sayUnfollowed has a dry run name the follows its applying run asks for again, in what it prints and in its report.
func sayUnfollowed(ctx context.Context, db *state.DB, group string, stdout io.Writer) {
	list, _ := loadUnfollowed(ctx, db, group)
	for _, u := range list {
		fmt.Fprintf(stdout, "not followed: %s did not follow the update of %s to %s: the next run that applies asks again\n", strings.Join(u.Backups, " and "), itemLabel(u.Item), followedRef(u.Item))
		reportOf(ctx).unfollowed(group, u)
	}
}

// movesOf answers GET /v1/update/moves/{group}: the moves of a compose tag this host, the group's home, made and caller, one of its backups, has not
// followed. A move the home's compose file no longer names is left out, as is one that cannot be read.
func movesOf(m *manifest.Manifest, self string, openDB func() (*state.DB, error)) api.MovesReader {
	return func(ctx context.Context, caller, group string) ([]api.SyncMove, error) {
		g, ok := m.FailoverGroups[group]
		if !ok || g.Drill || g.Home != self || !slices.Contains(g.Backups, caller) {
			return nil, api.ErrNotAllowed
		}
		db, err := openDB()
		if err != nil {
			return nil, err
		}
		defer db.Close()
		list, err := loadUnfollowed(ctx, db, group)
		if err != nil {
			return nil, err
		}
		out := []api.SyncMove{}
		for _, u := range list {
			mv := moveOf(u.Item)
			if mv == nil || !slices.Contains(u.Backups, caller) || !slices.Contains(m.GroupServices(group), mv.Service) {
				continue
			}
			if named, err := stillNamed(u.Item); err == nil && named {
				out = append(out, *mv)
			}
		}
		return out, nil
	}
}

// homeMoves asks the group's home which moves of a compose tag this backup has not followed (GET /v1/update/moves/<group>); none from a home whose
// Hermes keeps none (404).
var homeMoves = func(ctx context.Context, m *manifest.Manifest, group string) ([]api.SyncMove, error) {
	home := m.FailoverGroups[group].Home
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerBase(m.Hosts[home])+"/v1/update/moves/"+url.PathEscape(group), nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, nil
	default:
		return nil, fmt.Errorf("%s answered %s", home, resp.Status)
	}
	var a api.MovesAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return nil, err
	}
	if a.Host != home || a.Group != group {
		return nil, fmt.Errorf("%s answered for %s's group %s", home, a.Host, a.Group)
	}
	return a.Moves, nil
}

// followMissed makes the moves of the home this backup missed in its own compose files, each under the same rules as when the home asks
// (followMove); without apply it only says what would be made. One that cannot be made is said and left: the plan then shows the other tag. The group
// must be idle (syncProblems), which the caller has checked when it applies.
func followMissed(ctx context.Context, m *manifest.Manifest, group, self, home string, db *state.DB, apply bool, stdout, stderr io.Writer) {
	from := m.FailoverGroups[group].Home
	moves, err := homeMoves(ctx, m, group)
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %s could not be asked which tags it moved (%v): this host's compose files stay as they are\n", from, err)
		return
	}
	for _, mv := range moves {
		if !slices.Contains(m.GroupServices(group), mv.Service) {
			fmt.Fprintf(stderr, "hermes: %s is not a service of group %s\n", mv.Service, group)
			continue
		}
		if !apply {
			if _, _, err := followMove(m, group, self, home, mv, true, time.Now()); err != nil {
				fmt.Fprintf(stderr, "hermes: %s/%s: %s moved %s to %s, which cannot be followed here: %v\n", mv.Service, mv.Compose, from, mv.From, mv.To, err)
			} else {
				fmt.Fprintf(stdout, "%s/%s: %s moved %s to %s: --sync-standby moves it here too\n", mv.Service, mv.Compose, from, mv.From, mv.To)
			}
			continue
		}
		if err := makeMove(ctx, m, group, self, home, db, mv, stdout); err != nil {
			fmt.Fprintf(stderr, "hermes: %s/%s: %s moved %s to %s, which could not be followed here: %v\n", mv.Service, mv.Compose, from, mv.From, mv.To, err)
		}
	}
}

// makeMove makes one move of the home in this backup's compose file, and records it.
func makeMove(ctx context.Context, m *manifest.Manifest, group, self, home string, db *state.DB, mv api.SyncMove, stdout io.Writer) error {
	file, moved, err := followMove(m, group, self, home, mv, false, time.Now())
	if err != nil || !moved {
		return err
	}
	fmt.Fprintf(stdout, "%s now names %s for %s, as its home's does (was %s)\n", file, mv.To, mv.Compose, mv.From)
	_ = db.RecordFailoverEvent(ctx, state.FailoverEvent{Group: group, At: time.Now().UTC(), Kind: "update",
		Detail: fmt.Sprintf("%s now names %s for %s, as its home's does (was %s)", file, mv.To, mv.Compose, mv.From)})
	return nil
}
