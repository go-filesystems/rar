// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package rar

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	filesystem "github.com/go-filesystems/interface"
	"github.com/nwaples/rardecode/v2"
)

// entry is one path the archive holds. A directory with ordinal -1 was not
// named by the archive and is here because something inside it was.
type entry struct {
	path       string
	name       string
	dir        bool
	size       int64
	sizeKnown  bool
	solid      bool
	encrypted  bool
	linkTarget string
	modTime    time.Time
	ordinal    int
}

// The compile-time check that every method of the interface is implemented.
var _ filesystem.Filesystem = (*FS)(nil)

// FS reads a RAR archive as a filesystem.
//
// ⛔ Random access costs what the format costs. A RAR entry is a STREAM: to
// reach byte n the decoder must produce the n bytes before it, and in a SOLID
// archive it must start from the beginning of the compression block, which may
// be an earlier file. A handle therefore keeps its decoder and its position:
// reading forwards is linear overall, reading BACKWARDS starts a fresh pass.
// Sequential use is what this is good at; a caller seeking about in a large
// entry is paying for the archive's own shape, not for this code.
//
// Opening a NON-SOLID member does not rescan the headers: a member index is
// built once, lazily (see index.go), so reading n members is linear in n. Solid
// members keep the sequential pass, because their decoder state depends on
// every file before them.
type FS struct {
	open   func() (scanner, error)
	vols   *Volumes
	byPath map[string]*entry
	kids   map[string][]string

	// list builds the member index (see index.go); nil when none is available.
	list    func() ([]*rardecode.File, error)
	members memberIndex

	lim          Limits
	pathBytes    int // charged against maxPathBytes by add
	maxPathBytes int
}

// Volumes is the volume set this archive was opened from, or nil when it was
// opened from a single reader. A caller can ask it what it found -- Count,
// Numbers -- to see a hole before an extraction runs into it.
func (f *FS) VolumeSet() *Volumes { return f.vols }

// Close releases nothing: each read opens and closes its own pass.
func (f *FS) Close() error { return nil }

func (f *FS) lookup(p string) (*entry, error) {
	e, ok := f.byPath[clean(p)]
	if !ok {
		return nil, ErrNotFound
	}
	return e, nil
}

// ListDir names what is directly inside p.
func (f *FS) ListDir(p string) ([]filesystem.DirEntry, error) {
	cp := clean(p)
	if cp != "" && cp != "." {
		e, err := f.lookup(cp)
		if err != nil {
			return nil, err
		}
		if !e.dir {
			return nil, ErrNotDirectory
		}
	} else {
		cp = "."
	}
	kids := append([]string(nil), f.kids[cp]...)
	sort.Strings(kids)
	out := make([]filesystem.DirEntry, 0, len(kids))
	for _, k := range kids {
		e := f.byPath[k]
		if e == nil {
			continue
		}
		var ftype uint8
		if e.dir {
			ftype = 2
		}
		out = append(out, filesystem.NewDirEntry(uint64(e.ordinal+1), e.name, ftype))
	}
	return out, nil
}

// Stat reports what the archive recorded about p.
func (f *FS) Stat(p string) (filesystem.Stat, error) {
	e, err := f.lookup(p)
	if err != nil {
		return nil, err
	}
	return filesystem.NewStat(e.mode(), uint64(e.size), uint64(e.ordinal+1)), nil
}

// POSIX st_mode type bits. os.FileMode is NOT the shape this contract wants:
// it is a uint32 whose type bits sit at the TOP (os.ModeDir is 1<<31), so
// narrowing one to the uint16 a Stat carries throws every one of them away and
// leaves the permissions -- a directory that cannot say it is a directory.
const (
	modeDir     = 0o040000
	modeRegular = 0o100000
	modeSymlink = 0o120000
)

func (e *entry) mode() uint16 {
	switch {
	case e.dir:
		return modeDir | 0o555
	case e.linkTarget != "":
		return modeSymlink | 0o777
	default:
		return modeRegular | 0o444
	}
}

// ReadLink answers for an entry the archive recorded a link target for.
func (f *FS) ReadLink(p string) (string, error) {
	e, err := f.lookup(p)
	if err != nil {
		return "", err
	}
	if e.linkTarget == "" {
		return "", ErrNotSymlink
	}
	return e.linkTarget, nil
}

