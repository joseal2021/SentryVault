package media

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

type CleanMeta struct {
	Title  string
	Artist string
}

var (
	// Bracketed or parenthesized noise commonly appended to YouTube music titles
	noisyBracketRe = regexp.MustCompile(`(?i)\s*[\(\[\{]\s*(?:official\s+)?(?:music\s+video|lyric(?:al)?\s+video|video\s+song|full\s+video|full\s+song|full\s+audio|official\s+video|official\s+audio|official\s+mv|official\s+visualizer|visualizer|audio\s+only|lyrics?|hd|4k|8k|hq|mv|promo|teaser|trailer|from\s+"[^"]*"|from\s+'[^']*'|out\s+now|video|audio)[^)\]\}]*[\)\]\}]`)
	// Trailing unbracketed noise
	noisySuffixRe = regexp.MustCompile(`(?i)\s+(?:official\s+(?:music\s+)?video|official\s+audio|lyric(?:al)?\s+video|video\s+song|full\s+video|4k\s+video|4k|hd|mv)\s*$`)
	// Multi-whitespace normalizer
	multiSpaceRe = regexp.MustCompile(`\s{2,}`)
	// Channel-name suffixes that aren't part of the artist's real name
	channelSuffixRe = regexp.MustCompile(`(?i)\s*(?:-\s*topic|vevo|official|music\s*channel|records|entertainment|indie|studios?)\s*$`)
	// Audiobook series/edition patterns for clean car folder organization
	unabridgedTagRe     = regexp.MustCompile(`(?i)\s*[\(\[]\s*unabridged\s*[\)\]]`)
	bookSeqSuffixRe     = regexp.MustCompile(`(?i)(?:,\s*|\s*:\s*|\s+-\s+|\s+)book\s*#?\s*(\d+(?:\.\d+)?)\s*$`)
	colonSeriesBookRe   = regexp.MustCompile(`(?i)^(.+?):\s+([^:()]+?)(?:,\s*|\s+)book\s*#?\s*(\d+(?:\.\d+)?)\s*$`)
	parenSeriesBookRe   = regexp.MustCompile(`(?i)^(.+?)\s*\(\s*([^(),#]+?)(?:,\s*book\s*#?|\s+#)\s*(\d+(?:\.\d+)?)\s*\)\s*$`)
	andTheSeriesBookRe  = regexp.MustCompile(`(?i)^(.+?)\s+and\s+the\s+.+?(?:,\s*|\s+)book\s*#?\s*(\d+(?:\.\d+)?)\s*$`)
)

// CleanTrackMetadata extracts a clean, Tesla-ready Song Title and Artist from messy
// YouTube titles like:
//   "@SaiAbhyankkar - Radhimaa (Music Video) | Bhagyashri Borse | Vivek | Think Indie"
// -> Artist: "Sai Abhyankkar", Title: "Radhimaa"
//
// If yt-dlp provided structured YouTube Music `track` / `artist` fields, those take priority.
func CleanTrackMetadata(rawTitle, rawChannel, ytTrack, ytArtist string) CleanMeta {
	title := strings.TrimSpace(ytTrack)
	artist := strings.TrimSpace(ytArtist)

	if title != "" {
		title = stripNoise(title)
	}
	if artist != "" {
		artist = cleanArtistName(artist)
	}

	// If structured track/artist weren't both present, parse rawTitle smartly
	if title == "" || artist == "" {
		parsedArtist, parsedTitle := parseYouTubeTitle(rawTitle)
		if title == "" {
			title = parsedTitle
		}
		if artist == "" && parsedArtist != "" {
			artist = parsedArtist
		}
	}

	// Fallback artist to cleaned channel/uploader name
	if artist == "" {
		artist = cleanArtistName(rawChannel)
	}
	if artist == "" {
		artist = "Unknown Artist"
	}
	if title == "" {
		title = stripNoise(rawTitle)
	}

	return CleanMeta{
		Title:  title,
		Artist: artist,
	}
}

