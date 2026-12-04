// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

func TestMattermostPostsAColouredAttachmentToTheWebhook(t *testing.T) {
	var path, ctype string
	var body mmPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ctype = r.URL.Path, r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		body = mmPayload{}
		json.Unmarshal(b, &body)
	}))
	defer srv.Close()
	a := &MattermostAdapter{}
	if err := a.Send(context.Background(), srv.URL+"/", "hookid1234567890", Message{Severity: "warn", Source: "heracles/failover", Title: "snapshot failed", Body: "snapshot-rev.sh failed at line 12"}); err != nil {
		t.Fatal(err)
	}
	if path != "/hooks/hookid1234567890" || ctype != "application/json" || len(body.Attachments) != 1 {
		t.Fatalf("%s %s %+v", path, ctype, body)
	}
	at := body.Attachments[0]
	if at.Color != "#f59e0b" || at.Title != "snapshot failed" || at.Text != "snapshot-rev.sh failed at line 12" || at.Footer != "heracles/failover · warn" ||
		at.Fallback != "snapshot failed: snapshot-rev.sh failed at line 12" {
		t.Errorf("%+v", at)
	}
	colors := map[string]bool{}
	for _, s := range manifest.Severities {
		c := mattermostColors[s.Name]
		if c == "" || colors[c] {
			t.Errorf("every step of the ladder has its own colour: %s -> %q", s.Name, c)
		}
		colors[c] = true
	}
	// a body with no title
	a.Send(context.Background(), srv.URL, "hookid1234567890", Message{Severity: "info", Body: "just text"})
	if at := body.Attachments[0]; at.Title != "" || at.Text != "just text" || at.Fallback != "just text" || at.Footer != "info" {
		t.Errorf("%+v", at)
	}
}

func TestMattermostErrorsAreErrorsAndNeverCarryTheWebhookId(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, "no hook "+r.URL.Path)
	}))
	defer srv.Close()
	db, _ := state.Open(t.TempDir() + "/s.db")
	defer db.Close()
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1"}},
		Notifiers: map[string]manifest.Notifier{"mm": {Kind: manifest.NotifierMattermost, Endpoints: []string{srv.URL}, Secret: "mm-hook"}}}
	e, _ := New(Config{Manifest: m, Self: "h1", Secrets: &Secrets{Notifiers: map[string]string{"mm-hook": "webhookid-abcdef"}}, Store: db})
	rc, _ := e.Send(context.Background(), Message{Body: "x"})
	if rc.Status != state.NotifyQueued || !strings.Contains(rc.Error, "404") || strings.Contains(rc.Error, "webhookid-abcdef") {
		t.Errorf("the status is reported and the id is redacted: %+v", rc)
	}
	// a transport error carries the URL, which holds the id: the engine redacts it
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	m.Notifiers["mm"] = manifest.Notifier{Kind: manifest.NotifierMattermost, Endpoints: []string{url}, Secret: "mm-hook"}
	e, _ = New(Config{Manifest: m, Self: "h1", Secrets: &Secrets{Notifiers: map[string]string{"mm-hook": "webhookid-abcdef"}}, Store: db})
	rc, _ = e.Send(context.Background(), Message{Body: "x"})
	if rc.Status != state.NotifyQueued || strings.Contains(rc.Error, "webhookid-abcdef") || !strings.Contains(rc.Error, "[redacted]") {
		t.Errorf("a transport error: %+v", rc)
	}
	if err := (&MattermostAdapter{}).Send(context.Background(), url, "", Message{Body: "x"}); err == nil {
		t.Error("no webhook id")
	}
	if err := (&MattermostAdapter{}).Send(context.Background(), "", "id", Message{Body: "x"}); err == nil {
		t.Error("no endpoint")
	}
}

