package media

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

func TestParseYtDlpFlatJSONAndProgress(t *testing.T) {
	ndjson := `{"id":"abc12345678","title":"Midnight City","channel":"M83","duration":243.5,"webpage_url":"https://www.youtube.com/watch?v=abc12345678"}
{"id":"xyz98765432","title":"Instant Crush","uploader":"Daft Punk","duration":337}
`
	res := ParseYtDlpFlatJSON(ndjson)
	if len(res) != 2 {
		t.Fatalf("expected 2 results, got %d", len(res))
	}
	if res[0].Title != "Midnight City" || res[0].Artist != "M83" || res[0].DurationSec != 243 {
		t.Fatalf("unexpected first result: %+v", res[0])
	}
	if res[1].Thumbnail != "https://i.ytimg.com/vi/xyz98765432/mqdefault.jpg" {
		t.Fatalf("expected fallback ytimg thumbnail, got %q", res[1].Thumbnail)
	}

	pct, spd, ok := ParseYtDlpProgressLine("[download]  64.5% of    4.21MiB at    2.15MiB/s ETA 00:01")
	if !ok || pct != 64.5 || spd != "2.15MiB/s" {
		t.Fatalf("progress parse mismatch: pct=%v spd=%q ok=%v", pct, spd, ok)
	}
}

func TestYTPlaylistStoreAndMockAutoGrab(t *testing.T) {
	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Device.MockMode = true
	defaults.Media.YtDlpBinary = "nonexistent-ytdlp-for-mock-test"

	cfgStore, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}
	plStore, err := NewYTPlaylistStore(filepath.Join(dir, "yt_playlists.json"))
	if err != nil {
		t.Fatal(err)
	}

	pl, err := plStore.CreatePlaylist("Night Drive", "mp3", "192K", "")
	if err != nil {
		t.Fatal(err)
	}

	grabber := NewYTAutoGrabber(cfgStore, plStore, logging.NewRingLogger(50, io.Discard))
	results, mockUsed, err := grabber.SearchWithOptions(context.Background(), "Midnight City", 5, false)
	if err != nil || len(results) == 0 || !mockUsed {
		t.Fatalf("mock search failed: err=%v mockUsed=%v", err, mockUsed)
	}

	added, err := plStore.AddTracks(pl.ID, results[:1])
	if err != nil || added != 1 {
		t.Fatalf("expected 1 track added, got %d err=%v", added, err)
	}
	// Duplicate add should be ignored
	dupAdded, _ := plStore.AddTracks(pl.ID, results[:1])
	if dupAdded != 0 {
		t.Fatalf("expected duplicate track ignored, got %d", dupAdded)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	grabber.Start(ctx)
	grabber.Wake()

	// Wait for mock auto-grab to download the queued track into StagingDir
	deadline := time.Now().Add(4 * time.Second)
	var readyPath string
	for time.Now().Before(deadline) {
		for _, p := range plStore.List() {
			if p.ID == pl.ID && len(p.Tracks) == 1 && p.Tracks[0].Status == TrackReady {
				readyPath = p.Tracks[0].FileRelPath
			}
		}
		if readyPath != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if readyPath == "" {
		t.Fatalf("expected track auto-grabbed to TrackReady")
	}
	full := filepath.Join(defaults.Media.StagingDir, filepath.FromSlash(readyPath))
	if _, err := os.Stat(full); err != nil {
		t.Fatalf("expected downloaded file in staging at %s: %v", full, err)
	}

	plStore.MarkAllReadyAsSynced()
	for _, p := range plStore.List() {
		if p.ID == pl.ID && p.Tracks[0].Status != TrackSynced {
			t.Fatalf("expected TrackSynced after flush, got %s", p.Tracks[0].Status)
		}
	}
}
