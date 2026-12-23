// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// Target is a host a deploy goes to.
type Target struct {
	Name string
	URL  string // its API, http://<tailnet address>:8421
}

// Deploy is one deploy approved with a passkey, as the workstation runs it: it sends the release to every host, asks the owner, passes the approval on, and
// installs it host by host, the first alone. It has no say in whether a host takes the release.
type Deploy struct {
	Version  string
	Manifest []byte
	Binaries map[string]string // platform: file; none for the manifest only
	Signer   *trust.ReleaseSigner
	Site     string
	Targets  []Target // in order; the first is the canary
	Pages    []Target // the hosts that serve the approval page
	Skipped  []string // hosts it does not go to, and why, for the page
	Source   []string
	// Commits and Changes describe the release against what the hosts run, for the page.
	Commits func(running []string) []string
	Changes func(inUse map[string][]byte) string // host: its manifest

	Client *http.Client
	Out    io.Writer
	Now    func() time.Time

	// How often and how long it asks; zero for the usual.
	Poll          time.Duration // between questions (2 s)
	Settle        time.Duration // how long it waits for hosts that do not answer before it starts with the canary (30 s)
	InstallWait   time.Duration // how long an install is followed (25 min: a daemon may take 20 to stop)
	askFor        time.Duration // askTimeout
	tellFor       time.Duration // tellTimeout
	stmt, sig     []byte
	rel           trust.Release
	mu            sync.Mutex
	deliveries    map[string]chan error
	withdrawLater map[string]Target
	tidying       sync.WaitGroup // requests being taken off the pages
}

const (
	// askTimeout bounds one look at a page. With the wait between looks it stays well under deliveryMargin, so an approval taken in time is seen in time.
	askTimeout = 5 * time.Second
	// tellTimeout bounds one try to have the owner told, of a request or of a result: a little more than the page gives its notifiers.
	tellTimeout = notifyTimeout + 3*time.Second
)

var (
	// errUnreachable is a host that gave no answer.
	errUnreachable = errors.New("could not be reached")
	// errGoesOn is an install that was started and is not known to have ended: the host may well have the release a little later.
	errGoesOn = errors.New("its install was started and goes on there")
	// ErrNothingChanged ends a deploy that left every host as it was.
	ErrNothingChanged = errors.New("nothing was changed on any host")
	// ErrIncomplete ends a deploy that did not reach every host, or failed on one.
	ErrIncomplete = errors.New("not every host has the release")
)

func (d *Deploy) say(format string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fmt.Fprintf(d.Out, "deploy: "+format+"\n", args...)
}

func (d *Deploy) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func orDefault(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// call asks one host. An answer of "no" is a *refusal; no answer at all is errUnreachable.
func (d *Deploy) call(ctx context.Context, timeout time.Duration, method, url string, body io.Reader, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	resp, err := d.Client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errUnreachable, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2*maxJSON))
	if err != nil {
		return fmt.Errorf("%w: %v", errUnreachable, err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		switch {
		case e.Error != "":
		case resp.StatusCode == http.StatusNotFound:
			e.Error = "its Hermes does not take releases this way (older, or its manifest has no release section): deploy it from the workstation once"
		default:
			e.Error = resp.Status
		}
		return &refusal{code: resp.StatusCode, msg: e.Error}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%w: not Hermes's answer: %v", errUnreachable, err)
	}
	return nil
}

func (d *Deploy) callJSON(ctx context.Context, method, url string, in, out any) error {
	return d.callJSONIn(ctx, 30*time.Second, method, url, in, out)
}

func (d *Deploy) callJSONIn(ctx context.Context, timeout time.Duration, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	return d.call(ctx, timeout, method, url, body, out)
}

// sign makes the statement of this release for targets, dated now.
func (d *Deploy) sign(targets []Target) error {
	sums := map[string]string{}
	for p, file := range d.Binaries {
		sum, err := trust.FileSHA512(file)
		if err != nil {
			return err
		}
		sums[p] = sum
	}
	d.rel = trust.NewRelease(d.Version, d.Manifest, sums, d.now(), trust.ApprovalLifetime)
	d.rel.Hosts = hostNames(targets)
	d.stmt = d.rel.Bytes()
	var err error
	d.sig, err = d.Signer.Sign(d.stmt)
	return err
}

type staged struct {
	t   Target
	rep StageReply
	err error
}

