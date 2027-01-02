package web

import (
	"crypto/rand"
	"embed"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"sentryvault/internal/config"
	"sentryvault/internal/doctor"
	"sentryvault/internal/logging"
	"sentryvault/internal/media"
	"sentryvault/internal/mqtt"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/syncer"
	"sentryvault/internal/updater"
	"sentryvault/internal/wifi"
)

//go:embed static/index.html static/setup.html static/icon.png
var staticFS embed.FS

type Server struct {
	store       *config.Store
	ledger      *state.Ledger
	engine      *syncer.Engine
	logger      *logging.RingLogger
	wifiMgr     *wifi.Manager
	ytGrabber   *media.YTAutoGrabber
	absGrabber  *media.ABSAutoGrabber
	updater        *updater.Updater
	readOnlyViewer bool
	sessions       *sessionManager
	authLimiter *authRateLimiter
	pbkdf2Sem   chan struct{}
	exportSem   chan struct{}
	mux         *http.ServeMux
	randOnce    sync.Once
	randChunk   []byte
}

func NewServer(store *config.Store, ledger *state.Ledger, engine *syncer.Engine, logger *logging.RingLogger) *Server {
	s := &Server{
		store:       store,
		ledger:      ledger,
		engine:      engine,
		logger:      logger,
		sessions:    newSessionManager(),
		authLimiter: newAuthRateLimiter(),
		pbkdf2Sem:   make(chan struct{}, 2),
		exportSem:   make(chan struct{}, 1),
		mux:         http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) SetWiFiManager(mgr *wifi.Manager) {
	s.wifiMgr = mgr
}

func (s *Server) SetYTGrabber(g *media.YTAutoGrabber) {
	s.ytGrabber = g
}

func (s *Server) SetABSGrabber(g *media.ABSAutoGrabber) {
	s.absGrabber = g
}

func (s *Server) SetUpdater(u *updater.Updater) {
	s.updater = u
}

func (s *Server) SetReadOnlyViewer(ro bool) {
	s.readOnlyViewer = ro
}

func (s *Server) tempDir() string {
	dataDir := s.store.Get().Device.DataDir
	if dataDir == "" {
		dataDir = "/data"
	}
	dir := filepath.Join(dataDir, "tmp")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func isMutatingMethod(m string) bool {
	switch m {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func normalizeHostPort(host, scheme string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if strings.HasSuffix(h, ":80") && scheme == "http" {
		return strings.TrimSuffix(h, ":80")
	}
	if strings.HasSuffix(h, ":443") && scheme == "https" {
		return strings.TrimSuffix(h, ":443")
	}
	return h
}

func csrfAllowed(r *http.Request) bool {
	if !isMutatingMethod(r.Method) {
		return true
	}
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		if strings.EqualFold(sfs, "cross-site") {
			return false
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if strings.EqualFold(origin, "null") {
			return false
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return false
		}
		reqScheme := "http"
		if r.TLS != nil {
			reqScheme = "https"
		}
		if normalizeHostPort(u.Host, strings.ToLower(u.Scheme)) != normalizeHostPort(r.Host, reqScheme) {
			return false
		}
	}
	return true
}

// Handler wraps the HTTP mux with a Captive Portal redirect while the Setup Hotspot is active,
// CSRF protection and request size bounds on API endpoints, and optional session authentication
// when Dashboard Password/PIN is enabled.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path

		if strings.HasPrefix(p, "/api/") {
			if !csrfAllowed(r) {
				writeError(w, http.StatusForbidden, "cross-origin request blocked")
				return
			}
			// Bound all JSON/control API bodies to 1 MiB (uploads handle their own streaming limits)
			if r.Body != nil && p != "/api/media/upload" && p != "/api/media/lockchime" {
				r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			}
		}

		if s.wifiMgr != nil && s.wifiMgr.IsHotspotActive() {
			allowed := p == "/setup" ||
				strings.HasPrefix(p, "/api/wifi/") ||
				p == "/api/status" ||
				p == "/api/logs" ||
				p == "/icon.png" ||
				p == "/apple-touch-icon.png" ||
				p == "/apple-touch-icon-precomposed.png" ||
				p == "/favicon.ico"
			if !allowed {
				ip := s.store.Get().WiFi.HotspotIP
				if ip == "" {
					ip = "192.168.4.1"
				}
				http.Redirect(w, r, "http://"+ip+"/setup", http.StatusFound)
				return
			}
			s.mux.ServeHTTP(w, r)
			return
		}

		if s.isAuthEnabled() && strings.HasPrefix(p, "/api/") {
			openAPI := p == "/api/auth/status" || p == "/api/auth/login" || p == "/api/auth/logout"
			if !openAPI && !s.isAuthenticated(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"error":         "authentication required",
					"auth_required": true,
				})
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
	s.mux.HandleFunc("GET /api/config/export", s.handleConfigExport)
	s.mux.HandleFunc("POST /api/config/import", s.handleConfigImport)
	s.mux.HandleFunc("GET /api/storage/breakdown", s.handleStorageBreakdown)
	s.mux.HandleFunc("POST /api/storage/prune", s.handleStoragePrune)
	s.mux.HandleFunc("POST /api/destinations/test", s.handleTestDestination)
	s.mux.HandleFunc("POST /api/notifications/test", s.handleTestNotification)
	s.mux.HandleFunc("POST /api/mqtt/test", s.handleTestMQTT)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
	s.mux.HandleFunc("GET /api/runs", s.handleRuns)
	s.mux.HandleFunc("GET /api/logs", s.handleLogs)
	s.mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("POST /api/auth/password", s.handleAuthPassword)
	s.mux.HandleFunc("GET /api/speedtest", s.handleSpeedTest)
	s.mux.HandleFunc("GET /api/diagnostics", s.handleDiagnostics)
	s.mux.HandleFunc("GET /api/diagnostics/bundle", s.handleDiagnosticsBundle)
	s.mux.HandleFunc("GET /api/doctor", s.handleDoctor)
	s.mux.HandleFunc("GET /api/update/check", s.handleUpdateCheck)
	s.mux.HandleFunc("POST /api/update/apply", s.handleUpdateApply)
	s.mux.HandleFunc("GET /api/tools/ytdlp", s.handleYtDlpStatus)
	s.mux.HandleFunc("POST /api/tools/ytdlp/update", s.handleYtDlpUpdate)
	s.mux.HandleFunc("GET /api/viewer/events", s.handleViewerEvents)
	s.mux.HandleFunc("POST /api/viewer/refresh", s.handleViewerRefresh)
	s.mux.HandleFunc("POST /api/viewer/pin", s.handleViewerPin)
	s.mux.HandleFunc("POST /api/viewer/note", s.handleViewerNote)
	s.mux.HandleFunc("DELETE /api/viewer/event", s.handleViewerDeleteEvent)
	s.mux.HandleFunc("GET /api/viewer/video", s.handleViewerVideo)
	s.mux.HandleFunc("GET /api/viewer/thumb", s.handleViewerThumb)
	s.mux.HandleFunc("GET /api/viewer/export", s.handleViewerExport)
	s.mux.HandleFunc("GET /api/media/staging", s.handleListStagedMedia)
	s.mux.HandleFunc("POST /api/media/upload", s.handleUploadMedia)
	s.mux.HandleFunc("DELETE /api/media/staging", s.handleDeleteStagedMedia)
	s.mux.HandleFunc("GET /api/media/tesla/state", s.handleTeslaStudioState)
	s.mux.HandleFunc("POST /api/media/lockchime", s.handleLockChimeUpload)
	s.mux.HandleFunc("GET /api/media/lockchime/audio", s.handleLockChimeAudio)
	s.mux.HandleFunc("DELETE /api/media/lockchime", s.handleLockChimeDelete)
	s.mux.HandleFunc("POST /api/media/yt/search", s.handleYTSearch)
	s.mux.HandleFunc("GET /api/media/yt/playlists", s.handleYTListPlaylists)
	s.mux.HandleFunc("POST /api/media/yt/playlists", s.handleYTCreatePlaylist)
	s.mux.HandleFunc("DELETE /api/media/yt/playlists/{id}", s.handleYTDeletePlaylist)
	s.mux.HandleFunc("POST /api/media/yt/playlists/{id}/tracks", s.handleYTAddTracks)
	s.mux.HandleFunc("PATCH /api/media/yt/playlists/{id}/tracks/{vid}", s.handleYTEditTrack)
	s.mux.HandleFunc("DELETE /api/media/yt/playlists/{id}/tracks/{vid}", s.handleYTRemoveTrack)
	s.mux.HandleFunc("POST /api/media/yt/playlists/{id}/tracks/{vid}/retry", s.handleYTRetryTrack)
	s.mux.HandleFunc("GET /api/media/yt/playlists/{id}/tracks/{vid}/audio", s.handleYTTrackAudio)
	s.mux.HandleFunc("POST /api/media/yt/watch/check", s.handleYTCheckWatched)
	s.mux.HandleFunc("POST /api/media/yt/pause", s.handleYTPause)
	s.mux.HandleFunc("GET /api/media/abs/state", s.handleABSState)
	s.mux.HandleFunc("POST /api/media/abs/connect", s.handleABSConnect)
	s.mux.HandleFunc("PUT /api/media/abs/settings", s.handleABSSettings)
	s.mux.HandleFunc("GET /api/media/abs/browse", s.handleABSBrowse)
	s.mux.HandleFunc("GET /api/media/abs/cover", s.handleABSCover)
	s.mux.HandleFunc("POST /api/media/abs/queue", s.handleABSQueue)
	s.mux.HandleFunc("PATCH /api/media/abs/queue/{id}", s.handleABSUpdateBook)
	s.mux.HandleFunc("DELETE /api/media/abs/queue/{id}", s.handleABSRemove)
	s.mux.HandleFunc("POST /api/media/abs/queue/{id}/retry", s.handleABSRetry)
	s.mux.HandleFunc("GET /api/media/abs/queue/{id}/files", s.handleABSBookFiles)
	s.mux.HandleFunc("GET /api/media/abs/queue/{id}/audio", s.handleABSBookAudio)
	s.mux.HandleFunc("POST /api/media/abs/reorganize", s.handleABSReorganize)
	s.mux.HandleFunc("POST /api/media/abs/check", s.handleABSCheck)
	s.mux.HandleFunc("GET /setup", s.handleSetupPage)
	s.mux.HandleFunc("GET /manifest.webmanifest", s.handleManifest)
	s.mux.HandleFunc("GET /apple-touch-icon.png", s.handleAppIcon)
	s.mux.HandleFunc("GET /apple-touch-icon-precomposed.png", s.handleAppIcon)
	s.mux.HandleFunc("GET /favicon.ico", s.handleAppIcon)
	s.mux.HandleFunc("GET /api/wifi/setup", s.handleWiFiSetupState)
	s.mux.HandleFunc("POST /api/wifi/scan", s.handleWiFiScan)
	s.mux.HandleFunc("POST /api/wifi/connect", s.handleWiFiConnect)
	s.mux.HandleFunc("POST /api/wifi/hotspot/start", s.handleHotspotStart)
	s.mux.HandleFunc("POST /api/wifi/hotspot/stop", s.handleHotspotStop)

	sub, _ := fs.Sub(staticFS, "static")
	fileServer := http.FileServer(http.FS(sub))
	s.mux.Handle("GET /", fileServer)
}

func (s *Server) handleAppIcon(w http.ResponseWriter, _ *http.Request) {
	raw, err := staticFS.ReadFile("static/icon.png")
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleManifest(w http.ResponseWriter, _ *http.Request) {
	name := s.store.Get().Device.Name
	if name == "" {
		name = "SentryVault"
	}
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	writeJSON(w, http.StatusOK, map[string]any{
		"name":             name,
		"short_name":       "SentryVault",
		"description":      "TeslaCam Dual-LUN Backup & In-Car Media Hub",
		"start_url":        "/",
		"display":          "standalone",
		"background_color": "#171721",
		"theme_color":      "#171721",
		"icons": []map[string]any{
			{
				"src":     "/icon.png",
				"sizes":   "512x512",
				"type":    "image/png",
				"purpose": "any maskable",
			},
		},
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	snap := s.engine.Snapshot()
	ver := "dev"
	if s.updater != nil {
		ver = s.updater.CurrentVersion()
	}
	writeJSON(w, http.StatusOK, struct {
		syncer.StatusSnapshot
		Version string `json:"version"`
	}{
		StatusSnapshot: snap,
		Version:        ver,
	})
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

	// Lock server-owned paths, executable binaries, runtime flags, and auth state so
	// PUT /api/config cannot hijack subprocess binaries, escape data_dir, or bypass password auth.
	existing := s.store.Get()
	next.Auth = existing.Auth
	next.Device.DataDir = existing.Device.DataDir
	next.Device.ListenAddr = existing.Device.ListenAddr
	next.Device.MockMode = existing.Device.MockMode
	next.Storage.ImagePath = existing.Storage.ImagePath
	next.Storage.MountPoint = existing.Storage.MountPoint
	next.Storage.MockMediaDir = existing.Storage.MockMediaDir
	next.Media.ImagePath = existing.Media.ImagePath
	next.Media.MountPoint = existing.Media.MountPoint
	next.Media.StagingDir = existing.Media.StagingDir
	next.Media.MockMediaDir = existing.Media.MockMediaDir
	next.Media.FFmpegBinary = existing.Media.FFmpegBinary
	next.Media.YtDlpBinary = existing.Media.YtDlpBinary
	next.Sync.RcloneBinary = existing.Sync.RcloneBinary
	next.Sync.RcloneConfigPath = existing.Sync.RcloneConfigPath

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

func (s *Server) handleTestMQTT(w http.ResponseWriter, r *http.Request) {
	var mcfg config.MQTTConfig
	if err := json.NewDecoder(r.Body).Decode(&mcfg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid MQTT JSON")
		return
	}
	existing := s.store.Get()
	tmp := existing
	tmp.MQTT = mcfg
	config.PreserveRedactedSecrets(&existing, &tmp)
	if strings.TrimSpace(tmp.MQTT.BrokerURL) == "" {
		writeError(w, http.StatusBadRequest, "broker_url is required")
		return
	}
	if err := mqtt.TestBrokerConnection(r.Context(), tmp.MQTT); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "message": "Connected to MQTT broker!"})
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
	// Stream multipart parts directly into StagingDir (zero /tmp RAM buffering on Pi Zero 2 W)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
		return
	}

	cfg := s.store.Get()
	var category, subfolder string
	var uploaded []string
	var totalBytes int64

	for {
		part, pErr := mr.NextPart()
		if pErr == io.EOF {
			break
		}
		if pErr != nil {
			writeError(w, http.StatusBadRequest, "multipart read error: "+pErr.Error())
			return
		}
		if part.FileName() == "" {
			valBytes, _ := io.ReadAll(io.LimitReader(part, 1024))
			_ = part.Close()
			switch part.FormName() {
			case "category":
				category = strings.TrimSpace(string(valBytes))
			case "subfolder":
				subfolder = strings.TrimSpace(string(valBytes))
			}
			continue
		}

		fname := part.FileName()
		rel, n, saveErr := media.SaveStagedUpload(cfg.Media.StagingDir, category, subfolder, fname, part)
		_ = part.Close()
		if saveErr != nil {
			writeError(w, http.StatusBadRequest, fname+": "+saveErr.Error())
			return
		}
		uploaded = append(uploaded, rel)
		totalBytes += n
	}

	if len(uploaded) == 0 {
		writeError(w, http.StatusBadRequest, "no files provided")
		return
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
	if r.URL.Query().Get("ping") == "1" {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
		return
	}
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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, bundle)
}

type viewerEventDTO struct {
	Key        string                `json:"key"`
	FolderType string                `json:"folder_type"`
	EventTime  string                `json:"event_time"`
	City       string                `json:"city,omitempty"`
	Street     string                `json:"street,omitempty"`
	EstLat     string                `json:"est_lat,omitempty"`
	EstLon     string                `json:"est_lon,omitempty"`
	MapURL     string                `json:"map_url,omitempty"`
	HasThumb   bool                  `json:"has_thumb"`
	Pinned     bool                  `json:"pinned,omitempty"`
	Note       string                `json:"note,omitempty"`
	Reason     string                `json:"reason"`
	Camera     string                `json:"camera"`
	TotalBytes int64                 `json:"total_bytes"`
	Segments   []storage.CameraGroup `json:"segments"`
}

func validateViewerEventKey(raw string) (string, error) {
	clean := strings.Trim(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"), "/")
	parts := strings.Split(clean, "/")
	if len(parts) != 2 {
		return "", os.ErrInvalid
	}
	folder, name := parts[0], parts[1]
	if folder != "SentryClips" && folder != "SavedClips" {
		return "", os.ErrInvalid
	}
	if name == "" || name == "." || name == ".." || strings.Contains(name, "..") {
		return "", os.ErrInvalid
	}
	return folder + "/" + name, nil
}

func (s *Server) handleViewerEvents(w http.ResponseWriter, _ *http.Request) {
	sm := s.engine.Snapshots()
	if sm == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"read_only": s.readOnlyViewer,
			"reason":    "No active snapshot mounted yet. Click Refresh Live Snapshot (requires XFS /data partition) or run in mock mode.",
			"events":    []viewerEventDTO{},
		})
		return
	}
	root, release := sm.Hold()
	if root == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"read_only": s.readOnlyViewer,
			"reason":    "No active snapshot mounted yet. Click Refresh Live Snapshot (requires XFS /data partition) or run in mock mode.",
			"events":    []viewerEventDTO{},
		})
		return
	}
	defer release()

	events, err := storage.ScanTeslaCam(root, []string{"SentryClips", "SavedClips"})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]viewerEventDTO, 0, len(events))
	// Newest first for the video viewer
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if s.ledger != nil && s.ledger.IsPendingDelete(ev.Key) {
			continue
		}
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
			EstLat:     ev.EstLat,
			EstLon:     ev.EstLon,
			MapURL:     buildGoogleMapsURL(ev.EstLat, ev.EstLon),
			HasThumb:   ev.ThumbPath != "",
			Pinned:     s.ledger != nil && s.ledger.IsPinned(ev.Key),
			Note:       ledgerNote(s.ledger, ev.Key),
			Reason:     storage.ReasonLabel(ev.Reason),
			Camera:     storage.CameraLabel(ev.Camera),
			TotalBytes: ev.TotalBytes,
			Segments:   segs,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"read_only": s.readOnlyViewer,
		"events":    out,
	})
}

