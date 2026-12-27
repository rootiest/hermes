// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// DiskErrors reads the errors the kernel has counted on the mounted btrfs and ext4 file systems, by a name a person can read ("btrfs c4f20c13 device 1:
// corruption errors"). Both keep their counts on the disk, so they last over a restart. sys is "/sys"; tests point it at a fixture. A file system without
// counters is left out, one without errors is there with 0.
func DiskErrors(sys string) map[string]uint64 {
	out := map[string]uint64{}
	btrfs, _ := filepath.Glob(filepath.Join(sys, "fs", "btrfs", "*", "devinfo", "*", "error_stats"))
	for _, p := range btrfs {
		dev := filepath.Dir(p)
		id := filepath.Base(filepath.Dir(filepath.Dir(dev)))
		for _, l := range strings.Split(readFile(p), "\n") {
			name, val, ok := strings.Cut(strings.TrimSpace(l), " ")
			n, err := strconv.ParseUint(val, 10, 64)
			if !ok || err != nil {
				continue
			}
			out[fmt.Sprintf("btrfs %.8s device %s: %s errors", id, filepath.Base(dev), strings.TrimSuffix(name, "_errs"))] = n
		}
	}
	ext4, _ := filepath.Glob(filepath.Join(sys, "fs", "ext4", "*", "errors_count"))
	for _, p := range ext4 {
		if n, err := strconv.ParseUint(strings.TrimSpace(readFile(p)), 10, 64); err == nil {
			out[fmt.Sprintf("ext4 %s: errors", filepath.Base(filepath.Dir(p)))] = n
		}
	}
	return out
}
