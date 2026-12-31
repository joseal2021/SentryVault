package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// AudioChapter represents a single audiobook chapter range in seconds.
type AudioChapter struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Title string  `json:"title"`
}

// NormalizeTeslaAudiobookExt maps extensions that Tesla's USB media scanner ignores
// (notably .m4b) onto the identical Tesla-supported container extension (.m4a).
func NormalizeTeslaAudiobookExt(ext string) string {
	lower := strings.ToLower(strings.TrimSpace(ext))
	if lower == ".m4b" {
		return ".m4a"
	}
	return lower
}

// NormalizeTeslaAudiobookFilename rewrites a .m4b filename to .m4a so Tesla's
// USB media indexer reliably discovers and plays the file.
func NormalizeTeslaAudiobookFilename(filename string) string {
	if filename == "" {
		return ""
	}
	ext := filepath.Ext(filename)
	if strings.EqualFold(ext, ".m4b") {
		return strings.TrimSuffix(filename, ext) + ".m4a"
	}
	return filename
}

// NormalizeChapters sorts chapters by start time, fills missing end times from
// adjacent chapters or totalDurSec, drops invalid/sub-second entries, and returns
// nil if fewer than 2 valid chapters remain (or > 500 to guard against corrupt tags).
func NormalizeChapters(raw []AudioChapter, totalDurSec float64) []AudioChapter {
	if len(raw) < 2 {
		return nil
	}
	sorted := make([]AudioChapter, len(raw))
	copy(sorted, raw)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Start < sorted[j].Start
	})

	out := make([]AudioChapter, 0, len(sorted))
	for i, ch := range sorted {
		start := ch.Start
		if start < 0 {
			start = 0
		}
		end := ch.End
		if end <= 0 {
			if i+1 < len(sorted) && sorted[i+1].Start > start+0.5 {
				end = sorted[i+1].Start
			} else if totalDurSec > start+0.5 {
				end = totalDurSec
			}
		}
		if end <= start+0.5 {
			continue
		}
		title := strings.TrimSpace(ch.Title)
		if title == "" {
			title = fmt.Sprintf("Chapter %d", len(out)+1)
		}
		out = append(out, AudioChapter{
			Start: start,
			End:   end,
			Title: title,
		})
	}
	if len(out) < 2 || len(out) > 500 {
		return nil
	}
	return out
}

// ChapterOutputFilename formats a deterministic, zero-padded chapter filename
// suitable for Tesla USB alphabetical playback and exFAT/FAT32 path limits.
func ChapterOutputFilename(index, total int, chapterTitle, ext string) string {
	width := 2
	if total >= 100 {
		width = 3
	}
	outExt := NormalizeTeslaAudiobookExt(ext)
	if outExt == "" {
		outExt = ".m4a"
	}

	clean := sanitizeSegment(strings.TrimSpace(chapterTitle))
	if clean == "" {
		clean = fmt.Sprintf("Chapter %d", index)
	}
	// Truncate very long chapter names cleanly at rune boundaries
	if runes := []rune(clean); len(runes) > 80 {
		clean = strings.TrimSpace(string(runes[:80]))
	}

	prefixDash := fmt.Sprintf("%0*d - ", width, index)
	prefixDot := fmt.Sprintf("%0*d. ", width, index)
	if strings.HasPrefix(clean, prefixDash) || strings.HasPrefix(clean, prefixDot) {
		return clean + outExt
	}
	return prefixDash + clean + outExt
}

