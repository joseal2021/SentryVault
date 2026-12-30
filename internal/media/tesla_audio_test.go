package media

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestInspectLightShowsValidation(t *testing.T) {
	dir := t.TempDir()
	lsDir := filepath.Join(dir, "LightShow")
	if err := os.MkdirAll(lsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Complete pair
	_ = os.WriteFile(filepath.Join(lsDir, "lightshow.fseq"), make([]byte, 2048), 0o644)
	_ = os.WriteFile(filepath.Join(lsDir, "lightshow.wav"), make([]byte, 4096), 0o644)
	// Broken pair (missing audio)
	_ = os.WriteFile(filepath.Join(lsDir, "tron.fseq"), make([]byte, 1024), 0o644)

	packs := InspectLightShows(dir, "")
	if len(packs) != 2 {
		t.Fatalf("expected 2 lightshow packs, got %d: %+v", len(packs), packs)
	}
	var validCount, invalidCount int
	for _, p := range packs {
		if p.Valid {
			validCount++
		} else {
			invalidCount++
		}
	}
	if validCount != 1 || invalidCount != 1 {
		t.Fatalf("expected 1 valid and 1 invalid pack, got %+v", packs)
	}
}

func TestConvertToLockChimeWithFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "tone.mp3")
	// Synthesize a 6-second sine wave MP3 with ffmpeg
	cmd := exec.Command("ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=frequency=660:duration=6",
		"-c:a", "libmp3lame", srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed generating test mp3: %v (%s)", err, string(out))
	}

	outWAV := filepath.Join(dir, "LockChime.wav")
	info, err := ConvertToLockChime(context.Background(), "ffmpeg", srcPath, outWAV, 0.5, 4.0)
	if err != nil {
		t.Fatalf("ConvertToLockChime failed: %v", err)
	}
	if !info.Valid || info.SizeBytes <= 44 || info.SizeBytes >= TeslaLockChimeMaxBytes {
		t.Fatalf("unexpected lock chime info: %+v", info)
	}
}
