package media

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
)

type ABSBookStatus string

const (
	ABSQueued      ABSBookStatus = "queued"
	ABSDownloading ABSBookStatus = "downloading"
	ABSReady       ABSBookStatus = "ready"  // downloaded into staging, waiting for USB flush
	ABSSynced      ABSBookStatus = "synced" // flushed onto car's music.img
	ABSError       ABSBookStatus = "error"
)

type ABSConnection struct {
	ServerURL       string `json:"server_url"`
	APIKey          string `json:"api_key"`
	LibraryID       string `json:"library_id,omitempty"`
	CollectionID    string `json:"collection_id,omitempty"`
	AutoGrabInProg  bool   `json:"auto_grab_in_progress"`
	AutoGrabCollect bool   `json:"auto_grab_collection"`
	SplitChapters   *bool  `json:"split_chapters,omitempty"`
	FolderLayout    string `json:"folder_layout,omitempty"` // "series" (default, car-friendly) or "author"
}

func (c ABSConnection) ShouldSplitChapters() bool {
	if c.SplitChapters == nil {
		return true
	}
	return *c.SplitChapters
}

func (c ABSConnection) EffectiveFolderLayout() string {
	if strings.EqualFold(strings.TrimSpace(c.FolderLayout), "author") {
		return "author"
	}
	return "series"
}

func (c ABSConnection) Sanitized() ABSConnection {
	cp := c
	if cp.APIKey != "" {
		cp.APIKey = config.RedactedSecret
	}
	v := c.ShouldSplitChapters()
	cp.SplitChapters = &v
	cp.FolderLayout = c.EffectiveFolderLayout()
	return cp
}

type ABSLibraryInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
}

type ABSCollectionInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	BookCount int    `json:"book_count"`
}

type ABSBookSummary struct {
	ItemID      string  `json:"item_id"`
	Title       string  `json:"title"`
	Author      string  `json:"author"`
	Series      string  `json:"series,omitempty"`
	SeriesSeq   string  `json:"series_seq,omitempty"`
	DurationSec float64 `json:"duration_sec"`
	NumFiles    int     `json:"num_files"`
	ProgressPct float64 `json:"progress_pct"`
	InProgress  bool    `json:"in_progress"`
	IsFinished  bool    `json:"is_finished"`
	HasCover    bool    `json:"has_cover"`
}

type ABSQueuedBook struct {
	ItemID       string        `json:"item_id"`
	Title        string        `json:"title"`
	Author       string        `json:"author"`
	Series       string        `json:"series,omitempty"`
	SeriesSeq    string        `json:"series_seq,omitempty"`
	CustomSeries bool          `json:"custom_series,omitempty"`
	DurationSec  float64       `json:"duration_sec"`
	NumFiles     int           `json:"num_files"`
	FilesDone    int           `json:"files_done"`
	ProgressPct  float64       `json:"progress_pct"`
	HasCover     bool          `json:"has_cover"`
	Status       ABSBookStatus `json:"status"`
	FolderRel    string        `json:"folder_rel,omitempty"`
	Error        string        `json:"error,omitempty"`
	AddedAt      time.Time     `json:"added_at"`
	DownloadedAt *time.Time    `json:"downloaded_at,omitempty"`
}

type absStoreData struct {
	Connection  ABSConnection   `json:"connection"`
	Books       []ABSQueuedBook `json:"books"`
	LastCheckAt *time.Time      `json:"last_check_at,omitempty"`
}

// ABSStore persists Audiobookshelf connection settings and queued/downloaded audiobooks atomically.
type ABSStore struct {
	mu   sync.RWMutex
	path string
	data absStoreData
}

func NewABSStore(path string) (*ABSStore, error) {
	s := &ABSStore{
		path: path,
		data: absStoreData{Books: []ABSQueuedBook{}},
	}
	if _, err := os.Stat(path); err == nil {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read abs store: %w", err)
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &s.data); err != nil {
				return nil, fmt.Errorf("parse abs store: %w", err)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// Recover books interrupted mid-download by power loss
	changed := false
	for i := range s.data.Books {
		if s.data.Books[i].Status == ABSDownloading {
			s.data.Books[i].Status = ABSQueued
			s.data.Books[i].ProgressPct = 0
			changed = true
		}
	}
	if changed {
		_ = s.saveLocked()
	}
	return s, nil
}

func cloneABSBook(b ABSQueuedBook) ABSQueuedBook {
	if b.DownloadedAt != nil {
		t := *b.DownloadedAt
		b.DownloadedAt = &t
	}
	return b
}

func (s *ABSStore) GetConnection() ABSConnection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.data.Connection
	if cp.SplitChapters != nil {
		v := *cp.SplitChapters
		cp.SplitChapters = &v
	}
	return cp
}

