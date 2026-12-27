package syncer

import (
	"os"
	"sort"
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

	// Sort oldest first
	candidates := make([]storage.ClipEvent, 0, len(events))
	for _, ev := range events {
		if ev.FolderType == "RecentClips" && !ret.PruneRecentClips {
			continue
		}
		if ret.DeleteOnlyUploaded && !ledger.IsUploadedToAny(ev.Key, primaryDestIDs) {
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

	return res, nil
}
