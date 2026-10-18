// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"html"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

// ConfirmPage is the page a signed link opens (GET /v1/act/confirm, which M4 serves): it names the operation and where it runs and has one button that POSTs the
// token to /v1/act. Opening the link does nothing by itself, because chat apps, mail scanners and browsers prefetch links.
func ConfirmPage(token string, t notify.ActionToken) string {
	return "<!doctype html><html><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>Confirm</title></head><body>" +
		"<h2>Confirm: " + html.EscapeString(t.Op) + "</h2>" +
		"<p>on <code>" + html.EscapeString(t.Target) + "</code>, valid until " + html.EscapeString(time.Unix(t.Expires, 0).UTC().Format("2006-01-02 15:04 UTC")) + "</p>" +
		"<form method=\"post\" action=\"/v1/act\"><input type=\"hidden\" name=\"token\" value=\"" + html.EscapeString(token) + "\"><button type=\"submit\">Do it</button></form>" +
		"</body></html>"
}
