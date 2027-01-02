package web

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"sentryvault/internal/media"
	"sentryvault/internal/storage"
)

func buildGoogleMapsURL(lat, lon string) string {
	lat = strings.TrimSpace(lat)
	lon = strings.TrimSpace(lon)
	if lat == "" || lon == "" {
		return ""
	}
	if _, err := strconv.ParseFloat(lat, 64); err != nil {
		return ""
	}
	if _, err := strconv.ParseFloat(lon, 64); err != nil {
		return ""
	}
	return fmt.Sprintf("https://maps.google.com/?q=%s,%s", lat, lon)
}

func (s *Server) resolveViewerEventDir(rawKey string) (string, string, func(), error) {
	sm := s.engine.Snapshots()
	if sm == nil {
		return "", "", func() {}, fmt.Errorf("no active snapshot mounted")
	}
	root, release := sm.Hold()
	if root == "" {
		return "", "", func() {}, fmt.Errorf("no active snapshot mounted")
	}
	key := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rawKey)))
	if key == "" || key == "." || strings.HasPrefix(key, "..") || filepath.IsAbs(key) {
		release()
		return "", "", func() {}, fmt.Errorf("invalid event key")
	}
	base := filepath.Join(root, "TeslaCam")
	eventDir := filepath.Join(base, key)
	relCheck, err := filepath.Rel(base, eventDir)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		release()
		return "", "", func() {}, fmt.Errorf("forbidden path")
	}
	st, err := os.Stat(eventDir)
	if err != nil || !st.IsDir() {
		release()
		return "", "", func() {}, fmt.Errorf("event not found")
	}
	return eventDir, filepath.Base(eventDir), release, nil
}

// handleViewerThumb serves Tesla's thumb.png preview image for a Sentry/Saved event.
func (s *Server) handleViewerThumb(w http.ResponseWriter, r *http.Request) {
	eventDir, _, release, err := s.resolveViewerEventDir(r.URL.Query().Get("key"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer release()
	thumbPath := filepath.Join(eventDir, "thumb.png")
	f, err := os.Open(thumbPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, "thumb.png", info.ModTime(), f)
}

// handleViewerExport exports a Sentry/Saved clip segment for easy sharing:
//   - mode=zip   : instant zero-CPU ZIP bundle of all 4 camera angles + event.json + thumb.png
//   - mode=grid  : ffmpeg 2x2 composite MP4 (Front / Rear / Left / Right) ready to text/share
//   - mode=angle : single camera angle MP4 (ctts-patched for mobile/browser playback)
func (s *Server) handleViewerExport(w http.ResponseWriter, r *http.Request) {
	eventDir, eventName, release, err := s.resolveViewerEventDir(r.URL.Query().Get("key"))
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	defer release()
	groups, err := storage.ListEventCameraGroups(eventDir)
	if err != nil || len(groups) == 0 {
		writeError(w, http.StatusNotFound, "no playable camera segments in this event")
		return
	}

	segTS := strings.TrimSpace(r.URL.Query().Get("segment"))
	chosen := groups[len(groups)-1]
	if segTS != "" {
		for _, g := range groups {
			if g.Timestamp == segTS {
				chosen = g
				break
			}
		}
	}

	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	if mode == "" {
		mode = "zip"
	}

	switch mode {
	case "zip":
		s.exportSegmentZIP(w, eventDir, eventName, chosen)
	case "angle":
		angle := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("angle")))
		if angle == "" {
			angle = "front"
		}
		fname := chosen.Angles[angle]
		if fname == "" {
			writeError(w, http.StatusNotFound, "camera angle not available for this segment")
			return
		}
		s.exportSingleAngle(w, r, filepath.Join(eventDir, fname), fname)
	case "stitch":
		angle := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("angle")))
		if angle == "" {
			angle = "front"
		}
		s.exportStitchedAngle(w, r, eventDir, eventName, groups, angle)
	case "grid":
		s.exportGridMP4(w, r, eventDir, chosen)
	default:
		writeError(w, http.StatusBadRequest, "unsupported export mode (use zip, grid, angle, or stitch)")
	}
}

