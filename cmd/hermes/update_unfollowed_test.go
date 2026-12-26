// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/fence"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/selffence"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/update"
)

const giteaOld, giteaNew = "gitea/gitea:28.3.0", "gitea/gitea:28.3.2"

// followRig is group a's home (Atlas) with Gitea on giteaNew, and its backup (Heracles), whose compose file names giteaOld.
type followRig struct {
	m                *manifest.Manifest
	db               *state.DB
	home, homeFile   string
	standby, bckFile string
	item             update.HomeItem
	down             error // what asking Heracles fails with
	asked            []*api.SyncMove
	events           []string
}

func newFollowRig(t *testing.T) *followRig {
	t.Helper()
	m, err := loadManifestFromString(updateManifest)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Setenv("HOME", root)
	os.MkdirAll(dataDir(), 0o700)
	db, err := state.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &followRig{m: m, db: db, home: filepath.Join(root, "atlas"), standby: filepath.Join(root, "heracles")}
	write := func(home, image string) string {
		dir := filepath.Join(home, "docker/gitea")
		os.MkdirAll(dir, 0o755)
		f := filepath.Join(dir, "compose.yaml")
		os.WriteFile(f, []byte("services:\n  gitea:\n    image: "+image+"\n"), 0o644)
		return f
	}
	r.homeFile, r.bckFile = write(r.home, giteaNew), write(r.standby, giteaOld)
	r.item = update.HomeItem{Service: "gitea", Compose: "gitea", Dir: filepath.Dir(r.homeFile), Ref: giteaOld, From: "gitea/gitea@sha256:new", File: r.homeFile,
		Written: giteaOld, To: giteaNew, Current: "28.3.0", Candidate: "28.3.2", Action: update.HomeUpdate}
	image, ask, moves := updatedImage, askBackup, homeMoves
	t.Cleanup(func() { updatedImage, askBackup, homeMoves = image, ask, moves })
	updatedImage = func(context.Context, update.HomeItem) (*api.SyncImage, error) {
		return &api.SyncImage{Service: "gitea", Ref: giteaNew, ID: "sha256:new"}, nil
	}
	askBackup = func(ctx context.Context, m *manifest.Manifest, _, backup, group string, img *api.SyncImage, mv *api.SyncMove) (update.Plan, bool, error) {
		r.asked = append(r.asked, mv)
		if r.down != nil {
			return update.Plan{}, false, r.down
		}
		if mv != nil {
			if err := makeMove(ctx, m, group, backup, r.standby, db, *mv, io.Discard); err != nil {
				return update.Plan{}, false, err
			}
		}
		return update.Plan{Self: backup, Items: []update.Item{{Ref: img.Ref, Action: update.Synced}}}, false, nil
	}
	homeMoves = func(ctx context.Context, m *manifest.Manifest, group string) ([]api.SyncMove, error) {
		return movesOf(m, "atlas", func() (*state.DB, error) { return state.Open(filepath.Join(root, "state.db")) })(ctx, "heracles", group)
	}
	return r
}

func (r *followRig) refollow(ctx context.Context) (int, string) {
	var out bytes.Buffer
	code := refollow(ctx, r.m, "a", "atlas", r.db, nil, func(s string) { r.events = append(r.events, s) }, &out, &out)
	return code, out.String()
}

// miss is the update of Gitea on the home while Heracles does not answer.
func (r *followRig) miss(t *testing.T) {
	t.Helper()
	r.down = errors.New("connection refused")
	if c := follow1(context.Background(), r.m, "a", "atlas", r.item, []string{"heracles"}, r.db, func(string) {}, io.Discard, io.Discard); c != 1 {
		t.Fatal("it did not follow")
	}
	r.asked = nil
}

func names(t *testing.T, file, image string) bool {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(b), "image: "+image+"\n")
}