// ProbeAudioChapters inspects embedded chapter markers from a local audio file
// using ffprobe when Audiobookshelf API metadata did not supply chapters.
func ProbeAudioChapters(ctx context.Context, ffmpegBin, filePath string) ([]AudioChapter, error) {
	ffprobeBin := resolveFFprobeBinary(ffmpegBin)
	if _, err := exec.LookPath(ffprobeBin); err != nil {
		return nil, err
	}

	out, err := exec.CommandContext(ctx, ffprobeBin,
		"-v", "quiet",
		"-print_format", "json",
		"-show_chapters",
		filePath,
	).Output()
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Chapters []struct {
			StartTime string            `json:"start_time"`
			EndTime   string            `json:"end_time"`
			Tags      map[string]string `json:"tags"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, err
	}

	chapters := make([]AudioChapter, 0, len(parsed.Chapters))
	for _, ch := range parsed.Chapters {
		st, err1 := strconv.ParseFloat(ch.StartTime, 64)
		en, err2 := strconv.ParseFloat(ch.EndTime, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		title := ""
		if ch.Tags != nil {
			title = ch.Tags["title"]
			if title == "" {
				title = ch.Tags["TITLE"]
			}
		}
		chapters = append(chapters, AudioChapter{
			Start: st,
			End:   en,
			Title: strings.TrimSpace(title),
		})
	}
	return chapters, nil
}

func resolveFFprobeBinary(ffmpegBin string) string {
	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" || bin == "ffmpeg" || strings.EqualFold(bin, "ffmpeg.exe") {
		return "ffprobe"
	}
	dir := filepath.Dir(bin)
	base := filepath.Base(bin)
	lower := strings.ToLower(base)
	if strings.HasPrefix(lower, "ffmpeg") {
		probeName := "ffprobe" + base[len("ffmpeg"):]
		return filepath.Join(dir, probeName)
	}
	return "ffprobe"
}

// SplitAudiobookByChapters losslessly splits a single-file audiobook (.m4a/.m4b/.mp3/etc.)
// into individual chapter tracks using `ffmpeg -c:a copy` (zero audio re-encoding),
// normalizes .m4b -> .m4a, embeds clean per-chapter tags + cover art, and applies
// `-movflags +faststart` for instant Tesla USB scanning and seeking.
func SplitAudiobookByChapters(
	ctx context.Context,
	ffmpegBin, srcPath, outDir string,
	chapters []AudioChapter,
	totalDurSec float64,
	baseTags AudioTags,
	onProgress func(done, total int),
) ([]string, error) {
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		return nil, fmt.Errorf("ffmpeg unavailable: %w", err)
	}

	valid := NormalizeChapters(chapters, totalDurSec)
	if len(valid) < 2 {
		return nil, errors.New("fewer than 2 valid chapters")
	}

	outExt := NormalizeTeslaAudiobookExt(filepath.Ext(srcPath))
	if outExt == "" {
		outExt = ".m4a"
	}

	hasCover := false
	if baseTags.CoverPath != "" {
		if info, err := os.Stat(baseTags.CoverPath); err == nil && info.Size() > 0 {
			hasCover = true
		}
	}
	canEmbedCover := hasCover && (outExt == ".mp3" || outExt == ".m4a" || outExt == ".flac")

	genre := baseTags.Genre
	if genre == "" {
		genre = "Audiobook"
	}

	created := make([]string, 0, len(valid))
	cleanupCreated := func() {
		for _, p := range created {
			_ = os.Remove(p)
		}
	}

	for i, ch := range valid {
		select {
		case <-ctx.Done():
			cleanupCreated()
			return nil, ctx.Err()
		default:
		}

		outName := ChapterOutputFilename(i+1, len(valid), ch.Title, outExt)
		outPath := filepath.Join(outDir, outName)
		tmpPath := filepath.Join(outDir, fmt.Sprintf(".ch-%d-%03d%s", os.Getpid(), i+1, outExt))

		args := []string{"-y", "-v", "error"}
		if ch.Start > 0.001 {
			args = append(args, "-ss", fmt.Sprintf("%.3f", ch.Start))
		}
		args = append(args, "-i", srcPath)
		if canEmbedCover {
			args = append(args, "-i", baseTags.CoverPath)
		}

		// For the final chapter reaching the end of the file, omit -t so EOF is never clipped.
		isLast := i == len(valid)-1
		if !isLast || (totalDurSec > 0 && ch.End < totalDurSec-2.0) {
			dur := ch.End - ch.Start
			if dur > 0.5 {
				args = append(args, "-t", fmt.Sprintf("%.3f", dur))
			}
		}

		if canEmbedCover {
			args = append(args, "-map", "0:a", "-map", "1:v", "-c:a", "copy", "-c:v", "mjpeg", "-disposition:v:0", "attached_pic")
			if outExt == ".mp3" {
				args = append(args, "-metadata:s:v", "title=Album cover", "-metadata:s:v", "comment=Cover (front)")
			}
		} else {
			args = append(args, "-map", "0:a", "-c:a", "copy")
		}

		args = append(args, "-map_chapters", "-1", "-avoid_negative_ts", "make_zero")

		args = append(args, "-metadata", "title="+ch.Title)
		if baseTags.Artist != "" {
			args = append(args, "-metadata", "artist="+baseTags.Artist)
		}
		if baseTags.Album != "" {
			args = append(args, "-metadata", "album="+baseTags.Album)
		}
		if baseTags.AlbumArtist != "" {
			args = append(args, "-metadata", "album_artist="+baseTags.AlbumArtist)
		}
		args = append(args, "-metadata", "genre="+genre)
		if baseTags.Year != "" {
			args = append(args, "-metadata", "date="+baseTags.Year)
		}
		args = append(args, "-metadata", fmt.Sprintf("track=%d/%d", i+1, len(valid)))

		if outExt == ".m4a" || outExt == ".mp4" {
			args = append(args, "-movflags", "+faststart")
		} else if outExt == ".mp3" {
			args = append(args, "-id3v2_version", "3")
		}
		args = append(args, tmpPath)

		out, err := exec.CommandContext(ctx, ffmpegBin, args...).CombinedOutput()
		if err != nil {
			_ = os.Remove(tmpPath)
			cleanupCreated()
			return nil, fmt.Errorf("chapter %d (%s): %w (%s)", i+1, ch.Title, err, strings.TrimSpace(string(out)))
		}
		if st, err := os.Stat(tmpPath); err != nil || st.Size() == 0 {
			_ = os.Remove(tmpPath)
			cleanupCreated()
			return nil, fmt.Errorf("chapter %d (%s) produced empty output", i+1, ch.Title)
		}
		if err := os.Rename(tmpPath, outPath); err != nil {
			_ = os.Remove(tmpPath)
			cleanupCreated()
			return nil, err
		}

		created = append(created, outPath)
		if onProgress != nil {
			onProgress(i+1, len(valid))
		}
	}

	return created, nil
}
