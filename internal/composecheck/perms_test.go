// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const undef = aclUndefinedID

func TestTargetACL(t *testing.T) {
	readers := map[uint32]string{1001: "agents"}
	// What an agent's rename leaves: its file, with the folder's default ACL (agents and rootiest rwx), umask 002.
	agentFile := []aclEntry{{aclUserObj, 6, 0}, {aclUser, 7, 1000}, {aclUser, 7, 1001}, {aclGroupObj, 5, 0}, {aclMask, 6, 0}, {aclOther, 4, 0}}
	cases := []struct {
		name      string
		es        []aclEntry
		mode      os.FileMode
		old       uint32
		env       bool
		wantMode  os.FileMode
		wantACL   []aclEntry
		isPrivate bool
	}{
		{"agent's file", agentFile, 0o664, 1001, false, 0o664,
			[]aclEntry{{aclUserObj, 6, undef}, {aclUser, 6, 1001}, {aclGroupObj, 4, undef}, {aclMask, 6, undef}, {aclOther, 4, undef}}, false},
		{"agent's env file", agentFile, 0o664, 1001, true, 0o660,
			[]aclEntry{{aclUserObj, 6, undef}, {aclUser, 6, 1001}, {aclGroupObj, 0, undef}, {aclMask, 6, undef}, {aclOther, 0, undef}}, true},
		{"no ACL", nil, 0o644, 1001, false, 0o664,
			[]aclEntry{{aclUserObj, 6, undef}, {aclUser, 6, 1001}, {aclGroupObj, 4, undef}, {aclMask, 6, undef}, {aclOther, 4, undef}}, false},
		{"group gets no more than others", nil, 0o670, 1001, false, 0o660,
			[]aclEntry{{aclUserObj, 6, undef}, {aclUser, 6, 1001}, {aclGroupObj, 0, undef}, {aclMask, 6, undef}, {aclOther, 0, undef}}, false},
		{"setuid dropped", nil, 0o4755, 1001, false, 0o775,
			[]aclEntry{{aclUserObj, 7, undef}, {aclUser, 7, 1001}, {aclGroupObj, 5, undef}, {aclMask, 7, undef}, {aclOther, 5, undef}}, false},
		{"owner's env, in place", nil, 0o644, 1000, true, 0o600, nil, true},
		{"owner's env, a stranger named", []aclEntry{{aclUserObj, 6, 0}, {aclUser, 6, 1001}, {aclUser, 4, 1002}, {aclGroupObj, 4, 0}, {aclGroup, 4, 50}, {aclMask, 6, 0}, {aclOther, 0, 0}},
			0o660, 1000, true, 0o660, []aclEntry{{aclUserObj, 6, undef}, {aclUser, 6, 1001}, {aclGroupObj, 0, undef}, {aclMask, 6, undef}, {aclOther, 0, undef}}, true},
		{"masked rights stay masked", []aclEntry{{aclUserObj, 6, 0}, {aclUser, 7, 1002}, {aclGroupObj, 0, 0}, {aclMask, 4, 0}, {aclOther, 0, 0}}, 0o640, 1001, false, 0o660,
			[]aclEntry{{aclUserObj, 6, undef}, {aclUser, 6, 1001}, {aclUser, 4, 1002}, {aclGroupObj, 0, undef}, {aclMask, 6, undef}, {aclOther, 0, undef}}, false},
	}
	for _, c := range cases {
		mode, acl := targetACL(c.es, c.mode, c.old, 1000, c.env, readers)
		if mode != c.wantMode || !slices.Equal(acl, c.wantACL) {
			t.Errorf("%s: got %04o %v, want %04o %v", c.name, mode, acl, c.wantMode, c.wantACL)
		}
		if c.env {
			es := acl
			if es == nil {
				es = []aclEntry{{aclUserObj, uint16(mode>>6) & 7, 0}, {aclGroupObj, uint16(mode>>3) & 7, 0}, {aclOther, uint16(mode) & 7, 0}}
			}
			if ok, who := aclEntriesPrivate(es, 1000, []string{"agents"}, func(id uint32) string { return readers[id] }); ok != c.isPrivate {
				t.Errorf("%s: K2 would say private=%v (%s)", c.name, ok, who)
			}
		}
	}
	if got, err := parseACL(encodeACL(agentFile)); err != nil || !slices.Equal(got, agentFile) {
		t.Errorf("encodeACL does not round-trip: %v %v", got, err)
	}
}

// aclWorks says whether the file system under dir keeps POSIX ACLs.
func aclWorks(t *testing.T, dir string) bool {
	p := filepath.Join(dir, ".probe")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(p)
	uid := uint32(os.Getuid())
	acl := encodeACL([]aclEntry{{aclUserObj, 6, undef}, {aclUser, 6, uid}, {aclGroupObj, 0, undef}, {aclMask, 6, undef}, {aclOther, 0, undef}})
	return unix.Setxattr(p, "system.posix_acl_access", acl, 0) == nil
}

func inode(t *testing.T, p string) uint64 {
	st, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Ino
}

