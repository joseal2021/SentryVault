package syncer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/gadget"
	"sentryvault/internal/logging"
	"sentryvault/internal/media"
	"sentryvault/internal/notify"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/system"
	"sentryvault/internal/uploader"
	"sentryvault/internal/wifi"
)

type Phase string

const (
	PhaseRecording    Phase = "RECORDING"
	PhaseWaitingIdle  Phase = "WAITING_IDLE"
	PhaseDetaching    Phase = "DETACHING"
	PhaseMounting     Phase = "MOUNTING"
	PhaseSyncing      Phase = "SYNCING"
	PhaseSyncingMedia Phase = "SYNCING_MEDIA"
	PhasePruning      Phase = "PRUNING"
	PhaseReattaching  Phase = "REATTACHING"
	PhasePaused       Phase = "PAUSED"
	PhaseQuietHours   Phase = "QUIET_HOURS"
	PhaseError        Phase = "ERROR"
)

type StatusSnapshot struct {
	DeviceName         string             `json:"device_name"`
	MockMode           bool               `json:"mock_mode"`
	Phase              Phase              `json:"phase"`
	Paused             bool               `json:"paused"`
	InQuietHours       bool               `json:"in_quiet_hours,omitempty"`
	QuietWindowLabel   string             `json:"quiet_window_label,omitempty"`
	PendingDeleteCount int                `json:"pending_delete_count,omitempty"`
	MQTTConnected      bool               `json:"mqtt_connected,omitempty"`
	MQTTLastError      string             `json:"mqtt_last_error,omitempty"`
	GadgetAttached     bool               `json:"gadget_attached"`
	ImageMounted     bool               `json:"image_mounted"`
	MediaEnabled     bool               `json:"media_enabled"`
	MediaMounted     bool               `json:"media_mounted"`
	StagedMediaCount int                `json:"staged_media_count"`
	SnapshotMode     bool               `json:"snapshot_mode"`
	Telemetry        system.Telemetry   `json:"telemetry"`
	Health           state.HealthStats  `json:"health"`
	WiFi             wifi.Status        `json:"wifi"`
	ImageUsage       storage.UsageStats `json:"image_usage"`
	MediaUsage       storage.UsageStats `json:"media_usage"`
	DataUsage        storage.UsageStats `json:"data_usage"`
	ActiveProgress   *uploader.Progress `json:"active_progress,omitempty"`
	LastSyncAt       *time.Time         `json:"last_sync_at,omitempty"`
	LastError        string             `json:"last_error,omitempty"`
	UptimeSec        int64              `json:"uptime_sec"`
}

type Engine struct {
	store        *config.Store
	ledger       *state.Ledger
	gadget       gadget.Controller
	mounter      storage.Mounter
	mediaMounter storage.Mounter
	mediaSyncer  *media.Syncer
	snapshots    *storage.SnapshotManager
	wifiMon      wifi.Monitor
	uploader     uploader.Uploader
	notifier     *notify.Dispatcher
	logger       *logging.RingLogger

	startedAt time.Time
	manualCh  chan struct{}
	syncMu    sync.Mutex
	loopDone  chan struct{}

	mu             sync.RWMutex
	started        bool
	phase          Phase
	paused         bool
	wifiStatus     wifi.Status
	imageUsage     storage.UsageStats
	mediaUsage     storage.UsageStats
	dataUsage      storage.UsageStats
	activeProgress *uploader.Progress
	lastSyncAt     *time.Time
	lastError      string
	homeSince      time.Time

	telemetryMu     sync.Mutex
	cachedTelemetry system.Telemetry
	telemetryAt     time.Time

	mqttStatusFn func() (bool, string)
}

func (e *Engine) SetMQTTStatusFunc(fn func() (bool, string)) {
	e.mu.Lock()
	e.mqttStatusFn = fn
	e.mu.Unlock()
}

func NewEngine(
	store *config.Store,
	ledger *state.Ledger,
	gadgetCtrl gadget.Controller,
	mounter storage.Mounter,
	wifiMon wifi.Monitor,
	up uploader.Uploader,
	notifier *notify.Dispatcher,
	logger *logging.RingLogger,
) *Engine {
	return &Engine{
		store:     store,
		ledger:    ledger,
		gadget:    gadgetCtrl,
		mounter:   mounter,
		wifiMon:   wifiMon,
		uploader:  up,
		notifier:  notifier,
		logger:    logger,
		startedAt: time.Now(),
		manualCh:  make(chan struct{}, 1),
		loopDone:  make(chan struct{}),
		phase:     PhaseRecording,
	}
}

func (e *Engine) SetMedia(m storage.Mounter, s *media.Syncer) {
	e.mu.Lock()
	e.mediaMounter = m
	e.mediaSyncer = s
	e.mu.Unlock()
}

func (e *Engine) SetSnapshots(sm *storage.SnapshotManager) {
	e.mu.Lock()
	e.snapshots = sm
	e.mu.Unlock()
}