func (s *ABSStore) SaveConnection(next ABSConnection) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next.ServerURL = strings.TrimRight(strings.TrimSpace(next.ServerURL), "/")
	prevURL := strings.TrimRight(strings.TrimSpace(s.data.Connection.ServerURL), "/")
	if next.APIKey == config.RedactedSecret {
		if strings.EqualFold(next.ServerURL, prevURL) {
			next.APIKey = s.data.Connection.APIKey
		} else {
			next.APIKey = ""
		}
	}
	s.data.Connection = next
	return s.saveLocked()
}

func (s *ABSStore) ListBooks() []ABSQueuedBook {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ABSQueuedBook, len(s.data.Books))
	for i, b := range s.data.Books {
		out[i] = cloneABSBook(b)
	}
	return out
}

func (s *ABSStore) LastCheckAt() *time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.data.LastCheckAt == nil {
		return nil
	}
	t := *s.data.LastCheckAt
	return &t
}

func (s *ABSStore) MarkChecked() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	s.data.LastCheckAt = &now
	_ = s.saveLocked()
}

// QueueBooks adds audiobooks to the car queue (deduplicating by ItemID).
func (s *ABSStore) QueueBooks(items []ABSBookSummary) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	seen := make(map[string]bool, len(s.data.Books))
	for _, b := range s.data.Books {
		seen[b.ItemID] = true
	}

	added := 0
	now := time.Now().UTC()
	for _, it := range items {
		id := strings.TrimSpace(it.ItemID)
		if id == "" || seen[id] {
			continue
		}
		s.data.Books = append(s.data.Books, ABSQueuedBook{
			ItemID:      id,
			Title:       strings.TrimSpace(it.Title),
			Author:      strings.TrimSpace(it.Author),
			Series:      strings.TrimSpace(it.Series),
			SeriesSeq:   strings.TrimSpace(it.SeriesSeq),
			DurationSec: it.DurationSec,
			NumFiles:    it.NumFiles,
			HasCover:    it.HasCover,
			Status:      ABSQueued,
			AddedAt:     now,
		})
		seen[id] = true
		added++
	}
	if added > 0 {
		if err := s.saveLocked(); err != nil {
			return 0, err
		}
	}
	return added, nil
}

func (s *ABSStore) RemoveBook(itemID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, b := range s.data.Books {
		if b.ItemID == itemID {
			rel := b.FolderRel
			s.data.Books = append(s.data.Books[:i], s.data.Books[i+1:]...)
			return rel, s.saveLocked()
		}
	}
	return "", errors.New("book not found in queue")
}

func (s *ABSStore) RetryBook(itemID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.data.Books {
		if s.data.Books[i].ItemID == itemID {
			s.data.Books[i].Status = ABSQueued
			s.data.Books[i].Error = ""
			s.data.Books[i].ProgressPct = 0
			return s.saveLocked()
		}
	}
	return errors.New("book not found")
}

func (s *ABSStore) NextQueued() (ABSQueuedBook, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, b := range s.data.Books {
		if b.Status == ABSQueued {
			return cloneABSBook(b), true
		}
	}
	return ABSQueuedBook{}, false
}

func (s *ABSStore) UpdateProgress(itemID string, filesDone, numFiles int, pct float64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.data.Books {
		if s.data.Books[i].ItemID == itemID {
			s.data.Books[i].Status = ABSDownloading
			s.data.Books[i].FilesDone = filesDone
			if numFiles > 0 {
				s.data.Books[i].NumFiles = numFiles
			}
			s.data.Books[i].ProgressPct = pct
			return
		}
	}
}

func (s *ABSStore) GetBook(itemID string) (ABSQueuedBook, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, b := range s.data.Books {
		if b.ItemID == itemID {
			return b, true
		}
	}
	return ABSQueuedBook{}, false
}

func (s *ABSStore) SetBookMeta(itemID, series, seriesSeq string, hasCover bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.data.Books {
		if s.data.Books[i].ItemID == itemID {
			if !s.data.Books[i].CustomSeries {
				if series != "" {
					s.data.Books[i].Series = series
				}
				if seriesSeq != "" {
					s.data.Books[i].SeriesSeq = seriesSeq
				}
			}
			if hasCover {
				s.data.Books[i].HasCover = true
			}
			_ = s.saveLocked()
			return
		}
	}
}

func (s *ABSStore) UpdateBookOrganization(itemID, series, seriesSeq, folderRel string, custom bool) (ABSQueuedBook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.data.Books {
		if s.data.Books[i].ItemID == itemID {
			b := &s.data.Books[i]
			b.Series = strings.TrimSpace(series)
			b.SeriesSeq = strings.TrimSpace(seriesSeq)
			if custom {
				b.CustomSeries = true
			}
			if folderRel != "" {
				b.FolderRel = folderRel
			}
			if err := s.saveLocked(); err != nil {
				return ABSQueuedBook{}, err
			}
			return *b, nil
		}
	}
	return ABSQueuedBook{}, errors.New("book not found in queue")
}