// A backup that did not answer when the home moved a tag is asked again by the home's next run, with the move, until it has followed.
func TestTheHomeAsksABackupAgainUntilItFollowed(t *testing.T) {
	r := newFollowRig(t)
	ctx := context.Background()
	r.miss(t)
	// a dry run names it, and the scheduled task has it as an item though nothing else has an update
	rep := &updateReport{}
	var out bytes.Buffer
	sayUnfollowed(withReport(ctx, rep), r.db, "a", &out)
	if !strings.Contains(out.String(), "heracles did not follow the update of gitea to "+giteaNew) {
		t.Error(out.String())
	}
	task := &updateTask{run: func(ctx context.Context, _ bool, _, _ io.Writer) int {
		sayUnfollowed(ctx, r.db, "a", io.Discard)
		return 0
	}}
	if p, err := task.Plan(ctx); err != nil || len(p.Items) != 1 || p.Items[0].ID != "gitea" || !strings.Contains(p.Items[0].Reason, "asks heracles again to follow: 28.3.0 -> 28.3.2") {
		t.Errorf("%+v %v", p, err)
	}
	// still down: said, kept, and the run may go on
	if code, s := r.refollow(withReport(ctx, rep)); code != codeGoOn || !strings.Contains(s, "connection refused") {
		t.Errorf("%d %s", code, s)
	}
	if o := rep.Outcomes; len(o) != 1 || o[0].Result != updFailed || !strings.Contains(o[0].Detail, "did not follow") {
		t.Errorf("%+v", o)
	}
	r.down, r.asked = nil, nil
	if code, s := r.refollow(ctx); code != 0 || !names(t, r.bckFile, giteaNew) {
		t.Errorf("%d %s", code, s)
	}
	if len(r.asked) != 1 || r.asked[0] == nil || r.asked[0].From != giteaOld || r.asked[0].To != giteaNew {
		t.Errorf("%+v", r.asked)
	}
	if code, _ := r.refollow(ctx); code != 0 || len(r.asked) != 1 {
		t.Error("one that followed is not asked again")
	}
}

// The sync by hand on the backup finds the move it missed and makes it, by the rules of the normal path: a file that names another image than the
// home's did is left to a person.
func TestTheSyncMakesTheMoveItMissed(t *testing.T) {
	r := newFollowRig(t)
	ctx := context.Background()
	r.miss(t)
	var out, errb bytes.Buffer
	followMissed(ctx, r.m, "a", "heracles", r.standby, r.db, false, &out, &errb)
	if !strings.Contains(out.String(), "--sync-standby moves it here too") || !names(t, r.bckFile, giteaOld) {
		t.Errorf("without --sync-standby it is only said: %s %s", out.String(), errb.String())
	}
	followMissed(ctx, r.m, "a", "heracles", r.standby, r.db, true, &out, &errb)
	if !names(t, r.bckFile, giteaNew) || errb.Len() > 0 {
		t.Errorf("%s %s", out.String(), errb.String())
	}
	if kept, _ := filepath.Glob(filepath.Join(r.standby, ".hermes-update/a/follow-gitea-gitea-*-compose.yaml")); len(kept) != 1 || !names(t, kept[0], giteaOld) {
		t.Errorf("the file from before is kept: %v", kept)
	}
	// the home asks once more and hears that it followed
	r.down = nil
	if code, s := r.refollow(ctx); code != 0 {
		t.Error(s)
	}
	if mv, _ := homeMoves(ctx, r.m, "a"); len(mv) != 0 {
		t.Errorf("%+v", mv)
	}

	r.miss(t)
	os.WriteFile(r.bckFile, []byte("services:\n  gitea:\n    image: gitea/gitea:27.0.0\n"), 0o644)
	followMissed(ctx, r.m, "a", "heracles", r.standby, r.db, true, &out, &errb)
	if !names(t, r.bckFile, "gitea/gitea:27.0.0") || !strings.Contains(errb.String(), "move it by hand") {
		t.Errorf("%s", errb.String())
	}
}