func (e *Engine) Snapshots() *storage.SnapshotManager {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.snapshots
}

// ToggleGadget safely detaches or re-attaches the USB gadget on demand from the Web Dashboard.
func (e *Engine) ToggleGadget(ctx context.Context) (bool, error) {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	if e.gadget.IsAttached() {
		if err := e.gadget.Detach(ctx); err != nil {
			return true, err
		}
		e.logger.Info("gadget", "USB drives manually detached via dashboard")
		return false, nil
	}
	unmountOK := true
	if e.mounter.IsMounted() {
		if err := e.mounter.Unmount(ctx); err != nil {
			unmountOK = false
			e.setError(err)
			return false, fmt.Errorf("refusing USB attach while TeslaCam is mounted: %w", err)
		}
	}
	if e.mediaMounter != nil && e.mediaMounter.IsMounted() {
		if err := e.mediaMounter.Unmount(ctx); err != nil {
			unmountOK = false
			e.setError(err)
			return false, fmt.Errorf("refusing USB attach while Media is mounted: %w", err)
		}
	}
	if !unmountOK || e.mounter.IsMounted() || (e.mediaMounter != nil && e.mediaMounter.IsMounted()) {
		err := fmt.Errorf("refusing USB attach: image still mounted")
		e.setError(err)
		return false, err
	}
	if err := e.gadget.Attach(ctx); err != nil {
		return false, err
	}
	e.logger.Info("gadget", "USB drives manually attached via dashboard")
	return true, nil
}

// Wait blocks until the Engine background loop and any active sync cycle finish cleanly.
func (e *Engine) Wait(ctx context.Context) error {
	e.mu.RLock()
	started := e.started
	e.mu.RUnlock()
	if !started {
		return nil
	}
	select {
	case <-e.loopDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) Start(ctx context.Context) {
	// Ensure clean initial state: never attach gadget while either image is mounted
	canAttach := true
	if e.mounter.IsMounted() {
		if err := e.mounter.Unmount(ctx); err != nil {
			canAttach = false
			e.logger.Error("engine", "initial unmount failed (refusing USB attach): %v", err)
			e.setError(err)
		}
	}
	if e.mediaMounter != nil && e.mediaMounter.IsMounted() {
		if err := e.mediaMounter.Unmount(ctx); err != nil {
			canAttach = false
			e.logger.Error("engine", "initial media unmount failed (refusing USB attach): %v", err)
			e.setError(err)
		}
	}
	if canAttach {
		if err := e.gadget.Attach(ctx); err != nil {
			e.logger.Error("engine", "initial USB gadget attach failed: %v", err)
			e.setError(err)
		} else {
			e.logger.Info("engine", "USB gadget %q attached — ready for Tesla recording", e.gadget.Name())
			e.setPhase(PhaseRecording)
			system.SetStatusLED(system.LEDRecording)
		}
	}

	e.refreshUsage()

	e.mu.Lock()
	e.started = true
	e.mu.Unlock()

	go func() {
		defer close(e.loopDone)
		for {
			cfg := e.store.Get()
			interval := time.Duration(cfg.WiFi.CheckIntervalSec) * time.Second
			if interval < 5*time.Second {
				interval = 5 * time.Second
			}

			e.pollOnce(ctx, cfg)

			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-e.manualCh:
				timer.Stop()
				e.RunSyncCycle(ctx, "manual")
			case <-timer.C:
			}
		}
	}()
}

func (e *Engine) pollOnce(ctx context.Context, cfg config.Config) {
	ws := e.wifiMon.Status(ctx, cfg.WiFi.HomeSSIDs)
	if !cfg.WiFi.Provisioned && len(cfg.WiFi.HomeSSIDs) == 0 {
		ws.IsHome = false
	}
	e.mu.Lock()
	e.wifiStatus = ws
	paused := e.paused
	lastSync := e.lastSyncAt
	homeSince := e.homeSince
	if ws.IsHome {
		if homeSince.IsZero() {
			homeSince = time.Now()
			e.homeSince = homeSince
			e.logger.Info("wifi", "Connected to home Wi-Fi %q (%s)", ws.SSID, ws.IP)
			go system.SyncClockBestEffort(ctx)
		}
	} else {
		if !homeSince.IsZero() {
			e.logger.Info("wifi", "Left home Wi-Fi")
		}
		e.homeSince = time.Time{}
	}
	e.mu.Unlock()

	e.refreshUsage()

	if paused {
		e.setPhase(PhasePaused)
		return
	}
	if !cfg.Sync.Enabled || !ws.IsHome {
		e.setPhase(PhaseRecording)
		return
	}

	// Respect configured Sync Schedule / Quiet Hours for automatic syncs (manual Sync Now still runs anytime)
	if cfg.Sync.ScheduleEnabled && !cfg.Sync.InSyncWindow(time.Now()) {
		e.setPhase(PhaseQuietHours)
		return
	}

	// Wait settle delay after connecting to home Wi-Fi
	settle := time.Duration(cfg.WiFi.SettleDelaySec) * time.Second
	if time.Since(homeSince) < settle {
		e.setPhase(PhaseWaitingIdle)
		return
	}

	// Respect cooldown since last sync
	cooldown := time.Duration(cfg.WiFi.SyncCooldownSec) * time.Second
	if lastSync != nil && time.Since(*lastSync) < cooldown {
		e.setPhase(PhaseRecording)
		return
	}

	// Skip auto-sync if neither destinations, media work, nor queued clip deletions are pending
	if len(enabledDestinations(cfg)) == 0 && !e.hasPendingMediaWork(cfg) && len(e.ledger.PendingDeleteKeys()) == 0 {
		e.setPhase(PhaseRecording)
		return
	}

	e.RunSyncCycle(ctx, "auto")
}

