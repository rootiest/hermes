// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNotOursFindsAFileOfAnotherUser(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, "a"), 0o755)
	os.WriteFile(filepath.Join(d, "a", "f"), nil, 0o644)
	if found, err := notOurs(d); found || err != nil {
		t.Errorf("all ours: %v %v", found, err)
	}
	defer func(u func() int) { currentUID = u }(currentUID)
	currentUID = func() int { return os.Getuid() + 1 }
	if found, err := notOurs(d); !found || err != nil {
		t.Errorf("another user's: %v %v", found, err)
	}
}
