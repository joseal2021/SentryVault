package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"sentryvault/internal/config"
)

const (
	maxSyncRunHistory = 100
	maxEventHistory   = 2000
	maxPrunedEventAge = 180 * 24 * time.Hour
)

type UploadReceipt struct {
	DestinationID string    `json:"destination_id"`
	UploadedAt    time.Time `json:"uploaded_at"`
	FileCount     int       `json:"file_count"`
	Bytes         int64     `json:"bytes"`
}

type EventRecord struct {
	Key        string                   `json:"key"`         // e.g. "SentryClips/2026-12-27_14-30-00"
	FolderType string                   `json:"folder_type"` // SentryClips, SavedClips, RecentClips
	FolderName string                   `json:"folder_name"` // 2026-12-27_14-30-00
	EventTime  time.Time                `json:"event_time"`
	City       string                   `json:"city,omitempty"`
	Street     string                   `json:"street,omitempty"`
	EstLat     string                   `json:"est_lat,omitempty"`
	EstLon     string                   `json:"est_lon,omitempty"`
	Reason     string                   `json:"reason,omitempty"`
	Camera     string                   `json:"camera,omitempty"`
	ClipCount     int                      `json:"clip_count"`
	TotalBytes    int64                    `json:"total_bytes"`
	HasThumb      bool                     `json:"has_thumb"`
	Pinned        bool                     `json:"pinned,omitempty"`
	Note          string                   `json:"note,omitempty"`
	PendingDelete bool                     `json:"pending_delete,omitempty"`
	Uploads       map[string]UploadReceipt `json:"uploads"`
	PrunedAt      *time.Time               `json:"pruned_at,omitempty"`
	FirstSeen     time.Time                `json:"first_seen"`
	LastSeen      time.Time                `json:"last_seen"`
}