func (s *Server) handleViewerPin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key    string `json:"key"`
		Pinned bool   `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	cleanKey, err := validateViewerEventKey(body.Key)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid event key (must be SentryClips/<event> or SavedClips/<event>)")
		return
	}
	if err := s.ledger.SetPinned(cleanKey, body.Pinned); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	action := "Unpinned"
	if body.Pinned {
		action = "Pinned (protected from retention pruning)"
	}
	s.logger.Info("viewer", "%s clip %s", action, cleanKey)
	writeJSON(w, http.StatusOK, map[string]any{
		"key":    cleanKey,
		"pinned": body.Pinned,
	})
}

func ledgerNote(l *state.Ledger, key string) string {
	if l == nil {
		return ""
	}
	return l.Note(key)
}

func (s *Server) handleViewerNote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key  string `json:"key"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	cleanKey, err := validateViewerEventKey(body.Key)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid event key")
		return
	}
	note := strings.TrimSpace(body.Note)
	if runes := []rune(note); len(runes) > 280 {
		note = string(runes[:280])
	}
	if err := s.ledger.SetNote(cleanKey, note); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key":  cleanKey,
		"note": note,
	})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	ver := "dev"
	if s.updater != nil {
		ver = s.updater.CurrentVersion()
	}
	rep := doctor.Run(r.Context(), s.store.Get(), ver)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleViewerDeleteEvent(w http.ResponseWriter, r *http.Request) {
	if s.readOnlyViewer {
		writeError(w, http.StatusBadRequest, "Dashcam Viewer is mounted read-only (-teslacam) — delete is disabled to protect your drive")
		return
	}
	rawKey := strings.TrimSpace(r.URL.Query().Get("key"))
	if rawKey == "" && r.Body != nil {
		var body struct {
			Key string `json:"key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawKey = strings.TrimSpace(body.Key)
	}
	cleanKey, err := validateViewerEventKey(rawKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid event key (must be SentryClips/<event> or SavedClips/<event>)")
		return
	}

	cfg := s.store.Get()
	if cfg.Device.MockMode {
		base := filepath.Join(cfg.Storage.MockMediaDir, "TeslaCam")
		target := filepath.Join(base, filepath.FromSlash(cleanKey))
		relCheck, relErr := filepath.Rel(base, target)
		if relErr != nil || relCheck == "." || strings.HasPrefix(relCheck, "..") {
			writeError(w, http.StatusForbidden, "forbidden event path")
			return
		}
		st, statErr := os.Stat(target)
		if statErr != nil || !st.IsDir() {
			writeError(w, http.StatusNotFound, "clip event not found")
			return
		}
		if err := os.RemoveAll(target); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = s.ledger.SetPinned(cleanKey, false)
		_ = s.ledger.CompletePendingDelete(cleanKey)
		s.logger.Info("viewer", "Deleted clip %s from mock TeslaCam storage", cleanKey)
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted": cleanKey,
			"mode":    "immediate",
			"message": "Clip permanently deleted.",
		})
		return
	}

	if err := s.ledger.MarkPendingDelete(cleanKey, true); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logger.Info("viewer", "Queued clip %s for deletion on next sync cycle", cleanKey)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"deleted": cleanKey,
		"mode":    "queued_for_sync",
		"message": "Clip hidden now and queued for deletion on the next TeslaCam sync.",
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
	if sm == nil {
		http.Error(w, "no active snapshot", http.StatusNotFound)
		return
	}
	root, release := sm.Hold()
	if root == "" {
		http.Error(w, "no active snapshot", http.StatusNotFound)
		return
	}
	defer release()

	key := filepath.Clean(filepath.FromSlash(r.URL.Query().Get("key")))
	file := filepath.Base(r.URL.Query().Get("file"))
	if key == "." || strings.HasPrefix(key, "..") || filepath.IsAbs(key) || !strings.HasSuffix(strings.ToLower(file), ".mp4") {
		http.Error(w, "invalid video path", http.StatusBadRequest)
		return
	}

	base := filepath.Join(root, "TeslaCam")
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

func (s *Server) handleYTSearch(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	var body struct {
		Query     string `json:"query"`
		Limit     int    `json:"limit"`
		MusicOnly *bool  `json:"music_only"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid search JSON")
		return
	}
	musicOnly := true
	if body.MusicOnly != nil {
		musicOnly = *body.MusicOnly
	}
	results, mockFallback, err := s.ytGrabber.SearchWithOptions(r.Context(), body.Query, body.Limit, musicOnly)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":       results,
		"mock_fallback": mockFallback,
	})
}

