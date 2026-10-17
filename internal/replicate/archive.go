// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ExtractLimits bound an extraction: a tar from a container is data, and data can be any size.
type ExtractLimits struct {
	MaxBytes   int64 // total size of the files (default 256 MiB)
	MaxEntries int   // entries in the tar (default 100,000)
}

// Extracted says what an extraction made.
type Extracted struct {
	Files, Dirs, Links, Skipped int
	Bytes                       int64
}

func (l ExtractLimits) bytes() int64 {
	if l.MaxBytes > 0 {
		return l.MaxBytes
	}
	return 256 << 20
}

func (l ExtractLimits) entries() int {
	if l.MaxEntries > 0 {
		return l.MaxEntries
	}
	return 100000
}

// ExtractTar unpacks the tar of a directory (Docker's archive endpoint names the entries from the directory's own name: "custom/", "custom/css/x.css") into
// root, which must already exist and be empty. The first path component is removed. Nothing in the tar is trusted: every name must be a clean relative
// path, nothing is written through a symlink the tar itself made, hard links, devices and sockets are refused or skipped, names may not repeat, and the
// sizes are bounded. Modes (the permission bits) and modification times are kept; ownership is not.
func ExtractTar(r io.Reader, root string, lim ExtractLimits) (Extracted, error) {
	var out Extracted
	tr := tar.NewReader(r)
	seen := map[string]bool{}
	top := ""
	type dmode struct {
		path  string
		mode  os.FileMode
		mtime time.Time
	}
	var dirs []dmode
	entries := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, fmt.Errorf("reading the archive: %w", err)
		}
		if entries++; entries > lim.entries() {
			return out, fmt.Errorf("the archive has more than %d entries", lim.entries())
		}
		raw := strings.TrimSuffix(hdr.Name, "/")
		for _, part := range strings.Split(raw, "/") {
			if part == "" || part == "." || part == ".." {
				return out, fmt.Errorf("the archive entry %q has a %q component", hdr.Name, part)
			}
		}
		first, rel, _ := cutFirst(raw)
		if top == "" {
			top = first
		} else if first != top {
			return out, fmt.Errorf("the archive entry %q is not inside %q, the directory the archive is of", hdr.Name, top)
		}
		if rel == "" {
			if hdr.Typeflag != tar.TypeDir {
				return out, fmt.Errorf("the archive entry %q is not a directory but is where the directory should be", hdr.Name)
			}
			continue // the directory itself
		}
		if err := validRel(rel); err != nil {
			return out, fmt.Errorf("the archive entry %q: %w", hdr.Name, err)
		}
		if seen[rel] {
			return out, fmt.Errorf("the archive lists %q twice", rel)
		}
		seen[rel] = true
		dst, err := safeJoin(root, rel)
		if err != nil {
			return out, fmt.Errorf("the archive entry %q: %w", hdr.Name, err)
		}
		mode := os.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return out, err
			}
			dirs = append(dirs, dmode{dst, mode, hdr.ModTime})
			out.Dirs++
		case tar.TypeReg:
			if out.Bytes+hdr.Size > lim.bytes() {
				return out, fmt.Errorf("the archive holds more than %d bytes", lim.bytes())
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return out, err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return out, err
			}
			n, err := io.Copy(f, io.LimitReader(tr, hdr.Size))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return out, err
			}
			if n != hdr.Size {
				return out, fmt.Errorf("the archive entry %q is cut short", hdr.Name)
			}
			os.Chmod(dst, mode)
			os.Chtimes(dst, hdr.ModTime, hdr.ModTime)
			out.Files++
			out.Bytes += n
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return out, err
			}
			if err := os.Symlink(hdr.Linkname, dst); err != nil { // the target is data: it is recorded, never followed
				return out, err
			}
			out.Links++
		case tar.TypeLink:
			return out, fmt.Errorf("the archive entry %q is a hard link, which is not supported", hdr.Name)
		default:
			out.Skipped++ // devices, pipes, sockets
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		os.Chmod(dirs[i].path, dirs[i].mode)
		os.Chtimes(dirs[i].path, dirs[i].mtime, dirs[i].mtime) // last, because creating the children changed it
	}
	return out, nil
}

// cutFirst splits "custom/css/x" into "custom" and "css/x"; "custom" gives ("custom", "", true).
func cutFirst(p string) (first, rest string, ok bool) {
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			return p[:i], p[i+1:], true
		}
	}
	return p, "", p != ""
}

// ErrUnstable is returned when a file would not hold still long enough to be copied.
var ErrUnstable = errors.New("the file changed on every read")

// StableCopy writes a file that read returns to dst, but only once two reads a gap apart return the same bytes. It is how a live database that cannot be
// snapshotted from inside (its volume is root-only) is copied through the archive endpoint: a write in progress makes two reads differ, and it is tried again.
// dst is written under a temporary name and renamed.
func StableCopy(ctx context.Context, read func(context.Context) ([]byte, error), dst string, tries int, gap time.Duration) error {
	if tries < 1 {
		tries = 1
	}
	for i := 0; i < tries; i++ {
		a, err := read(ctx)
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(gap):
		}
		b, err := read(ctx)
		if err != nil {
			return err
		}
		if !bytes.Equal(a, b) {
			continue
		}
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, a, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.Remove(tmp)
			return err
		}
		return nil
	}
	return ErrUnstable
}

// ReplaceDir makes final a directory that fill has filled, without ever showing a half-made one: fill works in final+".new", which then takes final's
// place. If fill fails, final is untouched and nothing is left behind.
func ReplaceDir(final string, fill func(dir string) error) error {
	next, old := final+".new", final+".old"
	os.RemoveAll(next)
	os.RemoveAll(old)
	if err := os.MkdirAll(next, 0o700); err != nil {
		return err
	}
	if err := fill(next); err != nil {
		os.RemoveAll(next)
		return err
	}
	if _, err := os.Lstat(final); err == nil {
		if err := os.Rename(final, old); err != nil {
			os.RemoveAll(next)
			return err
		}
	}
	if err := os.Rename(next, final); err != nil {
		os.Rename(old, final) // put the old one back
		os.RemoveAll(next)
		return err
	}
	os.RemoveAll(old)
	return nil
}
