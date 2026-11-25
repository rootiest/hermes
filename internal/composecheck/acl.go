// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package composecheck

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"os/user"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"
)

// POSIX ACL entry tags, as the kernel stores them in system.posix_acl_access.
const (
	aclUserObj  = 0x01
	aclUser     = 0x02
	aclGroupObj = 0x04
	aclGroup    = 0x08
	aclMask     = 0x10
	aclOther    = 0x20
	aclVersion  = 2
)

// aclEntry is one entry of a file's access ACL.
type aclEntry struct {
	tag, perm uint16
	id        uint32
}

// parseACL reads the kernel's xattr form: a 4-byte version, then 8 bytes per entry (tag, perm, id), little-endian.
func parseACL(b []byte) ([]aclEntry, error) {
	if len(b) < 4 || (len(b)-4)%8 != 0 {
		return nil, fmt.Errorf("ACL of %d bytes", len(b))
	}
	if v := binary.LittleEndian.Uint32(b); v != aclVersion {
		return nil, fmt.Errorf("ACL version %d", v)
	}
	var out []aclEntry
	for i := 4; i < len(b); i += 8 {
		out = append(out, aclEntry{
			tag:  binary.LittleEndian.Uint16(b[i:]),
			perm: binary.LittleEndian.Uint16(b[i+2:]),
			id:   binary.LittleEndian.Uint32(b[i+4:]),
		})
	}
	return out, nil
}

// aclPrivate says whether a file whose group mode bits are set is still private to its owner and the named readers. With an ACL, the group bits
// are the mask, not the owning group's rights; the file is private when the owning group and every named group get nothing and each named user
// that gets anything is the file's owner (owner, its uid) or one of readers. who is the first account that breaks it ("" when the file has no
// ACL, so the mode bits are the truth).
func aclPrivate(path string, owner uint32, readers []string) (ok bool, who string) {
	buf := make([]byte, 512)
	n, err := unix.Getxattr(path, "system.posix_acl_access", buf)
	if err != nil {
		if errors.Is(err, unix.ERANGE) {
			return false, "an ACL too large to read"
		}
		return false, "" // ENODATA or no ACL support: the mode bits stand
	}
	es, err := parseACL(buf[:n])
	if err != nil {
		return false, "an ACL it cannot read"
	}
	return aclEntriesPrivate(es, owner, readers, lookupUser)
}

func aclEntriesPrivate(es []aclEntry, owner uint32, readers []string, name func(uint32) string) (bool, string) {
	mask := uint16(7)
	for _, e := range es {
		if e.tag == aclMask {
			mask = e.perm
		}
	}
	for _, e := range es {
		eff := e.perm & mask
		switch e.tag {
		case aclGroupObj:
			if eff != 0 {
				return false, "its group"
			}
		case aclGroup:
			if eff != 0 {
				return false, "group " + strconv.FormatUint(uint64(e.id), 10)
			}
		case aclUser:
			if eff != 0 && e.id != owner {
				if n := name(e.id); !slices.Contains(readers, n) {
					return false, cmp.Or(n, strconv.FormatUint(uint64(e.id), 10))
				}
			}
		case aclOther:
			if e.perm != 0 {
				return false, "others"
			}
		}
	}
	return true, ""
}

func lookupUser(id uint32) string {
	u, err := user.LookupId(strconv.FormatUint(uint64(id), 10))
	if err != nil {
		return ""
	}
	return u.Username
}
