package web

import (
	"crypto/rand"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
	"sentryvault/internal/media"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/syncer"
	"sentryvault/internal/wifi"
)

//go:embed static/index.html static/setup.html
var staticFS embed.FS

type Server struct {
	store     *config.Store
	ledger    *state.Ledger
	engine    *syncer.Engine
	logger    *logging.RingLogger
	wifiMgr   *wifi.Manager
	mux       *http.ServeMux
	randOnce  sync.Once
	randChunk []byte
}

func NewServer(store *config.Store, ledger *state.Ledger, engine *syncer.Engine, logger *logging.RingLogger) *Server {
	s := &Server{
		store:  store,
		ledger: ledger,
		engine: engine,
		logger: logger,
		mux:    http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) SetWiFiManager(mgr *wifi.Manager) {
	s.wifiMgr = mgr
}

// Handler wraps the HTTP mux with a Captive Portal redirect while the Setup Hotspot is active.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.wifiMgr != nil && s.wifiMgr.IsHotspotActive() {
			p := r.URL.Path
			allowed := p == "/setup" ||
				strings.HasPrefix(p, "/api/wifi/") ||
				p == "/api/status" ||
				p == "/api/logs"
			if !allowed {
				ip := s.store.Get().WiFi.HotspotIP
				if ip == "" {
					ip = "192.168.4.1"
				}
				http.Redirect(w, r, "http://"+ip+"/setup", http.StatusFound)
				return
			}
		}
		s.mux.ServeHTTP(w, r)
	})
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/status", s.handleStatus)
	s.mux.HandleFunc("POST /api/sync/now", s.handleSyncNow)
	s.mux.HandleFunc("POST /api/sync/pause", s.handlePause)
	s.mux.HandleFunc("POST /api/gadget/toggle", s.handleToggleGadget)
	s.mux.HandleFunc("GET /api/config", s.handleGetConfig)
	s.mux.HandleFunc("PUT /api/config", s.handleUpdateConfig)
	s.mux.HandleFunc("POST /api/destinations/test", s.handleTestDestination)
	s.mux.HandleFunc("POST /api/notifications/test", s.handleTestNotification)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
	s.mux.HandleFunc("GET /api/runs", s.handleRuns)
	s.mux.HandleFunc("GET /api/logs", s.handleLogs)
	s.mux.HandleFunc("GET /api/speedtest", s.handleSpeedTest)
	s.mux.HandleFunc("GET /api/diagnostics", s.handleDiagnostics)
	s.mux.HandleFunc("GET /api/viewer/events", s.handleViewerEvents)
	s.mux.HandleFunc("POST /api/viewer/refresh", s.handleViewerRefresh)
	s.mux.HandleFunc("GET /api/viewer/video", s.handleViewerVideo)
	s.mux.HandleFunc("GET /api/media/staging", s.handleListStagedMedia)
	s.mux.HandleFunc("POST /api/media/upload", s.handleUploadMedia)
	s.mux.HandleFunc("DELETE /api/media/staging", s.handleDeleteStagedMedia)
	s.mux.HandleFunc("GET /setup", s.handleSetupPage)
	s.mux.HandleFunc("GET /api/wifi/setup", s.handleWiFiSetupState)
	s.mux.HandleFunc("POST /api/wifi/scan", s.handleWiFiScan)
	s.mux.HandleFunc("POST /api/wifi/connect", s.handleWiFiConnect)
	s.mux.HandleFunc("POST /api/wifi/hotspot/start", s.handleHotspotStart)
	s.mux.HandleFunc("POST /api/wifi/hotspot/stop", s.handleHotspotStop)

	sub, _ := fs.Sub(staticFS, "static")
	fileServer := http.FileServer(http.FS(sub))
	s.mux.Handle("GET /", fileServer)
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Snapshot())
}

