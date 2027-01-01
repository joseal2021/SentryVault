package storage

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const idleWriteThresholdBytesPerSec = 500 * 1024 // 500 KB/s

// WaitForGadgetIdle monitors Linux's `file-storage` kernel thread via /proc/<pid>/io
// and waits until Tesla finishes its active 60-second MP4 write burst before taking a
// snapshot or detaching USB, minimizing torn frames and fsck repairs.
func WaitForGadgetIdle(ctx context.Context, maxWait time.Duration) {
	if runtime.GOOS != "linux" {
		return
	}
	if maxWait <= 0 {
		maxWait = 45 * time.Second
	}

	pid := findFileStoragePID()
	if pid == "" {
		return
	}

	ioPath := filepath.Join("/proc", pid, "io")
	prev, ok := readProcWriteBytes(ioPath)
	if !ok {
		return
	}

	deadline := time.Now().Add(maxWait)
	sawWriting := false
	idleStreak := 0

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		cur, ok := readProcWriteBytes(ioPath)
		if !ok {
			return
		}
		delta := cur - prev
		prev = cur

		if delta > idleWriteThresholdBytesPerSec {
			sawWriting = true
			idleStreak = 0
		} else {
			idleStreak++
			// After seeing a write burst finish, 4s idle is cleanly between segments;
			// if never writing, 5s idle confirms car is currently quiet.
			if (sawWriting && idleStreak >= 4) || (!sawWriting && idleStreak >= 5) {
				return
			}
		}
	}
}

func findFileStoragePID() string {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(raw)) == "file-storage" {
			return e.Name()
		}
	}
	return ""
}

func readProcWriteBytes(ioPath string) (int64, bool) {
	raw, err := os.ReadFile(ioPath)
	if err != nil {
		return 0, false
	}
	return ParseProcIOWriteBytes(string(raw))
}

// ParseProcIOWriteBytes extracts the highest monotonic write counter from /proc/<pid>/io,
// considering both `write_bytes` (block-layer flushes) and `wchar` (immediate VFS writes).
// Using max(write_bytes, wchar) detects active Tesla dashcam writes immediately even while
// dirty pages are still buffered in the kernel page cache.
func ParseProcIOWriteBytes(raw string) (int64, bool) {
	var writeBytes, wchar int64
	var found bool
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "write_bytes:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "write_bytes:"))
			if n, err := strconv.ParseInt(val, 10, 64); err == nil {
				writeBytes = n
				found = true
			}
		} else if strings.HasPrefix(line, "wchar:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "wchar:"))
			if n, err := strconv.ParseInt(val, 10, 64); err == nil {
				wchar = n
				found = true
			}
		}
	}
	if !found {
		return 0, false
	}
	if wchar > writeBytes {
		return wchar, true
	}
	return writeBytes, true
}