// What the home named once is not what a backup follows: a file changed by hand since then ends it.
func TestAMoveTheHomeNoLongerNamesIsForgotten(t *testing.T) {
	r := newFollowRig(t)
	ctx := context.Background()
	r.miss(t)
	r.down = nil
	os.WriteFile(r.homeFile, []byte("services:\n  gitea:\n    image: "+giteaOld+"\n"), 0o644)
	if mv, err := homeMoves(ctx, r.m, "a"); err != nil || len(mv) != 0 {
		t.Errorf("%+v %v", mv, err)
	}
	if code, _ := r.refollow(ctx); code != 0 || len(r.asked) != 0 || len(r.events) != 1 {
		t.Errorf("%d %v %v", code, r.asked, r.events)
	}
	if list, _ := loadUnfollowed(ctx, r.db, "a"); len(list) != 0 {
		t.Errorf("%+v", list)
	}
	// a file that cannot be read says nothing: it is kept, and nobody is asked
	os.WriteFile(r.homeFile, []byte("services:\n  gitea:\n    image: "+giteaNew+"\n"), 0o644)
	r.miss(t)
	os.Remove(r.homeFile)
	if code, _ := r.refollow(ctx); code != codeGoOn || len(r.asked) != 0 {
		t.Errorf("%d %v", code, r.asked)
	}
	if list, _ := loadUnfollowed(ctx, r.db, "a"); len(list) != 1 {
		t.Errorf("%+v", list)
	}
}

// A newer image of the same tag does not make a missed move forgotten.
func TestALaterUpdateKeepsTheMissedMove(t *testing.T) {
	r := newFollowRig(t)
	ctx := context.Background()
	r.miss(t)
	later := update.HomeItem{Service: "gitea", Compose: "gitea", Dir: r.item.Dir, Ref: giteaNew, From: "gitea/gitea@sha256:newer", Action: update.HomeUpdate}
	if err := noteUnfollowed(ctx, r.db, "a", later, []string{"heracles"}); err != nil {
		t.Fatal(err)
	}
	list, _ := loadUnfollowed(ctx, r.db, "a")
	if len(list) != 1 || list[0].Item.From != later.From || list[0].Item.Written != giteaOld || list[0].Item.To != giteaNew {
		t.Errorf("%+v", list)
	}
}

func TestOnlyTheGroupsBackupsReadItsMoves(t *testing.T) {
	r := newFollowRig(t)
	r.miss(t)
	open := func() (*state.DB, error) { return state.Open(filepath.Join(filepath.Dir(r.home), "state.db")) }
	for _, tc := range []struct{ self, caller, group string }{{"atlas", "atlas", "a"}, {"atlas", "iolaus", "a"}, {"heracles", "heracles", "a"}, {"atlas", "heracles", "z"}} {
		if _, err := movesOf(r.m, tc.self, open)(context.Background(), tc.caller, tc.group); !errors.Is(err, api.ErrNotAllowed) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	mv, err := movesOf(r.m, "atlas", open)(context.Background(), "heracles", "a")
	if err != nil || !slices.Equal(mv, []api.SyncMove{{Service: "gitea", Compose: "gitea", From: giteaOld, To: giteaNew}}) {
		t.Errorf("%+v %v", mv, err)
	}
}

// A home whose self-fence has stopped its copies updates nothing, and asks no backup to follow: it cannot tell whether the group moved, and an
// update would start what the self-fence stopped.
func TestASelfFencedHomeUpdatesNothing(t *testing.T) {
	r := newFollowRig(t)
	ctx := context.Background()
	if err := r.db.SetPlacement(ctx, state.Placement{Group: "a", Owner: "atlas", Epoch: 1, Since: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := noteUnfollowed(ctx, r.db, "a", r.item, []string{"heracles"}); err != nil {
		t.Fatal(err)
	}
	if p := homeProblems(ctx, "a", "atlas", r.db); len(p) != 0 {
		t.Fatalf("at home: %q", p)
	}
	rec := selfFenceRecord{State: selffence.State{Fenced: true, From: time.Now()}}
	if err := writeSelfFence(selfFencePath("a"), rec); err != nil {
		t.Fatal(err)
	}
	if p := homeProblems(ctx, "a", "atlas", r.db); len(p) != 0 {
		t.Errorf("a dry run stopped nothing: %q", p)
	}
	rec.Stopped = []fence.Copy{{Service: "gitea", Dir: "docker/gitea", Compose: "gitea"}}
	if err := writeSelfFence(selfFencePath("a"), rec); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := updateHomeDB(ctx, r.m, "a", "atlas", r.db, nil, true, false, &out, &errb); code != 1 || !strings.Contains(errb.String(), "the self-fence has stopped gitea/gitea") || len(r.asked) != 0 {
		t.Errorf("%d %q, asked %d times", code, errb.String(), len(r.asked))
	}
}