// ReadFile returns the whole entry.
//
// It is the contract's method and it holds the entry in memory, which for a
// video inside an archive is the whole video. Use OpenFile for anything whose
// size you did not choose.
//
// An entry over Limits.MaxFileSize is refused with ErrTooLarge before anything
// is read. The buffer is grown from what the decoder produces, not reserved
// from the header's unpacked size, which is the archive's claim: a 55-byte
// archive could claim 2 GiB and, before this, got it.
func (f *FS) ReadFile(p string) ([]byte, error) {
	h, err := f.OpenFile(p)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	max := f.lim.MaxFileSize
	if sz := h.Size(); sz > max {
		return nil, fmt.Errorf("%w: %s unpacks to %d bytes, ReadFile's limit is %d (OpenFile streams)",
			ErrTooLarge, p, sz, max)
	}
	var buf bytes.Buffer
	buf.Grow(int(min(h.Size(), readFileHint)) + bytes.MinRead)
	// One byte past the limit tells an entry of unknown size that it went over.
	if _, err := io.Copy(&buf, io.NewSectionReader(h, 0, max+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > max {
		return nil, fmt.Errorf("%w: %s unpacks past %d bytes, ReadFile's limit", ErrTooLarge, p, max)
	}
	return buf.Bytes(), nil
}

// readFileHint is how much ReadFile reserves up front: the header's size is a
// claim, so only a modest amount is believed before the decoder earns the rest.
const readFileHint = 8 << 20

// OpenFile hands back a handle on one entry.
func (f *FS) OpenFile(p string) (filesystem.File, error) {
	e, err := f.lookup(p)
	if err != nil {
		return nil, err
	}
	if e.dir {
		return nil, ErrNotRegular
	}
	return &handle{fs: f, e: e}, nil
}

// The mutating half of filesystem.Filesystem. An archive is read-only, as in
// the other read-only drivers of this org.
func (f *FS) WriteFile(string, []byte, os.FileMode) error { return ErrReadOnly }
func (f *FS) MkDir(string, os.FileMode) error             { return ErrReadOnly }
func (f *FS) DeleteFile(string) error                     { return ErrReadOnly }
func (f *FS) DeleteDir(string) error                      { return ErrReadOnly }
func (f *FS) Rename(string, string) error                 { return ErrReadOnly }

// handle is one open entry: a decoder parked at some offset in its stream.
type handle struct {
	fs  *FS
	e   *entry
	sc  scanner
	pos int64 // how far into the entry sc has been read
}

func (h *handle) Size() int64 { return h.e.size }

func (h *handle) Close() error {
	if h.sc != nil {
		err := h.sc.Close()
		h.sc = nil
		return err
	}
	return nil
}

// seek positions a decoder at off in the entry, starting a new pass when it has
// to. Going forwards discards; going backwards cannot, so it starts again.
func (h *handle) seek(off int64) error {
	if h.sc != nil && off >= h.pos {
		if _, err := io.CopyN(io.Discard, h.sc, off-h.pos); err != nil {
			return err
		}
		h.pos = off
		return nil
	}
	_ = h.Close()
	sc := h.openMember()
	if sc == nil {
		var err error
		if sc, err = h.scanToMember(); err != nil {
			return err
		}
	}
	h.sc, h.pos = sc, 0
	if off > 0 {
		if _, err := io.CopyN(io.Discard, h.sc, off); err != nil {
			return err
		}
		h.pos = off
	}
	return nil
}

// openMember opens the entry through the member index, or returns nil when the
// entry has to be reached by a sequential pass (see index.go).
func (h *handle) openMember() scanner {
	m := h.fs.lookupMember(h.e)
	if m == nil {
		return nil
	}
	rc, err := m.Open()
	if err != nil {
		return nil
	}
	return memberScanner{rc}
}

// scanToMember starts a pass and stops at the entry's header.
func (h *handle) scanToMember() (scanner, error) {
	sc, err := h.fs.open()
	if err != nil {
		return nil, err
	}
	for {
		hdr, err := sc.Next()
		if err != nil {
			sc.Close()
			if errors.Is(err, io.EOF) {
				return nil, ErrNotFound
			}
			return nil, err
		}
		if clean(hdr.Name) == h.e.path {
			return sc, nil
		}
	}
}

// ReadAt fills p from off, and refuses to invent what the archive did not give.
//
// A short read is reported as ErrShort rather than as a success with a shorter
// count, because a caller that trusts the count and stops looking is exactly
// how a zero-padded file passes for a whole one.
func (h *handle) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("rar: negative offset")
	}
	if h.e.sizeKnown && off >= h.e.size {
		return 0, io.EOF
	}
	if err := h.seek(off); err != nil {
		return 0, err
	}
	n, err := io.ReadFull(h.sc, p)
	h.pos += int64(n)
	switch {
	case err == nil:
		return n, nil
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		// The end of the entry inside the buffer is ordinary at the tail of a
		// file. The end of the entry BEFORE its declared size is not.
		if h.e.sizeKnown && off+int64(n) < h.e.size {
			return n, ErrShort
		}
		return n, io.EOF
	default:
		return n, err
	}
}
