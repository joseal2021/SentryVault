package media

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

func TestNormalizeTeslaAudiobookExtAndFilename(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Dune.m4b", "Dune.m4a"},
		{"Book.M4B", "Book.m4a"},
		{"Chapter 1.m4a", "Chapter 1.m4a"},
		{"Track 01.mp3", "Track 01.mp3"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeTeslaAudiobookFilename(tc.in); got != tc.want {
			t.Fatalf("NormalizeTeslaAudiobookFilename(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeChaptersAndFilenames(t *testing.T) {
	raw := []AudioChapter{
		{Start: 120, End: 0, Title: "Chapter Two"},
		{Start: 0, End: 0, Title: "Prologue"},
		{Start: 240, End: 360, Title: ""},
		{Start: 50, End: 50.1, Title: "Tiny Invalid"},
	}
	got := NormalizeChapters(raw, 360)
	if len(got) != 3 {
		t.Fatalf("expected 3 normalized chapters, got %+v", got)
	}
	if got[0].Title != "Prologue" || got[0].End != 50 {
		t.Fatalf("unexpected chapter 0: %+v", got[0])
	}
	if got[1].Title != "Chapter Two" || got[1].End != 240 {
		t.Fatalf("unexpected chapter 1: %+v", got[1])
	}
	if got[2].Title != "Chapter 3" || got[2].End != 360 {
		t.Fatalf("unexpected chapter 2: %+v", got[2])
	}

	if fn := ChapterOutputFilename(1, 12, "The Boy Who Lived", ".m4b"); fn != "01 - The Boy Who Lived.m4a" {
		t.Fatalf("unexpected chapter filename: %q", fn)
	}
	if fn := ChapterOutputFilename(7, 120, "007 - Already Numbered", ".m4a"); fn != "007 - Already Numbered.m4a" {
		t.Fatalf("unexpected 3-digit filename: %q", fn)
	}
}

func TestABSConnectionSplitChaptersDefault(t *testing.T) {
	var conn ABSConnection
	if !conn.ShouldSplitChapters() {
		t.Fatalf("expected SplitChapters to default to true")
	}
	san := conn.Sanitized()
	if san.SplitChapters == nil || !*san.SplitChapters {
		t.Fatalf("expected Sanitized() to expose split_chapters=true")
	}

	off := false
	conn.SplitChapters = &off
	if conn.ShouldSplitChapters() {
		t.Fatalf("expected explicit false to disable chapter splitting")
	}
}

func TestSplitAudiobookChaptersAndABSGrabRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH; skipping real ffmpeg chapter split test")
	}

	tmp := t.TempDir()
	// 1. Generate a 6-second synthetic AAC audiobook (.m4b) with embedded chapters + cover JPEG
	metaPath := filepath.Join(tmp, "chapters.txt")
	ffmeta := `;FFMETADATA1
[CHAPTER]
TIMEBASE=1/1000
START=0
END=2000
title=Opening

[CHAPTER]
TIMEBASE=1/1000
START=2000
END=4000
title=Middle

[CHAPTER]
TIMEBASE=1/1000
START=4000
END=6000
title=Finale
`
	if err := os.WriteFile(metaPath, []byte(ffmeta), 0o644); err != nil {
		t.Fatalf("write ffmeta: %v", err)
	}

	srcBook := filepath.Join(tmp, "book.m4b")
	if out, err := exec.Command("ffmpeg",
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6",
		"-i", metaPath,
		"-map", "0:a", "-map_metadata", "1",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "ipod", srcBook,
	).CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic m4b failed: %v (%s)", err, string(out))
	}

	coverPath := filepath.Join(tmp, "cover.jpg")
	if out, err := exec.Command("ffmpeg",
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "color=c=navy:s=200x200:d=1",
		"-frames:v", "1", coverPath,
	).CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic cover failed: %v (%s)", err, string(out))
	}

	// 2. Verify ffprobe fallback reads embedded chapters from the .m4b file
	if _, err := exec.LookPath("ffprobe"); err == nil {
		probed, err := ProbeAudioChapters(context.Background(), "ffmpeg", srcBook)
		if err != nil || len(probed) != 3 {
			t.Fatalf("expected 3 probed chapters, got %+v err=%v", probed, err)
		}
		if probed[0].Title != "Opening" || probed[2].Title != "Finale" {
			t.Fatalf("unexpected probed chapter titles: %+v", probed)
		}
	}

	// 3. End-to-end ABSAutoGrabber downloadBook test with mock Audiobookshelf HTTP server
	bookBytes, _ := os.ReadFile(srcBook)
	coverBytes, _ := os.ReadFile(coverPath)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/items/hp-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "hp-1",
				"media": map[string]any{
					"duration":  6.0,
					"coverPath": "/cover.jpg",
					"metadata": map[string]any{
						"title":         "Philosopher's Stone",
						"authorName":    "J.K. Rowling",
						"publishedYear": "1997",
					},
					"audioFiles": []map[string]any{
						{"ino": "file-1", "duration": 6.0, "metadata": map[string]any{"filename": "hp1.m4b", "size": len(bookBytes)}},
					},
					"chapters": []map[string]any{
						{"id": 0, "start": 0.0, "end": 2.0, "title": "The Boy Who Lived"},
						{"id": 1, "start": 2.0, "end": 4.0, "title": "The Vanishing Glass"},
						{"id": 2, "start": 4.0, "end": 6.0, "title": "The Letters from No One"},
					},
				},
			})
		case "/api/items/hp-1/file/file-1":
			_, _ = w.Write(bookBytes)
		case "/api/items/hp-1/cover":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(coverBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfgDir := filepath.Join(tmp, "cfg")
	stagingDir := filepath.Join(tmp, "staging")
	cfg := config.DefaultConfig(cfgDir)
	cfg.Media.StagingDir = stagingDir
	cfg.Media.FFmpegBinary = "ffmpeg"

	cfgStore, err := config.NewStore(filepath.Join(cfgDir, "config.json"), cfg)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	absStore, err := NewABSStore(filepath.Join(cfgDir, "abs.json"))
	if err != nil {
		t.Fatalf("NewABSStore: %v", err)
	}
	if err := absStore.SaveConnection(ABSConnection{
		ServerURL: srv.URL,
		APIKey:    "secret-token",
	}); err != nil {
		t.Fatalf("SaveConnection: %v", err)
	}
	if _, err := absStore.QueueBooks([]ABSBookSummary{{
		ItemID:      "hp-1",
		Title:       "Philosopher's Stone",
		Author:      "J.K. Rowling",
		DurationSec: 6.0,
		NumFiles:    1,
		HasCover:    true,
	}}); err != nil {
		t.Fatalf("QueueBooks: %v", err)
	}

	grabber := NewABSAutoGrabber(cfgStore, absStore, srv.Client(), logging.NewRingLogger(50, io.Discard))
	queued, ok := absStore.NextQueued()
	if !ok {
		t.Fatalf("expected queued book")
	}
	grabber.downloadBook(context.Background(), queued)

	books := absStore.ListBooks()
	if len(books) != 1 || books[0].Status != ABSReady || books[0].NumFiles != 3 {
		t.Fatalf("expected ABSReady with 3 split chapter files, got %+v", books)
	}

	bookDir := filepath.Join(stagingDir, filepath.FromSlash(books[0].FolderRel))
	entries, err := os.ReadDir(bookDir)
	if err != nil {
		t.Fatalf("ReadDir bookDir: %v", err)
	}

	var m4aFiles []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			t.Fatalf("unexpected leftover hidden temp file: %s", name)
		}
		if strings.HasSuffix(name, ".m4b") {
			t.Fatalf("expected .m4b normalized to .m4a, found: %s", name)
		}
		if strings.HasSuffix(name, ".m4a") {
			m4aFiles = append(m4aFiles, name)
		}
	}
	if len(m4aFiles) != 3 {
		t.Fatalf("expected 3 .m4a chapter files, got %v", m4aFiles)
	}

	// Verify metadata & embedded cover stream on first chapter using ffprobe
	if _, err := exec.LookPath("ffprobe"); err == nil {
		ch1 := filepath.Join(bookDir, m4aFiles[0])
		out, err := exec.Command("ffprobe", "-v", "quiet", "-print_format", "json", "-show_streams", "-show_format", ch1).Output()
		if err != nil {
			t.Fatalf("ffprobe chapter 1 failed: %v", err)
		}
		var probe struct {
			Streams []struct {
				CodecType   string            `json:"codec_type"`
				CodecName   string            `json:"codec_name"`
				Disposition map[string]int    `json:"disposition"`
			} `json:"streams"`
			Format struct {
				Tags map[string]string `json:"tags"`
			} `json:"format"`
		}
		if err := json.Unmarshal(out, &probe); err != nil {
			t.Fatalf("parse ffprobe json: %v", err)
		}
		hasAAC, hasCover := false, false
		for _, st := range probe.Streams {
			if st.CodecType == "audio" && st.CodecName == "aac" {
				hasAAC = true
			}
			if st.CodecType == "video" && st.Disposition["attached_pic"] == 1 {
				hasCover = true
			}
		}
		if !hasAAC || !hasCover {
			t.Fatalf("expected AAC audio + attached_pic cover on split chapter, got streams=%+v", probe.Streams)
		}
		if probe.Format.Tags["title"] != "The Boy Who Lived" || probe.Format.Tags["artist"] != "J.K. Rowling" {
			t.Fatalf("unexpected tags on split chapter: %+v", probe.Format.Tags)
		}
	}
}

