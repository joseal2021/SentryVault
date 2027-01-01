package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanTeslaCam(t *testing.T) {
	root := t.TempDir()
	sentryDir := filepath.Join(root, "TeslaCam", "SentryClips", "2026-12-27_14-30-00")
	savedDir := filepath.Join(root, "TeslaCam", "SavedClips", "2026-12-26_09-15-00")
	recentDir := filepath.Join(root, "TeslaCam", "RecentClips")

	for _, d := range []string{sentryDir, savedDir, recentDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	eventJSON := `{
		"timestamp": "2026-12-27T14:30:05",
		"city": "Austin",
		"street": "Congress Ave",
		"est_lat": "30.2672",
		"est_lon": "-97.7431",
		"reason": "sentry_aware_object_detection",
		"camera": "5"
	}`
	if err := os.WriteFile(filepath.Join(sentryDir, "event.json"), []byte(eventJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sentryDir, "thumb.png"), []byte("pngdata"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sentryDir, "2026-12-27_14-30-00-front.mp4"), make([]byte, 120*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sentryDir, "2026-12-27_14-30-00-left_pillar.mp4"), make([]byte, 120*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sentryDir, "2026-12-27_14-30-00-right_pillar.mp4"), make([]byte, 120*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	// Tiny corrupt stub (<100KB) should be ignored by scanner
	if err := os.WriteFile(filepath.Join(sentryDir, "2026-12-27_14-31-00-front.mp4"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(savedDir, "2026-12-26_09-15-00-front.mp4"), make([]byte, 120*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recentDir, "2026-12-27_15-00-00-front.mp4"), make([]byte, 120*1024), 0o644); err != nil {
		t.Fatal(err)
	}

	events, err := ScanTeslaCam(root, []string{"SentryClips", "SavedClips", "RecentClips"})
	if err != nil {
		t.Fatalf("ScanTeslaCam failed: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}

	// Saved event is older so it should sort first
	if events[0].Key != "SavedClips/2026-12-26_09-15-00" {
		t.Fatalf("expected oldest saved clip first, got %s", events[0].Key)
	}

	var sentry ClipEvent
	for _, ev := range events {
		if ev.FolderType == "SentryClips" {
			sentry = ev
		}
	}
	if sentry.City != "Austin" || sentry.Camera != "5" || CameraLabel(sentry.Camera) != "Left Repeater" {
		t.Fatalf("unexpected parsed sentry metadata: %+v", sentry)
	}
	if sentry.ThumbPath == "" || sentry.ClipCount != 3 {
		t.Fatalf("expected thumb and 3 valid clips (corrupt stub skipped), got %+v", sentry)
	}

	groups, err := ListEventCameraGroups(sentryDir)
	if err != nil || len(groups) != 1 || groups[0].Angles["front"] == "" || groups[0].Angles["left_pillar"] == "" || groups[0].Angles["right_pillar"] == "" {
		t.Fatalf("unexpected 6-cam camera groups: %+v err=%v", groups, err)
	}

	if got := ReasonLabel("sentry_aware_accel_0.599836"); got != "Sentry: Motion / Impact" {
		t.Fatalf("ReasonLabel accel with suffix = %q", got)
	}
	if got := ReasonLabel("user_interaction_dashcam_icon_tapped"); got != "Saved Manually" {
		t.Fatalf("ReasonLabel dashcam tap = %q", got)
	}

	if v, ok := ParseProcIOWriteBytes("rchar: 100\nwrite_bytes: 2048000\n"); !ok || v != 2048000 {
		t.Fatalf("ParseProcIOWriteBytes failed: v=%d ok=%v", v, ok)
	}
	if v, ok := ParseProcIOWriteBytes("rchar: 100\nwchar: 8192000\nwrite_bytes: 0\n"); !ok || v != 8192000 {
		t.Fatalf("ParseProcIOWriteBytes should detect immediate wchar writes: v=%d ok=%v", v, ok)
	}
}
