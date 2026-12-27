package media

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func makeBox(fourCC string, payload []byte) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint32(8+len(payload)))
	buf.WriteString(fourCC)
	buf.Write(payload)
	return buf.Bytes()
}

func TestCTTSPatchingReader(t *testing.T) {
	// Build minimal valid MP4 hierarchy: ftyp + moov(trak(mdia(minf(stbl(ctts)))))
	ctts := makeBox("ctts", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	stbl := makeBox("stbl", ctts)
	minf := makeBox("minf", stbl)
	mdia := makeBox("mdia", minf)
	trak := makeBox("trak", mdia)
	moov := makeBox("moov", trak)
	ftyp := makeBox("ftyp", []byte("isom\x00\x00\x02\x00"))
	mp4 := append(ftyp, moov...)

	p := filepath.Join(t.TempDir(), "tesla.mp4")
	if err := os.WriteFile(p, mp4, 0o644); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	reader, err := NewCTTSPatchingReader(f)
	if err != nil {
		t.Fatalf("NewCTTSPatchingReader failed: %v", err)
	}
	if reader.CTTSOffset() < 0 {
		t.Fatalf("expected ctts offset found")
	}

	// Read in tiny 3-byte chunks to verify cross-boundary patching works identically to full reads
	var out bytes.Buffer
	buf := make([]byte, 3)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}

	patched := out.Bytes()
	if len(patched) != len(mp4) {
		t.Fatalf("length changed: got %d want %d", len(patched), len(mp4))
	}
	if bytes.Contains(patched, []byte("ctts")) {
		t.Fatalf("expected ctts FourCC masked out")
	}
	if !bytes.Contains(patched, []byte("@@@@")) {
		t.Fatalf("expected @@@@ replacement in patched stream")
	}

	// Verify Seek directly into the middle of the ctts FourCC
	off := reader.CTTSOffset()
	if _, err := reader.Seek(off+1, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	partial := make([]byte, 2)
	if _, err := io.ReadFull(reader, partial); err != nil {
		t.Fatal(err)
	}
	if string(partial) != "@@" {
		t.Fatalf("expected @@ on ranged seek, got %q", string(partial))
	}
}
