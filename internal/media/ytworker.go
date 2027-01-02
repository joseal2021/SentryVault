package media

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

// YTAutoGrabber powers interactive YouTube song/playlist search AND a background
// single-worker download queue that auto-grabs queued tracks (and watched YouTube
// playlists) straight into StagingDir without disconnecting USB from your Tesla.
type YTAutoGrabber struct {
	store     *config.Store
	playlists *YTPlaylistStore
	logger    *logging.RingLogger
	wakeCh    chan struct{}

	mu         sync.RWMutex
	paused     bool
	activeName string
}

func NewYTAutoGrabber(cfgStore *config.Store, plStore *YTPlaylistStore, logger *logging.RingLogger) *YTAutoGrabber {
	return &YTAutoGrabber{
		store:     cfgStore,
		playlists: plStore,
		logger:    logger,
		wakeCh:    make(chan struct{}, 1),
	}
}

func (g *YTAutoGrabber) Playlists() *YTPlaylistStore {
	return g.playlists
}

func (g *YTAutoGrabber) Wake() {
	select {
	case g.wakeCh <- struct{}{}:
	default:
	}
}

func (g *YTAutoGrabber) SetPaused(p bool) {
	g.mu.Lock()
	g.paused = p
	g.mu.Unlock()
	if !p {
		g.Wake()
	}
}

func (g *YTAutoGrabber) IsPaused() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.paused
}

// Start launches the background Auto-Grab worker and periodic YouTube playlist watcher.
func (g *YTAutoGrabber) Start(ctx context.Context) {
	go func() {
		watchTicker := time.NewTicker(15 * time.Minute)
		defer watchTicker.Stop()
		schedTicker := time.NewTicker(60 * time.Second)
		defer schedTicker.Stop()

		for {
			cfg := g.store.Get()
			inWindow := !cfg.Sync.ScheduleEnabled || !cfg.Sync.ScheduleApplyMedia || cfg.Sync.InSyncWindow(time.Now())
			if !g.IsPaused() && inWindow {
				g.processAllQueued(ctx)
			}

			select {
			case <-ctx.Done():
				return
			case <-g.wakeCh:
			case <-schedTicker.C:
			case <-watchTicker.C:
				c := g.store.Get()
				if !g.IsPaused() && (!c.Sync.ScheduleEnabled || !c.Sync.ScheduleApplyMedia || c.Sync.InSyncWindow(time.Now())) {
					g.CheckWatchedPlaylists(ctx)
				}
			}
		}
	}()
}

// Search queries YouTube (defaulting to regular/playlist mode for URLs, or YouTube Music
// Songs-only when called via SearchWithOptions with musicOnly=true).
func (g *YTAutoGrabber) Search(ctx context.Context, query string, limit int) ([]SearchResult, bool, error) {
	return g.SearchWithOptions(ctx, query, limit, true)
}

// SearchWithOptions queries YouTube Music's Songs-only API first when musicOnly is true
// (returning pure studio audio tracks without music-video intro dialogues/skits),
// falling back seamlessly to yt-dlp when searching direct URLs, when musicOnly is false,
// or if the YouTube Music API is unreachable.
func (g *YTAutoGrabber) SearchWithOptions(ctx context.Context, query string, limit int, musicOnly bool) ([]SearchResult, bool, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, false, errors.New("search query is required")
	}

	isURL := strings.HasPrefix(strings.ToLower(query), "http://") || strings.HasPrefix(strings.ToLower(query), "https://")
	if isURL {
		cleanURL, err := ValidateHTTPURL(query)
		if err != nil {
			return nil, false, err
		}
		query = cleanURL
		if limit <= 0 || limit > 200 {
			limit = 200
		}
	} else {
		if limit <= 0 || limit > 25 {
			limit = 12
		}
	}

	// Fast path: Pure YouTube Music Songs-only search (studio audio, exact artist/album, square 600px art)
	if !isURL && musicOnly {
		if songs, err := SearchYouTubeMusicSongs(ctx, nil, "", query, limit); err == nil && len(songs) > 0 {
			return songs, false, nil
		}
	}

	cfg := g.store.Get()
	bin := ResolveYtDlpBinary(cfg)

	// If yt-dlp isn't installed and we're in mock mode, return realistic demo results
	if _, lookErr := exec.LookPath(bin); lookErr != nil {
		if cfg.Device.MockMode {
			return mockSearchResults(query), true, nil
		}
		return nil, false, fmt.Errorf("%q is not installed on this system (install yt-dlp to enable YouTube search)", bin)
	}

	target := query
	if !isURL {
		if musicOnly {
			target = fmt.Sprintf("ytsearch%d:%s official audio", limit, query)
		} else {
			target = fmt.Sprintf("ytsearch%d:%s", limit, query)
		}
	}

	timeout := 25 * time.Second
	if isURL {
		timeout = 45 * time.Second
	}
	searchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{
		"--flat-playlist",
		"--dump-json",
		"--no-warnings",
		"--ignore-errors",
		"--playlist-end", strconv.Itoa(limit),
		"--",
		target,
	}
	out, err := exec.CommandContext(searchCtx, bin, args...).Output()
	if err != nil && len(out) == 0 {
		if cfg.Device.MockMode {
			return mockSearchResults(query), true, nil
		}
		return nil, false, fmt.Errorf("yt-dlp search failed: %w", err)
	}

	parsed := ParseYtDlpFlatJSON(string(out))
	if !isURL && musicOnly {
		parsed = RankMusicOnlyResults(parsed)
	}
	return parsed, false, nil
}

