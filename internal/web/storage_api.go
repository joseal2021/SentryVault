package web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"sentryvault/internal/storage"
)

type storageBucket struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Color string `json:"color"`
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
}

func (s *Server) handleStorageBreakdown(w http.ResponseWriter, _ *http.Request) {
	cfg := s.store.Get()
	snap := s.engine.Snapshot()

	var primaryIDs []string
	for _, d := range cfg.Destinations {
		if d.Enabled && d.Primary {
			primaryIDs = append(primaryIDs, d.ID)
		}
	}

	// 1. TeslaCam Breakdown (from active snapshot or mock viewer root)
	sentryPinned := storageBucket{Key: "sentry_pinned", Label: "Sentry (Pinned)", Color: "#f59e0b"}
	sentryUnpinned := storageBucket{Key: "sentry_unpinned", Label: "Sentry Clips", Color: "#ef4444"}
	savedPinned := storageBucket{Key: "saved_pinned", Label: "Saved (Pinned)", Color: "#eab308"}
	savedUnpinned := storageBucket{Key: "saved_unpinned", Label: "Saved Clips", Color: "#5266eb"}
	recentBucket := storageBucket{Key: "recent_clips", Label: "Recent Clips", Color: "#64748b"}
	trackBucket := storageBucket{Key: "track_mode", Label: "Track Mode", Color: "#06b6d4"}

	var camAvailable bool
	var reclaimClips int
	var reclaimBytes int64
	var pendingDelCount int
	if s.ledger != nil {
		pendingDelCount = len(s.ledger.PendingDeleteKeys())
	}

	if sm := s.engine.Snapshots(); sm != nil {
		root, release := sm.Hold()
		if root != "" {
			camAvailable = true
			if events, err := storage.ScanTeslaCam(root, []string{"SentryClips", "SavedClips", "RecentClips", "TeslaTrackMode"}); err == nil {
				for _, ev := range events {
					if s.ledger != nil && s.ledger.IsPendingDelete(ev.Key) {
						continue
					}
					pinned := s.ledger != nil && s.ledger.IsPinned(ev.Key)
					uploaded := s.ledger != nil && s.ledger.IsUploadedToAny(ev.Key, primaryIDs, ev.TotalBytes)
					switch ev.FolderType {
					case "SentryClips":
						if pinned {
							sentryPinned.Count++
							sentryPinned.Bytes += ev.TotalBytes
						} else {
							sentryUnpinned.Count++
							sentryUnpinned.Bytes += ev.TotalBytes
							if uploaded {
								reclaimClips++
								reclaimBytes += ev.TotalBytes
							}
						}
					case "SavedClips":
						if pinned {
							savedPinned.Count++
							savedPinned.Bytes += ev.TotalBytes
						} else {
							savedUnpinned.Count++
							savedUnpinned.Bytes += ev.TotalBytes
							if uploaded {
								reclaimClips++
								reclaimBytes += ev.TotalBytes
							}
						}
					case "RecentClips":
						recentBucket.Count += ev.ClipCount
						recentBucket.Bytes += ev.TotalBytes
					case "TeslaTrackMode":
						trackBucket.Count += ev.ClipCount
						trackBucket.Bytes += ev.TotalBytes
					}
				}
			}
			release()
		}
	}

	// 2. Media Breakdown (Staging + Mock Media Drive or Mounted Media Drive)
	musicB := storageBucket{Key: "music", Label: "Music & Playlists", Color: "#22c55e"}
	booksB := storageBucket{Key: "audiobooks", Label: "Audiobooks", Color: "#a855f7"}
	teslaB := storageBucket{Key: "tesla_audio", Label: "Chime / Show / Boombox", Color: "#ec4899"}
	otherB := storageBucket{Key: "other_media", Label: "Podcasts & Other", Color: "#94a3b8"}

	mediaRoots := []string{cfg.Media.StagingDir}
	if cfg.Device.MockMode && cfg.Media.MockMediaDir != "" {
		mediaRoots = append(mediaRoots, cfg.Media.MockMediaDir)
	}
	seenRel := make(map[string]struct{})
	for _, root := range mediaRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			name := info.Name()
			if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".part") {
				return nil
			}
			rel, rErr := filepath.Rel(root, p)
			if rErr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if _, dup := seenRel[relSlash]; dup {
				return nil
			}
			seenRel[relSlash] = struct{}{}

			top := strings.ToLower(strings.Split(relSlash, "/")[0])
			sz := info.Size()
			switch {
			case top == "music" || top == "playlists":
				musicB.Count++
				musicB.Bytes += sz
			case top == "audiobooks":
				booksB.Count++
				booksB.Bytes += sz
			case top == "boombox" || top == "lightshow" || strings.EqualFold(relSlash, "LockChime.wav"):
				teslaB.Count++
				teslaB.Bytes += sz
			default:
				otherB.Count++
				otherB.Bytes += sz
			}
			return nil
		})
	}

	camBuckets := []storageBucket{sentryPinned, sentryUnpinned, savedPinned, savedUnpinned, recentBucket, trackBucket}
	mediaBuckets := []storageBucket{musicB, booksB, teslaB, otherB}

	var totalCamBytes, totalMediaBytes int64
	for _, b := range camBuckets {
		totalCamBytes += b.Bytes
	}
	for _, b := range mediaBuckets {
		totalMediaBytes += b.Bytes
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"cam_available":        camAvailable,
		"read_only":            s.readOnlyViewer,
		"teslacam_buckets":     camBuckets,
		"teslacam_total_bytes": totalCamBytes,
		"media_buckets":        mediaBuckets,
		"media_total_bytes":    totalMediaBytes,
		"reclaimable_clips":    reclaimClips,
		"reclaimable_bytes":    reclaimBytes,
		"pending_delete_count": pendingDelCount,
		"image_usage":          snap.ImageUsage,
		"media_usage":          snap.MediaUsage,
		"data_usage":           snap.DataUsage,
	})
}

func (s *Server) handleStoragePrune(w http.ResponseWriter, r *http.Request) {
	if s.readOnlyViewer {
		writeError(w, http.StatusBadRequest, "Dashcam Viewer is mounted read-only (-teslacam) — pruning is disabled to protect your drive")
		return
	}
	res, err := s.engine.RunPruneNow(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	msg := "No uploaded non-pinned clips needed pruning."
	if res.EventsPruned > 0 {
		msg = fmt.Sprintf("Pruned %d uploaded clip(s) and freed %.1f MB.", res.EventsPruned, float64(res.BytesPruned)/(1024*1024))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events_pruned": res.EventsPruned,
		"bytes_pruned":  res.BytesPruned,
		"message":       msg,
	})
}
