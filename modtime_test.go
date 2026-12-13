// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package rar

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/nwaples/rardecode/v2"
)

// seekBuf is an in-memory io.WriteSeeker.
type seekBuf struct {
	b   []byte
	pos int
}

func (s *seekBuf) Write(p []byte) (int, error) {
	if end := s.pos + len(p); end > len(s.b) {
		s.b = append(s.b, make([]byte, end-len(s.b))...)
	}
	copy(s.b[s.pos:], p)
	s.pos += len(p)
	return len(p), nil
}

func (s *seekBuf) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		s.pos = int(off)
	case io.SeekCurrent:
		s.pos += int(off)
	case io.SeekEnd:
		s.pos = len(s.b) + int(off)
	}
	return int64(s.pos), nil
}

// TestTheWriterRecordsModTimeWhenAsked: an audit finding (2026-12-11) was that
// created archives carry no timestamps although the format has the field.
func TestTheWriterRecordsModTimeWhenAsked(t *testing.T) {
	want := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	var sb seekBuf
	w := NewWriter(&sb)
	w.ModTime = want
	if err := w.AddDir("d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.AddFile("d/f", 0o644, 3, bytes.NewReader([]byte("abc"))); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Through the reference decoder, to be independent of this package's reader.
	rd, err := rardecode.NewReader(bytes.NewReader(sb.b))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		h, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
		if !h.ModificationTime.Equal(want) {
			t.Errorf("%s: mtime %v, want %v", h.Name, h.ModificationTime, want)
		}
	}
	if n != 2 {
		t.Fatalf("decoded %d entries, want 2", n)
	}
	// And this package's own reader still opens it, data intact.
	fsys, err := OpenReader(bytes.NewReader(sb.b), int64(len(sb.b)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := fsys.ReadFile("d/f"); err != nil || string(got) != "abc" {
		t.Errorf("ReadFile = %q, %v", got, err)
	}
}

func TestTheDefaultStaysTimestampFreeAndDeterministic(t *testing.T) {
	build := func() []byte {
		var sb seekBuf
		w := NewWriter(&sb)
		if err := w.AddFile("f", 0o644, 1, bytes.NewReader([]byte("x"))); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return sb.b
	}
	a, b := build(), build()
	if !bytes.Equal(a, b) {
		t.Fatal("same input, different bytes")
	}
	rd, err := rardecode.NewReader(bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	h, err := rd.Next()
	if err != nil {
		t.Fatal(err)
	}
	if !h.ModificationTime.IsZero() {
		t.Errorf("default entry carries mtime %v", h.ModificationTime)
	}
}

func TestAModTimeOutsideTheFormatIsRefused(t *testing.T) {
	for _, mt := range []time.Time{
		time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		var sb seekBuf
		w := NewWriter(&sb)
		w.ModTime = mt
		if err := w.AddFile("f", 0o644, 1, bytes.NewReader([]byte("x"))); err == nil {
			t.Errorf("AddFile accepted ModTime %v", mt)
		}
		if err := w.AddDir("d", 0o755); err == nil {
			t.Errorf("AddDir accepted ModTime %v", mt)
		}
	}
}