func (s *Server) handleYTListPlaylists(w http.ResponseWriter, _ *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"paused":    s.ytGrabber.IsPaused(),
		"playlists": s.ytGrabber.Playlists().List(),
	})
}

func (s *Server) handleYTCreatePlaylist(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	var body struct {
		Name         string `json:"name"`
		AudioFormat  string `json:"audio_format"`
		AudioQuality string `json:"audio_quality"`
		AutoWatchURL string `json:"auto_watch_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid playlist JSON")
		return
	}
	pl, err := s.ytGrabber.Playlists().CreatePlaylist(body.Name, body.AudioFormat, body.AudioQuality, body.AutoWatchURL)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(pl.AutoWatchURL) != "" {
		go s.ytGrabber.CheckWatchedPlaylists(r.Context())
	}
	writeJSON(w, http.StatusCreated, pl)
}

func (s *Server) handleYTDeletePlaylist(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	id := r.PathValue("id")
	if err := s.ytGrabber.Playlists().DeletePlaylist(id); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleYTAddTracks(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	id := r.PathValue("id")
	var body struct {
		Tracks []media.SearchResult `json:"tracks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid tracks JSON")
		return
	}
	added, err := s.ytGrabber.Playlists().AddTracks(id, body.Tracks)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if added > 0 {
		s.ytGrabber.Wake()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"added": added})
}

