// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package state

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

// fds makes a directory like /proc/self/fd: each entry a symlink named by its number to what the descriptor points at.
func fds(t *testing.T, targets ...string) string {
	t.Helper()
	d := t.TempDir()
	for i, tg := range targets {
		if err := os.Symlink(tg, filepath.Join(d, string(rune('3'+i)))); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestLostNamesTheDatabaseFilesThatAreOpenButGone(t *testing.T) {
	db := t.TempDir()
	path := filepath.Join(db, "state.db")
	real, _ := filepath.EvalSymlinks(db)
	got, err := Lost(fds(t,
		real+"/state.db",               // open and on disk: fine
		real+"/state.db-wal (deleted)", // the WAL, twice (connections share it)
		real+"/state.db-wal (deleted)",
		real+"/state.db-shm (deleted)",
		real+"/other.db-wal (deleted)",     // another database's: not ours to judge
		real+"/sub/state.db-wal (deleted)", // the same name in another directory
		"/dev/null", "socket:[1234]", "anon_inode:[eventpoll]",
	), path)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"state.db-shm", "state.db-wal"}; !reflect.DeepEqual(got, want) {
		t.Errorf("lost: %v, want %v", got, want)
	}
	if got, _ := Lost(fds(t, real+"/state.db", real+"/state.db-wal", real+"/state.db-shm"), path); len(got) != 0 {
		t.Errorf("files that are all there: %v", got)
	}
	if _, err := Lost(filepath.Join(db, "nope"), path); err == nil {
		t.Error("a directory that cannot be read is an error, not an all clear")
	}
}

// The real /proc: a file this process holds open and then loses is found, with the suffix the kernel gives it.
func TestLostSeesARealDeletedFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc")
	}
	db := t.TempDir()
	path := filepath.Join(db, "state.db")
	f, err := os.Create(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, _ := Lost("/proc/self/fd", path); len(got) != 0 {
		t.Fatalf("before: %v", got)
	}
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if got, err := Lost("/proc/self/fd", path); err != nil || !reflect.DeepEqual(got, []string{"state.db-wal"}) {
		t.Errorf("after: %v %v", got, err)
	}
}

func TestTheWatchdogSaysSoOnceAndStops(t *testing.T) {
	db := t.TempDir()
	path := filepath.Join(db, "state.db")
	real, _ := filepath.EvalSymlinks(db)
	dir := fds(t, real+"/state.db")
	var (
		mu    sync.Mutex
		saved [][]string
	)
	w := &Watchdog{Path: path, FdDir: dir, Every: 5 * time.Millisecond, OnLost: func(f []string) { mu.Lock(); saved = append(saved, f); mu.Unlock() }}
	got := func() [][]string { mu.Lock(); defer mu.Unlock(); return append([][]string(nil), saved...) }
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	time.Sleep(40 * time.Millisecond)
	if calls := got(); len(calls) != 0 {
		t.Fatalf("nothing is lost yet: %v", calls)
	}
	if err := os.Symlink(real+"/state.db-wal (deleted)", filepath.Join(dir, "9")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("it did not stop once it found it")
	}
	if calls := got(); len(calls) != 1 || !reflect.DeepEqual(calls[0], []string{"state.db-wal"}) {
		t.Errorf("told once: %v", calls)
	}
}

func TestTheWatchdogStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := &Watchdog{Path: filepath.Join(t.TempDir(), "state.db"), FdDir: t.TempDir(), Every: time.Hour, OnLost: func([]string) { t.Error("nothing lost") }}
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("still running")
	}
}
