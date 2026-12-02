// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// PermsMaxSize is the largest file FixPerms copies to take it back: the files an edit replaces are configuration, not data.
const PermsMaxSize = 64 << 20

// aclUndefinedID is the id of the entries that name no one (the owner, the owning group, the mask, others).
const aclUndefinedID = 0xffffffff

// PermsOptions say what FixPerms looks at and for whom.
type PermsOptions struct {
	Root string // the stacks folder (~/docker); nothing outside it is touched
	// Paths are files or folders to fix, relative to Root. Empty means all of Root.
	Paths []string
	// Owner is the account files are taken back to: the one running this (Hermes's).
	Owner uint32
	// Readers are the accounts whose files are taken back, and who keep their rights on env files: the host's secret_readers.
	Readers map[uint32]string
	DryRun  bool
}

// PermsChange is one file FixPerms changed, would change, or could not.
type PermsChange struct {
	Path    string `json:"path"`           // relative to the stacks folder
	Action  string `json:"action"`         // reowned, tightened, or skipped
	From    string `json:"from,omitempty"` // the account that owned it (reowned)
	OldMode string `json:"old_mode"`       // as ls shows the bits: the group bits are the ACL's mask when there is one
	NewMode string `json:"new_mode,omitempty"`
	Reason  string `json:"reason,omitempty"` // why it was skipped
}

// FixPerms puts files under the stacks folder back to the owner after another account (the agents user, one of the host's secret_readers)
// replaced them, which an edit by a temporary file and a rename does: the file is then that account's, with its umask's mode. The owner cannot
// chown or chmod a file it does not own, so it copies the file to a new one in the same folder and renames that over it. The copy keeps the
// content, the times, the rights of every account that had any (the old owner as a named ACL entry), and never gives anyone more than they had:
// the owning group gets only what others already had, and setuid, setgid and sticky bits are dropped. An env file in a project's folder or its
// .bak/ (rule K2) is also made private: the owner and the readers only. The owner's own env files there are tightened in place.
//
// Only regular files with one link and at most PermsMaxSize are copied; symlinks are never followed, nothing outside Root is reached (an
// os.Root), and .git folders are left alone. A file that changes while it is copied is left as it is. Changes come back in path order.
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
	f := &permsFixer{o: o}
	var errs []error
	for _, p := range paths {
		p = path.Clean(filepath.ToSlash(p))
		if p == ".." || strings.HasPrefix(p, "../") || path.IsAbs(p) {
			errs = append(errs, fmt.Errorf("%s is outside %s", p, o.Root))
			continue
		}
		dir, name := path.Split(p)
		dir = cmp.Or(strings.TrimSuffix(dir, "/"), ".")
		if p == "." {
			dir, name = "", "."
		}
		if err := f.visit(r, dir, name); err != nil {
			errs = append(errs, err)
		}
	}
	slices.SortStableFunc(f.out, func(a, b PermsChange) int { return strings.Compare(a.Path, b.Path) })
	return f.out, errors.Join(errs...)
}

type permsFixer struct {
	o   PermsOptions
	out []PermsChange
}

// visit fixes name in the folder dir (relative to the root), recursing into folders.
func (f *permsFixer) visit(r *os.Root, dir, name string) error {
	parent := r
	if dir != "" && dir != "." {
		sub, err := r.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer sub.Close()
		parent = sub
	}
	rel := path.Join(dir, name)
	st, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	switch {
	case st.IsDir():
		return f.walk(parent, name, rel)
	case st.Mode().IsRegular():
		f.file(parent, name, rel, st)
	}
	return nil // a symlink, a socket, a device: not ours to change
}