func TestNeedsTeslaTranscodeAndCleanChapterTitle(t *testing.T) {
	if need, _ := NeedsTeslaTranscode(AudioStreamInfo{CodecName: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6}, ".m4a"); !need {
		t.Fatalf("expected eac3 Dolby Atmos to require Tesla transcode")
	}
	if need, _ := NeedsTeslaTranscode(AudioStreamInfo{CodecName: "alac", Channels: 2}, ".m4a"); !need {
		t.Fatalf("expected alac to require Tesla transcode")
	}
	if need, _ := NeedsTeslaTranscode(AudioStreamInfo{CodecName: "aac", Profile: "LC", Channels: 6}, ".m4a"); !need {
		t.Fatalf("expected 6-channel surround AAC to require stereo downmix")
	}
	if need, reason := NeedsTeslaTranscode(AudioStreamInfo{CodecName: "aac", Profile: "LC", Channels: 2}, ".m4a"); need {
		t.Fatalf("expected stereo AAC-LC to stay lossless, got reason=%q", reason)
	}
	if need, reason := NeedsTeslaTranscode(AudioStreamInfo{CodecName: "mp3", Channels: 2}, ".mp3"); need {
		t.Fatalf("expected stereo MP3 to stay lossless, got reason=%q", reason)
	}

	if got := CleanChapterTitle("001", 1); got != "Chapter 1" {
		t.Fatalf("CleanChapterTitle(001) = %q, want Chapter 1", got)
	}
	if got := CleanChapterTitle("002", 2); got != "Chapter 2" {
		t.Fatalf("CleanChapterTitle(002) = %q, want Chapter 2", got)
	}
	if got := CleanChapterTitle("The Boy Who Lived", 1); got != "The Boy Who Lived" {
		t.Fatalf("CleanChapterTitle real title modified: %q", got)
	}
}

