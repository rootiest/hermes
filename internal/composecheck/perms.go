// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// aclUndefinedID is the id of the entries that name no one (the owner, the owning group, the mask, others).
const aclUndefinedID = 0xffffffff

// permsRounds bounds how often FixPerms walks again: a folder a reader owned and the owner could not read is listed once it is the owner's.
const permsRounds = 8

// PermsOptions say what FixPerms looks at and for whom.
type PermsOptions struct {
	Root string // the stacks folder (~/docker); nothing outside it is touched
	// Paths are files or folders to fix, relative to Root. Empty means all of Root.
	Paths []string
	// Owner is the account entries are handed back to: the one running this (Hermes's).
	Owner uint32
	// Readers are the accounts whose entries are handed back, and who keep their rights on env files: the host's secret_readers.
	Readers map[uint32]string
	// Chown hands the entries (relative to Root) to the owner and its group without following a symlink, as root: Hermes's helper container.
	// The owner cannot do it itself.
	Chown  func(rels []string) error
	DryRun bool

	assumeChowned bool // tests: Chown cannot change owners there, so take its word
}

// PermsChange is one entry FixPerms changed, would change, or could not.
type PermsChange struct {
	Path    string `json:"path"`           // relative to the stacks folder
	Kind    string `json:"kind"`           // file, dir or symlink
	Action  string `json:"action"`         // reowned, tightened, or skipped
	From    string `json:"from,omitempty"` // the account that owned it (reowned)
	OldMode string `json:"old_mode,omitempty"`
	NewMode string `json:"new_mode,omitempty"` // as ls shows the bits: the group bits are the ACL's mask when there is one
	Reason  string `json:"reason,omitempty"`   // why it was skipped
}

// FixPerms hands entries under the stacks folder back to the owner after another account (the agents user, one of the host's secret_readers)
// created or replaced them: an edit by a temporary file and a rename leaves the file that account's, with its umask's mode. Files, folders and
// symlinks a reader owns are chowned to the owner as root (o.Chown), in place, so inodes and bind mounts stay as they are; then, as the owner,
// each gets back the rights every account had (the old owner as a named ACL entry) and never more: the owning group, now the owner's, gets only
// what others had, and setuid is dropped. An env file in a project's folder or its .bak/ (rule K2) is also made private, the owner and the
// readers only; the owner's own env files there are tightened too.
//
// Symlinks are never followed and nothing outside Root is reached (an os.Root). A folder the owner could not read is looked into once it is
// the owner's. Changes come back in path order.
func FixPerms(o PermsOptions) ([]PermsChange, error) {
	r, err := os.OpenRoot(o.Root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	paths := o.Paths
	if len(paths) == 0 {
		paths = []string{"."}
	}
	var starts []string
	var errs []error
	for _, p := range paths {
		p = path.Clean(filepath.ToSlash(p))
		if p == ".." || strings.HasPrefix(p, "../") || path.IsAbs(p) {
			errs = append(errs, fmt.Errorf("%s is outside %s", p, o.Root))
			continue
		}
		starts = append(starts, p)
	}
	f := &permsFixer{o: o, r: r, done: map[string]bool{}}
	for round := 0; round < permsRounds; round++ {
		f.found = nil
		for _, p := range starts {
			if err := f.visit(p); err != nil && round == 0 {
				errs = append(errs, err)
			}
		}
		if len(f.found) == 0 || o.DryRun {
			break
		}
		if err := f.reown(); err != nil {
			errs = append(errs, err)
			break
		}
	}
	slices.SortStableFunc(f.out, func(a, b PermsChange) int { return strings.Compare(a.Path, b.Path) })
	return f.out, errors.Join(errs...)
}

type permsFixer struct {
	o     PermsOptions
	r     *os.Root
	out   []PermsChange
	done  map[string]bool // paths already handled (or skipped): one change each
	found []found         // a reader's entries this round
}

// found is a reader's entry, as it was before the chown.
type found struct {
	rel  string
	st   unix.Stat_t
	acl  []aclEntry
	kind string
}

// visit looks at rel and, for a folder, everything under it.
func (f *permsFixer) visit(rel string) error {
	var st unix.Stat_t
	if err := f.lstat(rel, &st); err != nil {
		return err
	}
	f.entry(rel, &st)
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		return f.walk(rel)
	}
	return nil
}