func (s *Server) handleYTEditTrack(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	var body struct {
		Title  string `json:"title"`
		Artist string `json:"artist"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	tr, err := s.ytGrabber.EditTrackMetadata(r.Context(), r.PathValue("id"), r.PathValue("vid"), body.Title, body.Artist)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tr)
}

func (s *Server) handleYTRemoveTrack(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	id := r.PathValue("id")
	vid := r.PathValue("vid")
	rel, err := s.ytGrabber.Playlists().RemoveTrack(id, vid)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if rel != "" {
		_ = media.DeleteStagedFile(s.store.Get().Media.StagingDir, rel)
	}
	writeJSON(w, http.StatusOK, map[string]string{"removed": vid})
}

func (s *Server) handleYTRetryTrack(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	if err := s.ytGrabber.Playlists().RetryTrack(r.PathValue("id"), r.PathValue("vid")); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	s.ytGrabber.Wake()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "requeued"})
}

// handleYTTrackAudio streams a downloaded playlist track with Range support so users can
// preview grabbed audio directly in the browser to verify the right track was downloaded.
func (s *Server) handleYTTrackAudio(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		http.Error(w, "YouTube grabber not initialized", http.StatusServiceUnavailable)
		return
	}
	plID := r.PathValue("id")
	vid := r.PathValue("vid")

	var relPath string
	for _, pl := range s.ytGrabber.Playlists().List() {
		if pl.ID != plID {
			continue
		}
		for _, tr := range pl.Tracks {
			if tr.VideoID == vid {
				relPath = tr.FileRelPath
				break
			}
		}
		break
	}
	if strings.TrimSpace(relPath) == "" {
		http.Error(w, "track audio not downloaded yet", http.StatusNotFound)
		return
	}

	clean := filepath.Clean(filepath.FromSlash(relPath))
	if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		http.Error(w, "invalid audio path", http.StatusBadRequest)
		return
	}

	cfg := s.store.Get()
	roots := []string{cfg.Media.StagingDir}
	if cfg.Media.MockMediaDir != "" {
		roots = append(roots, cfg.Media.MockMediaDir)
	}
	if cfg.Media.MountPoint != "" {
		roots = append(roots, cfg.Media.MountPoint)
	}

	var fullPath string
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		cand := filepath.Join(root, clean)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			fullPath = cand
			break
		}
	}
	if fullPath == "" {
		http.Error(w, "audio file not currently accessible (may already be flushed to Tesla USB)", http.StatusNotFound)
		return
	}

	f, err := os.Open(fullPath)
	if err != nil {
		http.Error(w, "cannot open audio file", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.Error(w, "stat failed", http.StatusInternalServerError)
		return
	}

	switch strings.ToLower(filepath.Ext(fullPath)) {
	case ".mp3":
		w.Header().Set("Content-Type", "audio/mpeg")
	case ".m4a", ".mp4":
		w.Header().Set("Content-Type", "audio/mp4")
	case ".opus", ".ogg":
		w.Header().Set("Content-Type", "audio/ogg")
	case ".flac":
		w.Header().Set("Content-Type", "audio/flac")
	case ".wav":
		w.Header().Set("Content-Type", "audio/wav")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filepath.Base(fullPath), st.ModTime(), f)
}

func (s *Server) handleYTCheckWatched(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	added := s.ytGrabber.CheckWatchedPlaylists(r.Context())
	writeJSON(w, http.StatusOK, map[string]int{"added": added})
}

func (s *Server) handleYTPause(w http.ResponseWriter, r *http.Request) {
	if s.ytGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "YouTube grabber not initialized")
		return
	}
	var body struct {
		Paused bool `json:"paused"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.ytGrabber.SetPaused(body.Paused)
	writeJSON(w, http.StatusOK, map[string]bool{"paused": body.Paused})
}

func (s *Server) handleABSState(w http.ResponseWriter, _ *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	st := s.absGrabber.Store()
	writeJSON(w, http.StatusOK, map[string]any{
		"connection":    st.GetConnection().Sanitized(),
		"paused":        s.absGrabber.IsPaused(),
		"last_check_at": st.LastCheckAt(),
		"books":         st.ListBooks(),
	})
}

func (s *Server) handleABSConnect(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	var body struct {
		ServerURL string `json:"server_url"`
		APIKey    string `json:"api_key"`
		Username  string `json:"username"`
		Password  string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	token := strings.TrimSpace(body.APIKey)
	if token == "" && strings.TrimSpace(body.Username) != "" && body.ServerURL != "demo" {
		var err error
		token, err = s.absGrabber.Login(r.Context(), body.ServerURL, body.Username, body.Password)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}

	cur := s.absGrabber.Store().GetConnection()
	cur.ServerURL = strings.TrimSpace(body.ServerURL)
	if token != "" {
		cur.APIKey = token
	}
	if err := s.absGrabber.Store().SaveConnection(cur); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	libs, err := s.absGrabber.BrowseLibraries(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	if cur.LibraryID == "" && len(libs) > 0 {
		for _, l := range libs {
			if l.MediaType == "book" {
				cur.LibraryID = l.ID
				break
			}
		}
		if cur.LibraryID == "" {
			cur.LibraryID = libs[0].ID
		}
		_ = s.absGrabber.Store().SaveConnection(cur)
	}

	cols, _ := s.absGrabber.BrowseCollections(r.Context(), cur.LibraryID)
	writeJSON(w, http.StatusOK, map[string]any{
		"connection":  s.absGrabber.Store().GetConnection().Sanitized(),
		"libraries":   libs,
		"collections": cols,
	})
}

func (s *Server) handleABSSettings(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	var next media.ABSConnection
	if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
		writeError(w, http.StatusBadRequest, "invalid settings JSON")
		return
	}
	if err := s.absGrabber.Store().SaveConnection(next); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if next.AutoGrabInProg || next.AutoGrabCollect {
		go func() { _, _ = s.absGrabber.CheckAutoGrabRules(r.Context()) }()
	}
	cols, _ := s.absGrabber.BrowseCollections(r.Context(), next.LibraryID)
	writeJSON(w, http.StatusOK, map[string]any{
		"connection":  s.absGrabber.Store().GetConnection().Sanitized(),
		"collections": cols,
	})
}

func (s *Server) handleABSBrowse(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	q := r.URL.Query()
	conn := s.absGrabber.Store().GetConnection()
	mode := q.Get("mode")
	if mode == "" {
		mode = "in_progress"
	}
	libID := q.Get("library_id")
	if libID == "" {
		libID = conn.LibraryID
	}
	colID := q.Get("collection_id")
	if colID == "" {
		colID = conn.CollectionID
	}

	books, err := s.absGrabber.BrowseBooks(r.Context(), mode, libID, colID, q.Get("q"))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"books": books})
}

