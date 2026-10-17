// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidRel(t *testing.T) {
	for _, ok := range []string{"a", "a/b", "a/b/c.txt", ".hidden", "a/.hidden/b", "with space/x", "dots..in..name", "a/..b", "ünï/cødé"} {
		if err := validRel(ok); err != nil {
			t.Errorf("%q should be valid: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", "../x", "a/../b", "a/..", "/etc/passwd", "a//b", "a/./b", "./a", "a/", "a\\b", "a\x00b", "../../x", "a/b/../../../c"} {
		if err := validRel(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestSafeJoinNeverWritesThroughALink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(root, "real/sub"), 0o755)
	os.Symlink(outside, filepath.Join(root, "link"))
	os.Symlink("real", filepath.Join(root, "rel-link"))
	os.WriteFile(filepath.Join(root, "afile"), []byte("x"), 0o644)
	for _, ok := range []string{"real", "real/sub", "real/sub/new.txt", "real/not-yet/new.txt", "new", "new/deeper/still", "link", "afile"} {
		// the last component is the caller's to create or replace: a link or a file there is fine
		if _, err := safeJoin(root, ok); err != nil {
			t.Errorf("%q should be allowed: %v", ok, err)
		}
	}
	for _, bad := range []string{"link/passwd", "link/sub/x", "rel-link/sub/x", "afile/child", "../x", "/abs", "real/../link/x"} {
		if p, err := safeJoin(root, bad); err == nil {
			t.Errorf("%q must be refused (got %s)", bad, p)
		}
	}
	got, err := safeJoin(root, "real/sub/new.txt")
	if err != nil || got != filepath.Join(root, "real/sub/new.txt") {
		t.Errorf("%s %v", got, err)
	}
}
