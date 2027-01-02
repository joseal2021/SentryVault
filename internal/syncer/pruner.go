package syncer

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
)

type PruneResult struct {
	EventsPruned int
	BytesPruned  int64
}

// PruneEvents deletes eligible old or space-exceeding clips according to RetentionConfig.
// When DeleteOnlyUploaded is true, events are only deleted if already uploaded to at least
// one primary destination (or any destination if no primary is designated).
func PruneEvents(
	now time.Time,
	ret config.RetentionConfig,
	primaryDestIDs []string,
	events []storage.ClipEvent,
	usage storage.UsageStats,
	ledger *state.Ledger,
) (PruneResult, error) {
	if !ret.Enabled {
		return PruneResult{}, nil
	}

	// Sort oldest first; never os.RemoveAll flat root directories (RecentClips / TeslaTrackMode).
	candidates := make([]storage.ClipEvent, 0, len(events))
	var recentClipEv *storage.ClipEvent
	for i := range events {
		ev := events[i]
		if ev.FolderType == "TeslaTrackMode" {
			continue
		}
		if ledger != nil && ledger.IsPinned(ev.Key) {
			continue
		}
		if ev.FolderType == "RecentClips" {
			if ret.PruneRecentClips && (!ret.DeleteOnlyUploaded || ledger.IsUploadedToAny(ev.Key, primaryDestIDs, ev.TotalBytes)) {
				cp := ev
				recentClipEv = &cp
			}
			continue
		}
		if ret.DeleteOnlyUploaded && !ledger.IsUploadedToAny(ev.Key, primaryDestIDs, ev.TotalBytes) {
			continue
		}
		candidates = append(candidates, ev)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].EventTime.Before(candidates[j].EventTime)
	})

	var res PruneResult
	usedBytes := usage.UsedBytes
	totalBytes := usage.TotalBytes

	currentPct := func() float64 {
		if totalBytes == 0 {
			return usage.UsedPercent
		}
		return float64(usedBytes) / float64(totalBytes) * 100.0
	}

	cutoff := time.Time{}
	if ret.MaxAgeDays > 0 {
		cutoff = now.Add(-time.Duration(ret.MaxAgeDays) * 24 * time.Hour)
	}

	targetPct := float64(ret.MaxUsagePercent)
	hysteresisTarget := targetPct - 5.0
	if hysteresisTarget < 10 {
		hysteresisTarget = targetPct
	}
	overSpaceThreshold := currentPct() > targetPct

	for _, ev := range candidates {
		tooOld := !cutoff.IsZero() && !ev.EventTime.IsZero() && ev.EventTime.Before(cutoff)
		needSpace := overSpaceThreshold && currentPct() > hysteresisTarget
		if !tooOld && !needSpace {
			continue
		}

		if err := os.RemoveAll(ev.AbsPath); err != nil {
			return res, err
		}
		_ = ledger.MarkPruned(ev.Key)
		res.EventsPruned++
		res.BytesPruned += ev.TotalBytes
		if uint64(ev.TotalBytes) <= usedBytes {
			usedBytes -= uint64(ev.TotalBytes)
		} else {
			usedBytes = 0
		}
	}

	// Prune individual oldest .mp4 files inside RecentClips while preserving the directory itself.
	if recentClipEv != nil {
		prunedFiles, freedBytes, err := pruneFlatMP4Files(recentClipEv.AbsPath, cutoff, overSpaceThreshold, hysteresisTarget, &usedBytes, totalBytes, usage.UsedPercent)
		if err != nil {
			return res, err
		}
		if prunedFiles > 0 {
			res.EventsPruned += prunedFiles
			res.BytesPruned += freedBytes
		}
	}

	return res, nil
}

// PruneAllUploaded safely deletes all non-pinned SentryClips & SavedClips that have already
// been verified uploaded to a primary destination (or any destination when none is primary).
// Used by the dashboard's one-tap "Prune Uploaded Clips Now" action.
func PruneAllUploaded(events []storage.ClipEvent, primaryDestIDs []string, ledger *state.Ledger) (PruneResult, error) {
	var res PruneResult
	for _, ev := range events {
		if ev.FolderType != "SentryClips" && ev.FolderType != "SavedClips" {
			continue
		}
		if ledger == nil || ledger.IsPinned(ev.Key) {
			continue
		}
		if !ledger.IsUploadedToAny(ev.Key, primaryDestIDs, ev.TotalBytes) {
			continue
		}
		if err := os.RemoveAll(ev.AbsPath); err != nil {
			return res, err
		}
		_ = ledger.MarkPruned(ev.Key)
		res.EventsPruned++
		res.BytesPruned += ev.TotalBytes
	}
	return res, nil
}

func pruneFlatMP4Files(dir string, cutoff time.Time, overSpaceThreshold bool, hysteresisTarget float64, usedBytes *uint64, totalBytes uint64, fallbackPct float64) (int, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	type mp4File struct {
		path    string
		modTime time.Time
		size    int64
	}
	var files []mp4File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, mp4File{
			path:    filepath.Join(dir, e.Name()),
			modTime: info.ModTime().UTC(),
			size:    info.Size(),
		})
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})

	currentPct := func() float64 {
		if totalBytes == 0 {
			return fallbackPct
		}
		return float64(*usedBytes) / float64(totalBytes) * 100.0
	}

	pruned := 0
	var freed int64
	for _, f := range files {
		tooOld := !cutoff.IsZero() && f.modTime.Before(cutoff)
		needSpace := overSpaceThreshold && currentPct() > hysteresisTarget
		if !tooOld && !needSpace {
			continue
		}
		if err := os.Remove(f.path); err != nil {
			return pruned, freed, err
		}
		pruned++
		freed += f.size
		if uint64(f.size) <= *usedBytes {
			*usedBytes -= uint64(f.size)
		} else {
			*usedBytes = 0
		}
	}
	return pruned, freed, nil
}
