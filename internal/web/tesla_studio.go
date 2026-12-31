package web

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sentryvault/internal/media"
)

func (s *Server) lockChimePreviewPath() string {
	dataDir := s.store.Get().Device.DataDir
	if dataDir == "" {
		dataDir = "/data"
	}
	return filepath.Join(dataDir, "state", "LockChime.wav")
}

// handleTeslaStudioState returns LockChime.wav status, validated LightShow packs, and Boombox sounds.
func (s *Server) handleTeslaStudioState(w http.ResponseWriter, _ *http.Request) {
	cfg := s.store.Get()
	mediaRoot := ""
	if cfg.Device.MockMode {
		mediaRoot = cfg.Media.MockMediaDir
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lock_chime":  media.InspectLockChime(cfg.Media.StagingDir, s.lockChimePreviewPath()),
		"light_shows": media.InspectLightShows(cfg.Media.StagingDir, mediaRoot),
		"boombox":     media.ListBoomboxSounds(cfg.Media.StagingDir),
	})
}

// handleLockChimeUpload accepts any audio file, trims & converts it via ffmpeg into a
// Tesla-compliant <1 MiB LockChime.wav in StagingDir (and keeps a preview copy in state/).
func (s *Server) handleLockChimeUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 40<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid upload form: "+err.Error())
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	f, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "audio file is required")
		return
	}
	defer f.Close()

	startSec, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("start_sec")), 64)
	durationSec, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("duration_sec")), 64)
	if durationSec <= 0 {
		durationSec = 5.0
	}

	tmpDir, err := os.MkdirTemp(s.tempDir(), "sentryvault-chime-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	inExt := strings.ToLower(filepath.Ext(filepath.Base(header.Filename)))
	if inExt == "" || len(inExt) > 10 || strings.ContainsAny(inExt, `/\`) {
		inExt = ".bin"
	}
	inPath := filepath.Join(tmpDir, "input"+inExt)
	inFile, err := os.Create(inPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := io.Copy(inFile, io.LimitReader(f, 32<<20)); err != nil {
		_ = inFile.Close()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = inFile.Close()

	cfg := s.store.Get()
	stagedWAV := filepath.Join(cfg.Media.StagingDir, "LockChime.wav")
	info, err := media.ConvertToLockChime(r.Context(), cfg.Media.FFmpegBinary, inPath, stagedWAV, startSec, durationSec)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Keep a persistent preview copy in state/LockChime.wav so browser playback works even after FlushStaging
	previewPath := s.lockChimePreviewPath()
	_ = os.MkdirAll(filepath.Dir(previewPath), 0o755)
	if raw, err := os.ReadFile(stagedWAV); err == nil {
		_ = os.WriteFile(previewPath, raw, 0o644)
	}

	if s.logger != nil {
		s.logger.Info("media", "Converted Tesla LockChime.wav (%d KB, %d Hz) — queued for USB sync", info.SizeBytes/1024, info.SampleRateHz)
	}
	writeJSON(w, http.StatusOK, info)
}

// handleLockChimeAudio streams the active LockChime.wav for in-browser audio preview.
func (s *Server) handleLockChimeAudio(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Get()
	candidates := []string{
		filepath.Join(cfg.Media.StagingDir, "LockChime.wav"),
		s.lockChimePreviewPath(),
	}
	for _, p := range candidates {
		if f, err := os.Open(p); err == nil {
			defer f.Close()
			if st, err := f.Stat(); err == nil {
				w.Header().Set("Content-Type", "audio/wav")
				w.Header().Set("Cache-Control", "no-store")
				http.ServeContent(w, r, "LockChime.wav", st.ModTime(), f)
				return
			}
		}
	}
	http.NotFound(w, r)
}

// handleLockChimeDelete removes the staged & preview LockChime.wav.
func (s *Server) handleLockChimeDelete(w http.ResponseWriter, _ *http.Request) {
	cfg := s.store.Get()
	_ = os.Remove(filepath.Join(cfg.Media.StagingDir, "LockChime.wav"))
	_ = os.Remove(s.lockChimePreviewPath())
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