func (e *Engine) hasPendingMediaWork(cfg config.Config) bool {
	if !cfg.Media.Enabled || e.mediaMounter == nil || e.mediaSyncer == nil {
		return false
	}
	for _, s := range cfg.Media.Sources {
		if s.Enabled {
			return true
		}
	}
	if staged, err := media.ListStagedFiles(cfg.Media.StagingDir); err == nil && len(staged) > 0 {
		return true
	}
	return false
}

func (e *Engine) TriggerManualSync() {
	select {
	case e.manualCh <- struct{}{}:
	default:
	}
}

func (e *Engine) SetPaused(paused bool) {
	e.mu.Lock()
	e.paused = paused
	if paused && (e.phase == PhaseRecording || e.phase == PhaseWaitingIdle) {
		e.phase = PhasePaused
	} else if !paused && e.phase == PhasePaused {
		e.phase = PhaseRecording
	}
	e.mu.Unlock()
	if paused {
		e.logger.Info("engine", "Auto-sync paused by user")
	} else {
		e.logger.Info("engine", "Auto-sync resumed by user")
	}
}

func (e *Engine) TestDestination(ctx context.Context, dest config.Destination) error {
	cfg := e.store.Get()
	// Preserve any redacted secrets for existing destinations
	tmp := cfg
	tmp.Destinations = []config.Destination{dest}
	config.PreserveRedactedSecrets(&cfg, &tmp)
	dest = tmp.Destinations[0]
	if err := dest.Validate(); err != nil {
		return err
	}
	return e.uploader.TestDestination(ctx, cfg, dest)
}

func (e *Engine) TestNotification(ctx context.Context, ch config.NotificationChannel) error {
	cfg := e.store.Get()
	tmp := cfg
	tmp.Notifications = []config.NotificationChannel{ch}
	config.PreserveRedactedSecrets(&cfg, &tmp)
	ch = tmp.Notifications[0]
	if err := ch.Validate(); err != nil {
		return err
	}
	return e.notifier.SendChannel(ctx, ch, notify.Payload{
		Kind:       notify.KindTest,
		DeviceName: cfg.Device.Name,
		Title:      "SentryVault Test Notification",
		Message:    "Your SentryVault notification channel is configured and working!",
		Timestamp:  time.Now().UTC(),
		Fields: map[string]string{
			"Device": cfg.Device.Name,
			"Status": "OK",
		},
	})
}

const telemetryCacheTTL = 5 * time.Second

func (e *Engine) readTelemetryCached(mockMode bool) system.Telemetry {
	e.telemetryMu.Lock()
	defer e.telemetryMu.Unlock()
	if !e.telemetryAt.IsZero() && time.Since(e.telemetryAt) < telemetryCacheTTL {
		return e.cachedTelemetry
	}
	tel := system.ReadTelemetry(mockMode)
	e.cachedTelemetry = tel
	e.telemetryAt = time.Now()
	return tel
}

