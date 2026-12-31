package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// UsageStats represents filesystem capacity metrics for a mount or data partition.
type UsageStats struct {
	TotalBytes  uint64  `json:"total_bytes"`
	UsedBytes   uint64  `json:"used_bytes"`
	FreeBytes   uint64  `json:"free_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

// MinValidMP4Bytes skips Tesla's occasional 0-byte or truncated corrupt MP4 stubs.
const MinValidMP4Bytes = 100 * 1024

// Mounter controls exclusive mounting of a backing disk image.
type Mounter interface {
	Mount(ctx context.Context) (string, error)
	Unmount(ctx context.Context) error
	IsMounted() bool
	MountPoint() string
	DiskUsage(path string) (UsageStats, error)
}

// Trimmer is optionally implemented by LinuxMounter to run fstrim after pruning.
type Trimmer interface {
	Trim(ctx context.Context) error
}

// CameraGroup bundles synchronized camera angle MP4s (4-cam HW3 or 6-cam HW4 with pillars)
// for a single 1-minute Tesla clip segment.
type CameraGroup struct {
	Timestamp     string            `json:"timestamp"` // e.g. "2026-12-27_14-30-00"
	Angles        map[string]string `json:"angles"`    // "front", "back", "left_repeater", "right_repeater", "left_pillar", "right_pillar" -> filename
}

// TeslaEventJSON matches the event.json written by Tesla inside SentryClips & SavedClips folders.
type TeslaEventJSON struct {
	Timestamp string `json:"timestamp"`
	City      string `json:"city"`
	Street    string `json:"street"`
	EstLat    string `json:"est_lat"`
	EstLon    string `json:"est_lon"`
	Reason    string `json:"reason"`
	Camera    string `json:"camera"`
}

// ClipEvent represents a scannable unit of footage inside TeslaCam/.
type ClipEvent struct {
	Key        string    `json:"key"`         // e.g. "SentryClips/2026-12-27_14-30-00" or "RecentClips"
	FolderType string    `json:"folder_type"` // SentryClips, SavedClips, RecentClips
	FolderName string    `json:"folder_name"`
	AbsPath    string    `json:"abs_path"`
	EventTime  time.Time `json:"event_time"`
	City       string    `json:"city,omitempty"`
	Street     string    `json:"street,omitempty"`
	EstLat     string    `json:"est_lat,omitempty"`
	EstLon     string    `json:"est_lon,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Camera     string    `json:"camera,omitempty"`
	ClipCount  int       `json:"clip_count"`
	TotalBytes int64     `json:"total_bytes"`
	ThumbPath  string    `json:"thumb_path,omitempty"`
}

// CameraLabel maps Tesla's numeric camera IDs in event.json to readable names.
func CameraLabel(id string) string {
	switch strings.TrimSpace(id) {
	case "0":
		return "Front"
	case "1":
		return "Front Narrow"
	case "2":
		return "Front Wide"
	case "3":
		return "Left Pillar"
	case "4":
		return "Right Pillar"
	case "5":
		return "Left Repeater"
	case "6":
		return "Right Repeater"
	case "7":
		return "Rear"
	default:
		if id == "" {
			return "Unknown"
		}
		return "Camera " + id
	}
}

// ReasonLabel formats Tesla event.json reasons cleanly for notifications & UI.
func ReasonLabel(reason string) string {
	r := strings.ToLower(strings.TrimSpace(reason))
	switch {
	case r == "":
		return "Dashcam Clip"
	case strings.HasPrefix(r, "sentry_aware_object"):
		return "Sentry: Object Detected"
	case strings.HasPrefix(r, "sentry_aware_accel"):
		return "Sentry: Motion / Impact"
	case strings.HasPrefix(r, "sentry_"):
		return "Sentry Event"
	case r == "user_interaction_honk":
		return "Saved: Honk"
	case strings.HasPrefix(r, "user_interaction_dashcam"):
		return "Saved Manually"
	case strings.HasPrefix(r, "user_interaction_"):
		return "Saved Clip"
	default:
		return strings.ReplaceAll(strings.TrimSpace(reason), "_", " ")
	}
}

// ScanTeslaCam inspects <mountRoot>/TeslaCam (and <mountRoot>/TeslaTrackMode) for the
// requested folder types and returns discovered events oldest-first, filtering corrupt <100KB stubs.
func ScanTeslaCam(mountRoot string, folders []string) ([]ClipEvent, error) {
	base := filepath.Join(mountRoot, "TeslaCam")
	var events []ClipEvent

	for _, folderType := range folders {
		var dir string
		if folderType == "TeslaTrackMode" {
			dir = filepath.Join(mountRoot, "TeslaTrackMode")
		} else {
			dir = filepath.Join(base, folderType)
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}

		if folderType == "RecentClips" || folderType == "TeslaTrackMode" {
			ev, ok, err := scanFlatFolder(folderType, dir)
			if err != nil {
				return nil, err
			}
			if ok {
				events = append(events, ev)
			}
			continue
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", dir, err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			eventDir := filepath.Join(dir, e.Name())
			ev, err := scanEventFolder(folderType, e.Name(), eventDir)
			if err != nil {
				continue
			}
			if ev.ClipCount == 0 && ev.TotalBytes == 0 {
				continue
			}
			events = append(events, ev)
		}
	}

	sort.Slice(events, func(i, j int) bool {
		return events[i].EventTime.Before(events[j].EventTime)
	})
	return events, nil
}

