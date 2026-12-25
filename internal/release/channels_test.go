// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// pageHost is one host that serves the page, and what went out from it.
type pageHost struct {
	Target
	page *Page

	mu     sync.Mutex
	notes  []Note
	gone   []string         // the ids taken back
	fails  map[string]error // by route
	bodies []string         // what the workstation sent it
	asked  chan string      // the page's name, once a request is up
}

func (h *pageHost) sent() []Note { h.mu.Lock(); defer h.mu.Unlock(); return slices.Clone(h.notes) }

// routes lists what went out as "ask by <route>" and "end by <route>", in name order: the channels are sent at once.
func (h *pageHost) routes() []string {
	var out []string
	for _, n := range h.sent() {
		kind := "end"
		if n.Link != "" {
			kind = "ask"
		}
		out = append(out, kind+" by "+n.Route)
	}
	slices.Sort(out)
	return out
}

func (h *pageHost) takenBack() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Sorted(slices.Values(h.gone))
}

func (h *pageHost) waiting(page string) bool {
	st, err := h.page.Status(page)
	return err == nil && st.State == RequestWaiting
}

var threeChannels = map[string]string{"email": "deploy-email", "app": "deploy-app", "ntfy": "deploy-ntfy"}

// pageOn starts a page host with channels, email and app its usual ones. An old one is a Hermes from before channels.
func (f *fleet) pageOn(name string, old bool) *pageHost {
	f.t.Helper()
	h := &pageHost{fails: map[string]error{}, asked: make(chan string, 4)}
	h.page = &Page{Site: site, KeysPath: f.hosts[0].host.KeysPath, Now: f.clock.now, Channels: threeChannels, Usual: []string{"email", "app"},
		Notify: func(_ context.Context, n Note) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			if err := h.fails[n.Route]; err != nil {
				return err
			}
			h.notes = append(h.notes, n)
			return nil
		},
		Withdraw: func(_ context.Context, route, id string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.gone = append(h.gone, route+" "+id)
			return nil
		}}
	if old {
		h.page.Channels, h.page.Usual = nil, nil
	}
	mux := http.NewServeMux()
	h.page.Routes(mux, func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			h.mu.Lock()
			h.bodies = append(h.bodies, r.Method+" "+r.URL.Path+" "+string(b))
			h.mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(b))
			if old && bytes.Contains(b, []byte(`"via":`)) { // as decode refuses a field it does not know
				answer(w, nil, refuse(http.StatusBadRequest, "not a request: json: unknown field \"via\""))
				return
			}
			rec := httptest.NewRecorder()
			next(rec, r)
			body := rec.Body.Bytes()
			if old && r.Method == http.MethodPost && rec.Code == http.StatusOK {
				var v map[string]any
				json.Unmarshal(body, &v)
				delete(v, "via")
				delete(v, "missed")
				body, _ = json.Marshal(v)
			}
			w.WriteHeader(rec.Code)
			w.Write(body)
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/request") && rec.Code == http.StatusOK {
				var req Request
				json.Unmarshal(b, &req)
				h.asked <- req.Page
			}
		}
	})
	srv := httptest.NewServer(mux)
	f.t.Cleanup(srv.Close)
	h.Target = Target{name, srv.URL}
	return h
}

// askOn puts a release up on pages and approves it on the last of them once each has it. It returns the deploy, ready to tell how it ended, and what it said.
func (f *fleet) askOn(notify []string, pages ...*pageHost) (*Deploy, *bytes.Buffer) {
	f.t.Helper()
	var out bytes.Buffer
	d := f.deploy(&out)
	d.Notify, d.Pages = notify, nil
	for _, p := range pages {
		d.Pages = append(d.Pages, p.Target)
	}
	if err := d.sign(d.Targets); err != nil {
		f.t.Fatal(err)
	}
	stmt := d.stmt
	go func() {
		var page string
		for _, p := range pages {
			select {
			case page = <-p.asked:
			case <-time.After(20 * time.Second):
				f.t.Errorf("the request was not put on %s", p.Name)
				return
			}
			if !p.waiting(page) {
				f.t.Errorf("the request does not wait on %s", p.Name)
			}
		}
		a := f.pass.Approve(trust.Challenge(stmt))
		if err := pages[len(pages)-1].page.decide(page, &a); err != nil {
			f.t.Error(err)
		}
	}()
	if _, err := d.ask(f.t.Context(), d.Targets, map[string]StageReply{}, nil); err != nil {
		f.t.Fatalf("%v\n%s", err, out.String())
	}
	d.tidying.Wait()
	return d, &out
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func says(t *testing.T, out *bytes.Buffer, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out.String(), "deploy: "+w+"\n") {
			t.Errorf("does not say %q:\n%s", w, out.String())
		}
	}
}

