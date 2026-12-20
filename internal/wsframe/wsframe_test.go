// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package wsframe

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// frame builds one unmasked server frame.
func frame(op byte, fin bool, p []byte) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	hdr := []byte{b0}
	switch {
	case len(p) < 126:
		hdr = append(hdr, byte(len(p)))
	case len(p) < 1<<16:
		hdr = append(hdr, 126, byte(len(p)>>8), byte(len(p)))
	default:
		hdr = append(hdr, 127, 0, 0, 0, 0, byte(len(p)>>24), byte(len(p)>>16), byte(len(p)>>8), byte(len(p)))
	}
	return append(hdr, p...)
}

func TestWriteThenReadRoundTrips(t *testing.T) {
	for _, n := range []int{0, 5, 125, 126, 300, 70000} {
		want := []byte(strings.Repeat("x", n))
		var buf bytes.Buffer
		if err := WriteText(&buf, want); err != nil {
			t.Fatal(err)
		}
		if buf.Bytes()[1]&0x80 == 0 {
			t.Fatalf("n=%d: client frame not masked", n)
		}
		got, err := ReadText(&buf, 1<<20)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("n=%d: got %d bytes, %v", n, len(got), err)
		}
	}
}

func TestReadJoinsFragmentsAndSkipsControlAndBinary(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(frame(0x9, true, nil))
	buf.Write(frame(0x2, true, []byte("binary")))
	buf.Write(frame(0x1, false, []byte("hel")))
	buf.Write(frame(0xa, true, nil))
	buf.Write(frame(0x0, true, []byte("lo")))
	got, err := ReadText(&buf, 1<<20)
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestReadLimitAndClose(t *testing.T) {
	if _, err := ReadText(bytes.NewReader(frame(0x1, true, make([]byte, 200))), 100); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want too large", err)
	}
	if _, err := ReadText(bytes.NewReader(frame(0x8, true, nil)), 100); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want closed", err)
	}
}