func parseYouTubeTitle(raw string) (artist, title string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}

	// 1. Cut off pipe-separated credits: "... | Actor | Lyricist | Label"
	if idx := strings.Index(s, "|"); idx > 0 {
		left := strings.TrimSpace(s[:idx])
		if left != "" {
			s = left
		}
	}
	// Also handle double-slash or bullet credit lists (" // ", " • ")
	for _, sep := range []string{" // ", " • "} {
		if idx := strings.Index(s, sep); idx > 0 {
			left := strings.TrimSpace(s[:idx])
			if left != "" {
				s = left
			}
		}
	}

	// 2. Strip noisy video tags like (Music Video), [Official Audio], [4K], etc.
	s = stripNoise(s)

	// 3. Split "Artist - Title" (supports hyphen, en-dash, em-dash surrounded by spaces)
	for _, sep := range []string{" - ", " – ", " — "} {
		if idx := strings.Index(s, sep); idx > 0 {
			left := strings.TrimSpace(s[:idx])
			right := strings.TrimSpace(s[idx+len(sep):])
			if left != "" && right != "" {
				return cleanArtistName(left), stripNoise(right)
			}
		}
	}

	// 4. Handle "Song Title by Artist" if no dash separator existed
	if idx := strings.LastIndex(strings.ToLower(s), " by "); idx > 0 {
		left := strings.TrimSpace(s[:idx])
		right := strings.TrimSpace(s[idx+4:])
		if left != "" && right != "" && len(right) <= 45 {
			return cleanArtistName(right), stripNoise(left)
		}
	}

	return "", s
}

func stripNoise(s string) string {
	s = strings.TrimSpace(s)
	// Strip repeatedly in case multiple tags appear back-to-back e.g. "(Music Video) [4K]"
	for i := 0; i < 4; i++ {
		next := noisyBracketRe.ReplaceAllString(s, "")
		next = noisySuffixRe.ReplaceAllString(next, "")
		next = strings.TrimSpace(next)
		if next == s {
			break
		}
		s = next
	}
	// Remove leftover trailing separators like "-" or "|" or "/"
	s = strings.TrimRight(s, " -–—|/:")
	s = strings.TrimLeft(s, " -–—|/:")
	s = multiSpaceRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func cleanArtistName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Remove leading YouTube handle "@"
	hadAt := strings.HasPrefix(s, "@")
	s = strings.TrimPrefix(s, "@")
	s = strings.ReplaceAll(s, "_", " ")

	// Strip channel suffixes like " - Topic", "VEVO", "Official"
	s = channelSuffixRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)

	// Split CamelCase handles like "SaiAbhyankkar" -> "Sai Abhyankkar"
	if hadAt || (!strings.Contains(s, " ") && hasInnerCamelCase(s)) {
		s = splitCamelCase(s)
	}

	s = multiSpaceRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func hasInnerCamelCase(s string) bool {
	runes := []rune(s)
	for i := 1; i < len(runes); i++ {
		if unicode.IsLower(runes[i-1]) && unicode.IsUpper(runes[i]) {
			return true
		}
	}
	return false
}