// eventually waits for what is done in the background.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 400 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("never: %s", what)
}

func (f *fleet) request(o offer, via ...string) Request {
	return Request{Page: strings.Repeat("ab", 16), Statement: o.stmt, ReleaseSig: o.sig, Notify: true, Via: via}
}

func TestThePageSendsEachChannelAtOnce(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	h := f.pageOn("a", false)
	h.fails["deploy-app"] = errors.New("the status page answers 503")
	var both sync.WaitGroup
	both.Add(2)
	started := make(chan struct{}) // closed once both are being sent
	go func() { both.Wait(); close(started) }()
	send := h.page.Notify
	h.page.Notify = func(ctx context.Context, n Note) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("a notification without a time limit")
		}
		both.Done()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Error("the channels are sent one after another")
		}
		return send(ctx, n)
	}
	o := f.offer(f.clock.now())
	req := f.request(o)
	st, err := h.page.Ask(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Notified || !slices.Equal(st.Via, []string{"email"}) || !reflect.DeepEqual(st.Missed, map[string]string{"app": "the status page answers 503"}) {
		t.Errorf("%+v", st)
	}
	link := "https://" + site + "/r/" + req.Page
	n := h.sent()[0]
	if n.ID != "deploy-ask-"+o.rel.ID+"-email" || n.Route != "deploy-email" || n.Link != link || !n.Until.Equal(o.rel.Expires) ||
		n.Title != "Approve deploy new2?" || !strings.HasSuffix(n.Body, "\n"+link) || !strings.Contains(n.Body, trust.ShortDigest(o.stmt)) {
		t.Errorf("%+v", n)
	}
	if st, _ := h.page.Status(req.Page); st.State != RequestWaiting || st.Via != nil {
		t.Errorf("%+v", st)
	}
	h.page.Notify = nil // a host without notifiers says so, and the other page host is asked
	if st, err := h.page.Ask(t.Context(), f.request(f.offer(f.clock.now()))); err != nil || st.Notified || len(st.Missed) != 2 || st.Missed["app"] != "this host sends no notifications" {
		t.Errorf("%+v %v", st, err)
	}
}

func TestARequestForAChannelThePageDoesNotHave(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	h := f.pageOn("a", false)
	req := f.request(f.offer(f.clock.now()), "email", "pigeon")
	_, err := h.page.Ask(t.Context(), req)
	refused(t, "a channel there is not", err, "no channel pigeon there; it has: app, email, ntfy")
	if len(h.sent()) > 0 || h.waiting(req.Page) {
		t.Errorf("sent %v, or put up all the same", h.sent())
	}
	h.page.Channels, h.page.Usual = nil, nil
	_, err = h.page.Ask(t.Context(), req)
	refused(t, "a page without channels", err, "its manifest names no channels")
	// each once, whatever it is asked
	h = f.pageOn("a", false)
	if st, err := h.page.Ask(t.Context(), f.request(f.offer(f.clock.now()), "ntfy", "ntfy")); err != nil || !slices.Equal(st.Via, []string{"ntfy"}) || len(h.sent()) != 1 {
		t.Errorf("%+v %v, sent %v", st, err, h.sent())
	}
}

// Without channels in the manifest a page sends one message, by severity, as it did before there were any.
func TestAPageWithoutChannels(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	h := f.pageOn("a", false)
	h.page.Channels, h.page.Usual = nil, nil
	d, out := f.askOn(nil, h)
	d.tell(true, "Installed on a.")
	same(t, "sent", h.routes(), []string{"ask by ", "end by "})
	for _, n := range h.sent() {
		if n.ID != "" {
			t.Errorf("%+v", n)
		}
	}
	if len(h.takenBack()) > 0 || strings.Contains(out.String(), " by") || strings.Contains(out.String(), "could not be sent") {
		t.Errorf("took back %v\n%s", h.takenBack(), out.String())
	}
	h.fails[""] = errors.New("no notifier")
	d.tell(true, "Installed on a.")
	says(t, out, "the result could not be sent as a notification")
}

