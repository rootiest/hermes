// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"html"
	"regexp"
	"strings"
)

// rowLabel is the "label: " a list line starts with: a host in the digest's sections, a name in its summary.
var rowLabel = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9 _.-]{0,23}): (.+)$`)

// rowMarks are the words a line starts with that say how bad it is, with the colour they are shown in.
var rowMarks = []struct{ word, class string }{
	{"critical", "bad"}, {"ROLLED BACK", "bad"}, {"FAILED", "bad"}, {"warn", "warn"},
	{"[Broken]", "bad"}, {"[Fixed]", "good"}, {"[Ignored]", "mute"},
}

// emailStyle is inlined on each element (many mail clients drop a style sheet); the sheet in the head only adds the dark colours.
var emailStyle = map[string]string{
	"page":  "margin:0;padding:16px;background:#f3f4f6;color:#1f2937;font:15px/1.5 system-ui,-apple-system,'Segoe UI',Roboto,sans-serif",
	"card":  "max-width:680px;margin:0 auto;background:#ffffff;border-radius:6px;padding:20px 24px;border-top:4px solid ",
	"h1":    "margin:0 0 12px;font-size:19px;line-height:1.35",
	"date":  "padding:0 0 0 12px;text-align:right;vertical-align:baseline;white-space:nowrap;font-size:13px;color:#6b7280",
	"sub":   "margin:2px 0 14px;color:#4b5563",
	"h2":    "margin:22px 0 6px;font-size:15px",
	"p":     "margin:8px 0",
	"table": "width:100%;border-collapse:collapse",
	"th":    "width:96px;text-align:left;vertical-align:top;font-weight:600;padding:5px 14px 5px 0;white-space:nowrap;border-top:1px solid #e5e7eb",
	"td":    "vertical-align:top;padding:5px 0;border-top:1px solid #e5e7eb;overflow-wrap:anywhere",
	"bad":   "color:#b91c1c;font-weight:600",
	"warn":  "color:#b45309;font-weight:600",
	"good":  "color:#15803d;font-weight:600",
	"mute":  "color:#6b7280;font-weight:600",
	"foot":  "margin:22px 0 0;font-size:13px;color:#6b7280",
	"btn":   "display:inline-block;margin:6px 10px 0 0;padding:8px 16px;border-radius:5px;background:#1d4ed8;color:#ffffff;text-decoration:none",
}

const emailDark = `@media (prefers-color-scheme:dark){.page{background:#111827!important;color:#e5e7eb!important}.card{background:#1f2937!important}` +
	`.th,.td{border-color:#374151!important}.bad{color:#fca5a5!important}.warn{color:#fcd34d!important}.good{color:#86efac!important}.mute,.foot,.date,.sub{color:#9ca3af!important}}`

func tag(name, class, extra string) string {
	return "<" + name + ` class="` + class + `" style="` + emailStyle[class] + extra + `">`
}

// emailHTML is the HTML part of an email: the same text as the plain part, where a "**heading**" line is a heading and "- " lines are the rows of a
// table (the label before the first colon in its own column, said once for a run of rows). Everything from the message is escaped.
func emailHTML(m Message, title string) string {
	var b strings.Builder
	color := mattermostColors[m.Severity]
	if color == "" {
		color = "#9ca3af"
	}
	b.WriteString(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="color-scheme" content="light dark"><title>` +
		html.EscapeString(title) + "</title><style>" + emailDark + "</style></head>\n")
	b.WriteString(tag("body", "page", "") + tag("div", "card", color) + "\n")
	if head := m.Data["heading"]; head != "" { // a message that says its header in fields: the name with the date beside it, and the summary below
		b.WriteString(`<table role="presentation" style="width:100%;border-collapse:collapse"><tr><td style="padding:0">` + tag("h1", "h1", ";margin:0") + html.EscapeString(head) + "</h1></td>" +
			tag("td", "date", "") + html.EscapeString(m.Data["date"]) + "</td></tr></table>\n" + tag("p", "sub", "") + html.EscapeString(m.Data["summary"]) + "</p>\n")
	} else {
		b.WriteString(tag("h1", "h1", "") + html.EscapeString(title) + "</h1>\n")
	}
	inTable, last := false, ""
	end := func() {
		if inTable {
			b.WriteString("</table>\n")
			inTable, last = false, ""
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(bodyWithoutLink(m), "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		switch {
		case t == "":
			end()
		case len(t) > 4 && strings.HasPrefix(t, "**") && strings.HasSuffix(t, "**"):
			end()
			b.WriteString(tag("h2", "h2", "") + html.EscapeString(t[2:len(t)-2]) + "</h2>\n")
		case strings.HasPrefix(t, "- "):
			if !inTable {
				b.WriteString(tag("table", "table", "") + "\n")
				inTable = true
			}
			row := rowLabel.FindStringSubmatch(t[2:])
			if row == nil {
				b.WriteString("<tr>" + strings.Replace(tag("td", "td", ""), "<td", `<td colspan="2"`, 1) + marked(t[2:]) + "</td></tr>\n")
				last = ""
				continue
			}
			label := row[1]
			if label == last {
				label = ""
			}
			last = row[1]
			b.WriteString("<tr>" + tag("th", "th", "") + html.EscapeString(label) + "</th>" + tag("td", "td", "") + marked(row[2]) + "</td></tr>\n")
		default:
			end()
			b.WriteString(tag("p", "p", "") + html.EscapeString(t) + "</p>\n")
		}
	}
	end()
	button := func(link, label string) {
		if strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "http://") {
			b.WriteString(strings.Replace(tag("a", "btn", ""), "<a", `<a href="`+html.EscapeString(link)+`"`, 1) + html.EscapeString(label) + "</a>\n")
		}
	}
	button(m.Link, linkLabel(m))
	for _, r := range m.Rendered {
		button(r.Confirm, oneLine(r.Label))
	}
	b.WriteString(tag("p", "foot", "") + html.EscapeString(footer(m)) + "</p>\n</div></body></html>\n")
	return b.String()
}

// marked escapes a row's text and colours the word it starts with when that says how bad it is, and the one after a "[tag]".
func marked(s string) string {
	for _, m := range rowMarks {
		if rest, ok := strings.CutPrefix(s, m.word); ok && (strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, " ")) {
			out := tag("span", m.class, "") + m.word + "</span>"
			if m.word[0] == '[' {
				return out + " " + marked(strings.TrimPrefix(rest, " "))
			}
			return out + html.EscapeString(rest)
		}
	}
	return html.EscapeString(s)
}
