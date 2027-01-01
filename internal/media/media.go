package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

type SyncResult struct {
	FilesAdded   int      `json:"files_added"`
	BytesAdded   int64    `json:"bytes_added"`
	FilesRemoved int      `json:"files_removed"`
	Errors       []string `json:"errors,omitempty"`
}

type StagedFile struct {
	RelPath   string    `json:"rel_path"`
	Size      int64     `json:"size"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AllowedMediaExtensions lists audio & Tesla LightShow/Boombox formats accepted by the Web UI uploader.
var AllowedMediaExtensions = map[string]bool{
	".mp3":  true,
	".m4a":  true,
	".m4b":  true,
	".flac": true,
	".ogg":  true,
	".wav":  true,
	".opus": true,
	".aac":  true,
	".fseq": true, // Tesla LightShow
}

type Syncer struct {
	client      *http.Client
	logger      *logging.RingLogger
	ytPlaylists *YTPlaylistStore
	absStore    *ABSStore
}

const (
	defaultDownloadStallTimeout = 90 * time.Second
	defaultAPIRequestTimeout    = 30 * time.Second
)

// NewStreamingHTTPClient returns an HTTP client with bounded dial/TLS/header timeouts
// but NO total transfer deadline, so large audiobooks (500 MB - 2 GB) never time out
// mid-download on slow garage Wi-Fi while stalled transfers are caught by stall detection.
func NewStreamingHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 0,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

func copyWithStallTimeout(ctx context.Context, dst io.Writer, src io.ReadCloser, stallTimeout time.Duration) (int64, error) {
	if stallTimeout <= 0 {
		stallTimeout = defaultDownloadStallTimeout
	}
	var stalled atomic.Bool
	timer := time.AfterFunc(stallTimeout, func() {
		stalled.Store(true)
		_ = src.Close()
	})
	defer timer.Stop()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = src.Close()
		case <-done:
		}
	}()
	defer close(done)

	buf := make([]byte, 32*1024)
	var written int64
	for {
		nr, rErr := src.Read(buf)
		if nr > 0 {
			timer.Reset(stallTimeout)
			nw, wErr := dst.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
			}
			if wErr != nil {
				return written, wErr
			}
			if nr != nw {
				return written, io.ErrShortWrite
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return written, nil
			}
			if stalled.Load() {
				return written, fmt.Errorf("download stalled (no data received for %s)", stallTimeout)
			}
			if ctx.Err() != nil {
				return written, ctx.Err()
			}
			return written, rErr
		}
	}
}

func NewSyncer(client *http.Client, logger *logging.RingLogger) *Syncer {
	if client == nil {
		client = NewStreamingHTTPClient()
	}
	return &Syncer{
		client: client,
		logger: logger,
	}
}

func (s *Syncer) SetYTPlaylists(pl *YTPlaylistStore) {
	s.ytPlaylists = pl
}

func (s *Syncer) SetABSStore(abs *ABSStore) {
	s.absStore = abs
}

func (s *Syncer) logInfo(format string, args ...any) {
	if s.logger != nil {
		s.logger.Info("media", format, args...)
	}
}

func (s *Syncer) logWarn(format string, args ...any) {
	if s.logger != nil {
		s.logger.Warn("media", format, args...)
	}
}

// SaveStagedUpload saves an uploaded audio file into <stagingDir>/<category>/<subfolder>/<filename>.
func SaveStagedUpload(stagingDir, category, subfolder, filename string, r io.Reader) (string, int64, error) {
	ext := strings.ToLower(filepath.Ext(filename))
	if !AllowedMediaExtensions[ext] {
		return "", 0, fmt.Errorf("unsupported file extension %q (allowed: mp3, m4a, m4b, flac, ogg, wav, opus, aac, fseq)", ext)
	}

	cleanCat := sanitizeSegment(category)
	if cleanCat == "" {
		cleanCat = "Music"
	}
	parts := []string{stagingDir, cleanCat}
	for _, seg := range strings.Split(strings.ReplaceAll(subfolder, "\\", "/"), "/") {
		if s := sanitizeSegment(seg); s != "" {
			parts = append(parts, s)
		}
	}
	destDir := filepath.Join(parts...)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", 0, err
	}

	cleanFile := sanitizeFilename(filename)
	if cleanFile == "" {
		return "", 0, errors.New("invalid filename")
	}
	dstPath := filepath.Join(destDir, cleanFile)

	tmp, err := os.CreateTemp(destDir, ".upload-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	n, err := io.Copy(tmp, r)
	if err != nil {
		_ = tmp.Close()
		return "", 0, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return "", 0, err
	}
	cleanup = false

	rel, _ := filepath.Rel(stagingDir, dstPath)
	return filepath.ToSlash(rel), n, nil
}

func isStagingTempOrPartial(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".tmp") ||
		strings.HasSuffix(lower, ".part") ||
		strings.HasSuffix(lower, ".ytdl") ||
		strings.HasSuffix(lower, ".temp")
}

// SweepStaleStagingTemps removes leftover hidden/partial temp files from previous power cuts.
func SweepStaleStagingTemps(stagingDir string) {
	if strings.TrimSpace(stagingDir) == "" {
		return
	}
	_ = filepath.Walk(stagingDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if isStagingTempOrPartial(info.Name()) {
			_ = os.Remove(path)
		}
		return nil
	})
}

// ListStagedFiles returns all audio files queued in stagingDir waiting to be flushed into music.img.
func ListStagedFiles(stagingDir string) ([]StagedFile, error) {
	if _, err := os.Stat(stagingDir); errors.Is(err, os.ErrNotExist) {
		return []StagedFile{}, nil
	}
	var files []StagedFile
	err := filepath.Walk(stagingDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if isStagingTempOrPartial(info.Name()) {
			return nil
		}
		rel, err := filepath.Rel(stagingDir, path)
		if err != nil {
			return nil
		}
		files = append(files, StagedFile{
			RelPath:   filepath.ToSlash(rel),
			Size:      info.Size(),
			UpdatedAt: info.ModTime().UTC(),
		})
		return nil
	})
	return files, err
}

// DeleteStagedFile deletes a single queued file from stagingDir safely.
func DeleteStagedFile(stagingDir, relPath string) error {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") {
		return errors.New("invalid relative path")
	}
	clean := filepath.Clean(filepath.FromSlash(trimmed))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return errors.New("invalid relative path")
	}
	absStaging, err := filepath.Abs(stagingDir)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(filepath.Join(absStaging, clean))
	if err != nil {
		return err
	}
	relCheck, err := filepath.Rel(absStaging, absTarget)
	if err != nil || relCheck == "." || strings.HasPrefix(relCheck, "..") {
		return errors.New("invalid relative path")
	}
	info, err := os.Stat(absTarget)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("cannot delete directory via file endpoint")
	}
	return os.Remove(absTarget)
}

// FlushStaging atomically moves all completed staged uploads into the mounted media image root,
// skipping partial/temp files and any tracks/books actively being downloaded.
func (s *Syncer) FlushStaging(stagingDir, mediaRoot string) (int, int64, error) {
	if _, err := os.Stat(stagingDir); errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	var moved int
	var totalBytes int64
	flushed := make(map[string]bool)
	err := filepath.Walk(stagingDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if isStagingTempOrPartial(info.Name()) {
			return nil
		}
		rel, err := filepath.Rel(stagingDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if s.ytPlaylists != nil && s.ytPlaylists.IsFileDownloading(relSlash) {
			return nil
		}
		if s.absStore != nil && s.absStore.IsFolderDownloading(relSlash) {
			return nil
		}
		dst := filepath.Join(mediaRoot, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		n, err := copyFileAtomic(path, dst)
		if err != nil {
			return err
		}
		_ = os.Remove(path)
		flushed[relSlash] = true
		moved++
		totalBytes += n
		return nil
	})
	pruneEmptyStagingDirs(stagingDir)
	if moved > 0 {
		s.logInfo("Flushed %d staged upload(s) (%.1f MB) into media drive", moved, float64(totalBytes)/(1024*1024))
		if s.ytPlaylists != nil {
			s.ytPlaylists.MarkFlushedAsSynced(flushed)
		}
		if s.absStore != nil {
			s.absStore.MarkFlushedFoldersSynced(stagingDir)
		}
	}
	return moved, totalBytes, err
}

func pruneEmptyStagingDirs(root string) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	var dirs []string
	_ = filepath.Walk(absRoot, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.IsDir() && path != absRoot {
			dirs = append(dirs, path)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dirs[i])
		}
	}
}

// SyncAll flushes web-staged uploads and executes all enabled MediaSource syncers into mediaRoot.
func (s *Syncer) SyncAll(ctx context.Context, cfg config.Config, mediaRoot string) SyncResult {
	var res SyncResult

	if cfg.Media.StagingDir != "" {
		moved, bytes, err := s.FlushStaging(cfg.Media.StagingDir, mediaRoot)
		res.FilesAdded += moved
		res.BytesAdded += bytes
		if err != nil {
			res.Errors = append(res.Errors, "staging flush: "+err.Error())
		}
	}

	for _, src := range cfg.Media.Sources {
		if !src.Enabled {
			continue
		}
		select {
		case <-ctx.Done():
			res.Errors = append(res.Errors, "cancelled")
			return res
		default:
		}

		s.logInfo("Syncing media source %q (%s)...", src.Name, src.Type)
		var sub SyncResult
		var err error
		switch src.Type {
		case config.MediaRcloneMirror:
			sub, err = s.syncRcloneMirror(ctx, cfg, src, mediaRoot)
		case config.MediaAudiobookshelf:
			sub, err = s.syncAudiobookshelf(ctx, src, mediaRoot)
		case config.MediaSubsonic:
			sub, err = s.syncSubsonic(ctx, src, mediaRoot)
		case config.MediaPodcastRSS:
			sub, err = s.syncPodcastRSS(ctx, src, mediaRoot)
		case config.MediaYtDlp:
			sub, err = s.syncYtDlp(ctx, cfg, src, mediaRoot)
		default:
			err = fmt.Errorf("unsupported media source type %q", src.Type)
		}

		res.FilesAdded += sub.FilesAdded
		res.BytesAdded += sub.BytesAdded
		res.FilesRemoved += sub.FilesRemoved
		res.Errors = append(res.Errors, sub.Errors...)
		if err != nil {
			s.logWarn("Media source %q error: %v", src.Name, err)
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", src.Name, err))
		}
	}

	return res
}

func (s *Syncer) downloadToFile(ctx context.Context, req *http.Request, dstPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return 0, err
	}
	resp, err := s.client.Do(req.WithContext(ctx))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".dl-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	n, err := copyWithStallTimeout(ctx, tmp, resp.Body, defaultDownloadStallTimeout)
	if err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return 0, err
	}
	cleanup = false
	return n, nil
}

func copyFileAtomic(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".flush-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	n, err := io.Copy(tmp, in)
	if err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return 0, err
	}
	cleanup = false
	return n, nil
}

var invalidFATChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)

// sanitizeSegment produces a FAT32/exFAT-safe folder segment, truncating cleanly on
// UTF-8 rune boundaries so multi-byte titles (accented/CJK/Indic/emoji) are never corrupted.
func sanitizeSegment(s string) string {
	s = strings.TrimSpace(invalidFATChars.ReplaceAllString(s, "_"))
	s = strings.Trim(s, ". ")
	if s == "" || s == "." || s == ".." {
		return ""
	}
	if utf8.RuneCountInString(s) > 100 {
		runes := []rune(s)
		s = strings.TrimSpace(string(runes[:100]))
		s = strings.Trim(s, ". ")
	}
	return s
}

func sanitizeFilename(name string) string {
	base := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	ext := filepath.Ext(base)
	stem := sanitizeSegment(strings.TrimSuffix(base, ext))
	if stem == "" {
		return ""
	}
	return stem + strings.ToLower(ext)
}

func targetSubdir(mediaRoot, folder, fallback string) string {
	rel := strings.TrimSpace(folder)
	if rel == "" {
		rel = fallback
	}
	parts := []string{mediaRoot}
	for _, seg := range strings.Split(strings.ReplaceAll(rel, "\\", "/"), "/") {
		if clean := sanitizeSegment(seg); clean != "" {
			parts = append(parts, clean)
		}
	}
	return filepath.Join(parts...)
}