// walk fixes every file under the folder name of parent. A folder that cannot be read (a container's data) is skipped.
func (f *permsFixer) walk(parent *os.Root, name, rel string) error {
	d, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer d.Close()
	h, err := d.Open(".")
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil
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
		n, child := e.Name(), path.Join(rel, e.Name())
		switch {
		case e.IsDir() && n == ".git":
		case e.IsDir():
			if err := f.walk(d, n, child); err != nil && !errors.Is(err, fs.ErrPermission) {
				errs = append(errs, err)
			}
		case e.Type().IsRegular():
			if st, err := d.Lstat(n); err == nil && st.Mode().IsRegular() {
				f.file(d, n, child, st)
			}
		}
	}
	return errors.Join(errs...)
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

func (f *permsFixer) skip(rel string, mode os.FileMode, format string, a ...any) {
	f.out = append(f.out, PermsChange{Path: rel, Action: "skipped", OldMode: modeString(mode), Reason: fmt.Sprintf(format, a...)})
}

// file fixes one regular file, st being its Lstat.
func (f *permsFixer) file(dir *os.Root, name, rel string, st os.FileInfo) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	env := isProjectEnv(rel)
	switch {
	case sys.Uid == f.o.Owner:
		if env {
			f.tighten(dir, name, rel, sys)
		}
	case f.o.Readers[sys.Uid] != "":
		f.reown(dir, name, rel, sys, env)
	}
}

// tighten makes the owner's env file private in place: the owner, and the readers that had a right, only.
func (f *permsFixer) tighten(dir *os.Root, name, rel string, sys *syscall.Stat_t) {
	h, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		f.skip(rel, fileMode(sys.Mode), "%v", unwrapPath(err))
		return
	}
	defer h.Close()
	fd := int(h.Fd())
	cur, ok := sameFile(fd, sys)
	if !ok {
		return // replaced since it was listed: the next run sees the new one
	}
	es, err := readACL(fd)
	if err != nil {
		f.skip(rel, fileMode(cur.Mode), "%v", err)
		return
	}
	mode, want := targetACL(es, fileMode(cur.Mode), cur.Uid, f.o.Owner, true, f.o.Readers)
	if mode == fileMode(cur.Mode)&0o777 && slices.Equal(want, normalACL(es)) {
		return
	}
	c := PermsChange{Path: rel, Action: "tightened", OldMode: modeString(fileMode(cur.Mode)), NewMode: modeString(mode)}
	if !f.o.DryRun {
		if err := applyACL(fd, mode, want); err != nil {
			f.skip(rel, fileMode(cur.Mode), "%v", err)
			return
		}
	}
	f.out = append(f.out, c)
}

// reown replaces a reader's file with the owner's copy of it.
func (f *permsFixer) reown(dir *os.Root, name, rel string, sys *syscall.Stat_t, env bool) {
	old := fileMode(sys.Mode)
	switch {
	case sys.Nlink > 1:
		f.skip(rel, old, "%d hard links (a copy would split them)", sys.Nlink)
		return
	case sys.Size > PermsMaxSize:
		f.skip(rel, old, "%d MiB, larger than the %d MiB a fix copies", sys.Size>>20, PermsMaxSize>>20)
		return
	}
	src, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		f.skip(rel, old, "%v", unwrapPath(err))
		return
	}
	defer src.Close()
	cur, ok := sameFile(int(src.Fd()), sys)
	if !ok || cur.Nlink > 1 {
		return
	}
	es, err := readACL(int(src.Fd()))
	if err != nil {
		f.skip(rel, old, "%v", err)
		return
	}
	mode, want := targetACL(es, old, cur.Uid, f.o.Owner, env, f.o.Readers)
	c := PermsChange{Path: rel, Action: "reowned", From: f.o.Readers[cur.Uid], OldMode: modeString(old), NewMode: modeString(mode)}
	if f.o.DryRun {
		f.out = append(f.out, c)
		return
	}
	if err := copyOver(dir, name, src, cur, mode, want); err != nil {
		f.skip(rel, old, "%v", err)
		return
	}
	f.out = append(f.out, c)
}

