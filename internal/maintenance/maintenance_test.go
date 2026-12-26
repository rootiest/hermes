// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package maintenance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 21, 1, 0, 0, 0, time.UTC)

func TestNoFileIsNoWindow(t *testing.T) {
	st, err := Read(filepath.Join(t.TempDir(), "maintenance"), t0)
	if err != nil || st.Active || st.Expired {
		t.Fatalf("got %+v, %v", st, err)
	}
	if st, err := Read("", t0); err != nil || st.Active {
		t.Fatalf("empty path: %+v, %v", st, err)
	}
}

func TestOpenReadClose(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "maintenance")
	st, err := Open(p, t0, 30*time.Minute, "  docker \n restart ")
	if err != nil {
		t.Fatal(err)
	}
	if st.Reason != "docker restart" || !st.Until.Equal(t0.Add(30*time.Minute)) {
		t.Fatalf("opened %+v", st)
	}
	got, err := Read(p, t0.Add(10*time.Minute))
	if err != nil || !got.Active || got.Reason != "docker restart" || !got.Started.Equal(t0) || !got.Until.Equal(st.Until) {
		t.Fatalf("read %+v, %v", got, err)
	}
	if r := got.Remaining(t0.Add(10 * time.Minute)); r != 20*time.Minute {
		t.Fatalf("remaining %s", r)
	}
	// the file is the documented one-liner a bash monitor reads
	b, _ := os.ReadFile(p)
	if string(b) != "1792546200 1792544400 docker restart\n" {
		t.Fatalf("file %q", b)
	}
	if err := Close(p); err != nil {
		t.Fatal(err)
	}
	if got, _ := Read(p, t0); got.Active {
		t.Fatal("still active after Close")
	}
	if err := Close(p); err != nil {
		t.Fatalf("closing nothing is not an error: %v", err)
	}
}

func TestExpiredWindowIsInactiveButSaidSo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "maintenance")
	if _, err := Open(p, t0, time.Hour, "x"); err != nil {
		t.Fatal(err)
	}
	got, err := Read(p, t0.Add(time.Hour)) // the end itself is outside the window
	if err != nil || got.Active || !got.Expired || got.Remaining(t0.Add(time.Hour)) != 0 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestOpenReplacesAndLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "maintenance")
	if _, err := Open(p, t0, time.Hour, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p, t0, 5*time.Minute, "second"); err != nil {
		t.Fatal(err)
	}
	got, _ := Read(p, t0)
	if got.Reason != "second" || !got.Until.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("got %+v", got)
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Fatalf("directory holds %d entries, want only the file", len(es))
	}
}

func TestBadFileFailsOpen(t *testing.T) {
	for _, body := range []string{"", "soon", "abc def why", "0 0 x", "-5 -5 x", "100\n"} {
		p := filepath.Join(t.TempDir(), "maintenance")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := Read(p, t0)
		if err == nil || got.Active {
			t.Errorf("%q: got %+v, %v; want an error and no window", body, got, err)
		}
	}
}

func TestParseDuration(t *testing.T) {
	ok := map[string]time.Duration{"30m": 30 * time.Minute, "1h30m": 90 * time.Minute, "2h": 2 * time.Hour, "1d": 24 * time.Hour, "1m": time.Minute}
	for in, want := range ok {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("%q: got %s, %v; want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "0m", "30s", "25h", "2d", "-1h", "soon", "xd", "1.5d"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("%q should be refused", in)
		}
	}
	if _, err := Open(filepath.Join(t.TempDir(), "m"), t0, 48*time.Hour, ""); err == nil || !strings.Contains(err.Error(), "between") {
		t.Errorf("Open beyond Max: %v", err)
	}
}

