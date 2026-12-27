package syncer

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sentryvault/internal/config"
	"sentryvault/internal/gadget"
	"sentryvault/internal/logging"
	"sentryvault/internal/media"
	"sentryvault/internal/notify"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/uploader"
	"sentryvault/internal/wifi"
)

func TestEngineFullMockSyncCycle(t *testing.T) {
	base := t.TempDir()
	mediaDir := filepath.Join(base, "media")
	backupDir := filepath.Join(base, "backups")

	// Seed a synthetic Sentry event
	evDir := filepath.Join(mediaDir, "TeslaCam", "SentryClips", "2026-12-27_18-00-00")
	if err := os.MkdirAll(evDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(evDir, "event.json"), []byte(`{"timestamp":"2026-12-27T18:00:00","city":"Fremont","reason":"sentry_aware_object_detection","camera":"0"}`), 0o644)
	_ = os.WriteFile(filepath.Join(evDir, "2026-12-27_18-00-00-front.mp4"), make([]byte, 128*1024), 0o644)

	defaults := config.DefaultConfig(base)
	defaults.Device.MockMode = true
	defaults.Storage.MockMediaDir = mediaDir
	defaults.Destinations = []config.Destination{
		{
			ID:         "nas-1",
			Name:       "Mock NAS",
			Type:       config.DestSMB,
			Enabled:    true,
			Primary:    true,
			RemotePath: "TeslaCam",
			SMB:        &config.SMBConfig{Host: "127.0.0.1", Share: "backups"},
		},
	}

	store, err := config.NewStore(filepath.Join(base, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := state.NewLedger(filepath.Join(base, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}

	g := gadget.NewMockController("test-gadget")
	m := storage.NewMockMounter(mediaDir)
	musicDriveDir := filepath.Join(base, "music_drive")
	mediaMounter := storage.NewMockMounter(musicDriveDir)
	w := wifi.NewMockMonitor("HomeWiFi")
	u := uploader.NewMockUploader(backupDir)
	n := notify.NewDispatcher(nil)
	l := logging.NewRingLogger(100, io.Discard)

	// Queue a staged audiobook file to verify dual-LUN media flushing during sync
	if _, _, err := media.SaveStagedUpload(defaults.Media.StagingDir, "Music", "", "track01.mp3", strings.NewReader("mp3-data")); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(store, ledger, g, m, w, u, n, l)
	eng.SetMedia(mediaMounter, media.NewSyncer(nil, l))
	if err := g.Attach(context.Background()); err != nil {
		t.Fatal(err)
	}

	eng.RunSyncCycle(context.Background(), "manual")

	// After sync completes, gadget must be re-attached and both images must be unmounted
	if !g.IsAttached() {
		t.Fatalf("expected USB gadget re-attached after sync")
	}
	if m.IsMounted() {
		t.Fatalf("expected TeslaCam image unmounted after sync")
	}
	if mediaMounter.IsMounted() {
		t.Fatalf("expected Media image unmounted after sync")
	}

	// Verify staged music file was flushed to the LUN 1 media drive
	flushedTrack := filepath.Join(musicDriveDir, "Music", "track01.mp3")
	if _, err := os.Stat(flushedTrack); err != nil {
		t.Fatalf("expected flushed music track at %s: %v", flushedTrack, err)
	}

	// Verify file copied to backup destination
	backedUp := filepath.Join(backupDir, "nas-1", "SentryClips", "2026-12-27_18-00-00", "2026-12-27_18-00-00-front.mp4")
	if _, err := os.Stat(backedUp); err != nil {
		t.Fatalf("expected backed-up clip at %s: %v", backedUp, err)
	}

	// Verify ledger recorded both event and sync run
	runs := ledger.ListSyncRuns(10)
	if len(runs) != 1 || runs[0].EventsSynced != 1 || runs[0].Status != "success" {
		t.Fatalf("unexpected sync runs: %+v", runs)
	}
	if !ledger.IsUploadedTo("SentryClips/2026-12-27_18-00-00", "nas-1", 10) {
		t.Fatalf("expected event marked uploaded in ledger")
	}
}