// copyOver writes src's content to a new file in dir, gives it mode and the ACL, the times of the file st describes, and renames it over name,
// unless name has changed meanwhile.
func copyOver(dir *os.Root, name string, src *os.File, st *unix.Stat_t, mode os.FileMode, acl []aclEntry) (err error) {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := ".hermes-perms-" + hex.EncodeToString(rnd[:])
	dst, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("cannot write in its folder: %v", unwrapPath(err))
	}
	renamed := false
	defer func() {
		if cerr := dst.Close(); err == nil && cerr != nil {
			err = cerr
		}
		if !renamed {
			dir.Remove(tmp)
		}
	}()
	n, err := io.Copy(dst, io.LimitReader(src, PermsMaxSize+1))
	switch {
	case err != nil:
		return err
	case n > PermsMaxSize:
		return fmt.Errorf("grew past %d MiB while it was copied", PermsMaxSize>>20)
	}
	fd := int(dst.Fd())
	if err := applyACL(fd, mode, acl); err != nil {
		return err
	}
	if err := dir.Chtimes(tmp, time.Unix(st.Atim.Unix()), time.Unix(st.Mtim.Unix())); err != nil {
		return err
	}
	if err := dst.Sync(); err != nil {
		return err
	}
	// The file must still be the one copied, unchanged: an edit in the meantime wins, and the next run takes that one back.
	var now unix.Stat_t
	if err := unix.Fstat(int(src.Fd()), &now); err != nil {
		return err
	}
	again, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if as, ok := again.Sys().(*syscall.Stat_t); !ok || as.Ino != st.Ino || as.Dev != st.Dev || now.Size != n || now.Mtim != st.Mtim {
		return errors.New("it changed while it was copied; run the fix again")
	}
	if err := dir.Rename(tmp, name); err != nil {
		return err
	}
	renamed = true
	return nil
}

// sameFile fstats fd and says whether it is the regular file sys described (it was not swapped between the Lstat and the open).
func sameFile(fd int, sys *syscall.Stat_t) (*unix.Stat_t, bool) {
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return nil, false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Ino != sys.Ino || st.Dev != sys.Dev {
		return nil, false
	}
	return &st, true
}

// readACL reads fd's access ACL; nil when it has none (the mode bits are the truth).
func readACL(fd int) ([]aclEntry, error) {
	buf := make([]byte, 4096)
	n, err := unix.Fgetxattr(fd, "system.posix_acl_access", buf)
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

// applyACL sets fd's mode and access ACL; a nil ACL removes it, so the mode alone stands.
func applyACL(fd int, mode os.FileMode, acl []aclEntry) error {
	if acl == nil {
		if err := unix.Fremovexattr(fd, "system.posix_acl_access"); err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EOPNOTSUPP) {
			return fmt.Errorf("removing its ACL: %v", err)
		}
	} else if err := unix.Fsetxattr(fd, "system.posix_acl_access", encodeACL(acl), 0); err != nil {
		return fmt.Errorf("setting its ACL: %v", err)
	}
	// The ACL sets the mode bits too; setting them again (the group bits are the mask) also drops setuid, setgid and sticky.
	if err := unix.Fchmod(fd, uint32(mode&0o777)); err != nil {
		return fmt.Errorf("setting its mode: %v", err)
	}
	return nil
}

// targetACL is the mode and ACL a file should have once newOwner owns it (oldOwner owned it; they are the same when tightening in place). es is
// its ACL (nil: none) and mode its mode bits. Effective rights are kept (each entry masked by the old mask, and the new mask is their union), the
// old owner keeps its rights as a named entry, newOwner's named entry goes (it is the owner), and the owning group, which is now newOwner's,
// gets no more than others had. env keeps only the owner and readers. The ACL is nil when the mode bits say it all.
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

func fileMode(m uint32) os.FileMode { return os.FileMode(m & 0o7777) }

// modeString is the permission bits in octal, as 0600.
func modeString(m os.FileMode) string { return fmt.Sprintf("%04o", m&0o7777) }

func unwrapPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