func (f *permsFixer) walk(rel string) error {
	h, err := f.r.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil // a container's data, or a reader's folder the owner cannot read yet: the next round
		}
		return err
	}
	entries, err := h.ReadDir(-1)
	h.Close()
	if err != nil && !errors.Is(err, fs.ErrPermission) {
		return err
	}
	var errs []error
	for _, e := range entries {
		child := path.Join(rel, e.Name())
		var st unix.Stat_t
		if err := f.lstat(child, &st); err != nil {
			continue // gone meanwhile, or a folder the owner cannot search
		}
		f.entry(child, &st)
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			if err := f.walk(child); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// lstat stats rel without following a final symlink, through the root (so no earlier component leaves it).
func (f *permsFixer) lstat(rel string, st *unix.Stat_t) error {
	fi, err := f.r.Lstat(rel)
	if err != nil {
		return err
	}
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: no stat", rel)
	}
	*st = unix.Stat_t{Dev: sys.Dev, Ino: sys.Ino, Nlink: sys.Nlink, Mode: sys.Mode, Uid: sys.Uid, Gid: sys.Gid, Size: sys.Size}
	return nil
}

func kindOf(mode uint32) string {
	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		return "file"
	case unix.S_IFDIR:
		return "dir"
	case unix.S_IFLNK:
		return "symlink"
	}
	return ""
}

// entry sorts one entry: a reader's is found (to be chowned), the owner's env file is tightened, anything else is left.
func (f *permsFixer) entry(rel string, st *unix.Stat_t) {
	kind := kindOf(st.Mode)
	if kind == "" || rel == "." || f.done[rel] {
		return
	}
	switch {
	case st.Uid == f.o.Owner:
		if kind == "file" && isProjectEnv(rel) {
			f.done[rel] = true
			f.tighten(rel, st)
		}
	case f.o.Readers[st.Uid] != "":
		f.done[rel] = true
		var acl []aclEntry
		if kind != "symlink" {
			fd, err := f.openPath(rel)
			if err != nil {
				f.skip(rel, kind, st, "%v", unwrapPath(err))
				return
			}
			acl, err = readACL(fd)
			unix.Close(fd)
			if err != nil {
				f.skip(rel, kind, st, "%v", err)
				return
			}
		}
		if f.o.DryRun {
			mode, _ := f.target(kind, rel, st, acl)
			f.out = append(f.out, PermsChange{Path: rel, Kind: kind, Action: "reowned", From: f.o.Readers[st.Uid], OldMode: oldMode(kind, st), NewMode: newMode(kind, mode)})
			return
		}
		f.found = append(f.found, found{rel: rel, st: *st, acl: acl, kind: kind})
	}
}