func TestExtendKeepsStartedAndReason(t *testing.T) {
	p := filepath.Join(t.TempDir(), "maintenance")
	if _, err := Open(p, t0, 30*time.Minute, "replacing the disk"); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(20 * time.Minute)
	st, err := Open(p, t1, 30*time.Minute, "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Started.Equal(t0) || !st.Until.Equal(t1.Add(30*time.Minute)) || st.Reason != "replacing the disk" {
		t.Fatalf("extended without reason: got %+v, want started=%s reason=%q", st, t0, "replacing the disk")
	}
	got, err := Read(p, t1)
	if err != nil || !got.Started.Equal(t0) || got.Reason != "replacing the disk" {
		t.Fatalf("read after extend: %+v, %v", got, err)
	}
	t2 := t0.Add(25 * time.Minute)
	st, err = Open(p, t2, time.Hour, "longer rebuild")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Started.Equal(t0) || st.Reason != "longer rebuild" {
		t.Fatalf("extended with new reason: %+v", st)
	}
	// an expired window is not extended: a new window starts fresh
	t3 := t0.Add(2 * time.Hour)
	st, err = Open(p, t3, 15*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Started.Equal(t3) || st.Reason != "" {
		t.Fatalf("after expiry: %+v", st)
	}
}

func TestNoticeIsKeptBesideTheWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance")
	if n, err := ReadNotice(path); n != nil || err != nil {
		t.Fatalf("no file: %v %v", n, err)
	}
	want := Notice{ID: "atlas-0123456789ab", To: []string{"public"}, Severity: "notice", Text: "Rebooting"}
	if err := WriteNotice(path, want); err != nil {
		t.Fatal(err)
	}
	if NoticePath(path) != path+".notice" {
		t.Errorf("%s", NoticePath(path))
	}
	n, err := ReadNotice(path)
	if err != nil || n == nil || n.ID != want.ID || n.Text != want.Text || n.To[0] != "public" {
		t.Fatalf("%+v %v", n, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("a notice made a window file")
	}
	os.WriteFile(NoticePath(path), []byte("{"), 0o644)
	if _, err := ReadNotice(path); err == nil {
		t.Error("a broken notice file reads")
	}
	if err := ClearNotice(path); err != nil {
		t.Fatal(err)
	}
	if err := ClearNotice(path); err != nil {
		t.Errorf("clearing twice: %v", err)
	}
	if n, _ := ReadNotice(path); n != nil {
		t.Error("still there")
	}
}

func TestRebootRecordAndBootID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance")
	if r, err := ReadReboot(path); r != nil || err != nil {
		t.Fatalf("no file: %v %v", r, err)
	}
	want := Reboot{BootID: "b1", Complete: "Back", For: 3 * time.Hour, To: []string{"public"}}
	if err := WriteReboot(path, want); err != nil {
		t.Fatal(err)
	}
	r, err := ReadReboot(path)
	if err != nil || r == nil || r.BootID != "b1" || r.For != 3*time.Hour || r.Complete != "Back" || RebootPath(path) != path+".reboot" {
		t.Fatalf("%+v %v", r, err)
	}
	os.WriteFile(RebootPath(path), []byte(`{"complete":"x"}`), 0o644)
	if _, err := ReadReboot(path); err == nil {
		t.Error("a record with no boot id reads")
	}
	if err := ClearReboot(path); err != nil || ClearReboot(path) != nil {
		t.Errorf("clear: %v", err)
	}

	old := BootIDFile
	t.Cleanup(func() { BootIDFile = old })
	BootIDFile = filepath.Join(t.TempDir(), "boot_id")
	if _, err := BootID(); err == nil {
		t.Error("a missing boot id reads")
	}
	os.WriteFile(BootIDFile, []byte("  \n"), 0o644)
	if _, err := BootID(); err == nil {
		t.Error("an empty boot id reads")
	}
	os.WriteFile(BootIDFile, []byte("1b2c-3d\n"), 0o644)
	if id, err := BootID(); err != nil || id != "1b2c-3d" {
		t.Errorf("%q %v", id, err)
	}
}
