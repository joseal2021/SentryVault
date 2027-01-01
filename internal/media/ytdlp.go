package media

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"sentryvault/internal/config"
)

var (
	validYtDlpQualityRe = regexp.MustCompile(`^(0|[1-9][0-9]{1,2}[Kk]?)$`)
	validYtVideoIDRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// ValidateHTTPURL ensures a user-supplied URL uses http:// or https:// with a non-empty host
// and no control characters (preventing yt-dlp flag injection or file:// reads).
func ValidateHTTPURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", errors.New("URL is required")
	}
	if strings.ContainsAny(u, "\r\n\x00") {
		return "", errors.New("URL must not contain control characters")
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", errors.New("URL must use http:// or https:// with a valid host")
	}
	return u, nil
}

// ValidateYtDlpAudioFormat validates yt-dlp --audio-format against a safe audio allowlist.
func ValidateYtDlpAudioFormat(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		return "mp3", nil
	}
	switch f {
	case "mp3", "m4a", "opus", "flac", "aac", "wav", "ogg":
		return f, nil
	default:
		return "", fmt.Errorf("unsupported audio_format %q (allowed: mp3, m4a, opus, flac, aac, wav, ogg)", raw)
	}
}

// ValidateYtDlpAudioQuality validates yt-dlp --audio-quality (e.g. "192K", "256K", "0").
func ValidateYtDlpAudioQuality(raw string) (string, error) {
	q := strings.TrimSpace(raw)
	if q == "" {
		return "192K", nil
	}
	if !validYtDlpQualityRe.MatchString(q) {
		return "", fmt.Errorf("invalid audio_quality %q (expected e.g. 192K, 256K, or 0)", raw)
	}
	return q, nil
}

// BuildYtDlpArgs constructs Pi-Zero-2W-friendly audio-only yt-dlp arguments
// with a persistent download archive so tracks are only downloaded once.
func BuildYtDlpArgs(src config.MediaSource, cfg config.Config, targetDir, archivePath string) ([]string, error) {
	if src.YtDlp == nil || strings.TrimSpace(src.YtDlp.URL) == "" {
		return nil, errors.New("ytdlp url is required")
	}
	cleanURL, err := ValidateHTTPURL(src.YtDlp.URL)
	if err != nil {
		return nil, fmt.Errorf("ytdlp url: %w", err)
	}
	audioFmt, err := ValidateYtDlpAudioFormat(src.YtDlp.AudioFormat)
	if err != nil {
		return nil, err
	}
	quality, err := ValidateYtDlpAudioQuality(src.YtDlp.AudioQuality)
	if err != nil {
		return nil, err
	}
	maxItems := src.YtDlp.MaxItems
	if maxItems <= 0 {
		maxItems = 50
	}

	escapedDir := strings.ReplaceAll(targetDir, "%", "%%")
	outTemplate := filepath.Join(escapedDir, "%(playlist_index,00)02d - %(artist,uploader)s - %(title)s.%(ext)s")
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
	args = append(args, "--", cleanURL)
	return args, nil
}

// ResolveYtDlpBinary returns the configured yt-dlp binary path, preferring a persistent
// binary in <DataDir>/bin/yt-dlp (which survives Read-Only RootFS reboots and supports
// 1-click updates) before falling back to "yt-dlp" on PATH.
func ResolveYtDlpBinary(cfg config.Config) string {
	bin := strings.TrimSpace(cfg.Media.YtDlpBinary)
	if bin != "" && bin != "yt-dlp" && bin != "yt-dlp.exe" {
		return bin
	}
	if dataDir := strings.TrimSpace(cfg.Device.DataDir); dataDir != "" {
		name := "yt-dlp"
		if runtime.GOOS == "windows" {
			name = "yt-dlp.exe"
		}
		candidate := filepath.Join(dataDir, "bin", name)
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate
		}
	}
	if bin != "" {
		return bin
	}
	return "yt-dlp"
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

	binary := ResolveYtDlpBinary(cfg)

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
