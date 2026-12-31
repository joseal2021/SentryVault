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