func (s *Server) exportSegmentZIP(w http.ResponseWriter, eventDir, eventName string, seg storage.CameraGroup) {
	filename := fmt.Sprintf("sentryvault-%s-%s.zip", sanitizeExportToken(eventName), sanitizeExportToken(seg.Timestamp))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "no-store")

	zw := zip.NewWriter(w)
	defer zw.Close()

	addStoredFile := func(srcPath, zipName string) {
		f, err := os.Open(srcPath)
		if err != nil {
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return
		}
		fh, err := zip.FileInfoHeader(info)
		if err != nil {
			return
		}
		fh.Name = zipName
		// MP4 and PNG are already compressed; Store avoids CPU load on Pi Zero 2 W
		fh.Method = zip.Store
		fw, err := zw.CreateHeader(fh)
		if err != nil {
			return
		}
		_, _ = io.Copy(fw, f)
	}

	for _, angle := range []string{"front", "back", "left_repeater", "right_repeater", "left_pillar", "right_pillar"} {
		if fname := seg.Angles[angle]; fname != "" {
			addStoredFile(filepath.Join(eventDir, fname), fname)
		}
	}
	addStoredFile(filepath.Join(eventDir, "event.json"), "event.json")
	addStoredFile(filepath.Join(eventDir, "thumb.png"), "thumb.png")
}

func (s *Server) exportSingleAngle(w http.ResponseWriter, r *http.Request, fullPath, fname string) {
	f, err := os.Open(fullPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "video not found")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	patched, err := media.NewCTTSPatchingReader(f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fname))
	http.ServeContent(w, r, fname, info.ModTime(), patched)
}

func (s *Server) exportGridMP4(w http.ResponseWriter, r *http.Request, eventDir string, seg storage.CameraGroup) {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		return
	}
	cfg := s.store.Get()
	ffmpegBin := strings.TrimSpace(cfg.Media.FFmpegBinary)
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		writeError(w, http.StatusServiceUnavailable, "ffmpeg is not installed — use ZIP download instead")
		return
	}

	select {
	case s.exportSem <- struct{}{}:
		defer func() { <-s.exportSem }()
	default:
		writeError(w, http.StatusTooManyRequests, "another video export is already running — please wait a moment and retry")
		return
	}

	tmpDir, err := os.MkdirTemp(s.tempDir(), "sentryvault-grid-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)
	outPath := filepath.Join(tmpDir, "grid.mp4")

	layout := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("layout")))
	hasPillars := seg.Angles["left_pillar"] != "" || seg.Angles["right_pillar"] != ""
	useSixCam := layout == "6" || layout == "3x2" || (layout == "" && hasPillars)

	var angles []string
	var tileW, tileH int
	if useSixCam {
		// HW4 6-camera spatial layout:
		// Top row (forward):  Left Pillar | Front | Right Pillar
		// Bottom row (rear):  Left Repeater | Rear | Right Repeater
		angles = []string{"left_pillar", "front", "right_pillar", "left_repeater", "back", "right_repeater"}
		tileW, tileH = 480, 360
	} else {
		angles = []string{"front", "back", "left_repeater", "right_repeater"}
		tileW, tileH = 640, 480
	}

	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	var filterParts []string
	var inputCount int

	for i, a := range angles {
		if fname := seg.Angles[a]; fname != "" {
			args = append(args, "-i", filepath.Join(eventDir, fname))
			inputCount++
			mirror := a == "back" || a == "left_repeater" || a == "right_repeater"
			if mirror {
				filterParts = append(filterParts, fmt.Sprintf("[%d:v]hflip,scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1[v%d]", i, tileW, tileH, tileW, tileH, i))
			} else {
				filterParts = append(filterParts, fmt.Sprintf("[%d:v]scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1[v%d]", i, tileW, tileH, tileW, tileH, i))
			}
		} else {
			args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=%dx%d:r=24", tileW, tileH))
			filterParts = append(filterParts, fmt.Sprintf("[%d:v]setsar=1[v%d]", i, i))
		}
	}
	if inputCount == 0 {
		writeError(w, http.StatusNotFound, "no video streams found")
		return
	}

	if useSixCam {
		filterParts = append(filterParts, "[v0][v1][v2]hstack=inputs=3[top];[v3][v4][v5]hstack=inputs=3[bot];[top][bot]vstack=inputs=2[out]")
	} else {
		filterParts = append(filterParts, "[v0][v1]hstack=inputs=2[top];[v2][v3]hstack=inputs=2[bot];[top][bot]vstack=inputs=2[out]")
	}
	args = append(args,
		"-filter_complex", strings.Join(filterParts, ";"),
		"-map", "[out]",
		"-an",
		"-shortest",
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-threads", "2",
		"-crf", "26",
		"-pix_fmt", "yuv420p",
		"-movflags", "+faststart",
		outPath,
	)

	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, ffmpegBin, args...).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		writeError(w, http.StatusBadGateway, "2x2 composite export failed: "+msg)
		return
	}

	f, err := os.Open(outPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	gridLabel := "2x2"
	if useSixCam {
		gridLabel = "6cam"
	}
	dlName := fmt.Sprintf("sentryvault-%s-%s.mp4", gridLabel, sanitizeExportToken(seg.Timestamp))
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", dlName))
	http.ServeContent(w, r, dlName, info.ModTime(), f)
}

