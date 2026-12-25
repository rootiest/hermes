// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate_test

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// plainClient asks for no compression, so the owner sends the file as it is.
func plainClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableCompression: true}}
}

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	z.Write(b)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestADatabaseTravelsCompressedAndIsInstalledAsItWas(t *testing.T) {
	for name, c := range map[string]struct {
		client     *http.Client
		compressed bool
	}{
		"as the hosts do it":                   {nil, true},
		"a fallback that takes no compression": {plainClient(), false},
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := installWorld(t)
			w.fb.Client = c.client
			sent, encoding := 0, ""
			w.transit = func(h http.Header, b []byte) []byte {
				sent, encoding = len(b), h.Get("Content-Encoding")
				return b
			}
			w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`, `CREATE TABLE pad (x)`,
				`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2000) INSERT INTO pad SELECT 'row '||i||' of the padding' FROM n`)
			w.fb.Tick(bg)
			if n := users(t, w.standby); n != 3 {
				t.Fatalf("the standby copy is the new generation: %d users, %+v", n, w.runs())
			}
			size := int(w.owner.Current("svc").Snapshots[0].Bytes)
			if c.compressed && (encoding != "gzip" || sent > size/3) {
				t.Errorf("sent %d of %d bytes, encoding %q", sent, size, encoding)
			}
			if !c.compressed && (encoding != "" || sent != size) {
				t.Errorf("sent %d of %d bytes, encoding %q", sent, size, encoding)
			}
			if r := w.runs(); len(r) != 1 || r[0].Verdict != state.VerdictInstalled || r[0].Bytes != int64(size) {
				t.Errorf("the run counts the plain file: %+v", r)
			}
		})
	}
}

func TestAnOwnerThatDoesNotCompressStillReplicates(t *testing.T) {
	w, _ := installWorld(t)
	w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
	sn := w.owner.Current("svc")
	plain, err := os.ReadFile(filepath.Join(w.owner.Out, "svc", sn.Gen, "svc.db"))
	if err != nil {
		t.Fatal(err)
	}
	w.transit = func(h http.Header, _ []byte) []byte {
		h.Del("Content-Encoding")
		return plain
	}
	w.fb.Tick(bg)
	if n := users(t, w.standby); n != 3 {
		t.Fatalf("%d users, %+v", n, w.runs())
	}
}

func TestABadCompressedTransferLeavesTheCopyInPlace(t *testing.T) {
	const huge = 2 << 20
	for name, c := range map[string]struct {
		transit func(h http.Header, b []byte) []byte
		says    string
	}{
		"a flipped byte in the data": {func(_ http.Header, b []byte) []byte { b[len(b)/2] ^= 0xff; return b }, ""}, // the reader's error or the hash, by where it hits
		"a wrong checksum":           {func(_ http.Header, b []byte) []byte { b[len(b)-8] ^= 0xff; return b }, "checksum"},
		"cut short":                  {func(_ http.Header, b []byte) []byte { return b[:len(b)/2] }, "unexpected EOF"},
		"without its trailer":        {func(_ http.Header, b []byte) []byte { return b[:len(b)-8] }, "unexpected EOF"},
		"nothing at all":             {func(http.Header, []byte) []byte { return nil }, "received 0 bytes"},
		"not compressed after all":   {func(_ http.Header, b []byte) []byte { return bytes.Repeat([]byte("x"), len(b)) }, "invalid header"},
		"another file, sound":        {func(_ http.Header, b []byte) []byte { return gzipped(t, []byte("another file")) }, "received 12 bytes"},
		"one that unpacks to far more than the index says": {func(http.Header, []byte) []byte { return gzipped(t, make([]byte, huge)) }, "the index says"},
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := installWorld(t)
			before := read(t, w.standby)
			w.transit = c.transit
			w.newGeneration("S2", `INSERT INTO users VALUES (3,'c')`)
			w.fb.Tick(bg)
			r := w.runs()
			if len(r) != 1 || r[0].Verdict != state.VerdictError || !strings.Contains(r[0].Summary, c.says) {
				t.Fatalf("refused, saying %q: %+v", c.says, r)
			}
			if strings.HasPrefix(name, "one that unpacks") {
				// one byte over the size is enough to know: the rest is never written
				if want := "received " + strconv.FormatInt(w.owner.Current("svc").Snapshots[0].Bytes+1, 10) + " bytes"; !strings.Contains(r[0].Summary, want) {
					t.Errorf("want %q: %s", want, r[0].Summary)
				}
			}
			if read(t, w.standby) != before {
				t.Error("the copy in place was touched")
			}
			if left, _ := filepath.Glob(filepath.Join(w.fb.Dir, "svc", ".fetch-*")); len(left) != 0 {
				t.Errorf("a temporary file is left: %v", left)
			}
			// the next good transfer installs
			w.transit = nil
			w.newGeneration("S3", `INSERT INTO users VALUES (4,'d')`)
			w.fb.Tick(bg)
			if n := users(t, w.standby); n != 4 {
				t.Errorf("after a good transfer: %d users", n)
			}
		})
	}
}
