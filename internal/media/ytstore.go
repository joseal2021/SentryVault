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

type TrackStatus string

const (
	TrackQueued      TrackStatus = "queued"
	TrackDownloading TrackStatus = "downloading"
	TrackReady       TrackStatus = "ready"  // downloaded to staging, waiting for USB flush
	TrackSynced      TrackStatus = "synced" // flushed onto car's music.img
	TrackError       TrackStatus = "error"
)

type SearchResult struct {
	VideoID     string `json:"video_id"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	Album       string `json:"album,omitempty"`
	DurationSec int    `json:"duration_sec"`
	Thumbnail   string `json:"thumbnail"`
	URL         string `json:"url"`
	IsMusicOnly bool   `json:"is_music_only,omitempty"`
}

type PlaylistTrack struct {
	VideoID      string      `json:"video_id"`
	Title        string      `json:"title"`
	Artist       string      `json:"artist"`
	DurationSec  int         `json:"duration_sec"`
	Thumbnail    string      `json:"thumbnail,omitempty"`
	URL          string      `json:"url"`
	Status       TrackStatus `json:"status"`
	ProgressPct  float64     `json:"progress_pct"`
	Speed        string      `json:"speed,omitempty"`
	FileRelPath  string      `json:"file_rel_path,omitempty"`
	Error        string      `json:"error,omitempty"`
	AddedAt      time.Time   `json:"added_at"`
	DownloadedAt *time.Time  `json:"downloaded_at,omitempty"`
}

type ManagedPlaylist struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	AudioFormat  string          `json:"audio_format"`  // mp3, m4a, opus
	AudioQuality string          `json:"audio_quality"` // 192K, 256K, 0
	AutoWatchURL string          `json:"auto_watch_url,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	LastCheckAt  *time.Time      `json:"last_check_at,omitempty"`
	Tracks       []PlaylistTrack `json:"tracks"`
}

type ytStoreData struct {
	Playlists []ManagedPlaylist `json:"playlists"`
}

// YTPlaylistStore persists user-curated YouTube playlists & track download states atomically.
type YTPlaylistStore struct {
	mu   sync.RWMutex
	path string
	data ytStoreData
}