// exportStitchedAngle concatenates every consecutive 1-minute segment of a single camera angle
// into one seamless full-event MP4 using ffmpeg stream-copy (zero re-encoding CPU overhead).
func (s *Server) exportStitchedAngle(w http.ResponseWriter, r *http.Request, eventDir, eventName string, groups []storage.CameraGroup, angle string) {
	switch angle {
	case "front", "back", "left_repeater", "right_repeater", "left_pillar", "right_pillar":
	default:
		writeError(w, http.StatusBadRequest, "unsupported camera angle")
		return
	}

	var files []string
	for _, g := range groups {
		if fname := g.Angles[angle]; fname != "" {
			files = append(files, filepath.Join(eventDir, fname))
		}
	}
	if len(files) == 0 {
		writeError(w, http.StatusNotFound, "camera angle not available in this event")
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		return
	}
	if len(files) == 1 {
		dlName := fmt.Sprintf("sentryvault-%s-%s-full.mp4", sanitizeExportToken(eventName), sanitizeExportToken(angle))
		s.exportSingleAngle(w, r, files[0], dlName)
		return
	}

	cfg := s.store.Get()
	ffmpegBin := strings.TrimSpace(cfg.Media.FFmpegBinary)
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	if _, err := exec.LookPath(ffmpegBin); err != nil {
		writeError(w, http.StatusServiceUnavailable, "ffmpeg is not installed — download individual segments instead")
		return
	}

	select {
	case s.exportSem <- struct{}{}:
		defer func() { <-s.exportSem }()
	default:
		writeError(w, http.StatusTooManyRequests, "another video export is already running — please wait a moment and retry")
		return
	}

	tmpDir, err := os.MkdirTemp(s.tempDir(), "sentryvault-stitch-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	var listBuf strings.Builder
	for _, fp := range files {
		slashed := filepath.ToSlash(fp)
		escaped := strings.ReplaceAll(slashed, "'", `'\''`)
		listBuf.WriteString("file '")
		listBuf.WriteString(escaped)
		listBuf.WriteString("'\n")
	}
	listPath := filepath.Join(tmpDir, "concat.txt")
	if err := os.WriteFile(listPath, []byte(listBuf.String()), 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	outPath := filepath.Join(tmpDir, "stitched.mp4")

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "concat", "-safe", "0", "-i", listPath,
		"-c", "copy", "-an", "-movflags", "+faststart",
		outPath,
	}
	if out, err := exec.CommandContext(ctx, ffmpegBin, args...).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		writeError(w, http.StatusBadGateway, "full-event stitch failed: "+msg)
		return
	}

	f, err := os.Open(outPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	patched, err := media.NewCTTSPatchingReader(f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	dlName := fmt.Sprintf("sentryvault-%s-%s-full.mp4", sanitizeExportToken(eventName), sanitizeExportToken(angle))
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", dlName))
	http.ServeContent(w, r, dlName, info.ModTime(), patched)
}

func sanitizeExportToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "clip"
	}
	return b.String()
}