func TestFixPerms(t *testing.T) {
	root := t.TempDir()
	if !aclWorks(t, root) {
		t.Skip("no POSIX ACLs on the test's temporary folder")
	}
	me := uint32(os.Getuid())
	outside := filepath.Join(t.TempDir(), "secret")
	mtime := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	files := map[string]os.FileMode{
		"app/.env": 0o644, "app/compose.yaml": 0o644, "app/.bak/.env.20261130080000": 0o644, "app/config/nested.env": 0o644,
		"app/.env.example": 0o644, "app/run.sh": 0o4755, "app/.git/HEAD": 0o644, "app/linked": 0o644, "app/secrets/pw": 0o600,
	}
	for p, m := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("content of "+p), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(full, m); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(full, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(root, "app/secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "app/linked"), filepath.Join(root, "app/linked2")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("not ours"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "app/escape")); err != nil {
		t.Fatal(err)
	}

	// The test cannot own files as two accounts: Owner is someone else, the test's own account is the reader whose entries are handed back, and
	// the chown only records what it was asked.
	var chowned []string
	o := PermsOptions{Root: root, Owner: 4242, Readers: map[uint32]string{me: "agents"}, DryRun: true, assumeChowned: true,
		Chown: func(rels []string) error { chowned = append(chowned, rels...); return nil }}
	inodes := map[string]uint64{}
	for p := range files {
		inodes[p] = inode(t, filepath.Join(root, p))
	}
	got, err := FixPerms(o)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, c := range got {
		paths = append(paths, c.Path+" "+c.Kind+" "+c.Action)
	}
	want := []string{
		"app dir reowned", "app/.bak dir reowned", "app/.bak/.env.20261130080000 file reowned", "app/.env file reowned",
		"app/.env.example file reowned", "app/.git dir reowned", "app/.git/HEAD file reowned", "app/compose.yaml file reowned",
		"app/config dir reowned", "app/config/nested.env file reowned", "app/escape symlink reowned", "app/linked file reowned",
		"app/linked2 file reowned", "app/run.sh file reowned", "app/secrets dir reowned", "app/secrets/pw file reowned",
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("dry run:\n got %v\nwant %v", paths, want)
	}
	if len(chowned) != 0 {
		t.Fatalf("a dry run chowned %v", chowned)
	}
	if st, _ := os.Stat(filepath.Join(root, "app/.env")); st.Mode().Perm() != 0o644 {
		t.Fatal("a dry run changed a mode")
	}

	o.DryRun = false
	got, err = FixPerms(o)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) || slices.ContainsFunc(got, func(c PermsChange) bool { return c.Action != "reowned" }) {
		t.Fatalf("got %+v", got)
	}
	slices.Sort(chowned)
	var wantChown []string
	for _, w := range want {
		wantChown = append(wantChown, strings.Fields(w)[0])
	}
	if !slices.Equal(chowned, wantChown) {
		t.Errorf("chowned %v, want %v", chowned, wantChown)
	}
	modes := map[string]os.FileMode{
		"app/.env": 0o660, "app/.bak/.env.20261130080000": 0o660, "app/compose.yaml": 0o664, "app/.env.example": 0o664,
		"app/config/nested.env": 0o664, "app/run.sh": 0o775, "app/.git/HEAD": 0o664, "app/linked": 0o664, "app/secrets/pw": 0o660,
		"app": 0o775, "app/secrets": 0o770,
	}
	for p, m := range modes {
		full := filepath.Join(root, p)
		st, err := os.Lstat(full)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid) != m {
			t.Errorf("%s: mode %v, want %04o", p, st.Mode(), m)
		}
		if st.IsDir() {
			continue
		}
		if b, _ := os.ReadFile(full); string(b) != "content of "+p {
			t.Errorf("%s: content %q", p, b)
		}
		if !st.ModTime().Equal(mtime) {
			t.Errorf("%s: mtime %v, want %v", p, st.ModTime(), mtime)
		}
		if inode(t, full) != inodes[p] {
			t.Errorf("%s: replaced, not changed in place", p)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "not ours" {
		t.Error("the symlink's target was changed")
	}
	if st, _ := os.Stat(outside); st.Mode().Perm() != 0o644 {
		t.Error("the symlink's target mode changed")
	}

	// A failed chown changes nothing and is an error.
	if err := os.Chmod(filepath.Join(root, "app/compose.yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	o.Chown = func([]string) error { return errors.New("no docker") }
	got, err = FixPerms(o)
	if err == nil || slices.ContainsFunc(got, func(c PermsChange) bool { return c.Action != "skipped" }) {
		t.Errorf("a failed chown: %+v %v", got, err)
	}
	if st, _ := os.Stat(filepath.Join(root, "app/compose.yaml")); st.Mode().Perm() != 0o644 {
		t.Error("a failed chown still changed a mode")
	}

	// Outside the root is refused.
	if _, err := FixPerms(PermsOptions{Root: root, Owner: 4242, Paths: []string{"../x"}}); err == nil {
		t.Error("a path outside the root was accepted")
	}
}

func TestFixPermsTightensOwnersEnv(t *testing.T) {
	root := t.TempDir()
	env := filepath.Join(root, "app/.env")
	if err := os.MkdirAll(filepath.Dir(env), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app/compose.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	before := inode(t, env)
	got, err := FixPerms(PermsOptions{Root: root, Owner: uint32(os.Getuid()), Paths: []string{"app"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "app/.env" || got[0].Action != "tightened" || got[0].OldMode != "0644" || got[0].NewMode != "0600" {
		t.Fatalf("got %+v", got)
	}
	st, _ := os.Stat(env)
	if st.Mode().Perm() != 0o600 || inode(t, env) != before {
		t.Errorf("mode %04o, same inode %v", st.Mode().Perm(), inode(t, env) == before)
	}
	// Run again: nothing to do.
	if got, err := FixPerms(PermsOptions{Root: root, Owner: uint32(os.Getuid()), Paths: []string{"app/.env"}}); err != nil || len(got) != 0 {
		t.Errorf("second run: %+v %v", got, err)
	}
}
