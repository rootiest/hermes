// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

const (
	fileCarry   = "carry.json"     // in a stage and a kept release: what a courier passes on, and to whom
	fileCarried = "hermes.carried" // the binary for those hosts
	fileSettled = "settled"        // when a courier first saw every other host run it
	fileTold    = "told"           // the owner was told that it is late

	// The kinds of the courier's messages, in their IDs: a host that was late may still get the release, and the owner hears of both.
	noteLate    = "deploy-carry-late"
	noteCarried = "deploy-carry"

	// courierStep is how long each courier leaves to the ones before it, from when the release had settled.
	courierStep = 20 * time.Minute
	// courierLate is how old an approval gets before the owner is told that a host still waits for it.
	courierLate = 24 * time.Hour
	// courierFollow is how long one look follows an install: the first build on a Raspberry Pi pulls its base image.
	courierFollow = 15 * time.Minute
)

func readCarry(dir string) (Carry, error) {
	var c Carry
	b, err := os.ReadFile(filepath.Join(dir, fileCarry))
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	return c, err
}

func keptIn(root string) string { return filepath.Join(root, "carry") }

// keepForOthers puts an approved release aside for the hosts it is passed on to. A whole release replaces every one kept before it; a manifest alone comes
// after them, because the binary before it is still needed.
func (h *Host) keepForOthers(stage string, rel trust.Release, man, sig []byte, now time.Time) error {
	carry, err := os.ReadFile(filepath.Join(stage, fileCarry))
	if err != nil {
		return err
	}
	kept := keptIn(h.Root)
	if err := os.MkdirAll(kept, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(kept, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for name, b := range map[string][]byte{fileCarry: carry, fileManifest: man, fileSig: sig, fileApproved: []byte(now.UTC().Format(time.RFC3339) + "\n")} {
		if err := os.WriteFile(filepath.Join(tmp, name), b, 0o600); err != nil {
			return err
		}
	}
	if !rel.ManifestOnly() {
		c, err := readCarry(stage)
		if err != nil {
			return err
		}
		if err := rel.CheckBinary(filepath.Join(stage, fileCarried), c.Platform); err != nil {
			return refuse(http.StatusConflict, "%v", err)
		}
		if err := os.Link(filepath.Join(stage, fileCarried), filepath.Join(tmp, fileCarried)); err != nil {
			return err
		}
	}
	old, _ := filepath.Glob(filepath.Join(kept, "*"))
	name := filepath.Join(kept, fmt.Sprintf("%d-%s", rel.Made.Unix(), rel.ID))
	if err := os.Rename(tmp, name); err != nil {
		if exists(name) { // the same approval again, after a try that ended below
			return nil
		}
		return err
	}
	if !rel.ManifestOnly() {
		for _, o := range old {
			os.RemoveAll(o)
		}
	}
	return nil
}

// Running is what a host's /healthz says.
type Running struct {
	OK       bool   `json:"ok"`
	Version  string `json:"version"`
	Manifest string `json:"manifest"` // the start of its SHA-256
}

// Courier passes approved releases on to the Home Assistant OS hosts, from a host of release.couriers. It waits until every other host runs the release. It
// is no more than a carrier: the host it goes to checks both signatures itself (Receive).
type Courier struct {
	Self         string
	Manifest     *manifest.Manifest
	Root         string
	ManifestPath string // this host's, whose signature says when what runs here was made
	Health       func(ctx context.Context, url string) (Running, error)
	Send         func(ctx context.Context, host, command string, in io.Reader) (Reply, error)
	Notify       func(ctx context.Context, n Note) error
	Now          func() time.Time
	Poll         time.Duration // between looks at an install (10 s)

	waiting string // what the log said last, so that it says it once
}

type kept struct {
	dir      string
	rel      trust.Release
	carry    Carry
	parcel   Parcel
	approved time.Time
}

func (c *Courier) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Run looks for something to pass on until ctx ends.
func (c *Courier) Run(ctx context.Context, every time.Duration) {
	for sleep(ctx, every) == nil {
		c.Tick(ctx)
	}
}

// load reads the kept releases, the oldest first. One that cannot be read is dropped: it could never be passed on.
func (c *Courier) load() []kept {
	dirs, _ := filepath.Glob(filepath.Join(keptIn(c.Root), "[0-9]*"))
	var out []kept
	for _, dir := range dirs {
		k := kept{dir: dir}
		var s trust.SignedRelease
		var err error
		k.parcel.Signed, err = os.ReadFile(filepath.Join(dir, fileSig))
		if err == nil {
			s, err = trust.ParseSignedRelease(k.parcel.Signed)
		}
		if err == nil {
			k.rel = s.Release
			k.parcel.Manifest, err = os.ReadFile(filepath.Join(dir, fileManifest))
		}
		if err == nil {
			k.carry, err = readCarry(dir)
		}
		if err == nil {
			k.approved, err = readTime(filepath.Join(dir, fileApproved))
		}
		if err != nil {
			log.Printf("courier: %s cannot be read and is dropped: %v", dir, err)
			os.RemoveAll(dir)
			continue
		}
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b kept) int { return a.rel.Made.Compare(b.rel.Made) })
	return out
}

func (c *Courier) drop(list []kept) {
	for _, k := range list {
		os.RemoveAll(k.dir)
	}
}

// say logs why nothing is passed on yet, once for each reason.
func (c *Courier) say(why string) {
	if why != c.waiting {
		log.Printf("courier: %s", why)
	}
	c.waiting = why
}

// target is what a host runs once it has everything in the list.
type target struct{ version, manifest string }

func targetOf(list []kept) target {
	sum := sha256.Sum256(list[len(list)-1].parcel.Manifest)
	t := target{manifest: hex.EncodeToString(sum[:])[:12]}
	for _, k := range list {
		if !k.rel.ManifestOnly() {
			t.version = k.rel.Version
		}
	}
	return t
}

func (t target) met(r Running) bool {
	return r.OK && r.Manifest == t.manifest && (t.version == "" || r.Version == t.version)
}

// withoutFailed drops a release that did not make it onto this host, such as one that failed on the canary, once a later manifest is in use here: no host is
// going to run it any more, and the manifest must not wait for it.
func (c *Courier) withoutFailed(ctx context.Context, list []kept) []kept {
	want := targetOf(list)
	last := len(list) - 1
	if want.version == "" || !list[last].rel.ManifestOnly() {
		return list
	}
	if r, err := c.running(ctx, c.Self); err != nil || !r.OK || r.Manifest != want.manifest || r.Version == want.version {
		return list
	}
	return slices.DeleteFunc(list, func(k kept) bool {
		if k.rel.ManifestOnly() {
			return false
		}
		log.Printf("courier: %s is not passed on: it is not what runs here", k.rel.Version)
		c.drop([]kept{k})
		return true
	})
}

func (c *Courier) running(ctx context.Context, name string) (Running, error) {
	h := c.Manifest.Hosts[name]
	port := 8421
	if !h.ServesAPI() {
		port = h.HeartbeatPort
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Health(ctx, "http://"+net.JoinHostPort(h.Tailnet, strconv.Itoa(port))+"/healthz")
}

// Tick looks once at what is kept, and passes it on when its time has come.
func (c *Courier) Tick(ctx context.Context) {
	list := c.load()
	if len(list) == 0 {
		c.waiting = ""
		return
	}
	newest := list[len(list)-1]
	if sig, err := os.ReadFile(c.ManifestPath + ".sig"); err == nil {
		if at, err := trust.SignedAt(sig); err == nil && at.After(newest.rel.Made) {
			log.Printf("courier: %s is not passed on: a later release was installed here with the hardware token", newest.rel.Version)
			c.drop(list)
			return
		}
	}
	list = c.withoutFailed(ctx, list)
	want := targetOf(list)
	var left []string
	for _, h := range newest.carry.Hosts {
		if !c.Manifest.Hosts[h].HAOS() {
			continue // no such host any more
		}
		if r, err := c.running(ctx, h); err != nil || !want.met(r) {
			left = append(left, h)
		}
	}
	if len(left) == 0 {
		log.Printf("courier: %s has %s", strings.Join(newest.carry.Hosts, ", "), newest.rel.Version)
		c.drop(list)
		return
	}
	settled, why := c.settled(ctx, newest, want)
	switch {
	case ctx.Err() != nil:
		return
	case why != "":
		why = "waits: " + why
	case c.now().Before(settled.Add(time.Duration(slices.Index(c.Manifest.Release.Couriers, c.Self)) * courierStep)):
		why = "leaves it to the courier before it for now"
	}
	if why != "" {
		c.say(newest.rel.Version + " for " + strings.Join(left, ", ") + ": " + why)
		c.late(ctx, newest, left, why)
		return
	}
	done := true
	for _, h := range left {
		if err := c.pass(ctx, h, list); err != nil {
			done = false
			if ctx.Err() != nil {
				return
			}
			why := h + ": " + err.Error()
			c.say(why)
			c.late(ctx, newest, []string{h}, why)
		}
	}
	if done {
		c.drop(list)
	}
}

// settled says since when every host that installs releases by itself runs this one, or what is missing. Once seen it stays so: a host that goes down later
// does not keep the release from the others.
func (c *Courier) settled(ctx context.Context, k kept, want target) (time.Time, string) {
	path := filepath.Join(k.dir, fileSettled)
	if at, err := readTime(path); err == nil {
		return at, ""
	}
	var not []string
	for name, h := range c.Manifest.Hosts {
		if !h.ServesAPI() {
			continue
		}
		if r, err := c.running(ctx, name); err != nil {
			not = append(not, name+" does not answer")
		} else if !want.met(r) {
			not = append(not, name+" does not run it")
		}
	}
	if len(not) > 0 {
		slices.Sort(not)
		return time.Time{}, strings.Join(not, ", ")
	}
	at := c.now().UTC().Truncate(time.Second)
	if err := os.WriteFile(path, []byte(at.Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return at, err.Error()
	}
	return at, ""
}

// first says whether no courier before this one answers: then it is the one to tell the owner.
func (c *Courier) first(ctx context.Context) bool {
	for _, h := range c.Manifest.Release.Couriers {
		if h == c.Self {
			break
		}
		if r, err := c.running(ctx, h); err == nil && r.OK {
			return false
		}
	}
	return true
}

func (c *Courier) late(ctx context.Context, k kept, hosts []string, why string) {
	told := filepath.Join(k.dir, fileTold)
	if c.now().Before(k.approved.Add(courierLate)) || exists(told) || !c.first(ctx) {
		return
	}
	if c.tell(ctx, noteLate, k, false, strings.Join(hosts, ", ")+" still waits for "+k.rel.Version+", approved "+k.approved.Format("2006-01-02 15:04 UTC")+". "+why+".") {
		_ = os.WriteFile(told, nil, 0o600)
	}
}

// tell sends the owner one message, on the usual channels of a deploy, and says whether any took it.
func (c *Courier) tell(ctx context.Context, kind string, k kept, ok bool, text string) bool {
	if c.Notify == nil {
		return false
	}
	title := "Hermes deploy finished"
	if !ok {
		title = "Hermes deploy: a host is behind"
	}
	routes := map[string]string{"": ""}
	if r := c.Manifest.Release; len(r.Notify) > 0 {
		routes = map[string]string{}
		for _, ch := range r.Notify {
			routes[ch] = r.Channels[ch]
		}
	}
	any := false
	for ch, route := range routes {
		n := Note{Route: route, Title: title, Body: text}
		if ch != "" {
			n.ID = noteID(kind, k.rel.ID, ch)
		}
		if err := c.Notify(ctx, n); err != nil {
			log.Printf("courier: the owner was not told: %v", err)
			continue
		}
		any = true
	}
	return any
}

// pass gives a host the releases it does not have, the oldest first. An error means that it is tried again; what a host has refused, or failed to install, is
// told to the owner and not tried again, because an approval is used once.
func (c *Courier) pass(ctx context.Context, host string, list []kept) error {
	newest := list[len(list)-1]
	mine := false // this courier started an install
	for _, k := range list {
		rep, err := c.Send(ctx, host, "status "+k.rel.ID, nil)
		if err != nil {
			return err
		}
		if rep.Error != "" {
			return errors.New(rep.Error)
		}
		if rep.State == StateNone {
			log.Printf("courier: passing %s on to %s", k.rel.Version, host)
			if rep, err = c.send(ctx, host, k); err != nil {
				return err
			}
			mine = mine || rep.Error == ""
		}
		for until := time.Now().Add(courierFollow); rep.Error == "" && rep.State == StateRunning; {
			if time.Now().After(until) {
				return errors.New("its install has not finished")
			}
			if err := sleep(ctx, orDefault(c.Poll, 10*time.Second)); err != nil {
				return err
			}
			next, err := c.Send(ctx, host, "status "+k.rel.ID, nil)
			if err != nil {
				return err
			}
			if next.Code != http.StatusServiceUnavailable {
				rep = next
			}
		}
		switch {
		case rep.Error == "" && rep.State == StateDone && rep.RC == 0:
			continue
		case rep.Code == http.StatusConflict: // it has something newer
			log.Printf("courier: %s does not take %s: %s", host, k.rel.Version, rep.Error)
			continue
		case rep.Error != "" && rep.Code >= 500: // busy, or something that may pass
			return errors.New(rep.Error)
		}
		why := rep.Error
		if why == "" {
			why = fmt.Sprintf("its install failed (%s, status %d); it was rolled back where it had a release before", rep.State, rep.RC)
		}
		log.Printf("courier: %s: %s: %s\n%s", host, k.rel.Version, why, printable(rep.Log))
		if mine || c.first(ctx) {
			c.tell(ctx, noteCarried, k, false, host+" did not take "+k.rel.Version+": "+why+". It needs a new deploy.")
		}
		return nil
	}
	if r, err := c.running(ctx, host); err != nil || !targetOf(list).met(r) {
		log.Printf("courier: %s does not run %s after all", host, newest.rel.Version)
		if mine || c.first(ctx) {
			c.tell(ctx, noteCarried, newest, false, host+" does not run "+newest.rel.Version+". Look at it, or deploy it again.")
		}
		return nil
	}
	log.Printf("courier: %s runs %s", host, newest.rel.Version)
	if mine {
		c.tell(ctx, noteCarried, newest, true, host+" has "+newest.rel.Version+" too, passed on by "+c.Self+".")
	}
	return nil
}

func (c *Courier) send(ctx context.Context, host string, k kept) (Reply, error) {
	line, err := json.Marshal(k.parcel)
	if err != nil {
		return Reply{}, err
	}
	var in io.Reader = bytes.NewReader(append(line, '\n'))
	if !k.rel.ManifestOnly() {
		f, err := os.Open(filepath.Join(k.dir, fileCarried))
		if err != nil {
			return Reply{}, err
		}
		defer f.Close()
		in = io.MultiReader(in, f)
	}
	return c.Send(ctx, host, "install", in)
}

// HTTPHealth reads a host's /healthz.
func HTTPHealth(ctx context.Context, url string) (Running, error) {
	var r Running
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return r, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	return r, json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&r)
}

// SSH reaches the hosts with the courier's own key, and trusts only the host keys that were written down when it was set up.
type SSH struct {
	Key, KnownHosts string
	Address         func(host string) string
}

// Ready says why this host cannot reach one yet.
func (s SSH) Ready() error {
	for _, f := range []string{s.Key, s.KnownHosts} {
		if _, err := os.Stat(f); err != nil {
			return errors.New("it has no courier key yet (hermes release courier-key there, docs/haos.md)")
		}
	}
	return nil
}

// Send runs one command there and reads its Reply.
func (s SSH) Send(ctx context.Context, host, command string, in io.Reader) (Reply, error) {
	if err := s.Ready(); err != nil {
		return Reply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	run := exec.CommandContext(ctx, "ssh", "-F", "/dev/null", "-T", "-i", s.Key, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+s.KnownHosts, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=15", "-l", "root", s.Address(host), command)
	run.Stdin = in
	var out, errb bytes.Buffer
	run.Stdout, run.Stderr = &out, &errb
	err := run.Run()
	var rep Reply
	if json.Unmarshal(out.Bytes(), &rep) == nil && rep.State != "" { // a refusal ends with a status of its own; the reply says what it was
		return rep, nil
	}
	if err == nil {
		err = errors.New("no answer from hermes release receive")
	}
	return rep, fmt.Errorf("over SSH: %v: %s", err, oneLine(errb.String()))
}
