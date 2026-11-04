// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package manifest

import (
	"strings"
	"testing"
)

func TestValidateComposeExceptions(t *testing.T) {
	var got []string
	add := func(where, format string, a ...any) { got = append(got, where) }
	validateComposeExceptions("s", []ComposeException{{Rule: "S1", Reason: "built here"}}, add)
	if len(got) != 0 {
		t.Fatalf("a valid exception was rejected: %v", got)
	}
	validateComposeExceptions("s", []ComposeException{{Rule: "Z9", Reason: "x"}, {Rule: "S2"}}, add)
	if len(got) != 2 {
		t.Fatalf("got %d problems, want 2 (unknown rule, no reason)", len(got))
	}
	got = nil
	validateSupportDirs("h", []string{"restic", "ntfy.env", "a/b", ".retired", ""}, add)
	if len(got) != 3 {
		t.Fatalf("support_dirs: got %d problems, want 3: %s", len(got), strings.Join(got, ","))
	}
	if !Excuses([]ComposeException{{Rule: "S2", Service: "web"}}, "S2", "web") || Excuses([]ComposeException{{Rule: "S2", Service: "web"}}, "S2", "db") {
		t.Fatal("Excuses does not scope by service")
	}
}