// stage offers the release to targets at once, and sends the binary to those that need it.
func (d *Deploy) stage(ctx context.Context, targets []Target) []staged {
	out := make([]staged, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Go(func() {
			s := staged{t: t}
			d.mu.Lock()
			d.withdrawLater[t.Name] = t
			d.mu.Unlock()
			s.err = d.callJSON(ctx, http.MethodPost, t.URL+"/v1/release/stage", StageRequest{Statement: d.stmt, ReleaseSig: d.sig, Manifest: d.Manifest}, &s.rep)
			if s.err == nil && s.rep.NeedBinary {
				s.err = d.send(ctx, t, s.rep.Platform)
			}
			out[i] = s
		})
	}
	wg.Wait()
	return out
}

func (d *Deploy) send(ctx context.Context, t Target, platform string) error {
	f, err := os.Open(d.Binaries[platform])
	if err != nil {
		return err
	}
	defer f.Close()
	return d.call(ctx, 5*time.Minute, http.MethodPut, d.stageURL(t)+"/binary", f, nil)
}

func (d *Deploy) stageURL(t Target) string { return t.URL + "/v1/release/stage/" + d.rel.ID }

// withdraw takes the release back from every host that has not started to install it, even when the deploy was interrupted.
func (d *Deploy) withdraw() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	d.mu.Lock()
	for _, t := range d.withdrawLater {
		wg.Go(func() { _ = d.callJSON(ctx, http.MethodDelete, d.stageURL(t), nil, nil) })
	}
	d.mu.Unlock()
	wg.Wait()
}

// installed notes that a host is past taking back.
func (d *Deploy) installed(t Target) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.withdrawLater, t.Name)
}

// Run is the whole deploy.
func (d *Deploy) Run(ctx context.Context) error {
	d.withdrawLater = map[string]Target{}
	d.deliveries = map[string]chan error{}
	defer d.tidying.Wait()
	defer d.withdraw()

	// The files first, under a statement that nobody is asked to approve, so that a slow upload takes none of the time to approve.
	if err := d.sign(d.Targets); err != nil {
		return err
	}
	d.say("sending the release to: %s (canary: %s)", names(d.Targets), d.Targets[0].Name)
	targets, replies, left, err := d.sort(d.stage(ctx, d.Targets))
	if err != nil {
		return err
	}
	if err := d.sign(targets); err != nil {
		return err
	}
	targets, _, left2, err := d.sort(d.stage(ctx, targets))
	if err != nil {
		return err
	}
	left = append(left, left2...)

	approval, err := d.ask(ctx, targets, replies, left)
	if err != nil {
		return err
	}
	return d.roll(ctx, targets, left, approval)
}

// sort splits what the hosts answered: one that refuses the release, or a canary that does not answer, ends the deploy.
func (d *Deploy) sort(in []staged) (ok []Target, replies map[string]StageReply, left []string, err error) {
	replies = map[string]StageReply{}
	refused := false
	for i, s := range in {
		var r *refusal
		switch {
		case s.err == nil:
			ok = append(ok, s.t)
			replies[s.t.Name] = s.rep
		case errors.As(s.err, &r):
			d.say("%s refuses the release: %v", s.t.Name, s.err)
			refused = true
		case i == 0:
			d.say("the canary %s: %v (take another for this deploy: make deploy APPROVE=1 CANARY=<host>)", s.t.Name, s.err)
			refused = true
		default:
			d.say("%s is left out: %v", s.t.Name, s.err)
			left = append(left, s.t.Name)
		}
	}
	if refused {
		return nil, nil, nil, ErrNothingChanged
	}
	return ok, replies, left, nil
}

