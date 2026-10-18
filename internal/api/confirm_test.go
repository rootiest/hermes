// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

func TestTheConfirmPageAsksAndDoesNotAct(t *testing.T) {
	page := ConfirmPage(`tok"><script>x</script>`, notify.ActionToken{Op: "failover.<b>", Target: `ata"las`, Expires: 1_700_000_000})
	for _, want := range []string{"Confirm: failover.&lt;b&gt;", "<code>ata&#34;las</code>", "2023-11-14 22:13 UTC", `<form method="post" action="/v1/act">`, `name="token" value="tok&#34;&gt;&lt;script&gt;x&lt;/script&gt;"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "<script>") || strings.Contains(page, "href=") || strings.Contains(strings.ToLower(page), "onload") {
		t.Errorf("nothing in the page runs or navigates by itself:\n%s", page)
	}
}
