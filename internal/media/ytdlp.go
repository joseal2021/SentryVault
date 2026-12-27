package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"sentryvault/internal/config"
)

// BuildYtDlpArgs constructs Pi-Zero-2W-friendly audio-only yt-dlp arguments
// with a persistent download archive so tracks are only downloaded once.
func BuildYtDlpArgs(src config.MediaSource, cfg config.Config, targetDir, archivePath string) ([]string, error) {
	if src.YtDlp == nil || strings.TrimSpace(src.YtDlp.URL) == "" {
		return nil, errors.New("ytdlp url is required")
	}

	audioFmt := strings.TrimSpace(src.YtDlp.AudioFormat)
	if audioFmt == "" {
		audioFmt = "mp3"
	}
	quality := strings.TrimSpace(src.YtDlp.AudioQuality)
	if quality == "" {
		quality = "192K"
	}
	maxItems := src.YtDlp.MaxItems
	if maxItems <= 0 {
		maxItems = 50
	}

	outTemplate := filepath.Join(targetDir, "%(playlist_index,00)02d - %(artist,uploader)s - %(title)s.%(ext)s")
	args := []string{
		"--format", "bestaudio/best",
		"--extract-audio",
		"--audio-format", audioFmt,
		"--audio-quality", quality,
		"--add-metadata",
		"--embed-thumbnail",
		"--yes-playlist",
		"--ignore-errors",
		"--no-overwrites",
		"--restrict-filenames",
		"--download-archive", archivePath,
		"--max-downloads", strconv.Itoa(maxItems),
		"--output", outTemplate,
	}
	if strings.TrimSpace(cfg.Media.FFmpegBinary) != "" && cfg.Media.FFmpegBinary != "ffmpeg" {
		args = append(args, "--ffmpeg-location", cfg.Media.FFmpegBinary)
	}
	args = append(args, strings.TrimSpace(src.YtDlp.URL))
	return args, nil
}

func (s *Syncer) syncYtDlp(ctx context.Context, cfg config.Config, src config.MediaSource, mediaRoot string) (SyncResult, error) {
	plFolder := sanitizeSegment(src.Name)
	if plFolder == "" {
		plFolder = "Downloads"
	}
	targetDir := filepath.Join(targetSubdir(mediaRoot, src.TargetFolder, "Playlists"), plFolder)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return SyncResult{}, err
	}

	archiveDir := filepath.Join(cfg.Device.DataDir, "state", "ytdlp_archives")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return SyncResult{}, err
	}
	archivePath := filepath.Join(archiveDir, sanitizeSegment(src.ID)+".txt")

	args, err := BuildYtDlpArgs(src, cfg, targetDir, archivePath)
	if err != nil {
		return SyncResult{}, err
	}

	binary := cfg.Media.YtDlpBinary
	if binary == "" {
		binary = "yt-dlp"
	}

	before := countFiles(targetDir)
	out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
	after := countFiles(targetDir)
	added := after - before
	if added < 0 {
		added = 0
	}

	// yt-dlp exits with status 101 when --max-downloads limit is reached; treat that as success.
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 101 {
			return SyncResult{FilesAdded: added}, nil
		}
		return SyncResult{FilesAdded: added}, fmt.Errorf("yt-dlp failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	return SyncResult{FilesAdded: added}, nil
}