// ask puts the release on the approval page and waits for the owner.
func (d *Deploy) ask(ctx context.Context, targets []Target, replies map[string]StageReply, left []string) (*trust.Approval, error) {
	raw := make([]byte, 16)
	rand.Read(raw)
	req := Request{Page: hex.EncodeToString(raw), Statement: d.stmt, ReleaseSig: d.sig, Source: d.Source, Skipped: d.Skipped}
	for _, h := range left {
		req.Skipped = append(req.Skipped, h+": it does not answer; it needs a deploy of its own later")
	}
	var running []string
	inUse := map[string][]byte{}
	for _, t := range targets {
		running = append(running, replies[t.Name].Version)
		inUse[t.Name] = replies[t.Name].Manifest
	}
	if d.Commits != nil && len(d.Binaries) > 0 {
		req.Commits = d.Commits(running)
	}
	if d.Changes != nil {
		req.Changes = d.Changes(inUse)
	}
	answered := ""
	defer func() {
		// the page that was answered on says so for a while; everywhere else the request goes with the deploy, even one whose sending was cut off. An
		// approval does not wait for this.
		for _, p := range d.Pages {
			if p.Name != answered {
				d.tidying.Go(func() {
					_ = d.callJSONIn(context.Background(), orDefault(d.askFor, askTimeout), http.MethodDelete, p.URL+"/v1/release/request/"+req.Page, nil, nil)
				})
			}
		}
	}()
	var on []Target // the pages to look at: one that did not answer may have the request all the same
	notified, link := false, ""
	for _, p := range d.Pages {
		req.Notify = !notified
		var st RequestStatus
		if err := d.callJSONIn(ctx, orDefault(d.tellFor, tellTimeout), http.MethodPost, p.URL+"/v1/release/request", req, &st); err != nil {
			d.say("the approval page on %s: %v", p.Name, err)
			if errors.Is(err, errUnreachable) {
				on = append(on, p)
			}
			continue
		}
		notified = notified || st.Notified
		if link == "" {
			link = st.Link
		}
		on = append(on, p)
	}
	if ctx.Err() != nil {
		return nil, ErrNothingChanged
	}
	if link == "" {
		d.say("no host serves the approval page; deploy with the hardware token instead (make deploy)")
		return nil, ErrNothingChanged
	}
	d.say("waiting for approval until %s: %s", d.rel.Expires.Add(-deliveryMargin).Local().Format("15:04:05"), link)
	d.say("the page must show this digest: %s", trust.ShortDigest(d.stmt))
	if !notified {
		d.say("the notification could not be sent: open the link yourself")
	}
	type look struct {
		page string
		st   RequestStatus
	}
	for {
		// all at once: one that does not answer must not keep an approval on another waiting until it is too late
		looks := make(chan look, len(on))
		for _, p := range on {
			go func() {
				l := look{page: p.Name}
				if err := d.callJSONIn(ctx, orDefault(d.askFor, askTimeout), http.MethodGet, p.URL+"/v1/release/request/"+req.Page, nil, &l.st); err != nil {
					l.st = RequestStatus{}
				}
				looks <- l
			}()
		}
		for range on {
			l := <-looks
			switch {
			case l.st.State == RequestRejected:
				answered = l.page
				d.say("rejected")
				return nil, ErrNothingChanged
			case l.st.State == RequestApproved && l.st.Approval != nil:
				answered = l.page
				d.say("approved")
				return l.st.Approval, nil
			}
		}
		if !d.now().Before(d.rel.Expires) {
			d.say("nobody approved it in time")
			return nil, ErrNothingChanged
		}
		if err := sleep(ctx, orDefault(d.Poll, 2*time.Second)); err != nil {
			return nil, ErrNothingChanged
		}
	}
}

// deliver gives a host the approval, trying again while it does not answer and the approval is in time.
func (d *Deploy) deliver(ctx context.Context, t Target, a *trust.Approval) error {
	for {
		err := d.callJSON(ctx, http.MethodPost, d.stageURL(t)+"/approve", a, nil)
		var r *refusal
		if err == nil || errors.As(err, &r) {
			return err
		}
		if ctx.Err() != nil || !d.now().Before(d.rel.Expires) {
			return err
		}
		if serr := sleep(ctx, orDefault(d.Poll, 2*time.Second)); serr != nil {
			return err
		}
	}
}

// roll passes the approval on and installs the release, the canary first and alone.
func (d *Deploy) roll(ctx context.Context, targets []Target, left []string, a *trust.Approval) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop() // no approval is passed on any more once this ends
	type answer struct {
		t   Target
		err error
	}
	all := make(chan answer, len(targets))
	for _, t := range targets {
		ch := make(chan error, 1)
		d.deliveries[t.Name] = ch
		go func() {
			err := d.deliver(ctx, t, a)
			ch <- err
			all <- answer{t, err}
		}()
	}
	settle := time.After(orDefault(d.Settle, 30*time.Second))