func (s *Server) handleSyncNow(w http.ResponseWriter, _ *http.Request) {
	s.engine.TriggerManualSync()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "triggered"})
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Paused bool `json:"paused"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	s.engine.SetPaused(body.Paused)
	writeJSON(w, http.StatusOK, map[string]bool{"paused": body.Paused})
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Get().Sanitized())
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var next config.Config
	if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if err := s.store.Update(next); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.logger.Info("web", "Configuration updated via dashboard")
	writeJSON(w, http.StatusOK, s.store.Get().Sanitized())
}

func (s *Server) handleTestDestination(w http.ResponseWriter, r *http.Request) {
	var dest config.Destination
	if err := json.NewDecoder(r.Body).Decode(&dest); err != nil {
		writeError(w, http.StatusBadRequest, "invalid destination JSON")
		return
	}
	if err := s.engine.TestDestination(r.Context(), dest); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "message": "Connection succeeded!"})
}

func (s *Server) handleTestNotification(w http.ResponseWriter, r *http.Request) {
	var ch config.NotificationChannel
	if err := json.NewDecoder(r.Body).Decode(&ch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid notification JSON")
		return
	}
	if err := s.engine.TestNotification(r.Context(), ch); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "message": "Test notification sent!"})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	limit := parseLimit(r, 100)
	writeJSON(w, http.StatusOK, s.ledger.ListEvents(limit))
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	limit := parseLimit(r, 25)
	writeJSON(w, http.StatusOK, s.ledger.ListSyncRuns(limit))
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	limit := parseLimit(r, 200)
	writeJSON(w, http.StatusOK, s.logger.Recent(limit))
}

func (s *Server) handleListStagedMedia(w http.ResponseWriter, _ *http.Request) {
	cfg := s.store.Get()
	files, err := media.ListStagedFiles(cfg.Media.StagingDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, files)
}

func (s *Server) handleUploadMedia(w http.ResponseWriter, r *http.Request) {
	// Stream multipart form with 32 MiB memory buffer so large audiobooks don't exhaust Pi Zero 2 W RAM
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
		return
	}
	category := r.FormValue("category")
	subfolder := r.FormValue("subfolder")
	headers := r.MultipartForm.File["files"]
	if len(headers) == 0 {
		writeError(w, http.StatusBadRequest, "no files provided")
		return
	}

	cfg := s.store.Get()
	var uploaded []string
	var totalBytes int64
	for _, fh := range headers {
		f, err := fh.Open()
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		rel, n, saveErr := media.SaveStagedUpload(cfg.Media.StagingDir, category, subfolder, fh.Filename, f)
		_ = f.Close()
		if saveErr != nil {
			writeError(w, http.StatusBadRequest, fh.Filename+": "+saveErr.Error())
			return
		}
		uploaded = append(uploaded, rel)
		totalBytes += n
	}

	s.logger.Info("media", "Queued %d uploaded file(s) (%.1f MB) in staging", len(uploaded), float64(totalBytes)/(1024*1024))
	writeJSON(w, http.StatusCreated, map[string]any{
		"uploaded":    uploaded,
		"total_bytes": totalBytes,
	})
}

func (s *Server) handleDeleteStagedMedia(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if rel == "" {
		writeError(w, http.StatusBadRequest, "missing path query parameter")
		return
	}
	cfg := s.store.Get()
	if err := media.DeleteStagedFile(cfg.Media.StagingDir, rel); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": rel})
}

func (s *Server) handleSetupPage(w http.ResponseWriter, _ *http.Request) {
	raw, err := staticFS.ReadFile("static/setup.html")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "setup page missing")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleWiFiSetupState(w http.ResponseWriter, r *http.Request) {
	if s.wifiMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "Wi-Fi manager not initialized")
		return
	}
	writeJSON(w, http.StatusOK, s.wifiMgr.State(r.Context()))
}

func (s *Server) handleWiFiScan(w http.ResponseWriter, r *http.Request) {
	if s.wifiMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "Wi-Fi manager not initialized")
		return
	}
	nets, err := s.wifiMgr.Rescan(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"networks": nets})
}

func (s *Server) handleWiFiConnect(w http.ResponseWriter, r *http.Request) {
	if s.wifiMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "Wi-Fi manager not initialized")
		return
	}
	var body struct {
		SSID     string `json:"ssid"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := s.wifiMgr.ConnectAsync(body.SSID, body.Password); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{
		"status":   "connecting",
		"ssid":     body.SSID,
		"next_url": "http://sentryvault.local",
	})
}

func (s *Server) handleHotspotStart(w http.ResponseWriter, r *http.Request) {
	if s.wifiMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "Wi-Fi manager not initialized")
		return
	}
	if err := s.wifiMgr.StartHotspot(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.wifiMgr.State(r.Context()))
}

func (s *Server) handleHotspotStop(w http.ResponseWriter, r *http.Request) {
	if s.wifiMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "Wi-Fi manager not initialized")
		return
	}
	if err := s.wifiMgr.StopHotspot(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.wifiMgr.State(r.Context()))
}

func (s *Server) handleToggleGadget(w http.ResponseWriter, r *http.Request) {
	attached, err := s.engine.ToggleGadget(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"gadget_attached": attached})
}