func (e *Engine) Snapshot() StatusSnapshot {
	cfg := e.store.Get()

	// Copy engine state under lock only; perform all filesystem/proc/vcgencmd calls unlocked
	e.mu.RLock()
	phase := e.phase
	paused := e.paused
	wifiSt := e.wifiStatus
	imgUsage := e.imageUsage
	medUsage := e.mediaUsage
	dataUsage := e.dataUsage
	lastErr := e.lastError
	mediaMounter := e.mediaMounter
	snapshots := e.snapshots
	mqttStatusFn := e.mqttStatusFn
	var prog *uploader.Progress
	if e.activeProgress != nil {
		cp := *e.activeProgress
		prog = &cp
	}
	var lastSync *time.Time
	if e.lastSyncAt != nil {
		t := *e.lastSyncAt
		lastSync = &t
	}
	e.mu.RUnlock()

	stagedCount := 0
	if cfg.Media.StagingDir != "" {
		if staged, err := media.ListStagedFiles(cfg.Media.StagingDir); err == nil {
			stagedCount = len(staged)
		}
	}
	mediaMounted := mediaMounter != nil && mediaMounter.IsMounted()
	snapMode := snapshots != nil && snapshots.ViewerRoot() != ""
	inQuiet := cfg.Sync.ScheduleEnabled && !cfg.Sync.InSyncWindow(time.Now())
	var mqttConn bool
	var mqttErr string
	if mqttStatusFn != nil {
		mqttConn, mqttErr = mqttStatusFn()
	}

	return StatusSnapshot{
		DeviceName:         cfg.Device.Name,
		MockMode:           cfg.Device.MockMode,
		Phase:              phase,
		Paused:             paused,
		InQuietHours:       inQuiet,
		QuietWindowLabel:   cfg.Sync.WindowLabel(),
		PendingDeleteCount: len(e.ledger.PendingDeleteKeys()),
		MQTTConnected:      mqttConn,
		MQTTLastError:      mqttErr,
		GadgetAttached:     e.gadget.IsAttached(),
		ImageMounted:     e.mounter.IsMounted(),
		MediaEnabled:     cfg.Media.Enabled,
		MediaMounted:     mediaMounted,
		StagedMediaCount: stagedCount,
		SnapshotMode:     snapMode,
		Telemetry:        e.readTelemetryCached(cfg.Device.MockMode),
		Health:           e.ledger.Health(),
		WiFi:             wifiSt,
		ImageUsage:       imgUsage,
		MediaUsage:       medUsage,
		DataUsage:        dataUsage,
		ActiveProgress:   prog,
		LastSyncAt:       lastSync,
		LastError:        lastErr,
		UptimeSec:        int64(time.Since(e.startedAt).Seconds()),
	}
}