// CheckWatchedPlaylists checks every playlist that has an AutoWatchURL linked and automatically
// enqueues any newly added YouTube tracks for auto-grabbing.
func (g *YTAutoGrabber) CheckWatchedPlaylists(ctx context.Context) int {
	totalAdded := 0
	for _, pl := range g.playlists.List() {
		if strings.TrimSpace(pl.AutoWatchURL) == "" {
			continue
		}
		items, _, err := g.Search(ctx, pl.AutoWatchURL, 200)
		if err != nil {
			if g.logger != nil {
				g.logger.Warn("yt-grab", "Auto-watch check failed for %q: %v", pl.Name, err)
			}
			continue
		}
		added, err := g.playlists.AddTracks(pl.ID, items)
		g.playlists.MarkPlaylistChecked(pl.ID)
		if err == nil && added > 0 {
			totalAdded += added
			if g.logger != nil {
				g.logger.Info("yt-grab", "Auto-watch found %d new track(s) for playlist %q", added, pl.Name)
			}
		}
	}
	if totalAdded > 0 {
		g.Wake()
	}
	return totalAdded
}

func (g *YTAutoGrabber) processAllQueued(ctx context.Context) {
	for {
		if g.IsPaused() {
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}

		pl, tr, ok := g.playlists.NextQueued()
		if !ok {
			return
		}
		g.downloadTrack(ctx, pl, tr)
	}
}

var (
	ytdlpPctRe   = regexp.MustCompile(`\[download\]\s+([0-9]+(?:\.[0-9]+)?)%`)
	ytdlpSpeedRe = regexp.MustCompile(`\bat\s+(\S+/s)`)
)

