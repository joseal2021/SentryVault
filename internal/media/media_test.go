package media

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

func TestStagingUploadAndFlush(t *testing.T) {
	base := t.TempDir()
	staging := filepath.Join(base, "staging")
	mediaRoot := filepath.Join(base, "music_drive")

	rel, n, err := SaveStagedUpload(staging, "Audiobooks", "Frank Herbert/Dune", "01 - Chapter 1.m4b", strings.NewReader("audio-content"))
	if err != nil {
		t.Fatalf("SaveStagedUpload failed: %v", err)
	}
	if n != int64(len("audio-content")) || !strings.HasSuffix(rel, "01 - Chapter 1.m4b") {
		t.Fatalf("unexpected staged result: rel=%q n=%d", rel, n)
	}

	// Reject unsupported file extensions
	if _, _, err := SaveStagedUpload(staging, "Music", "", "evil.exe", strings.NewReader("nope")); err == nil {
		t.Fatalf("expected unsupported extension rejected")
	}

	staged, err := ListStagedFiles(staging)
	if err != nil || len(staged) != 1 {
		t.Fatalf("expected 1 staged file, got %+v err=%v", staged, err)
	}

	syncer := NewSyncer(nil, logging.NewRingLogger(50, io.Discard))
	moved, bytesMoved, err := syncer.FlushStaging(staging, mediaRoot)
	if err != nil || moved != 1 || bytesMoved != n {
		t.Fatalf("FlushStaging unexpected: moved=%d bytes=%d err=%v", moved, bytesMoved, err)
	}

	if _, err := os.Stat(filepath.Join(mediaRoot, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("expected flushed file on media drive: %v", err)
	}
	stagedAfter, _ := ListStagedFiles(staging)
	if len(stagedAfter) != 0 {
		t.Fatalf("expected empty staging after flush, got %d", len(stagedAfter))
	}
}

func TestPodcastRSSSyncAndPrune(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <title>Tech Talk Daily</title>
  <item><title>Episode 3</title><pubDate>Sun, 27 Dec 2026 10:00:00 +0000</pubDate><enclosure url="`+srvURL+`/ep3.mp3" type="audio/mpeg"/></item>
  <item><title>Episode 2</title><pubDate>Sat, 26 Dec 2026 10:00:00 +0000</pubDate><enclosure url="`+srvURL+`/ep2.mp3" type="audio/mpeg"/></item>
  <item><title>Episode 1</title><pubDate>Fri, 25 Dec 2026 10:00:00 +0000</pubDate><enclosure url="`+srvURL+`/ep1.mp3" type="audio/mpeg"/></item>
</channel></rss>`)
		default:
			_, _ = io.WriteString(w, "mp3-bytes")
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	mediaRoot := t.TempDir()
	// Pre-create an old episode that should be pruned when MaxEpisodes=2
	showDir := filepath.Join(mediaRoot, "Podcasts", "Tech Talk Daily")
	_ = os.MkdirAll(showDir, 0o755)
	_ = os.WriteFile(filepath.Join(showDir, "2026-12-01 - Old Episode.mp3"), []byte("old"), 0o644)

	syncer := NewSyncer(srv.Client(), logging.NewRingLogger(50, io.Discard))
	res, err := syncer.syncPodcastRSS(context.Background(), config.MediaSource{
		ID:           "pod-1",
		Name:         "Tech Talk",
		Type:         config.MediaPodcastRSS,
		Enabled:      true,
		TargetFolder: "Podcasts",
		PodcastRSS: &config.PodcastRSSSource{
			FeedURL:     srv.URL + "/feed.xml",
			MaxEpisodes: 2,
		},
	}, mediaRoot)
	if err != nil {
		t.Fatalf("syncPodcastRSS failed: %v", err)
	}
	if res.FilesAdded != 2 || res.FilesRemoved != 1 {
		t.Fatalf("expected 2 added and 1 pruned, got %+v", res)
	}
}

func TestAudiobookshelfSync(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer abs-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/libraries/lib-1/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]string{{"id": "book-42"}},
			})
		case "/api/items/book-42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "book-42",
				"media": map[string]any{
					"metadata": map[string]string{"title": "Project Hail Mary", "authorName": "Andy Weir"},
					"audioFiles": []map[string]any{
						{"ino": "ino-1", "metadata": map[string]any{"filename": "01 - Chapter 1.m4b", "size": 9}},
					},
				},
			})
		case "/api/items/book-42/file/ino-1":
			_, _ = io.WriteString(w, "m4b-bytes")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mediaRoot := t.TempDir()
	syncer := NewSyncer(srv.Client(), logging.NewRingLogger(50, io.Discard))
	res, err := syncer.syncAudiobookshelf(context.Background(), config.MediaSource{
		ID:           "abs-1",
		Name:         "Audiobookshelf",
		Type:         config.MediaAudiobookshelf,
		Enabled:      true,
		TargetFolder: "Audiobooks",
		Audiobookshelf: &config.AudiobookshelfSource{
			ServerURL: srv.URL,
			APIKey:    "abs-secret",
			LibraryID: "lib-1",
		},
	}, mediaRoot)
	if err != nil {
		t.Fatalf("syncAudiobookshelf failed: %v", err)
	}
	if res.FilesAdded != 1 {
		t.Fatalf("expected 1 audiobook file added, got %+v", res)
	}
	gotPath := filepath.Join(mediaRoot, "Audiobooks", "Andy Weir", "Project Hail Mary", "01 - Chapter 1.m4a")
	if _, err := os.Stat(gotPath); err != nil {
		t.Fatalf("expected downloaded audiobook normalized to .m4a at %s: %v", gotPath, err)
	}
}

func TestSubsonicPlaylistSync(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/getPlaylists.view":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"subsonic-response": map[string]any{
					"status": "ok",
					"playlists": map[string]any{
						"playlist": []map[string]string{{"id": "pl-1", "name": "Road Trip"}},
					},
				},
			})
		case "/rest/getPlaylist.view":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"subsonic-response": map[string]any{
					"status": "ok",
					"playlist": map[string]any{
						"id":   "pl-1",
						"name": "Road Trip",
						"entry": []map[string]any{
							{"id": "tr-1", "title": "Midnight City", "artist": "M83", "suffix": "flac"},
						},
					},
				},
			})
		case "/rest/download.view":
			_, _ = io.WriteString(w, "flac-bytes")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mediaRoot := t.TempDir()
	syncer := NewSyncer(srv.Client(), logging.NewRingLogger(50, io.Discard))
	res, err := syncer.syncSubsonic(context.Background(), config.MediaSource{
		ID:           "sub-1",
		Name:         "Navidrome",
		Type:         config.MediaSubsonic,
		Enabled:      true,
		TargetFolder: "Playlists",
		Subsonic: &config.SubsonicSource{
			ServerURL:     srv.URL,
			Username:      "alan",
			Password:      "secret",
			PlaylistNames: []string{"Road Trip"},
		},
	}, mediaRoot)
	if err != nil {
		t.Fatalf("syncSubsonic failed: %v", err)
	}
	if res.FilesAdded != 1 {
		t.Fatalf("expected 1 track downloaded, got %+v", res)
	}
	gotPath := filepath.Join(mediaRoot, "Playlists", "Road Trip", "01 - M83 - Midnight City.flac")
	if _, err := os.Stat(gotPath); err != nil {
		t.Fatalf("expected downloaded playlist track at %s: %v", gotPath, err)
	}
}

func TestBuildYtDlpArgs(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	src := config.MediaSource{
		ID:   "yt-1",
		Name: "Chill Drive",
		Type: config.MediaYtDlp,
		YtDlp: &config.YtDlpSource{
			URL:          "https://music.youtube.com/playlist?list=PL123",
			AudioFormat:  "mp3",
			AudioQuality: "192K",
			MaxItems:     25,
		},
	}
	args, err := BuildYtDlpArgs(src, cfg, "/mnt/teslamedia/Playlists/Chill Drive", "/data/state/yt-1.txt")
	if err != nil {
		t.Fatalf("BuildYtDlpArgs failed: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--extract-audio") || !strings.Contains(joined, "--download-archive /data/state/yt-1.txt") {
		t.Fatalf("unexpected yt-dlp args: %s", joined)
	}
}
