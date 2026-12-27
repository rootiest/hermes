// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestDiskErrors(t *testing.T) {
	sys := t.TempDir()
	for p, text := range map[string]string{
		"fs/btrfs/c4f20c13-0875-4d1c-a816-315533ed3ad0/devinfo/1/error_stats": "write_errs 0\ncorruption_errs 68\nodd\n",
		"fs/btrfs/features/raid1c34":                                          "1\n",
		"fs/ext4/sda1/errors_count":                                           "3\n",
		"fs/ext4/sda2/errors_count":                                           "none\n",
	} {
		f := filepath.Join(sys, p)
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]uint64{"btrfs c4f20c13 device 1: write errors": 0, "btrfs c4f20c13 device 1: corruption errors": 68, "ext4 sda1: errors": 3}
	if got := DiskErrors(sys); !maps.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
	if got := DiskErrors(t.TempDir()); len(got) != 0 {
		t.Errorf("no counters: %v", got)
	}
}
