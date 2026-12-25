// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package update

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Archive is one update's files in ~/.hermes-update/<dir>/: the data archive and the compose file's copy an update keeps, or a follow's copy.
type Archive struct {
	Dir   string        `json:"dir"`  // the group, or "services" for updates outside the groups
	Plan  string        `json:"plan"` // <key>-<time>
	Key   string        `json:"key"`  // names the service (update-a-memos)
	Time  time.Time     `json:"time"`
	Files []ArchiveFile `json:"files"`
}

// ArchiveFile is one file of an update. Check is set only when it was verified: "ok (<n> entries, <bytes> unpacked)" or why it is not.
type ArchiveFile struct {
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	Mode  string    `json:"mode"`
	MTime time.Time `json:"mtime"`
	Check string    `json:"check,omitempty"`
	OK    *bool     `json:"ok,omitempty"`
}

// Size is the total size of an update's files.
func (a Archive) Size() int64 {
	var n int64
	for _, f := range a.Files {
		n += f.Size
	}
	return n
}

// NameParser reads the name of a file kept from before a change: the plan that left it, what the plan is of, and its time (20060102T150405). ok is
// false for any other file.
type NameParser func(name string) (plan, key, when string, ok bool)

func updateName(name string) (plan, key, when string, ok bool) {
	m := archiveFile.FindStringSubmatch(name)
	if m == nil {
		return "", "", "", false
	}
	return m[1] + "-" + m[2], m[1], m[2], true
}

// ListArchives lists the updates whose files are in root's subfolders (root is ~/.hermes-update), newest first within each folder. dirs limits it
// to those subfolders; empty means every one. Only files named as an update leaves them are listed; a missing root or folder has none. With
// verify, every .tgz is read through to its end: the gzip checksum and every tar entry, so a truncated or corrupt archive is named.
func ListArchives(root string, dirs []string, verify bool) ([]Archive, error) {
	return ListArchivesNamed(root, dirs, verify, updateName)
}

// ListArchivesNamed is ListArchives for files named otherwise (a failback's, failback.ListArchives): parse says which files count.
func ListArchivesNamed(root string, dirs []string, verify bool, parse NameParser) ([]Archive, error) {
	if len(dirs) == 0 {
		es, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			if e.IsDir() {
				dirs = append(dirs, e.Name())
			}
		}
	}
	sort.Strings(dirs)
	var out []Archive
	for _, d := range dirs {
		if d == "" || strings.ContainsAny(d, `/\`) || d == "." || d == ".." {
			return nil, fmt.Errorf("%q is not a folder name", d)
		}
		es, err := os.ReadDir(filepath.Join(root, d))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		byPlan := map[string]*Archive{}
		for _, e := range es {
			if !e.Type().IsRegular() {
				continue
			}
			id, key, when, ok := parse(e.Name())
			if !ok {
				continue
			}
			info, err := e.Info()
			if err != nil {
				return nil, err
			}
			a := byPlan[id]
			if a == nil {
				t, _ := time.Parse("20060102T150405", when)
				a = &Archive{Dir: d, Plan: id, Key: key, Time: t.UTC()}
				byPlan[id] = a
			}
			f := ArchiveFile{Name: e.Name(), Size: info.Size(), Mode: fmt.Sprintf("%04o", info.Mode().Perm()), MTime: info.ModTime().UTC()}
			if verify && strings.HasSuffix(e.Name(), ".tgz") {
				ok := true
				n, unpacked, err := VerifyTgz(filepath.Join(root, d, e.Name()))
				if err != nil {
					ok, f.Check = false, err.Error()
				} else {
					f.Check = fmt.Sprintf("ok (%d entries, %s unpacked)", n, HumanBytes(unpacked))
				}
				f.OK = &ok
			}
			a.Files = append(a.Files, f)
		}
		var as []Archive
		for _, a := range byPlan {
			sort.Slice(a.Files, func(i, j int) bool { return a.Files[i].Name < a.Files[j].Name })
			as = append(as, *a)
		}
		sort.Slice(as, func(i, j int) bool {
			if !as[i].Time.Equal(as[j].Time) {
				return as[i].Time.After(as[j].Time)
			}
			return as[i].Plan > as[j].Plan
		})
		out = append(out, as...)
	}
	return out, nil
}

// VerifyTgz reads a gzipped tar through to its end and says how many entries it holds and how many bytes they unpack to. gzip checks its CRC and
// length at the end of the stream, so reading every entry's content is what finds a truncated or corrupt archive.
func VerifyTgz(path string) (entries int, unpacked int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0, fmt.Errorf("not gzip: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return entries, unpacked, fmt.Errorf("broken after %d entries: %w", entries, err)
		}
		n, err := io.Copy(io.Discard, tr)
		if err != nil {
			return entries, unpacked, fmt.Errorf("broken in %s: %w", h.Name, err)
		}
		entries++
		unpacked += n
	}
	// The tar's end comes before gzip's trailer: read to the end so the checksum is checked.
	if _, err := io.Copy(io.Discard, zr); err != nil {
		return entries, unpacked, fmt.Errorf("broken after the last entry: %w", err)
	}
	return entries, unpacked, nil
}

// HumanBytes is a size in binary units: 512 B, 1.5 KiB, 6.2 GiB.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