wait:
	for range targets {
		select {
		case r := <-all:
			var no *refusal
			if errors.As(r.err, &no) {
				d.say("%s refuses the approval: %v", r.t.Name, r.err)
				d.tell(false, r.t.Name+" refuses the approval: "+r.err.Error()+". Nothing was changed on any host.")
				return ErrNothingChanged
			}
		case <-settle:
			break wait // the rest do not answer yet; each is waited for when its turn comes
		case <-ctx.Done():
			d.tell(false, "The deploy was interrupted on the workstation. Nothing was changed on any host.")
			return ErrNothingChanged
		}
	}

	var done, failed, goesOn []string
	for i, t := range targets {
		mark := ""
		if i == 0 {
			mark = " (canary)"
		}
		fmt.Fprintf(d.Out, "== %s%s\n", t.Name, mark)
		err := <-d.deliveries[t.Name]
		if err == nil {
			err = d.install(ctx, t)
		}
		if err == nil {
			done = append(done, t.Name)
			continue
		}
		d.say("%s: %v", t.Name, err)
		if i == 0 {
			d.tell(false, "It ended at the canary "+t.Name+": "+err.Error()+". No other host was touched.")
			return fmt.Errorf("the deploy ended at the canary %s, and no other host was touched", t.Name)
		}
		if errors.Is(err, errGoesOn) {
			goesOn = append(goesOn, t.Name)
		} else {
			failed = append(failed, t.Name)
		}
		if ctx.Err() != nil {
			for _, o := range targets[i+1:] {
				failed = append(failed, o.Name)
			}
			break
		}
	}
	if len(done) > 0 {
		d.say("installed on: %s", strings.Join(done, ", "))
	}
	missing := append(failed, left...)
	text := "Installed on " + strings.Join(done, ", ") + "."
	if len(goesOn) > 0 {
		d.say("STILL INSTALLING on: %s (how it ends is on the host: hermes version)", strings.Join(goesOn, ", "))
		text += " Still installing on " + strings.Join(goesOn, ", ") + "."
	}
	if len(missing) > 0 {
		d.say("NOT installed on: %s (each needs a new deploy: an approval is used once)", strings.Join(missing, ", "))
		text += " Not on " + strings.Join(missing, ", ") + "."
	}
	if len(missing)+len(goesOn) > 0 {
		d.tell(false, text)
		return ErrIncomplete
	}
	d.tell(true, text)
	return nil
}

// install starts a host's install and follows it. The host's Hermes restarts on the way, so no answer means nothing until the time is up.
func (d *Deploy) install(ctx context.Context, t Target) error {
	until := time.Now().Add(orDefault(d.InstallWait, 25*time.Minute))
	started := false
	for {
		var st Status
		var err error
		if !started {
			err = d.callJSON(ctx, http.MethodPost, d.stageURL(t)+"/install", nil, &st)
		} else {
			err = d.callJSON(ctx, http.MethodGet, d.stageURL(t), nil, &st)
		}
		var no *refusal
		switch {
		case errors.As(err, &no) && (!started || no.code == http.StatusNotFound):
			return err
		case err != nil:
		case st.State == StateDone || st.State == StateDied:
			d.installed(t)
			for _, l := range strings.Split(strings.TrimSpace(printable(st.Log)), "\n") {
				fmt.Fprintf(d.Out, "   %s\n", l)
			}
			switch {
			case st.State == StateDied:
				return errors.New("its install ended without saying how: look at the host")
			case st.RC != 0:
				return fmt.Errorf("its install failed with status %d (rolled back where it had a release before)", st.RC)
			}
			return nil
		default:
			started = true
			d.installed(t)
		}
		if time.Now().After(until) {
			if err != nil {
				return err
			}
			return fmt.Errorf("not finished in time: %w", errGoesOn)
		}
		if serr := sleep(ctx, orDefault(d.Poll, 2*time.Second)); serr != nil {
			if !started {
				started = d.startedAnyway(t)
			}
			if started {
				d.installed(t)
				return fmt.Errorf("interrupted: %w", errGoesOn)
			}
			return errors.New("interrupted before its install started")
		}
	}
}

// startedAnyway asks a host, after an interruption that may have cut off its answer, whether it started the install. No answer counts as yes: nobody
// should read that a host was left alone when it may not have been.
func (d *Deploy) startedAnyway(t Target) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var st Status
	err := d.callJSON(ctx, http.MethodGet, d.stageURL(t), nil, &st)
	var no *refusal
	if errors.As(err, &no) {
		return false
	}
	return err != nil || (st.State != StateApproved && st.State != StateStaged)
}

// tell has a page host send the owner how it ended. The page hosts were restarted by the deploy, so it tries one that does not answer for a little while; one
// that answered it cannot is not asked again. They are asked one after another, so that the owner is told once, and each has its own time.
func (d *Deploy) tell(ok bool, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second+time.Duration(len(d.Pages))*orDefault(d.tellFor, tellTimeout))
	defer cancel()
	pages := d.Pages
	for ctx.Err() == nil && len(pages) > 0 {
		var again []Target
		for _, p := range pages {
			err := d.callJSONIn(ctx, orDefault(d.tellFor, tellTimeout), http.MethodPost, p.URL+"/v1/release/result", Result{Statement: d.stmt, ReleaseSig: d.sig, OK: ok, Text: text}, nil)
			if err == nil {
				return
			}
			if errors.Is(err, errUnreachable) {
				again = append(again, p)
			}
		}
		if pages = again; len(pages) == 0 {
			break
		}
		_ = sleep(ctx, orDefault(d.Poll, 2*time.Second))
	}
	d.say("the result could not be sent as a notification")
}

func hostNames(ts []Target) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name
	}
	return out
}

func names(ts []Target) string { return strings.Join(hostNames(ts), ", ") }