// openPath opens rel as an O_PATH descriptor (no rights on the entry needed; a symlink is not followed), for its xattrs and mode through /proc.
func (f *permsFixer) openPath(rel string) (int, error) {
	dir, name := path.Split(rel)
	parent := f.r
	if dir = strings.TrimSuffix(dir, "/"); dir != "" {
		sub, err := f.r.OpenRoot(dir)
		if err != nil {
			return -1, err
		}
		defer sub.Close()
		parent = sub
	}
	h, err := parent.Open(".")
	if err != nil {
		return -1, err
	}
	defer h.Close()
	return unix.Openat(int(h.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// target is the mode and ACL a reader's entry gets once the owner owns it.
func (f *permsFixer) target(kind, rel string, st *unix.Stat_t, acl []aclEntry) (os.FileMode, []aclEntry) {
	if kind == "symlink" {
		return 0, nil
	}
	mode, want := targetACL(acl, fileMode(st.Mode), st.Uid, f.o.Owner, kind == "file" && isProjectEnv(rel), f.o.Readers)
	if kind == "dir" {
		mode |= fileMode(st.Mode) & (os.ModeSetgid | os.ModeSticky) // a folder keeps setgid (its group for new files) and sticky
	}
	return mode, want
}

// reown chowns this round's entries as root, then gives each its mode and ACL as the owner.
func (f *permsFixer) reown() error {
	var rels []string
	for _, e := range f.found {
		rels = append(rels, e.rel)
	}
	if f.o.Chown == nil {
		return errors.New("no way to chown (Hermes's helper container)")
	}
	if err := f.o.Chown(rels); err != nil {
		for _, e := range f.found {
			f.skip(e.rel, e.kind, &e.st, "the chown failed")
		}
		return err
	}
	for _, e := range f.found {
		mode, want := f.target(e.kind, e.rel, &e.st, e.acl)
		c := PermsChange{Path: e.rel, Kind: e.kind, Action: "reowned", From: f.o.Readers[e.st.Uid], OldMode: oldMode(e.kind, &e.st), NewMode: newMode(e.kind, mode)}
		var now unix.Stat_t
		err := f.lstat(e.rel, &now)
		switch {
		case err != nil:
		case now.Ino != e.st.Ino || now.Dev != e.st.Dev:
			err = errors.New("it was replaced meanwhile; run the fix again")
		case now.Uid != f.o.Owner && !f.o.assumeChowned:
			err = fmt.Errorf("still owned by uid %d after the chown", now.Uid)
		case e.kind != "symlink":
			var fd int
			if fd, err = f.openPath(e.rel); err == nil {
				var st unix.Stat_t
				if err = unix.Fstat(fd, &st); err == nil && (st.Ino != e.st.Ino || st.Dev != e.st.Dev) {
					err = errors.New("it was replaced meanwhile; run the fix again")
				}
				if err == nil {
					err = applyACL(fd, mode, want)
				}
				unix.Close(fd)
			}
		}
		if err != nil {
			f.skip(e.rel, e.kind, &e.st, "%v", unwrapPath(err))
			continue
		}
		f.out = append(f.out, c)
	}
	return nil
}

// tighten makes the owner's env file private in place: the owner, and the readers that had a right, only.
func (f *permsFixer) tighten(rel string, st *unix.Stat_t) {
	fd, err := f.openPath(rel)
	if err != nil {
		f.skip(rel, "file", st, "%v", unwrapPath(err))
		return
	}
	defer unix.Close(fd)
	var cur unix.Stat_t
	if unix.Fstat(fd, &cur) != nil || cur.Ino != st.Ino || cur.Dev != st.Dev || cur.Uid != f.o.Owner {
		return // replaced since it was listed: the next run sees the new one
	}
	es, err := readACL(fd)
	if err != nil {
		f.skip(rel, "file", st, "%v", err)
		return
	}
	mode, want := targetACL(es, fileMode(cur.Mode), cur.Uid, f.o.Owner, true, f.o.Readers)
	if mode == fileMode(cur.Mode) && slices.Equal(want, normalACL(es)) {
		return
	}
	c := PermsChange{Path: rel, Kind: "file", Action: "tightened", OldMode: modeString(fileMode(cur.Mode)), NewMode: modeString(mode)}
	if !f.o.DryRun {
		if err := applyACL(fd, mode, want); err != nil {
			f.skip(rel, "file", st, "%v", err)
			return
		}
	}
	f.out = append(f.out, c)
}

func (f *permsFixer) skip(rel, kind string, st *unix.Stat_t, format string, a ...any) {
	f.out = append(f.out, PermsChange{Path: rel, Kind: kind, Action: "skipped", OldMode: oldMode(kind, st), Reason: fmt.Sprintf(format, a...)})
}

func oldMode(kind string, st *unix.Stat_t) string {
	if kind == "symlink" {
		return ""
	}
	return modeString(fileMode(st.Mode))
}

func newMode(kind string, m os.FileMode) string {
	if kind == "symlink" {
		return ""
	}
	return modeString(m)
}

// isProjectEnv says whether rel (relative to the stacks folder) is an env file rule K2 judges: in a project's folder or its .bak/.
func isProjectEnv(rel string) bool {
	parts := strings.Split(rel, "/")
	n := parts[len(parts)-1]
	if !isEnvFile(n) || strings.HasSuffix(n, ".env.example") || strings.HasSuffix(n, ".example.env") {
		return false
	}
	return len(parts) == 2 || (len(parts) == 3 && parts[1] == ".bak")
}

// procPath names an O_PATH descriptor's file for the calls that take a path (xattrs, chmod): it reaches that very inode.
func procPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// readACL reads the access ACL of fd's file; nil when it has none (the mode bits are the truth).
func readACL(fd int) ([]aclEntry, error) {
	buf := make([]byte, 4096)
	n, err := unix.Getxattr(procPath(fd), "system.posix_acl_access", buf)
	switch {
	case errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading its ACL: %v", err)
	}
	es, err := parseACL(buf[:n])
	if err != nil {
		return nil, fmt.Errorf("reading its ACL: %v", err)
	}
	return es, nil
}

// applyACL sets the mode and access ACL of fd's file; a nil ACL removes it, so the mode alone stands.
func applyACL(fd int, mode os.FileMode, acl []aclEntry) error {
	p := procPath(fd)
	if acl == nil {
		if err := unix.Removexattr(p, "system.posix_acl_access"); err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EOPNOTSUPP) {
			return fmt.Errorf("removing its ACL: %v", err)
		}
	} else if err := unix.Setxattr(p, "system.posix_acl_access", encodeACL(acl), 0); err != nil {
		return fmt.Errorf("setting its ACL: %v", err)
	}
	// The ACL sets the mode bits too; setting them again (the group bits are the mask) also drops setuid.
	if err := unix.Chmod(p, uint32(mode.Perm())|unixSpecial(mode)); err != nil {
		return fmt.Errorf("setting its mode: %v", err)
	}
	return nil
}

// unixSpecial is the setgid and sticky bits of m as chmod takes them (setuid is never kept).
func unixSpecial(m os.FileMode) uint32 {
	var b uint32
	if m&os.ModeSetgid != 0 {
		b |= unix.S_ISGID
	}
	if m&os.ModeSticky != 0 {
		b |= unix.S_ISVTX
	}
	return b
}

// targetACL is the mode and ACL an entry should have once newOwner owns it (oldOwner owned it; they are the same when tightening in place). es
// is its ACL (nil: none) and mode its mode bits. Effective rights are kept (each entry masked by the old mask, and the new mask is their union),
// the old owner keeps its rights as a named entry, newOwner's named entry goes (it is the owner), and the owning group, which is now newOwner's,
// gets no more than others had. env keeps only the owner and readers. The ACL is nil when the mode bits say it all. Only permission bits come
// back: the caller adds a folder's setgid and sticky.
func targetACL(es []aclEntry, mode os.FileMode, oldOwner, newOwner uint32, env bool, readers map[uint32]string) (os.FileMode, []aclEntry) {
	if es == nil {
		es = []aclEntry{{aclUserObj, uint16(mode>>6) & 7, 0}, {aclGroupObj, uint16(mode>>3) & 7, 0}, {aclOther, uint16(mode) & 7, 0}}
	}
	mask := uint16(7)
	for _, e := range es {
		if e.tag == aclMask {
			mask = e.perm
		}
	}
	var user, group, other uint16
	users, groups := map[uint32]uint16{}, map[uint32]uint16{}
	for _, e := range es {
		switch e.tag {
		case aclUserObj:
			user = e.perm & 7
		case aclUser:
			users[e.id] |= e.perm & mask & 7
		case aclGroupObj:
			group = e.perm & mask & 7
		case aclGroup:
			groups[e.id] |= e.perm & mask & 7
		case aclOther:
			other = e.perm & 7
		}
	}
	if oldOwner != newOwner {
		users[oldOwner] |= user
		group &= other
	}
	delete(users, newOwner)
	if env {
		group, other, groups = 0, 0, nil
		for id := range users {
			if readers[id] == "" {
				delete(users, id)
			}
		}
	}
	var out []aclEntry
	union := group
	out = append(out, aclEntry{aclUserObj, user, aclUndefinedID})
	for _, id := range sortedIDs(users) {
		if users[id] != 0 {
			out = append(out, aclEntry{aclUser, users[id], id})
			union |= users[id]
		}
	}
	out = append(out, aclEntry{aclGroupObj, group, aclUndefinedID})
	for _, id := range sortedIDs(groups) {
		if groups[id] != 0 {
			out = append(out, aclEntry{aclGroup, groups[id], id})
			union |= groups[id]
		}
	}
	if len(out) == 2 { // no named entries: the mode bits say it all
		return os.FileMode(user)<<6 | os.FileMode(group)<<3 | os.FileMode(other), nil
	}
	out = append(out, aclEntry{aclMask, union, aclUndefinedID}, aclEntry{aclOther, other, aclUndefinedID})
	return os.FileMode(user)<<6 | os.FileMode(union)<<3 | os.FileMode(other), out
}

// normalACL is es as targetACL writes it (ids of unnamed entries undefined), for comparing; nil stays nil.
func normalACL(es []aclEntry) []aclEntry {
	if es == nil {
		return nil
	}
	out := make([]aclEntry, len(es))
	for i, e := range es {
		if e.tag != aclUser && e.tag != aclGroup {
			e.id = aclUndefinedID
		}
		out[i] = e
	}
	return out
}

func sortedIDs(m map[uint32]uint16) []uint32 {
	ids := make([]uint32, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// encodeACL is the kernel's xattr form of es (parseACL's reverse).
func encodeACL(es []aclEntry) []byte {
	b := binary.LittleEndian.AppendUint32(nil, aclVersion)
	for _, e := range es {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}

// fileMode is the permission bits of a stat mode, with setuid, setgid and sticky as os.FileMode has them.
func fileMode(m uint32) os.FileMode {
	fm := os.FileMode(m & 0o777)
	if m&unix.S_ISUID != 0 {
		fm |= os.ModeSetuid
	}
	if m&unix.S_ISGID != 0 {
		fm |= os.ModeSetgid
	}
	if m&unix.S_ISVTX != 0 {
		fm |= os.ModeSticky
	}
	return fm
}

// modeString is the mode in octal as ls -n would give it: 0600, 2775 with setgid.
func modeString(m os.FileMode) string {
	v := uint32(m.Perm())
	if m&os.ModeSetuid != 0 {
		v |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		v |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		v |= 0o1000
	}
	return fmt.Sprintf("%04o", v)
}

func unwrapPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
