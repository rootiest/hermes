// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"errors"
	"os"
	"path/filepath"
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

func TestAFileSystemThatRefusesWritesWithoutTheFlag(t *testing.T) {
	dir := t.TempDir()
	if RefusesWrites(dir) {
		t.Error("it takes writes")
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("nothing is left behind: %v %v", left, err)
	}
	if RefusesWrites(filepath.Join(dir, "none")) {
		t.Error("a folder that is not there says nothing about its filesystem")
	}
	was := makeFile
	defer func() { makeFile = was }()
	for errno, want := range map[syscall.Errno]bool{syscall.EROFS: true, syscall.EIO: true, syscall.ENOSPC: false, syscall.EACCES: false} {
		makeFile = func(string) error { return &os.PathError{Op: "open", Path: dir, Err: errno} }
		if got := RefusesWrites(dir); got != want {
			t.Errorf("%v: %v, want %v", errno, got, want)
		}
	}
}
