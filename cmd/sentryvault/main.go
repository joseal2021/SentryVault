package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/doctor"
	"sentryvault/internal/gadget"
	"sentryvault/internal/logging"
	"sentryvault/internal/media"
	"sentryvault/internal/mqtt"
	"sentryvault/internal/notify"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/syncer"
	"sentryvault/internal/system"
	"sentryvault/internal/updater"
	"sentryvault/internal/uploader"
	"sentryvault/internal/wifi"
	"sentryvault/internal/web"
)

// Version is stamped at build time via -ldflags "-X main.Version=v0.2.0".
var Version = "dev"

func main() {
	defaultData := "/data"
	defaultMock := runtime.GOOS != "linux"
	if defaultMock {
		defaultData = "./devdata"
	}

	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		os.Exit(runDoctorCLI(os.Args[2:], defaultData, defaultMock))
	}

	dataDir := flag.String("data", defaultData, "Writable data directory for config, state, and backing image")
	configPath := flag.String("config", "", "Path to config.json (default: <data>/config/config.json)")
	listenAddr := flag.String("listen", "", "HTTP listen address override (e.g. :8080 or :80)")
	mockMode := flag.Bool("mock", defaultMock, "Run with mock USB gadget, storage, Wi-Fi, and uploader for local testing")
	teslaCamDir := flag.String("teslacam", "", "Optional read-only TeslaCam drive/folder (e.g. E:\\) for live Dashcam Viewer playback")
	flag.Parse()

	logger := logging.NewRingLogger(500, os.Stdout)
	logger.Info("main", "Starting SentryVault %s (os=%s arch=%s mock=%v)", Version, runtime.GOOS, runtime.GOARCH, *mockMode)

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		logger.Error("main", "resolve data dir: %v", err)
		os.Exit(1)
	}

	cfgFile := *configPath
	if cfgFile == "" {
		cfgFile = filepath.Join(absData, "config", "config.json")
	}

	defaults := config.DefaultConfig(absData)
	defaults.Device.MockMode = *mockMode
	if *mockMode {
		defaults.Storage.MockMediaDir = filepath.Join(absData, "mock_teslacam")
		defaults.Media.MockMediaDir = filepath.Join(absData, "mock_music_drive")
	}

	store, err := config.NewStore(cfgFile, defaults)
	if err != nil {
		logger.Error("main", "load config: %v", err)
		os.Exit(1)
	}

	cfg := store.Get()
	if *mockMode && !cfg.Device.MockMode {
		cfg.Device.MockMode = true
		if cfg.Storage.MockMediaDir == "" {
			cfg.Storage.MockMediaDir = filepath.Join(absData, "mock_teslacam")
		}
		_ = store.Update(cfg)
	}
	if *listenAddr != "" {
		cfg.Device.ListenAddr = *listenAddr
	}

	ledger, err := state.NewLedger(filepath.Join(absData, "state", "ledger.json"))
	if err != nil {
		logger.Error("main", "load ledger: %v", err)
		os.Exit(1)
	}

	var (
		gadgetCtrl   gadget.Controller
		mounter      storage.Mounter
		mediaMounter storage.Mounter
		wifiMon      wifi.Monitor
		wifiProv     wifi.Provisioner
		up           uploader.Uploader
	)

	if cfg.Device.MockMode {
		mediaDir := cfg.Storage.MockMediaDir
		if mediaDir == "" {
			mediaDir = filepath.Join(absData, "mock_teslacam")
		}
		musicDriveDir := cfg.Media.MockMediaDir
		if musicDriveDir == "" {
			musicDriveDir = filepath.Join(absData, "mock_music_drive")
		}
		seedMockMediaIfEmpty(mediaDir, logger)
		gadgetCtrl = gadget.NewMockController(cfg.Storage.GadgetName)
		mounter = storage.NewMockMounter(mediaDir)
		mediaMounter = storage.NewMockMounter(musicDriveDir)
		mockMon := wifi.NewMockMonitor("HomeWiFi-5G")
		wifiMon = mockMon
		wifiProv = wifi.NewMockProvisioner(mockMon)
		up = uploader.NewMockUploader(filepath.Join(absData, "mock_backups"))
	} else {
		musicImg := ""
		if cfg.Media.Enabled {
			musicImg = cfg.Media.ImagePath
		}
		gadgetCtrl = gadget.NewConfigFSController(cfg.Storage.GadgetName, cfg.Storage.ImagePath, musicImg)
		mounter = storage.NewLinuxMounter(cfg.Storage.ImagePath, cfg.Storage.MountPoint, cfg.Storage.Filesystem)
		if cfg.Media.Enabled {
			mediaMounter = storage.NewLinuxMounter(cfg.Media.ImagePath, cfg.Media.MountPoint, cfg.Media.Filesystem)
		}
		wifiMon = wifi.NewLinuxMonitor(cfg.WiFi.Interface)
		wifiProv = wifi.NewLinuxProvisioner(cfg.WiFi.Interface)
		up = uploader.NewRcloneUploader()
	}

	tmpDir := filepath.Join(absData, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err == nil {
		if entries, err := os.ReadDir(tmpDir); err == nil {
			for _, e := range entries {
				_ = os.RemoveAll(filepath.Join(tmpDir, e.Name()))
			}
		}
	}
	media.SweepStaleStagingTemps(cfg.Media.StagingDir)

	notifier := notify.NewDispatcher(nil)
	wifiMgr := wifi.NewManager(store, wifiMon, wifiProv, logger)
	snapMgr := storage.NewSnapshotManager(absData, "/mnt/teslacam-snap", cfg.Storage.Filesystem)
	if *teslaCamDir != "" {
		cleanCam := filepath.Clean(*teslaCamDir)
		if strings.EqualFold(filepath.Base(cleanCam), "TeslaCam") {
			cleanCam = filepath.Dir(cleanCam)
		}
		snapMgr.SetMockViewerRoot(cleanCam)
		logger.Info("main", "Read-only Dashcam Viewer pointed at %s (no writes/deletes)", cleanCam)
	} else if cfg.Device.MockMode {
		snapMgr.SetMockViewerRoot(cfg.Storage.MockMediaDir)
	}

	ytStore, err := media.NewYTPlaylistStore(filepath.Join(absData, "state", "yt_playlists.json"))
	if err != nil {
		logger.Error("main", "load yt playlists: %v", err)
		os.Exit(1)
	}
	ytGrabber := media.NewYTAutoGrabber(store, ytStore, logger)

	absStore, err := media.NewABSStore(filepath.Join(absData, "state", "audiobookshelf.json"))
	if err != nil {
		logger.Error("main", "load audiobookshelf store: %v", err)
		os.Exit(1)
	}
	absGrabber := media.NewABSAutoGrabber(store, absStore, nil, logger)

	engine := syncer.NewEngine(store, ledger, gadgetCtrl, mounter, wifiMon, up, notifier, logger)
	engine.SetSnapshots(snapMgr)
	if mediaMounter != nil {
		mSyncer := media.NewSyncer(nil, logger)
		mSyncer.SetYTPlaylists(ytStore)
		mSyncer.SetABSStore(absStore)
		engine.SetMedia(mediaMounter, mSyncer)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	selfUpdater := updater.New(Version, store, nil, logger)
	selfUpdater.SetRestartFunc(func() {
		logger.Info("updater", "Triggering graceful shutdown for systemd restart...")
		stop()
	})

	if !cfg.Device.MockMode {
		if notes := system.ApplyPiZero2WTuning(ctx); len(notes) > 0 {
			logger.Info("system", "Applied Pi Zero 2 W tuning: %v", notes)
		}
		snapMgr.CleanupStale(ctx)
		wifi.StartFirmwareWatchdog(ctx, logger)
	}

	mqttBridge := mqtt.NewBridge(store, ledger, engine, logger, Version)
	engine.SetMQTTStatusFunc(mqttBridge.Status)

	go wifiMgr.EnsureBootConnectivity(ctx)
	ytGrabber.Start(ctx)
	absGrabber.Start(ctx)
	engine.Start(ctx)
	mqttBridge.Start(ctx)

	webSrv := web.NewServer(store, ledger, engine, logger)
	webSrv.SetReadOnlyViewer(*teslaCamDir != "")
	webSrv.SetWiFiManager(wifiMgr)
	webSrv.SetYTGrabber(ytGrabber)
	webSrv.SetABSGrabber(absGrabber)
	webSrv.SetUpdater(selfUpdater)
	httpSrv := &http.Server{
		Addr:              cfg.Device.ListenAddr,
		Handler:           webSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("web", "Dashboard listening on http://localhost%s", cfg.Device.ListenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("web", "HTTP server error: %v", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("main", "Shutting down SentryVault...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	if err := engine.Wait(shutdownCtx); err != nil {
		logger.Warn("main", "Timed out waiting for sync engine shutdown: %v", err)
	}
	snapMgr.Release(shutdownCtx)
}

func runDoctorCLI(args []string, defaultData string, defaultMock bool) int {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	dataDir := fs.String("data", defaultData, "SentryVault data directory (default: /data on Linux)")
	configPath := fs.String("config", "", "Path to config.json")
	mockMode := fs.Bool("mock", defaultMock, "Run checks in mock mode")
	asJSON := fs.Bool("json", false, "Output diagnostic report as JSON")
	_ = fs.Parse(args)

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve data dir: %v\n", err)
		return 1
	}
	cfgFile := *configPath
	if cfgFile == "" {
		cfgFile = filepath.Join(absData, "config", "config.json")
	}
	defaults := config.DefaultConfig(absData)
	defaults.Device.MockMode = *mockMode
	if *mockMode {
		defaults.Storage.MockMediaDir = filepath.Join(absData, "mock_teslacam")
		defaults.Media.MockMediaDir = filepath.Join(absData, "mock_music_drive")
	}
	cfg := defaults
	if raw, err := os.ReadFile(cfgFile); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	}
	if *mockMode {
		cfg.Device.MockMode = true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rep := doctor.Run(ctx, cfg, Version)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		fmt.Print(doctor.FormatCLI(rep))
	}
	if !rep.Healthy {
		return 1
	}
	return 0
}

func seedMockMediaIfEmpty(mediaDir string, logger *logging.RingLogger) {
	sentryDir := filepath.Join(mediaDir, "TeslaCam", "SentryClips", "2026-12-27_14-30-00")
	if _, err := os.Stat(filepath.Join(mediaDir, "TeslaCam")); err == nil {
		return
	}
	if err := os.MkdirAll(sentryDir, 0o755); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(sentryDir, "event.json"), []byte(`{
  "timestamp": "2026-12-27T14:30:05",
  "city": "San Jose",
  "street": "Santana Row",
  "est_lat": "37.3209",
  "est_lon": "-121.9478",
  "reason": "sentry_aware_object_detection",
  "camera": "5"
}`), 0o644)
	_ = os.WriteFile(filepath.Join(sentryDir, "2026-12-27_14-30-00-front.mp4"), make([]byte, 256*1024), 0o644)
	_ = os.WriteFile(filepath.Join(sentryDir, "2026-12-27_14-30-00-left_repeater.mp4"), make([]byte, 256*1024), 0o644)
	// Generate a clean mock Sentry thumb.png so Dashboard & Event Ledger previews work immediately
	img := image.NewRGBA(image.Rect(0, 0, 160, 90))
	for y := 0; y < 90; y++ {
		for x := 0; x < 160; x++ {
			img.Set(x, y, color.RGBA{R: 28, G: 32, B: 48, A: 255})
		}
	}
	for y := 25; y < 65; y++ {
		for x := 60; x < 100; x++ {
			dx, dy := x-80, y-45
			d2 := dx*dx + dy*dy
			if d2 <= 18*18 && d2 >= 13*13 {
				img.Set(x, y, color.RGBA{R: 154, G: 156, B: 168, A: 255})
			} else if d2 <= 10*10 {
				img.Set(x, y, color.RGBA{R: 255, G: 59, B: 48, A: 255})
			}
		}
	}
	var pngBuf bytes.Buffer
	if png.Encode(&pngBuf, img) == nil {
		_ = os.WriteFile(filepath.Join(sentryDir, "thumb.png"), pngBuf.Bytes(), 0o644)
	}
	logger.Info("mock", "Seeded sample Sentry clip in %s", sentryDir)
}