// RunSyncCycle executes one complete exclusive detach -> mount -> sync -> prune -> unmount -> reattach cycle.
func (e *Engine) RunSyncCycle(ctx context.Context, trigger string) {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	cfg := e.store.Get()
	dests := enabledDestinations(cfg)
	hasMedia := e.hasPendingMediaWork(cfg)
	pendingDeletes := e.ledger.PendingDeleteKeys()
	if len(dests) == 0 && !hasMedia && len(pendingDeletes) == 0 {
		e.logger.Warn("sync", "Skipping %s sync: no enabled backup destinations, media sources, or pending deletes", trigger)
		return
	}

	run := state.SyncRun{
		ID:        fmt.Sprintf("run-%d", time.Now().Unix()),
		StartedAt: time.Now().UTC(),
		Trigger:   trigger,
		Status:    "success",
	}
	e.logger.Info("sync", "Starting %s sync cycle (%d cam destination(s), media=%v)", trigger, len(dests), hasMedia)
	system.SetStatusLED(system.LEDSyncing)

	// Guarantee safe re-attachment back to Tesla even on failure or cancellation.
	defer func() {
		e.setProgress(nil)
		e.setPhase(PhaseReattaching)

		reattachCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		camMounted := e.mounter.IsMounted()
		if camMounted {
			if err := e.mounter.Unmount(reattachCtx); err != nil {
				e.logger.Error("storage", "Failed to unmount TeslaCam image (refusing USB re-attach): %v", err)
				e.setError(err)
			} else {
				camMounted = e.mounter.IsMounted()
			}
		}
		mediaMounted := e.mediaMounter != nil && e.mediaMounter.IsMounted()
		if mediaMounted {
			if err := e.mediaMounter.Unmount(reattachCtx); err != nil {
				e.logger.Error("media", "Failed to unmount media image (refusing USB re-attach): %v", err)
				e.setError(err)
			} else {
				mediaMounted = e.mediaMounter.IsMounted()
			}
		}
		attachErr := false
		if camMounted || mediaMounted {
			attachErr = true
			e.logger.Error("gadget", "Skipping USB re-attach because backing image is still mounted (preventing exFAT/FAT32 corruption)")
		} else if !e.gadget.IsAttached() {
			if err := e.gadget.Attach(reattachCtx); err != nil {
				attachErr = true
				e.logger.Error("gadget", "Failed to re-attach USB gadget: %v", err)
				e.setError(err)
			} else {
				e.logger.Info("gadget", "USB gadget re-attached to Tesla")
			}
		}

		now := time.Now().UTC()
		run.FinishedAt = now
		_ = e.ledger.RecordSyncRun(run)

		e.mu.Lock()
		if run.Status == "success" {
			e.lastSyncAt = &now
		}
		if attachErr {
			e.phase = PhaseError
		} else if e.paused {
			e.phase = PhasePaused
		} else {
			e.phase = PhaseRecording
		}
		e.mu.Unlock()
		if attachErr || e.paused {
			system.SetStatusLED(system.LEDIdle)
		} else {
			system.SetStatusLED(system.LEDRecording)
		}
	}()

	var syncErrors []string
	useZeroDowntime := len(dests) > 0 && e.snapshots != nil && e.snapshots.SupportsReflink(ctx, cfg.Storage.ImagePath)

	// 1. ZERO-DOWNTIME PATH (XFS/Btrfs reflink): snapshot & upload WITHOUT disconnecting Tesla!
	if useZeroDowntime {
		e.setPhase(PhaseSyncing)
		_, snapErr := e.snapshots.RefreshSnapshot(ctx, cfg.Storage.ImagePath)
		if snapErr != nil {
			e.logger.Warn("snapshot", "Zero-downtime snapshot failed (%v) — falling back to exclusive mount", snapErr)
			useZeroDowntime = false
		} else {
			e.logger.Info("snapshot", "Zero-downtime XFS reflink snapshot ready — Tesla continues recording uninterrupted!")
			heldDir, releaseSnap := e.snapshots.Hold()
			if heldDir == "" {
				e.logger.Warn("snapshot", "Snapshot released before upload started — falling back to exclusive mount")
				useZeroDowntime = false
			} else {
				if usage, err := storage.GetDiskUsage(heldDir); err == nil {
					e.mu.Lock()
					e.imageUsage = usage
					e.mu.Unlock()
				}
				uploadErrs := e.uploadFromMount(ctx, cfg, dests, heldDir, &run)
				releaseSnap()
				syncErrors = append(syncErrors, uploadErrs...)
			}
		}
	}

	// Determine whether we need a brief exclusive detach for pruning/fstrim, queued deletes, fallback upload, or media sync.
	needsDetach := !useZeroDowntime && len(dests) > 0
	if useZeroDowntime && cfg.Retention.Enabled && (run.EventsSynced > 0 || e.imageUsage.UsedPercent > float64(cfg.Retention.MaxUsagePercent)) {
		needsDetach = true
	}
	if hasMedia || len(pendingDeletes) > 0 {
		needsDetach = true
	}

	if needsDetach {
		// Wait until Tesla finishes any active 60-second write burst before detaching USB
		storage.WaitForGadgetIdle(ctx, 25*time.Second)

		e.setPhase(PhaseDetaching)
		if err := e.gadget.Detach(ctx); err != nil {
			e.failRun(ctx, cfg, &run, fmt.Errorf("detach USB gadget: %w", err))
			return
		}
	}

	// 2. TeslaCam exclusive mount (fallback upload if not zero-downtime + junk cleanup + user deletes + pruning + fstrim)
	if (len(dests) > 0 || len(pendingDeletes) > 0) && needsDetach {
		e.setPhase(PhaseMounting)
		mountDir, err := e.mounter.Mount(ctx)
		if err != nil {
			syncErrors = append(syncErrors, fmt.Sprintf("mount TeslaCam image: %v", err))
		} else {
			if cleaned := storage.CleanMountJunk(mountDir); cleaned > 0 {
				e.logger.Info("storage", "Cleaned %d fsck/corrupt stub artifact(s) from TeslaCam image", cleaned)
				_ = e.ledger.RecordFSCKCleanup(cleaned)
			}

			// Execute any user-requested clip deletions queued while Tesla owned the drive
			if len(pendingDeletes) > 0 {
				deletedCnt, freedBytes := e.applyPendingDeletes(mountDir, pendingDeletes)
				if deletedCnt > 0 {
					run.EventsPruned += deletedCnt
					run.BytesPruned += freedBytes
					e.logger.Info("storage", "Deleted %d user-removed clip(s) (%.1f MB) from TeslaCam image", deletedCnt, float64(freedBytes)/(1024*1024))
				}
			}

			if len(dests) > 0 && !useZeroDowntime {
				if usage, err := e.mounter.DiskUsage(mountDir); err == nil {
					e.mu.Lock()
					e.imageUsage = usage
					e.mu.Unlock()
				}
				e.setPhase(PhaseSyncing)
				uploadErrs := e.uploadFromMount(ctx, cfg, dests, mountDir, &run)
				syncErrors = append(syncErrors, uploadErrs...)
			}

			// Prune old / space-exceeding uploaded clips while mounted read-write
			if len(dests) > 0 {
				e.setPhase(PhasePruning)
				folders := collectRequestedFolders(cfg, dests)
				if events, err := storage.ScanTeslaCam(mountDir, folders); err == nil {
					usage, _ := e.mounter.DiskUsage(mountDir)
					primaryIDs := primaryDestinationIDs(dests)
					pruneRes, pruneErr := PruneEvents(time.Now().UTC(), cfg.Retention, primaryIDs, events, usage, e.ledger)
					if pruneErr != nil {
						e.logger.Error("prune", "Pruning error: %v", pruneErr)
						syncErrors = append(syncErrors, "prune: "+pruneErr.Error())
					} else if pruneRes.EventsPruned > 0 {
						run.EventsPruned += pruneRes.EventsPruned
						run.BytesPruned += pruneRes.BytesPruned
						e.logger.Info("prune", "Pruned %d uploaded event(s), reclaimed %.1f MB",
							pruneRes.EventsPruned, float64(pruneRes.BytesPruned)/(1024*1024))
					}
				}
			}

			// Run fstrim to punch holes in XFS/sparse backing file and free CoW snapshot blocks
			if trimmer, ok := e.mounter.(storage.Trimmer); ok {
				if err := trimmer.Trim(ctx); err == nil {
					e.logger.Info("storage", "Ran fstrim on TeslaCam image to reclaim sparse blocks")
				}
			}

			if postUsage, err := e.mounter.DiskUsage(mountDir); err == nil {
				e.mu.Lock()
				e.imageUsage = postUsage
				e.mu.Unlock()
				if postUsage.UsedPercent >= 90 {
					_ = e.notifier.NotifyAll(ctx, cfg.Notifications, notify.Payload{
						Kind:       notify.KindLowStorage,
						DeviceName: cfg.Device.Name,
						Title:      "SentryVault Storage Almost Full",
						Message:    fmt.Sprintf("TeslaCam disk image is %.1f%% full after pruning.", postUsage.UsedPercent),
						Timestamp:  time.Now().UTC(),
					})
				}
			}

			if err := e.mounter.Unmount(ctx); err != nil {
				syncErrors = append(syncErrors, fmt.Sprintf("unmount TeslaCam image: %v", err))
			}
		}
	}

	// 3. Dual-LUN Media sync (Music, Audiobooks, Podcasts, Playlists & Staged Uploads)
	if hasMedia {
		e.setPhase(PhaseSyncingMedia)
		mediaRoot, err := e.mediaMounter.Mount(ctx)
		if err != nil {
			e.logger.Error("media", "Failed to mount media image: %v", err)
			syncErrors = append(syncErrors, fmt.Sprintf("mount media image: %v", err))
		} else {
			mediaRes := e.mediaSyncer.SyncAll(ctx, cfg, mediaRoot)
			if mediaRes.FilesAdded > 0 || mediaRes.FilesRemoved > 0 {
				e.logger.Info("media", "Media sync complete: +%d file(s) (%.1f MB), -%d removed",
					mediaRes.FilesAdded, float64(mediaRes.BytesAdded)/(1024*1024), mediaRes.FilesRemoved)
			}
			syncErrors = append(syncErrors, mediaRes.Errors...)

			if trimmer, ok := e.mediaMounter.(storage.Trimmer); ok {
				_ = trimmer.Trim(ctx)
			}

			if mUsage, err := e.mediaMounter.DiskUsage(mediaRoot); err == nil {
				e.mu.Lock()
				e.mediaUsage = mUsage
				e.mu.Unlock()
			}
			if err := e.mediaMounter.Unmount(ctx); err != nil {
				syncErrors = append(syncErrors, fmt.Sprintf("unmount media image: %v", err))
			}
		}
	}

	if len(syncErrors) > 0 {
		run.Status = "partial"
		run.Error = strings.Join(syncErrors, "; ")
		e.setError(fmt.Errorf("%s", run.Error))
		_ = e.notifier.NotifyAll(ctx, cfg.Notifications, notify.Payload{
			Kind:       notify.KindError,
			DeviceName: cfg.Device.Name,
			Title:      "SentryVault Sync Warning",
			Message:    run.Error,
			Timestamp:  time.Now().UTC(),
		})
	} else {
		e.clearError()
	}

	if run.EventsSynced > 0 || run.EventsPruned > 0 {
		summary := fmt.Sprintf("Synced %d event(s) (%.1f MB), pruned %d event(s) (%.1f MB).",
			run.EventsSynced, float64(run.BytesUploaded)/(1024*1024),
			run.EventsPruned, float64(run.BytesPruned)/(1024*1024))
		e.logger.Info("sync", "Sync complete: %s", summary)
		_ = e.notifier.NotifyAll(ctx, cfg.Notifications, notify.Payload{
			Kind:       notify.KindSyncSummary,
			DeviceName: cfg.Device.Name,
			Title:      "SentryVault Sync Complete",
			Message:    summary,
			Timestamp:  time.Now().UTC(),
		})
	} else {
		e.logger.Info("sync", "Sync complete: everything already up to date")
	}
}

