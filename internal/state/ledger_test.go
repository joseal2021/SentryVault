package state

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLedgerPersistenceAndDedup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	ledger, err := NewLedger(path)
	if err != nil {
		t.Fatalf("NewLedger failed: %v", err)
	}

	key := "SentryClips/2026-12-27_14-30-00"
	err = ledger.UpsertEvent(EventRecord{
		Key:        key,
		FolderType: "SentryClips",
		FolderName: "2026-12-27_14-30-00",
		EventTime:  time.Date(2026, 12, 27, 14, 30, 0, 0, time.UTC),
		City:       "San Jose",
		Reason:     "sentry_aware_object_detection",
		ClipCount:  4,
		TotalBytes: 120_000_000,
	})
	if err != nil {
		t.Fatalf("UpsertEvent failed: %v", err)
	}

	if ledger.IsUploadedTo(key, "nas-1", 120_000_000) {
		t.Fatalf("expected event not yet uploaded")
	}

	err = ledger.MarkUploaded(key, UploadReceipt{
		DestinationID: "nas-1",
		FileCount:     4,
		Bytes:         120_000_000,
	})
	if err != nil {
		t.Fatalf("MarkUploaded failed: %v", err)
	}

	reloaded, err := NewLedger(path)
	if err != nil {
		t.Fatalf("reload ledger failed: %v", err)
	}
	if !reloaded.IsUploadedTo(key, "nas-1", 120_000_000) {
		t.Fatalf("expected event marked uploaded after reload")
	}
	if reloaded.IsUploadedTo(key, "nas-1", 150_000_000) {
		t.Fatalf("expected larger updated folder to require re-upload")
	}
	if !reloaded.IsUploadedToAny(key, []string{"nas-1"}, 120_000_000) {
		t.Fatalf("expected IsUploadedToAny true for nas-1")
	}
	if reloaded.IsUploadedToAny(key, []string{"nas-1"}, 150_000_000) {
		t.Fatalf("expected IsUploadedToAny false when event grew past receipt bytes")
	}
	if reloaded.IsUploadedToAny(key, []string{"gdrive-1"}, 120_000_000) {
		t.Fatalf("expected IsUploadedToAny false for gdrive-1")
	}
	if reloaded.IsUploadedToAny(key, nil, 150_000_000) {
		t.Fatalf("expected IsUploadedToAny false for any destination when event grew past receipt bytes")
	}
}

func TestLedgerBatchUpsertDeepCopyAndPruning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	ledger, err := NewLedger(path)
	if err != nil {
		t.Fatal(err)
	}

	// Batch upsert
	if err := ledger.UpsertEvents([]EventRecord{
		{Key: "SentryClips/old-pruned", FolderType: "SentryClips", TotalBytes: 100},
		{Key: "SentryClips/active-new", FolderType: "SentryClips", TotalBytes: 200},
	}); err != nil {
		t.Fatalf("UpsertEvents failed: %v", err)
	}
	if err := ledger.MarkPruned("SentryClips/old-pruned"); err != nil {
		t.Fatal(err)
	}

	// Verify ListEvents deep-copies PrunedAt so caller mutations cannot corrupt internal ledger
	evs := ledger.ListEvents(10)
	for i := range evs {
		if evs[i].PrunedAt != nil {
			*evs[i].PrunedAt = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
		}
	}
	evs2 := ledger.ListEvents(10)
	for _, ev := range evs2 {
		if ev.Key == "SentryClips/old-pruned" && (ev.PrunedAt == nil || ev.PrunedAt.Year() == 1999) {
			t.Fatalf("expected PrunedAt deep-copied, got %v", ev.PrunedAt)
		}
	}

	// Backdate pruned event > 180 days and verify RecordSyncRun prunes it while keeping active event
	ledger.mu.Lock()
	ancient := time.Now().UTC().Add(-200 * 24 * time.Hour)
	ledger.data.Events["SentryClips/old-pruned"].PrunedAt = &ancient
	ledger.mu.Unlock()

	if err := ledger.RecordSyncRun(SyncRun{ID: "r1", Status: "success"}); err != nil {
		t.Fatal(err)
	}
	remaining := ledger.ListEvents(10)
	if len(remaining) != 1 || remaining[0].Key != "SentryClips/active-new" {
		t.Fatalf("expected ancient pruned event evicted, got %+v", remaining)
	}
}

func TestLedgerPinAndPendingDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	ledger, err := NewLedger(path)
	if err != nil {
		t.Fatal(err)
	}

	key := "SentryClips/2026-12-30_14-00-00"
	if err := ledger.UpsertEvent(EventRecord{Key: key, FolderType: "SentryClips", TotalBytes: 500}); err != nil {
		t.Fatal(err)
	}
	if err := ledger.SetPinned(key, true); err != nil {
		t.Fatal(err)
	}
	if !ledger.IsPinned(key) {
		t.Fatalf("expected %s pinned", key)
	}

	// Re-upserting event metadata must preserve Pinned state
	if err := ledger.UpsertEvent(EventRecord{Key: key, FolderType: "SentryClips", TotalBytes: 750}); err != nil {
		t.Fatal(err)
	}
	if !ledger.IsPinned(key) {
		t.Fatalf("expected Pinned preserved across UpsertEvent")
	}

	// Reload from disk and verify Pinned persists
	reloaded, err := NewLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.IsPinned(key) {
		t.Fatalf("expected Pinned persisted across reload")
	}

	// MarkPendingDelete clears Pinned and lists in PendingDeleteKeys
	if err := reloaded.MarkPendingDelete(key, true); err != nil {
		t.Fatal(err)
	}
	if reloaded.IsPinned(key) || !reloaded.IsPendingDelete(key) {
		t.Fatalf("expected pending delete true and pinned false")
	}
	keys := reloaded.PendingDeleteKeys()
	if len(keys) != 1 || keys[0] != key {
		t.Fatalf("expected pending delete key %s, got %+v", key, keys)
	}

	if err := reloaded.CompletePendingDelete(key); err != nil {
		t.Fatal(err)
	}
	if reloaded.IsPendingDelete(key) || len(reloaded.PendingDeleteKeys()) != 0 {
		t.Fatalf("expected pending delete cleared after CompletePendingDelete")
	}

	// Note persists across UpsertEvent & disk reload
	if err := reloaded.SetNote(key, "Parking lot door ding"); err != nil {
		t.Fatal(err)
	}
	if err := reloaded.UpsertEvent(EventRecord{Key: key, FolderType: "SentryClips", TotalBytes: 900}); err != nil {
		t.Fatal(err)
	}
	reloaded2, err := NewLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded2.Note(key); got != "Parking lot door ding" {
		t.Fatalf("expected note preserved after reload, got %q", got)
	}
}
