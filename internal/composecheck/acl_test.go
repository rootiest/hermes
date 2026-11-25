// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func aclBytes(es ...aclEntry) []byte {
	b := binary.LittleEndian.AppendUint32(nil, aclVersion)
	for _, e := range es {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}

func TestACLEntriesPrivate(t *testing.T) {
	names := map[uint32]string{1000: "rootiest", 1001: "agents", 1002: "mallory"}
	name := func(id uint32) string { return names[id] }
	owner := aclEntry{aclUserObj, 6, 0}
	other0 := aclEntry{aclOther, 0, 0}
	cases := []struct {
		name string
		es   []aclEntry
		ok   bool
		who  string
	}{
		{"reader", []aclEntry{owner, {aclUser, 6, 1001}, {aclGroupObj, 0, 0}, {aclMask, 6, 0}, other0}, true, ""},
		{"owner named too", []aclEntry{owner, {aclUser, 6, 1000}, {aclUser, 6, 1001}, {aclGroupObj, 0, 0}, {aclMask, 6, 0}, other0}, true, ""},
		{"stranger", []aclEntry{owner, {aclUser, 6, 1002}, {aclGroupObj, 0, 0}, {aclMask, 6, 0}, other0}, false, "mallory"},
		{"unknown uid", []aclEntry{owner, {aclUser, 4, 4242}, {aclGroupObj, 0, 0}, {aclMask, 6, 0}, other0}, false, "4242"},
		{"owning group", []aclEntry{owner, {aclUser, 6, 1001}, {aclGroupObj, 4, 0}, {aclMask, 6, 0}, other0}, false, "its group"},
		{"named group", []aclEntry{owner, {aclGroupObj, 0, 0}, {aclGroup, 4, 50}, {aclMask, 4, 0}, other0}, false, "group 50"},
		{"masked out", []aclEntry{owner, {aclUser, 6, 1002}, {aclGroupObj, 6, 0}, {aclMask, 0, 0}, other0}, true, ""},
		{"others", []aclEntry{owner, {aclGroupObj, 0, 0}, {aclMask, 0, 0}, {aclOther, 4, 0}}, false, "others"},
	}
	for _, c := range cases {
		es, err := parseACL(aclBytes(c.es...))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		ok, who := aclEntriesPrivate(es, 1000, []string{"agents"}, name)
		if ok != c.ok || who != c.who {
			t.Errorf("%s: got %v %q, want %v %q", c.name, ok, who, c.ok, c.who)
		}
	}
	if _, err := parseACL([]byte{2, 0, 0, 0, 1}); err == nil {
		t.Error("a short ACL parsed")
	}
	if _, err := parseACL(aclBytes()[:3]); err == nil {
		t.Error("a truncated header parsed")
	}
}

// TestACLPrivateOnDisk sets a real ACL when setfacl and the filesystem allow it: the owner's own uid as the named user.
func TestACLPrivateOnDisk(t *testing.T) {
	if _, err := exec.LookPath("setfacl"); err != nil {
		t.Skip("no setfacl")
	}
	f := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(f, []byte("A=b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	me := lookupUser(uint32(os.Getuid()))
	if out, err := exec.Command("setfacl", "-m", "u:"+me+":rw", f).CombinedOutput(); err != nil {
		t.Skipf("setfacl: %v %s", err, out)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o660 {
		t.Fatalf("mode %o, want the mask to show as 0660", st.Mode().Perm())
	}
	uid := uint32(os.Getuid())
	if ok, who := aclPrivate(f, uid, nil); !ok {
		t.Errorf("the owner's own named entry refused (%s)", who)
	}
	if ok, who := aclPrivate(f, uid+1, []string{me}); !ok {
		t.Errorf("reader %s refused (%s)", me, who)
	}
	if ok, who := aclPrivate(f, uid+1, nil); ok || who != me {
		t.Errorf("not owner, no readers: got %v %q", ok, who)
	}
	plain := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(plain, []byte("A=b\n"), 0o660)
	os.Chmod(plain, 0o660)
	if ok, who := aclPrivate(plain, uid, []string{me}); ok || who != "" {
		t.Errorf("no ACL: got %v %q, want the mode bits to stand", ok, who)
	}
}
