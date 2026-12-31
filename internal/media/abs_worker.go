package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

// ABSAutoGrabber provides interactive Audiobookshelf login, library/collection/book browsing,
// cover-art proxying, and a background auto-grab worker that downloads audiobooks into
// StagingDir/Audiobooks/<Author>/<Book Title>/ with zero-padded chapter ordering for Tesla.
type ABSAutoGrabber struct {
	cfgStore *config.Store
	absStore *ABSStore
	client   *http.Client
	logger   *logging.RingLogger
	wakeCh   chan struct{}

	mu     sync.RWMutex
	paused bool
}

func NewABSAutoGrabber(cfgStore *config.Store, absStore *ABSStore, client *http.Client, logger *logging.RingLogger) *ABSAutoGrabber {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	return &ABSAutoGrabber{
		cfgStore: cfgStore,
		absStore: absStore,
		client:   client,
		logger:   logger,
		wakeCh:   make(chan struct{}, 1),
	}
}

func (g *ABSAutoGrabber) Store() *ABSStore {
	return g.absStore
}

func (g *ABSAutoGrabber) Wake() {
	select {
	case g.wakeCh <- struct{}{}:
	default:
	}
}

func (g *ABSAutoGrabber) SetPaused(p bool) {
	g.mu.Lock()
	g.paused = p
	g.mu.Unlock()
	if !p {
		g.Wake()
	}
}

func (g *ABSAutoGrabber) IsPaused() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.paused
}

// Start runs the background Audiobookshelf auto-grab queue and periodic "In Progress" / collection watcher.
func (g *ABSAutoGrabber) Start(ctx context.Context) {
	go func() {
		watchTicker := time.NewTicker(15 * time.Minute)
		defer watchTicker.Stop()

		for {
			if !g.IsPaused() {
				g.processAllQueued(ctx)
			}

			select {
			case <-ctx.Done():
				return
			case <-g.wakeCh:
			case <-watchTicker.C:
				if !g.IsPaused() {
					_, _ = g.CheckAutoGrabRules(ctx)
				}
			}
		}
	}()
}