func scanFlatFolder(folderType, dir string) (ClipEvent, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ClipEvent{}, false, fmt.Errorf("read %s: %w", folderType, err)
	}
	var count int
	var total int64
	var latest time.Time
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		lower := strings.ToLower(e.Name())
		isMP4 := strings.HasSuffix(lower, ".mp4")
		isCSV := folderType == "TeslaTrackMode" && strings.HasSuffix(lower, ".csv")
		if !isMP4 && !isCSV {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if isMP4 && info.Size() < MinValidMP4Bytes {
			continue
		}
		count++
		total += info.Size()
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	if count == 0 {
		return ClipEvent{}, false, nil
	}
	reason := "rolling_recent_clips"
	if folderType == "TeslaTrackMode" {
		reason = "track_mode_telemetry"
	}
	return ClipEvent{
		Key:        folderType,
		FolderType: folderType,
		FolderName: folderType,
		AbsPath:    dir,
		EventTime:  latest.UTC(),
		Reason:     reason,
		ClipCount:  count,
		TotalBytes: total,
	}, true, nil
}

func scanEventFolder(folderType, folderName, dir string) (ClipEvent, error) {
	ev := ClipEvent{
		Key:        folderType + "/" + folderName,
		FolderType: folderType,
		FolderName: folderName,
		AbsPath:    dir,
	}

	if parsed, err := time.Parse("2006-01-02_15-04-05", folderName); err == nil {
		ev.EventTime = parsed.UTC()
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return ev, err
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		lower := strings.ToLower(e.Name())
		switch {
		case strings.HasSuffix(lower, ".mp4"):
			if info.Size() < MinValidMP4Bytes {
				// Ignore corrupt/truncated stub MP4s
				continue
			}
			ev.TotalBytes += info.Size()
			ev.ClipCount++
		case lower == "thumb.png":
			ev.TotalBytes += info.Size()
			ev.ThumbPath = filepath.Join(dir, e.Name())
		case lower == "event.json":
			ev.TotalBytes += info.Size()
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err == nil {
				var meta TeslaEventJSON
				if json.Unmarshal(raw, &meta) == nil {
					ev.City = meta.City
					ev.Street = meta.Street
					ev.EstLat = meta.EstLat
					ev.EstLon = meta.EstLon
					ev.Reason = meta.Reason
					ev.Camera = meta.Camera
					if t, err := parseTeslaTimestamp(meta.Timestamp); err == nil {
						ev.EventTime = t
					}
				}
			}
		default:
			ev.TotalBytes += info.Size()
		}
	}

	if ev.EventTime.IsZero() {
		if info, err := os.Stat(dir); err == nil {
			ev.EventTime = info.ModTime().UTC()
		}
	}

	return ev, nil
}

func parseTeslaTimestamp(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", raw)
}

// MockMounter uses a local directory on Windows/dev machines to simulate the mounted TeslaCam disk.
type MockMounter struct {
	mu      sync.Mutex
	dir     string
	mounted bool
}

func NewMockMounter(dir string) *MockMounter {
	return &MockMounter{dir: dir}
}

func (m *MockMounter) Mount(_ context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.MkdirAll(filepath.Join(m.dir, "TeslaCam", "SentryClips"), 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(m.dir, "TeslaCam", "SavedClips"), 0o755); err != nil {
		return "", err
	}
	m.mounted = true
	return m.dir, nil
}

func (m *MockMounter) Unmount(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mounted = false
	return nil
}

func (m *MockMounter) IsMounted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mounted
}

func (m *MockMounter) MountPoint() string {
	return m.dir
}

func (m *MockMounter) DiskUsage(path string) (UsageStats, error) {
	if path == "" {
		path = m.dir
	}
	return GetDiskUsage(path)
}

// CleanMountJunk deletes fsck recovery artifacts (FSCK*.REC, *.M) and corrupt <100KB MP4 stubs
// from a read-write mounted TeslaCam image.
func CleanMountJunk(mountRoot string) int {
	removed := 0
	// Remove top-level fsck recovery files
	if entries, err := os.ReadDir(mountRoot); err == nil {
		for _, e := range entries {
			upper := strings.ToUpper(e.Name())
			if (strings.HasPrefix(upper, "FSCK") && strings.HasSuffix(upper, ".REC")) ||
				(e.IsDir() && strings.HasSuffix(upper, ".M")) {
				if os.RemoveAll(filepath.Join(mountRoot, e.Name())) == nil {
					removed++
				}
			}
		}
	}
	// Remove corrupt <100KB MP4 stubs inside TeslaCam
	_ = filepath.Walk(filepath.Join(mountRoot, "TeslaCam"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(info.Name()), ".mp4") && info.Size() < MinValidMP4Bytes {
			if os.Remove(path) == nil {
				removed++
			}
		}
		return nil
	})
	return removed
}

// ListEventCameraGroups groups TeslaCam MP4 files in eventDir by minute timestamp into
// synchronized 4-camera sets (front, back, left_repeater, right_repeater) for the Web Video Player.
func ListEventCameraGroups(eventDir string) ([]CameraGroup, error) {
	entries, err := os.ReadDir(eventDir)
	if err != nil {
		return nil, err
	}
	byTS := make(map[string]map[string]string)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() < MinValidMP4Bytes {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		// Expected format: 2026-12-27_14-30-00-front / -back / -left_repeater / -right_repeater
		idx := strings.LastIndex(stem, "-")
		if idx <= 0 {
			continue
		}
		ts := stem[:idx]
		angle := strings.ToLower(stem[idx+1:])
		if byTS[ts] == nil {
			byTS[ts] = make(map[string]string)
		}
		byTS[ts][angle] = e.Name()
	}

	groups := make([]CameraGroup, 0, len(byTS))
	for ts, angles := range byTS {
		groups = append(groups, CameraGroup{Timestamp: ts, Angles: angles})
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].Timestamp < groups[j].Timestamp
	})
	return groups, nil
}
