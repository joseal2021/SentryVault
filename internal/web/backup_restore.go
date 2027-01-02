package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/media"
)

type configBackupBundle struct {
	Format          string                  `json:"format"`
	Version         string                  `json:"version"`
	ExportedAt      time.Time               `json:"exported_at"`
	IncludesSecrets bool                    `json:"includes_secrets"`
	Config          config.Config           `json:"config"`
	YTPlaylists     []media.ManagedPlaylist `json:"yt_playlists,omitempty"`
	ABSConnection   *media.ABSConnection    `json:"abs_connection,omitempty"`
	ABSBooks        []media.ABSQueuedBook   `json:"abs_books,omitempty"`
}

// handleConfigExport exports a portable JSON backup of SentryVault's configuration,
// YouTube playlists, and Audiobookshelf setup so users can migrate PC -> Pi or recover fast.
// Dashboard Auth password hash is never exported so restoring never locks out a target device.
func (s *Server) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	includeSecrets := r.URL.Query().Get("include_secrets") != "0"

	cfg := s.store.Get()
	if !includeSecrets {
		cfg = cfg.Sanitized()
	}
	// Never export dashboard password hash
	cfg.Auth = config.AuthConfig{}

	ver := "dev"
	if s.updater != nil {
		ver = s.updater.CurrentVersion()
	}
	bundle := configBackupBundle{
		Format:          "sentryvault-backup-v1",
		Version:         ver,
		ExportedAt:      time.Now().UTC(),
		IncludesSecrets: includeSecrets,
		Config:          cfg,
	}

	if s.ytGrabber != nil {
		bundle.YTPlaylists = s.ytGrabber.Playlists().List()
	}
	if s.absGrabber != nil {
		conn := s.absGrabber.Store().GetConnection()
		if !includeSecrets {
			conn = conn.Sanitized()
		}
		if conn.ServerURL != "" || conn.LibraryID != "" {
			bundle.ABSConnection = &conn
		}
		bundle.ABSBooks = s.absGrabber.Store().ListBooks()
	}

	raw, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	fname := fmt.Sprintf("sentryvault-backup-%s.json", time.Now().Format("20060102-1504"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fname))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// handleConfigImport restores a previously exported SentryVault backup bundle (or raw config.json).
// All server-owned runtime paths, executable binaries, and dashboard auth state stay locked.
func (s *Server) handleConfigImport(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read backup file: "+err.Error())
		return
	}

	var bundle configBackupBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON backup file: "+err.Error())
		return
	}

	var next config.Config
	hasBundleWrapper := bundle.Format == "sentryvault-backup-v1" || bundle.Config.Device.Name != "" || len(bundle.Config.Destinations) > 0 || bundle.Config.Storage.Filesystem != ""
	if hasBundleWrapper {
		next = bundle.Config
	} else {
		// Graceful fallback: accept a raw config.json directly
		if err := json.Unmarshal(raw, &next); err != nil {
			writeError(w, http.StatusBadRequest, "unrecognized backup format")
			return
		}
	}

	// Lock server-owned paths, executable binaries, runtime flags, and auth state
	existing := s.store.Get()
	next.Auth = existing.Auth
	next.Device.DataDir = existing.Device.DataDir
	next.Device.ListenAddr = existing.Device.ListenAddr
	next.Device.MockMode = existing.Device.MockMode
	if next.Storage.Filesystem == "" {
		next.Storage.Filesystem = existing.Storage.Filesystem
	}
	next.Storage.ImagePath = existing.Storage.ImagePath
	next.Storage.MountPoint = existing.Storage.MountPoint
	next.Storage.MockMediaDir = existing.Storage.MockMediaDir
	if next.Storage.GadgetName == "" {
		next.Storage.GadgetName = existing.Storage.GadgetName
	}
	if next.Media.Filesystem == "" {
		next.Media.Filesystem = existing.Media.Filesystem
	}
	next.Media.ImagePath = existing.Media.ImagePath
	next.Media.MountPoint = existing.Media.MountPoint
	next.Media.StagingDir = existing.Media.StagingDir
	next.Media.MockMediaDir = existing.Media.MockMediaDir
	next.Media.FFmpegBinary = existing.Media.FFmpegBinary
	next.Media.YtDlpBinary = existing.Media.YtDlpBinary
	next.Sync.RcloneBinary = existing.Sync.RcloneBinary
	next.Sync.RcloneConfigPath = existing.Sync.RcloneConfigPath
	if next.WiFi.CheckIntervalSec < 5 {
		next.WiFi.CheckIntervalSec = existing.WiFi.CheckIntervalSec
	}
	if next.WiFi.SyncCooldownSec < 10 {
		next.WiFi.SyncCooldownSec = existing.WiFi.SyncCooldownSec
	}
	if next.Retention.MaxUsagePercent < 10 || next.Retention.MaxUsagePercent > 98 {
		next.Retention.MaxUsagePercent = existing.Retention.MaxUsagePercent
	}
	if next.Sync.RcloneTransfers < 1 || next.Sync.RcloneTransfers > 16 {
		next.Sync.RcloneTransfers = existing.Sync.RcloneTransfers
	}

	if err := s.store.Update(next); err != nil {
		writeError(w, http.StatusBadRequest, "imported config failed validation: "+err.Error())
		return
	}

	plCount := 0
	if len(bundle.YTPlaylists) > 0 && s.ytGrabber != nil {
		n, err := s.ytGrabber.Playlists().ImportPlaylists(bundle.YTPlaylists, existing.Media.StagingDir)
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed importing YouTube playlists: "+err.Error())
			return
		}
		plCount = n
		s.ytGrabber.Wake()
	}

	bookCount := 0
	if (bundle.ABSConnection != nil || len(bundle.ABSBooks) > 0) && s.absGrabber != nil {
		n, err := s.absGrabber.Store().ImportState(bundle.ABSConnection, bundle.ABSBooks, existing.Media.StagingDir)
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed importing Audiobookshelf queue: "+err.Error())
			return
		}
		bookCount = n
		s.absGrabber.Wake()
	}

	s.logger.Info("web", "Restored configuration backup (playlists=%d, audiobooks=%d)", plCount, bookCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"playlists_imported": plCount,
		"books_imported":     bookCount,
		"config":             s.store.Get().Sanitized(),
		"message":            fmt.Sprintf("Backup restored (%d playlists, %d audiobooks).", plCount, bookCount),
	})
}