func NewYTPlaylistStore(path string) (*YTPlaylistStore, error) {
	s := &YTPlaylistStore{
		path: path,
		data: ytStoreData{Playlists: []ManagedPlaylist{}},
	}
	if _, err := os.Stat(path); err == nil {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read yt playlists: %w", err)
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &s.data); err != nil {
				return nil, fmt.Errorf("parse yt playlists: %w", err)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// Ensure at least one default playlist exists so users can add songs immediately
	if len(s.data.Playlists) == 0 {
		s.data.Playlists = []ManagedPlaylist{
			{
				ID:           "pl-roadtrip",
				Name:         "Road Trip",
				AudioFormat:  "mp3",
				AudioQuality: "192K",
				CreatedAt:    time.Now().UTC(),
				Tracks:       []PlaylistTrack{},
			},
		}
		_ = s.saveLocked()
	}

	// Recover any tracks left in "downloading" state after a sudden power loss
	changed := false
	for pi := range s.data.Playlists {
		for ti := range s.data.Playlists[pi].Tracks {
			if s.data.Playlists[pi].Tracks[ti].Status == TrackDownloading {
				s.data.Playlists[pi].Tracks[ti].Status = TrackQueued
				s.data.Playlists[pi].Tracks[ti].ProgressPct = 0
				s.data.Playlists[pi].Tracks[ti].Speed = ""
				changed = true
			}
		}
	}
	if changed {
		_ = s.saveLocked()
	}

	return s, nil
}

func (s *YTPlaylistStore) List() []ManagedPlaylist {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, _ := json.Marshal(s.data.Playlists)
	var cp []ManagedPlaylist
	_ = json.Unmarshal(raw, &cp)
	return cp
}

func (s *YTPlaylistStore) CreatePlaylist(name, format, quality, autoWatchURL string) (ManagedPlaylist, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ManagedPlaylist{}, errors.New("playlist name is required")
	}
	cleanFmt, err := ValidateYtDlpAudioFormat(format)
	if err != nil {
		return ManagedPlaylist{}, err
	}
	cleanQual, err := ValidateYtDlpAudioQuality(quality)
	if err != nil {
		return ManagedPlaylist{}, err
	}
	cleanWatch := strings.TrimSpace(autoWatchURL)
	if cleanWatch != "" {
		cleanWatch, err = ValidateHTTPURL(cleanWatch)
		if err != nil {
			return ManagedPlaylist{}, fmt.Errorf("auto_watch_url: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, pl := range s.data.Playlists {
		if strings.EqualFold(pl.Name, name) {
			return ManagedPlaylist{}, fmt.Errorf("playlist %q already exists", name)
		}
	}

	pl := ManagedPlaylist{
		ID:           fmt.Sprintf("pl-%d", time.Now().UnixNano()),
		Name:         name,
		AudioFormat:  cleanFmt,
		AudioQuality: cleanQual,
		AutoWatchURL: cleanWatch,
		CreatedAt:    time.Now().UTC(),
		Tracks:       []PlaylistTrack{},
	}
	s.data.Playlists = append(s.data.Playlists, pl)
	return pl, s.saveLocked()
}

func (s *YTPlaylistStore) UpdatePlaylist(id, name, format, quality, autoWatchURL string) (ManagedPlaylist, error) {
	var cleanFmt, cleanQual, cleanWatch string
	var err error
	if format != "" {
		if cleanFmt, err = ValidateYtDlpAudioFormat(format); err != nil {
			return ManagedPlaylist{}, err
		}
	}
	if quality != "" {
		if cleanQual, err = ValidateYtDlpAudioQuality(quality); err != nil {
			return ManagedPlaylist{}, err
		}
	}
	cleanWatch = strings.TrimSpace(autoWatchURL)
	if cleanWatch != "" {
		if cleanWatch, err = ValidateHTTPURL(cleanWatch); err != nil {
			return ManagedPlaylist{}, fmt.Errorf("auto_watch_url: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.data.Playlists {
		if s.data.Playlists[i].ID == id {
			if strings.TrimSpace(name) != "" {
				s.data.Playlists[i].Name = strings.TrimSpace(name)
			}
			if cleanFmt != "" {
				s.data.Playlists[i].AudioFormat = cleanFmt
			}
			if cleanQual != "" {
				s.data.Playlists[i].AudioQuality = cleanQual
			}
			s.data.Playlists[i].AutoWatchURL = cleanWatch
			return s.data.Playlists[i], s.saveLocked()
		}
	}
	return ManagedPlaylist{}, errors.New("playlist not found")
}

func (s *YTPlaylistStore) DeletePlaylist(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.data.Playlists {
		if s.data.Playlists[i].ID == id {
			s.data.Playlists = append(s.data.Playlists[:i], s.data.Playlists[i+1:]...)
			return s.saveLocked()
		}
	}
	return errors.New("playlist not found")
}

// AddTracks appends one or more SearchResults to playlistID, deduplicating by VideoID.
// Returns the number of newly queued tracks.
func (s *YTPlaylistStore) AddTracks(playlistID string, items []SearchResult) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i := range s.data.Playlists {
		if s.data.Playlists[i].ID == playlistID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return 0, errors.New("playlist not found")
	}

	existing := make(map[string]bool, len(s.data.Playlists[idx].Tracks))
	for _, tr := range s.data.Playlists[idx].Tracks {
		existing[tr.VideoID] = true
	}

	added := 0
	now := time.Now().UTC()
	for _, it := range items {
		vid := strings.TrimSpace(it.VideoID)
		if vid == "" || !validYtVideoIDRe.MatchString(vid) || existing[vid] {
			continue
		}
		u := strings.TrimSpace(it.URL)
		if u == "" {
			u = "https://www.youtube.com/watch?v=" + vid
		} else {
			cleanU, err := ValidateHTTPURL(u)
			if err != nil {
				continue
			}
			u = cleanU
		}
		s.data.Playlists[idx].Tracks = append(s.data.Playlists[idx].Tracks, PlaylistTrack{
			VideoID:     vid,
			Title:       strings.TrimSpace(it.Title),
			Artist:      strings.TrimSpace(it.Artist),
			DurationSec: it.DurationSec,
			Thumbnail:   it.Thumbnail,
			URL:         u,
			Status:      TrackQueued,
			AddedAt:     now,
		})
		existing[vid] = true
		added++
	}

	if added > 0 {
		if err := s.saveLocked(); err != nil {
			return 0, err
		}
	}
	return added, nil
}

func (s *YTPlaylistStore) RemoveTrack(playlistID, videoID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for pi := range s.data.Playlists {
		if s.data.Playlists[pi].ID != playlistID {
			continue
		}
		for ti, tr := range s.data.Playlists[pi].Tracks {
			if tr.VideoID == videoID {
				rel := tr.FileRelPath
				s.data.Playlists[pi].Tracks = append(s.data.Playlists[pi].Tracks[:ti], s.data.Playlists[pi].Tracks[ti+1:]...)
				return rel, s.saveLocked()
			}
		}
	}
	return "", errors.New("track not found")
}

func (s *YTPlaylistStore) RetryTrack(playlistID, videoID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for pi := range s.data.Playlists {
		if s.data.Playlists[pi].ID != playlistID {
			continue
		}
		for ti := range s.data.Playlists[pi].Tracks {
			if s.data.Playlists[pi].Tracks[ti].VideoID == videoID {
				s.data.Playlists[pi].Tracks[ti].Status = TrackQueued
				s.data.Playlists[pi].Tracks[ti].Error = ""
				s.data.Playlists[pi].Tracks[ti].ProgressPct = 0
				return s.saveLocked()
			}
		}
	}
	return errors.New("track not found")
}

func clonePlaylistTrack(tr PlaylistTrack) PlaylistTrack {
	if tr.DownloadedAt != nil {
		t := *tr.DownloadedAt
		tr.DownloadedAt = &t
	}
	return tr
}

func cloneManagedPlaylist(pl ManagedPlaylist) ManagedPlaylist {
	cp := pl
	if pl.LastCheckAt != nil {
		t := *pl.LastCheckAt
		cp.LastCheckAt = &t
	}
	cp.Tracks = make([]PlaylistTrack, len(pl.Tracks))
	for i, tr := range pl.Tracks {
		cp.Tracks[i] = clonePlaylistTrack(tr)
	}
	return cp
}

func (s *YTPlaylistStore) NextQueued() (ManagedPlaylist, PlaylistTrack, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, pl := range s.data.Playlists {
		for _, tr := range pl.Tracks {
			if tr.Status == TrackQueued {
				return cloneManagedPlaylist(pl), clonePlaylistTrack(tr), true
			}
		}
	}
	return ManagedPlaylist{}, PlaylistTrack{}, false
}

func (s *YTPlaylistStore) TrackIndex(playlistID, videoID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, pl := range s.data.Playlists {
		if pl.ID != playlistID {
			continue
		}
		for idx, tr := range pl.Tracks {
			if tr.VideoID == videoID {
				return idx + 1
			}
		}
	}
	return 0
}

func (s *YTPlaylistStore) UpdateTrackMetadata(playlistID, videoID, title, artist string) (ManagedPlaylist, PlaylistTrack, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for pi := range s.data.Playlists {
		if s.data.Playlists[pi].ID != playlistID {
			continue
		}
		for ti := range s.data.Playlists[pi].Tracks {
			if s.data.Playlists[pi].Tracks[ti].VideoID == videoID {
				if strings.TrimSpace(title) != "" {
					s.data.Playlists[pi].Tracks[ti].Title = strings.TrimSpace(title)
				}
				if strings.TrimSpace(artist) != "" {
					s.data.Playlists[pi].Tracks[ti].Artist = strings.TrimSpace(artist)
				}
				if err := s.saveLocked(); err != nil {
					return ManagedPlaylist{}, PlaylistTrack{}, 0, err
				}
				return s.data.Playlists[pi], s.data.Playlists[pi].Tracks[ti], ti + 1, nil
			}
		}
	}
	return ManagedPlaylist{}, PlaylistTrack{}, 0, errors.New("track not found")
}

func (s *YTPlaylistStore) UpdateTrackProgress(playlistID, videoID string, pct float64, speed string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for pi := range s.data.Playlists {
		if s.data.Playlists[pi].ID != playlistID {
			continue
		}
		for ti := range s.data.Playlists[pi].Tracks {
			if s.data.Playlists[pi].Tracks[ti].VideoID == videoID {
				s.data.Playlists[pi].Tracks[ti].Status = TrackDownloading
				s.data.Playlists[pi].Tracks[ti].ProgressPct = pct
				if speed != "" {
					s.data.Playlists[pi].Tracks[ti].Speed = speed
				}
				return
			}
		}
	}
}

func (s *YTPlaylistStore) SetTrackState(playlistID, videoID string, status TrackStatus, relPath, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for pi := range s.data.Playlists {
		if s.data.Playlists[pi].ID != playlistID {
			continue
		}
		for ti := range s.data.Playlists[pi].Tracks {
			if s.data.Playlists[pi].Tracks[ti].VideoID == videoID {
				tr := &s.data.Playlists[pi].Tracks[ti]
				tr.Status = status
				tr.Error = errMsg
				if relPath != "" {
					tr.FileRelPath = relPath
				}
				if status == TrackReady {
					tr.ProgressPct = 100
					tr.Speed = ""
					now := time.Now().UTC()
					tr.DownloadedAt = &now
				} else if status == TrackError {
					tr.Speed = ""
				}
				return s.saveLocked()
			}
		}
	}
	return nil
}

// IsFileDownloading reports whether relPath belongs to a track currently being downloaded.
func (s *YTPlaylistStore) IsFileDownloading(relPath string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	norm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(relPath))), "./")
	for _, pl := range s.data.Playlists {
		for _, tr := range pl.Tracks {
			if tr.Status != TrackDownloading || strings.TrimSpace(tr.FileRelPath) == "" {
				continue
			}
			trNorm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(tr.FileRelPath))), "./")
			if trNorm == norm {
				return true
			}
		}
	}
	return false
}

