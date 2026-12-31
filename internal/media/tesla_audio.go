package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// TeslaLockChimeMaxBytes is Tesla's strict 1 MiB limit for root LockChime.wav.
const TeslaLockChimeMaxBytes = 1024 * 1024

type LockChimeInfo struct {
	Configured   bool      `json:"configured"`
	PendingSync  bool      `json:"pending_sync"`
	SizeBytes    int64     `json:"size_bytes"`
	MaxBytes     int64     `json:"max_bytes"`
	SampleRateHz int       `json:"sample_rate_hz,omitempty"`
	Channels     int       `json:"channels,omitempty"`
	Valid        bool      `json:"valid"`
	Warning      string    `json:"warning,omitempty"`
	UpdatedAt    time.Time `json:"updated_at,omitempty"`
}

type LightShowPack struct {
	Name       string `json:"name"`
	Folder     string `json:"folder"`
	FseqFile   string `json:"fseq_file,omitempty"`
	AudioFile  string `json:"audio_file,omitempty"`
	TotalBytes int64  `json:"total_bytes"`
	Valid      bool   `json:"valid"`
	Warning    string `json:"warning,omitempty"`
	Staged     bool   `json:"staged"`
}

type BoomboxSound struct {
	Name      string    `json:"name"`
	RelPath   string    `json:"rel_path"`
	SizeBytes int64     `json:"size_bytes"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ConvertToLockChime converts any audio file (mp3, m4a, ogg, flac, wav, etc.) into a
// Tesla-compliant PCM WAV strictly under 1 MiB, optionally trimming from startSec for maxDurationSec.
// It automatically steps down sample rate (44100 -> 22050 -> 16000 Hz mono) until size < 1 MiB.
func ConvertToLockChime(ctx context.Context, ffmpegBin, inputPath, outputWAVPath string, startSec, maxDurationSec float64) (LockChimeInfo, error) {
	if maxDurationSec <= 0 {
		maxDurationSec = 5.0
	}
	if maxDurationSec > 10.0 {
		maxDurationSec = 10.0
	}
	if startSec < 0 {
		startSec = 0
	}

	if err := os.MkdirAll(filepath.Dir(outputWAVPath), 0o755); err != nil {
		return LockChimeInfo{}, err
	}

	ffmpeg := strings.TrimSpace(ffmpegBin)
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}

	// If ffmpeg is unavailable and the input is already a valid <1 MiB WAV, copy it directly.
	if _, lookErr := exec.LookPath(ffmpeg); lookErr != nil {
		if isValidTeslaWAV(inputPath) {
			n, err := copyFileAtomic(inputPath, outputWAVPath)
			if err != nil {
				return LockChimeInfo{}, err
			}
			return LockChimeInfo{
				Configured:  true,
				PendingSync: true,
				SizeBytes:   n,
				MaxBytes:    TeslaLockChimeMaxBytes,
				Valid:       n > 44 && n < TeslaLockChimeMaxBytes,
				UpdatedAt:   time.Now().UTC(),
			}, nil
		}
		return LockChimeInfo{}, errors.New("ffmpeg is not installed — upload a WAV file under 1 MB or install ffmpeg")
	}

	profiles := []struct {
		rate     int
		channels int
	}{
		{44100, 1},
		{22050, 1},
		{16000, 1},
		{11025, 1},
	}

	tmpPath := outputWAVPath + ".tmp"
	defer os.Remove(tmpPath)

	var lastSize int64
	for _, p := range profiles {
		args := []string{"-y", "-hide_banner", "-loglevel", "error"}
		if startSec > 0 {
			args = append(args, "-ss", strconv.FormatFloat(startSec, 'f', 2, 64))
		}
		args = append(args,
			"-i", inputPath,
			"-t", strconv.FormatFloat(maxDurationSec, 'f', 2, 64),
			"-vn",
			"-acodec", "pcm_s16le",
			"-ar", strconv.Itoa(p.rate),
			"-ac", strconv.Itoa(p.channels),
			"-f", "wav",
			tmpPath,
		)

		cCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		out, err := exec.CommandContext(cCtx, ffmpeg, args...).CombinedOutput()
		cancel()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return LockChimeInfo{}, fmt.Errorf("convert lock chime: %s", msg)
		}

		st, err := os.Stat(tmpPath)
		if err != nil {
			return LockChimeInfo{}, err
		}
		lastSize = st.Size()
		if lastSize > 44 && lastSize < TeslaLockChimeMaxBytes {
			if err := os.Rename(tmpPath, outputWAVPath); err != nil {
				return LockChimeInfo{}, err
			}
			return LockChimeInfo{
				Configured:   true,
				PendingSync:  true,
				SizeBytes:    lastSize,
				MaxBytes:     TeslaLockChimeMaxBytes,
				SampleRateHz: p.rate,
				Channels:     p.channels,
				Valid:        true,
				UpdatedAt:    time.Now().UTC(),
			}, nil
		}
	}

	return LockChimeInfo{}, fmt.Errorf("converted WAV is still %.2f MB (Tesla requires under 1.00 MB) — try a shorter duration", float64(lastSize)/(1024*1024))
}

func isValidTeslaWAV(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= 44 || st.Size() >= TeslaLockChimeMaxBytes {
		return false
	}
	var hdr [12]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	return string(hdr[0:4]) == "RIFF" && string(hdr[8:12]) == "WAVE"
}

// InspectLockChime inspects staged & cached LockChime.wav status.
func InspectLockChime(stagingDir, previewPath string) LockChimeInfo {
	info := LockChimeInfo{MaxBytes: TeslaLockChimeMaxBytes}
	stagedPath := filepath.Join(stagingDir, "LockChime.wav")

	activePath := ""
	if st, err := os.Stat(stagedPath); err == nil && !st.IsDir() {
		info.PendingSync = true
		info.Configured = true
		info.SizeBytes = st.Size()
		info.UpdatedAt = st.ModTime().UTC()
		activePath = stagedPath
	} else if st, err := os.Stat(previewPath); err == nil && !st.IsDir() {
		info.Configured = true
		info.SizeBytes = st.Size()
		info.UpdatedAt = st.ModTime().UTC()
		activePath = previewPath
	}

	if activePath != "" {
		info.Valid = isValidTeslaWAV(activePath)
		if info.SizeBytes >= TeslaLockChimeMaxBytes {
			info.Warning = "File exceeds Tesla's 1 MB limit for LockChime.wav"
		} else if !info.Valid {
			info.Warning = "Not a valid PCM WAV file"
		}
	}
	return info
}

// InspectLightShows scans stagingDir/LightShow (and optional mediaRoot/LightShow) and validates
// that each Tesla LightShow has both a .fseq sequence file and a matching .mp3 or .wav audio file.
func InspectLightShows(stagingDir, mediaRoot string) []LightShowPack {
	byKey := make(map[string]*LightShowPack)

	scanRoot := func(root string, isStaged bool) {
		if root == "" {
			return
		}
		lsDir := filepath.Join(root, "LightShow")
		if _, err := os.Stat(lsDir); err != nil {
			return
		}
		_ = filepath.Walk(lsDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || strings.HasPrefix(info.Name(), ".") {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(info.Name()))
			if ext != ".fseq" && ext != ".mp3" && ext != ".wav" {
				return nil
			}
			rel, err := filepath.Rel(lsDir, path)
			if err != nil {
				return nil
			}
			dir := filepath.Dir(rel)
			stem := strings.TrimSuffix(info.Name(), filepath.Ext(info.Name()))
			key := filepath.ToSlash(filepath.Join(dir, strings.ToLower(stem)))

			pack := byKey[key]
			if pack == nil {
				displayName := stem
				folder := "LightShow"
				if dir != "." && dir != "" {
					folder = "LightShow/" + filepath.ToSlash(dir)
					displayName = filepath.ToSlash(dir) + " / " + stem
				}
				pack = &LightShowPack{
					Name:   displayName,
					Folder: folder,
				}
				byKey[key] = pack
			}
			if ext == ".fseq" {
				pack.FseqFile = info.Name()
			} else {
				pack.AudioFile = info.Name()
			}
			pack.TotalBytes += info.Size()
			if isStaged {
				pack.Staged = true
			}
			return nil
		})
	}

	scanRoot(mediaRoot, false)
	scanRoot(stagingDir, true)

	out := make([]LightShowPack, 0, len(byKey))
	for _, p := range byKey {
		switch {
		case p.FseqFile != "" && p.AudioFile != "":
			p.Valid = true
		case p.FseqFile == "":
			p.Valid = false
			p.Warning = "Missing matching .fseq LightShow sequence file"
		default:
			p.Valid = false
			p.Warning = "Missing matching .mp3 or .wav audio file (same filename as .fseq)"
		}
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ListBoomboxSounds lists staged Boombox custom sounds (Tesla supports up to 5 custom Boombox clips).
func ListBoomboxSounds(stagingDir string) []BoomboxSound {
	dir := filepath.Join(stagingDir, "Boombox")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []BoomboxSound{}
	}
	var out []BoomboxSound
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, BoomboxSound{
			Name:      e.Name(),
			RelPath:   filepath.ToSlash(filepath.Join("Boombox", e.Name())),
			SizeBytes: info.Size(),
			UpdatedAt: info.ModTime().UTC(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
