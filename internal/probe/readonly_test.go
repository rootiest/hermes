// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"errors"
	"slices"
	"syscall"
	"testing"
)

func TestAReadOnlyRootIsReported(t *testing.T) {
	was := statfs
	defer func() { statfs = was }()
	var fails error
	flags := int64(0x20) // another flag of the mount
	statfs = func(_ string, st *syscall.Statfs_t) error {
		st.Blocks, st.Bfree, st.Bavail, st.Flags = 100, 50, 50, flags
		return fails
	}
	vital := func(line string) bool {
		return slices.Contains(ReadVitals(t.TempDir(), t.TempDir(), "/").Lines(), line)
	}
	if ReadOnly("/") || !vital("root_ro 0") {
		t.Error("it takes writes")
	}
	flags |= stRDONLY
	if !ReadOnly("/") || !vital("root_ro 1") {
		t.Error("it is read-only")
	}
	fails = errors.New("cannot be asked")
	if ReadOnly("/") || vital("root_ro 1") || vital("root_ro 0") {
		t.Error("not known: not said")
	}
}