var safeABSIDRe = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,128}$`)

func sanitizeCoverContentType(raw string) string {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	if err != nil {
		return "image/jpeg"
	}
	switch strings.ToLower(mt) {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		return strings.ToLower(mt)
	default:
		return "image/jpeg"
	}
}

func (s *Server) handleABSCover(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" || !safeABSIDRe.MatchString(id) || strings.Contains(id, "..") {
		http.Error(w, "invalid cover id", http.StatusBadRequest)
		return
	}
	data, ct, err := s.absGrabber.FetchCover(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", sanitizeCoverContentType(ct))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleABSQueue(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	var body struct {
		Books []media.ABSBookSummary `json:"books"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid books JSON")
		return
	}
	added, err := s.absGrabber.Store().QueueBooks(body.Books)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if added > 0 {
		s.absGrabber.Wake()
	}
	writeJSON(w, http.StatusAccepted, map[string]int{"added": added})
}

func (s *Server) handleABSRemove(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	id := r.PathValue("id")
	rel, err := s.absGrabber.Store().RemoveBook(id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if rel != "" {
		clean := filepath.Clean(filepath.FromSlash(rel))
		if clean != "" && clean != "." && clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator)) && !filepath.IsAbs(clean) {
			stagingAbs, err1 := filepath.Abs(s.store.Get().Media.StagingDir)
			targetAbs, err2 := filepath.Abs(filepath.Join(stagingAbs, clean))
			if err1 == nil && err2 == nil {
				if relCheck, err := filepath.Rel(stagingAbs, targetAbs); err == nil && relCheck != "." && !strings.HasPrefix(relCheck, "..") {
					_ = os.RemoveAll(targetAbs)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"removed": id})
}

func (s *Server) handleABSRetry(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	if err := s.absGrabber.Store().RetryBook(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	s.absGrabber.Wake()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "requeued"})
}