// RunPruneNow executes an immediate safe cleanup pass on TeslaCam: deletes queued PendingDelete clips
// and all non-pinned Sentry/Saved clips that are already verified uploaded, then trims sparse blocks.
func (e *Engine) RunPruneNow(ctx context.Context) (PruneResult, error) {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	cfg := e.store.Get()
	dests := enabledDestinations(cfg)
	primaryIDs := primaryDestinationIDs(dests)
	pendingDeletes := e.ledger.PendingDeleteKeys()

	e.setPhase(PhasePruning)
	system.SetStatusLED(system.LEDSyncing)

	defer func() {
		reattachCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		camMounted := e.mounter.IsMounted()
		if camMounted {
			if err := e.mounter.Unmount(reattachCtx); err != nil {
				e.logger.Error("storage", "Prune unmount failed (refusing USB re-attach): %v", err)
				e.setError(err)
			} else {
				camMounted = e.mounter.IsMounted()
			}
		}
		if !camMounted && !e.gadget.IsAttached() {
			if err := e.gadget.Attach(reattachCtx); err != nil {
				e.logger.Error("gadget", "Failed to re-attach USB gadget after prune: %v", err)
				e.setError(err)
			}
		}
		e.mu.Lock()
		if e.paused {
			e.phase = PhasePaused
		} else {
			e.phase = PhaseRecording
		}
		e.mu.Unlock()
		system.SetStatusLED(system.LEDRecording)
	}()

	if !cfg.Device.MockMode {
		storage.WaitForGadgetIdle(ctx, 25*time.Second)
		e.setPhase(PhaseDetaching)
		if err := e.gadget.Detach(ctx); err != nil {
			return PruneResult{}, fmt.Errorf("detach USB gadget: %w", err)
		}
	}

	e.setPhase(PhaseMounting)
	mountDir, err := e.mounter.Mount(ctx)
	if err != nil {
		return PruneResult{}, fmt.Errorf("mount TeslaCam image: %w", err)
	}

	var totalRes PruneResult
	e.setPhase(PhasePruning)

	if len(pendingDeletes) > 0 {
		delCnt, freedBytes := e.applyPendingDeletes(mountDir, pendingDeletes)
		totalRes.EventsPruned += delCnt
		totalRes.BytesPruned += freedBytes
	}

	events, err := storage.ScanTeslaCam(mountDir, []string{"SentryClips", "SavedClips"})
	if err != nil {
		return totalRes, fmt.Errorf("scan TeslaCam: %w", err)
	}
	pruneRes, pruneErr := PruneAllUploaded(events, primaryIDs, e.ledger)
	totalRes.EventsPruned += pruneRes.EventsPruned
	totalRes.BytesPruned += pruneRes.BytesPruned

	if trimmer, ok := e.mounter.(storage.Trimmer); ok {
		_ = trimmer.Trim(ctx)
	}
	if postUsage, uErr := e.mounter.DiskUsage(mountDir); uErr == nil {
		e.mu.Lock()
		e.imageUsage = postUsage
		e.mu.Unlock()
	}

	if err := e.mounter.Unmount(ctx); err != nil {
		return totalRes, fmt.Errorf("unmount TeslaCam image: %w", err)
	}

	if totalRes.EventsPruned > 0 {
		now := time.Now().UTC()
		_ = e.ledger.RecordSyncRun(state.SyncRun{
			ID:           fmt.Sprintf("prune-%d", now.Unix()),
			StartedAt:    now,
			FinishedAt:   now,
			Trigger:      "prune",
			Status:       "success",
			EventsPruned: totalRes.EventsPruned,
			BytesPruned:  totalRes.BytesPruned,
		})
		e.logger.Info("prune", "Manual cleanup removed %d uploaded clip(s), freed %.1f MB",
			totalRes.EventsPruned, float64(totalRes.BytesPruned)/(1024*1024))
	}
	return totalRes, pruneErr
}