// MarkFlushedAsSynced flips TrackReady tracks to TrackSynced only if their staged file was flushed.
func (s *YTPlaylistStore) MarkFlushedAsSynced(flushed map[string]bool) {
	if len(flushed) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	for pi := range s.data.Playlists {
		for ti := range s.data.Playlists[pi].Tracks {
			tr := &s.data.Playlists[pi].Tracks[ti]
			if tr.Status != TrackReady || strings.TrimSpace(tr.FileRelPath) == "" {
				continue
			}
			trNorm := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(tr.FileRelPath))), "./")
			if flushed[trNorm] {
				tr.Status = TrackSynced
				changed = true
			}
		}
	}
	if changed {
		_ = s.saveLocked()
	}
}

// MarkAllReadyAsSynced flips downloaded ("ready") tracks to "synced" once staging has been flushed to music.img.
func (s *YTPlaylistStore) MarkAllReadyAsSynced() {
	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	for pi := range s.data.Playlists {
		for ti := range s.data.Playlists[pi].Tracks {
			if s.data.Playlists[pi].Tracks[ti].Status == TrackReady {
				s.data.Playlists[pi].Tracks[ti].Status = TrackSynced
				changed = true
			}
		}
	}
	if changed {
		_ = s.saveLocked()
	}
}

