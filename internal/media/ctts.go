package media

import (
	"encoding/binary"
	"io"
	"os"
)

// CTTSPatchingReader wraps an *os.File as an io.ReadSeeker that masks Tesla's
// non-standard MP4 `ctts` FourCC atom with `@@@@` on the fly during Read().
// This fixes Chromium/Edge/Safari playback of TeslaCam MP4s with zero re-encoding,
// zero temp files, zero FUSE overhead, and full HTTP Range seeking support.
type CTTSPatchingReader struct {
	file       *os.File
	size       int64
	cttsOffset int64 // file offset of the 4-byte "ctts" FourCC (or -1 if none)
	pos        int64
}

func NewCTTSPatchingReader(f *os.File) (*CTTSPatchingReader, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	r := &CTTSPatchingReader{
		file:       f,
		size:       info.Size(),
		cttsOffset: -1,
	}
	if off := findCTTSFourCCOffset(f, info.Size()); off > 0 {
		r.cttsOffset = off
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *CTTSPatchingReader) Read(p []byte) (int, error) {
	n, err := r.file.Read(p)
	if n > 0 && r.cttsOffset >= 0 {
		readStart := r.pos
		readEnd := r.pos + int64(n)
		patchStart := r.cttsOffset
		patchEnd := r.cttsOffset + 4

		if readEnd > patchStart && readStart < patchEnd {
			overlapStart := maxInt64(readStart, patchStart)
			overlapEnd := minInt64(readEnd, patchEnd)
			for i := overlapStart; i < overlapEnd; i++ {
				p[i-readStart] = '@'
			}
		}
	}
	r.pos += int64(n)
	return n, err
}

func (r *CTTSPatchingReader) Seek(offset int64, whence int) (int64, error) {
	newPos, err := r.file.Seek(offset, whence)
	if err != nil {
		return 0, err
	}
	r.pos = newPos
	return newPos, nil
}

func (r *CTTSPatchingReader) Close() error {
	return r.file.Close()
}

func (r *CTTSPatchingReader) CTTSOffset() int64 {
	return r.cttsOffset
}

// findCTTSFourCCOffset walks the MP4 box hierarchy (moov -> trak -> mdia -> minf -> stbl -> ctts)
// and returns the exact byte offset of the "ctts" FourCC bytes (boxStart + 4), or -1 if absent.
func findCTTSFourCCOffset(ra io.ReaderAt, fileSize int64) int64 {
	if fileSize < 16 {
		return -1
	}
	boxSize, fourCC, ok := readBoxHeader(ra, 0, fileSize)
	if !ok || fourCC != "ftyp" || boxSize <= 0 {
		return -1
	}
	return walkMP4Boxes(ra, boxSize, fileSize, 0)
}

func walkMP4Boxes(ra io.ReaderAt, start, end int64, depth int) int64 {
	if depth > 8 {
		return -1
	}
	for pos := start; pos+8 <= end; {
		boxSize, fourCC, ok := readBoxHeader(ra, pos, end)
		if !ok || boxSize < 8 {
			return -1
		}
		boxEnd := pos + boxSize
		if boxEnd > end {
			boxEnd = end
		}

		switch fourCC {
		case "ctts":
			return pos + 4
		case "moov", "trak", "mdia", "minf", "stbl":
			if off := walkMP4Boxes(ra, pos+8, boxEnd, depth+1); off >= 0 {
				return off
			}
		}
		pos = boxEnd
	}
	return -1
}

func readBoxHeader(ra io.ReaderAt, offset, limit int64) (int64, string, bool) {
	if offset+8 > limit {
		return 0, "", false
	}
	var hdr [8]byte
	if _, err := ra.ReadAt(hdr[:], offset); err != nil {
		return 0, "", false
	}
	size := int64(binary.BigEndian.Uint32(hdr[0:4]))
	fourCC := string(hdr[4:8])
	if size == 1 {
		// 64-bit extended size box
		if offset+16 > limit {
			return 0, "", false
		}
		var ext [8]byte
		if _, err := ra.ReadAt(ext[:], offset+8); err != nil {
			return 0, "", false
		}
		size = int64(binary.BigEndian.Uint64(ext[:]))
	} else if size == 0 {
		size = limit - offset
	}
	return size, fourCC, true
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