func (e *Engine) uploadFromMount(ctx context.Context, cfg config.Config, dests []config.Destination, mountDir string, run *state.SyncRun) []string {
	var syncErrors []string
	folders := collectRequestedFolders(cfg, dests)
	events, err := storage.ScanTeslaCam(mountDir, folders)
	if err != nil {
		return append(syncErrors, fmt.Sprintf("scan TeslaCam: %v", err))
	}
	e.logger.Info("sync", "Discovered %d clip event(s) in %s", len(events), strings.Join(folders, ", "))

	records := make([]state.EventRecord, 0, len(events))
	for _, ev := range events {
		records = append(records, state.EventRecord{
			Key:        ev.Key,
			FolderType: ev.FolderType,
			FolderName: ev.FolderName,
			EventTime:  ev.EventTime,
			City:       ev.City,
			Street:     ev.Street,
			EstLat:     ev.EstLat,
			EstLon:     ev.EstLon,
			Reason:     ev.Reason,
			Camera:     ev.Camera,
			ClipCount:  ev.ClipCount,
			TotalBytes: ev.TotalBytes,
			HasThumb:   ev.ThumbPath != "",
		})
	}
	_ = e.ledger.UpsertEvents(records)

	for _, ev := range events {
		var uploadedDestNames []string
		for _, dest := range dests {
			if !folderIncluded(ev.FolderType, dest.EffectiveFolders(cfg.Sync.DefaultFolders)) {
				continue
			}
			if ev.FolderType != "RecentClips" && ev.FolderType != "TeslaTrackMode" && e.ledger.IsUploadedTo(ev.Key, dest.ID, ev.TotalBytes) {
				continue
			}

			e.logger.Info("upload", "Uploading %s (%.1f MB) -> %s",
				ev.Key, float64(ev.TotalBytes)/(1024*1024), dest.Name)

			err := e.uploader.SyncEvent(ctx, cfg, dest, ev, func(p uploader.Progress) {
				e.setProgress(&p)
			})
			if err != nil {
				e.logger.Error("upload", "Failed %s -> %s: %v", ev.Key, dest.Name, err)
				syncErrors = append(syncErrors, fmt.Sprintf("%s -> %s: %v", ev.Key, dest.Name, err))
				continue
			}

			_ = e.ledger.MarkUploaded(ev.Key, state.UploadReceipt{
				DestinationID: dest.ID,
				UploadedAt:    time.Now().UTC(),
				FileCount:     ev.ClipCount,
				Bytes:         ev.TotalBytes,
			})
			uploadedDestNames = append(uploadedDestNames, dest.Name)
		}

		if len(uploadedDestNames) > 0 {
			run.EventsSynced++
			run.BytesUploaded += ev.TotalBytes

			if ev.FolderType == "SentryClips" || ev.FolderType == "SavedClips" {
				payload := notify.BuildClipPayload(cfg.Device.Name, cfg.Device.EffectiveDashboardURL(), ev, uploadedDestNames)
				for _, nErr := range e.notifier.NotifyAll(ctx, cfg.Notifications, payload) {
					e.logger.Warn("notify", "Notification failed: %v", nErr)
				}
			}
		}
	}
	return syncErrors
}

