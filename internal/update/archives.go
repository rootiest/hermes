// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
)

// ArchivesKept is how many updates of one service keep their files from before (the data archive and the compose file's copy) once a newer
// update of it has committed: the newest is the way back from the version that runs, the one before it from the version before.
const ArchivesKept = 2

// archiveFile is a file an update leaves in ~/.hermes-update/<group or services>/: <plan>.tgz and <plan>-<compose file> on the host that updated,
// follow-<service>-<compose service>-<time>-compose.yaml on a backup that followed a move. The plan is <key>-<time>; key names the service.
var archiveFile = regexp.MustCompile(`^((?:update|follow)-.+)-(\d{8}T\d{6})(\.tgz|-.+)$`)

var planTime = regexp.MustCompile(`^(.+)-\d{8}T\d{6}$`)

// KeyOf is the service key of an update plan's ID (update-a-memos-20261123T024835 is update-a-memos): what PruneArchives groups by.
func KeyOf(planID string) string {
	if m := planTime.FindStringSubmatch(planID); m != nil {
		return m[1]
	}
	return planID
}

// PruneArchives removes the files of the updates of one service in dir beyond the newest keep, oldest first, and says which it removed. keys are
// the service's keys: its own, and those its updates had before (a service outside the groups had one per image before hermes #284, update-
// <service>-<compose service>), ordered together by time. An update protect names (its plan ID: key-<time>) is kept whatever its age: a plan
// that failed and needs a person, or one still running. Only files named as an update leaves them are ever looked at; nothing else in dir is
// touched. A missing dir has nothing to remove.
func PruneArchives(dir string, keys []string, keep int, protect func(planID string) bool) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	files := map[string][]string{} // plan ID -> its files
	when := map[string]string{}    // plan ID -> its time
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		m := archiveFile.FindStringSubmatch(e.Name())
		if m == nil || !slices.Contains(keys, m[1]) {
			continue
		}
		id := m[1] + "-" + m[2]
		files[id], when[id] = append(files[id], filepath.Join(dir, e.Name())), m[2]
	}
	ids := make([]string, 0, len(files))
	for id := range files {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { // newest first
		if when[ids[i]] != when[ids[j]] {
			return when[ids[i]] > when[ids[j]]
		}
		return ids[i] > ids[j]
	})
	var removed []string
	var errs []error
	kept := 0
	for _, id := range ids {
		if kept < keep {
			kept++
			continue
		}
		if protect != nil && protect(id) {
			continue
		}
		for _, f := range files[id] {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			removed = append(removed, f)
		}
	}
	sort.Strings(removed)
	return removed, errors.Join(errs...)
}