func TestADeployThatNamesNoChannels(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	a, b := f.pageOn("a", false), f.pageOn("b", false)
	d, out := f.askOn(nil, a, b)
	d.tell(true, "Installed on a.")
	same(t, "a sent", a.routes(), []string{"ask by deploy-app", "ask by deploy-email", "end by deploy-app", "end by deploy-email"})
	same(t, "b sent", b.routes(), nil)
	says(t, out, "asked by: email, app", "told by: email, app")
	// a request names them only when the deploy does, so that a page host that knows no channels takes it
	for _, h := range []*pageHost{a, b} {
		if body := h.bodies[0]; !strings.HasPrefix(body, "POST /v1/release/request ") || strings.Contains(body, `"via"`) {
			t.Errorf("%.300s", body)
		}
	}
}

func TestTheSecondPageSendsOnlyWhatIsMissing(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	a, b := f.pageOn("a", false), f.pageOn("b", false)
	a.fails["deploy-app"] = errors.New("dial tcp:\n timeout")
	d, out := f.askOn([]string{"ntfy", "app"}, a, b)
	same(t, "a sent", a.routes(), []string{"ask by deploy-ntfy"})
	same(t, "b sent", b.routes(), []string{"ask by deploy-app"})
	says(t, out, "asked by: ntfy, app")
	if strings.Contains(out.String(), "not by") {
		t.Errorf("%s", out.String())
	}

	// the result follows on both, wherever it is taken
	d.tell(false, "Installed on a. Not on c.")
	same(t, "a sent", a.routes(), []string{"ask by deploy-ntfy", "end by deploy-ntfy"})
	same(t, "b sent", b.routes(), []string{"ask by deploy-app", "end by deploy-app"})
	says(t, out, "told by: ntfy, app")
	n := b.sent()[1]
	if n.ID != "deploy-end-"+d.rel.ID+"-app" || !n.Until.IsZero() || n.Title != "Deploy new2 did not finish" || n.Body != "Installed on a. Not on c." {
		t.Errorf("%+v", n)
	}
}

func TestAChannelThatNoPageCanSend(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	a, b := f.pageOn("a", false), f.pageOn("b", false)
	a.fails["deploy-app"], b.fails["deploy-app"] = errors.New("503"), errors.New("no route\nto host")
	d, out := f.askOn(nil, a, b)
	says(t, out, "asked by: email", "not by app: a: 503; b: no route to host")
	d.tell(true, "Installed on a.")
	same(t, "a sent", a.routes(), []string{"ask by deploy-email", "end by deploy-email"}) // the result goes where the request went
	same(t, "b sent", b.routes(), nil)

	// none at all: the link is printed with the request to open it, and the result tries the usual ones
	a, b = f.pageOn("a", false), f.pageOn("b", false)
	for _, h := range []*pageHost{a, b} {
		h.fails["deploy-ntfy"] = errors.New("503")
	}
	d, out = f.askOn([]string{"ntfy"}, a, b)
	says(t, out, "not by ntfy: a: 503; b: 503", "the notification could not be sent: open the link yourself")
	d.tell(true, "Installed on a.")
	same(t, "a sent", a.routes(), []string{"end by deploy-app", "end by deploy-email"})

	// a result no page can send says why
	a.fails["deploy-email"], a.fails["deploy-app"] = errors.New("535"), errors.New("503")
	b.fails["deploy-email"], b.fails["deploy-app"] = errors.New("535"), errors.New("503")
	d.tell(true, "Installed on a.")
	says(t, out, "not by email: a: 535; b: 535", "not by app: a: 503; b: 503", "the result could not be sent as a notification")
}