func (s *ABSStore) SetBookState(itemID string, status ABSBookStatus, folderRel, errMsg string, numFiles int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.data.Books {
		if s.data.Books[i].ItemID == itemID {
			b := &s.data.Books[i]
			b.Status = status
			b.Error = errMsg
			if folderRel != "" {
				b.FolderRel = folderRel
			}
			if numFiles > 0 {
				b.NumFiles = numFiles
			}
			if status == ABSReady {
				b.ProgressPct = 100
				b.FilesDone = b.NumFiles
				now := time.Now().UTC()
				b.DownloadedAt = &now
			}
			return s.saveLocked()
		}
	}
	return nil
}

func (s *ABSStore) SetBookFolder(itemID, folderRel string) {
	if folderRel == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.data.Books {
		if s.data.Books[i].ItemID == itemID {
			s.data.Books[i].FolderRel = folderRel
			_ = s.saveLocked()
			return
		}
	}
}

// IsFolderDownloading reports whether relPath lies inside a book folder currently being downloaded.
func (s *ABSStore) IsFolderDownloading(relPath string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(relPath))), "./")
	for _, b := range s.data.Books {
		if b.Status != ABSDownloading || strings.TrimSpace(b.FolderRel) == "" {
			continue
		}
		folder := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(b.FolderRel))), "/")
		if norm == folder || strings.HasPrefix(norm, folder+"/") {
			return true
		}
	}
	return false
}

// MarkFlushedFoldersSynced marks ABSReady books as ABSSynced only when their staging folder
// has no remaining non-temp files left to flush.
func (s *ABSStore) MarkFlushedFoldersSynced(stagingDir string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	for i := range s.data.Books {
		b := &s.data.Books[i]
		if b.Status != ABSReady || strings.TrimSpace(b.FolderRel) == "" {
			continue
		}
		bookDir := filepath.Join(stagingDir, filepath.FromSlash(b.FolderRel))
		if dirHasVisibleFiles(bookDir) {
			continue
		}
		b.Status = ABSSynced
		changed = true
	}
	if changed {
		_ = s.saveLocked()
	}
}

func dirHasVisibleFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			if dirHasVisibleFiles(filepath.Join(dir, e.Name())) {
				return true
			}
			continue
		}
		if !isStagingTempOrPartial(e.Name()) {
			return true
		}
	}
	return false
}

func (s *ABSStore) MarkAllReadyAsSynced() {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	for i := range s.data.Books {
		if s.data.Books[i].Status == ABSReady {
			s.data.Books[i].Status = ABSSynced
			changed = true
		}
	}
	if changed {
		_ = s.saveLocked()
	}
}

// ImportState restores Audiobookshelf connection & queued books from a backup bundle.
// Books whose audio folders are not yet on disk are reset to queued so a fresh Pi downloads them automatically.
func (s *ABSStore) ImportState(conn *ABSConnection, books []ABSQueuedBook, stagingDir string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if conn != nil {
		next := *conn
		next.ServerURL = strings.TrimRight(strings.TrimSpace(next.ServerURL), "/")
		prevURL := strings.TrimRight(strings.TrimSpace(s.data.Connection.ServerURL), "/")
		if next.APIKey == config.RedactedSecret {
			if strings.EqualFold(next.ServerURL, prevURL) {
				next.APIKey = s.data.Connection.APIKey
			} else {
				next.APIKey = ""
			}
		}
		s.data.Connection = next
	}

	imported := 0
	if books != nil {
		seen := make(map[string]struct{}, len(books))
		nextBooks := make([]ABSQueuedBook, 0, len(books))
		for _, b := range books {
			if strings.TrimSpace(b.ItemID) == "" {
				continue
			}
			if _, dup := seen[b.ItemID]; dup {
				continue
			}
			seen[b.ItemID] = struct{}{}
			localPresent := false
			if stagingDir != "" && b.FolderRel != "" {
				cleanRel := filepath.Clean(filepath.FromSlash(b.FolderRel))
				if cleanRel != "." && !strings.HasPrefix(cleanRel, "..") && !filepath.IsAbs(cleanRel) {
					if dirHasVisibleFiles(filepath.Join(stagingDir, cleanRel)) {
						localPresent = true
					}
				}
			}
			if !localPresent && (b.Status == ABSReady || b.Status == ABSSynced || b.Status == ABSDownloading) {
				b.Status = ABSQueued
				b.ProgressPct = 0
				b.FilesDone = 0
				b.Error = ""
				b.DownloadedAt = nil
			}
			nextBooks = append(nextBooks, cloneABSBook(b))
			imported++
		}
		s.data.Books = nextBooks
	}

	return imported, s.saveLocked()
}

func (s *ABSStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	return config.AtomicWriteFile(s.path, raw, 0o600)
}