func (g *YTAutoGrabber) downloadTrack(ctx context.Context, pl ManagedPlaylist, tr PlaylistTrack) {
	cfg := g.store.Get()
	plFolder := sanitizeSegment(pl.Name)
	if plFolder == "" {
		plFolder = "Playlist"
	}
	destDir := filepath.Join(cfg.Media.StagingDir, "Playlists", plFolder)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", err.Error())
		return
	}

	audioFmt, err := ValidateYtDlpAudioFormat(pl.AudioFormat)
	if err != nil {
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", err.Error())
		return
	}
	quality, err := ValidateYtDlpAudioQuality(pl.AudioQuality)
	if err != nil {
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", err.Error())
		return
	}
	cleanURL, err := ValidateHTTPURL(tr.URL)
	if err != nil {
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", err.Error())
		return
	}

	// Clean YouTube title/artist so filenames & Tesla ID3 tags look crisp
	clean := CleanTrackMetadata(tr.Title, tr.Artist, "", "")
	trackNum := g.playlists.TrackIndex(pl.ID, tr.VideoID)
	if clean.Title != tr.Title || clean.Artist != tr.Artist {
		_, _, _, _ = g.playlists.UpdateTrackMetadata(pl.ID, tr.VideoID, clean.Title, clean.Artist)
	}

	stem := buildOrderedTrackStem(trackNum, clean.Artist, clean.Title, tr.VideoID)
	finalName := stem + "." + audioFmt
	finalPath := filepath.Join(destDir, finalName)
	relPath := filepath.ToSlash(filepath.Join("Playlists", plFolder, finalName))

	g.playlists.UpdateTrackProgress(pl.ID, tr.VideoID, 1, "")
	if g.logger != nil {
		g.logger.Info("yt-grab", "Auto-grabbing %q by %s -> %s", clean.Title, clean.Artist, relPath)
	}

	bin := ResolveYtDlpBinary(cfg)

	// In mock mode when yt-dlp isn't installed, simulate a smooth progressive download
	if _, lookErr := exec.LookPath(bin); lookErr != nil {
		if cfg.Device.MockMode {
			for _, pct := range []float64{25, 55, 85, 100} {
				select {
				case <-ctx.Done():
					return
				case <-time.After(220 * time.Millisecond):
				}
				g.playlists.UpdateTrackProgress(pl.ID, tr.VideoID, pct, "3.2MiB/s")
			}
			_ = os.WriteFile(finalPath, []byte("mock-audio-data-"+tr.VideoID), 0o644)
			_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackReady, relPath, "")
			if g.logger != nil {
				g.logger.Info("yt-grab", "Ready for car (mock): %s", relPath)
			}
			return
		}
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", "yt-dlp not installed")
		return
	}

	// Escape literal '%' as '%%' so song titles like "100% Pure Love" aren't interpreted as yt-dlp template fields
	escapedDir := strings.ReplaceAll(destDir, "%", "%%")
	escapedStem := strings.ReplaceAll(stem, "%", "%%")
	outTemplate := filepath.Join(escapedDir, escapedStem+".%(ext)s")
	args := []string{
		"--format", "bestaudio/best",
		"--extract-audio",
		"--audio-format", audioFmt,
		"--audio-quality", quality,
		"--add-metadata",
		"--embed-thumbnail",
		"--no-playlist",
		"--newline",
		"--no-warnings",
		"--output", outTemplate,
	}
	if strings.TrimSpace(cfg.Media.FFmpegBinary) != "" && cfg.Media.FFmpegBinary != "ffmpeg" {
		args = append(args, "--ffmpeg-location", cfg.Media.FFmpegBinary)
	}
	args = append(args, "--", cleanURL)

	dlCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(dlCtx, bin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", err.Error())
		return
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", err.Error())
		return
	}

	var lastLine string
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			lastLine = line
		}
		if pct, spd, ok := ParseYtDlpProgressLine(line); ok {
			g.playlists.UpdateTrackProgress(pl.ID, tr.VideoID, pct, spd)
		}
	}

	if err := cmd.Wait(); err != nil {
		msg := err.Error()
		if lastLine != "" {
			msg = lastLine
		}
		_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackError, "", msg)
		if g.logger != nil {
			g.logger.Warn("yt-grab", "Failed %q: %s", clean.Title, msg)
		}
		return
	}

	// Download & center-crop YouTube thumbnail to a crisp 600x600 square JPEG for Tesla's Now Playing art
	coverPath := g.fetchSquareSongCover(ctx, cfg.Media.FFmpegBinary, destDir, tr.VideoID, tr.Thumbnail)
	if coverPath != "" {
		defer os.Remove(coverPath)
		// Also save a folder cover.jpg for the playlist if one doesn't exist yet
		folderCover := filepath.Join(destDir, "cover.jpg")
		if _, err := os.Stat(folderCover); errors.Is(err, os.ErrNotExist) {
			_, _ = copyFileAtomic(coverPath, folderCover)
		}
	}

	// Rewrite clean ID3v2.3 / MP4 tags + embedded square front cover (zero audio re-encoding)
	if retagErr := RetagAudioWithTags(ctx, cfg.Media.FFmpegBinary, finalPath, AudioTags{
		Title:       clean.Title,
		Artist:      clean.Artist,
		Album:       pl.Name,
		AlbumArtist: clean.Artist,
		Genre:       "Music",
		TrackNum:    trackNum,
		TrackTotal:  len(pl.Tracks),
		CoverPath:   coverPath,
	}); retagErr != nil && g.logger != nil {
		g.logger.Warn("yt-grab", "ID3 retag warning for %q: %v", clean.Title, retagErr)
	}

	_ = g.playlists.SetTrackState(pl.ID, tr.VideoID, TrackReady, relPath, "")
	if g.logger != nil {
		g.logger.Info("yt-grab", "Downloaded and tagged %q by %s -> %s (cover=%v)", clean.Title, clean.Artist, relPath, coverPath != "")
	}
}