func TestAPageHostWithAnOlderHermes(t *testing.T) {
	t.Parallel()
	const older = "old runs an older Hermes that cannot choose channels: it uses its own"
	f := newFleet(t)

	// it is asked again without the channels, and sends by its own ways: the other page is not asked to send it a second time
	old, b := f.pageOn("old", true), f.pageOn("b", false)
	d, out := f.askOn([]string{"ntfy"}, old, b)
	same(t, "old sent", old.routes(), []string{"ask by "})
	same(t, "b sent", b.routes(), nil)
	says(t, out, older)
	if strings.Contains(out.String(), "could not be sent") {
		t.Errorf("%s", out.String())
	}
	d.tell(true, "Installed on a.")
	same(t, "old sent", old.routes(), []string{"ask by ", "end by "})

	// after one that has a channel out it sends nothing, but has the request
	a, old := f.pageOn("a", false), f.pageOn("old", true)
	a.fails["deploy-app"] = errors.New("503")
	d, out = f.askOn(nil, a, old)
	same(t, "a sent", a.routes(), []string{"ask by deploy-email"})
	same(t, "old sent", old.routes(), nil)
	says(t, out, "asked by: email", "not by app: a: 503")

	// a result: refused with its channels, taken without
	d.Pages = []Target{old.Target}
	d.tell(true, "Installed on a.")
	same(t, "old sent", old.routes(), []string{"end by "})
	says(t, out, older)

	// it was told by ways of its own once no channel took it: that is enough, and no page after it is asked
	a, old, b = f.pageOn("a", false), f.pageOn("old", true), f.pageOn("b", false)
	a.fails["deploy-email"], a.fails["deploy-app"] = errors.New("535"), errors.New("503")
	_, out = f.askOn(nil, a, old, b)
	same(t, "old sent", old.routes(), []string{"ask by "})
	same(t, "b sent", b.routes(), nil)
	says(t, out, "not by app: a: 503", "not by email: a: 535")
}

// Whoever holds a page host may say anything, but not in the deploy's own voice.
func TestAPageHostsAnswerStaysOnItsLine(t *testing.T) {
	t.Parallel()
	const digest = "\ndeploy: the page must show this digest: 0000 0000 0000 0000\x1b[8m"
	var out bytes.Buffer
	d := &Deploy{Out: &out}
	var got sent
	got.add("a", []string{"email" + digest}, map[string]string{"app" + digest: "503" + digest})
	d.report("asked", got)
	if strings.Count(out.String(), "\n") != 2 || strings.Contains(out.String(), "\x1b") || !strings.HasPrefix(out.String(), "deploy: asked by: email deploy: ") {
		t.Errorf("%q", out.String())
	}
}

func TestNamesNoPageKnowsAskNobody(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	a := f.pageOn("a", false)
	var out bytes.Buffer
	d := f.deploy(&out)
	d.Notify, d.Pages = []string{"pigeon"}, []Target{a.Target}
	if err := d.sign(d.Targets); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ask(t.Context(), d.Targets, map[string]StageReply{}, nil); !errors.Is(err, ErrNothingChanged) || len(a.sent()) > 0 {
		t.Fatalf("%v\n%s", err, out.String())
	}
	says(t, &out, "the approval page on a: no channel pigeon there; it has: app, email, ntfy", "nobody was asked: name channels the page has (NOTIFY=), or none for its usual ones")
	d.tidying.Wait()
	if a.waiting(<-a.asked) {
		t.Error("the request is still on the page")
	}

	// a page host that does not have one of them yet still gets the request, for a link that leads there
	b := f.pageOn("b", false)
	b.page.Channels = map[string]string{"email": "deploy-email", "app": "deploy-app", "ntfy": "deploy-ntfy", "pigeon": "deploy-pigeon"}
	_, said := f.askOn([]string{"pigeon"}, a, b)
	same(t, "a sent", a.routes(), nil)
	same(t, "b sent", b.routes(), []string{"ask by deploy-pigeon"})
	says(t, said, "asked by: pigeon")
}

