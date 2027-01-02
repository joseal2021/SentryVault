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

func TestPruneEventsFlatFoldersAndGrownEvents(t *testing.T) {
	dir := t.TempDir()
	ledger, err := state.NewLedger(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

	// TeslaTrackMode root directory must NEVER be deleted even if old and uploaded
	trackDir := filepath.Join(dir, "TeslaTrackMode")
	if err := os.MkdirAll(trackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	trackFile := filepath.Join(trackDir, "2025-01-01.mp4")
	_ = os.WriteFile(trackFile, []byte("track-data"), 0o644)
	_ = ledger.MarkUploaded("TeslaTrackMode", state.UploadReceipt{DestinationID: "nas-1", Bytes: 1000})

	// RecentClips directory must stay intact; only old individual .mp4 files inside it are pruned
	recentDir := filepath.Join(dir, "RecentClips")
	if err := os.MkdirAll(recentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldMP4 := filepath.Join(recentDir, "old.mp4")
	newMP4 := filepath.Join(recentDir, "new.mp4")
	_ = os.WriteFile(oldMP4, []byte("old-clip"), 0o644)
	_ = os.WriteFile(newMP4, []byte("new-clip"), 0o644)
	oldTime := now.Add(-45 * 24 * time.Hour)
	newTime := now.Add(-2 * 24 * time.Hour)
	_ = os.Chtimes(oldMP4, oldTime, oldTime)
	_ = os.Chtimes(newMP4, newTime, newTime)
	_ = ledger.MarkUploaded("RecentClips", state.UploadReceipt{DestinationID: "nas-1", Bytes: 2000})

	// Grown Sentry event (uploaded 500B, now 1000B) must NOT be pruned
	grownDir := filepath.Join(dir, "grown-event")
	if err := os.MkdirAll(grownDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(grownDir, "clip.mp4"), []byte("grown"), 0o644)
	_ = ledger.MarkUploaded("SentryClips/grown-event", state.UploadReceipt{DestinationID: "nas-1", Bytes: 500})

	events := []storage.ClipEvent{
		{
			Key:        "TeslaTrackMode",
			FolderType: "TeslaTrackMode",
			AbsPath:    trackDir,
			EventTime:  oldTime,
			TotalBytes: 1000,
		},
		{
			Key:        "RecentClips",
			FolderType: "RecentClips",
			AbsPath:    recentDir,
			EventTime:  oldTime,
			TotalBytes: 16,
		},
		{
			Key:        "SentryClips/grown-event",
			FolderType: "SentryClips",
			AbsPath:    grownDir,
			EventTime:  oldTime,
			TotalBytes: 1000,
		},
	}

	ret := config.RetentionConfig{
		Enabled:            true,
		MaxAgeDays:         30,
		MaxUsagePercent:    80,
		DeleteOnlyUploaded: true,
		PruneRecentClips:   true,
	}
	usage := storage.UsageStats{TotalBytes: 10_000, UsedBytes: 5_000, UsedPercent: 50}

	res, err := PruneEvents(now, ret, []string{"nas-1"}, events, usage, ledger)
	if err != nil {
		t.Fatalf("PruneEvents failed: %v", err)
	}
	if res.EventsPruned != 1 {
		t.Fatalf("expected only 1 old RecentClips mp4 pruned, got %d", res.EventsPruned)
	}
	if _, err := os.Stat(trackDir); err != nil {
		t.Fatalf("TeslaTrackMode dir must not be deleted: %v", err)
	}
	if _, err := os.Stat(trackFile); err != nil {
		t.Fatalf("TeslaTrackMode file must not be deleted: %v", err)
	}
	if _, err := os.Stat(recentDir); err != nil {
		t.Fatalf("RecentClips root dir must be preserved: %v", err)
	}
	if _, err := os.Stat(oldMP4); !os.IsNotExist(err) {
		t.Fatalf("expected old RecentClips mp4 pruned")
	}
	if _, err := os.Stat(newMP4); err != nil {
		t.Fatalf("expected recent RecentClips mp4 preserved: %v", err)
	}
	if _, err := os.Stat(grownDir); err != nil {
		t.Fatalf("expected grown event preserved until new bytes uploaded: %v", err)
	}
}

func TestPruneEventsProtectsPinnedClips(t *testing.T) {
	dir := t.TempDir()
	ledger, err := state.NewLedger(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)

	makeEv := func(name string, pinned bool) storage.ClipEvent {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(p, "clip.mp4"), []byte("data"), 0o644)
		key := "SentryClips/" + name
		ev := storage.ClipEvent{
			Key:        key,
			FolderType: "SentryClips",
			FolderName: name,
			AbsPath:    p,
			EventTime:  now.Add(-60 * 24 * time.Hour),
			TotalBytes: 2000,
		}
		_ = ledger.UpsertEvent(state.EventRecord{Key: key, FolderType: "SentryClips", EventTime: ev.EventTime, TotalBytes: 2000})
		_ = ledger.MarkUploaded(key, state.UploadReceipt{DestinationID: "nas-1", Bytes: 2000})
		if pinned {
			_ = ledger.SetPinned(key, true)
		}
		return ev
	}

	evPinned := makeEv("pinned-important", true)
	evUnpinned := makeEv("unpinned-old", false)

	ret := config.RetentionConfig{
		Enabled:            true,
		MaxAgeDays:         7,
		MaxUsagePercent:    50,
		DeleteOnlyUploaded: true,
	}
	// Simulate 95% full SD card — pinned clip MUST STILL survive both age and space pruning!
	usage := storage.UsageStats{TotalBytes: 10_000, UsedBytes: 9_500, UsedPercent: 95}

	res, err := PruneEvents(now, ret, []string{"nas-1"}, []storage.ClipEvent{evPinned, evUnpinned}, usage, ledger)
	if err != nil {
		t.Fatalf("PruneEvents failed: %v", err)
	}
	if res.EventsPruned != 1 {
		t.Fatalf("expected 1 unpinned event pruned, got %d", res.EventsPruned)
	}
	if _, err := os.Stat(evPinned.AbsPath); err != nil {
		t.Fatalf("pinned clip must NEVER be pruned even at 95%% disk usage: %v", err)
	}
	if _, err := os.Stat(evUnpinned.AbsPath); !os.IsNotExist(err) {
		t.Fatalf("expected unpinned old clip pruned")
	}
}

func TestPruneAllUploadedRespectsPinnedAndUnuploaded(t *testing.T) {
	dir := t.TempDir()
	ledger, err := state.NewLedger(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	makeEv := func(folder, name string, uploaded, pinned bool) storage.ClipEvent {
		p := filepath.Join(dir, folder, name)
		_ = os.MkdirAll(p, 0o755)
		_ = os.WriteFile(filepath.Join(p, "clip.mp4"), []byte("12345678"), 0o644)
		key := folder + "/" + name
		ev := storage.ClipEvent{Key: key, FolderType: folder, FolderName: name, AbsPath: p, EventTime: now, TotalBytes: 8}
		_ = ledger.UpsertEvent(state.EventRecord{Key: key, FolderType: folder, EventTime: now, TotalBytes: 8})
		if uploaded {
			_ = ledger.MarkUploaded(key, state.UploadReceipt{DestinationID: "nas-1", Bytes: 8})
		}
		if pinned {
			_ = ledger.SetPinned(key, true)
		}
		return ev
	}

	evDelete := makeEv("SentryClips", "uploaded-unpinned", true, false)
	evPinned := makeEv("SentryClips", "uploaded-pinned", true, true)
	evLocal := makeEv("SavedClips", "unuploaded-local", false, false)

	res, err := PruneAllUploaded([]storage.ClipEvent{evDelete, evPinned, evLocal}, []string{"nas-1"}, ledger)
	if err != nil {
		t.Fatalf("PruneAllUploaded failed: %v", err)
	}
	if res.EventsPruned != 1 || res.BytesPruned != 8 {
		t.Fatalf("expected 1 pruned (8 bytes), got %+v", res)
	}
	if _, err := os.Stat(evDelete.AbsPath); !os.IsNotExist(err) {
		t.Fatalf("expected uploaded unpinned clip removed")
	}
	if _, err := os.Stat(evPinned.AbsPath); err != nil {
		t.Fatalf("expected pinned clip preserved")
	}
	if _, err := os.Stat(evLocal.AbsPath); err != nil {
		t.Fatalf("expected un-uploaded clip preserved")
	}
}