func (g *YTAutoGrabber) fetchSquareSongCover(ctx context.Context, ffmpegBin, destDir, videoID, thumbURL string) string {
	candidates := []string{}
	// Prefer official square YouTube Music studio cover art first when available
	if strings.Contains(thumbURL, "googleusercontent.com") {
		candidates = append(candidates, UpgradeYTMusicThumbURL(thumbURL))
	}
	if len(videoID) == 11 {
		candidates = append(candidates,
			fmt.Sprintf("https://i.ytimg.com/vi/%s/maxresdefault.jpg", videoID),
			fmt.Sprintf("https://i.ytimg.com/vi/%s/hqdefault.jpg", videoID),
		)
	}
	if u := strings.TrimSpace(thumbURL); u != "" && !strings.Contains(u, "googleusercontent.com") {
		candidates = append(candidates, u)
	}
	if len(candidates) == 0 {
		return ""
	}

	client := &http.Client{Timeout: 12 * time.Second}
	rawPath := filepath.Join(destDir, ".thumb-raw-"+sanitizeSegment(videoID)+".img")
	dstJPEG := filepath.Join(destDir, ".thumb-sq-"+sanitizeSegment(videoID)+".jpg")
	defer os.Remove(rawPath)

	for _, u := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode >= 300 {
			resp.Body.Close()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		resp.Body.Close()
		if err != nil || len(data) < 2048 {
			continue
		}
		if os.WriteFile(rawPath, data, 0o644) != nil {
			continue
		}
		if err := PrepareCoverJPEG(ctx, ffmpegBin, rawPath, dstJPEG, true); err == nil {
			return dstJPEG
		}
	}
	return ""
}

// EditTrackMetadata updates a track's Title & Artist in the playlist store, renames its staged
// audio file if present, and rewrites its embedded ID3/MP4 tags immediately.
func (g *YTAutoGrabber) EditTrackMetadata(ctx context.Context, playlistID, videoID, title, artist string) (PlaylistTrack, error) {
	pl, tr, trackNum, err := g.playlists.UpdateTrackMetadata(playlistID, videoID, title, artist)
	if err != nil {
		return PlaylistTrack{}, err
	}

	cfg := g.store.Get()
	if tr.FileRelPath != "" {
		oldFull := filepath.Join(cfg.Media.StagingDir, filepath.FromSlash(tr.FileRelPath))
		if _, statErr := os.Stat(oldFull); statErr == nil {
			ext := filepath.Ext(oldFull)
			plFolder := sanitizeSegment(pl.Name)
			if plFolder == "" {
				plFolder = "Playlist"
			}
			newName := buildOrderedTrackStem(trackNum, tr.Artist, tr.Title, tr.VideoID) + ext
			newRel := filepath.ToSlash(filepath.Join("Playlists", plFolder, newName))
			newFull := filepath.Join(cfg.Media.StagingDir, filepath.FromSlash(newRel))

			if newFull != oldFull {
				if os.Rename(oldFull, newFull) == nil {
					tr.FileRelPath = newRel
					_ = g.playlists.SetTrackState(playlistID, videoID, tr.Status, newRel, "")
				} else {
					newFull = oldFull
				}
			}
			_ = RetagAudioFile(ctx, cfg.Media.FFmpegBinary, newFull, tr.Title, tr.Artist, pl.Name, trackNum)
		}
	}
	return tr, nil
}

func ParseYtDlpProgressLine(line string) (float64, string, bool) {
	m := ytdlpPctRe.FindStringSubmatch(line)
	if len(m) < 2 {
		return 0, "", false
	}
	pct, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, "", false
	}
	speed := ""
	if sm := ytdlpSpeedRe.FindStringSubmatch(line); len(sm) >= 2 {
		speed = sm[1]
	}
	return pct, speed, true
}