func TestDolbyAtmosEAC3AutoTranscodeRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not on PATH")
	}

	tmp := t.TempDir()
	srcEAC3 := filepath.Join(tmp, "atmos-book.m4a")
	if out, err := exec.Command("ffmpeg",
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "anullsrc=channel_layout=5.1:sample_rate=48000",
		"-t", "6",
		"-c:a", "eac3", "-b:a", "384k",
		"-f", "mp4", srcEAC3,
	).CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic eac3 m4a failed: %v (%s)", err, string(out))
	}

	coverPath := filepath.Join(tmp, "cover.jpg")
	if out, err := exec.Command("ffmpeg",
		"-y", "-v", "error",
		"-f", "lavfi", "-i", "color=c=crimson:s=200x200:d=1",
		"-frames:v", "1", coverPath,
	).CombinedOutput(); err != nil {
		t.Fatalf("generate cover failed: %v (%s)", err, string(out))
	}

	info, err := ProbeAudioStream(context.Background(), "ffmpeg", srcEAC3)
	if err != nil {
		t.Fatalf("ProbeAudioStream failed: %v", err)
	}
	if info.CodecName != "eac3" || info.Channels != 6 {
		t.Fatalf("expected 6ch eac3 source, got %+v", info)
	}

	// 1. Split + auto-transcode 6ch E-AC-3 into Stereo AAC-LC chapters with cleaned numeric titles
	outDir := filepath.Join(tmp, "split")
	_ = os.MkdirAll(outDir, 0o755)
	chapters := []AudioChapter{
		{Start: 0, End: 2, Title: "001"},
		{Start: 2, End: 4, Title: "002"},
		{Start: 4, End: 6, Title: "003"},
	}
	created, err := SplitAudiobookByChapters(context.Background(), "ffmpeg", srcEAC3, outDir, chapters, 6.0, AudioTags{
		Artist:      "J.K. Rowling",
		Album:       "Chamber of Secrets (Full-Cast Edition)",
		AlbumArtist: "J.K. Rowling",
		CoverPath:   coverPath,
	}, nil)
	if err != nil || len(created) != 3 {
		t.Fatalf("SplitAudiobookByChapters on eac3 failed: created=%v err=%v", created, err)
	}
	if filepath.Base(created[0]) != "01 - Chapter 1.m4a" {
		t.Fatalf("expected cleaned numeric chapter filename, got %q", filepath.Base(created[0]))
	}

	chInfo, err := ProbeAudioStream(context.Background(), "ffmpeg", created[0])
	if err != nil {
		t.Fatalf("ProbeAudioStream on split chapter failed: %v", err)
	}
	if chInfo.CodecName != "aac" || chInfo.Channels != 2 {
		t.Fatalf("expected Stereo AAC output from eac3 split, got %+v", chInfo)
	}

	// 2. Single-file RetagAudioWithTags auto-transcode on 6ch E-AC-3
	singleCopy := filepath.Join(tmp, "single.m4a")
	rawBytes, _ := os.ReadFile(srcEAC3)
	_ = os.WriteFile(singleCopy, rawBytes, 0o644)
	if err := RetagAudioWithTags(context.Background(), "ffmpeg", singleCopy, AudioTags{
		Title:     "Single Atmos Book",
		Artist:    "J.K. Rowling",
		Album:     "Single Atmos Book",
		CoverPath: coverPath,
	}); err != nil {
		t.Fatalf("RetagAudioWithTags on eac3 failed: %v", err)
	}
	reInfo, err := ProbeAudioStream(context.Background(), "ffmpeg", singleCopy)
	if err != nil {
		t.Fatalf("ProbeAudioStream on retagged eac3 failed: %v", err)
	}
	if reInfo.CodecName != "aac" || reInfo.Channels != 2 {
		t.Fatalf("expected Stereo AAC output from single-file retag, got %+v", reInfo)
	}
}