func splitCamelCase(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && unicode.IsLower(runes[i-1]) {
			b.WriteRune(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

type AudioTags struct {
	Title       string
	Artist      string
	Album       string
	AlbumArtist string
	Genre       string
	Year        string
	TrackNum    int
	TrackTotal  int
	CoverPath   string // optional local JPEG/PNG cover to embed as Front Cover (APIC / attached_pic)
}

// PrepareCoverJPEG converts a downloaded thumbnail/cover image into a clean baseline JPEG
// suitable for Tesla's USB Media Player.
//   - squareCrop=true (YouTube songs): center-crops 16:9 thumbnails into a crisp 600x600 square.
//   - squareCrop=false (Audiobooks): preserves full cover aspect ratio (max 600px) so book titles aren't cropped.
func PrepareCoverJPEG(ctx context.Context, ffmpegBin, srcImg, dstJPEG string, squareCrop bool) error {
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		// Fallback: copy raw image as-is when ffmpeg is unavailable locally
		raw, err := os.ReadFile(srcImg)
		if err != nil {
			return err
		}
		return os.WriteFile(dstJPEG, raw, 0o644)
	}

	vf := "scale='min(600,iw)':-2"
	if squareCrop {
		vf = "crop=min(iw\\,ih):min(iw\\,ih),scale=600:600"
	}
	out, err := exec.CommandContext(ctx, ffmpegBin,
		"-y", "-v", "error",
		"-i", srcImg,
		"-vf", vf,
		"-frames:v", "1",
		"-q:v", "3",
		dstJPEG,
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("prepare cover jpeg failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// InferSeriesFromTitle attempts to extract (seriesName, sequence) from common
// audiobook title patterns when Audiobookshelf's series metadata is empty:
//   - "The Lightning Thief: Percy Jackson, Book 1" -> ("Percy Jackson", "1")
//   - "Dune (Dune Chronicles, Book 1)"             -> ("Dune Chronicles", "1")
//   - "Harry Potter and the Chamber of Secrets, Book 2" -> ("Harry Potter", "2")
func InferSeriesFromTitle(title string) (string, string) {
	clean := strings.TrimSpace(unabridgedTagRe.ReplaceAllString(strings.TrimSpace(title), ""))
	if clean == "" {
		return "", ""
	}
	if m := colonSeriesBookRe.FindStringSubmatch(clean); len(m) == 4 {
		return strings.TrimSpace(m[2]), strings.TrimSpace(m[3])
	}
	if m := parenSeriesBookRe.FindStringSubmatch(clean); len(m) == 4 {
		return strings.TrimSpace(m[2]), strings.TrimSpace(m[3])
	}
	if m := andTheSeriesBookRe.FindStringSubmatch(clean); len(m) == 3 {
		cand := strings.TrimSpace(m[1])
		if len(cand) >= 3 && len(cand) <= 45 {
			return cand, strings.TrimSpace(m[2])
		}
	}
	return "", ""
}

// InferBookSequence extracts a trailing "Book N" number from a title when series
// is already known but sequence was omitted.
func InferBookSequence(title string) string {
	clean := strings.TrimSpace(unabridgedTagRe.ReplaceAllString(strings.TrimSpace(title), ""))
	if m := bookSeqSuffixRe.FindStringSubmatch(clean); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	if _, seq := InferSeriesFromTitle(clean); seq != "" {
		return seq
	}
	return ""
}

func cleanBookFolderTitle(title, series, seq string) string {
	s := strings.TrimSpace(unabridgedTagRe.ReplaceAllString(strings.TrimSpace(title), ""))
	if s == "" {
		return ""
	}
	// If the book is inside its own Series folder, strip redundant ": <Series>, Book N" or "(<Series>, Book N)"
	if strings.TrimSpace(series) != "" {
		if m := colonSeriesBookRe.FindStringSubmatch(s); len(m) == 4 && strings.EqualFold(strings.TrimSpace(m[2]), strings.TrimSpace(series)) {
			s = strings.TrimSpace(m[1])
		} else if m := parenSeriesBookRe.FindStringSubmatch(s); len(m) == 4 && strings.EqualFold(strings.TrimSpace(m[2]), strings.TrimSpace(series)) {
			s = strings.TrimSpace(m[1])
		}
		if strings.TrimSpace(seq) != "" {
			s = strings.TrimSpace(bookSeqSuffixRe.ReplaceAllString(s, ""))
		}
	}
	return strings.TrimSpace(s)
}

// BuildAudiobookFolder returns the default car-friendly Tesla folder path (Series / Book):
//   - Series book:     Audiobooks/<Series>/<01 - Book Title>
//   - Standalone book: Audiobooks/<Book Title>
func BuildAudiobookFolder(author, series, sequence, title, fallbackID string) string {
	return BuildAudiobookFolderWithLayout("series", author, series, sequence, title, fallbackID)
}

// BuildAudiobookFolderWithLayout builds a Tesla-friendly audiobook folder path using either:
//   - layout="series" (default, easiest in-car): Audiobooks/<Series>/<01 - Book> or Audiobooks/<Book>
//   - layout="author" (nested by author):        Audiobooks/<Author>/<Series>/<01 - Book> or Audiobooks/<Author>/<Book>
func BuildAudiobookFolderWithLayout(layout, author, series, sequence, title, fallbackID string) string {
	cleanAuthor := sanitizeSegment(author)
	if cleanAuthor == "" {
		cleanAuthor = "Unknown Author"
	}
	cleanSeries := sanitizeSegment(series)
	seq := strings.TrimSpace(sequence)
	if seq == "" && cleanSeries != "" {
		seq = InferBookSequence(title)
	}

	displayTitle := cleanBookFolderTitle(title, series, seq)
	cleanTitle := sanitizeSegment(displayTitle)
	if cleanTitle == "" {
		cleanTitle = sanitizeSegment(title)
	}
	if cleanTitle == "" {
		cleanTitle = sanitizeSegment(fallbackID)
	}

	parts := []string{"Audiobooks"}
	if strings.EqualFold(strings.TrimSpace(layout), "author") {
		parts = append(parts, cleanAuthor)
	}

	if cleanSeries != "" {
		parts = append(parts, cleanSeries)
		if seq != "" {
			if n, err := strconv.Atoi(seq); err == nil {
				cleanTitle = fmt.Sprintf("%02d - %s", n, cleanTitle)
			} else {
				cleanTitle = sanitizeSegment(seq) + " - " + cleanTitle
			}
		}
	}
	parts = append(parts, cleanTitle)
	return filepath.ToSlash(filepath.Join(parts...))
}

// RetagAudioFile rewrites clean ID3v2.3 / MP4 metadata tags (and optionally embeds a JPEG
// front cover) using `ffmpeg -c:a copy` (zero audio re-encoding) so Tesla's USB Media Player
// sorts and displays every song and audiobook with crisp artwork.
func RetagAudioFile(ctx context.Context, ffmpegBin, filePath, title, artist, album string, trackNum int) error {
	return RetagAudioWithTags(ctx, ffmpegBin, filePath, AudioTags{
		Title:       title,
		Artist:      artist,
		Album:       album,
		AlbumArtist: artist,
		TrackNum:    trackNum,
	})
}

// createTempWithExt reserves a unique temporary filename in dir with the given prefix and extension
// and immediately closes it so external tools like ffmpeg can write to it without name collisions
// or Windows file-locking conflicts.
func createTempWithExt(dir, prefix, ext string) (string, error) {
	f, err := os.CreateTemp(dir, prefix+"-*"+ext)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func RetagAudioWithTags(ctx context.Context, ffmpegBin, filePath string, tags AudioTags) error {
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		return nil // skip silently if ffmpeg isn't available locally (e.g. Windows mock mode)
	}

	ext := strings.ToLower(filepath.Ext(filePath))
	dir := filepath.Dir(filePath)

	hasCover := false
	if tags.CoverPath != "" {
		if info, err := os.Stat(tags.CoverPath); err == nil && info.Size() > 0 {
			hasCover = true
		}
	}

	// Check if the file uses a Tesla-incompatible codec (e.g. Dolby Atmos E-AC-3, ALAC, or >2ch surround).
	transcodeAAC := false
	if stInfo, pErr := ProbeAudioStream(ctx, ffmpegBin, filePath); pErr == nil {
		if need, _ := NeedsTeslaTranscode(stInfo, ext); need {
			transcodeAAC = true
			if ext != ".m4a" && ext != ".m4b" {
				ext = ".m4a"
			}
		}
	}

	tmpFile, err := createTempWithExt(dir, ".retag", ext)
	if err != nil {
		return fmt.Errorf("create temp retag file: %w", err)
	}
	defer os.Remove(tmpFile)

	// Only embed attached_pic into formats Tesla supports artwork on (.mp3, .m4a, .m4b, .flac)
	canEmbedCover := hasCover && (ext == ".mp3" || ext == ".m4a" || ext == ".m4b" || ext == ".flac")

	audioCodecArgs := []string{"-c:a", "copy"}
	if transcodeAAC {
		audioCodecArgs = []string{"-c:a", "aac", "-profile:a", "aac_low", "-b:a", "128k", "-ac", "2"}
	}

	args := []string{"-y", "-v", "error", "-i", filePath}
	if canEmbedCover {
		args = append(args, "-i", tags.CoverPath, "-map", "0:a", "-map", "1:v")
		args = append(args, audioCodecArgs...)
		args = append(args, "-c:v", "mjpeg", "-disposition:v:0", "attached_pic")
		if ext == ".mp3" {
			args = append(args, "-metadata:s:v", "title=Album cover", "-metadata:s:v", "comment=Cover (front)")
		}
	} else {
		// Copy audio + existing artwork while skipping non-audio chapter/data tracks (e.g. bin_data)
		args = append(args, "-map", "0:a", "-map", "0:v?")
		args = append(args, audioCodecArgs...)
		args = append(args, "-c:v", "copy")
	}

	if tags.Title != "" {
		args = append(args, "-metadata", "title="+tags.Title)
	}
	if tags.Artist != "" {
		args = append(args, "-metadata", "artist="+tags.Artist)
	}
	if tags.Album != "" {
		args = append(args, "-metadata", "album="+tags.Album)
	}
	if tags.AlbumArtist != "" {
		args = append(args, "-metadata", "album_artist="+tags.AlbumArtist)
	}
	if tags.Genre != "" {
		args = append(args, "-metadata", "genre="+tags.Genre)
	}
	if tags.Year != "" {
		args = append(args, "-metadata", "date="+tags.Year)
	}
	if tags.TrackNum > 0 {
		trackVal := strconv.Itoa(tags.TrackNum)
		if tags.TrackTotal > 0 {
			trackVal = fmt.Sprintf("%d/%d", tags.TrackNum, tags.TrackTotal)
		}
		args = append(args, "-metadata", "track="+trackVal)
	}
	// ID3v2.3 is universally supported by Tesla MCU & automotive head units;
	// +faststart places MP4 moov atom at file start for fast Tesla USB scanning & seeking.
	if ext == ".mp3" {
		args = append(args, "-id3v2_version", "3")
	} else if ext == ".m4a" || ext == ".m4b" || ext == ".mp4" {
		args = append(args, "-movflags", "+faststart")
		if ext == ".m4b" {
			args = append(args, "-f", "ipod")
		}
	}
	args = append(args, tmpFile)

	out, err := exec.CommandContext(ctx, ffmpegBin, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg retag failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return os.Rename(tmpFile, filePath)
}