func (s *YTPlaylistStore) MarkPlaylistChecked(playlistID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	for pi := range s.data.Playlists {
		if s.data.Playlists[pi].ID == playlistID {
			s.data.Playlists[pi].LastCheckAt = &now
			_ = s.saveLocked()
			return
		}
	}
}

// ImportPlaylists replaces the playlist catalog from a backup bundle, validating formats/URLs
// and resetting any tracks whose local files are missing back to queued so a fresh Pi auto-grabs them.
func (s *YTPlaylistStore) ImportPlaylists(incoming []ManagedPlaylist, stagingDir string) (int, error) {
	if len(incoming) == 0 {
		return 0, nil
	}
	cleaned := make([]ManagedPlaylist, 0, len(incoming))
	seenID := make(map[string]struct{}, len(incoming))
	for _, pl := range incoming {
		name := strings.TrimSpace(pl.Name)
		if name == "" {
			continue
		}
		id := strings.TrimSpace(pl.ID)
		if id == "" {
			id = "pl-" + sanitizeSegment(name)
		}
		if _, dup := seenID[id]; dup {
			continue
		}
		seenID[id] = struct{}{}

		afmt, err := ValidateYtDlpAudioFormat(pl.AudioFormat)
		if err != nil {
			afmt = "mp3"
		}
		aqual, err := ValidateYtDlpAudioQuality(pl.AudioQuality)
		if err != nil {
			aqual = "192K"
		}
		watch := strings.TrimSpace(pl.AutoWatchURL)
		if watch != "" {
			if validWatch, err := ValidateHTTPURL(watch); err == nil {
				watch = validWatch
			} else {
				watch = ""
			}
		}

		cp := ManagedPlaylist{
			ID:           id,
			Name:         name,
			AudioFormat:  afmt,
			AudioQuality: aqual,
			AutoWatchURL: watch,
			CreatedAt:    pl.CreatedAt,
			Tracks:       make([]PlaylistTrack, 0, len(pl.Tracks)),
		}
		if cp.CreatedAt.IsZero() {
			cp.CreatedAt = time.Now().UTC()
		}
		for _, tr := range pl.Tracks {
			if strings.TrimSpace(tr.VideoID) == "" {
				continue
			}
			// On a fresh Pi where staged file isn't present yet, requeue cleanly
			filePresent := false
			if stagingDir != "" && tr.FileRelPath != "" {
				cleanRel := filepath.Clean(filepath.FromSlash(tr.FileRelPath))
				if cleanRel != "." && !strings.HasPrefix(cleanRel, "..") && !filepath.IsAbs(cleanRel) {
					if st, err := os.Stat(filepath.Join(stagingDir, cleanRel)); err == nil && !st.IsDir() {
						filePresent = true
					}
				}
			}
			if !filePresent && (tr.Status == TrackReady || tr.Status == TrackSynced || tr.Status == TrackDownloading) {
				tr.Status = TrackQueued
				tr.ProgressPct = 0
				tr.Speed = ""
				tr.Error = ""
				tr.FileRelPath = ""
				tr.DownloadedAt = nil
			}
			cp.Tracks = append(cp.Tracks, tr)
		}
		cleaned = append(cleaned, cp)
	}
	if len(cleaned) == 0 {
		return 0, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Playlists = cleaned
	return len(cleaned), s.saveLocked()
}

func (s *YTPlaylistStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	return config.AtomicWriteFile(s.path, raw, 0o600)
}