func TestOneRouteCanCarryAllThreeKinds(t *testing.T) {
	broker := newBroker(t)
	var ntfyHit, mmHit bool
	n := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ntfyHit = true }))
	defer n.Close()
	mm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { mmHit = true }))
	defer mm.Close()
	db, _ := state.Open(t.TempDir() + "/s.db")
	defer db.Close()
	m := &manifest.Manifest{Hosts: map[string]manifest.Host{"h1": {Tailnet: "100.64.0.1"}},
		Notifiers: map[string]manifest.Notifier{
			"ntfy": {Kind: manifest.NotifierNtfy, Topic: "t", Endpoints: []string{n.URL}},
			"mqtt": {Kind: manifest.NotifierMQTT, Topic: "t", Endpoints: []string{broker.endpoint()}},
			"mm":   {Kind: manifest.NotifierMattermost, Endpoints: []string{mm.URL}, Secret: "mm-hook"},
		},
		Notifications: &manifest.Notifications{Routes: map[string]manifest.NotifyRoute{"critical": {Notifiers: manifest.Steps("ntfy", "mqtt", "mm")}}}}
	e, _ := New(Config{Manifest: m, Self: "h1", Secrets: &Secrets{Notifiers: map[string]string{"mm-hook": "webhookid-abcdef"}}, Store: db})
	rc, err := e.Send(context.Background(), Message{Severity: "critical", Title: "down", Body: "x"})
	if err != nil || rc.Status != state.NotifyDelivered || !ntfyHit || !mmHit || len(broker.pubs) != 1 || len(rc.Attempts) != 3 {
		t.Errorf("critical is delivered through every notifier of its route: %+v %v ntfy=%v mm=%v mqtt=%d", rc, err, ntfyHit, mmHit, len(broker.pubs))
	}
	// the old notices used a different route: with deliver "first" and the ntfy down, the next notifier takes over
	n.Close()
	m.Notifications.Routes["critical"] = manifest.NotifyRoute{Notifiers: manifest.Steps("ntfy", "mqtt", "mm"), Deliver: "first"}
	e, _ = New(Config{Manifest: m, Self: "h1", Secrets: &Secrets{Notifiers: map[string]string{"mm-hook": "webhookid-abcdef"}}, Store: db})
	broker.pubs = nil
	rc, _ = e.Send(context.Background(), Message{Severity: "critical", Title: "down 2", Body: "x", NoDedupe: true})
	if rc.Status != state.NotifyDelivered || len(broker.pubs) != 1 || len(rc.Attempts) != 2 {
		t.Errorf("channel fallback from ntfy to mqtt: %+v", rc)
	}
}

func TestMattermostShowsButtonsOrLinksToTheConfirmationPage(t *testing.T) {
	var body mmPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = mmPayload{}
		json.Unmarshal(b, &body)
	}))
	defer srv.Close()
	m := Message{Severity: "critical", Source: "heracles/failover", Title: "Atlas down", Body: "allow?", Rendered: []RenderedAction{
		{Label: "Allow", BaseURL: "http://100.64.0.2:8421/", Token: "T1", Confirm: "http://100.64.0.2:8421/v1/act/confirm?token=T1"},
		{Label: "Reject", BaseURL: "http://100.64.0.2:8421", Token: "T2", Confirm: "http://100.64.0.2:8421/v1/act/confirm?token=T2"},
	}}
	if err := (&MattermostAdapter{Buttons: true}).Send(context.Background(), srv.URL, "hookid", m); err != nil {
		t.Fatal(err)
	}
	at := body.Attachments[0]
	if len(at.Actions) != 2 || at.Text != "allow?" {
		t.Fatalf("%+v", at)
	}
	for i, tok := range []string{"T1", "T2"} {
		a := at.Actions[i]
		c := a.Integration.Context
		if a.Name != m.Rendered[i].Label || a.Integration.URL != "http://100.64.0.2:8421/v1/act/mattermost" || c["token"] != tok ||
			c["title"] != "Atlas down" || c["text"] != "allow?" || c["color"] != "#dc2626" || c["footer"] != "heracles/failover · critical" {
			t.Errorf("button %d carries its token and the post, for the answer to replace it: %+v", i, a)
		}
	}
	if err := (&MattermostAdapter{}).Send(context.Background(), srv.URL, "hookid", m); err != nil {
		t.Fatal(err)
	}
	at = body.Attachments[0]
	want := "allow?\n\n[Allow](http://100.64.0.2:8421/v1/act/confirm?token=T1) · [Reject](http://100.64.0.2:8421/v1/act/confirm?token=T2)"
	if len(at.Actions) != 0 || at.Text != want {
		t.Errorf("without a server and users, links to the page that asks first: %q %+v", at.Text, at.Actions)
	}
}