// ParseYtDlpFlatJSON parses newline-delimited JSON emitted by `yt-dlp --flat-playlist --dump-json`.
func ParseYtDlpFlatJSON(raw string) []SearchResult {
	var results []SearchResult
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var item struct {
			ID         string   `json:"id"`
			Title      string   `json:"title"`
			Track      string   `json:"track"`
			Artist     string   `json:"artist"`
			Artists    []string `json:"artists"`
			Channel    string   `json:"channel"`
			Uploader   string   `json:"uploader"`
			Duration   float64  `json:"duration"`
			Thumbnail  string   `json:"thumbnail"`
			Thumbnails []struct {
				URL string `json:"url"`
			} `json:"thumbnails"`
			WebpageURL string `json:"webpage_url"`
			URL        string `json:"url"`
		}
		if json.Unmarshal([]byte(line), &item) != nil || item.ID == "" {
			continue
		}
		// Skip private/deleted placeholder entries in YouTube playlists
		lowerTitle := strings.ToLower(strings.TrimSpace(item.Title))
		if lowerTitle == "[deleted video]" || lowerTitle == "[private video]" || lowerTitle == "[unavailable video]" {
			continue
		}
		rawChannel := item.Channel
		if rawChannel == "" {
			rawChannel = item.Uploader
		}
		ytArtist := item.Artist
		if ytArtist == "" && len(item.Artists) > 0 {
			ytArtist = strings.Join(item.Artists, ", ")
		}
		cleaned := CleanTrackMetadata(item.Title, rawChannel, item.Track, ytArtist)

		thumb := item.Thumbnail
		if thumb == "" && len(item.Thumbnails) > 0 {
			thumb = item.Thumbnails[len(item.Thumbnails)-1].URL
		}
		if thumb == "" && len(item.ID) == 11 {
			thumb = fmt.Sprintf("https://i.ytimg.com/vi/%s/mqdefault.jpg", item.ID)
		}
		u := item.WebpageURL
		if u == "" {
			if strings.HasPrefix(item.URL, "http") {
				u = item.URL
			} else {
				u = "https://www.youtube.com/watch?v=" + item.ID
			}
		}
		results = append(results, SearchResult{
			VideoID:     item.ID,
			Title:       cleaned.Title,
			Artist:      cleaned.Artist,
			DurationSec: int(item.Duration),
			Thumbnail:   thumb,
			URL:         u,
		})
	}
	return results
}

func buildOrderedTrackStem(trackNum int, artist, title, fallbackID string) string {
	stem := buildTrackStem(artist, title, fallbackID)
	if trackNum > 0 {
		return fmt.Sprintf("%02d - %s", trackNum, stem)
	}
	return stem
}

func buildTrackStem(artist, title, fallbackID string) string {
	a := sanitizeSegment(artist)
	t := sanitizeSegment(title)
	if a != "" && t != "" {
		if strings.Contains(strings.ToLower(t), strings.ToLower(a)) {
			return t
		}
		return a + " - " + t
	}
	if t != "" {
		return t
	}
	return sanitizeSegment(fallbackID)
}

func mockSearchResults(query string) []SearchResult {
	q := strings.TrimSpace(query)
	return []SearchResult{
		{
			VideoID:     "dQw4w9WgXcQ",
			Title:       q + " (Official Audio)",
			Artist:      "Featured Artist",
			DurationSec: 214,
			Thumbnail:   "https://i.ytimg.com/vi/dQw4w9WgXcQ/mqdefault.jpg",
			URL:         "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		},
		{
			VideoID:     "4NRXx6U8ABQ",
			Title:       q + " - Night Drive Remix",
			Artist:      "Synthwave Radio",
			DurationSec: 248,
			Thumbnail:   "https://i.ytimg.com/vi/4NRXx6U8ABQ/mqdefault.jpg",
			URL:         "https://www.youtube.com/watch?v=4NRXx6U8ABQ",
		},
		{
			VideoID:     "fJ9rUzIMcZQ",
			Title:       q + " (Live Acoustic Session)",
			Artist:      "Studio Sessions",
			DurationSec: 312,
			Thumbnail:   "https://i.ytimg.com/vi/fJ9rUzIMcZQ/mqdefault.jpg",
			URL:         "https://www.youtube.com/watch?v=fJ9rUzIMcZQ",
		},
	}
}
