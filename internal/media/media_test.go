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
	"time"
	"unicode/utf8"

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

	// Reject deleting staging root "." or traversal paths
	for _, bad := range []string{"", ".", "..", "../outside.mp3", "/etc/passwd", `\evil.mp3`} {
		if err := DeleteStagedFile(staging, bad); err == nil {
			t.Fatalf("expected DeleteStagedFile(%q) to be rejected", bad)
		}
	}
}

func TestFlushStagingSkipsPartialsAndActiveDownloads(t *testing.T) {
	base := t.TempDir()
	staging := filepath.Join(base, "staging")
	mediaRoot := filepath.Join(base, "music_drive")

	// Partial/temp files must never be listed or flushed
	_ = os.MkdirAll(filepath.Join(staging, "Playlists", "Mix"), 0o755)
	_ = os.WriteFile(filepath.Join(staging, "Playlists", "Mix", "dl.part"), []byte("partial"), 0o644)
	_ = os.WriteFile(filepath.Join(staging, "Playlists", "Mix", "dl.ytdl"), []byte("ytdl"), 0o644)
	_ = os.WriteFile(filepath.Join(staging, "Playlists", "Mix", ".hidden.mp3"), []byte("dot"), 0o644)

	// Completed file in a book currently ABSDownloading must be skipped
	absStore, err := NewABSStore(filepath.Join(base, "abs.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = absStore.QueueBooks([]ABSBookSummary{{ItemID: "b1", Title: "Dune", Author: "Frank Herbert", NumFiles: 2}})
	absStore.SetBookFolder("b1", "Audiobooks/Dune")
	absStore.UpdateProgress("b1", 1, 2, 50)
	_ = os.MkdirAll(filepath.Join(staging, "Audiobooks", "Dune"), 0o755)
	_ = os.WriteFile(filepath.Join(staging, "Audiobooks", "Dune", "01 - Ch1.m4a"), []byte("ch1"), 0o644)

	// Active downloading YT track must be skipped; ready YT track must flush and flip to synced
	ytStore, err := NewYTPlaylistStore(filepath.Join(base, "yt.json"))
	if err != nil {
		t.Fatal(err)
	}
	pl, err := ytStore.CreatePlaylist("Mix", "mp3", "192K", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ytStore.AddTracks(pl.ID, []SearchResult{
		{VideoID: "vid11111111", Title: "Active", Artist: "A"},
		{VideoID: "vid22222222", Title: "Done", Artist: "B"},
	})
	_ = ytStore.SetTrackState(pl.ID, "vid11111111", TrackDownloading, "Playlists/Mix/01 - A - Active.mp3", "")
	_ = ytStore.SetTrackState(pl.ID, "vid22222222", TrackReady, "Playlists/Mix/02 - B - Done.mp3", "")
	_ = os.WriteFile(filepath.Join(staging, "Playlists", "Mix", "01 - A - Active.mp3"), []byte("wip"), 0o644)
	_ = os.WriteFile(filepath.Join(staging, "Playlists", "Mix", "02 - B - Done.mp3"), []byte("done"), 0o644)

	syncer := NewSyncer(nil, logging.NewRingLogger(50, io.Discard))
	syncer.SetABSStore(absStore)
	syncer.SetYTPlaylists(ytStore)

	moved, _, err := syncer.FlushStaging(staging, mediaRoot)
	if err != nil {
		t.Fatalf("FlushStaging failed: %v", err)
	}
	if moved != 1 {
		t.Fatalf("expected only 1 completed file flushed, got %d", moved)
	}
	if _, err := os.Stat(filepath.Join(mediaRoot, "Playlists", "Mix", "02 - B - Done.mp3")); err != nil {
		t.Fatalf("expected completed track flushed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mediaRoot, "Playlists", "Mix", "01 - A - Active.mp3")); !os.IsNotExist(err) {
		t.Fatalf("active downloading track must not be flushed")
	}
	if _, err := os.Stat(filepath.Join(mediaRoot, "Audiobooks", "Dune", "01 - Ch1.m4a")); !os.IsNotExist(err) {
		t.Fatalf("active downloading audiobook must not be flushed")
	}
	if _, err := os.Stat(filepath.Join(mediaRoot, "Playlists", "Mix", "dl.part")); !os.IsNotExist(err) {
		t.Fatalf(".part file must not be flushed")
	}
	// Check track statuses updated precisely
	gotPL := ytStore.List()[0]
	for _, tr := range gotPL.Tracks {
		if tr.VideoID == "vid11111111" && tr.Status != TrackDownloading {
			t.Fatalf("expected active track to remain downloading, got %s", tr.Status)
		}
		if tr.VideoID == "vid22222222" && tr.Status != TrackSynced {
			t.Fatalf("expected flushed track to become synced, got %s", tr.Status)
		}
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
	gotPath := filepath.Join(mediaRoot, "Audiobooks", "Project Hail Mary", "01 - Chapter 1.m4a")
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
	if !strings.Contains(joined, "--extract-audio") || !strings.Contains(joined, "--download-archive /data/state/yt-1.txt") || !strings.Contains(joined, "-- https://music.youtube.com/playlist?list=PL123") {
		t.Fatalf("unexpected yt-dlp args: %s", joined)
	}

	// Reject flag injection, non-HTTP URLs, and invalid format/quality
	badCases := []config.YtDlpSource{
		{URL: "--exec=id"},
		{URL: "file:///etc/passwd"},
		{URL: "https://youtube.com/watch?v=1", AudioFormat: "mp3;rm"},
		{URL: "https://youtube.com/watch?v=1", AudioQuality: "--exec"},
	}
	for _, bc := range badCases {
		badSrc := src
		badSrc.YtDlp = &bc
		if _, err := BuildYtDlpArgs(badSrc, cfg, "/tmp/out", "/tmp/a.txt"); err == nil {
			t.Fatalf("expected BuildYtDlpArgs to reject %+v", bc)
		}
	}
}

func TestABSStoreHostSwapClearsRedactedAPIKey(t *testing.T) {
	st, err := NewABSStore(filepath.Join(t.TempDir(), "abs.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveConnection(ABSConnection{ServerURL: "http://192.168.0.95:13378", APIKey: "secret-abs-token"}); err != nil {
		t.Fatal(err)
	}
	// Same host preserves redacted key
	if err := st.SaveConnection(ABSConnection{ServerURL: "http://192.168.0.95:13378/", APIKey: config.RedactedSecret}); err != nil {
		t.Fatal(err)
	}
	if got := st.GetConnection().APIKey; got != "secret-abs-token" {
		t.Fatalf("expected APIKey preserved on same host, got %q", got)
	}
	// Swapped host clears redacted key
	if err := st.SaveConnection(ABSConnection{ServerURL: "http://evil.attacker.com", APIKey: config.RedactedSecret}); err != nil {
		t.Fatal(err)
	}
	if got := st.GetConnection().APIKey; got != "" {
		t.Fatalf("expected APIKey cleared when ServerURL changed, got %q", got)
	}
}

func TestTier3StallTimeoutUTF8AndPercentEscape(t *testing.T) {
	// 1. UTF-8 rune-safe truncation in sanitizeSegment
	longIndic := strings.Repeat("ക", 120) // 3-byte UTF-8 rune x 120 = 360 bytes
	san := sanitizeSegment(longIndic)
	if !utf8.ValidString(san) {
		t.Fatalf("sanitizeSegment produced invalid UTF-8: %x", san)
	}
	if utf8.RuneCountInString(san) != 100 {
		t.Fatalf("expected 100 runes after truncation, got %d", utf8.RuneCountInString(san))
	}

	// 2. Percent signs in targetDir escaped for yt-dlp --output
	cfg := config.DefaultConfig(t.TempDir())
	args, err := BuildYtDlpArgs(config.MediaSource{
		ID:   "yt-pct",
		Name: "100% Hits",
		Type: config.MediaYtDlp,
		YtDlp: &config.YtDlpSource{
			URL: "https://music.youtube.com/playlist?list=PLPCT",
		},
	}, cfg, "/mnt/teslamedia/Playlists/100% Hits", "/data/state/yt-pct.txt")
	if err != nil {
		t.Fatalf("BuildYtDlpArgs failed: %v", err)
	}
	foundEscaped := false
	for _, a := range args {
		if strings.Contains(a, "100%% Hits") {
			foundEscaped = true
		}
	}
	if !foundEscaped {
		t.Fatalf("expected %% escaped as %%%% in yt-dlp output template, got %v", args)
	}

	// 3. copyWithStallTimeout aborts stalled stream but permits slow steady stream
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("chunk1"))
		// Stall forever without closing pw
	}()
	var dst strings.Builder
	_, err = copyWithStallTimeout(context.Background(), &dst, pr, 80*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("expected stall error, got %v", err)
	}
	_ = pw.Close()

	// Steady stream sending 4 chunks every 40ms (total 160ms > 90ms stallTimeout) must succeed
	pr2, pw2 := io.Pipe()
	go func() {
		for i := 0; i < 4; i++ {
			time.Sleep(40 * time.Millisecond)
			_, _ = pw2.Write([]byte("ok"))
		}
		_ = pw2.Close()
	}()
	var dst2 strings.Builder
	n, err := copyWithStallTimeout(context.Background(), &dst2, pr2, 90*time.Millisecond)
	if err != nil || n != 8 || dst2.String() != "okokokok" {
		t.Fatalf("expected steady slow stream to succeed, got n=%d out=%q err=%v", n, dst2.String(), err)
	}
}
