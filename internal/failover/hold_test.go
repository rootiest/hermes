// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failover

import (
	"strings"
	"testing"
)

// Group C's deciders, heracles then atlas, each holding as it heard the other (docs/rollout/second-backup.md, "A hold on every decider").
func TestSyncHold(t *testing.T) {
	none := HoldWord{}
	onH := HoldWord{Held: true, Why: "disks", By: "heracles"}
	onA := HoldWord{Held: true, Why: "moving", By: "atlas"}
	old := HoldWord{Held: true, Why: "from before"} // a hold file that does not say where it was written: its host's own
	for name, c := range map[string]struct {
		self   string
		own    HoldWord
		heard  map[string]HoldWord
		held   bool
		by     string
		change string
	}{
		"nothing anywhere":                                     {"atlas", none, map[string]HoldWord{"heracles": none}, false, "", ""},
		"takes heracles's":                                     {"atlas", none, map[string]HoldWord{"heracles": onH}, true, "heracles", "held on heracles, as heracles says: disks"},
		"takes an old file's, as its host's":                   {"atlas", none, map[string]HoldWord{"heracles": old}, true, "heracles", "held on heracles"},
		"keeps it while heracles is silent":                    {"atlas", onH, map[string]HoldWord{}, true, "heracles", ""},
		"drops it once heracles releases":                      {"atlas", onH, map[string]HoldWord{"heracles": none}, false, "", "released on heracles"},
		"keeps its own whatever is heard":                      {"atlas", onA, map[string]HoldWord{"heracles": none}, true, "atlas", ""},
		"an old own file is its own":                           {"atlas", old, map[string]HoldWord{"heracles": none}, true, "atlas", ""},
		"takes back none of its own released":                  {"atlas", none, map[string]HoldWord{"heracles": onA}, false, "", ""},
		"a third's word of heracles's hold, heracles silent":   {"atlas", none, map[string]HoldWord{"iolaus": onH}, true, "heracles", "as iolaus says"},
		"a third's word of heracles's hold, heracles released": {"atlas", none, map[string]HoldWord{"iolaus": onH, "heracles": none}, false, "", ""},
		"released on heracles, iolaus's own stands":            {"atlas", onH, map[string]HoldWord{"heracles": none, "iolaus": {Held: true, Why: "mine"}}, true, "iolaus", "released on heracles"},
	} {
		got, change := SyncHold(c.self, c.own, c.heard)
		if got.Held != c.held || got.By != c.by || (c.change == "") != (change == "") || !strings.Contains(change, c.change) {
			t.Errorf("%s: %+v %q, want held %v by %q, %q", name, got, change, c.held, c.by, c.change)
		}
	}
}