// Login authenticates with an Audiobookshelf server using username + password
// and returns the user's API token (so users don't have to hunt for tokens manually).
func (g *ABSAutoGrabber) Login(ctx context.Context, serverURL, username, password string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if base == "" || strings.TrimSpace(username) == "" {
		return "", errors.New("server_url and username are required")
	}
	payload, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/login", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("connect to Audiobookshelf: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("Audiobookshelf login failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var parsed struct {
		User struct {
			Token string `json:"token"`
		} `json:"user"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return "", err
	}
	if parsed.User.Token == "" {
		return "", errors.New("Audiobookshelf login succeeded but returned no API token")
	}
	return parsed.User.Token, nil
}

// BrowseLibraries fetches libraries from the connected Audiobookshelf server.
func (g *ABSAutoGrabber) BrowseLibraries(ctx context.Context) ([]ABSLibraryInfo, error) {
	conn := g.absStore.GetConnection()
	if conn.ServerURL == "demo" && g.cfgStore.Get().Device.MockMode {
		return []ABSLibraryInfo{{ID: "lib-demo", Name: "Demo Audiobooks", MediaType: "book"}}, nil
	}
	if conn.ServerURL == "" || conn.APIKey == "" {
		return nil, errors.New("Audiobookshelf server URL and API token are required")
	}

	var resp struct {
		Libraries []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			MediaType string `json:"mediaType"`
		} `json:"libraries"`
	}
	if err := g.getJSON(ctx, conn, "/api/libraries", &resp); err != nil {
		return nil, err
	}

	out := make([]ABSLibraryInfo, 0, len(resp.Libraries))
	for _, l := range resp.Libraries {
		out = append(out, ABSLibraryInfo{ID: l.ID, Name: l.Name, MediaType: l.MediaType})
	}
	return out, nil
}

// BrowseCollections fetches collections for a given library.
func (g *ABSAutoGrabber) BrowseCollections(ctx context.Context, libraryID string) ([]ABSCollectionInfo, error) {
	conn := g.absStore.GetConnection()
	if conn.ServerURL == "demo" && g.cfgStore.Get().Device.MockMode {
		return []ABSCollectionInfo{{ID: "col-car", Name: "Car Queue", BookCount: 3}}, nil
	}
	if libraryID == "" {
		return []ABSCollectionInfo{}, nil
	}

	var resp struct {
		Results []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Books []any  `json:"books"`
		} `json:"results"`
	}
	if err := g.getJSON(ctx, conn, fmt.Sprintf("/api/libraries/%s/collections", libraryID), &resp); err != nil {
		return nil, err
	}

	out := make([]ABSCollectionInfo, 0, len(resp.Results))
	for _, c := range resp.Results {
		out = append(out, ABSCollectionInfo{ID: c.ID, Name: c.Name, BookCount: len(c.Books)})
	}
	return out, nil
}

// BrowseBooks lists audiobooks from a library, a collection, or "in_progress" items.
func (g *ABSAutoGrabber) BrowseBooks(ctx context.Context, mode, libraryID, collectionID, search string) ([]ABSBookSummary, error) {
	conn := g.absStore.GetConnection()
	if conn.ServerURL == "demo" && g.cfgStore.Get().Device.MockMode {
		return filterDemoBooks(mode, search), nil
	}
	if conn.ServerURL == "" || conn.APIKey == "" {
		return nil, errors.New("connect to Audiobookshelf first")
	}

	type rawBook struct {
		ID    string `json:"id"`
		Media struct {
			Metadata struct {
				Title      string `json:"title"`
				AuthorName string `json:"authorName"`
			} `json:"metadata"`
			CoverPath     string  `json:"coverPath"`
			Duration      float64 `json:"duration"`
			NumAudioFiles int     `json:"numAudioFiles"`
		} `json:"media"`
		Progress *struct {
			Progress   float64 `json:"progress"`
			IsFinished bool    `json:"isFinished"`
		} `json:"userMediaProgress"`
	}

	var items []rawBook
	switch mode {
	case "in_progress":
		var resp struct {
			LibraryItems []rawBook `json:"libraryItems"`
		}
		if err := g.getJSON(ctx, conn, "/api/me/items-in-progress", &resp); err != nil {
			return nil, err
		}
		items = resp.LibraryItems
	case "collection":
		if collectionID == "" {
			return nil, errors.New("collection_id is required")
		}
		var resp struct {
			Books []rawBook `json:"books"`
		}
		if err := g.getJSON(ctx, conn, fmt.Sprintf("/api/collections/%s", collectionID), &resp); err != nil {
			return nil, err
		}
		items = resp.Books
	default:
		if libraryID == "" {
			return nil, errors.New("library_id is required")
		}
		var resp struct {
			Results []rawBook `json:"results"`
		}
		if err := g.getJSON(ctx, conn, fmt.Sprintf("/api/libraries/%s/items?limit=100", libraryID), &resp); err != nil {
			return nil, err
		}
		items = resp.Results
	}

	q := strings.ToLower(strings.TrimSpace(search))
	out := make([]ABSBookSummary, 0, len(items))
	for _, it := range items {
		title := strings.TrimSpace(it.Media.Metadata.Title)
		author := strings.TrimSpace(it.Media.Metadata.AuthorName)
		if q != "" && !strings.Contains(strings.ToLower(title), q) && !strings.Contains(strings.ToLower(author), q) {
			continue
		}
		pct := 0.0
		finished := false
		if it.Progress != nil {
			pct = it.Progress.Progress * 100
			finished = it.Progress.IsFinished
		}
		out = append(out, ABSBookSummary{
			ItemID:      it.ID,
			Title:       title,
			Author:      author,
			DurationSec: it.Media.Duration,
			NumFiles:    it.Media.NumAudioFiles,
			ProgressPct: pct,
			InProgress:  mode == "in_progress" || (pct > 0 && !finished),
			IsFinished:  finished,
			HasCover:    it.Media.CoverPath != "",
		})
	}
	return out, nil
}

// FetchCover proxies an Audiobookshelf cover image without exposing the user's API token to the browser.
func (g *ABSAutoGrabber) FetchCover(ctx context.Context, itemID string) ([]byte, string, error) {
	conn := g.absStore.GetConnection()
	if conn.ServerURL == "" || conn.ServerURL == "demo" || conn.APIKey == "" {
		return nil, "", errors.New("no cover available")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/items/%s/cover?width=600", conn.ServerURL, itemID), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+conn.APIKey)
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("cover HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	return data, resp.Header.Get("Content-Type"), err
}

// CheckAutoGrabRules checks enabled "In Progress" and/or Collection auto-grab rules
// and enqueues any new audiobooks automatically.
func (g *ABSAutoGrabber) CheckAutoGrabRules(ctx context.Context) (int, error) {
	conn := g.absStore.GetConnection()
	if conn.ServerURL == "" || (!conn.AutoGrabInProg && !conn.AutoGrabCollect) {
		return 0, nil
	}

	totalAdded := 0
	if conn.AutoGrabInProg {
		books, err := g.BrowseBooks(ctx, "in_progress", conn.LibraryID, "", "")
		if err != nil {
			return totalAdded, err
		}
		if n, err := g.absStore.QueueBooks(books); err == nil {
			totalAdded += n
		}
	}
	if conn.AutoGrabCollect && conn.CollectionID != "" {
		books, err := g.BrowseBooks(ctx, "collection", conn.LibraryID, conn.CollectionID, "")
		if err != nil {
			return totalAdded, err
		}
		if n, err := g.absStore.QueueBooks(books); err == nil {
			totalAdded += n
		}
	}
	g.absStore.MarkChecked()

	if totalAdded > 0 {
		if g.logger != nil {
			g.logger.Info("abs-grab", "Auto-grab queued %d new audiobook(s) for car", totalAdded)
		}
		g.Wake()
	}
	return totalAdded, nil
}

func (g *ABSAutoGrabber) processAllQueued(ctx context.Context) {
	for {
		if g.IsPaused() {
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
		book, ok := g.absStore.NextQueued()
		if !ok {
			return
		}
		g.downloadBook(ctx, book)
	}
}

func (g *ABSAutoGrabber) downloadBook(ctx context.Context, book ABSQueuedBook) {
	cfg := g.cfgStore.Get()
	conn := g.absStore.GetConnection()

	// Demo mode simulation on Windows when connected to "demo" server
	if conn.ServerURL == "demo" && cfg.Device.MockMode {
		folderRel := BuildAudiobookFolder(book.Author, "", "", book.Title, book.ItemID)
		bookDir := filepath.Join(cfg.Media.StagingDir, filepath.FromSlash(folderRel))
		if err := os.MkdirAll(bookDir, 0o755); err != nil {
			_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, err.Error(), 0)
			return
		}
		total := book.NumFiles
		if total <= 0 {
			total = 3
		}
		for i := 1; i <= total; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(220 * time.Millisecond):
			}
			fname := fmt.Sprintf("%02d - %s.m4a", i, sanitizeSegment(book.Title))
			_ = os.WriteFile(filepath.Join(bookDir, fname), []byte("mock-audiobook-chapter"), 0o644)
			g.absStore.UpdateProgress(book.ItemID, i, total, float64(i)/float64(total)*100)
		}
		_ = g.absStore.SetBookState(book.ItemID, ABSReady, folderRel, "", total)
		if g.logger != nil {
			g.logger.Info("abs-grab", "Audiobook ready for car (demo): %s", folderRel)
		}
		return
	}

	if conn.ServerURL == "" || conn.APIKey == "" {
		_ = g.absStore.SetBookState(book.ItemID, ABSError, "", "Audiobookshelf not connected", 0)
		return
	}

	var detail absLibraryItem
	if err := g.getJSON(ctx, conn, fmt.Sprintf("/api/items/%s", book.ItemID), &detail); err != nil {
		_ = g.absStore.SetBookState(book.ItemID, ABSError, "", err.Error(), 0)
		return
	}

	author := strings.TrimSpace(detail.Media.Metadata.AuthorName)
	if author == "" {
		author = book.Author
	}
	title := strings.TrimSpace(detail.Media.Metadata.Title)
	if title == "" {
		title = book.Title
	}
	seriesName, seriesSeq := extractABSSeries(detail)
	folderRel := BuildAudiobookFolder(author, seriesName, seriesSeq, title, detail.ID)
	bookDir := filepath.Join(cfg.Media.StagingDir, filepath.FromSlash(folderRel))
	if err := os.MkdirAll(bookDir, 0o755); err != nil {
		_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, err.Error(), 0)
		return
	}

	if g.logger != nil {
		g.logger.Info("abs-grab", "Auto-grabbing audiobook %q by %s -> %s", title, author, folderRel)
	}

	// Download & normalize the audiobook cover art into <bookDir>/cover.jpg (and embed into every chapter)
	coverPath := ""
	if covBytes, _, covErr := g.FetchCover(ctx, detail.ID); covErr == nil && len(covBytes) > 0 {
		rawCov := filepath.Join(bookDir, ".cover-raw.img")
		finalCov := filepath.Join(bookDir, "cover.jpg")
		if os.WriteFile(rawCov, covBytes, 0o644) == nil {
			if err := PrepareCoverJPEG(ctx, cfg.Media.FFmpegBinary, rawCov, finalCov, false); err == nil {
				coverPath = finalCov
			}
			_ = os.Remove(rawCov)
		}
	}
	g.absStore.SetBookMeta(book.ItemID, seriesName, coverPath != "")

	files := detail.Media.AudioFiles
	if len(files) == 0 {
		_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, "no audio files found in audiobook item", 0)
		return
	}

	g.absStore.UpdateProgress(book.ItemID, 0, len(files), 2)
	helper := NewSyncer(g.client, g.logger)

	// Tesla Audiobook Optimizer: for single-file audiobooks (.m4a/.m4b/.mp3) with chapters,
	// download to a hidden temp file and losslessly split into chapter tracks so Tesla's USB
	// player supports chapter skipping and reliably remembers position after deep sleep.
	if len(files) == 1 && files[0].Ino != "" && conn.ShouldSplitChapters() {
		af := files[0]
		origName := NormalizeTeslaAudiobookFilename(sanitizeFilename(af.Metadata.Filename))
		if origName == "" {
			origName = fmt.Sprintf("%s.m4a", sanitizeSegment(title))
		}
		srcExt := NormalizeTeslaAudiobookExt(filepath.Ext(origName))
		if srcExt == "" {
			srcExt = ".m4a"
		}
		totalDur := detail.Media.Duration
		if totalDur <= 0 {
			totalDur = af.Duration
		}

		apiChapters := NormalizeChapters(detail.Media.Chapters, totalDur)
		if len(apiChapters) >= 2 && allChaptersPresent(bookDir, apiChapters, srcExt) {
			_ = g.absStore.SetBookState(book.ItemID, ABSReady, folderRel, "", len(apiChapters))
			if g.logger != nil {
				g.logger.Info("abs-grab", "Audiobook %q already split (%d chapters) -> %s", title, len(apiChapters), folderRel)
			}
			return
		}

		rawSrc := filepath.Join(bookDir, ".source-download"+srcExt)
		defer os.Remove(rawSrc)

		dlURL := fmt.Sprintf("%s/api/items/%s/file/%s", conn.ServerURL, detail.ID, af.Ino)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, err.Error(), 1)
			return
		}
		req.Header.Set("Authorization", "Bearer "+conn.APIKey)

		if _, err := helper.downloadToFile(ctx, req, rawSrc); err != nil {
			_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, fmt.Sprintf("download: %v", err), 1)
			return
		}
		g.absStore.UpdateProgress(book.ItemID, 0, maxInt(len(apiChapters), 1), 25)

		chapters := apiChapters
		if len(chapters) < 2 {
			if probed, pErr := ProbeAudioChapters(ctx, cfg.Media.FFmpegBinary, rawSrc); pErr == nil {
				chapters = NormalizeChapters(probed, totalDur)
			}
		}

		baseTags := AudioTags{
			Artist:      author,
			Album:       title,
			AlbumArtist: author,
			Genre:       "Audiobook",
			Year:        detail.Media.Metadata.PublishedYear,
			CoverPath:   coverPath,
		}

		if len(chapters) >= 2 {
			if g.logger != nil {
				g.logger.Info("abs-grab", "Splitting %q into %d Tesla-friendly %s chapter tracks...", title, len(chapters), srcExt)
			}
			created, splitErr := SplitAudiobookByChapters(
				ctx, cfg.Media.FFmpegBinary, rawSrc, bookDir, chapters, totalDur, baseTags,
				func(done, total int) {
					pct := 25.0 + (float64(done)/float64(total))*73.0
					g.absStore.UpdateProgress(book.ItemID, done, total, pct)
				},
			)
			if splitErr == nil && len(created) >= 2 {
				_ = os.Remove(rawSrc)
				_ = g.absStore.SetBookState(book.ItemID, ABSReady, folderRel, "", len(created))
				if g.logger != nil {
					g.logger.Info("abs-grab", "Audiobook %q split into %d chapter(s) (cover=%v) -> %s", title, len(created), coverPath != "", folderRel)
				}
				return
			}
			if splitErr != nil && g.logger != nil {
				g.logger.Warn("abs-grab", "Chapter split skipped for %q (%v) — keeping single optimized file", title, splitErr)
			}
		}

		// Single-file fallback (no chapters or ffmpeg unavailable): normalize .m4b -> .m4a + faststart + cover
		dstPath := filepath.Join(bookDir, origName)
		if err := os.Rename(rawSrc, dstPath); err != nil {
			_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, err.Error(), 1)
			return
		}
		baseTags.Title = strings.TrimSuffix(origName, filepath.Ext(origName))
		baseTags.TrackNum = 1
		baseTags.TrackTotal = 1
		_ = RetagAudioWithTags(ctx, cfg.Media.FFmpegBinary, dstPath, baseTags)
		_ = g.absStore.SetBookState(book.ItemID, ABSReady, folderRel, "", 1)
		if g.logger != nil {
			g.logger.Info("abs-grab", "Audiobook %q (1 file, cover=%v) -> %s (ready for next car sync)", title, coverPath != "", folderRel)
		}
		return
	}

	for idx, af := range files {
		if af.Ino == "" {
			continue
		}
		origName := NormalizeTeslaAudiobookFilename(sanitizeFilename(af.Metadata.Filename))
		if origName == "" {
			origName = fmt.Sprintf("%s.m4a", sanitizeSegment(title))
		}
		// Zero-pad chapter prefix so Tesla USB player always plays chapters in strict order (01, 02, ... 10)
		fname := ensureOrderPrefix(idx+1, len(files), origName)
		dstPath := filepath.Join(bookDir, fname)

		if info, err := os.Stat(dstPath); err == nil && info.Size() > 0 && (af.Metadata.Size == 0 || info.Size() >= af.Metadata.Size) {
			g.absStore.UpdateProgress(book.ItemID, idx+1, len(files), float64(idx+1)/float64(len(files))*100)
			continue
		}

		dlURL := fmt.Sprintf("%s/api/items/%s/file/%s", conn.ServerURL, detail.ID, af.Ino)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, err.Error(), len(files))
			return
		}
		req.Header.Set("Authorization", "Bearer "+conn.APIKey)

		if _, err := helper.downloadToFile(ctx, req, dstPath); err != nil {
			_ = g.absStore.SetBookState(book.ItemID, ABSError, folderRel, fmt.Sprintf("track %d: %v", idx+1, err), len(files))
			return
		}

		// Embed clean Audiobook tags + book cover art + MP4 faststart (zero audio re-encoding)
		chapterTitle := strings.TrimSuffix(fname, filepath.Ext(fname))
		_ = RetagAudioWithTags(ctx, cfg.Media.FFmpegBinary, dstPath, AudioTags{
			Title:       chapterTitle,
			Artist:      author,
			Album:       title,
			AlbumArtist: author,
			Genre:       "Audiobook",
			Year:        detail.Media.Metadata.PublishedYear,
			TrackNum:    idx + 1,
			TrackTotal:  len(files),
			CoverPath:   coverPath,
		})

		g.absStore.UpdateProgress(book.ItemID, idx+1, len(files), float64(idx+1)/float64(len(files))*100)
	}

	_ = g.absStore.SetBookState(book.ItemID, ABSReady, folderRel, "", len(files))
	if g.logger != nil {
		g.logger.Info("abs-grab", "Audiobook %q (%d file(s), cover=%v) -> %s (ready for next car sync)", title, len(files), coverPath != "", folderRel)
	}
}

func allChaptersPresent(bookDir string, chapters []AudioChapter, ext string) bool {
	if len(chapters) < 2 {
		return false
	}
	for i, ch := range chapters {
		p := filepath.Join(bookDir, ChapterOutputFilename(i+1, len(chapters), ch.Title, ext))
		info, err := os.Stat(p)
		if err != nil || info.Size() == 0 {
			return false
		}
	}
	return true
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func extractABSSeries(detail absLibraryItem) (string, string) {
	if len(detail.Media.Metadata.Series) > 0 && strings.TrimSpace(detail.Media.Metadata.Series[0].Name) != "" {
		return strings.TrimSpace(detail.Media.Metadata.Series[0].Name), strings.TrimSpace(detail.Media.Metadata.Series[0].Sequence)
	}
	raw := strings.TrimSpace(detail.Media.Metadata.SeriesName)
	if raw == "" {
		return "", ""
	}
	// Audiobookshelf seriesName often looks like "Dune Chronicles #1"
	if idx := strings.LastIndex(raw, "#"); idx > 0 {
		return strings.TrimSpace(raw[:idx]), strings.TrimSpace(raw[idx+1:])
	}
	return raw, ""
}

func (g *ABSAutoGrabber) getJSON(ctx context.Context, conn ABSConnection, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, conn.ServerURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+conn.APIKey)
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("Audiobookshelf %s returned HTTP %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func ensureOrderPrefix(index, total int, filename string) string {
	if total <= 1 {
		return filename
	}
	// If filename already starts with 2+ digits, keep it as-is
	if len(filename) >= 2 && filename[0] >= '0' && filename[0] <= '9' && filename[1] >= '0' && filename[1] <= '9' {
		return filename
	}
	width := 2
	if total >= 100 {
		width = 3
	}
	return fmt.Sprintf("%0*d - %s", width, index, filename)
}

func filterDemoBooks(mode, search string) []ABSBookSummary {
	all := []ABSBookSummary{
		{ItemID: "demo-phm", Title: "Project Hail Mary", Author: "Andy Weir", DurationSec: 58200, NumFiles: 3, ProgressPct: 42, InProgress: true},
		{ItemID: "demo-dune", Title: "Dune", Author: "Frank Herbert", DurationSec: 75600, NumFiles: 4, ProgressPct: 18, InProgress: true},
		{ItemID: "demo-atomic", Title: "Atomic Habits", Author: "James Clear", DurationSec: 19800, NumFiles: 2, ProgressPct: 0, InProgress: false},
	}
	q := strings.ToLower(strings.TrimSpace(search))
	var out []ABSBookSummary
	for _, b := range all {
		if mode == "in_progress" && !b.InProgress {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(b.Title), q) && !strings.Contains(strings.ToLower(b.Author), q) {
			continue
		}
		out = append(out, b)
	}
	return out
}
