// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package docs

import (
	"reflect"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// The two digests are separate tasks: either may be set without the other, and each is listed on its own.
func TestTasksListsEachDigestOnItsOwn(t *testing.T) {
	weekly := &manifest.TaskConfig{Schedule: "mon 08:00"}
	for name, c := range map[string]struct {
		mt   manifest.Maintenance
		want []string
	}{
		"icon-digest alone": {manifest.Maintenance{IconDigest: weekly}, []string{"`icon-digest`: dry-run, mon 08:00"}},
		"digest alone":      {manifest.Maintenance{Digest: &manifest.TaskConfig{Mode: "on", Schedule: "mon 10:00"}}, []string{"`digest`: on, mon 10:00"}},
		"both": {manifest.Maintenance{IconDigest: weekly, Digest: weekly},
			[]string{"`digest`: dry-run, mon 08:00", "`icon-digest`: dry-run, mon 08:00"}},
	} {
		if got := tasks(&c.mt); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