type absPlayableFile struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Label string `json:"label"`
	Size  int64  `json:"size"`
}

func isPlayableAudioExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".m4a", ".m4b", ".mp3", ".flac", ".ogg", ".wav", ".opus", ".aac", ".mp4":
		return true
	default:
		return false
	}
}

func (s *Server) resolveABSBookFiles(itemID string) (media.ABSQueuedBook, string, []absPlayableFile, error) {
	var book media.ABSQueuedBook
	found := false
	for _, b := range s.absGrabber.Store().ListBooks() {
		if b.ItemID == itemID {
			book = b
			found = true
			break
		}
	}
	if !found || strings.TrimSpace(book.FolderRel) == "" {
		return book, "", nil, os.ErrNotExist
	}

	clean := filepath.Clean(filepath.FromSlash(book.FolderRel))
	if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return book, "", nil, os.ErrInvalid
	}

	cfg := s.store.Get()
	roots := []string{cfg.Media.StagingDir}
	if cfg.Media.MockMediaDir != "" {
		roots = append(roots, cfg.Media.MockMediaDir)
	}
	if cfg.Media.MountPoint != "" {
		roots = append(roots, cfg.Media.MountPoint)
	}

	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		dir := filepath.Join(root, clean)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		sizes := make(map[string]int64)
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(e.Name(), ".tmp") {
				continue
			}
			if !isPlayableAudioExt(filepath.Ext(e.Name())) {
				continue
			}
			info, iErr := e.Info()
			if iErr != nil || info.Size() == 0 {
				continue
			}
			names = append(names, e.Name())
			sizes[e.Name()] = info.Size()
		}
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		files := make([]absPlayableFile, len(names))
		for i, n := range names {
			files[i] = absPlayableFile{
				Index: i,
				Name:  n,
				Label: strings.TrimSuffix(n, filepath.Ext(n)),
				Size:  sizes[n],
			}
		}
		return book, dir, files, nil
	}
	return book, "", nil, os.ErrNotExist
}