func (e *Engine) failRun(ctx context.Context, cfg config.Config, run *state.SyncRun, err error) {
	run.Status = "error"
	run.Error = err.Error()
	e.setError(err)
	e.logger.Error("sync", "Sync cycle failed: %v", err)
	_ = e.notifier.NotifyAll(ctx, cfg.Notifications, notify.Payload{
		Kind:       notify.KindError,
		DeviceName: cfg.Device.Name,
		Title:      "SentryVault Sync Failed",
		Message:    err.Error(),
		Timestamp:  time.Now().UTC(),
	})
}

func (e *Engine) refreshUsage() {
	cfg := e.store.Get()
	if u, err := storage.GetDiskUsage(cfg.Device.DataDir); err == nil {
		e.mu.Lock()
		e.dataUsage = u
		e.mu.Unlock()
	}
}

func (e *Engine) setPhase(p Phase) {
	e.mu.Lock()
	e.phase = p
	e.mu.Unlock()
}

func (e *Engine) setProgress(p *uploader.Progress) {
	e.mu.Lock()
	e.activeProgress = p
	e.mu.Unlock()
}

func (e *Engine) setError(err error) {
	e.mu.Lock()
	e.lastError = err.Error()
	e.mu.Unlock()
}

func (e *Engine) clearError() {
	e.mu.Lock()
	e.lastError = ""
	e.mu.Unlock()
}

func (e *Engine) applyPendingDeletes(mountDir string, keys []string) (int, int64) {
	base := filepath.Join(mountDir, "TeslaCam")
	deleted := 0
	var freed int64
	for _, rawKey := range keys {
		clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rawKey)))
		if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
			_ = e.ledger.CompletePendingDelete(rawKey)
			continue
		}
		parts := strings.Split(filepath.ToSlash(clean), "/")
		if len(parts) != 2 || (parts[0] != "SentryClips" && parts[0] != "SavedClips") || parts[1] == "" || parts[1] == "." || parts[1] == ".." {
			_ = e.ledger.CompletePendingDelete(rawKey)
			continue
		}
		target := filepath.Join(base, clean)
		relCheck, err := filepath.Rel(base, target)
		if err != nil || relCheck == "." || strings.HasPrefix(relCheck, "..") {
			_ = e.ledger.CompletePendingDelete(rawKey)
			continue
		}
		var dirSize int64
		_ = filepath.Walk(target, func(_ string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				dirSize += info.Size()
			}
			return nil
		})
		if err := os.RemoveAll(target); err == nil {
			deleted++
			freed += dirSize
			_ = e.ledger.CompletePendingDelete(rawKey)
		} else {
			e.logger.Warn("storage", "Failed to delete queued clip %s: %v", rawKey, err)
		}
	}
	return deleted, freed
}

func enabledDestinations(cfg config.Config) []config.Destination {
	var out []config.Destination
	for _, d := range cfg.Destinations {
		if d.Enabled {
			out = append(out, d)
		}
	}
	return out
}

func primaryDestinationIDs(dests []config.Destination) []string {
	var primaries []string
	for _, d := range dests {
		if d.Primary {
			primaries = append(primaries, d.ID)
		}
	}
	return primaries
}

func collectRequestedFolders(cfg config.Config, dests []config.Destination) []string {
	seen := make(map[string]struct{})
	var folders []string
	for _, d := range dests {
		for _, f := range d.EffectiveFolders(cfg.Sync.DefaultFolders) {
			if _, ok := seen[f]; !ok {
				seen[f] = struct{}{}
				folders = append(folders, f)
			}
		}
	}
	if len(folders) == 0 {
		return []string{"SentryClips", "SavedClips"}
	}
	return folders
}

func folderIncluded(folder string, list []string) bool {
	for _, f := range list {
		if strings.EqualFold(f, folder) {
			return true
		}
	}
	return false
}