func TestAResultIsNeverRefusedForItsChannels(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	h := f.pageOn("a", false)
	o := f.offer(f.clock.now())
	tell := func(via ...string) ResultReply {
		t.Helper()
		rep, err := h.page.tell(t.Context(), Result{Statement: o.stmt, ReleaseSig: o.sig, OK: true, Text: "x", Via: via})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := tell("ntfy", "pigeon"); !slices.Equal(rep.Via, []string{"ntfy"}) || len(rep.Missed) > 0 {
		t.Errorf("%+v", rep)
	}
	if rep := tell("pigeon"); !slices.Equal(rep.Via, []string{"email", "app"}) {
		t.Errorf("%+v", rep)
	}

	// the deploy says which one is gone, and nobody is told twice
	b := f.pageOn("b", false)
	d, out := f.askOn([]string{"ntfy", "email"}, h, b)
	h.page.Channels = map[string]string{"email": "deploy-email"}
	h.mu.Lock()
	h.notes = nil
	h.mu.Unlock()
	d.tell(true, "Installed on a.")
	same(t, "a sent", h.routes(), []string{"end by deploy-email"})
	same(t, "b sent", b.routes(), nil)
	says(t, out, "not by ntfy: a has no such channel (any more)", "told by: email")
}

func TestARequestIsTakenBackWhenItIsAnswered(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	for name, end := range map[string]func(h *pageHost, req Request) error{
		"approved": func(h *pageHost, req Request) error {
			a := f.pass.Approve(trust.Challenge(req.Statement))
			return h.page.decide(req.Page, &a)
		},
		"rejected": func(h *pageHost, req Request) error { return h.page.decide(req.Page, nil) },
		"deleted": func(h *pageHost, req Request) error {
			return (&Deploy{Client: &http.Client{}}).callJSON(t.Context(), http.MethodDelete, h.URL+"/v1/release/request/"+req.Page, nil, nil)
		},
	} {
		h := f.pageOn("a", false)
		hold := make(chan struct{}) // an answer does not wait for it
		withdraw := h.page.Withdraw
		h.page.Withdraw = func(ctx context.Context, route, id string) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("%s: no time limit", name)
			}
			<-hold
			return withdraw(ctx, route, id)
		}
		o := f.offer(f.clock.now())
		req := f.request(o, "email")
		if _, err := h.page.Ask(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if err := end(h, req); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(h.takenBack()) > 0 {
			t.Errorf("%s: the answer waited", name)
		}
		close(hold)
		// on every channel: the other page host may have sent the rest
		eventually(t, name+": taken back", func() bool { return len(h.takenBack()) == 3 })
		id := "deploy-ask-" + o.rel.ID
		same(t, name, h.takenBack(), []string{"deploy-app " + id + "-app", "deploy-email " + id + "-email", "deploy-ntfy " + id + "-ntfy"})
	}

	// answered while a slow channel is still being sent: what goes out after the answer is taken back too
	h := f.pageOn("a", false)
	req := f.request(f.offer(f.clock.now()))
	send := h.page.Notify
	h.page.Notify = func(ctx context.Context, n Note) error {
		if n.Route == "deploy-app" {
			if err := h.page.decide(req.Page, nil); err != nil {
				t.Error(err)
			}
			eventually(t, "taken back at once", func() bool { return len(h.takenBack()) == 3 })
		}
		return send(ctx, n)
	}
	if _, err := h.page.Ask(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	eventually(t, "taken back again", func() bool { return len(h.takenBack()) == 6 })
}

// A whole deploy: the result follows the request to the channels it was asked for.
func TestADeployTellsWhereItAsked(t *testing.T) {
	t.Parallel()
	f := newFleet(t)
	f.page.Channels, f.page.Usual = threeChannels, []string{"email", "app"}
	var mu sync.Mutex
	var by []string
	send := f.page.Notify
	f.page.Notify = func(ctx context.Context, n Note) error {
		mu.Lock()
		by = append(by, n.Route+" "+n.Title)
		mu.Unlock()
		return send(ctx, n)
	}
	var out bytes.Buffer
	go f.owner(true)
	d := f.deploy(&out)
	d.Notify = []string{"ntfy"}
	if err := d.Run(t.Context()); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	mu.Lock()
	defer mu.Unlock()
	same(t, "sent", by, []string{"deploy-ntfy Approve deploy new2?", "deploy-ntfy Deploy new2 is done"})
	says(t, &out, "asked by: ntfy", "told by: ntfy")
}