type SyncRun struct {
	ID            string    `json:"id"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	Trigger       string    `json:"trigger"` // "auto", "manual"
	Status        string    `json:"status"`  // "success", "partial", "error"
	EventsSynced  int       `json:"events_synced"`
	BytesUploaded int64     `json:"bytes_uploaded"`
	EventsPruned  int       `json:"events_pruned"`
	BytesPruned   int64     `json:"bytes_pruned"`
	Error         string    `json:"error,omitempty"`
}

type HealthStats struct {
	TotalSyncRuns      int        `json:"total_sync_runs"`
	TotalEventsSynced  int        `json:"total_events_synced"`
	TotalBytesUploaded int64      `json:"total_bytes_uploaded"`
	TotalBytesPruned   int64      `json:"total_bytes_pruned"`
	FSCKRepairsCount   int        `json:"fsck_repairs_count"`
	LastFSCKAt         *time.Time `json:"last_fsck_at,omitempty"`
}

type ledgerData struct {
	Events   map[string]*EventRecord `json:"events"`
	SyncRuns []SyncRun               `json:"sync_runs"`
	Health   HealthStats             `json:"health"`
}

// Ledger persists synced TeslaCam event metadata, per-destination receipts,
// and sync run history using atomic writes to survive sudden Pi power loss.
type Ledger struct {
	mu   sync.RWMutex
	path string
	data ledgerData
}

func NewLedger(path string) (*Ledger, error) {
	l := &Ledger{
		path: path,
		data: ledgerData{
			Events:   make(map[string]*EventRecord),
			SyncRuns: []SyncRun{},
		},
	}
	if _, err := os.Stat(path); err == nil {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read ledger %s: %w", path, err)
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &l.data); err != nil {
				return nil, fmt.Errorf("parse ledger %s: %w", path, err)
			}
		}
		if l.data.Events == nil {
			l.data.Events = make(map[string]*EventRecord)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat ledger %s: %w", path, err)
	}
	return l, nil
}

func (l *Ledger) upsertEventLocked(rec EventRecord, now time.Time) {
	existing, ok := l.data.Events[rec.Key]
	if ok {
		rec.Uploads = existing.Uploads
		rec.FirstSeen = existing.FirstSeen
		rec.PrunedAt = existing.PrunedAt
		rec.Pinned = existing.Pinned
		rec.Note = existing.Note
		rec.PendingDelete = existing.PendingDelete
		rec.LastSeen = now
	} else {
		uploadsCopy := make(map[string]UploadReceipt, len(rec.Uploads))
		for k, v := range rec.Uploads {
			uploadsCopy[k] = v
		}
		rec.Uploads = uploadsCopy
		rec.FirstSeen = now
		rec.LastSeen = now
	}
	if rec.PrunedAt != nil {
		t := *rec.PrunedAt
		rec.PrunedAt = &t
	}
	cp := rec
	l.data.Events[rec.Key] = &cp
}

func (l *Ledger) UpsertEvent(rec EventRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.upsertEventLocked(rec, time.Now().UTC())
	return l.saveLocked()
}

// UpsertEvents records a batch of scanned events with a single atomic disk write,
// avoiding O(N) JSON rewrites & SD card wear on Raspberry Pi during large scans.
func (l *Ledger) UpsertEvents(recs []EventRecord) error {
	if len(recs) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UTC()
	for _, rec := range recs {
		l.upsertEventLocked(rec, now)
	}
	return l.saveLocked()
}

func (l *Ledger) MarkUploaded(eventKey string, receipt UploadReceipt) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	rec, ok := l.data.Events[eventKey]
	if !ok {
		rec = &EventRecord{
			Key:       eventKey,
			Uploads:   make(map[string]UploadReceipt),
			FirstSeen: time.Now().UTC(),
			LastSeen:  time.Now().UTC(),
		}
		l.data.Events[eventKey] = rec
	}
	if rec.Uploads == nil {
		rec.Uploads = make(map[string]UploadReceipt)
	}
	if receipt.UploadedAt.IsZero() {
		receipt.UploadedAt = time.Now().UTC()
	}
	rec.Uploads[receipt.DestinationID] = receipt
	return l.saveLocked()
}

func (l *Ledger) MarkPruned(eventKey string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if rec, ok := l.data.Events[eventKey]; ok {
		now := time.Now().UTC()
		rec.PrunedAt = &now
		return l.saveLocked()
	}
	return nil
}

// SetPinned marks or unmarks a clip event as "Keep Forever" so retention pruning never deletes it.
func (l *Ledger) SetPinned(eventKey string, pinned bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	rec, ok := l.data.Events[eventKey]
	if !ok {
		now := time.Now().UTC()
		rec = &EventRecord{
			Key:       eventKey,
			Uploads:   make(map[string]UploadReceipt),
			FirstSeen: now,
			LastSeen:  now,
		}
		l.data.Events[eventKey] = rec
	}
	rec.Pinned = pinned
	if pinned {
		rec.PendingDelete = false
	}
	return l.saveLocked()
}

func (l *Ledger) IsPinned(eventKey string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if rec, ok := l.data.Events[eventKey]; ok {
		return rec.Pinned
	}
	return false
}

// SetNote saves or clears a short user note attached to a dashcam event (e.g., "Parking lot door ding").
func (l *Ledger) SetNote(eventKey, note string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	rec, ok := l.data.Events[eventKey]
	if !ok {
		now := time.Now().UTC()
		rec = &EventRecord{
			Key:       eventKey,
			Uploads:   make(map[string]UploadReceipt),
			FirstSeen: now,
			LastSeen:  now,
		}
		l.data.Events[eventKey] = rec
	}
	rec.Note = note
	return l.saveLocked()
}

func (l *Ledger) Note(eventKey string) string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if rec, ok := l.data.Events[eventKey]; ok {
		return rec.Note
	}
	return ""
}

// MarkPendingDelete queues an event for physical deletion on the next read-write TeslaCam mount
// (used on live Pi read-only snapshots where Tesla currently owns teslacam.img).
func (l *Ledger) MarkPendingDelete(eventKey string, pending bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	rec, ok := l.data.Events[eventKey]
	if !ok {
		now := time.Now().UTC()
		rec = &EventRecord{
			Key:       eventKey,
			Uploads:   make(map[string]UploadReceipt),
			FirstSeen: now,
			LastSeen:  now,
		}
		l.data.Events[eventKey] = rec
	}
	rec.PendingDelete = pending
	if pending {
		rec.Pinned = false
	}
	return l.saveLocked()
}

func (l *Ledger) IsPendingDelete(eventKey string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if rec, ok := l.data.Events[eventKey]; ok {
		return rec.PendingDelete
	}
	return false
}

func (l *Ledger) PendingDeleteKeys() []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var keys []string
	for k, rec := range l.data.Events {
		if rec.PendingDelete {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func (l *Ledger) CompletePendingDelete(eventKey string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec, ok := l.data.Events[eventKey]; ok {
		rec.PendingDelete = false
		now := time.Now().UTC()
		rec.PrunedAt = &now
		return l.saveLocked()
	}
	return nil
}

// IsUploadedTo returns true if eventKey was already uploaded to destID with at least the same byte size.
func (l *Ledger) IsUploadedTo(eventKey, destID string, currentBytes int64) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()

	rec, ok := l.data.Events[eventKey]
	if !ok {
		return false
	}
	receipt, ok := rec.Uploads[destID]
	if !ok {
		return false
	}
	return receipt.Bytes >= currentBytes
}

// IsUploadedToAny returns true if eventKey has been uploaded to any of the provided destination IDs
// with at least currentBytes bytes. If requiredIDs is empty, checks any destination.
func (l *Ledger) IsUploadedToAny(eventKey string, requiredIDs []string, currentBytes int64) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()

	rec, ok := l.data.Events[eventKey]
	if !ok || len(rec.Uploads) == 0 {
		return false
	}
	if len(requiredIDs) == 0 {
		for _, receipt := range rec.Uploads {
			if receipt.Bytes >= currentBytes {
				return true
			}
		}
		return false
	}
	for _, id := range requiredIDs {
		if receipt, ok := rec.Uploads[id]; ok && receipt.Bytes >= currentBytes {
			return true
		}
	}
	return false
}

func (l *Ledger) RecordSyncRun(run SyncRun) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.data.SyncRuns = append([]SyncRun{run}, l.data.SyncRuns...)
	if len(l.data.SyncRuns) > maxSyncRunHistory {
		l.data.SyncRuns = l.data.SyncRuns[:maxSyncRunHistory]
	}
	l.data.Health.TotalSyncRuns++
	l.data.Health.TotalEventsSynced += run.EventsSynced
	l.data.Health.TotalBytesUploaded += run.BytesUploaded
	l.data.Health.TotalBytesPruned += run.BytesPruned
	l.pruneOldEventsLocked(time.Now().UTC())
	return l.saveLocked()
}

func (l *Ledger) pruneOldEventsLocked(now time.Time) {
	// 1. Remove pruned events older than maxPrunedEventAge (180 days), never evicting pinned or pending-delete records
	cutoff := now.Add(-maxPrunedEventAge)
	for k, rec := range l.data.Events {
		if rec.Pinned || rec.PendingDelete {
			continue
		}
		if rec.PrunedAt != nil && rec.PrunedAt.Before(cutoff) {
			delete(l.data.Events, k)
		}
	}
	if len(l.data.Events) <= maxEventHistory {
		return
	}
	// 2. If still over cap, evict oldest entries (prioritizing already-pruned events first; never evicting pinned)
	type cand struct {
		key    string
		pruned bool
		ts     time.Time
	}
	cands := make([]cand, 0, len(l.data.Events))
	for k, rec := range l.data.Events {
		if rec.Pinned || rec.PendingDelete {
			continue
		}
		ts := rec.LastSeen
		if ts.IsZero() {
			ts = rec.EventTime
		}
		cands = append(cands, cand{key: k, pruned: rec.PrunedAt != nil, ts: ts})
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].pruned != cands[j].pruned {
			return cands[i].pruned // pruned events evicted before active ones
		}
		return cands[i].ts.Before(cands[j].ts)
	})
	excess := len(l.data.Events) - maxEventHistory
	for i := 0; i < excess && i < len(cands); i++ {
		delete(l.data.Events, cands[i].key)
	}
}

// RecordFSCKCleanup records fsck recovery artifacts or corrupt truncated MP4 stubs cleaned on mount.
func (l *Ledger) RecordFSCKCleanup(count int) error {
	if count <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UTC()
	l.data.Health.FSCKRepairsCount += count
	l.data.Health.LastFSCKAt = &now
	return l.saveLocked()
}

// Health returns lifetime SD card / sync endurance & fsck repair counters.
func (l *Ledger) Health() HealthStats {
	l.mu.RLock()
	defer l.mu.RUnlock()
	cp := l.data.Health
	if cp.LastFSCKAt != nil {
		t := *cp.LastFSCKAt
		cp.LastFSCKAt = &t
	}
	return cp
}

func (l *Ledger) ListEvents(limit int) []EventRecord {
	l.mu.RLock()
	defer l.mu.RUnlock()

	out := make([]EventRecord, 0, len(l.data.Events))
	for _, rec := range l.data.Events {
		cp := *rec
		if rec.PrunedAt != nil {
			t := *rec.PrunedAt
			cp.PrunedAt = &t
		}
		cp.Uploads = make(map[string]UploadReceipt, len(rec.Uploads))
		for k, v := range rec.Uploads {
			cp.Uploads[k] = v
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := out[i].EventTime, out[j].EventTime
		if ti.IsZero() {
			ti = out[i].FirstSeen
		}
		if tj.IsZero() {
			tj = out[j].FirstSeen
		}
		return ti.After(tj)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (l *Ledger) ListSyncRuns(limit int) []SyncRun {
	l.mu.RLock()
	defer l.mu.RUnlock()

	n := len(l.data.SyncRuns)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]SyncRun, n)
	copy(out, l.data.SyncRuns[:n])
	return out
}

func (l *Ledger) saveLocked() error {
	raw, err := json.MarshalIndent(l.data, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal ledger: %w", err)
	}
	return config.AtomicWriteFile(l.path, raw, 0o600)
}
