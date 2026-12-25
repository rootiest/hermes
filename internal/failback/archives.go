// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"git.rootiest.dev/rootiest/hermes/internal/update"
)

// ArchivesKept is how many of a group's receives keep their archive (the home's data from before) once a newer one has succeeded: only the newest,
// the way back from the data the home serves now. An older one is the home's data from before an earlier failback, which nothing goes back to,
// and it can be large (three of Gitea's held 18 GB of Prometheus's disk for two months, hermes #377).
const ArchivesKept = 1

// archiveFile is the archive a receive leaves in ~/.hermes-failback/<group>/: before-<plan>.tgz. The plan is <group>-receive-<the backup's plan>, whose
// ID ends in its time and a few random digits (c-receive-c-failback-20261026T022255-525ac5).
var archiveFile = regexp.MustCompile(`^before-((.+?)-` + KindReceive + `-.+-(\d{8}T\d{6})(?:-[0-9a-f]+)?)\.tgz$`)

// ArchiveRoot is the folder that holds every group's failback files.
func ArchiveRoot(homeDir string) string { return filepath.Join(homeDir, ".hermes-failback") }

// Archive is where a receive plan keeps the home's data from before.
func Archive(homeDir, group, planID string) string {
	return filepath.Join(ArchiveRoot(homeDir), group, "before-"+planID+".tgz")
}

// archiveName reads the name of a receive's archive (update.NameParser).
func archiveName(name string) (plan, key, when string, ok bool) {
	m := archiveFile.FindStringSubmatch(name)
	if m == nil {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// ListArchives lists the archives receives left on this host, by group (all of them when groups is empty), newest first; with verify each is read
// through to its end.
func ListArchives(homeDir string, groups []string, verify bool) ([]update.Archive, error) {
	return update.ListArchivesNamed(ArchiveRoot(homeDir), groups, verify, archiveName)
}

// PruneArchives removes the archives of a group's receives beyond the newest keep, and says which it removed. One whose plan protect names is kept
// whatever its age: the receive that just ended, one that failed and needs a person, one still running. Only files named as a receive of this
// group leaves them are ever looked at; the staged and set-aside copies beside them are not (the next receive clears those). A missing folder
// has nothing to remove.
func PruneArchives(homeDir, group string, keep int, protect func(planID string) bool) ([]string, error) {
	dir := filepath.Join(ArchiveRoot(homeDir), group)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type archive struct{ plan, when, file string }
	var found []archive
	for _, e := range entries {
		plan, _, when, ok := archiveName(e.Name())
		if !ok || !e.Type().IsRegular() || !strings.HasPrefix(plan, group+"-"+KindReceive+"-") {
			continue
		}
		found = append(found, archive{plan, when, filepath.Join(dir, e.Name())})
	}
	sort.Slice(found, func(i, j int) bool { // newest first
		if found[i].when != found[j].when {
			return found[i].when > found[j].when
		}
		return found[i].plan > found[j].plan
	})
	var removed []string
	var errs []error
	for i, a := range found {
		if i < keep || (protect != nil && protect(a.plan)) {
			continue
		}
		if err := os.Remove(a.file); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, a.file)
	}
	sort.Strings(removed)
	return removed, errors.Join(errs...)
}