func (s *Server) handleABSBookFiles(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	book, _, files, err := s.resolveABSBookFiles(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "audiobook audio files not currently accessible (may still be downloading or flushed to Tesla USB)")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item_id": book.ItemID,
		"title":   book.Title,
		"author":  book.Author,
		"files":   files,
	})
}

func (s *Server) handleABSBookAudio(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		http.Error(w, "Audiobookshelf grabber not initialized", http.StatusServiceUnavailable)
		return
	}
	_, bookDir, files, err := s.resolveABSBookFiles(r.PathValue("id"))
	if err != nil || len(files) == 0 {
		http.Error(w, "audiobook audio not currently accessible", http.StatusNotFound)
		return
	}

	reqFile := strings.TrimSpace(r.URL.Query().Get("file"))
	target := files[0].Name
	if reqFile != "" {
		if filepath.Base(reqFile) != reqFile || strings.ContainsAny(reqFile, `/\`) || strings.HasPrefix(reqFile, ".") {
			http.Error(w, "invalid audio filename", http.StatusBadRequest)
			return
		}
		matched := false
		for _, f := range files {
			if f.Name == reqFile {
				target = f.Name
				matched = true
				break
			}
		}
		if !matched {
			http.Error(w, "requested chapter file not found", http.StatusNotFound)
			return
		}
	}

	fullPath := filepath.Join(bookDir, target)
	f, err := os.Open(fullPath)
	if err != nil {
		http.Error(w, "cannot open audiobook file", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.Error(w, "stat failed", http.StatusInternalServerError)
		return
	}

	switch strings.ToLower(filepath.Ext(fullPath)) {
	case ".mp3":
		w.Header().Set("Content-Type", "audio/mpeg")
	case ".m4a", ".m4b", ".mp4", ".aac":
		w.Header().Set("Content-Type", "audio/mp4")
	case ".opus", ".ogg":
		w.Header().Set("Content-Type", "audio/ogg")
	case ".flac":
		w.Header().Set("Content-Type", "audio/flac")
	case ".wav":
		w.Header().Set("Content-Type", "audio/wav")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filepath.Base(fullPath), st.ModTime(), f)
}

func (s *Server) handleABSCheck(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	added, err := s.absGrabber.CheckAutoGrabRules(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"added": added})
}

func (s *Server) handleABSReorganize(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	moved, err := s.absGrabber.ReorganizeBooks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"moved": moved,
		"books": s.absGrabber.Store().ListBooks(),
	})
}

func (s *Server) handleABSUpdateBook(w http.ResponseWriter, r *http.Request) {
	if s.absGrabber == nil {
		writeError(w, http.StatusServiceUnavailable, "Audiobookshelf grabber not initialized")
		return
	}
	var body struct {
		Series    string `json:"series"`
		SeriesSeq string `json:"series_seq"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	updated, err := s.absGrabber.UpdateBookFolder(r.PathValue("id"), body.Series, body.SeriesSeq)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "self-updater not initialized")
		return
	}
	info, err := s.updater.Check(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "self-updater not initialized")
		return
	}
	info, err := s.updater.Apply(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "updating",
		"version":         info.LatestVersion,
		"verified_sha256": info.VerifiedSHA256,
		"message":         "Downloaded " + info.LatestVersion + " — restarting SentryVault now. Reload in ~10 seconds.",
	})
}

func (s *Server) handleYtDlpStatus(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater not initialized")
		return
	}
	writeJSON(w, http.StatusOK, s.updater.YtDlpStatus(r.Context()))
}

func (s *Server) handleYtDlpUpdate(w http.ResponseWriter, r *http.Request) {
	if s.updater == nil {
		writeError(w, http.StatusServiceUnavailable, "updater not initialized")
		return
	}
	info, err := s.updater.UpdateYtDlp(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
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
