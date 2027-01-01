package media

import (
	"encoding/binary"
	"io"
	"os"
)

// CTTSPatchingReader wraps an *os.File as an io.ReadSeeker that masks Tesla's
// non-standard MP4 `ctts` FourCC atoms with `@@@@` on the fly during Read().
// Supports 64-bit extended-size (`largesize == 1`) boxes and multi-track MP4s
// with zero re-encoding, zero temp files, zero FUSE overhead, and full Range seeking.
type CTTSPatchingReader struct {
	file        *os.File
	size        int64
	cttsOffsets []int64 // file offsets of every 4-byte "ctts" FourCC across all tracks
	pos         int64
}

func NewCTTSPatchingReader(f *os.File) (*CTTSPatchingReader, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	r := &CTTSPatchingReader{
		file:        f,
		size:        info.Size(),
		cttsOffsets: findAllCTTSFourCCOffsets(f, info.Size()),
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *CTTSPatchingReader) Read(p []byte) (int, error) {
	n, err := r.file.Read(p)
	if n > 0 && len(r.cttsOffsets) > 0 {
		readStart := r.pos
		readEnd := r.pos + int64(n)
		for _, off := range r.cttsOffsets {
			patchStart := off
			patchEnd := off + 4
			if readEnd > patchStart && readStart < patchEnd {
				overlapStart := maxInt64(readStart, patchStart)
				overlapEnd := minInt64(readEnd, patchEnd)
				for i := overlapStart; i < overlapEnd; i++ {
					p[i-readStart] = '@'
				}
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

// CTTSOffset returns the first ctts FourCC byte offset, or -1 if none was found.
func (r *CTTSPatchingReader) CTTSOffset() int64 {
	if len(r.cttsOffsets) == 0 {
		return -1
	}
	return r.cttsOffsets[0]
}

// CTTSOffsets returns a copy of all ctts FourCC byte offsets found across all tracks.
func (r *CTTSPatchingReader) CTTSOffsets() []int64 {
	out := make([]int64, len(r.cttsOffsets))
	copy(out, r.cttsOffsets)
	return out
}

const maxCTTSMatches = 32

// findAllCTTSFourCCOffsets walks the MP4 box hierarchy (moov -> trak -> mdia -> minf -> stbl -> ctts)
// and returns the exact byte offset of every "ctts" FourCC (boxStart + 4) across all tracks.
func findAllCTTSFourCCOffsets(ra io.ReaderAt, fileSize int64) []int64 {
	if fileSize < 16 {
		return nil
	}
	boxSize, _, fourCC, ok := readBoxHeader(ra, 0, fileSize)
	if !ok || fourCC != "ftyp" || boxSize <= 0 {
		return nil
	}
	var offsets []int64
	walkMP4Boxes(ra, boxSize, fileSize, 0, &offsets)
	return offsets
}

func walkMP4Boxes(ra io.ReaderAt, start, end int64, depth int, out *[]int64) {
	if depth > 8 || len(*out) >= maxCTTSMatches {
		return
	}
	for pos := start; pos+8 <= end && len(*out) < maxCTTSMatches; {
		boxSize, headerSize, fourCC, ok := readBoxHeader(ra, pos, end)
		if !ok || boxSize < headerSize {
			return
		}
		boxEnd := pos + boxSize
		if boxEnd > end || boxEnd <= pos {
			boxEnd = end
		}

		switch fourCC {
		case "ctts":
			*out = append(*out, pos+4)
		case "moov", "trak", "mdia", "minf", "stbl":
			if pos+headerSize < boxEnd {
				walkMP4Boxes(ra, pos+headerSize, boxEnd, depth+1, out)
			}
		}
		if boxEnd <= pos {
			return
		}
		pos = boxEnd
	}
}

func readBoxHeader(ra io.ReaderAt, offset, limit int64) (boxSize int64, headerSize int64, fourCC string, ok bool) {
	if offset+8 > limit {
		return 0, 0, "", false
	}
	var hdr [8]byte
	if _, err := ra.ReadAt(hdr[:], offset); err != nil {
		return 0, 0, "", false
	}
	rawSize := binary.BigEndian.Uint32(hdr[0:4])
	fourCC = string(hdr[4:8])
	switch rawSize {
	case 1:
		// 64-bit extended size box: header is 16 bytes (size32 + fourCC + size64)
		if offset+16 > limit {
			return 0, 0, "", false
		}
		var ext [8]byte
		if _, err := ra.ReadAt(ext[:], offset+8); err != nil {
			return 0, 0, "", false
		}
		u64 := binary.BigEndian.Uint64(ext[:])
		if u64 < 16 || u64 > uint64(limit-offset) {
			return 0, 0, "", false
		}
		return int64(u64), 16, fourCC, true
	case 0:
		// Box extends to the end of its enclosing container/file
		return limit - offset, 8, fourCC, true
	default:
		if int64(rawSize) < 8 {
			return 0, 0, "", false
		}
		return int64(rawSize), 8, fourCC, true
	}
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