// handleSpeedTest streams a pre-generated 1 MiB incompressible random buffer repeatedly
// so users can benchmark garage Wi-Fi throughput with minimal CPU overhead on Pi Zero 2 W.
func (s *Server) handleSpeedTest(w http.ResponseWriter, r *http.Request) {
	s.randOnce.Do(func() {
		s.randChunk = make([]byte, 1024*1024)
		_, _ = rand.Read(s.randChunk)
	})

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	const maxChunks = 32 // up to 32 MiB per test run
	for i := 0; i < maxChunks; i++ {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		if _, err := w.Write(s.randChunk); err != nil {
			return
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func (s *Server) handleDiagnostics(w http.ResponseWriter, _ *http.Request) {
	bundle := map[string]any{
		"status":    s.engine.Snapshot(),
		"config":    s.store.Get().Sanitized(),
		"sync_runs": s.ledger.ListSyncRuns(25),
		"logs":      s.logger.Recent(300),
	}
	w.Header().Set("Content-Disposition", `attachment; filename="sentryvault-diagnostics.json"`)
	writeJSON(w, http.StatusOK, bundle)
}

type viewerEventDTO struct {
	Key        string                `json:"key"`
	FolderType string                `json:"folder_type"`
	EventTime  string                `json:"event_time"`
	City       string                `json:"city,omitempty"`
	Street     string                `json:"street,omitempty"`
	Reason     string                `json:"reason"`
	Camera     string                `json:"camera"`
	TotalBytes int64                 `json:"total_bytes"`
	Segments   []storage.CameraGroup `json:"segments"`
}

func (s *Server) handleViewerEvents(w http.ResponseWriter, _ *http.Request) {
	sm := s.engine.Snapshots()
	if sm == nil || sm.ViewerRoot() == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"reason":    "No active snapshot mounted yet. Click Refresh Live Snapshot (requires XFS /data partition) or run in mock mode.",
			"events":    []viewerEventDTO{},
		})
		return
	}

	events, err := storage.ScanTeslaCam(sm.ViewerRoot(), []string{"SentryClips", "SavedClips"})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]viewerEventDTO, 0, len(events))
	// Newest first for the video viewer
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		segs, _ := storage.ListEventCameraGroups(ev.AbsPath)
		if len(segs) == 0 {
			continue
		}
		out = append(out, viewerEventDTO{
			Key:        ev.Key,
			FolderType: ev.FolderType,
			EventTime:  ev.EventTime.Format("2006-01-02 15:04:05 UTC"),
			City:       ev.City,
			Street:     ev.Street,
			Reason:     storage.ReasonLabel(ev.Reason),
			Camera:     storage.CameraLabel(ev.Camera),
			TotalBytes: ev.TotalBytes,
			Segments:   segs,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"events":    out,
	})
}

func (s *Server) handleViewerRefresh(w http.ResponseWriter, r *http.Request) {
	sm := s.engine.Snapshots()
	cfg := s.store.Get()
	if sm == nil {
		writeError(w, http.StatusServiceUnavailable, "snapshot manager not configured")
		return
	}
	if cfg.Device.MockMode {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "mode": "mock"})
		return
	}
	if _, err := sm.RefreshSnapshot(r.Context(), cfg.Storage.ImagePath); err != nil {
		writeError(w, http.StatusBadRequest, "Snapshot refresh failed (is /data formatted as XFS with reflink=1?): "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleViewerVideo streams a TeslaCam MP4 through our pure-Go CTTSPatchingReader
// so Chromium/Edge/Safari play Tesla clips smoothly with full HTTP Range seeking.
func (s *Server) handleViewerVideo(w http.ResponseWriter, r *http.Request) {
	sm := s.engine.Snapshots()
	if sm == nil || sm.ViewerRoot() == "" {
		http.Error(w, "no active snapshot", http.StatusNotFound)
		return
	}

	key := filepath.Clean(filepath.FromSlash(r.URL.Query().Get("key")))
	file := filepath.Base(r.URL.Query().Get("file"))
	if key == "." || strings.HasPrefix(key, "..") || filepath.IsAbs(key) || !strings.HasSuffix(strings.ToLower(file), ".mp4") {
		http.Error(w, "invalid video path", http.StatusBadRequest)
		return
	}

	base := filepath.Join(sm.ViewerRoot(), "TeslaCam")
	fullPath := filepath.Join(base, key, file)
	relCheck, err := filepath.Rel(base, fullPath)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	f, err := os.Open(fullPath)
	if err != nil {
		http.Error(w, "video not found", http.StatusNotFound)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		http.Error(w, "stat failed", http.StatusInternalServerError)
		return
	}

	patched, err := media.NewCTTSPatchingReader(f)
	if err != nil {
		http.Error(w, "video read error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	http.ServeContent(w, r, file, info.ModTime(), patched)
}

func parseLimit(r *http.Request, def int) int {
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
