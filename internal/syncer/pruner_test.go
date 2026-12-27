package syncer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
)

func TestPruneEventsRespectsUploadedFlagAndSpaceThreshold(t *testing.T) {
	dir := t.TempDir()
	ledger, err := state.NewLedger(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}

	makeEvent := func(name string, ageDays int, size int64, uploaded bool) storage.ClipEvent {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "clip.mp4"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		key := "SentryClips/" + name
		ev := storage.ClipEvent{
			Key:        key,
			FolderType: "SentryClips",
			FolderName: name,
			AbsPath:    p,
			EventTime:  time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC).Add(-time.Duration(ageDays) * 24 * time.Hour),
			TotalBytes: size,
		}
		_ = ledger.UpsertEvent(state.EventRecord{Key: key, FolderType: "SentryClips", EventTime: ev.EventTime, TotalBytes: size})
		if uploaded {
			_ = ledger.MarkUploaded(key, state.UploadReceipt{DestinationID: "nas-1", Bytes: size})
		}
		return ev
	}

	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	evOldUploaded := makeEvent("old-uploaded", 40, 1000, true)
	evOldUnuploaded := makeEvent("old-unuploaded", 45, 1000, false)
	evRecentUploaded := makeEvent("recent-uploaded", 2, 1000, true)

	ret := config.RetentionConfig{
		Enabled:            true,
		MaxAgeDays:         30,
		MaxUsagePercent:    80,
		DeleteOnlyUploaded: true,
	}
	usage := storage.UsageStats{
		TotalBytes:  10_000,
		UsedBytes:   5_000,
		UsedPercent: 50,
	}

	res, err := PruneEvents(now, ret, []string{"nas-1"}, []storage.ClipEvent{evOldUploaded, evOldUnuploaded, evRecentUploaded}, usage, ledger)
	if err != nil {
		t.Fatalf("PruneEvents failed: %v", err)
	}
	if res.EventsPruned != 1 {
		t.Fatalf("expected 1 pruned event, got %d", res.EventsPruned)
	}
	if _, err := os.Stat(evOldUploaded.AbsPath); !os.IsNotExist(err) {
		t.Fatalf("expected old-uploaded removed")
	}
	if _, err := os.Stat(evOldUnuploaded.AbsPath); err != nil {
		t.Fatalf("expected old-unuploaded preserved because not uploaded")
	}
	if _, err := os.Stat(evRecentUploaded.AbsPath); err != nil {
		t.Fatalf("expected recent-uploaded preserved")
	}
}
