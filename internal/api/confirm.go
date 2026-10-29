// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"html"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

// pageStyle is the confirm and result pages' look: the Rootiest palette (Catppuccin Mocha with a green accent, Latte with
// flamingo when the system is light; rootiest-icons themes/palette.toml). Inline, so the page needs nothing else.
const pageStyle = "<style>:root{--bg:#1e1e2e;--card:#181825;--line:#313244;--text:#cdd6f4;--muted:#a6adc8;--accent:#a6e3a1;--on-accent:#11111b;color-scheme:dark}" +
	"@media (prefers-color-scheme:light){:root{--bg:#eff1f5;--card:#e6e9ef;--line:#ccd0da;--text:#4c4f69;--muted:#6c6f85;--accent:#dd7878;color-scheme:light}}" +
	"body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--text);font:16px/1.5 system-ui,sans-serif}" +
	"body>*{max-width:32rem}h2{margin:0 0 .5rem}p{color:var(--muted)}code{color:var(--text);background:var(--card);border:1px solid var(--line);border-radius:4px;padding:0 .3em}" +
	"button{font:inherit;font-weight:600;padding:.6rem 1.4rem;border:0;border-radius:8px;background:var(--accent);color:var(--on-accent);cursor:pointer}</style>"

// ConfirmPage is the page a signed link opens (GET /v1/act/confirm, which M4 serves): it names the operation and where it runs and has one button that POSTs the
// token to /v1/act. Opening the link does nothing by itself, because chat apps, mail scanners and browsers prefetch links.
func ConfirmPage(token string, t notify.ActionToken) string {
	return "<!doctype html><html><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>Confirm</title>" + pageStyle + "</head><body><div>" +
		"<h2>Confirm: " + html.EscapeString(t.Op) + "</h2>" +
		"<p>on <code>" + html.EscapeString(t.Target) + "</code>, valid until " + html.EscapeString(time.Unix(t.Expires, 0).UTC().Format("2006-01-02 15:04 UTC")) + "</p>" +
		"<form method=\"post\" action=\"/v1/act\"><input type=\"hidden\" name=\"token\" value=\"" + html.EscapeString(token) + "\"><button type=\"submit\">Do it</button></form>" +
		"</div></body></html>"
}
