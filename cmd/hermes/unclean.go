// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/maintenance"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/netprobe"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

// aliveRecord is what the alive file holds while Hermes runs: the boot it runs on and when it last looked.
type aliveRecord struct {
	BootID string    `json:"boot_id"`
	Alive  time.Time `json:"alive"`
}

// aliveWatch tells an unclean stop of the host from a reboot (docs/heartbeat.md, "After an unclean stop"). The alive file is there only while Hermes runs: it
// is written every minute and removed as soon as Hermes is asked to stop, which a shutdown does too. Found at a start with another boot's id, it was left by a
// Hermes that was cut off with its host. It is removed and not marked, since a removal also works on a full disk.
type aliveWatch struct {
	path   string // the alive file
	window string // the maintenance window's file
	host   string // as a person calls it
	every  time.Duration
	// settle is how long after the start a stop is told, and clockWait how much longer a clock that is behind the last known time alive is waited for: a
	// host with no clock of its own (a Raspberry Pi) learns the time from the network.
	settle, clockWait time.Duration
	now               func() time.Time
	booted            func() (time.Time, error) // when this boot began, by the clock as it is now
	send              func(title, body string)

	boot    string
	started time.Time
	cut     *aliveRecord // the stop to tell; until it is told the file is left as it was found, so a restart or a second stop does not lose it
	failed  bool         // the last write failed, and was logged
}

const aliveClockWait = 10 * time.Minute

// How often the file is written, and how long after a start a stop is told (a test shortens them).
var aliveEvery, aliveSettle = time.Minute, time.Minute

// startAliveWatch watches until ctx ends. The returned func waits for the file to be gone.
func startAliveWatch(ctx context.Context, m *manifest.Manifest, self string, notifier *notify.Engine) func() {
	w := &aliveWatch{path: filepath.Join(dataDir(), "alive.json"), window: defaultMaintenancePath(), host: nicknameOf(m, self),
		every: aliveEvery, settle: aliveSettle, clockWait: aliveClockWait, now: time.Now,
		booted: func() (time.Time, error) { return netprobe.BootTime("/proc/stat") },
		send: func(title, body string) {
			if notifier == nil {
				return
			}
			body += providerNoticeNow(m, self)
			// NoHold: a window opened since then is about other work
			if _, err := notifier.Send(context.Background(), notify.Message{Source: self + "/boot", Severity: string(manifest.SeverityWarn), Title: title, Body: body, NoHold: true}); err != nil {
				log.Printf("hermes: telling of the unclean stop: %v", err)
			}
		}}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); w.run(ctx) }()
	return func() { cancel(); <-done }
}

func (w *aliveWatch) run(ctx context.Context) {
	if !w.begin() {
		return
	}
	t := time.NewTicker(w.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			w.end()
			return
		case <-t.C:
			w.tick()
		}
	}
}

// begin reads what the last Hermes left; false when this boot has no id, and nothing can be told.
func (w *aliveWatch) begin() bool {
	var err error
	if w.boot, err = maintenance.BootID(); err != nil {
		log.Printf("hermes: an unclean stop of this host cannot be noticed: %v", err)
		return false
	}
	w.started = w.now()
	b, err := os.ReadFile(w.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("hermes: %v", err)
		}
		w.beat()
		return true
	}
	var rec aliveRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.BootID == "" || rec.Alive.IsZero() {
		log.Printf("hermes: %s cannot be read; it is written anew", w.path)
		w.beat()
		return true
	}
	switch {
	case rec.BootID == w.boot: // Hermes ended, not the host
	case w.planned(rec.Alive):
		log.Printf("hermes: this host stopped without shutting down, last known alive %s, in a maintenance window: not told", clockUTC(rec.Alive))
	default:
		log.Printf("hermes: this host stopped without shutting down, last known alive %s", clockUTC(rec.Alive))
		w.cut = &rec
		return true
	}
	w.beat()
	return true
}

// planned says whether the host's maintenance window was open when it stopped, which is up to one beat after alive. The window may have ended since. One that
// Hermes opened to update services does not count: an update never restarts the host.
func (w *aliveWatch) planned(alive time.Time) bool {
	st, err := maintenance.Read(w.window, w.now())
	if err != nil || st.Until.IsZero() || isUpdateWindow(st.Reason) {
		return false
	}
	return !alive.Add(w.every).Before(st.Started) && alive.Before(st.Until)
}

func (w *aliveWatch) tick() {
	if w.cut == nil {
		w.beat()
		return
	}
	up := w.now().Sub(w.started)
	if up < w.settle {
		return
	}
	back, err := w.booted()
	if err != nil {
		log.Printf("hermes: when this host started is not known: %v", err)
	}
	clock := err == nil && back.After(w.cut.Alive)
	if err == nil && !clock && up < w.settle+w.clockWait {
		return
	}
	// first the file, then the message: a disk that takes no writes would have it sent again at every start (it has a message of its own, readonly.go)
	if !w.beat() {
		return
	}
	body := fmt.Sprintf("%s stopped without shutting down: a power cut, a crash or a reset. Last known alive %s", w.host, clockUTC(w.cut.Alive))
	if clock {
		body += fmt.Sprintf(", started again %s", clockUTC(back))
	}
	w.cut = nil
	w.send(w.host+" restarted without a clean shutdown", body+".")
}

// end removes the file: Hermes was asked to stop, by a person, a deploy or the host's shutdown. A stop not told yet keeps it for the next start.
func (w *aliveWatch) end() {
	if w.cut != nil {
		return
	}
	if err := os.Remove(w.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("hermes: %v: the next start may take this stop for an unclean one", err)
	}
}

// beat writes the file for now, through to the disk, and says whether it could.
func (w *aliveWatch) beat() bool {
	err := writeAlive(w.path, aliveRecord{BootID: w.boot, Alive: w.now().UTC().Truncate(time.Second)})
	if err != nil && !w.failed {
		log.Printf("hermes: an unclean stop of this host may go unnoticed: %v", err)
	}
	w.failed = err != nil
	return err == nil
}

func writeAlive(path string, rec aliveRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync() // or a power cut could leave an empty file under the new name
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func clockUTC(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