func TestTheEngineGivesMattermostButtonsOnlyWhereTheNotifierAllowsThem(t *testing.T) {
	e := &Engine{}
	plain := manifest.Notifier{Kind: manifest.NotifierMattermost}
	full := manifest.Notifier{Kind: manifest.NotifierMattermost, Server: "b", Users: map[string]string{"abcdefghijklmnopqrstuvwxyz": "r"}}
	if a, ok := e.adapterFor("mm", plain).(*MattermostAdapter); !ok || a.Buttons {
		t.Errorf("no server and users, links: %+v", a)
	}
	if a, ok := e.adapterFor("mm", full).(*MattermostAdapter); !ok || !a.Buttons {
		t.Errorf("buttons: %+v", a)
	}
}

// With a channel the notifier posts as a bot through the REST API: the token is a bearer header (never in the URL) and the attachment travels in props.
func TestMattermostPostsAsABotToAChannel(t *testing.T) {
	const chID = "abcdefghijklmnopqrstuvwxyz"
	var lookups, posts int
	var auth string
	var post struct {
		ChannelID string `json:"channel_id"`
		Props     struct {
			Attachments []mmAttachment `json:"attachments"`
		} `json:"props"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/teams/name/rootiest/channels/name/service-alerts":
			lookups++
			io.WriteString(w, `{"id":"`+chID+`","name":"service-alerts"}`)
		case r.Method == http.MethodGet:
			w.WriteHeader(404)
			io.WriteString(w, `{"message":"Unable to find the existing channel."}`)
		case r.URL.Path == "/api/v4/posts":
			posts++
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &post)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"p1"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	a := &MattermostAdapter{Channel: "rootiest/service-alerts"}
	m := Message{Severity: "warn", Source: "atlas", Title: "update rolled back", Body: "gitea 1.25 -> 1.26: health check failed"}
	for i := 0; i < 2; i++ {
		if err := a.Send(context.Background(), srv.URL, "bot-token-123456", m); err != nil {
			t.Fatal(err)
		}
	}
	if lookups != 1 || posts != 2 {
		t.Errorf("the channel is looked up once and posted to twice: %d lookups, %d posts", lookups, posts)
	}
	if auth != "Bearer bot-token-123456" || post.ChannelID != chID || len(post.Props.Attachments) != 1 {
		t.Fatalf("auth %q, post %+v", auth, post)
	}
	if at := post.Props.Attachments[0]; at.Title != "update rolled back" || at.Color != "#f59e0b" || at.Footer != "atlas · warn" {
		t.Errorf("%+v", at)
	}
	// a channel id needs no lookup
	lookups, posts = 0, 0
	a = &MattermostAdapter{Channel: chID}
	if err := a.Send(context.Background(), srv.URL, "bot-token-123456", m); err != nil || lookups != 0 || posts != 1 {
		t.Errorf("by id: %v, %d lookups, %d posts", err, lookups, posts)
	}
	// a channel the bot cannot see says so
	a = &MattermostAdapter{Channel: "rootiest/hermes-digest"}
	err := a.Send(context.Background(), srv.URL, "bot-token-123456", m)
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "is the bot a member of rootiest/hermes-digest") {
		t.Errorf("unknown channel: %v", err)
	}
	// buttons ride in the same attachment
	a = &MattermostAdapter{Channel: chID, Buttons: true}
	m.Rendered = []RenderedAction{{Label: "Allow", BaseURL: "http://100.64.0.2:8421", Token: "tok.sig"}}
	if err := a.Send(context.Background(), srv.URL, "bot-token-123456", m); err != nil {
		t.Fatal(err)
	}
	if acts := post.Props.Attachments[0].Actions; len(acts) != 1 || acts[0].Integration.URL != "http://100.64.0.2:8421/v1/act/mattermost" || acts[0].Integration.Context["token"] != "tok.sig" {
		t.Errorf("buttons: %+v", acts)
	}
	if err := (&MattermostAdapter{Channel: chID}).Send(context.Background(), srv.URL, "", m); err == nil || !strings.Contains(err.Error(), "no bot token") {
		t.Errorf("no token: %v", err)
	}
}
