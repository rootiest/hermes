// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notices

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const good = "mx.example; dkim=pass header.d=racknerd.com header.s=k1 header.b=abc; dkim=pass header.d=mailer.example header.s=k2 header.b=def;\r\n\tspf=pass smtp.mailfrom=x@mailer.example; dmarc=pass header.from=racknerd.com"

func headers(auth string, extra ...Header) []Header {
	return append([]Header{{"Delivered-To", "notices@example"}, {"X-Spam-Status", "No"}, {"Received", "from x by mx.example"}, {"Authentication-Results", auth}, {"DKIM-Signature", "v=1"}}, extra...)
}

func TestSender(t *testing.T) {
	from := []string{"support@racknerd.com"}
	for name, c := range map[string]struct {
		from    []string
		headers []Header
		want    string
	}{
		"signed":              {from, headers(good), "racknerd.com"},
		"another's":           {[]string{"a@contabo.com"}, headers(good), ""},
		"two senders":         {[]string{"support@racknerd.com", "a@b.example"}, headers(good), ""},
		"no sender":           {nil, headers(good), ""},
		"unsigned":            {from, headers("mx.example; dkim=none; spf=pass smtp.mailfrom=racknerd.com"), ""},
		"broken":              {from, headers("mx.example; dkim=fail header.d=racknerd.com header.b=abc"), ""},
		"another server's":    {from, headers(strings.Replace(good, "mx.example", "mx.evil", 1)), ""},
		"similar domain":      {from, headers("mx.example; dkim=pass header.d=racknerd.com.evil header.b=abc"), ""},
		"named in the spf":    {from, headers(`mx.example; dkim=none; spf=pass smtp.mailfrom="x; dkim=pass header.d=racknerd.com"`), ""},
		"forged further down": {from, headers("mx.example; dkim=none", Header{"Authentication-Results", good}), ""},
		// sent by an account of the same server, which puts no result on it
		"forged from inside":  {from, []Header{{"Return-Path", "<x>"}, {"Delivered-To", "y"}, {"X-Spam-Status", "No"}, {"DKIM-Signature", "v=1"}, {"Received", "by mx.example"}, {"Authentication-Results", good}}, ""},
		"forged, no Received": {from, []Header{{"Delivered-To", "y"}, {"Authentication-Results", good}}, ""},
		"none":                {from, nil, ""},
	} {
		if got := (Mail{From: c.from, Headers: c.headers}).Sender("mx.example"); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestFromMail(t *testing.T) {
	ms := []Mail{
		{MessageID: "1", From: []string{"Support@RackNerd.com"}, Headers: headers(good), Subject: "Maintenance"},
		{MessageID: "2", From: []string{"support@racknerd.com"}, Headers: headers("mx.example; dkim=none")},
		{From: []string{"support@racknerd.com"}, Headers: headers(good)},
		{MessageID: "4", From: []string{"a@else.example"}, Headers: headers(good)},
	}
	by, doubtful := FromMail(ms, "mx.example", map[string][]string{"racknerd": {"racknerd.com"}, "contabo": {"contabo.com"}})
	if len(by) != 1 || len(by["racknerd"]) != 1 || by["racknerd"][0].ID != "mail:1" || doubtful != 2 {
		t.Errorf("%v, %d doubtful", by, doubtful)
	}
}

func TestJudgeMail(t *testing.T) {
	hosts := map[string][]Host{"racknerd": {{Name: "atlas", Location: "ashburn"}, {Name: "heracles", Location: "new-york"}}, "contabo": {{Name: "daedalus", Location: "us-east"}}}
	const offers = "<p>We can move your VPS to another location, such as New York, Chicago or Los Angeles. None of our other locations are affected.</p>"
	for name, c := range map[string]struct {
		p                                Provider
		title, body, received, start, on string
		day, urgent, finished            bool
	}{
		"tomorrow": {p: racknerd, title: "Ashburn Update: October 9 Maintenance", received: "2026-10-09T00:44:00Z", start: "2026-10-09T11:00:00Z", on: "atlas",
			body: "<style>p{}</style><p>Hello Jo,</p><p>All nodes are now back online and stay so until approximately 7:00 AM ET tomorrow, Friday, October 9.</p>" + offers},
		"the nearest date": {p: racknerd, title: "Re: Important: Ashburn Service Update &amp; Upcoming Maintenance", received: "2026-10-07T20:07:00Z", start: "2026-10-08T11:00:00Z", on: "atlas",
			body: "<p>A follow-up to the email of October 6.</p><p>Work resumes on Thursday, October 8, at 7:00 AM ET.</p>" + offers},
		"a day alone": {p: racknerd, title: "Scheduled Ashburn Maintenance (October 26)", received: "2026-10-22T10:00:00Z", start: "2026-10-26T12:00:00Z", day: true, on: "atlas", body: offers},
		"no minutes, no place": {p: contabo, title: "Urgent maintenance today: automatic restart of your VPS", received: "2026-12-29T16:58:00Z", start: "2026-12-29T17:00:00Z", on: "daedalus", urgent: true,
			body: "<p>The restart will be triggered beginning 6PM CET.</p>"},
		"over":           {p: racknerd, title: "Ashburn Maintenance Completed", received: "2026-10-10T20:00:00Z", on: "atlas", body: "<p>Thank you.</p>", finished: true},
		"not a server's": {p: racknerd, title: "Client Area Maintenance", received: "2026-09-16T22:36:00Z", body: "<p>9:00 AM Pacific Time</p>"},
	} {
		at, _ := time.Parse(time.RFC3339, c.received)
		got := Judge(c.p, hosts[c.p.ID], []Entry{Mail{MessageID: "x", Subject: c.title, Received: at, Body: c.body}.Entry()})
		if c.on == "" {
			if len(got) != 0 {
				t.Errorf("%s: %+v", name, got)
			}
			continue
		}
		if len(got) != 1 {
			t.Errorf("%s: %d notices", name, len(got))
			continue
		}
		n, start := got[0], ""
		when := n.Start
		if c.day {
			when = n.Day
		}
		if !when.IsZero() {
			start = when.UTC().Format(time.RFC3339)
		}
		if strings.Join(n.Hosts, " ") != c.on || start != c.start || n.Finished != c.finished || n.Urgent(at) != c.urgent {
			t.Errorf("%s: hosts %v, start %s, finished %v, urgent %v", name, n.Hosts, start, n.Finished, n.Urgent(at))
		}
		if strings.Contains(n.Text, "Jo") || strings.Contains(n.Text, "{}") {
			t.Errorf("%s: the text has what it should not: %q", name, n.Text)
		}
	}
}

func TestMailbox(t *testing.T) {
	apiURL, answer, status := "/jmap/", "", http.StatusOK
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "hermes" || p != "pass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
		if r.URL.Path == "/jmap/session" {
			_ = json.NewEncoder(w).Encode(map[string]any{"apiUrl": apiURL, "primaryAccounts": map[string]string{mailCap: "a1"}})
			return
		}
		var req struct{ MethodCalls [][]json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		asked = string(req.MethodCalls[0][1])
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	box := Mailbox{URL: srv.URL, User: "hermes", Password: "pass", Client: srv.Client()}
	read := func() ([]Mail, error) {
		return box.Read(context.Background(), []string{"acme.example"}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	}

	answer = `{"methodResponses":[["Email/query",{"ids":["1"]},"q"],["Email/get",{"list":[{"messageId":["m@acme"],"from":[{"name":"Acme","email":"a@acme.example"}],"subject":"Maintenance",
		"receivedAt":"2026-12-30T10:00:00Z","headers":[{"name":"Delivered-To","value":" x"}],"htmlBody":[{"partId":"2"}],"bodyValues":{"2":{"value":"<p>Soon</p>"}}}]},"g"]]}`
	ms, err := read()
	if err != nil || len(ms) != 1 {
		t.Fatalf("%v %v", ms, err)
	}
	if m := ms[0]; m.MessageID != "m@acme" || !slices.Equal(m.From, []string{"a@acme.example"}) || m.Body != "<p>Soon</p>" || len(m.Headers) != 1 || m.Received.Hour() != 10 {
		t.Errorf("%+v", m)
	}
	if !strings.Contains(asked, `"2026-12-01T00:00:00Z"`) || !strings.Contains(asked, `"from":"acme.example"`) {
		t.Errorf("asked %s", asked)
	}

	for name, a := range map[string]string{"refused": `{"methodResponses":[["error",{"type":"forbidden"},"q"]]}`, "nothing": `{"methodResponses":[]}`, "no list": `{"methodResponses":[["Email/get",{},"g"]]}`, "no JSON": `<html>`} {
		answer = a
		if _, err := read(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	answer = `{"methodResponses":[["Email/get",{"list":[]},"g"]]}`
	if ms, err := read(); err != nil || len(ms) != 0 {
		t.Errorf("an empty mailbox: %v %v", ms, err)
	}
	apiURL = "https://elsewhere.example/jmap/"
	if _, err := read(); err == nil {
		t.Error("the password went to another address")
	}
	apiURL, box.Password = "/jmap/", "wrong"
	if _, err := read(); err == nil || strings.Contains(err.Error(), "wrong") {
		t.Errorf("a wrong password: %v", err)
	}
}
